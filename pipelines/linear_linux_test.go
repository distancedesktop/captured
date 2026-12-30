//go:build linux

package pipelines

import (
	"bytes"
	"os"
	"slices"
	"syscall"
	"testing"

	"distancedesktop/captured/frame"
)

func linearFixture(t *testing.T, data []byte) *frame.DMA {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "dma")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	if _, err := f.Write(data); err != nil {
		t.Fatal(err)
	}
	return &frame.DMA{Width: 1, Height: 1, FourCC: drmFormatARGB8888, Planes: []frame.Plane{{FD: int(f.Fd()), Stride: 4}}}
}

func TestLinearCopy(t *testing.T) {
	d := linearFixture(t, []byte{0, 1, 2, 3, 4, 0, 0, 5, 6, 7, 8})
	d.Height = 2
	d.Planes[0].Offset = 1
	d.Planes[0].Stride = 6
	var calls []bool
	p := linearProcessor{w: 1, h: 2, syncRead: func(fd int, end bool) error {
		if fd != d.Planes[0].FD {
			t.Fatal("stale descriptor")
		}
		calls = append(calls, end)
		return nil
	}}
	defer p.close()
	dst := make([]byte, 8)
	src := &frame.Frame{DMA: d}
	check := func(want []byte) {
		t.Helper()
		if err := p.copyFrame(src, dst); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(dst, want) {
			t.Fatalf("got %v, want %v", dst, want)
		}
	}
	check([]byte{1, 2, 3, 4, 5, 6, 7, 8})
	fd, err := syscall.Dup(d.Planes[0].FD)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(fd)
	d.Planes[0].FD = fd
	check([]byte{1, 2, 3, 4, 5, 6, 7, 8})
	if len(p.mappings) != 1 || !slices.Equal(calls, []bool{false, true, false, true}) {
		t.Fatalf("mappings %d, sync %v", len(p.mappings), calls)
	}
	d.FourCC = drmFormatXRGB8888
	check([]byte{1, 2, 3, 255, 5, 6, 7, 255})
	if err := syscall.Ftruncate(fd, 10); err != nil {
		t.Fatal(err)
	}
	if err := p.copyFrame(src, dst); err == nil {
		t.Fatal("accepted short buffer on cache hit")
	}
}

func TestLinearCursor(t *testing.T) {
	p := linearProcessor{w: 1, h: 1, syncRead: func(int, bool) error { return nil }}
	defer p.close()
	src := &frame.Frame{DMA: linearFixture(t, []byte{20, 40, 60, 255})}
	cur := linearFixture(t, []byte{1, 2, 3, 255})
	for _, tc := range []struct {
		cursor *frame.Cursor
		want   []byte
	}{
		{&frame.Cursor{X: -1, Width: 2, Height: 1, RGBA: []byte{0, 0, 0, 0, 100, 10, 0, 128}}, []byte{10, 30, 130, 255}},
		{&frame.Cursor{DMA: cur}, []byte{1, 2, 3, 255}},
		{&frame.Cursor{DMA: &frame.DMA{}}, []byte{20, 40, 60, 255}},
	} {
		src.Cursor = tc.cursor
		dst := make([]byte, 4)
		if err := p.copyFrame(src, dst); err != nil || !bytes.Equal(dst, tc.want) {
			t.Fatalf("got %v, %v, want %v", dst, err, tc.want)
		}
	}
}

func TestLinearValidationAndCache(t *testing.T) {
	p := linearProcessor{syncRead: syncLinearRead}
	defer p.close()
	d := linearFixture(t, make([]byte, 4))
	reject := func() {
		t.Helper()
		if err := p.read(d, func([]byte, int) { t.Fatal("unexpected access") }); err == nil {
			t.Fatal("expected error")
		}
	}
	reject() // Ordinary files do not support DMA_BUF_IOCTL_SYNC.
	p.syncRead = func(int, bool) error { return nil }
	d.HasModifier = true
	d.Modifier = 1
	reject()
	d.Modifier = 0
	d.Planes[0].Stride = 3
	reject()
	d.Planes[0].Stride = 4
	d.FourCC = 1
	reject()
	for range 20 {
		if err := p.read(linearFixture(t, make([]byte, 4)), func([]byte, int) {}); err != nil {
			t.Fatal(err)
		}
		if len(p.mappings) > 8 {
			t.Fatal("unbounded mapping cache")
		}
	}
	p.close()
	if len(p.mappings) != 0 {
		t.Fatal("mappings retained after close")
	}
}
