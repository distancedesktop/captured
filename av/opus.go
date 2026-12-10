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
//
// Time is kept by counting 48 kHz samples. A segment starts at origin (µs, the
// capture time of its first sample) and runs until a discontinuity. The
// encoder delays its input by delay samples, so the packet that starts at
// stream position p holds captured audio from p-delay on: that is its pts. The
// first packet of a segment holds only the audio from origin on, and is
// stamped origin.
type OpusEncoder struct {
	e       C.cap_opus
	Name    string
	cfg     OpusConfig
	frameSz int // samples per send to the encoder (a divisor of opusPacket)
	delay   int // encoder delay, samples
	started bool
	origin  int64 // µs, capture time of the segment's first sample
	fed     int64 // captured samples accepted in this segment
	queued  int   // samples in the FIFO, not yet sent
	out     int64 // stream samples emitted as packets in this segment
	last    int64 // pts of the last packet emitted, valid when sent
	sent    bool
}

const opusPacket = OpusRate / 50 // samples in one 20 ms packet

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
	// libopus: 20 ms frames. The native encoder ignores these and buffers up to
	// opus_delay ms of frames per packet, so ask for exactly 20.
	opts := map[string]string{"application": "audio", "frame_duration": "20", "vbr": "constrained", "opus_delay": "20"}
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
	// libopus takes a whole 20 ms packet per frame; the native encoder takes
	// 2.5 ms frames and groups them into packets itself. Either way the output
	// packets must be 20 ms: that is checked on every packet (drain).
	enc.frameSz = int(enc.e.frame_size)
	enc.delay = int(enc.e.delay)
	if enc.frameSz <= 0 || opusPacket%enc.frameSz != 0 || enc.delay < 0 || enc.delay >= opusPacket {
		C.cap_opus_close(&enc.e)
		return nil, fmt.Errorf("%s: unusable frame size %d / delay %d", name, enc.frameSz, enc.delay)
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
// completes. Packet pts is the capture time of the first captured sample in the
// packet (see OpusEncoder).
//
// Samples are placed by counting. pts only matters when it disagrees with
// the count by more than half a packet:
//   - pts is later (a gap): the partial packet is padded with silence and sent,
//     and a new segment starts at pts.
//   - pts is earlier (the device clock runs fast, or a burst): the overlapping
//     start of pcm is dropped, so packets never move backwards or overlap.
//
// Either way packet pts is strictly increasing, and a new segment never starts
// before the previous packet's 20 ms are over.
func (e *OpusEncoder) Encode(pcm []byte, pts int64, emit func(Packet) error) error {
	fs := e.cfg.Channels * e.cfg.Format.Size()
	nb := len(pcm) / fs
	if nb == 0 {
		return nil
	}
	if e.started {
		expect := e.origin + e.fed*1_000_000/OpusRate
		switch {
		case expect-pts > OpusFrameUs/2:
			drop := int((expect - pts) * int64(e.cfg.Rate) / 1_000_000)
			if drop >= nb {
				return nil
			}
			pcm, nb = pcm[drop*fs:], nb-drop
		case pts-expect > OpusFrameUs/2:
			if err := e.endSegment(emit); err != nil {
				return err
			}
		}
	}
	if !e.started {
		e.origin, e.started, e.fed, e.out = pts, true, 0, 0
		if e.sent && e.origin < e.last+OpusFrameUs {
			e.origin = e.last + OpusFrameUs
		}
	}
	n := C.cap_opus_write(&e.e, (*C.uint8_t)(unsafe.Pointer(&pcm[0])), C.int(nb))
	if n < 0 {
		return avErr("opus convert", n)
	}
	e.queued += int(n)
	e.fed += int64(n)
	return e.drain(emit)
}

// endSegment pads the partial packet with silence, sends everything and
// leaves the encoder ready for a segment at a new time.
func (e *OpusEncoder) endSegment(emit func(Packet) error) error {
	if pad := int((opusPacket - e.fed%opusPacket) % opusPacket); pad > 0 {
		if ret := C.cap_opus_pad(&e.e, C.int(pad)); ret < 0 {
			return avErr("opus pad", ret)
		}
		e.queued += pad
	}
	if err := e.drain(emit); err != nil {
		return err
	}
	e.started = false
	return nil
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
		e.queued -= e.frameSz
		for {
			r := C.cap_opus_recv(&e.e)
			if r < 0 {
				return avErr("opus encode", r)
			}
			if r == 0 {
				break
			}
			p := e.e.pkt
			if d := int64(p.duration); d != 0 && d != opusPacket {
				return fmt.Errorf("%s: packet of %d samples, want %d", e.Name, d, opusPacket)
			}
			pts := e.origin
			if e.out > 0 {
				pts += (e.out - int64(e.delay)) * 1_000_000 / OpusRate
			}
			e.out += opusPacket
			if e.sent && pts <= e.last {
				pts = e.last + 1
			}
			e.last, e.sent = pts, true
			pk := Packet{
				Data: unsafe.Slice((*byte)(unsafe.Pointer(p.data)), int(p.size)),
				PTS:  pts,
				Key:  true,
			}
			if err := emit(pk); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *OpusEncoder) Close() { C.cap_opus_close(&e.e) }
