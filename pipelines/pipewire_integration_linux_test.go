//go:build linux && cgo

package pipelines

import (
	"context"
	"os"
	"runtime"
	"strconv"
	"testing"
	"time"

	"distancedesktop/captured/frame"
)

// Run scripts/test-pipewire.sh to provide a private 320x240 red test source.
func TestNativePipeWireIntegration(t *testing.T) {
	id := os.Getenv("CAPTURED_TEST_PIPEWIRE_NODE")
	if id == "" {
		t.Skip("set CAPTURED_TEST_PIPEWIRE_NODE to a synthetic red video node")
	}
	node, err := strconv.ParseUint(id, 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	const w, h = 320, 240
	src, err := openNativePW(ctx, uint32(node), w, h, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer src.close()
	for i := 0; i < 5; i++ {
		f, err := src.acquire()
		if err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		if f.Memory != frame.CPU || f.Format != "BGRA" || f.Width != w || f.Height != h || len(f.Pixels) != w*h*4 {
			f.Close()
			t.Fatalf("frame %d: %+v, %d bytes", i, f.Description, len(f.Pixels))
		}
		for j := 0; j < len(f.Pixels); j += 4 {
			pixel := [4]byte(f.Pixels[j : j+4])
			if pixel != [4]byte{0, 0, 255, 255} {
				f.Close()
				t.Fatalf("frame %d pixel %d: got BGRA %v, want opaque red", i, j/4, pixel)
			}
		}
		f.Close()
	}
}
