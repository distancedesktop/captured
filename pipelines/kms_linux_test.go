//go:build linux

package pipelines

import (
	"bytes"
	"context"
	"syscall"
	"testing"
	"unsafe"

	"distancedesktop/captured/frame"
)

func TestKMSAliases(t *testing.T) {
	for _, tc := range []struct {
		name, processor string
		nvidia, other   bool
	}{
		{"kms", "", true, true}, {"kms_linear", "cpu", false, true}, {"kms_nvidia", "opengl", true, false},
	} {
		p, err := Get(tc.name)
		if err != nil {
			t.Fatal(err)
		}
		k := p.(kmsPipeline)
		if k.processor != tc.processor || k.keep("nvidia-drm") != tc.nvidia || k.keep("amdgpu") != tc.other {
			t.Errorf("wrong settings for %s", tc.name)
		}
		if k.processor != "" {
			if _, err := k.Start(context.Background(), 0, Config{Processor: "conflict"}); err == nil || !bytes.Contains([]byte(err.Error()), []byte("requires processor")) {
				t.Errorf("%s conflict: %v", tc.name, err)
			}
		}
	}
}

func TestKMSPlanes(t *testing.T) {
	fb := drmModeFB2{Width: 8, Height: 4, Flags: drmFbModifiers, Modifier: 77, PixelFormat: 42, Handles: [4]uint32{1, 1}, Pitches: [4]uint32{32, 16}, Offsets: [4]uint32{0, 128}}
	var fds []int
	export := func(int, uint32) (int, error) {
		fd, err := syscall.Open("/dev/null", syscall.O_RDONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		fds = append(fds, fd)
		return fd, nil
	}
	checkClosed := func() {
		t.Helper()
		for _, fd := range fds {
			if err := syscall.Fstat(fd, &syscall.Stat_t{}); err != syscall.EBADF {
				t.Errorf("fd %d still open", fd)
			}
		}
	}
	d, err := exportKMSPlanes(0, fb, export)
	if err != nil {
		t.Fatal(err)
	}
	c, err := exportKMSPlanes(0, fb, export)
	if err != nil {
		t.Fatal(err)
	}
	f := newKMSFrame(frame.Description{}, d, &frame.Cursor{DMA: c})
	if d.Width != 8 || d.Height != 4 || d.FourCC != 42 || !d.HasModifier || d.Modifier != 77 || len(d.Planes) != 2 || d.Planes[1].Offset != 128 || d.Planes[1].Stride != 16 {
		t.Errorf("bad DMA layout %+v", d)
	}
	f.Close()
	f.Close()
	checkClosed()
	fds = nil
	_, err = exportKMSPlanes(0, fb, func(fd int, h uint32) (int, error) {
		if len(fds) > 0 {
			return -1, syscall.EIO
		}
		return export(fd, h)
	})
	if err != syscall.EIO {
		t.Fatalf("partial export error %v", err)
	}
	checkClosed()
}

func TestKMSXCursor(t *testing.T) {
	pixels := []uint64{0x80402010, 0xff010203}
	ci := xFixesCursorImage{X: 100, Y: 7, XHot: 1, Width: 2, Height: 1, CursorSerial: 9, Pixels: unsafe.Pointer(&pixels[0])}
	c := kmsXCursor(&ci, 100, 5)
	if c.X != -1 || c.Y != 2 || c.Serial != 9 || !bytes.Equal(c.RGBA, []byte{64, 32, 16, 128, 1, 2, 3, 255}) {
		t.Fatalf("cursor %+v", c)
	}
}

type testKMSSource struct{ kmsPipeline }

func (testKMSSource) Probe(context.Context) error { return nil }

func TestAutoKMSPreservesDisplaysAndNegotiatesProcessor(t *testing.T) {
	saved := registry
	defer func() { registry = saved }()
	for _, name := range []string{"kms_linear", "kms_nvidia"} {
		registry = saved
		p, err := Get(name)
		if err != nil {
			t.Fatal(err)
		}
		alias := p.(kmsPipeline)
		registry = []entry{{p: testKMSSource{alias}}}
		selected, _ := Auto(t.Context())
		got := selected.(kmsPipeline)
		if got.processor != "" || alias.processor == "" || got.Name() != name || got.keep("nvidia-drm") != alias.keep("nvidia-drm") {
			t.Fatalf("auto %+v vs alias %+v", got, alias)
		}
	}
}

func TestCursorFallback(t *testing.T) {
	var overlay cursorOverlay
	alt := &frame.Cursor{RGBA: []byte{255, 0, 0, 255}}
	c := &frame.Cursor{DMA: &frame.DMA{}, Fallback: func() *frame.Cursor { return alt }}
	calls := 0
	draw := func(cur *frame.Cursor) error {
		calls++
		if cur != nil && cur.DMA != nil {
			return syscall.EINVAL
		}
		return nil
	}
	if err := overlay.compose(c, draw); err != nil || calls != 2 || overlay.missing {
		t.Fatalf("fallback err=%v calls=%d missing=%v", err, calls, overlay.missing)
	}
	c.Fallback = nil
	if err := overlay.compose(c, draw); err != nil || !overlay.missing {
		t.Fatalf("cursor loss stopped capture: %v", err)
	}
	if err := overlay.compose(alt, draw); err != nil || overlay.missing {
		t.Fatalf("cursor never recovered: %v", err)
	}
}
