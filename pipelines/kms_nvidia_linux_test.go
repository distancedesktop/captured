//go:build linux

package pipelines

import (
	"os"
	"syscall"
	"testing"
	"unsafe"
)

func TestNvidiaOverlayComposite(t *testing.T) {
	if os.Getenv("CAPTURED_TEST_GPU") == "" {
		t.Skip("set CAPTURED_TEST_GPU=1 to run on a DRM render node")
	}
	f, err := os.OpenFile("/dev/dri/renderD128", os.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Skipf("no usable DRM render node: %v", err)
	}
	defer f.Close()
	gpu, err := newEGLGPU(int(f.Fd()))
	if err != nil {
		t.Skipf("no usable EGL render node: %v", err)
	}
	defer gpu.destroy()

	overlay, err := newGLOverlay()
	if err != nil {
		t.Fatal(err)
	}
	defer overlay.destroy()
	var target gpuFB
	if err := allocateTargetFB(&target, 8, 8); err != nil {
		t.Fatal(err)
	}
	defer func() { glDeleteFramebuffers(1, &target.fbo); glDeleteTextures(1, &target.tex) }()

	// A 2x2 fully red cursor with premultiplied alpha 100/255.
	rgba := []byte{
		100, 0, 0, 100, 100, 0, 0, 100,
		100, 0, 0, 100, 100, 0, 0, 100,
	}
	var tex uint32
	glGenTextures(1, &tex)
	defer glDeleteTextures(1, &tex)
	glBindTexture(glTexture2D, tex)
	glTexParameteri(glTexture2D, glTextureMinFilter, glNearest)
	glTexParameteri(glTexture2D, glTextureMagFilter, glNearest)
	glTexParameteri(glTexture2D, glTextureWrapS, glClampToEdge)
	glTexParameteri(glTexture2D, glTextureWrapT, glClampToEdge)
	glTexImage2D(glTexture2D, 0, int32(glRGBA8), 2, 2, 0, glRGBA, glUnsignedByte, unsafe.Pointer(&rgba[0]))

	glBindFramebuffer(glFramebuffer, target.fbo)
	glClearColor(200.0/255.0, 0, 0, 1)
	glClear(glColorBufferBit)
	overlay.draw(tex, 1, 1, 2, 2, 8, 8)
	if e := glGetError(); e != 0 {
		t.Fatalf("GL error 0x%x", e)
	}
	px := make([]byte, 8*8*4)
	glReadPixels(0, 0, 8, 8, glRGBA, glUnsignedByte, unsafe.Pointer(&px[0]))
	at := func(x, y int) (byte, byte, byte, byte) {
		i := (y*8 + x) * 4
		return px[i], px[i+1], px[i+2], px[i+3]
	}
	r, g, b, a := at(1, 1)
	if r < 220 || r > 224 || g != 0 || b != 0 || a != 255 {
		t.Fatalf("cursor pixel = (%d,%d,%d,%d), want premultiplied red blend", r, g, b, a)
	}
	r, _, b, _ = at(0, 0)
	if r != 200 || b != 0 {
		t.Fatalf("background pixel = red %d blue %d, want 200/0", r, b)
	}
}
