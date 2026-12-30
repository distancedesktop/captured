//go:build linux

package pipelines

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"distancedesktop/captured/av"
	"distancedesktop/captured/frame"
)

func init() { registerPaths(frame.DMABuf, glPaths) }

func glPaths(_ grabber, desc frame.Description) []pathSpec {
	open := func(dev *av.HWDevice, w, h int) (frameProcessor, error) {
		if w <= 0 || h <= 0 {
			return nil, fmt.Errorf("invalid GL target %dx%d", w, h)
		}
		nodes := glNodes(desc.Device)
		if len(nodes) == 0 {
			return nil, fmt.Errorf("no DRM render nodes")
		}
		return &glProcessor{nodes: nodes, dev: dev, w: w, h: h}, nil
	}
	return []pathSpec{
		{processor: "opengl", transfer: "copy", hw: av.CUDA, format: av.RGB0, cost: 20, copies: 1, open: func(_ grabber, dev *av.HWDevice, w, h int) (frameProcessor, error) {
			if dev == nil || dev.Type != av.CUDA {
				return nil, fmt.Errorf("GL copy requires a CUDA device")
			}
			return open(dev, w, h)
		}},
		{processor: "opengl", transfer: "readback", hw: av.CPU, format: av.BGRA, cost: 50, readback: true, open: func(_ grabber, _ *av.HWDevice, w, h int) (frameProcessor, error) { return open(nil, w, h) }},
	}
}

func glNodes(device string) []string {
	if device == "" {
		nodes, _ := filepath.Glob("/dev/dri/renderD*")
		return nodes
	}
	var nodes []string
	if name := filepath.Base(device); strings.HasPrefix(name, "card") {
		matches, _ := filepath.Glob(filepath.Join("/sys/class/drm", name, "device/drm/renderD*"))
		for _, m := range matches {
			nodes = append(nodes, filepath.Join("/dev/dri", filepath.Base(m)))
		}
	}
	return append(nodes, device)
}

type gpuFB struct {
	img      uintptr
	tex, fbo uint32
	w, h     int
}

// The capture thread owns the current EGL context for the processor's lifetime.
type glProcessor struct {
	cursorOverlay
	nodes   []string
	dev     *av.HWDevice
	w, h    int
	node    *os.File
	gpu     *eglGPU
	dst     gpuFB
	cache   map[frame.Key]*gpuFB
	overlay *glOverlay
	cursor  uint32
	cuTex   *cudaGLTexture
	format  uint32
}

func (g *glProcessor) bind(node string) error {
	var err error
	if g.node, err = os.OpenFile(node, os.O_RDWR, 0); err != nil {
		return err
	}
	if g.gpu, err = newEGLGPU(int(g.node.Fd())); err != nil {
		return err
	}
	// Mesa software rasterizers can advertise DMA-BUF import but fault
	// when sampling a VirtIO scanout. Leave those images to the CPU mapper.
	renderer := glGetString(glRenderer)
	if softwareRenderer(renderer) {
		return fmt.Errorf("DMA-BUF import needs accelerated OpenGL, got %s", renderer)
	}
	g.cache = make(map[frame.Key]*gpuFB)
	g.format = glBGRAExt
	glPixelStorei(glPackAlignment, 4)
	if err = allocateTargetFB(&g.dst, g.w, g.h); err != nil {
		return err
	}
	if g.dev != nil {
		g.cuTex, err = registerGLTexture(g.dev.CUDAContext(), g.dst.tex)
	}
	return err
}

func softwareRenderer(renderer string) bool {
	name := strings.ToLower(renderer)
	return strings.Contains(name, "llvmpipe") || strings.Contains(name, "softpipe") || strings.Contains(name, "swrast")
}

func (g *glProcessor) close() {
	if g.gpu != nil {
		g.cuTex.close()
		g.freeFB(&g.dst)
		for _, f := range g.cache {
			g.freeFB(f)
		}
		if g.cursor != 0 {
			glDeleteTextures(1, &g.cursor)
		}
		g.overlay.destroy()
		g.gpu.destroy()
	}
	if g.node != nil {
		g.node.Close()
	}
	*g = glProcessor{nodes: g.nodes, dev: g.dev, w: g.w, h: g.h}
}

func (g *glProcessor) imported(d *frame.DMA) (*gpuFB, error) {
	key, err := d.Key()
	if err != nil {
		return nil, err
	}
	if f := g.cache[key]; f != nil {
		return f, nil
	}
	img, err := g.gpu.importDMA(d)
	if err != nil {
		return nil, err
	}
	f := &gpuFB{img: img, w: d.Width, h: d.Height}
	glGenTextures(1, &f.tex)
	bindGLTexture(f.tex)
	glEGLImageTargetTexture2DOES(glTexture2D, img)
	if e := glGetError(); e != 0 {
		g.freeFB(f)
		return nil, fmt.Errorf("bind EGL image: 0x%x", e)
	}
	// Leave room for rotating source and cursor buffers.
	if len(g.cache) >= 8 {
		for k, old := range g.cache {
			g.freeFB(old)
			delete(g.cache, k)
			break
		}
	}
	g.cache[key] = f
	return f, nil
}

func bindGLTexture(tex uint32) {
	glBindTexture(glTexture2D, tex)
	glTexParameteri(glTexture2D, glTextureMinFilter, glNearest)
	glTexParameteri(glTexture2D, glTextureMagFilter, glNearest)
	glTexParameteri(glTexture2D, glTextureWrapS, glClampToEdge)
	glTexParameteri(glTexture2D, glTextureWrapT, glClampToEdge)
}

func (g *glProcessor) freeFB(f *gpuFB) {
	if f.fbo != 0 {
		glDeleteFramebuffers(1, &f.fbo)
	}
	if f.tex != 0 {
		glDeleteTextures(1, &f.tex)
	}
	if f.img != 0 {
		eglDestroyImageKHR(g.gpu.dpy, f.img)
	}
	*f = gpuFB{}
}

func allocateTargetFB(f *gpuFB, w, h int) error {
	glGenTextures(1, &f.tex)
	glBindTexture(glTexture2D, f.tex)
	glTexStorage2D(glTexture2D, 1, glRGBA8, int32(w), int32(h))
	glTexParameteri(glTexture2D, glTextureMinFilter, glNearest)
	glTexParameteri(glTexture2D, glTextureMagFilter, glNearest)
	glTexParameteri(glTexture2D, glTextureWrapS, glClampToEdge)
	glTexParameteri(glTexture2D, glTextureWrapT, glClampToEdge)
	glGenFramebuffers(1, &f.fbo)
	glBindFramebuffer(glFramebuffer, f.fbo)
	glFramebufferTexture2D(glFramebuffer, glColorAttachment0, glTexture2D, f.tex, 0)
	if st := glCheckFramebufferStatus(glFramebuffer); st != glFramebufferComplete {
		glDeleteFramebuffers(1, &f.fbo)
		glDeleteTextures(1, &f.tex)
		*f = gpuFB{}
		return fmt.Errorf("blit target incomplete (0x%x)", st)
	}
	f.w, f.h = w, h
	return nil
}

// Probe with the actual buffer because EGL initialization alone cannot
// establish whether this device supports the producer's modifier.
func (g *glProcessor) process(src *frame.Frame, dst av.Frame) error {
	if src.DMA == nil {
		return fmt.Errorf("missing DMA-BUF")
	}
	if g.gpu != nil {
		return g.render(src, dst)
	}
	var last error
	for _, node := range g.nodes {
		err := g.bind(node)
		if err == nil {
			err = g.render(src, dst)
		}
		if err == nil {
			return nil
		}
		last = fmt.Errorf("%s: %w", node, err)
		g.close()
	}
	return last
}

func (g *glProcessor) render(src *frame.Frame, dst av.Frame) error {
	f, err := g.imported(src.DMA)
	if err != nil {
		return err
	}
	if f.fbo == 0 {
		glGenFramebuffers(1, &f.fbo)
		glBindFramebuffer(glFramebuffer, f.fbo)
		glFramebufferTexture2D(glFramebuffer, glColorAttachment0, glTexture2D, f.tex, 0)
		if st := glCheckFramebufferStatus(glFramebuffer); st != glFramebufferComplete {
			return fmt.Errorf("DMA-BUF framebuffer incomplete: 0x%x", st)
		}
	}
	filter := uint32(glNearest)
	if f.w != g.w || f.h != g.h {
		filter = glLinear
	}
	glBindFramebuffer(glReadFramebuffer, f.fbo)
	glBindFramebuffer(glDrawFramebuffer, g.dst.fbo)
	glBlitFramebuffer(0, 0, int32(f.w), int32(f.h), 0, 0, int32(g.w), int32(g.h), glColorBufferBit, filter)
	// Even on a cursor or interop error the producer can reuse its buffers
	// immediately after process returns.
	finished := false
	defer func() {
		if !finished {
			glFinish()
		}
	}()
	if e := glGetError(); e != 0 {
		return fmt.Errorf("GL blit: 0x%x", e)
	}
	if src.Cursor != nil && !src.EmbeddedCursor {
		err := g.compose(src.Cursor, func(c *frame.Cursor) error {
			if c == nil {
				return nil
			}
			return g.drawCursor(c, f.w, f.h)
		})
		if err != nil {
			return err
		}
	}
	if g.cuTex != nil {
		glFinish()
		finished = true
		return g.cuTex.copyTo(dst.Data(0), dst.Linesize(0), g.w, g.h)
	}
	err = g.readback(dst.Bytes(), dst.Linesize(0))
	finished = err == nil
	return err
}

func (g *glProcessor) drawCursor(c *frame.Cursor, sw, sh int) error {
	if c.Width <= 0 || c.Height <= 0 {
		return nil
	}
	if g.overlay == nil {
		o, err := newGLOverlay()
		if err != nil {
			return err
		}
		g.overlay = o
	}
	var tex uint32
	if c.DMA != nil {
		f, err := g.imported(c.DMA)
		if err != nil {
			return err
		}
		tex = f.tex
	} else {
		if c.Width > len(c.RGBA)/4/c.Height {
			return fmt.Errorf("short RGBA cursor")
		}
		if g.cursor == 0 {
			glGenTextures(1, &g.cursor)
		}
		tex = g.cursor
		bindGLTexture(tex)
		glTexImage2D(glTexture2D, 0, int32(glRGBA8), int32(c.Width), int32(c.Height), 0, glRGBA, glUnsignedByte, unsafe.Pointer(&c.RGBA[0]))
	}
	sx, sy := float32(g.w)/float32(sw), float32(g.h)/float32(sh)
	g.overlay.draw(tex, float32(c.X)*sx, float32(c.Y)*sy, float32(c.Width)*sx, float32(c.Height)*sy, float32(g.w), float32(g.h))
	if e := glGetError(); e != 0 {
		return fmt.Errorf("GL cursor: 0x%x", e)
	}
	return nil
}

func (g *glProcessor) readback(buf []byte, pitch int) error {
	if pitch != 4*g.w || len(buf)/pitch < g.h {
		return fmt.Errorf("expected tight BGRA frame")
	}
	glBindFramebuffer(glFramebuffer, g.dst.fbo)
	for {
		glReadPixels(0, 0, int32(g.w), int32(g.h), g.format, glUnsignedByte, unsafe.Pointer(&buf[0]))
		if e := glGetError(); e != 0 {
			if g.format == glBGRAExt {
				g.format = glRGBA
				continue
			}
			return fmt.Errorf("GL readback: 0x%x", e)
		}
		break
	}
	if g.format == glRGBA {
		for i := 0; i < pitch*g.h; i += 4 {
			buf[i], buf[i+2] = buf[i+2], buf[i]
		}
	}
	return nil
}
