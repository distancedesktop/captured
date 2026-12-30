package pipelines

import (
	"fmt"

	"distancedesktop/captured/av"
	"distancedesktop/captured/frame"
)

// Native sources describe storage without selecting an encoder. The session
// holds at most one acquired frame and always closes it before acquiring again.
type nativeSource interface {
	grabber
	describe() frame.Description
	acquire() (*frame.Frame, error)
}

// A processor wraps or fills a pooled encoder input. It must finish reading
// the borrowed image (or retain its own reference) before returning.
type frameProcessor interface {
	process(src *frame.Frame, dst av.Frame) error
	close()
}

type pathSpec struct {
	processor, transfer string
	hw                  av.HWType // av.CPU when the encoder takes system memory
	format              av.PixFmt
	device              string
	cost                int // lower is better: native wrap 0, GPU processing 10, copy 20, CPU map 40, GPU readback 50
	copies              int // full-frame GPU copies
	readback            bool
	open                func(g grabber, dev *av.HWDevice, w, h int) (frameProcessor, error)
}

type pathFactory func(g grabber, desc frame.Description) []pathSpec

var pathFactories = make(map[frame.Memory][]pathFactory)

func registerPaths(memory frame.Memory, factory pathFactory) {
	pathFactories[memory] = append(pathFactories[memory], factory)
}

// PathInfo describes the selected transfer, including why earlier choices
// failed. Copies counts explicit GPU copies for a fresh image, excluding transforms.
type PathInfo struct {
	Source       string       `json:"source"`
	Memory       frame.Memory `json:"memory"`
	Format       string       `json:"format"`
	SourceDevice string       `json:"source_device,omitempty"`
	Width        int          `json:"source_width"`
	Height       int          `json:"source_height"`
	Processor    string       `json:"processor"`
	Transfer     string       `json:"transfer"`
	Encoder      string       `json:"encoder"`
	Device       string       `json:"device,omitempty"`
	Copies       int          `json:"gpu_copies"`
	Readback     bool         `json:"cpu_readback"`
	Fallbacks    []string     `json:"fallbacks,omitempty"`
}

type cpuCopy struct{}

func (cpuCopy) close() {}
func (cpuCopy) process(src *frame.Frame, dst av.Frame) error {
	buf := dst.Bytes()
	if len(src.Pixels) != len(buf) {
		return fmt.Errorf("BGRA image has %d bytes, need %d", len(src.Pixels), len(buf))
	}
	copy(buf, src.Pixels)
	return nil
}

func sourcePaths(g grabber) (frame.Description, []pathSpec) {
	w, h := g.size()
	desc := frame.Description{Memory: frame.CPU, Format: "BGRA", Width: w, Height: h}
	if d, ok := g.(interface{ describe() frame.Description }); ok {
		desc = d.describe()
	}
	var paths []pathSpec
	if desc.Memory == frame.CPU {
		if _, ok := g.(nativeSource); ok {
			paths = append(paths, pathSpec{processor: "cpu", transfer: "copy", open: func(grabber, *av.HWDevice, int, int) (frameProcessor, error) { return cpuCopy{}, nil }})
		} else if _, ok := g.(cpuGrabber); ok {
			// Let the source write directly into the encoder pool.
			paths = append(paths, pathSpec{processor: "cpu", transfer: "direct"})
		}
	}
	for _, factory := range pathFactories[desc.Memory] {
		paths = append(paths, factory(g, desc)...)
	}
	return desc, paths
}
