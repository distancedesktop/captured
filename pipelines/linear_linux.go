//go:build linux

package pipelines

import (
	"fmt"
	"math"
	"syscall"
	"unsafe"

	"distancedesktop/captured/av"
	"distancedesktop/captured/frame"
)

func init() {
	registerPaths(frame.DMABuf, func(_ grabber, _ frame.Description) []pathSpec {
		return []pathSpec{{
			processor: "cpu", transfer: "mmap", hw: av.CPU, format: av.BGRA, cost: 40, readback: true,
			open: func(_ grabber, _ *av.HWDevice, w, h int) (frameProcessor, error) {
				return &linearProcessor{w: w, h: h, syncRead: syncLinearRead}, nil
			},
		}}
	})
}

type linearProcessor struct {
	cursorOverlay
	w, h     int
	mappings map[frame.Key][]byte
	syncRead func(fd int, end bool) error
}

func (p *linearProcessor) close() {
	for key, m := range p.mappings {
		syscall.Munmap(m)
		delete(p.mappings, key)
	}
}

// DMA_BUF_IOCTL_SYNC = _IOW('b', 0, struct dma_buf_sync).
func syncLinearRead(fd int, end bool) error {
	flags := uint64(1) // DMA_BUF_SYNC_READ
	if end {
		flags |= 4
	} // DMA_BUF_SYNC_END
	for {
		_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), 0x40086200, uintptr(unsafe.Pointer(&flags)))
		if errno == 0 {
			return nil
		}
		if errno != syscall.EINTR && errno != syscall.EAGAIN {
			return errno
		}
	}
}

func (p *linearProcessor) read(d *frame.DMA, use func([]byte, int)) error {
	if d == nil || d.Width <= 0 || d.Height <= 0 || len(d.Planes) != 1 ||
		(d.HasModifier && d.Modifier != drmFormatModLinear) ||
		(d.FourCC != drmFormatXRGB8888 && d.FourCC != drmFormatARGB8888) {
		return fmt.Errorf("expected a linear XRGB8888 or ARGB8888 DMA-BUF")
	}
	key, err := d.Key() // Also validates dimensions and descriptors.
	if err != nil {
		return err
	}
	plane := d.Planes[0]
	stride, off := int(plane.Stride), int(plane.Offset)
	if stride <= 0 || off < 0 || d.Width > stride/4 || off > math.MaxInt-d.Width*4 ||
		d.Height-1 > (math.MaxInt-off-d.Width*4)/stride {
		return fmt.Errorf("invalid linear DMA-BUF layout")
	}
	// The last row need not include trailing padding.
	size := off + (d.Height-1)*stride + d.Width*4
	var st syscall.Stat_t
	if err := syscall.Fstat(plane.FD, &st); err != nil {
		return err
	}
	if st.Size < int64(size) {
		return fmt.Errorf("DMA-BUF has %d bytes, need %d", st.Size, size)
	}
	m := p.mappings[key]
	if m == nil {
		m, err = syscall.Mmap(plane.FD, 0, size, syscall.PROT_READ, syscall.MAP_SHARED)
		if err != nil {
			return fmt.Errorf("mmap DMA-BUF: %w", err)
		}
		if p.mappings == nil {
			p.mappings = make(map[frame.Key][]byte)
		}
		if len(p.mappings) >= 8 {
			p.close()
		}
		p.mappings[key] = m
	}
	// Synchronize every access, including cache hits, using the current borrowed fd.
	if err := p.syncRead(plane.FD, false); err != nil {
		return fmt.Errorf("start DMA-BUF read: %w", err)
	}
	use(m[off:size], stride)
	if err := p.syncRead(plane.FD, true); err != nil {
		return fmt.Errorf("end DMA-BUF read: %w", err)
	}
	return nil
}

func (p *linearProcessor) process(src *frame.Frame, dst av.Frame) error {
	return p.copyFrame(src, dst.Bytes())
}

func (p *linearProcessor) copyFrame(src *frame.Frame, dst []byte) error {
	d := src.DMA
	if d == nil || d.Width != p.w || d.Height != p.h || p.w <= 0 || p.h <= 0 || p.w > len(dst)/4/p.h {
		return fmt.Errorf("linear DMA-BUF dimensions do not match encoder input")
	}
	row := p.w * 4
	dst = dst[:row*p.h]
	err := p.read(d, func(px []byte, stride int) {
		if stride == row {
			copy(dst, px)
		} else {
			for y := 0; y < p.h; y++ {
				copy(dst[y*row:(y+1)*row], px[y*stride:])
			}
		}
		if d.FourCC == drmFormatXRGB8888 {
			setOpaque(dst)
		}
	})
	if err != nil {
		return err
	}
	c := src.Cursor
	if c == nil || src.EmbeddedCursor {
		return nil
	}
	return p.compose(c, func(c *frame.Cursor) error {
		if c == nil {
			return nil
		}
		if cur := c.DMA; cur != nil {
			return p.read(cur, func(px []byte, stride int) {
				p.blend(dst, c, px, stride, cur.Width, cur.Height, false, cur.FourCC == drmFormatXRGB8888)
			})
		}
		if c.Width <= 0 || c.Height <= 0 || c.Width > len(c.RGBA)/4/c.Height {
			return fmt.Errorf("invalid RGBA cursor")
		}
		p.blend(dst, c, c.RGBA, c.Width*4, c.Width, c.Height, true, false)
		return nil
	})
}

func (p *linearProcessor) blend(dst []byte, c *frame.Cursor, px []byte, stride, w, h int, rgba, opaque bool) {
	if c.X >= p.w || c.Y >= p.h || c.X <= -w || c.Y <= -h {
		return
	}
	for y := max(0, -c.Y); y < h && y+c.Y < p.h; y++ {
		for x := max(0, -c.X); x < w && x+c.X < p.w; x++ {
			s := px[y*stride+x*4:][:4]
			t := dst[((y+c.Y)*p.w+x+c.X)*4:][:4]
			a := int(s[3])
			if opaque {
				a = 255
			}
			for i := 0; i < 3; i++ {
				j := i
				if rgba {
					j = 2 - i
				}
				t[i] = byte(min(255, int(s[j])+(int(t[i])*(255-a)+127)/255))
			}
			t[3] = byte(a + (int(t[3])*(255-a)+127)/255)
		}
	}
}

func setOpaque(px []byte) {
	for i := 3; i < len(px); i += 4 {
		px[i] = 0xff
	}
}
