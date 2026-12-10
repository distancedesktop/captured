// Package audio captures what the host is playing (desktop loopback audio).
//
// One file per platform, behind build tags: PulseAudio (and PipeWire through
// pipewire-pulse) loaded at runtime on Linux, ScreenCaptureKit on macOS, WASAPI
// loopback on Windows. This package only produces PCM and timestamps; encoding
// and the control surface live in the main package.
package audio

import (
	"errors"
	"time"
)

// Format is the PCM a Source produces: interleaved, native endian, int16 or
// float32.
type Format struct {
	Rate     int
	Channels int
	Float    bool // float32, otherwise int16
}

// BytesPerFrame is the size of one sample frame (one sample for every channel).
func (f Format) BytesPerFrame() int {
	n := 2
	if f.Float {
		n = 4
	}
	return n * f.Channels
}

// Chunk is a run of whole sample frames.
type Chunk struct {
	Data   []byte // valid until the next Read
	Frames int
	// Captured is when the first frame of the chunk was captured, on the same
	// monotonic clock as time.Now(): the time the chunk was handed over minus
	// the capture latency the platform reports. Sources have no epoch; the
	// caller subtracts its own.
	Captured time.Time
}

// Device is something audio can be captured from.
type Device struct {
	Name        string `json:"name"` // what audio.device takes
	Description string `json:"description,omitempty"`
	Default     bool   `json:"default"`         // what "" resolves to
	Loopback    bool   `json:"loopback"`        // plays back what the host outputs
	Error       string `json:"error,omitempty"` // set on a placeholder entry when listing failed
}

// Source is an open capture.
type Source interface {
	Format() Format
	// Device is the device actually opened, which is what audio.device ""
	// resolved to.
	Device() string
	// Read blocks until the next chunk is ready. Sources deliver data
	// continuously, silence included, when the platform does.
	Read() (Chunk, error)
	// Close releases the device. It may only be called once Read has returned
	// (or from the goroutine that calls Read).
	Close() error
}

// Interrupter is implemented by sources whose Read can be woken from another
// goroutine; after Interrupt, Read returns an error promptly. Sources without
// it (PulseAudio's blocking read) are only noticed between chunks.
type Interrupter interface{ Interrupt() }

// ErrInterrupted is what Read returns after Interrupt.
var ErrInterrupted = errors.New("audio capture interrupted")

// ErrUnsupported is returned on platforms without a capture implementation.
var ErrUnsupported = errors.New("audio capture is not supported on this OS")

// Open captures device, or the default loopback when device is "".
func Open(device string) (Source, error) { return open(device) }

// Devices lists what can be captured, the default first.
func Devices() ([]Device, error) { return devices() }
