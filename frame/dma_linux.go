package frame

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// Key identifies a DMA-BUF image and its layout across descriptor duplicates.
// Keep a reference to the underlying buffers while caching an entry, since
// device and inode numbers may be reused after the buffers are freed.
type Key struct {
	width, height int
	fourCC        uint32
	modifier      uint64
	hasModifier   bool
	count         int
	planes        [4]planeKey
}

type planeKey struct {
	dev, ino       uint64
	offset, stride uint32
}

// Validate checks image metadata and that each descriptor is open.
// The importer must still verify format and buffer compatibility.
func (d *DMA) Validate() error {
	_, err := d.Key()
	return err
}

// Key validates d and returns a comparable cache key for the borrowed image.
func (d *DMA) Key() (Key, error) {
	var k Key
	if d == nil {
		return k, fmt.Errorf("nil DMA image")
	}
	if d.Width <= 0 || d.Height <= 0 || d.Width > 32768 || d.Height > 32768 {
		return k, fmt.Errorf("invalid DMA dimensions %dx%d", d.Width, d.Height)
	}
	if d.FourCC == 0 {
		return k, fmt.Errorf("missing DMA FourCC")
	}
	if len(d.Planes) == 0 || len(d.Planes) > len(k.planes) {
		return k, fmt.Errorf("invalid DMA plane count %d", len(d.Planes))
	}
	k.width, k.height, k.fourCC = d.Width, d.Height, d.FourCC
	k.modifier, k.hasModifier, k.count = d.Modifier, d.HasModifier, len(d.Planes)
	for i, p := range d.Planes {
		if p.FD < 0 || p.FD > 1<<31-1 || p.Stride == 0 {
			return Key{}, fmt.Errorf("invalid DMA plane %d (fd %d, stride %d)", i, p.FD, p.Stride)
		}
		var stat unix.Stat_t
		if err := unix.Fstat(p.FD, &stat); err != nil {
			return Key{}, fmt.Errorf("DMA plane %d: %w", i, err)
		}
		k.planes[i] = planeKey{stat.Dev, stat.Ino, p.Offset, p.Stride}
	}
	return k, nil
}
