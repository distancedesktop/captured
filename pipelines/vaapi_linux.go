package pipelines

/*
#cgo pkg-config: libva
#include "vaapi_linux.h"
*/
import "C"

import (
	"fmt"
	"math"
	"regexp"

	"distancedesktop/captured/av"
	"distancedesktop/captured/frame"
	"golang.org/x/sys/unix"
)

func init() {
	renderNode := regexp.MustCompile(`^/dev/dri/renderD[0-9]+$`)
	registerPaths(frame.DMABuf, func(_ grabber, desc frame.Description) []pathSpec {
		device := ""
		if renderNode.MatchString(desc.Device) {
			device = desc.Device
		}
		return []pathSpec{{processor: "vaapi", transfer: "drm_prime", hw: av.VAAPI, format: av.NV12, cost: 10, device: device, open: openVAAPI}}
	})
}

type vaProcessor struct {
	cursorOverlay
	started bool
	dev     *av.HWDevice
	v       C.capture_vpp
}

func openVAAPI(_ grabber, dev *av.HWDevice, w, h int) (frameProcessor, error) {
	display := dev.VAAPIDisplay()
	if display == nil || w <= 0 || h <= 0 || w > math.MaxUint16 || h > math.MaxUint16 || w%2 != 0 || h%2 != 0 {
		return nil, fmt.Errorf("invalid VAAPI device or NV12 dimensions %dx%d", w, h)
	}
	p := &vaProcessor{dev: dev}
	if s := C.capture_vpp_open(&p.v, display, C.int(w), C.int(h)); s != C.VA_STATUS_SUCCESS {
		return nil, fmt.Errorf("VAAPI VPP initialization: %s", C.GoString(C.vaErrorStr(s)))
	}
	return p, nil
}

func (p *vaProcessor) close() { C.capture_vpp_close(&p.v) }

func (p *vaProcessor) process(src *frame.Frame, dst av.Frame) error {
	if (src.Primaries != 0 && src.Primaries != 1) || (src.TRC != 0 && src.TRC != 1 && src.TRC != 13) {
		return fmt.Errorf("unsupported VAAPI RGB color primaries %d transfer %d", src.Primaries, src.TRC)
	}
	desc, err := vaDescriptor(src.DMA)
	if err != nil {
		return err
	}
	if int(desc.width) != src.Width || int(desc.height) != src.Height {
		return fmt.Errorf("VAAPI DMA dimensions differ from source")
	}
	id, ok := dst.VAAPISurface(p.dev, int(p.v.width), int(p.v.height))
	if !ok {
		return fmt.Errorf("expected NV12 surface from the same VAAPI device")
	}
	render := func(c *frame.Cursor) error {
		cursor, pixels, err := vaCursor(c, src.Width, src.Height, int(p.v.width), int(p.v.height))
		if err != nil {
			return err
		}
		var stage *C.char
		if s := C.capture_vpp_process(&p.v, &desc, C.VASurfaceID(id), cursor, pixels, &stage); s != C.VA_STATUS_SUCCESS {
			return fmt.Errorf("VAAPI %s (source %#x modifier %#x): %s", C.GoString(stage), src.DMA.FourCC, desc.objects[0].drm_format_modifier, C.GoString(C.vaErrorStr(s)))
		}
		return nil
	}
	// Prefer another processor if the first image already requires
	// compositing unsupported by this device.
	if !p.started {
		if err := render(src.Cursor); err != nil {
			return err
		}
		p.started = true
		return nil
	}
	return p.compose(src.Cursor, render)
}

// Clip in desktop coordinates before scaling both edges to the NV12 target.
// The caller has validated the desktop and target dimensions.
func vaCursor(c *frame.Cursor, sw, sh, dw, dh int) (*C.capture_cursor, *C.uchar, error) {
	if c == nil {
		return nil, nil, nil
	}
	w, h := c.Width, c.Height
	if c.DMA != nil {
		if len(c.RGBA) != 0 || (w != 0 && w != c.DMA.Width) || (h != 0 && h != c.DMA.Height) {
			return nil, nil, fmt.Errorf("ambiguous VAAPI cursor storage or dimensions")
		}
		w, h = c.DMA.Width, c.DMA.Height
	}
	if w <= 0 || h <= 0 || w > 32768 || h > 32768 {
		return nil, nil, fmt.Errorf("invalid VAAPI cursor size %dx%d", w, h)
	}
	if c.X <= -w || c.Y <= -h || c.X >= sw || c.Y >= sh {
		return nil, nil, nil
	}
	x, y := max(0, c.X), max(0, c.Y)
	r, b := min(sw, c.X+w), min(sh, c.Y+h)
	scale := func(edge, src, dst int) int { return int((int64(edge)*int64(dst) + int64(src)/2) / int64(src)) }
	left, top := scale(x, sw, dw), scale(y, sh, dh)
	right, bottom := scale(r, sw, dw), scale(b, sh, dh)
	// Keep a visible sliver when rounding would collapse it at an edge.
	left, top = min(left, dw-1), min(top, dh-1)
	if left > math.MaxInt16 || top > math.MaxInt16 {
		return nil, nil, fmt.Errorf("VAAPI cursor origin exceeds VARectangle range")
	}
	v := &C.capture_cursor{width: C.uint(w), height: C.uint(h),
		input:  C.VARectangle{x: C.short(x - c.X), y: C.short(y - c.Y), width: C.ushort(r - x), height: C.ushort(b - y)},
		output: C.VARectangle{x: C.short(left), y: C.short(top), width: C.ushort(max(1, right-left)), height: C.ushort(max(1, bottom-top))}}
	if c.DMA != nil {
		d, err := vaDescriptor(c.DMA)
		if err != nil {
			return nil, nil, fmt.Errorf("VAAPI cursor: %w", err)
		}
		if d.fourcc != C.VA_FOURCC_BGRA && d.fourcc != C.VA_FOURCC_RGBA {
			return nil, nil, fmt.Errorf("VAAPI cursor format %#x lacks alpha", c.DMA.FourCC)
		}
		v.dma = d
		return v, nil, nil
	}
	if int64(len(c.RGBA)) != 4*int64(w)*int64(h) {
		return nil, nil, fmt.Errorf("invalid VAAPI cursor RGBA length %d for %dx%d", len(c.RGBA), w, h)
	}
	return v, (*C.uchar)(&c.RGBA[0]), nil
}

const vaImplicitModifier = 0x00ffffffffffffff // DRM_FORMAT_MOD_INVALID

func vaDescriptor(d *frame.DMA) (out C.VADRMPRIMESurfaceDescriptor, err error) {
	if err = d.Validate(); err != nil {
		return
	}
	// DRM names packed words from the most significant byte, VA names memory bytes.
	switch d.FourCC {
	case drmFormatXRGB8888:
		out.fourcc = C.VA_FOURCC_BGRX
	case drmFormatARGB8888:
		out.fourcc = C.VA_FOURCC_BGRA
	case 0x34324258:
		out.fourcc = C.VA_FOURCC_RGBX // XB24
	case 0x34324241:
		out.fourcc = C.VA_FOURCC_RGBA // AB24
	default:
		return out, fmt.Errorf("unsupported VAAPI DRM format %#x", d.FourCC)
	}
	mod := d.Modifier
	if !d.HasModifier {
		mod = vaImplicitModifier
	} else if mod == vaImplicitModifier {
		return out, fmt.Errorf("invalid explicit DRM modifier")
	}
	if (mod == 0 || mod == vaImplicitModifier) && len(d.Planes) != 1 {
		return out, fmt.Errorf("unexpected auxiliary RGB planes")
	}
	out.width, out.height = C.uint32_t(d.Width), C.uint32_t(d.Height)
	out.num_layers = 1
	layer := &out.layers[0]
	layer.drm_format = C.uint32_t(d.FourCC)
	layer.num_planes = C.uint32_t(len(d.Planes))
	// Modifier metadata can live in another plane of the same object, even
	// when the exporter returned a different FD for each plane.
	var objects [4][2]uint64
	for i, plane := range d.Planes {
		var st unix.Stat_t
		if err = unix.Fstat(plane.FD, &st); err != nil {
			return
		}
		if st.Size <= int64(plane.Offset) || st.Size > math.MaxUint32 {
			return out, fmt.Errorf("invalid VAAPI object size %d for plane %d", st.Size, i)
		}
		if i == 0 && (mod == 0 || mod == vaImplicitModifier) {
			row := uint64(d.Width) * 4
			if uint64(plane.Stride) < row || uint64(plane.Offset)+uint64(d.Height-1)*uint64(plane.Stride)+row > uint64(st.Size) {
				return out, fmt.Errorf("invalid VAAPI RGB pitch or extent")
			}
		}
		key := [2]uint64{uint64(st.Dev), st.Ino}
		j := 0
		for j < int(out.num_objects) && objects[j] != key {
			j++
		}
		if j == int(out.num_objects) {
			objects[j] = key
			obj := &out.objects[j]
			obj.fd, obj.size, obj.drm_format_modifier = C.int(plane.FD), C.uint32_t(st.Size), C.uint64_t(mod)
			out.num_objects++
		}
		layer.object_index[i], layer.offset[i], layer.pitch[i] = C.uint32_t(j), C.uint32_t(plane.Offset), C.uint32_t(plane.Stride)
	}
	return out, nil
}
