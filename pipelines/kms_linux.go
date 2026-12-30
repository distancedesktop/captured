//go:build linux

package pipelines

import (
	"context"
	"fmt"
	"os"
	"syscall"
	"time"
	"unsafe"

	"distancedesktop/captured/frame"
)

type kmsPipeline struct {
	name, processor string
	keep            func(string) bool
}

func init() {
	Register(kmsPipeline{"kms_nvidia", "opengl", func(driver string) bool { return driver == "nvidia-drm" }}, 30)
	Register(kmsPipeline{"kms_linear", "cpu", func(driver string) bool { return driver != "nvidia-drm" }}, 10)
	Register(kmsPipeline{"kms", "", func(string) bool { return true }}, 1)
}

func (p kmsPipeline) Name() string { return p.name }

func (p kmsPipeline) automatic() Pipeline {
	p.processor = ""
	return p
}

func (p kmsPipeline) Probe(context.Context) error {
	outs, err := scanKMS(p.keep)
	if err != nil {
		return err
	}
	if len(outs) == 0 {
		return fmt.Errorf("%s: no lit outputs", p.name)
	}
	return probeFBHandles(outs[0])
}

func (p kmsPipeline) ListDisplays(context.Context) ([]Display, error) {
	outs, err := scanKMS(p.keep)
	if err != nil {
		return nil, err
	}
	return kmsDisplays(outs), nil
}

func (p kmsPipeline) Start(ctx context.Context, id uint32, cfg Config) (Session, error) {
	if p.processor != "" {
		if cfg.Processor != "" && cfg.Processor != "auto" && cfg.Processor != p.processor {
			return nil, fmt.Errorf("%s requires processor %q, got %q", p.name, p.processor, cfg.Processor)
		}
		cfg.Processor = p.processor
	}
	outs, err := scanKMS(p.keep)
	if err != nil {
		return nil, err
	}
	i, err := pickDisplay(kmsDisplays(outs), id)
	if err != nil {
		return nil, err
	}
	return startSession(ctx, func() (grabber, error) { return openKMS(outs[i]) }, cfg, true)
}

type kmsSource struct {
	fourCC             uint32
	card               *os.File
	fd                 int
	out                kmsOutput
	desc               frame.Description
	cursorPlaneID      uint32
	layout             cursorLayout
	cursorScanCooldown int
	display            unsafe.Pointer
}

var _ nativeSource = (*kmsSource)(nil)

func openKMS(o kmsOutput) (grabber, error) {
	card, err := os.OpenFile(o.Card, os.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	g := &kmsSource{card: card, fd: int(card.Fd()), out: o}
	dma, err := g.scanout()
	if err != nil {
		card.Close()
		return nil, fmt.Errorf("kms %s: %w", o.Name, err)
	}
	closeKMSDMA(dma)
	device := renderDevice(g.fd)
	if device == "" {
		device = o.Card
	}
	g.fourCC = dma.FourCC
	code := dma.FourCC
	g.desc = frame.Description{Source: "kms", Device: device, Memory: frame.DMABuf, Width: o.Width, Height: o.Height, Format: string([]byte{byte(code), byte(code >> 8), byte(code >> 16), byte(code >> 24)})}
	if name := os.Getenv("DISPLAY"); name != "" && loadX11() == nil {
		if d := xOpenDisplay(name); d != nil {
			if xfixesAvailable(d) {
				g.display = d
			} else {
				xCloseDisplay(d)
			}
		}
	}
	return g, nil
}

func (g *kmsSource) size() (int, int) { return g.out.Width, g.out.Height }

func (g *kmsSource) describe() frame.Description { return g.desc }

func (g *kmsSource) close() error {
	if g.display != nil {
		xCloseDisplay(g.display)
		g.display = nil
	}
	return g.card.Close()
}

func closeKMSDMA(d *frame.DMA) {
	for _, plane := range d.Planes {
		syscall.Close(plane.FD)
	}
}

func (g *kmsSource) export(id uint32) (*frame.DMA, error) {
	fb, err := getFB2(g.fd, id)
	if err != nil {
		return nil, err
	}
	defer closeFBHandles(g.fd, fb)
	return exportKMSPlanes(g.fd, fb, primeFD)
}

func exportKMSPlanes(fd int, fb drmModeFB2, export func(int, uint32) (int, error)) (*frame.DMA, error) {
	if fb.Handles[0] == 0 {
		return nil, fmt.Errorf("%s", errNeedsCapSysAdmin)
	}
	d := &frame.DMA{Width: int(fb.Width), Height: int(fb.Height), FourCC: fb.PixelFormat, Modifier: fb.Modifier, HasModifier: fb.Flags&drmFbModifiers != 0}
	// Each PRIME export owns a separate fd, even for repeated GEM handles.
	for i, h := range fb.Handles {
		if h == 0 {
			break
		}
		n, err := export(fd, h)
		if err != nil {
			closeKMSDMA(d)
			return nil, err
		}
		d.Planes = append(d.Planes, frame.Plane{FD: n, Offset: fb.Offsets[i], Stride: fb.Pitches[i]})
	}
	return d, nil
}

func (g *kmsSource) scanout() (*frame.DMA, error) {
	d, err := scanoutFB(g.fd, g.out.CrtcID, g.export)
	if err != nil {
		return nil, err
	}
	if d.Width != g.out.Width || d.Height != g.out.Height {
		closeKMSDMA(d)
		return nil, fmt.Errorf("framebuffer is %dx%d, mode is %dx%d", d.Width, d.Height, g.out.Width, g.out.Height)
	}
	return d, nil
}

func (g *kmsSource) acquire() (*frame.Frame, error) {
	d, err := g.scanout()
	if err != nil {
		return nil, err
	}
	if d.FourCC != g.fourCC {
		closeKMSDMA(d)
		return nil, fmt.Errorf("scanout format changed from %#x to %#x", g.fourCC, d.FourCC)
	}
	return newKMSFrame(g.desc, d, g.cursor()), nil
}

func newKMSFrame(desc frame.Description, d *frame.DMA, cursor *frame.Cursor) *frame.Frame {
	f := &frame.Frame{Description: desc, Timestamp: time.Now(), DMA: d, Cursor: cursor}
	f.Release = func() {
		closeKMSDMA(d)
		if cursor != nil && cursor.DMA != nil {
			closeKMSDMA(cursor.DMA)
		}
	}
	return f
}

func (g *kmsSource) currentCursorPlane() (drmModePlane, bool) {
	if g.cursorPlaneID != 0 {
		if p, ok := getDRMPlane(g.fd, g.cursorPlaneID); ok {
			if p.CrtcID == g.out.CrtcID && p.FbID != 0 {
				return p, true
			}
		}
		g.cursorPlaneID = 0
	}
	if g.cursorScanCooldown > 0 {
		g.cursorScanCooldown--
		return drmModePlane{}, false
	}
	p, ok := cursorPlane(g.fd, g.out.CrtcID)
	if !ok {
		g.cursorScanCooldown = 15
		return drmModePlane{}, false
	}
	g.cursorPlaneID = p.PlaneID
	return p, true
}

func (g *kmsSource) cursor() *frame.Cursor {
	if p, ok := g.currentCursorPlane(); ok {
		if x, y, ok := g.layout.cursorPosition(g.fd, p); ok {
			if d, err := g.export(p.FbID); err == nil {
				return &frame.Cursor{X: x, Y: y, Width: d.Width, Height: d.Height, DMA: d, Fallback: g.xCursor}
			}
		}
	}
	return g.xCursor()
}

func (g *kmsSource) xCursor() *frame.Cursor {
	if g.display == nil {
		return nil
	}
	ci := getXFixesCursor(g.display)
	if ci == nil {
		return nil
	}
	defer xFree(unsafe.Pointer(ci))
	return kmsXCursor(ci, g.out.X, g.out.Y)
}

func kmsXCursor(ci *xFixesCursorImage, x, y int) *frame.Cursor {
	w, h := int(ci.Width), int(ci.Height)
	// XFixes supplies premultiplied ARGB in the low word of each unsigned long.
	pixels := unsafe.Slice((*uint64)(ci.Pixels), w*h)
	rgba := make([]byte, 4*w*h)
	for i, p := range pixels {
		rgba[4*i] = byte(p >> 16)
		rgba[4*i+1] = byte(p >> 8)
		rgba[4*i+2] = byte(p)
		rgba[4*i+3] = byte(p >> 24)
	}
	return &frame.Cursor{X: int(ci.X) - int(ci.XHot) - x, Y: int(ci.Y) - int(ci.YHot) - y, Width: w, Height: h, Serial: ci.CursorSerial, RGBA: rgba}
}
