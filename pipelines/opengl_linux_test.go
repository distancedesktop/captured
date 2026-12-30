//go:build linux

package pipelines

import (
	"os"
	"runtime"
	"syscall"
	"testing"

	"distancedesktop/captured/frame"
)

func TestGLOverlayComposite(t *testing.T) {
	if os.Getenv("CAPTURED_TEST_GPU") == "" {
		t.Skip("set CAPTURED_TEST_GPU=1 to run on a DRM render node")
	}
	f, err := os.OpenFile("/dev/dri/renderD128", os.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Skipf("no usable DRM render node: %v", err)
	}
	defer f.Close()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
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
	gproc := &glProcessor{overlay: overlay, w: 8, h: 8, format: glRGBA, dst: target}
	defer func() { glDeleteTextures(1, &gproc.cursor) }()
	glBindFramebuffer(glFramebuffer, target.fbo)
	glClearColor(200.0/255.0, 0, 0, 1)
	glClear(glColorBufferBit)
	if err := gproc.drawCursor(&frame.Cursor{X: 1, Y: 1, Width: 2, Height: 2, RGBA: rgba}, 4, 4); err != nil {
		t.Fatal(err)
	}
	if e := glGetError(); e != 0 {
		t.Fatalf("GL error 0x%x", e)
	}
	px := make([]byte, 8*8*4)
	if err := gproc.readback(px, 32); err != nil {
		t.Fatal(err)
	}
	at := func(x, y int) (byte, byte, byte, byte) {
		i := (y*8 + x) * 4
		return px[i+2], px[i+1], px[i], px[i+3]
	}
	r, g, b, a := at(5, 5)
	if r < 220 || r > 224 || g != 0 || b != 0 || a != 255 {
		t.Fatalf("cursor pixel = (%d,%d,%d,%d), want premultiplied red blend", r, g, b, a)
	}
	r, _, b, _ = at(1, 1)
	if r != 200 || b != 0 {
		t.Fatalf("background pixel = red %d blue %d, want 200/0", r, b)
	}
}

func TestSoftwareRenderer(t *testing.T) {
	for name, want := range map[string]bool{"llvmpipe (LLVM 22.1.2, 256 bits)": true, "softpipe": true, "NVIDIA": false, "AMD Radeon": false} {
		if softwareRenderer(name) != want {
			t.Errorf("renderer %q", name)
		}
	}
}
