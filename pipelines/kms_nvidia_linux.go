//go:build linux

package pipelines

import (
	"context"
	"distancedesktop/captured/av"
	"fmt"
	"log"
	"os"
	"syscall"
	"unsafe"
)

// kms_nvidia: grab the scanout framebuffer straight from the NVIDIA driver.
// NVIDIA scanouts are block-linear (tiled), so the CPU can't read them; the
// dma-buf is imported into EGL with its modifier, bound to an FBO and read back
// with glReadPixels, which de-tiles on the GPU. This is the same route
// Sunshine's KMS capture takes.
//
// Needs CAP_SYS_ADMIN for the framebuffer handles. The hardware cursor lives on
// its own plane, so it is imported and composited separately.

type kmsNvidia struct{}

func init() { Register(kmsNvidia{}, 30) }

func (kmsNvidia) Name() string { return "kms_nvidia" }

func isNvidia(driver string) bool { return driver == "nvidia-drm" }

func (kmsNvidia) Probe(ctx context.Context) error {
	if err := loadEGL(); err != nil {
		return err
	}
	outs, err := scanKMS(isNvidia)
	if err != nil {
		return err
	}
	if len(outs) == 0 {
		return fmt.Errorf("no lit outputs on an nvidia-drm device")
	}
	return probeFBHandles(outs[0])
}

func (kmsNvidia) ListDisplays(ctx context.Context) ([]Display, error) {
	outs, err := scanKMS(isNvidia)
	if err != nil {
		return nil, err
	}
	return kmsDisplays(outs), nil
}

func (kmsNvidia) Start(ctx context.Context, displayID uint32, cfg Config) (Session, error) {
	outs, err := scanKMS(isNvidia)
	if err != nil {
		return nil, err
	}
	i, err := pickDisplay(kmsDisplays(outs), displayID)
	if err != nil {
		return nil, err
	}
	o := outs[i]
	return startSession(ctx, func() (grabber, error) { return openKMSNvidia(o) }, cfg, true)
}

type gpuFB struct {
	ino  uint64
	img  uintptr
	tex  uint32
	fbo  uint32
	w, h int
}

type kmsNvidiaGrabber struct {
	card               *os.File
	render             *os.File
	fd                 int
	crtc               uint32
	x, y               int
	w, h               int
	gpu                *eglGPU
	fbs                map[uint32]*gpuFB
	cursorFBs          map[uint32]*gpuFB
	format             uint32
	overlay            *glOverlay
	comp               gpuFB
	xcursor            *xCursorSource
	cursorErr          string
	cursorPlaneID      uint32
	cursorScanCooldown int

	// zero copy: the scanout is blitted (and scaled) into dst, which CUDA
	// copies into the encoder's frame.
	dst    gpuFB
	dw, dh int
	cuTex  *cudaGLTexture
}

// xCursorSource is the XFixes fallback for an X server using software cursors
// (or a driver that does not expose its cursor plane). Images are uploaded to
// a small texture only when the cursor serial changes.
type xCursorSource struct {
	display unsafe.Pointer
	tex     uint32
	serial  uint64
	w, h    int
}

func openXCursorSource() *xCursorSource {
	if os.Getenv("DISPLAY") == "" || loadX11() != nil {
		return nil
	}
	d := xOpenDisplay(os.Getenv("DISPLAY"))
	if d == nil || !xfixesAvailable(d) {
		if d != nil {
			xCloseDisplay(d)
		}
		return nil
	}
	return &xCursorSource{display: d}
}

func (x *xCursorSource) upload(ci *xFixesCursorImage) bool {
	w, h := int(ci.Width), int(ci.Height)
	if x.tex != 0 && x.serial == ci.CursorSerial && x.w == w && x.h == h {
		return true
	}
	// XFixes pixels are C unsigned long: 8 bytes each on LP64, ARGB in the low word.
	pixels := unsafe.Slice((*uint64)(ci.Pixels), w*h)
	buf := make([]byte, w*h*4)
	for i, pl := range pixels {
		p := uint32(pl)
		buf[i*4] = byte(p >> 16)
		buf[i*4+1] = byte(p >> 8)
		buf[i*4+2] = byte(p)
		buf[i*4+3] = byte(p >> 24)
	}
	if x.tex == 0 {
		glGenTextures(1, &x.tex)
	}
	glBindTexture(glTexture2D, x.tex)
	glTexParameteri(glTexture2D, glTextureMinFilter, glNearest)
	glTexParameteri(glTexture2D, glTextureMagFilter, glNearest)
	glTexParameteri(glTexture2D, glTextureWrapS, glClampToEdge)
	glTexParameteri(glTexture2D, glTextureWrapT, glClampToEdge)
	glTexImage2D(glTexture2D, 0, int32(glRGBA8), int32(w), int32(h), 0, glRGBA, glUnsignedByte, unsafe.Pointer(&buf[0]))
	if glGetError() != 0 {
		return false
	}
	x.serial, x.w, x.h = ci.CursorSerial, w, h
	return true
}

func (x *xCursorSource) draw(o *glOverlay, targetW, targetH, outX, outY, outW, outH int) bool {
	ci := getXFixesCursor(x.display)
	if ci == nil {
		return false
	}
	defer xFree(unsafe.Pointer(ci))
	if !x.upload(ci) {
		return false
	}
	sx := float32(targetW) / float32(outW)
	sy := float32(targetH) / float32(outH)
	left := float32(int(ci.X)-int(ci.XHot)-outX) * sx
	top := float32(int(ci.Y)-int(ci.YHot)-outY) * sy
	o.draw(x.tex, left, top, float32(ci.Width)*sx, float32(ci.Height)*sy, float32(targetW), float32(targetH))
	return true
}

func (x *xCursorSource) close() {
	if x == nil {
		return
	}
	if x.tex != 0 {
		glDeleteTextures(1, &x.tex)
		x.tex = 0
	}
	if x.display != nil {
		xCloseDisplay(x.display)
		x.display = nil
	}
}

func openKMSNvidia(o kmsOutput) (grabber, error) {
	card, err := os.OpenFile(o.Card, os.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	g := &kmsNvidiaGrabber{card: card, fd: int(card.Fd()), crtc: o.CrtcID, x: o.X, y: o.Y, w: o.Width, h: o.Height, fbs: map[uint32]*gpuFB{}, cursorFBs: map[uint32]*gpuFB{}, format: glBGRAExt}
	fail := func(err error) (grabber, error) {
		g.close()
		return nil, fmt.Errorf("kms_nvidia %s: %w", o.Name, err)
	}
	gpuFD := g.fd
	if node := drmGetRenderDeviceNameFromFd(g.fd); node != "" {
		if g.render, err = os.OpenFile(node, os.O_RDWR|syscall.O_CLOEXEC, 0); err == nil {
			gpuFD = int(g.render.Fd())
		}
	}
	if g.gpu, err = newEGLGPU(gpuFD); err != nil {
		return fail(err)
	}
	glPixelStorei(glPackAlignment, 4)
	id, err := currentFB(g.fd, g.crtc)
	if err != nil {
		return fail(err)
	}
	if _, err := g.fb(id); err != nil {
		return fail(err)
	}
	if g.overlay, err = newGLOverlay(); err != nil {
		return fail(err)
	}
	if err := allocateTargetFB(&g.comp, g.w, g.h); err != nil {
		return fail(err)
	}
	g.xcursor = openXCursorSource()
	if err := g.grab(make([]byte, g.w*g.h*4)); err != nil {
		return fail(err)
	}
	return g, nil
}

func (g *kmsNvidiaGrabber) importCachedFB(id uint32, wantW, wantH int, cache map[uint32]*gpuFB) (*gpuFB, error) {
	ino, err := fbIdentity(g.fd, id)
	if err != nil {
		return nil, err
	}
	if f, ok := cache[id]; ok {
		if f.ino == ino {
			return f, nil
		}
		g.freeFB(f)
		delete(cache, id)
	}
	fb, err := getFB2(g.fd, id)
	if err != nil {
		return nil, err
	}
	defer closeFBHandles(g.fd, fb)
	if fb.Handles[0] == 0 {
		return nil, fmt.Errorf("%s", errNeedsCapSysAdmin)
	}
	if wantW > 0 && (int(fb.Width) != wantW || int(fb.Height) != wantH) {
		return nil, fmt.Errorf("framebuffer is %dx%d, mode is %dx%d", fb.Width, fb.Height, wantW, wantH)
	}
	fds := [4]int{-1, -1, -1, -1}
	defer func() {
		for _, fd := range fds {
			if fd >= 0 {
				syscall.Close(fd)
			}
		}
	}()
	for i, h := range fb.Handles {
		if h == 0 {
			continue
		}
		if fds[i], err = primeFD(g.fd, h); err != nil {
			return nil, err
		}
	}
	img, err := g.gpu.importFB(fb, fds)
	if err != nil {
		return nil, err
	}
	f := &gpuFB{img: img, ino: ino, w: int(fb.Width), h: int(fb.Height)}
	glGenTextures(1, &f.tex)
	glBindTexture(glTexture2D, f.tex)
	glTexParameteri(glTexture2D, glTextureMinFilter, glNearest)
	glTexParameteri(glTexture2D, glTextureMagFilter, glNearest)
	glTexParameteri(glTexture2D, glTextureWrapS, glClampToEdge)
	glTexParameteri(glTexture2D, glTextureWrapT, glClampToEdge)
	glEGLImageTargetTexture2DOES(glTexture2D, img)
	glGenFramebuffers(1, &f.fbo)
	glBindFramebuffer(glFramebuffer, f.fbo)
	glFramebufferTexture2D(glFramebuffer, glColorAttachment0, glTexture2D, f.tex, 0)
	if st := glCheckFramebufferStatus(glFramebuffer); st != glFramebufferComplete {
		g.freeFB(f)
		return nil, fmt.Errorf("framebuffer incomplete (0x%x) for fourcc 0x%x modifier 0x%x", st, fb.PixelFormat, fb.Modifier)
	}
	// Compositors flip between 2-3 buffers; anything beyond that is churn.
	if len(cache) >= 4 {
		for k, old := range cache {
			g.freeFB(old)
			delete(cache, k)
		}
	}
	cache[id] = f
	return f, nil
}

func (g *kmsNvidiaGrabber) fb(id uint32) (*gpuFB, error) {
	return g.importCachedFB(id, g.w, g.h, g.fbs)
}

func (g *kmsNvidiaGrabber) cursorFB(id uint32) (*gpuFB, error) {
	return g.importCachedFB(id, 0, 0, g.cursorFBs)
}

func (g *kmsNvidiaGrabber) freeFB(f *gpuFB) {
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

func (g *kmsNvidiaGrabber) size() (int, int) { return g.w, g.h }

func (g *kmsNvidiaGrabber) noteCursorError(err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	if msg != g.cursorErr {
		if msg != "" {
			log.Printf("kms_nvidia cursor: %v", err)
		}
		g.cursorErr = msg
	}
}

func (g *kmsNvidiaGrabber) currentCursorPlane() (drmModePlane, bool) {
	if g.cursorPlaneID != 0 {
		if p, ok := getDRMPlane(g.fd, g.cursorPlaneID); ok {
			if p.CrtcID == g.crtc && p.FbID != 0 {
				return p, true
			}
		}
		g.cursorPlaneID = 0
	}
	if g.cursorScanCooldown > 0 {
		g.cursorScanCooldown--
		return drmModePlane{}, false
	}
	p, ok := cursorPlane(g.fd, g.crtc)
	if !ok {
		g.cursorScanCooldown = 15
		return drmModePlane{}, false
	}
	g.cursorPlaneID = p.PlaneID
	return p, true
}

func (g *kmsNvidiaGrabber) drawCursor(target *gpuFB) {
	targetW, targetH := target.w, target.h
	if p, ok := g.currentCursorPlane(); ok {
		cf, err := g.cursorFB(p.FbID)
		if err == nil {
			g.noteCursorError(nil)
			sx := float32(targetW) / float32(g.w)
			sy := float32(targetH) / float32(g.h)
			x := float32(int32(p.CrtcX)) * sx
			y := float32(int32(p.CrtcY)) * sy
			// Importing the cursor framebuffer rebinds GL_FRAMEBUFFER.
			glBindFramebuffer(glFramebuffer, target.fbo)
			g.overlay.draw(cf.tex, x, y, float32(cf.w)*sx, float32(cf.h)*sy, float32(targetW), float32(targetH))
			return
		}
		g.noteCursorError(err)
	}
	glBindFramebuffer(glFramebuffer, target.fbo)
	if g.xcursor != nil && g.xcursor.draw(g.overlay, targetW, targetH, g.x, g.y, g.w, g.h) {
		g.noteCursorError(nil)
	}
}

func (g *kmsNvidiaGrabber) compositeScanout(src, target *gpuFB) error {
	filter := uint32(glNearest)
	if target.w != g.w || target.h != g.h {
		filter = glLinear
	}
	glBindFramebuffer(glReadFramebuffer, src.fbo)
	glBindFramebuffer(glDrawFramebuffer, target.fbo)
	glBlitFramebuffer(0, 0, int32(g.w), int32(g.h), 0, 0, int32(target.w), int32(target.h), glColorBufferBit, filter)
	if e := glGetError(); e != 0 {
		return fmt.Errorf("glBlitFramebuffer failed: 0x%x", e)
	}
	g.drawCursor(target)
	if e := glGetError(); e != 0 {
		return fmt.Errorf("cursor composite failed: 0x%x", e)
	}
	return nil
}

func (g *kmsNvidiaGrabber) grab(dst []byte) error {
	f, err := scanoutFB(g.fd, g.crtc, g.fb)
	if err != nil {
		return err
	}
	if err := g.compositeScanout(f, &g.comp); err != nil {
		return err
	}
	glBindFramebuffer(glFramebuffer, g.comp.fbo)
	glReadPixels(0, 0, int32(g.w), int32(g.h), g.format, glUnsignedByte, unsafe.Pointer(&dst[0]))
	if e := glGetError(); e != 0 {
		if g.format == glBGRAExt {
			// No EXT_read_format_bgra: read RGBA and swap on the CPU.
			g.format = glRGBA
			return g.grab(dst)
		}
		return fmt.Errorf("glReadPixels failed: 0x%x", e)
	}
	if g.format == glRGBA {
		for i := 0; i < len(dst); i += 4 {
			dst[i], dst[i+2] = dst[i+2], dst[i]
		}
	}
	return nil
}

func (g *kmsNvidiaGrabber) hw() (av.HWType, string, av.PixFmt) { return av.CUDA, "", av.RGB0 }

func (g *kmsNvidiaGrabber) bindHW(dev *av.HWDevice, w, h int) error {
	g.unbindHW()
	g.dw, g.dh = w, h
	if err := allocateTargetFB(&g.dst, w, h); err != nil {
		g.unbindHW()
		return err
	}
	t, err := registerGLTexture(dev.CUDAContext(), g.dst.tex)
	if err != nil {
		g.unbindHW()
		return err
	}
	g.cuTex = t
	return nil
}

func (g *kmsNvidiaGrabber) unbindHW() {
	g.cuTex.close()
	g.cuTex = nil
	g.freeFB(&g.dst)
	g.dst = gpuFB{}
}

func (g *kmsNvidiaGrabber) grabHW(f av.Frame) error {
	src, err := scanoutFB(g.fd, g.crtc, g.fb)
	if err != nil {
		return err
	}
	if err := g.compositeScanout(src, &g.dst); err != nil {
		return err
	}
	return g.cuTex.copyTo(f.Data(0), f.Linesize(0), g.dw, g.dh)
}

func (g *kmsNvidiaGrabber) close() error {
	g.unbindHW()
	if g.gpu != nil {
		g.freeFB(&g.comp)
		for k, f := range g.cursorFBs {
			g.freeFB(f)
			delete(g.cursorFBs, k)
		}
		for k, f := range g.fbs {
			g.freeFB(f)
			delete(g.fbs, k)
		}
		g.overlay.destroy()
		g.overlay = nil
		g.xcursor.close()
		g.xcursor = nil
		g.gpu.destroy()
	}
	if g.render != nil {
		g.render.Close()
	}
	return g.card.Close()
}
