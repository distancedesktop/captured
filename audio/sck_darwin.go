//go:build darwin

package audio

/*
#cgo darwin LDFLAGS: -framework ScreenCaptureKit -framework CoreMedia -framework Foundation
#include "capsckaudio_darwin.h"
#include <stdlib.h>
*/
import "C"

import (
	"errors"
	"fmt"
	"sync/atomic"
	"time"
	"unsafe"
)

// macOS: ScreenCaptureKit captures the system mix (capturesAudio, with this
// process's own audio excluded). It has no per-device choice: audio.device
// must be "" or "system". The stream is separate from the video one, so a
// video restart or a different video display never interrupts it. Needs macOS
// 13 and the same Screen Recording permission as video.

const (
	sckRate   = 48000
	sckSystem = "system"
	// A SCStream audio buffer is about 10-20 ms; this holds far more.
	sckBufFrames = 16384
)

type sckSource struct {
	h       unsafe.Pointer
	buf     []byte
	stopped atomic.Bool
}

func open(device string) (Source, error) {
	if device != "" && device != sckSystem {
		return nil, fmt.Errorf("ScreenCaptureKit captures the system audio mix only; audio.device must be \"\" or %q, not %q", sckSystem, device)
	}
	errbuf := make([]byte, 256)
	h := C.cap_sckaudio_start(sckRate, (*C.char)(unsafe.Pointer(&errbuf[0])), C.int(len(errbuf)))
	if h == nil {
		return nil, errors.New(C.GoString((*C.char)(unsafe.Pointer(&errbuf[0]))))
	}
	return &sckSource{h: h, buf: make([]byte, sckBufFrames*2*4)}, nil
}

func devices() ([]Device, error) {
	return []Device{{Name: sckSystem, Description: "System audio (ScreenCaptureKit)", Default: true, Loopback: true}}, nil
}

func (s *sckSource) Format() Format { return Format{Rate: sckRate, Channels: 2, Float: true} }
func (s *sckSource) Device() string { return sckSystem }
func (s *sckSource) Interrupt()     { s.stopped.Store(true) }

func (s *sckSource) Read() (Chunk, error) {
	errbuf := make([]byte, 256)
	for {
		if s.stopped.Load() {
			return Chunk{}, ErrInterrupted
		}
		var frames C.int
		var age C.double
		ret := C.cap_sckaudio_read(s.h, unsafe.Pointer(&s.buf[0]), C.int(len(s.buf)), 100, &frames, &age,
			(*C.char)(unsafe.Pointer(&errbuf[0])), C.int(len(errbuf)))
		switch {
		case ret == 1:
			continue
		case ret < 0:
			return Chunk{}, errors.New(C.GoString((*C.char)(unsafe.Pointer(&errbuf[0]))))
		}
		// age is how long ago, on the host clock, the buffer was timestamped;
		// the Go monotonic clock ticks at the same rate.
		captured := time.Now().Add(-time.Duration(float64(age) * float64(time.Second)))
		return Chunk{Data: s.buf[:int(frames)*8], Frames: int(frames), Captured: captured}, nil
	}
}

func (s *sckSource) Close() error {
	C.cap_sckaudio_stop(s.h)
	s.h = nil
	return nil
}
