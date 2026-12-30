package pipelines

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"distancedesktop/captured/frame"
)

type fakeMutterSource struct {
	nativeSource
	woken  chan struct{}
	closed bool
}

func (s *fakeMutterSource) interrupt()   { close(s.woken) }
func (s *fakeMutterSource) close() error { <-s.woken; s.closed = true; return nil }

func TestMutterNativeLifetime(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	src := &fakeMutterSource{woken: make(chan struct{})}
	stops := 0
	g, err := attachMutterStream(ctx, 42, mutterMonitor{w: 10, h: 20}, 30, func() {
		if !src.closed {
			t.Error("Mutter stopped before native client closed")
		}
		stops++
	}, func(_ context.Context, node uint32, w, h, fps int) (nativeSource, error) {
		if node != 42 || w != 10 || h != 20 || fps != 30 {
			t.Fatal("wrong stream parameters")
		}
		return src, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := g.(nativeSource); !ok {
		t.Fatal("lost native interface")
	}
	cancel()
	select {
	case <-src.woken:
	case <-time.After(2 * time.Second):
		t.Fatal("cancel did not interrupt")
	}
	g.close()
	g.(interrupter).interrupt()
	g.close()
	if stops != 1 {
		t.Fatalf("stopped %d times", stops)
	}
}

func TestMutterFallback(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if err := os.WriteFile(filepath.Join(dir, "gst-launch-1.0"), []byte("#!/bin/sh\nprintf BGRA\n"), 0700); err != nil {
		t.Fatal(err)
	}
	stops := 0
	g, err := attachMutterStream(t.Context(), 1, mutterMonitor{w: 1, h: 1}, 60, func() { stops++ }, func(context.Context, uint32, int, int, int) (nativeSource, error) {
		return nil, errors.New("negotiation failed")
	})
	if err != nil {
		t.Fatal(err)
	}
	defer g.close()
	if _, ok := g.(nativeSource); ok {
		t.Fatal("fallback advertised native frames")
	}
	want := frame.Description{Source: "pipewire_mutter", Memory: frame.CPU, Format: "BGRA", Width: 1, Height: 1, EmbeddedCursor: true}
	if got := g.(interface{ describe() frame.Description }).describe(); got != want {
		t.Fatalf("description %+v", got)
	}
	buf := make([]byte, 4)
	if err := g.(cpuGrabber).grab(buf); err != nil || string(buf) != "BGRA" {
		t.Fatalf("grab %q: %v", buf, err)
	}
	g.close()
	if stops != 1 {
		t.Fatalf("stopped %d times", stops)
	}
}

func TestMutterCancelDuringNegotiation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stops := 0
	_, err := attachMutterStream(ctx, 1, mutterMonitor{}, 60, func() { stops++ }, func(context.Context, uint32, int, int, int) (nativeSource, error) {
		cancel()
		return nil, errors.New("negotiation failed")
	})
	if !errors.Is(err, context.Canceled) || stops != 1 {
		t.Fatalf("error %v, stops %d", err, stops)
	}
}
