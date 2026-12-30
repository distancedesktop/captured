package pipelines

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"distancedesktop/captured/av"
	"distancedesktop/captured/frame"
)

func TestPlanOrdersWholePaths(t *testing.T) {
	paths := []pathSpec{
		{processor: "cpu", cost: 40},
		{processor: "opengl", hw: av.CUDA, cost: 20},
		{processor: "vaapi", hw: av.VAAPI, cost: 10, device: "renderD128"},
	}
	names := []string{"h264_nvenc", "h264_vaapi", "libx264"}
	supports := func(name string, hw av.HWType) bool {
		return name == "h264_nvenc" && hw == av.CUDA || name == "h264_vaapi" && hw == av.VAAPI
	}
	for _, tc := range []struct {
		processor string
		want      []string
	}{
		{"auto", []string{"vaapi/h264_vaapi", "opengl/h264_nvenc", "cpu/h264_nvenc", "cpu/h264_vaapi", "cpu/libx264"}},
		{"opengl", []string{"opengl/h264_nvenc"}},
		{"d3d11", nil},
	} {
		got := candidates(paths, names, Config{Processor: tc.processor, HWDevice: "1"}, supports)
		var ordered []string
		for _, c := range got {
			ordered = append(ordered, c.processor+"/"+c.name)
		}
		if !slices.Equal(ordered, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.processor, ordered, tc.want)
		}
	}
}

func TestPlanDeviceSelection(t *testing.T) {
	paths := []pathSpec{{processor: "d3d11", hw: av.D3D11, device: "2"}, {processor: "cpu"}}
	got := candidates(paths, []string{"h264_nvenc", "libx264"}, Config{HWDevice: "1", Options: map[string]string{"gpu": "0"}}, func(string, av.HWType) bool { return true })
	if len(got) != 2 || got[0].hw != av.CPU || got[0].device != "0" || got[1].device != "" {
		t.Fatalf("device selection: %+v", got)
	}
}

type testSource struct {
	desc   frame.Description
	next   func() (*frame.Frame, error)
	closed bool
}

func (s *testSource) size() (int, int)               { return s.desc.Width, s.desc.Height }
func (s *testSource) describe() frame.Description    { return s.desc }
func (s *testSource) close() error                   { s.closed = true; return nil }
func (s *testSource) acquire() (*frame.Frame, error) { return s.next() }

func TestFailedFenceReleasesSource(t *testing.T) {
	released := 0
	failure := errors.New("fence failed")
	s := &testSource{next: func() (*frame.Frame, error) {
		return &frame.Frame{Ready: func() error { return failure }, Release: func() { released++ }}, nil
	}}
	if _, err := acquireReady(s); !errors.Is(err, failure) || released != 1 {
		t.Fatalf("error=%v releases=%d", err, released)
	}
}

type probeProcessor struct {
	fail   bool
	events *[]string
}

func (p probeProcessor) process(src *frame.Frame, dst av.Frame) error {
	*p.events = append(*p.events, "process")
	if p.fail {
		return errors.New("unsupported modifier")
	}
	return cpuCopy{}.process(src, dst)
}
func (p probeProcessor) close() { *p.events = append(*p.events, "close") }

// No DRM, display or GPU required. Exercise real encoder allocation, a failed
// first import, a successful retry, and delivery of the first frame only once.
func TestProbeFallbackAndIdle(t *testing.T) {
	if !av.Available("libx264") {
		t.Skip("libx264 unavailable")
	}
	var events []string
	newPath := func(name string, fail bool) pathSpec {
		return pathSpec{processor: name, open: func(_ grabber, _ *av.HWDevice, w, h int) (frameProcessor, error) {
			if w != 64 || h != 48 {
				return nil, errors.New("CPU input did not use source size")
			}
			return probeProcessor{fail, &events}, nil
		}}
	}
	saved := pathFactories[frame.DMABuf]
	defer func() { pathFactories[frame.DMABuf] = saved }()
	pathFactories[frame.DMABuf] = []pathFactory{func(grabber, frame.Description) []pathSpec {
		return []pathSpec{newPath("first", true), newPath("second", false)}
	}}
	desc := frame.Description{Width: 64, Height: 48, Source: "test", Memory: frame.DMABuf, RepeatOnIdle: true}
	g := &testSource{desc: desc}
	idle := make(chan struct{})
	resume := make(chan struct{})
	calls := 0
	g.next = func() (*frame.Frame, error) {
		calls++
		switch calls {
		case 1:
			return &frame.Frame{Description: desc, Pixels: make([]byte, 64*48*4),
				Ready:   func() error { events = append(events, "ready"); return nil },
				Release: func() { events = append(events, "release") }}, nil
		case 2:
			close(idle)
			select {
			case <-resume:
			case <-time.After(3 * time.Second):
				return nil, errors.New("idle timeout")
			}
			return nil, errIdle
		}
		return nil, errors.New("end of test")
	}
	var keys []bool
	cfg := Config{Encoder: "libx264", Width: 32, Height: 24, Sink: func(p av.Packet) error { keys = append(keys, p.Key); return nil }}
	s, err := startSession(t.Context(), func() (grabber, error) { return g, nil }, cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	select {
	case <-idle:
	case <-s.Done():
		t.Fatal(s.Stats())
	case <-time.After(3 * time.Second):
		t.Fatal("no first frame")
	}
	s.Keyframe()
	close(resume)
	select {
	case <-s.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("capture did not stop")
	}
	info := s.Info()
	if info.Width != 32 || info.Height != 24 || info.Path.Processor != "second" || len(info.Path.Fallbacks) != 1 || !strings.Contains(info.Path.Fallbacks[0], "unsupported modifier") {
		t.Fatalf("negotiated %+v", info)
	}
	if !slices.Equal(keys, []bool{true, true}) || calls != 3 || !g.closed || s.Stats().Err != "end of test" {
		t.Fatalf("keys=%v calls=%d closed=%v stats=%+v", keys, calls, g.closed, s.Stats())
	}
	if !slices.Equal(events, []string{"ready", "process", "close", "process", "release", "close"}) {
		t.Fatalf("lifetime events: %v", events)
	}
}

func TestUnsupportedProcessorClosesSource(t *testing.T) {
	g := &testSource{desc: frame.Description{Width: 64, Height: 48, Memory: frame.CPU}}
	_, err := startSession(context.Background(), func() (grabber, error) { return g, nil }, Config{Processor: "opengl", Sink: func(av.Packet) error { return nil }}, true)
	if err == nil || !g.closed {
		t.Fatalf("error=%v closed=%t", err, g.closed)
	}
}
