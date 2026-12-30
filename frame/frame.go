// Package frame describes image storage borrowed from a capture source.
// Native handles are valid until Close. Consumers that retain an image beyond
// processing must take their own reference before returning.
package frame

import "time"

type Memory string

const (
	CPU           Memory = "cpu"
	DMABuf        Memory = "dma-buf"
	D3D11         Memory = "d3d11"
	CVPixelBuffer Memory = "cvpixelbuffer"
)

// Description is stable for one capture session. Device identifies the source
// adapter (e.g. /dev/dri/renderD128), independently of the encoder device.
type Description struct {
	Source, Device, Format string
	Memory                 Memory
	Width, Height          int
	Primaries, TRC         int
	EmbeddedCursor         bool
	RepeatOnIdle           bool // retain the last processed image for keepalive ticks
}

// Plane describes a borrowed DMA-BUF file descriptor and its byte layout.
type Plane struct {
	FD             int
	Offset, Stride uint32
}
type DMA struct {
	Width, Height int
	FourCC        uint32
	Modifier      uint64
	HasModifier   bool
	Planes        []Plane
}

// Cursor coordinates are relative to the source. RGBA is premultiplied.
type Cursor struct {
	// Optional alternate representation if the hardware plane cannot be imported.
	// Valid only while the source frame is borrowed.
	Fallback            func() *Cursor
	X, Y, Width, Height int
	DMA                 *DMA
	RGBA                []byte
	Serial              uint64
}

type Frame struct {
	Description
	Timestamp time.Time
	DMA       *DMA
	Native    any    // platform-specific borrowed image
	Pixels    []byte // tight BGRA
	Cursor    *Cursor
	Ready     func() error // nil when already ready or implicitly synchronized
	Release   func()       // called once, on the capture thread
}

func (f *Frame) Close() {
	if f.Release != nil {
		release := f.Release
		f.Release = nil
		release()
	}
}
