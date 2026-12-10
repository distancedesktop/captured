package av

/*
#include "opus.h"
#include <stdlib.h>
*/
import "C"

import (
	"errors"
	"fmt"
	"unsafe"
)

const (
	OpusRate    = 48000
	OpusFrameUs = 20000 // every packet carries 20 ms
)

// SampleFormat is the layout of the PCM handed to OpusEncoder.Encode.
type SampleFormat int

const (
	S16 SampleFormat = iota // interleaved int16, native endian
	F32                     // interleaved float32, native endian
)

func (f SampleFormat) Size() int {
	if f == F32 {
		return 4
	}
	return 2
}

// OpusConfig describes the PCM going in; what comes out is always 48 kHz
// stereo Opus in 20 ms packets.
type OpusConfig struct {
	Encoder  string // "" or "auto": libopus, or the native opus encoder when libopus is missing
	Bitrate  int64  // bits per second, 0: 128000
	Rate     int    // capture sample rate
	Channels int    // capture channels, resampled/downmixed/upmixed to 2
	Format   SampleFormat
	Options  map[string]string
}

// OpusEncoder resamples and converts PCM and encodes it as Opus. libopus
// reads its bitrate once at open, so a new bitrate means a new encoder.
type OpusEncoder struct {
	e       C.cap_opus
	Name    string
	cfg     OpusConfig
	frameSz int
	started bool
	next    int64   // pts (µs) of the first queued, unsent sample
	queued  int     // samples queued but not yet sent
	pts     []int64 // pts of frames sent and not yet received
}

// OpusEncoders lists the Opus encoders this libav build has, best first.
func OpusEncoders() []string {
	var out []string
	for _, n := range []string{"libopus", "opus"} {
		if Available(n) {
			out = append(out, n)
		}
	}
	return out
}

// OpenOpus opens an Opus encoder for the given input.
func OpenOpus(cfg OpusConfig) (*OpusEncoder, error) {
	if cfg.Rate <= 0 || cfg.Channels <= 0 {
		return nil, fmt.Errorf("bad audio input %d Hz %d channels", cfg.Rate, cfg.Channels)
	}
	if cfg.Bitrate <= 0 {
		cfg.Bitrate = 128_000
	}
	names := []string{cfg.Encoder}
	if cfg.Encoder == "" || cfg.Encoder == "auto" {
		names = OpusEncoders()
	}
	if len(names) == 0 {
		return nil, errors.New("this libav build has no Opus encoder (libopus or opus)")
	}
	var errs []error
	for _, name := range names {
		e, err := openOpus(name, cfg)
		if err == nil {
			return e, nil
		}
		errs = append(errs, err)
	}
	return nil, errors.Join(errs...)
}

func openOpus(name string, cfg OpusConfig) (*OpusEncoder, error) {
	opts := map[string]string{"application": "audio", "frame_duration": "20", "vbr": "constrained"}
	for k, v := range cfg.Options {
		opts[k] = v
	}
	var dict *C.AVDictionary
	for k, v := range opts {
		ck, cv := C.CString(k), C.CString(v)
		C.av_dict_set(&dict, ck, cv, 0)
		C.free(unsafe.Pointer(ck))
		C.free(unsafe.Pointer(cv))
	}
	defer C.av_dict_free(&dict)
	enc := &OpusEncoder{Name: name, cfg: cfg}
	cn := C.CString(name)
	defer C.free(unsafe.Pointer(cn))
	ret := C.cap_opus_open(&enc.e, cn, C.int(cfg.Rate), C.int(cfg.Channels), C.int(cfg.Format), C.int64_t(cfg.Bitrate), &dict)
	if ret < 0 {
		C.cap_opus_close(&enc.e)
		return nil, avErr(name, ret)
	}
	enc.frameSz = int(enc.e.frame_size)
	if enc.frameSz*1000000/OpusRate != OpusFrameUs {
		C.cap_opus_close(&enc.e)
		return nil, fmt.Errorf("%s: frame size is %d samples, want %d", name, enc.frameSz, OpusRate/50)
	}
	return enc, nil
}

// Extradata is the OpusHead the encoder produced (RFC 7845 section 5.1).
func (e *OpusEncoder) Extradata() []byte {
	c := e.e.ctx
	if c == nil || c.extradata == nil || c.extradata_size <= 0 {
		return nil
	}
	return C.GoBytes(unsafe.Pointer(c.extradata), c.extradata_size)
}

// Encode queues pcm (whole sample frames in the input format) whose first
// sample was captured at pts µs, and calls emit for every packet that
// completes. Packet pts is the capture time of the packet's first sample.
//
// pts only matters when it isn't contiguous with the previous chunk, which the
// caller's clock smoothing keeps rare. If the previous chunk ends in a partial
// packet and pts has jumped by more than half a packet, that packet is padded
// with silence and sent, and the new chunk starts a new packet at pts.
// (Otherwise pts is only a check: packets follow one another exactly 20 ms
// apart.)
func (e *OpusEncoder) Encode(pcm []byte, pts int64, emit func(Packet) error) error {
	fs := e.cfg.Channels * e.cfg.Format.Size()
	nb := len(pcm) / fs
	if nb == 0 {
		return nil
	}
	// Packet times run on an exact 20 ms grid from the last restart. Capture
	// times that agree with the grid to within half a packet only confirm it,
	// so packet spacing stays exact; a bigger difference is a discontinuity
	// (or accumulated clock drift) and starts a new grid at pts.
	expect := e.next + int64(e.queued)*1_000_000/OpusRate
	if !e.started || pts-expect > OpusFrameUs/2 || expect-pts > OpusFrameUs/2 {
		if e.queued > 0 {
			if ret := C.cap_opus_pad(&e.e); ret < 0 {
				return avErr("opus pad", ret)
			}
			e.queued = int(C.cap_opus_queued(&e.e))
			if err := e.drain(emit); err != nil {
				return err
			}
		}
		e.next, e.started = pts, true
	}
	n := C.cap_opus_write(&e.e, (*C.uint8_t)(unsafe.Pointer(&pcm[0])), C.int(nb))
	if n < 0 {
		return avErr("opus convert", n)
	}
	e.queued += int(n)
	return e.drain(emit)
}

// drain sends every whole frame that is queued and emits what comes back.
func (e *OpusEncoder) drain(emit func(Packet) error) error {
	for e.queued >= e.frameSz {
		ret := C.cap_opus_send(&e.e)
		if ret < 0 {
			return avErr("opus encode", ret)
		}
		if ret == 0 {
			break
		}
		e.pts = append(e.pts, e.next)
		e.next += OpusFrameUs
		e.queued -= e.frameSz
		for {
			r := C.cap_opus_recv(&e.e)
			if r < 0 {
				return avErr("opus encode", r)
			}
			if r == 0 {
				break
			}
			if len(e.pts) == 0 {
				return errors.New("opus encoder produced a packet with no input")
			}
			p := e.e.pkt
			// One packet per frame, in order, so the packet's time is the
			// time of the frame it came from. libav's own pts would be shifted
			// by the encoder delay, which the decoder skips (OpusHead pre-skip).
			pk := Packet{
				Data: unsafe.Slice((*byte)(unsafe.Pointer(p.data)), int(p.size)),
				PTS:  e.pts[0],
				Key:  true,
			}
			e.pts = e.pts[1:]
			if err := emit(pk); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *OpusEncoder) Close() { C.cap_opus_close(&e.e) }
