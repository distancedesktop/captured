//go:build linux

package pipelines

import (
	"fmt"
	"strings"
	"sync"
	"unsafe"

	"distancedesktop/captured/frame"
	"github.com/ebitengine/purego"
)

// EGL + GLES + GBM, loaded at runtime with purego.

const (
	eglNone                = 0x3038
	eglExtensions          = 0x3055
	eglWidth               = 0x3057
	eglHeight              = 0x3056
	eglOpenGLESAPI         = 0x30A0
	eglContextMajorVersion = 0x3098
	eglPlatformGBM         = 0x31D7
	eglLinuxDmaBuf         = 0x3270
	eglLinuxDrmFourcc      = 0x3271
	eglImagePreserved      = 0x30D2
	glRenderer             = 0x1F01
	glTexture2D            = 0x0DE1
	glFramebuffer          = 0x8D40
	glColorAttachment0     = 0x8CE0
	glFramebufferComplete  = 0x8CD5
	glBGRAExt              = 0x80E1
	glRGBA                 = 0x1908
	glUnsignedByte         = 0x1401
	glTextureMinFilter     = 0x2801
	glTextureMagFilter     = 0x2800
	glNearest              = 0x2600
	glPackAlignment        = 0x0D05
	glReadFramebuffer      = 0x8CA8
	glDrawFramebuffer      = 0x8CA9
	glColorBufferBit       = 0x4000
	glLinear               = 0x2601
	glRGBA8                = 0x8058
	glCompileStatus        = 0x8B81
	glLinkStatus           = 0x8B82
	glInfoLogLength        = 0x8B84
	glVertexShader         = 0x8B31
	glFragmentShader       = 0x8B30
	glArrayBuffer          = 0x8892
	glStaticDraw           = 0x88E4
	glFloat                = 0x1406
	glTriangleStrip        = 0x0005
	glBlend                = 0x0BE2
	glOne                  = 1
	glOneMinusSrcAlpha     = 0x0303
	glTexture0             = 0x84C0
	glTextureWrapS         = 0x2802
	glTextureWrapT         = 0x2803
	glClampToEdge          = 0x812F
)

// Per-plane dma-buf attributes: fd, offset, pitch, modifier lo, modifier hi.
var eglPlaneAttrs = [4][5]int32{
	{0x3272, 0x3273, 0x3274, 0x3443, 0x3444},
	{0x3275, 0x3276, 0x3277, 0x3445, 0x3446},
	{0x3278, 0x3279, 0x327A, 0x3447, 0x3448},
	{0x3440, 0x3441, 0x3442, 0x3449, 0x344A},
}

var (
	eglOnce sync.Once
	eglErr  error

	gbmCreateDevice  func(fd int) uintptr
	gbmDeviceDestroy func(dev uintptr)

	eglGetProcAddress        func(name string) uintptr
	eglGetPlatformDisplayEXT func(platform uint32, native uintptr, attrs unsafe.Pointer) uintptr
	eglInitialize            func(dpy uintptr, major, minor *int32) uint32
	eglTerminate             func(dpy uintptr) uint32
	eglQueryString           func(dpy uintptr, name int32) string
	eglBindAPI               func(api uint32) uint32
	eglCreateContext         func(dpy, config, share uintptr, attrs *int32) uintptr
	eglDestroyContext        func(dpy, ctx uintptr) uint32
	eglMakeCurrent           func(dpy, draw, read, ctx uintptr) uint32
	eglGetError              func() int32
	eglCreateImageKHR        func(dpy, ctx uintptr, target uint32, buf uintptr, attrs *int32) uintptr
	eglDestroyImageKHR       func(dpy, img uintptr) uint32

	glEGLImageTargetTexture2DOES func(target uint32, img uintptr)
	glGenTextures                func(n int32, ids *uint32)
	glDeleteTextures             func(n int32, ids *uint32)
	glBindTexture                func(target, id uint32)
	glTexParameteri              func(target, name uint32, v int32)
	glGenFramebuffers            func(n int32, ids *uint32)
	glDeleteFramebuffers         func(n int32, ids *uint32)
	glBindFramebuffer            func(target, id uint32)
	glFramebufferTexture2D       func(target, attach, textarget, tex uint32, level int32)
	glCheckFramebufferStatus     func(target uint32) uint32
	glFinish                     func()
	glPixelStorei                func(name uint32, v int32)
	glReadPixels                 func(x, y, w, h int32, format, typ uint32, px unsafe.Pointer)
	glGetString                  func(uint32) string
	glGetError                   func() uint32
	glBlitFramebuffer            func(sx0, sy0, sx1, sy1, dx0, dy0, dx1, dy1 int32, mask, filter uint32)
	glTexStorage2D               func(target uint32, levels int32, format uint32, w, h int32)
	glTexImage2D                 func(target uint32, level int32, internalFormat int32, w, h int32, border int32, format, typ uint32, pixels unsafe.Pointer)
	glCreateShader               func(typ uint32) uint32
	glShaderSource               func(shader uint32, count int32, strs unsafe.Pointer, lengths *int32)
	glCompileShader              func(shader uint32)
	glGetShaderiv                func(shader, pname uint32, out *int32)
	glGetShaderInfoLog           func(shader uint32, maxLen int32, outLen *int32, log unsafe.Pointer)
	glDeleteShader               func(shader uint32)
	glCreateProgram              func() uint32
	glAttachShader               func(program, shader uint32)
	glLinkProgram                func(program uint32)
	glGetProgramiv               func(program, pname uint32, out *int32)
	glGetProgramInfoLog          func(program uint32, maxLen int32, outLen *int32, log unsafe.Pointer)
	glDeleteProgram              func(program uint32)
	glUseProgram                 func(program uint32)
	glGetAttribLocation          func(program uint32, name string) int32
	glGetUniformLocation         func(program uint32, name string) int32
	glUniform1i                  func(location int32, v int32)
	glUniform2f                  func(location int32, x, y float32)
	glGenBuffers                 func(n int32, ids *uint32)
	glDeleteBuffers              func(n int32, ids *uint32)
	glBindBuffer                 func(target, id uint32)
	glBufferData                 func(target uint32, size int32, data unsafe.Pointer, usage uint32)
	glVertexAttribPointer        func(index uint32, size int32, typ uint32, normalized uint8, stride int32, data unsafe.Pointer)
	glEnableVertexAttribArray    func(index uint32)
	glDrawArrays                 func(mode uint32, first, count int32)
	glViewport                   func(x, y, w, h int32)
	glEnable                     func(cap uint32)
	glDisable                    func(cap uint32)
	glBlendFunc                  func(src, dst uint32)
	glActiveTexture              func(tex uint32)
	glClearColor                 func(r, g, b, a float32)
	glClear                      func(mask uint32)
)

func loadEGL() error {
	eglOnce.Do(func() {
		gbm, err := purego.Dlopen("libgbm.so.1", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			eglErr = fmt.Errorf("libgbm.so.1: %w", err)
			return
		}
		egl, err := purego.Dlopen("libEGL.so.1", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			eglErr = fmt.Errorf("libEGL.so.1: %w", err)
			return
		}
		gles, err := purego.Dlopen("libGLESv2.so.2", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			eglErr = fmt.Errorf("libGLESv2.so.2: %w", err)
			return
		}
		purego.RegisterLibFunc(&gbmCreateDevice, gbm, "gbm_create_device")
		purego.RegisterLibFunc(&gbmDeviceDestroy, gbm, "gbm_device_destroy")

		purego.RegisterLibFunc(&eglGetProcAddress, egl, "eglGetProcAddress")
		purego.RegisterLibFunc(&eglInitialize, egl, "eglInitialize")
		purego.RegisterLibFunc(&eglTerminate, egl, "eglTerminate")
		purego.RegisterLibFunc(&eglQueryString, egl, "eglQueryString")
		purego.RegisterLibFunc(&eglBindAPI, egl, "eglBindAPI")
		purego.RegisterLibFunc(&eglCreateContext, egl, "eglCreateContext")
		purego.RegisterLibFunc(&eglDestroyContext, egl, "eglDestroyContext")
		purego.RegisterLibFunc(&eglMakeCurrent, egl, "eglMakeCurrent")
		purego.RegisterLibFunc(&eglGetError, egl, "eglGetError")

		ext := map[string]any{
			"eglGetPlatformDisplayEXT":     &eglGetPlatformDisplayEXT,
			"eglCreateImageKHR":            &eglCreateImageKHR,
			"eglDestroyImageKHR":           &eglDestroyImageKHR,
			"glEGLImageTargetTexture2DOES": &glEGLImageTargetTexture2DOES,
		}
		for name, fn := range ext {
			addr := eglGetProcAddress(name)
			if addr == 0 {
				eglErr = fmt.Errorf("EGL is missing %s", name)
				return
			}
			purego.RegisterFunc(fn, addr)
		}

		purego.RegisterLibFunc(&glGenTextures, gles, "glGenTextures")
		purego.RegisterLibFunc(&glDeleteTextures, gles, "glDeleteTextures")
		purego.RegisterLibFunc(&glBindTexture, gles, "glBindTexture")
		purego.RegisterLibFunc(&glTexParameteri, gles, "glTexParameteri")
		purego.RegisterLibFunc(&glGenFramebuffers, gles, "glGenFramebuffers")
		purego.RegisterLibFunc(&glDeleteFramebuffers, gles, "glDeleteFramebuffers")
		purego.RegisterLibFunc(&glBindFramebuffer, gles, "glBindFramebuffer")
		purego.RegisterLibFunc(&glFramebufferTexture2D, gles, "glFramebufferTexture2D")
		purego.RegisterLibFunc(&glCheckFramebufferStatus, gles, "glCheckFramebufferStatus")
		purego.RegisterLibFunc(&glFinish, gles, "glFinish")
		purego.RegisterLibFunc(&glPixelStorei, gles, "glPixelStorei")
		purego.RegisterLibFunc(&glReadPixels, gles, "glReadPixels")
		purego.RegisterLibFunc(&glGetString, gles, "glGetString")
		purego.RegisterLibFunc(&glGetError, gles, "glGetError")
		purego.RegisterLibFunc(&glBlitFramebuffer, gles, "glBlitFramebuffer")
		purego.RegisterLibFunc(&glTexStorage2D, gles, "glTexStorage2D")
		purego.RegisterLibFunc(&glTexImage2D, gles, "glTexImage2D")
		purego.RegisterLibFunc(&glCreateShader, gles, "glCreateShader")
		purego.RegisterLibFunc(&glShaderSource, gles, "glShaderSource")
		purego.RegisterLibFunc(&glCompileShader, gles, "glCompileShader")
		purego.RegisterLibFunc(&glGetShaderiv, gles, "glGetShaderiv")
		purego.RegisterLibFunc(&glGetShaderInfoLog, gles, "glGetShaderInfoLog")
		purego.RegisterLibFunc(&glDeleteShader, gles, "glDeleteShader")
		purego.RegisterLibFunc(&glCreateProgram, gles, "glCreateProgram")
		purego.RegisterLibFunc(&glAttachShader, gles, "glAttachShader")
		purego.RegisterLibFunc(&glLinkProgram, gles, "glLinkProgram")
		purego.RegisterLibFunc(&glGetProgramiv, gles, "glGetProgramiv")
		purego.RegisterLibFunc(&glGetProgramInfoLog, gles, "glGetProgramInfoLog")
		purego.RegisterLibFunc(&glDeleteProgram, gles, "glDeleteProgram")
		purego.RegisterLibFunc(&glUseProgram, gles, "glUseProgram")
		purego.RegisterLibFunc(&glGetAttribLocation, gles, "glGetAttribLocation")
		purego.RegisterLibFunc(&glGetUniformLocation, gles, "glGetUniformLocation")
		purego.RegisterLibFunc(&glUniform1i, gles, "glUniform1i")
		purego.RegisterLibFunc(&glUniform2f, gles, "glUniform2f")
		purego.RegisterLibFunc(&glGenBuffers, gles, "glGenBuffers")
		purego.RegisterLibFunc(&glDeleteBuffers, gles, "glDeleteBuffers")
		purego.RegisterLibFunc(&glBindBuffer, gles, "glBindBuffer")
		purego.RegisterLibFunc(&glBufferData, gles, "glBufferData")
		purego.RegisterLibFunc(&glVertexAttribPointer, gles, "glVertexAttribPointer")
		purego.RegisterLibFunc(&glEnableVertexAttribArray, gles, "glEnableVertexAttribArray")
		purego.RegisterLibFunc(&glDrawArrays, gles, "glDrawArrays")
		purego.RegisterLibFunc(&glViewport, gles, "glViewport")
		purego.RegisterLibFunc(&glEnable, gles, "glEnable")
		purego.RegisterLibFunc(&glDisable, gles, "glDisable")
		purego.RegisterLibFunc(&glBlendFunc, gles, "glBlendFunc")
		purego.RegisterLibFunc(&glActiveTexture, gles, "glActiveTexture")
		purego.RegisterLibFunc(&glClearColor, gles, "glClearColor")
		purego.RegisterLibFunc(&glClear, gles, "glClear")
	})
	return eglErr
}

// eglGPU is a surfaceless GLES 3 context on one DRM device, made current on
// the calling (locked) thread.
type eglGPU struct {
	gbm uintptr
	dpy uintptr
	ctx uintptr
}

func newEGLGPU(renderFD int) (*eglGPU, error) {
	if err := loadEGL(); err != nil {
		return nil, err
	}
	g := &eglGPU{}
	if g.gbm = gbmCreateDevice(renderFD); g.gbm == 0 {
		return nil, fmt.Errorf("gbm_create_device failed")
	}
	if g.dpy = eglGetPlatformDisplayEXT(eglPlatformGBM, g.gbm, nil); g.dpy == 0 {
		g.destroy()
		return nil, fmt.Errorf("eglGetPlatformDisplay(GBM) failed: 0x%x", eglGetError())
	}
	var maj, min int32
	if eglInitialize(g.dpy, &maj, &min) == 0 {
		g.dpy = 0
		g.destroy()
		return nil, fmt.Errorf("eglInitialize failed: 0x%x", eglGetError())
	}
	exts := eglQueryString(g.dpy, eglExtensions)
	for _, want := range []string{"EGL_EXT_image_dma_buf_import_modifiers", "EGL_KHR_surfaceless_context", "EGL_KHR_no_config_context"} {
		if !strings.Contains(exts, want) {
			g.destroy()
			return nil, fmt.Errorf("EGL display lacks %s", want)
		}
	}
	eglBindAPI(eglOpenGLESAPI)
	attrs := []int32{eglContextMajorVersion, 3, eglNone}
	if g.ctx = eglCreateContext(g.dpy, 0, 0, &attrs[0]); g.ctx == 0 {
		g.destroy()
		return nil, fmt.Errorf("eglCreateContext failed: 0x%x", eglGetError())
	}
	if eglMakeCurrent(g.dpy, 0, 0, g.ctx) == 0 {
		g.destroy()
		return nil, fmt.Errorf("eglMakeCurrent failed: 0x%x", eglGetError())
	}
	return g, nil
}

// EGL retains the imported storage independently of the borrowed descriptors.
func (g *eglGPU) importDMA(fb *frame.DMA) (uintptr, error) {
	attrs := []int32{
		eglWidth, int32(fb.Width),
		eglHeight, int32(fb.Height),
		eglLinuxDrmFourcc, int32(fb.FourCC),
		eglImagePreserved, 1,
	}
	for i, plane := range fb.Planes {
		a := eglPlaneAttrs[i]
		attrs = append(attrs, a[0], int32(plane.FD), a[1], int32(plane.Offset), a[2], int32(plane.Stride))
		if fb.HasModifier {
			attrs = append(attrs, a[3], int32(uint32(fb.Modifier)), a[4], int32(uint32(fb.Modifier>>32)))
		}
	}
	attrs = append(attrs, eglNone)
	img := eglCreateImageKHR(g.dpy, 0, eglLinuxDmaBuf, 0, &attrs[0])
	if img == 0 {
		return 0, fmt.Errorf("eglCreateImage(dma-buf, fourcc 0x%x, modifier 0x%x) failed: 0x%x", fb.FourCC, fb.Modifier, eglGetError())
	}
	return img, nil
}

func (g *eglGPU) destroy() {
	if g.dpy != 0 {
		eglMakeCurrent(g.dpy, 0, 0, 0)
		if g.ctx != 0 {
			eglDestroyContext(g.dpy, g.ctx)
		}
		eglTerminate(g.dpy)
	}
	if g.gbm != 0 {
		gbmDeviceDestroy(g.gbm)
	}
}

const overlayVertexShader = `#version 300 es
precision highp float;
in vec2 position;
uniform vec2 targetSize;
uniform vec2 cursorPos;
uniform vec2 cursorSize;
out vec2 texUV;
void main() {
	vec2 p = cursorPos + position * cursorSize;
	texUV = position;
	gl_Position = vec4(p / targetSize * 2.0 - 1.0, 0.0, 1.0);
}`

const overlayFragmentShader = `#version 300 es
precision highp float;
in vec2 texUV;
uniform sampler2D cursorTex;
out vec4 outColor;
void main() {
	outColor = texture(cursorTex, texUV);
}`

func compileGLShader(typ uint32, src string) (uint32, error) {
	sh := glCreateShader(typ)
	if sh == 0 {
		return 0, fmt.Errorf("glCreateShader failed")
	}
	buf := append([]byte(src), 0)
	p := unsafe.Pointer(&buf[0])
	glShaderSource(sh, 1, unsafe.Pointer(&p), nil)
	glCompileShader(sh)
	var ok int32
	glGetShaderiv(sh, glCompileStatus, &ok)
	if ok != 0 {
		return sh, nil
	}
	logbuf := make([]byte, 1024)
	var n int32
	glGetShaderInfoLog(sh, int32(len(logbuf)), &n, unsafe.Pointer(&logbuf[0]))
	glDeleteShader(sh)
	return 0, fmt.Errorf("shader compile failed: %s", strings.TrimRight(string(logbuf[:max(0, int(n)-1)]), "\x00"))
}

func newGLOverlay() (*glOverlay, error) {
	vs, err := compileGLShader(glVertexShader, overlayVertexShader)
	if err != nil {
		return nil, err
	}
	defer glDeleteShader(vs)
	fs, err := compileGLShader(glFragmentShader, overlayFragmentShader)
	if err != nil {
		return nil, err
	}
	defer glDeleteShader(fs)
	program := glCreateProgram()
	glAttachShader(program, vs)
	glAttachShader(program, fs)
	glLinkProgram(program)
	var ok int32
	glGetProgramiv(program, glLinkStatus, &ok)
	if ok == 0 {
		logbuf := make([]byte, 1024)
		var n int32
		glGetProgramInfoLog(program, int32(len(logbuf)), &n, unsafe.Pointer(&logbuf[0]))
		glDeleteProgram(program)
		return nil, fmt.Errorf("overlay shader link failed: %s", strings.TrimRight(string(logbuf[:max(0, int(n)-1)]), "\x00"))
	}
	o := &glOverlay{
		program:    program,
		position:   uint32(glGetAttribLocation(program, "position")),
		targetSize: glGetUniformLocation(program, "targetSize"),
		cursorPos:  glGetUniformLocation(program, "cursorPos"),
		cursorSize: glGetUniformLocation(program, "cursorSize"),
		cursorTex:  glGetUniformLocation(program, "cursorTex"),
	}
	verts := []float32{0, 0, 1, 0, 0, 1, 1, 1}
	glGenBuffers(1, &o.vbo)
	glBindBuffer(glArrayBuffer, o.vbo)
	glBufferData(glArrayBuffer, int32(len(verts)*4), unsafe.Pointer(&verts[0]), glStaticDraw)
	return o, nil
}

// glOverlay alpha-blends a premultiplied cursor texture into the current draw
// framebuffer. Screen coordinates are top-left relative, matching the inverted
// GL orientation of the imported scanout.
type glOverlay struct {
	program, vbo                      uint32
	position                          uint32
	targetSize, cursorPos, cursorSize int32
	cursorTex                         int32
}

func (o *glOverlay) draw(tex uint32, x, y, w, h, targetW, targetH float32) {
	glViewport(0, 0, int32(targetW), int32(targetH))
	glUseProgram(o.program)
	glUniform2f(o.targetSize, targetW, targetH)
	glUniform2f(o.cursorPos, x, y)
	glUniform2f(o.cursorSize, w, h)
	glUniform1i(o.cursorTex, 0)
	glActiveTexture(glTexture0)
	glBindTexture(glTexture2D, tex)
	glEnable(glBlend)
	glBlendFunc(glOne, glOneMinusSrcAlpha)
	glBindBuffer(glArrayBuffer, o.vbo)
	glVertexAttribPointer(o.position, 2, glFloat, 0, 0, nil)
	glEnableVertexAttribArray(o.position)
	glDrawArrays(glTriangleStrip, 0, 4)
	glDisable(glBlend)
}

func (o *glOverlay) destroy() {
	if o == nil {
		return
	}
	if o.vbo != 0 {
		glDeleteBuffers(1, &o.vbo)
	}
	if o.program != 0 {
		glDeleteProgram(o.program)
	}
}
