package pipelines

import (
	"os"
	"testing"

	"distancedesktop/captured/av"
	"distancedesktop/captured/frame"
	"golang.org/x/sys/unix"
)

func vaTestFD(t *testing.T) int {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "prime")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	if err = f.Truncate(4096); err != nil {
		t.Fatal(err)
	}
	return int(f.Fd())
}

func TestVAAPIDescriptor(t *testing.T) {
	fd := vaTestFD(t)
	d := &frame.DMA{Width: 16, Height: 8, Planes: []frame.Plane{{FD: fd, Offset: 32, Stride: 128}}}
	for drm, va := range map[uint32]string{drmFormatXRGB8888: "BGRX", drmFormatARGB8888: "BGRA", 0x34324258: "RGBX", 0x34324241: "RGBA"} {
		d.FourCC = drm
		v, err := vaDescriptor(d)
		if err != nil {
			t.Fatal(err)
		}
		c := v.fourcc
		l := v.layers[0]
		if string([]byte{byte(c), byte(c >> 8), byte(c >> 16), byte(c >> 24)}) != va || v.width != 16 || v.height != 8 || v.num_objects != 1 || v.num_layers != 1 || uint32(l.drm_format) != drm || l.num_planes != 1 || l.pitch[0] != 128 || l.offset[0] != 32 || v.objects[0].drm_format_modifier != vaImplicitModifier {
			t.Fatalf("incorrect descriptor for %s: %+v", va, v)
		}
	}
	d.HasModifier = true
	v, err := vaDescriptor(d)
	if err != nil || v.objects[0].drm_format_modifier != 0 {
		t.Fatalf("linear: %+v %v", v, err)
	}
}

func TestVAAPIAuxiliaryPlanes(t *testing.T) {
	fd := vaTestFD(t)
	dup, err := unix.Dup(fd)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(dup)
	const mod = 0x0100000000000004
	d := &frame.DMA{Width: 16, Height: 8, FourCC: drmFormatXRGB8888, HasModifier: true, Modifier: mod, Planes: []frame.Plane{{FD: fd, Stride: 128}, {FD: dup, Stride: 64, Offset: 2048}}}
	for i := 0; i < 2; i++ {
		v, err := vaDescriptor(d)
		if err != nil {
			t.Fatal(err)
		}
		l := v.layers[0]
		if int(v.num_objects) != i+1 || l.num_planes != 2 || int(l.object_index[1]) != i || l.offset[1] != 2048 || l.pitch[1] != 64 || v.objects[i].size != 4096 || v.objects[i].drm_format_modifier != mod {
			t.Fatalf("bad auxiliary plane: %+v", v)
		}
		d.Planes[1].FD = vaTestFD(t)
	}
}

func TestVAAPIRejectInvalid(t *testing.T) {
	fd := vaTestFD(t)
	for name, change := range map[string]func(*frame.DMA){
		"modifier": func(d *frame.DMA) { d.Modifier = vaImplicitModifier },
		"pitch":    func(d *frame.DMA) { d.Planes[0].Stride = 63 },
		"extent":   func(d *frame.DMA) { d.Planes[0].Offset = 4000 },
		"planes":   func(d *frame.DMA) { d.Planes = append(d.Planes, d.Planes[0]) },
		"format":   func(d *frame.DMA) { d.FourCC = 0x3231564e },
	} {
		d := &frame.DMA{Width: 16, Height: 8, FourCC: drmFormatXRGB8888, HasModifier: true, Planes: []frame.Plane{{FD: fd, Stride: 64}}}
		change(d)
		if _, err := vaDescriptor(d); err == nil {
			t.Errorf("accepted invalid %s", name)
		}
	}
	if err := (&vaProcessor{}).process(&frame.Frame{Cursor: &frame.Cursor{}}, av.Frame{}); err == nil {
		t.Error("ignored cursor")
	}
}

func TestVAAPICursorGeometry(t *testing.T) {
	for _, tc := range []struct {
		name         string
		x, y, dw, dh int
		want         [8]int
	}{
		{"negative", -3, -2, 100, 80, [8]int{3, 2, 7, 6, 0, 0, 7, 6}},
		{"bottom right", 96, 77, 200, 120, [8]int{0, 0, 4, 3, 192, 116, 8, 4}},
		{"fractional edges", 3, 5, 64, 40, [8]int{0, 0, 10, 8, 2, 3, 6, 4}},
		{"sliver", 99, 79, 20, 16, [8]int{0, 0, 1, 1, 19, 15, 1, 1}},
		{"left", -10, 0, 100, 80, [8]int{}},
		{"below", 0, 80, 100, 80, [8]int{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &frame.Cursor{X: tc.x, Y: tc.y, Width: 10, Height: 8, RGBA: make([]byte, 320)}
			v, p, err := vaCursor(c, 100, 80, tc.dw, tc.dh)
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == [8]int{} {
				if v != nil || p != nil {
					t.Fatal("offscreen cursor submitted")
				}
				return
			}
			if v == nil || p == nil {
				t.Fatal("missing cursor")
			}
			i, o := v.input, v.output
			got := [8]int{int(i.x), int(i.y), int(i.width), int(i.height), int(o.x), int(o.y), int(o.width), int(o.height)}
			if got != tc.want {
				t.Fatalf("rectangles %v, want %v", got, tc.want)
			}
		})
	}
}

func TestVAAPICursorStorage(t *testing.T) {
	d := &frame.DMA{Width: 16, Height: 8, FourCC: drmFormatARGB8888, Planes: []frame.Plane{{FD: vaTestFD(t), Stride: 64}}}
	v, p, err := vaCursor(&frame.Cursor{DMA: d}, 100, 80, 100, 80)
	if err != nil || v == nil || p != nil || v.dma.num_objects != 1 || v.input.width != 16 {
		t.Fatalf("DMA cursor %+v %v", v, err)
	}
	d.FourCC = drmFormatXRGB8888
	for _, c := range []*frame.Cursor{{DMA: d}, {Width: 1, Height: 1, RGBA: make([]byte, 3)}, {Width: 1, Height: 1, X: 30000, RGBA: make([]byte, 4)}} {
		if _, _, err := vaCursor(c, 32768, 80, 65534, 80); err == nil {
			t.Fatalf("accepted %+v", c)
		}
	}
}
