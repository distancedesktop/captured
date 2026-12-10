package main

import (
	"context"
	"encoding/json"
	"log"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"distancedesktop/captured/audio"
	"distancedesktop/captured/av"
)

// audioSession captures desktop audio, encodes it as Opus and queues the
// packets on the media writer. It is independent of the video session: video
// can restart, fail or sit idle and audio keeps flowing, because both are
// stamped against the same epoch (the server's) instead of each session's own
// start. It ends on Close or when capture or the media output fails, and
// then reports why in err.
type audioSession struct {
	cancel context.CancelFunc
	done   chan struct{}
	src    atomic.Pointer[audio.Source]
	once   sync.Once

	cfg     audioConfig
	device  string // what was actually opened
	encoder string

	packets  atomic.Uint64
	bytes    atomic.Uint64
	bitrate  atomic.Int64 // measured over the last second
	resyncs  atomic.Int64
	lastPTS  atomic.Int64
	errValue atomic.Value
}

type audioConfig struct {
	Device  string // "" is the default loopback
	Bitrate int64
	Epoch   time.Time // pts zero, shared with video
}

// audioFormatRecord is the type 3 record that precedes the first
// audio packet of every audio stream.
type audioFormatRecord struct {
	Kind       string `json:"kind"` // "audio"
	Codec      string `json:"codec"`
	Encoder    string `json:"encoder"`
	SampleRate int    `json:"sample_rate"`
	Channels   int    `json:"channels"`
	FrameMs    int    `json:"frame_ms"`
	Bitrate    int64  `json:"bitrate"`
	Device     string `json:"device"`
	// Extradata is the OpusHead (base64 in JSON): channel count, pre-skip and
	// the rest decoders want before the first packet.
	Extradata []byte `json:"extradata,omitempty"`
}

// audioCloseTimeout is how long Close waits for a capture read that never returns.
const audioCloseTimeout = 2 * time.Second

// startAudio opens capture and the encoder, writes the audio format record and
// starts the capture loop. openSrc is audio.Open, or a fake in tests.
func startAudio(ctx context.Context, cfg audioConfig, openSrc func(string) (audio.Source, error), w *writer) (*audioSession, error) {
	if cfg.Bitrate <= 0 {
		cfg.Bitrate = 128_000
	}
	ctx, cancel := context.WithCancel(ctx)
	a := &audioSession{cfg: cfg, cancel: cancel, done: make(chan struct{})}
	opened := make(chan error, 1)
	go func() {
		if runtime.GOOS == "windows" {
			// COM objects belong to the thread that made them. Elsewhere the
			// goroutine floats: a locked thread that exits is destroyed with
			// the session, which is needless churn.
			runtime.LockOSThread()
		}
		defer close(a.done)
		src, err := openSrc(cfg.Device)
		if err != nil {
			opened <- err
			return
		}
		defer src.Close()
		a.src.Store(&src)
		f := src.Format()
		enc, err := av.OpenOpus(av.OpusConfig{
			Bitrate: cfg.Bitrate, Rate: f.Rate, Channels: f.Channels,
			Format: map[bool]av.SampleFormat{true: av.F32, false: av.S16}[f.Float],
		})
		if err != nil {
			opened <- err
			return
		}
		defer enc.Close()
		a.device, a.encoder = src.Device(), enc.Name
		js, _ := json.Marshal(audioFormatRecord{
			Kind: "audio", Codec: "opus", Encoder: enc.Name, SampleRate: av.OpusRate, Channels: 2,
			FrameMs: av.OpusFrameUs / 1000, Bitrate: cfg.Bitrate, Device: a.device, Extradata: enc.Extradata(),
		})
		if err := w.audioFormat(js); err != nil {
			opened <- err
			return
		}
		log.Printf("audio: %s (%d Hz, %d ch) -> %s %d bit/s", a.device, f.Rate, f.Channels, enc.Name, cfg.Bitrate)
		opened <- nil
		if err := a.run(ctx, src, enc, cfg.Epoch, w); err != nil && ctx.Err() == nil {
			a.errValue.Store(err.Error())
		}
	}()
	if err := <-opened; err != nil {
		cancel()
		return nil, err
	}
	return a, nil
}

func (a *audioSession) run(ctx context.Context, src audio.Source, enc *av.OpusEncoder, epoch time.Time, w *writer) error {
	f := src.Format()
	clock := &audio.Clock{Rate: f.Rate, Epoch: epoch}
	winStart, winBytes := time.Now(), int64(0)
	emit := func(p av.Packet) error {
		a.packets.Add(1)
		a.bytes.Add(uint64(len(p.Data)))
		a.lastPTS.Store(p.PTS)
		winBytes += int64(len(p.Data))
		return w.audioPacket(p)
	}
	for ctx.Err() == nil {
		c, err := src.Read()
		if err != nil {
			return err
		}
		if c.Frames == 0 {
			continue
		}
		pts := clock.Stamp(c.Captured, c.Frames)
		a.resyncs.Store(int64(clock.Resyncs))
		if err := enc.Encode(c.Data[:c.Frames*f.BytesPerFrame()], pts, emit); err != nil {
			return err
		}
		if d := time.Since(winStart); d >= time.Second {
			a.bitrate.Store(int64(float64(winBytes*8) / d.Seconds()))
			winStart, winBytes = time.Now(), 0
		}
	}
	return nil
}

func (a *audioSession) err() string {
	e, _ := a.errValue.Load().(string)
	return e
}

// Close stops capture. A source whose Read never returns can't be interrupted;
// Close gives up on it after a while and leaves the thread behind rather than
// hang the control socket.
func (a *audioSession) Close() error {
	a.once.Do(func() {
		a.cancel()
		if p := a.src.Load(); p != nil {
			if i, ok := (*p).(audio.Interrupter); ok {
				i.Interrupt()
			}
		}
		select {
		case <-a.done:
		case <-time.After(audioCloseTimeout):
			log.Printf("audio: capture did not stop within %v, abandoning it", audioCloseTimeout)
		}
	})
	return nil
}

func (a *audioSession) Done() <-chan struct{} { return a.done }
