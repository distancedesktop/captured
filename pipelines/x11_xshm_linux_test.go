//go:build linux

package pipelines

import (
	"context"
	"os"
	"strings"
	"testing"
	"unsafe"
)

func TestX11ProbeUnavailable(t *testing.T) {
	for _, tc := range []struct{ display, reason string }{{"", "DISPLAY is unset"}, {":65530", "cannot open X11 display"}} {
		t.Run(tc.reason, func(t *testing.T) {
			t.Setenv("DISPLAY", tc.display)
			if err := (x11XShm{}).Probe(context.Background()); err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("Probe = %v, want %q", err, tc.reason)
			}
		})
	}
}

func TestCopyXImage(t *testing.T) {
	src := []byte{1, 2, 3, 0, 4, 5, 6, 0, 99, 99, 99, 99, 7, 8, 9, 0, 10, 11, 12, 0, 99, 99, 99, 99}
	im := xImage{Width: 2, Height: 2, Data: unsafe.Pointer(&src[0]), BytesPerLine: 12, BitsPerPixel: 32, RedMask: 0xff0000, GreenMask: 0xff00, BlueMask: 0xff}
	dst := make([]byte, 16)
	if err := copyXImage(dst, &im, 2, 2); err != nil {
		t.Fatal(err)
	}
	want := []byte{1, 2, 3, 255, 4, 5, 6, 255, 7, 8, 9, 255, 10, 11, 12, 255}
	if string(dst) != string(want) {
		t.Fatalf("pixels = %v", dst)
	}
	if err := copyXImage(nil, &im, 2, 2); err == nil {
		t.Fatal("accepted empty destination")
	}
	im.BitsPerPixel = 16
	if err := copyXImage(dst, &im, 2, 2); err == nil {
		t.Fatal("accepted unsupported format")
	}
	im.Data = nil
	if err := copyXImage(dst, &im, 2, 2); err == nil {
		t.Fatal("accepted empty image")
	}
}

func TestCompositeXFixesCursor(t *testing.T) {
	pixels := []uint64{100<<24 | 100<<16, 100<<24 | 100<<16, 100<<24 | 100<<16, 100<<24 | 100<<16}
	ci := xFixesCursorImage{X: 1, Y: 1, Width: 2, Height: 2, XHot: 1, YHot: 1, Pixels: unsafe.Pointer(&pixels[0])}
	dst := make([]byte, 4*4*4)
	for i := 0; i < len(dst); i += 4 {
		dst[i], dst[i+1], dst[i+2], dst[i+3] = 0, 0, 200, 255
	}
	compositeXFixesCursor(dst, 4, 4, &ci, 0, 0)
	if got := dst[2]; got != 222 {
		t.Fatalf("red channel = %d, want 222", got)
	}
	if got := dst[0]; got != 0 {
		t.Fatalf("blue channel = %d, want 0", got)
	}
	if got := dst[3]; got != 255 {
		t.Fatalf("alpha = %d, want 255", got)
	}

	ci.X, ci.Y = 0, 0
	for i := 0; i < len(dst); i += 4 {
		dst[i], dst[i+1], dst[i+2], dst[i+3] = 0, 0, 200, 255
	}
	compositeXFixesCursor(dst, 4, 4, &ci, 0, 0)
	if got := dst[2]; got != 222 {
		t.Fatalf("clipped cursor origin red channel = %d, want 222", got)
	}
}

func TestX11Capture(t *testing.T) {
	if os.Getenv("DISPLAY") == "" {
		t.Skip("needs an X11 display")
	}
	g, err := openX11()
	if err != nil {
		t.Fatal(err)
	}
	defer g.close()
	t.Logf("MIT-SHM attached: %v", g.attached)
	dst := make([]byte, g.w*g.h*4)
	if err := g.grab(dst); err != nil {
		t.Fatal(err)
	}
	g.dropImage()
	if err := g.grab(dst); err != nil {
		t.Fatalf("XGetImage fallback: %v", err)
	}
	if g.attached {
		t.Fatal("fallback unexpectedly attached SHM")
	}
	if _, err := (x11XShm{}).Start(context.Background(), 1, Config{}); err == nil {
		t.Fatal("accepted unknown display")
	}
}
