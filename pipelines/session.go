package pipelines

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"distancedesktop/captured/av"
)

// Open, acquire, process and close all run on one locked OS thread.
// A source either lends a native image or fills CPU memory directly.
type grabber interface {
	size() (w, h int)
	close() error
}
type cpuGrabber interface {
	grabber
	grab(dst []byte) error
}

// interrupter is implemented by pulled grabbers whose grab can block forever
// (an idle compositor sends nothing); Close calls it to unblock grab.
type interrupter interface {
	interrupt()
}

const maxFPS = 1000

// clampFPS turns a requested rate into a usable one: 0 means 60.
func clampFPS(fps int) int {
	switch {
	case fps <= 0:
		return 60
	case fps > maxFPS:
		return maxFPS
	}
	return fps
}

// Config is everything a session needs to start.
type Config struct {
	FPS       int
	Width     int // 0: native
	Height    int
	Codec     string // h264, hevc, av1
	Processor string // empty or auto selects any compatible processor
	Encoder   string // "" or "auto": best available for Codec
	HWDevice  string // device for hardware encoders that take one (VAAPI render node, CUDA index)
	Bitrate   int64
	GOP       int // frames between keyframes, 0: only on request
	Preset    string
	Options   map[string]string
	// Sink gets every encoded packet on the capture thread. Data is only valid
	// during the call.
	Sink func(av.Packet) error
}

// Info describes a running session.
type Info struct {
	Path    PathInfo `json:"path"`
	Width   int      `json:"width"`
	Height  int      `json:"height"`
	Encoder string   `json:"encoder"`
	HW      string   `json:"hw"` // device frames go in on, "" for system memory
	// LiveBitrate is false when the encoder can't change bitrate in place;
	// callers restart the session for those.
	LiveBitrate bool `json:"-"`
}

type Stats struct {
	Frames       uint64  `json:"frames"`
	FPS          float64 `json:"fps"`
	Bitrate      int64   `json:"bitrate"` // measured over the last second
	CaptureAvgMs float64 `json:"capture_avg_ms"`
	EncodeAvgMs  float64 `json:"encode_avg_ms"`
	EncodeMaxMs  float64 `json:"encode_max_ms"`
	Err          string  `json:"error,omitempty"`
}

type Session interface {
	Info() Info
	Stats() Stats
	SetBitrate(bps int64)
	Keyframe()
	Close() error
	// Done is closed when the session ends on its own or after Close.
	Done() <-chan struct{}
}

type session struct {
	cfg    Config
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once

	mu    sync.Mutex
	g     grabber
	info  Info
	stats Stats

	bitrate  atomic.Int64
	keyframe atomic.Bool
	err      atomic.Value
}

// startSession opens the grabber and an encoder on the session's own locked
// thread, then captures and encodes in one loop. paced: grab on a ticker at
// fps. Otherwise grab back to back and let the source set the rate.
func startSession(ctx context.Context, open func() (grabber, error), cfg Config, paced bool) (Session, error) {
	cfg.FPS = clampFPS(cfg.FPS)
	if cfg.Codec == "" {
		cfg.Codec = "h264"
	}
	if cfg.Bitrate <= 0 {
		cfg.Bitrate = 10_000_000
	}
	if cfg.Sink == nil {
		return nil, errors.New("no sink")
	}
	if err := av.ValidateEncoder(cfg.Codec, cfg.Encoder); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	s := &session{cfg: cfg, cancel: cancel, done: make(chan struct{})}
	s.bitrate.Store(cfg.Bitrate)
	opened := make(chan error, 1)

	go func() {
		runtime.LockOSThread()
		defer close(s.done)
		g, err := open()
		if err != nil {
			opened <- err
			return
		}
		s.mu.Lock()
		s.g = g
		s.mu.Unlock()
		defer func() {
			// Serialize the final interrupt with releasing the source.
			s.mu.Lock()
			s.g = nil
			s.mu.Unlock()
			g.close()
		}()
		enc, err := s.openEncoder(ctx, g)
		if err != nil {
			opened <- err
			return
		}
		defer enc.close()
		opened <- nil
		if err := s.run(ctx, g, enc, paced); err != nil && ctx.Err() == nil {
			s.err.Store(err.Error())
		}
	}()

	if err := <-opened; err != nil {
		cancel()
		<-s.done
		return nil, err
	}
	return s, nil
}

func (s *session) run(ctx context.Context, g grabber, enc *encoder, paced bool) error {
	var tick <-chan time.Time
	if paced {
		t := time.NewTicker(time.Second / time.Duration(s.cfg.FPS))
		defer t.Stop()
		tick = t.C
	}
	start := time.Now()
	bitrate := s.bitrate.Load()
	var capSum, encSum, encMax time.Duration
	var frames, winFrames uint64
	var winBytes int64
	winStart := start
	sink := func(p av.Packet) error {
		winBytes += int64(len(p.Data))
		return s.cfg.Sink(p)
	}
	for {
		if paced && enc.first == nil {
			select {
			case <-ctx.Done():
				return nil
			case <-tick:
			}
		} else if ctx.Err() != nil {
			return nil
		}
		if b := s.bitrate.Load(); b != bitrate {
			bitrate = b
			if enc.LiveBitrate() {
				enc.SetBitrate(b)
			}
		}
		t0 := time.Now()
		f, err := enc.capture(g)
		if err != nil {
			return err
		}
		t1 := time.Now()
		// A request can arrive while a pulled source waits for an image.
		if s.keyframe.Swap(false) {
			enc.Keyframe()
		}
		// The first image may have been prepared during negotiation.
		pts := max(int64(0), enc.acquired.Sub(start).Microseconds())
		if err := enc.Encode(f, pts, sink); err != nil {
			return err
		}
		t2 := time.Now()
		frames++
		winFrames++
		capSum += t1.Sub(t0)
		encSum += t2.Sub(t1)
		encMax = max(encMax, t2.Sub(t1))
		s.mu.Lock()
		s.stats.Frames = frames
		s.stats.CaptureAvgMs = float64(capSum) / float64(frames) / 1e6
		s.stats.EncodeAvgMs = float64(encSum) / float64(frames) / 1e6
		s.stats.EncodeMaxMs = float64(encMax) / 1e6
		if d := t2.Sub(winStart); d >= time.Second {
			s.stats.FPS = float64(winFrames) / d.Seconds()
			s.stats.Bitrate = int64(float64(winBytes*8) / d.Seconds())
			winStart, winFrames, winBytes = t2, 0, 0
		}
		s.mu.Unlock()
	}
}

func (s *session) Info() Info {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.info
}

func (s *session) Stats() Stats {
	s.mu.Lock()
	st := s.stats
	s.mu.Unlock()
	if e, ok := s.err.Load().(string); ok {
		st.Err = e
	}
	return st
}

func (s *session) SetBitrate(bps int64) {
	if bps > 0 {
		s.bitrate.Store(bps)
	}
}

func (s *session) Keyframe()             { s.keyframe.Store(true) }
func (s *session) Done() <-chan struct{} { return s.done }

func (s *session) Close() error {
	s.once.Do(func() {
		s.cancel()
		s.mu.Lock()
		if i, ok := s.g.(interrupter); ok {
			i.interrupt()
		}
		s.mu.Unlock()
		<-s.done
	})
	return nil
}
