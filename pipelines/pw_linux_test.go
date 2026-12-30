//go:build linux && cgo

package pipelines

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"
)

func TestNativePWRejectsInvalidInput(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := openNativePW(ctx, 1, 10, 10, 30); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	for _, size := range [][2]int{{0, 1}, {1, -1}, {1 << 30, 1 << 30}} {
		if _, err := openNativePW(context.Background(), 1, size[0], size[1], 30); err == nil {
			t.Fatal(size)
		}
	}
}

func TestNativePWInterruptRead(t *testing.T) {
	for _, name := range []string{"cancel", "close", "interrupt"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			g, err := newNativePW(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer g.close()
			done := make(chan error, 1)
			go func() { _, err := g.acquire(); done <- err }()
			deadline := time.Now().Add(2 * time.Second)
			for {
				g.mu.Lock()
				busy := g.busy
				g.mu.Unlock()
				if busy {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("read did not start")
				}
				runtime.Gosched()
			}
			switch name {
			case "cancel":
				cancel()
			case "close":
				g.close()
			case "interrupt":
				g.interrupt()
			}
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("read did not stop")
			}
			if _, err := g.acquire(); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		})
	}
}

func TestNativePWIdleIsRepeatable(t *testing.T) {
	g, err := newNativePW(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer g.close()
	for i := 0; i < 2; i++ {
		start := time.Now()
		f, err := g.acquire()
		if f != nil || err != errIdle {
			t.Fatalf("acquire %d returned %v, %v", i, f, err)
		}
		if elapsed := time.Since(start); elapsed < 900*time.Millisecond || elapsed > 3*time.Second {
			t.Fatalf("idle after %v", elapsed)
		}
	}
}
