//go:build windows

package audio

import (
	"errors"
	"fmt"
	"runtime"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows: WASAPI loopback on a render endpoint (the default one, or one
// named by endpoint id or friendly name). The endpoint's shared-mode mix
// format is captured as is (usually float32, 44.1 or 48 kHz, stereo or more)
// and resampled by the encoder.
//
// Loopback delivers nothing while the endpoint is silent. The source fills
// those stretches with silence, timed from the clock, so the stream doesn't
// have holes: that is what the host is playing. Packet times come from the
// QPC position WASAPI reports for each packet.
//
// With audio.device "" the source follows the default only until it changes:
// then Read returns an error and the session ends (audio_stopped); it is not
// reopened automatically.
//
// COM wants one thread for the lifetime of the objects; the caller locks the
// OS thread around open, Read and Close.

var (
	ole32          = windows.NewLazySystemDLL("ole32.dll")
	winmmAudio     = windows.NewLazySystemDLL("winmm.dll")
	kernel32       = windows.NewLazySystemDLL("kernel32.dll")
	procQPC        = kernel32.NewProc("QueryPerformanceCounter")
	procQPF        = kernel32.NewProc("QueryPerformanceFrequency")
	procCoInit     = ole32.NewProc("CoInitializeEx")
	procCoUninit   = ole32.NewProc("CoUninitialize")
	procCoCreate   = ole32.NewProc("CoCreateInstance")
	procCoTaskFree = ole32.NewProc("CoTaskMemFree")
	procPropClear  = ole32.NewProc("PropVariantClear")
	procTimeBegin  = winmmAudio.NewProc("timeBeginPeriod")
	procTimeEnd    = winmmAudio.NewProc("timeEndPeriod")
)

type guid = windows.GUID

func mustGUID(s string) guid {
	g, err := windows.GUIDFromString(s)
	if err != nil {
		panic(err)
	}
	return g
}

var (
	clsidMMDeviceEnumerator = mustGUID("{BCDE0395-E52F-467C-8E3D-C4579291692E}")
	iidIMMDeviceEnumerator  = mustGUID("{A95664D2-9614-4F35-A746-DE8DB63617E6}")
	iidIAudioClient         = mustGUID("{1CB9AD4C-DBFA-4C32-B178-C2F568A703B2}")
	iidIAudioCaptureClient  = mustGUID("{C8ADBD64-E71E-48A0-A4DE-185C395CD317}")
	subtypeFloat            = mustGUID("{00000003-0000-0010-8000-00AA00389B71}")
	subtypePCM              = mustGUID("{00000001-0000-0010-8000-00AA00389B71}")
	// PKEY_Device_FriendlyName
	pkeyFriendlyName = struct {
		fmtid guid
		pid   uint32
	}{mustGUID("{A45C254E-DF1C-4EFD-8020-67D146A850E0}"), 14}
)

const (
	coinitMultithreaded = 0
	clsctxAll           = 0x17
	eRender             = 0
	eConsole            = 0
	deviceStateActive   = 1
	stgmRead            = 0

	audclntShareShared   = 0
	streamflagsLoopback  = 0x00020000
	bufferflagsSilent    = 0x2
	waveFormatIEEEFloat  = 3
	waveFormatPCM        = 1
	waveFormatExtensible = 0xFFFE
	vtLPWSTR             = 31

	// IUnknown 0-2. IMMDeviceEnumerator.
	vEnumEnumAudioEndpoints           = 3
	vEnumGetDefaultAudioEnd           = 4
	vEnumGetDevice                    = 5
	vCollGetCount                     = 3
	vCollItem                         = 4
	vDevActivate                      = 3
	vDevOpenPropertyStore             = 4
	vDevGetID                         = 5
	vPropGetValue                     = 5
	vClientInitialize                 = 3
	vClientGetMixFormat               = 8
	vClientStart                      = 10
	vClientStop                       = 11
	vClientGetService                 = 14
	vCaptureGetBuffer                 = 3
	vCaptureReleaseBuffer             = 4
	vCaptureGetNextPacketSize         = 5
	bufferDuration100ns               = 2_000_000 // 200 ms: room for a late reader
	pollInterval                      = 5 * time.Millisecond
	silenceAfter                      = 30 * time.Millisecond // no packet this long: the endpoint is silent
	silenceMaxChunk                   = 100 * time.Millisecond
	defaultCheckEvery                 = 500 * time.Millisecond
	errInvalidated            hresult = 0x88890004 // AUDCLNT_E_DEVICE_INVALIDATED
)

type hresult uint32

func (h hresult) Error() string { return fmt.Sprintf("HRESULT 0x%08X", uint32(h)) }

func check(what string, hr uintptr) error {
	if int32(hr) >= 0 {
		return nil
	}
	if hresult(hr) == errInvalidated {
		return fmt.Errorf("%s: the audio device was removed or changed", what)
	}
	return fmt.Errorf("%s: %w", what, hresult(hr))
}

// A COM object is a pointer to a pointer to a vtable.
type com struct{ vtbl *[32]uintptr }

// call invokes a vtable method. Arguments that point at Go memory must be
// written as uintptr(unsafe.Pointer(&x)) directly in the call expression: with
// uintptrescapes the compiler then keeps the pointee alive and, because it is
// moved to the heap, in place for the whole call. Never convert beforehand
// (in a helper or a variable): a uintptr is just a number, and the stack can
// move under it.
//
//go:uintptrescapes
func (o *com) call(method int, args ...uintptr) uintptr {
	r, _, _ := syscall.SyscallN(o.vtbl[method], append([]uintptr{uintptr(unsafe.Pointer(o))}, args...)...)
	return r
}

func (o *com) release() {
	if o != nil {
		o.call(2)
	}
}

func coInit() (func(), error) {
	hr, _, _ := procCoInit.Call(0, coinitMultithreaded)
	// S_FALSE (1): already initialized on this thread, which still counts.
	if int32(hr) < 0 {
		return nil, check("CoInitializeEx", hr)
	}
	return func() { procCoUninit.Call() }, nil
}

func newEnumerator() (*com, error) {
	var e *com
	hr, _, _ := procCoCreate.Call(uintptr(unsafe.Pointer(&clsidMMDeviceEnumerator)), 0, clsctxAll, uintptr(unsafe.Pointer(&iidIMMDeviceEnumerator)), uintptr(unsafe.Pointer(&e)))
	if err := check("create the device enumerator", hr); err != nil {
		return nil, err
	}
	return e, nil
}

func deviceID(d *com) (string, error) {
	var p *uint16
	if err := check("get device id", d.call(vDevGetID, uintptr(unsafe.Pointer(&p)))); err != nil {
		return "", err
	}
	defer procCoTaskFree.Call(uintptr(unsafe.Pointer(p)))
	return windows.UTF16PtrToString(p), nil
}

func friendlyName(d *com) string {
	var store *com
	if int32(d.call(vDevOpenPropertyStore, stgmRead, uintptr(unsafe.Pointer(&store)))) < 0 {
		return ""
	}
	defer store.release()
	// PROPVARIANT: vt, padding, then the value at offset 8 (24 bytes on amd64).
	var pv struct {
		vt  uint16
		_   [3]uint16
		str *uint16
		_   uint64
	}
	if int32(store.call(vPropGetValue, uintptr(unsafe.Pointer(&pkeyFriendlyName)), uintptr(unsafe.Pointer(&pv)))) < 0 {
		return ""
	}
	defer procPropClear.Call(uintptr(unsafe.Pointer(&pv)))
	if pv.vt != vtLPWSTR || pv.str == nil {
		return ""
	}
	return windows.UTF16PtrToString(pv.str)
}

func devices() ([]Device, error) {
	// COM is initialized per OS thread: stay on one from CoInitializeEx to
	// CoUninitialize. The unlock is deferred first, so it runs last.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	done, err := coInit()
	if err != nil {
		return nil, err
	}
	defer done()
	enum, err := newEnumerator()
	if err != nil {
		return nil, err
	}
	defer enum.release()
	defID := ""
	var def *com
	if int32(enum.call(vEnumGetDefaultAudioEnd, eRender, eConsole, uintptr(unsafe.Pointer(&def)))) >= 0 {
		defID, _ = deviceID(def)
		def.release()
	}
	var coll *com
	if err := check("list render endpoints", enum.call(vEnumEnumAudioEndpoints, eRender, deviceStateActive, uintptr(unsafe.Pointer(&coll)))); err != nil {
		return nil, err
	}
	defer coll.release()
	var n uint32
	if err := check("count render endpoints", coll.call(vCollGetCount, uintptr(unsafe.Pointer(&n)))); err != nil {
		return nil, err
	}
	var out []Device
	for i := uint32(0); i < n; i++ {
		var d *com
		if int32(coll.call(vCollItem, uintptr(i), uintptr(unsafe.Pointer(&d)))) < 0 {
			continue
		}
		id, err := deviceID(d)
		if err == nil {
			dev := Device{Name: id, Description: friendlyName(d), Default: id == defID, Loopback: true}
			if dev.Default {
				out = append([]Device{dev}, out...)
			} else {
				out = append(out, dev)
			}
		}
		d.release()
	}
	return out, nil
}

// pickDevice returns the endpoint for name: "" is the default render endpoint,
// otherwise an endpoint id or friendly name.
func pickDevice(enum *com, name string) (*com, string, error) {
	var d *com
	if name == "" {
		if err := check("no default audio output device", enum.call(vEnumGetDefaultAudioEnd, eRender, eConsole, uintptr(unsafe.Pointer(&d)))); err != nil {
			return nil, "", err
		}
		id, err := deviceID(d)
		if err != nil {
			d.release()
			return nil, "", err
		}
		return d, id, nil
	}
	if id, err := windows.UTF16PtrFromString(name); err == nil {
		if int32(enum.call(vEnumGetDevice, uintptr(unsafe.Pointer(id)), uintptr(unsafe.Pointer(&d)))) >= 0 {
			return d, name, nil
		}
	}
	var coll *com
	if err := check("list render endpoints", enum.call(vEnumEnumAudioEndpoints, eRender, deviceStateActive, uintptr(unsafe.Pointer(&coll)))); err != nil {
		return nil, "", err
	}
	defer coll.release()
	var n uint32
	coll.call(vCollGetCount, uintptr(unsafe.Pointer(&n)))
	for i := uint32(0); i < n; i++ {
		var cand *com
		if int32(coll.call(vCollItem, uintptr(i), uintptr(unsafe.Pointer(&cand)))) < 0 {
			continue
		}
		if friendlyName(cand) == name {
			id, err := deviceID(cand)
			if err != nil {
				cand.release()
				return nil, "", err
			}
			return cand, id, nil
		}
		cand.release()
	}
	return nil, "", fmt.Errorf("no active audio output %q (see audio.devices)", name)
}

type wasapiSource struct {
	uninit  func()
	enum    *com
	dev     *com
	client  *com
	capture *com
	id      string
	// followDefault: opened with audio.device "". Capture is bound to the
	// endpoint that was the default then; if the default moves, Read fails so
	// the session ends with audio_stopped and the agent restarts it.
	// Explicitly named devices stay pinned.
	followDefault bool
	nextDefault   time.Time
	format        Format
	frame         int // bytes per sample frame

	buf       []byte
	lastEnd   time.Time // when the last delivered data ended, host clock
	qpcFreq   int64
	stopped   atomic.Bool
	hiRes     bool
	running   bool
	closeOnce atomic.Bool
}

// waveFormat reads the shared-mode mix format.
func waveFormat(p unsafe.Pointer) (Format, error) {
	h := (*struct {
		Tag, Channels   uint16
		Rate, AvgBytes  uint32
		BlockAlign, Bit uint16
		CbSize          uint16
	})(p)
	f := Format{Rate: int(h.Rate), Channels: int(h.Channels)}
	tag := h.Tag
	if tag == waveFormatExtensible && h.CbSize >= 22 {
		sub := (*guid)(unsafe.Add(p, 24))
		switch *sub {
		case subtypeFloat:
			tag = waveFormatIEEEFloat
		case subtypePCM:
			tag = waveFormatPCM
		default:
			return f, fmt.Errorf("unsupported mix format %v", *sub)
		}
	}
	switch {
	case tag == waveFormatIEEEFloat && h.Bit == 32:
		f.Float = true
	case tag == waveFormatPCM && h.Bit == 16:
	default:
		return f, fmt.Errorf("unsupported mix format: tag %d, %d bits", tag, h.Bit)
	}
	if f.Rate <= 0 || f.Channels <= 0 {
		return f, fmt.Errorf("bad mix format %d Hz %d channels", f.Rate, f.Channels)
	}
	return f, nil
}

func open(device string) (Source, error) {
	uninit, err := coInit()
	if err != nil {
		return nil, err
	}
	s := &wasapiSource{uninit: uninit}
	if err := s.init(device); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func (s *wasapiSource) init(device string) error {
	var err error
	s.followDefault = device == ""
	if s.enum, err = newEnumerator(); err != nil {
		return err
	}
	if s.dev, s.id, err = pickDevice(s.enum, device); err != nil {
		return err
	}
	if err := check("activate the audio client", s.dev.call(vDevActivate, uintptr(unsafe.Pointer(&iidIAudioClient)), clsctxAll, 0, uintptr(unsafe.Pointer(&s.client)))); err != nil {
		return err
	}
	var wf unsafe.Pointer
	if err := check("get the mix format", s.client.call(vClientGetMixFormat, uintptr(unsafe.Pointer(&wf)))); err != nil {
		return err
	}
	defer procCoTaskFree.Call(uintptr(wf))
	if s.format, err = waveFormat(wf); err != nil {
		return err
	}
	s.frame = s.format.BytesPerFrame()
	if err := check("initialize loopback capture", s.client.call(vClientInitialize,
		audclntShareShared, streamflagsLoopback, bufferDuration100ns, 0, uintptr(wf), 0)); err != nil {
		return err
	}
	if err := check("get the capture client", s.client.call(vClientGetService, uintptr(unsafe.Pointer(&iidIAudioCaptureClient)), uintptr(unsafe.Pointer(&s.capture)))); err != nil {
		return err
	}
	if r, _, _ := procQPF.Call(uintptr(unsafe.Pointer(&s.qpcFreq))); r == 0 || s.qpcFreq == 0 {
		return errors.New("no performance counter")
	}
	// Polling every few ms needs a finer timer than the default 15.6 ms.
	procTimeBegin.Call(1)
	s.hiRes = true
	if err := check("start capture", s.client.call(vClientStart)); err != nil {
		return err
	}
	s.running = true
	s.lastEnd = time.Now()
	return nil
}

func (s *wasapiSource) Format() Format { return s.format }
func (s *wasapiSource) Device() string { return s.id }
func (s *wasapiSource) Interrupt()     { s.stopped.Store(true) }

// qpcNow100ns is the performance counter in 100 ns units, the unit WASAPI
// reports packet positions in.
func (s *wasapiSource) qpcNow100ns() (uint64, error) {
	var c int64
	if r, _, _ := procQPC.Call(uintptr(unsafe.Pointer(&c))); r == 0 {
		return 0, errors.New("QueryPerformanceCounter failed")
	}
	sec, rem := uint64(c)/uint64(s.qpcFreq), uint64(c)%uint64(s.qpcFreq)
	return sec*10_000_000 + rem*10_000_000/uint64(s.qpcFreq), nil
}

func (s *wasapiSource) Read() (Chunk, error) {
	for {
		if s.stopped.Load() {
			return Chunk{}, ErrInterrupted
		}
		if s.followDefault && time.Now().After(s.nextDefault) {
			s.nextDefault = time.Now().Add(defaultCheckEvery)
			if err := s.checkDefault(); err != nil {
				return Chunk{}, err
			}
		}
		var pkt uint32
		if err := check("read audio", s.capture.call(vCaptureGetNextPacketSize, uintptr(unsafe.Pointer(&pkt)))); err != nil {
			return Chunk{}, err
		}
		if pkt > 0 {
			return s.packet()
		}
		if since := time.Since(s.lastEnd); since >= silenceAfter {
			return s.silence(since), nil
		}
		time.Sleep(pollInterval)
	}
}

// checkDefault fails when the default render endpoint is no longer the one
// being captured. A failure to ask is not a change.
func (s *wasapiSource) checkDefault() error {
	var d *com
	if int32(s.enum.call(vEnumGetDefaultAudioEnd, eRender, eConsole, uintptr(unsafe.Pointer(&d)))) < 0 {
		return nil
	}
	id, err := deviceID(d)
	d.release()
	if err == nil && id != s.id {
		return errors.New("the default audio output changed")
	}
	return nil
}

func (s *wasapiSource) packet() (Chunk, error) {
	var data unsafe.Pointer
	var frames, flags uint32
	var devPos, qpcPos uint64
	if err := check("read audio", s.capture.call(vCaptureGetBuffer, uintptr(unsafe.Pointer(&data)), uintptr(unsafe.Pointer(&frames)), uintptr(unsafe.Pointer(&flags)), uintptr(unsafe.Pointer(&devPos)), uintptr(unsafe.Pointer(&qpcPos)))); err != nil {
		return Chunk{}, err
	}
	n := int(frames) * s.frame
	if cap(s.buf) < n {
		s.buf = make([]byte, n)
	}
	s.buf = s.buf[:n]
	if flags&bufferflagsSilent != 0 || data == nil {
		clear(s.buf) // the buffer contents are undefined when flagged silent
	} else {
		copy(s.buf, unsafe.Slice((*byte)(data), n))
	}
	if err := check("release audio buffer", s.capture.call(vCaptureReleaseBuffer, uintptr(frames))); err != nil {
		return Chunk{}, err
	}
	now := time.Now()
	captured := now
	if qpcNow, err := s.qpcNow100ns(); err == nil && qpcNow >= qpcPos && qpcPos != 0 {
		captured = now.Add(-time.Duration(qpcNow-qpcPos) * 100)
	}
	dur := time.Duration(frames) * time.Second / time.Duration(s.format.Rate)
	s.lastEnd = captured.Add(dur)
	return Chunk{Data: s.buf, Frames: int(frames), Captured: captured}, nil
}

// silence covers up to silenceMaxChunk of the quiet since lastEnd.
func (s *wasapiSource) silence(since time.Duration) Chunk {
	d := min(since, silenceMaxChunk)
	frames := int(d * time.Duration(s.format.Rate) / time.Second)
	n := frames * s.frame
	if cap(s.buf) < n {
		s.buf = make([]byte, n)
	}
	s.buf = s.buf[:n]
	clear(s.buf)
	c := Chunk{Data: s.buf, Frames: frames, Captured: s.lastEnd}
	s.lastEnd = s.lastEnd.Add(time.Duration(frames) * time.Second / time.Duration(s.format.Rate))
	return c
}

func (s *wasapiSource) Close() error {
	if !s.closeOnce.CompareAndSwap(false, true) {
		return nil
	}
	if s.running {
		s.client.call(vClientStop)
	}
	s.capture.release()
	s.client.release()
	s.dev.release()
	s.enum.release()
	if s.hiRes {
		procTimeEnd.Call(1)
	}
	if s.uninit != nil {
		s.uninit()
	}
	return nil
}
