package frame

import (
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

func testFD(t *testing.T) int {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "plane")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return int(f.Fd())
}

func testDMA(fd int) DMA {
	return DMA{Width: 64, Height: 32, FourCC: 0x3231564e, Planes: []Plane{
		{FD: fd, Stride: 64}, {FD: fd, Offset: 2048, Stride: 64},
	}}
}

func mustKey(t *testing.T, d DMA) Key {
	t.Helper()
	k, err := d.Key()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestKeyFDReuse(t *testing.T) {
	a, b := testFD(t), testFD(t)
	fd, err := unix.Dup(a)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	d := testDMA(a)
	want := mustKey(t, d)
	d.Planes[1].FD = fd
	if mustKey(t, d) != want {
		t.Fatal("duplicate descriptor changed key")
	}
	if err := unix.Dup3(b, fd, unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	if mustKey(t, d) == want {
		t.Fatal("reused descriptor hid a different buffer")
	}
}

func TestKeyLayout(t *testing.T) {
	fd := testFD(t)
	want := mustKey(t, testDMA(fd))
	for name, change := range map[string]func(*DMA){
		"width":           func(d *DMA) { d.Width-- },
		"height":          func(d *DMA) { d.Height-- },
		"format":          func(d *DMA) { d.FourCC++ },
		"explicit linear": func(d *DMA) { d.HasModifier = true },
		"count":           func(d *DMA) { d.Planes = d.Planes[:1] },
		"offset":          func(d *DMA) { d.Planes[1].Offset++ },
		"stride":          func(d *DMA) { d.Planes[0].Stride++ },
	} {
		d := testDMA(fd)
		change(&d)
		if mustKey(t, d) == want {
			t.Errorf("%s missing from key", name)
		}
	}
	d := testDMA(fd)
	d.HasModifier = true
	linear := mustKey(t, d)
	d.Modifier = 1
	if mustKey(t, d) == linear {
		t.Fatal("modifier missing from key")
	}
}

func TestValidate(t *testing.T) {
	fd := testFD(t)
	d := testDMA(fd)
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	if (*DMA)(nil).Validate() == nil {
		t.Fatal("accepted nil image")
	}
	for name, change := range map[string]func(*DMA){
		"width":    func(d *DMA) { d.Width = 0 },
		"height":   func(d *DMA) { d.Height = 32769 },
		"format":   func(d *DMA) { d.FourCC = 0 },
		"empty":    func(d *DMA) { d.Planes = nil },
		"too many": func(d *DMA) { d.Planes = append(d.Planes, d.Planes[0], d.Planes[0], d.Planes[0]) },
		"fd":       func(d *DMA) { d.Planes[1].FD = -1 },
		"stride":   func(d *DMA) { d.Planes[1].Stride = 0 },
	} {
		d := testDMA(fd)
		change(&d)
		if d.Validate() == nil {
			t.Errorf("accepted invalid %s", name)
		}
	}
}
