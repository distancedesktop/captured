//go:build linux && cgo

package pipelines

/*
// Go rejects -fno-strict-overflow from the PipeWire pkg-config metadata.
#cgo CFLAGS: -I/usr/include/pipewire-0.3 -I/usr/include/spa-0.2 -pthread
#cgo LDFLAGS: -lpipewire-0.3
#include <errno.h>
#include <pipewire/pipewire.h>
#include "pw_linux.h"
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"distancedesktop/captured/frame"
)

var initPW sync.Once

type nativePW struct {
	desc                      frame.Description
	mu                        sync.Mutex
	client                    *C.struct_capture_pw
	stop                      func() bool
	first                     *C.struct_capture_image
	busy, closed, interrupted bool
}

func openNativePW(ctx context.Context, node uint32, w, h, fps int) (nativeSource, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if node == 0 || node == ^uint32(0) || w <= 0 || h <= 0 || w > (1<<31-1)/4/h || fps <= 0 || fps > 1<<31-1 {
		return nil, errors.New("invalid PipeWire stream parameters")
	}
	g, err := newNativePW(ctx)
	if err != nil {
		return nil, err
	}
	var im C.struct_capture_image
	res := C.capture_connect(g.client, C.uint32_t(node), C.int(w), C.int(h), C.int(fps))
	if res >= 0 {
		res = C.capture_next(g.client, &im, 1)
	}
	if res < 0 || ctx.Err() != nil {
		g.close()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("PipeWire node %d negotiation or first frame: %w", node, syscall.Errno(-res))
	}
	g.first = &im
	g.desc = frame.Description{Source: "pipewire_mutter", RepeatOnIdle: true, EmbeddedCursor: true, Width: w, Height: h, Memory: frame.CPU, Format: "BGRA"}
	if im.fd >= 0 {
		g.desc.Memory = frame.DMABuf
		g.desc.Format = "AR24"
		if im.opaque != 0 {
			g.desc.Format = "XR24"
		}
	}
	return g, nil
}

func (g *nativePW) size() (int, int)            { return g.desc.Width, g.desc.Height }
func (g *nativePW) describe() frame.Description { return g.desc }

func (g *nativePW) acquire() (*frame.Frame, error) {
	g.mu.Lock()
	if g.closed || g.interrupted {
		g.mu.Unlock()
		return nil, context.Canceled
	}
	if g.busy {
		g.mu.Unlock()
		return nil, errors.New("PipeWire frame still borrowed")
	}
	// Pin the client across both the blocking read and the caller's use.
	g.busy = true
	p, first := g.client, g.first
	g.first = nil
	g.mu.Unlock()
	var im C.struct_capture_image
	if first != nil {
		im = *first
	} else if res := C.capture_next(p, &im, 0); res != 0 {
		g.release()
		if res == C.CAPTURE_IDLE {
			return nil, errIdle
		}
		if res == -C.ECANCELED {
			return nil, context.Canceled
		}
		return nil, fmt.Errorf("PipeWire frame: %w", syscall.Errno(-res))
	}
	w, h := g.size()
	f := &frame.Frame{Description: g.desc, Timestamp: time.Now(), Release: g.release}
	if im.fd >= 0 {
		code := uint32(drmFormatARGB8888)
		if im.opaque != 0 {
			code = drmFormatXRGB8888
		}
		f.DMA = &frame.DMA{Width: w, Height: h, FourCC: code, HasModifier: true, Modifier: uint64(im.modifier), Planes: []frame.Plane{{FD: int(im.fd), Offset: uint32(im.offset), Stride: uint32(im.stride)}}}
	} else {
		f.Pixels = unsafe.Slice((*byte)(unsafe.Pointer(im.pixels)), w*h*4)
		if im.opaque != 0 {
			for i := 3; i < len(f.Pixels); i += 4 {
				f.Pixels[i] = 255
			}
		}
	}
	return f, nil
}

func (g *nativePW) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	C.capture_release(g.client)
	g.busy = false
	if g.closed {
		g.destroy()
	}
}

func (g *nativePW) interrupt() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.interrupted && g.client != nil {
		g.interrupted = true
		C.capture_interrupt(g.client)
	}
}

func (g *nativePW) destroy() {
	C.capture_destroy(g.client)
	g.client = nil
}

func (g *nativePW) close() error {
	g.stop()
	g.interrupt()
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.closed {
		g.closed = true
		if !g.busy {
			g.destroy()
		}
	}
	return nil
}

func newNativePW(ctx context.Context) (*nativePW, error) {
	initPW.Do(func() { C.pw_init(nil, nil) })
	g := &nativePW{client: C.capture_create()}
	if g.client == nil {
		return nil, errors.New("cannot start PipeWire thread loop")
	}
	g.stop = context.AfterFunc(ctx, g.interrupt)
	return g, nil
}
