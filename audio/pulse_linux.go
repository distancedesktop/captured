//go:build linux

package audio

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
)

// PulseAudio, loaded at runtime. PipeWire serves the same API through
// pipewire-pulse, so this covers both.
//
// Capture uses libpulse-simple on a source: the default is the monitor of the
// default sink, which is everything the host plays. Any other source can be
// named, a microphone included. libpulse (the async API, driven by a plain
// pa_mainloop on the calling thread, no threads or foreign callbacks) lists
// sources and finds the default sink.
//
// pa_simple_read has no timeout, so Read blocks until the server delivers.
// Servers deliver monitor data continuously, silence included.

const (
	paRecord       = 2
	paFormatS16    = 3
	paFormatFloat  = 5
	paCtxReady     = 4
	paCtxFailed    = 5
	paCtxTerminate = 6
	paOpRunning    = 0
	paInvalidIdx   = 0xffffffff

	pulseRate   = 48000
	pulseCh     = 2
	pulseFrames = 480 // 10 ms per read
)

var pa struct {
	once sync.Once
	err  error

	simpleNew     func(server, name *byte, dir int32, dev, stream *byte, ss, cmap, attr unsafe.Pointer, err *int32) unsafe.Pointer
	simpleRead    func(s, buf unsafe.Pointer, n uintptr, err *int32) int32
	simpleLatency func(s unsafe.Pointer, err *int32) uint64
	simpleFree    func(s unsafe.Pointer)
	strerror      func(err int32) *byte

	mainloopNew     func() unsafe.Pointer
	mainloopAPI     func(ml unsafe.Pointer) unsafe.Pointer
	mainloopIter    func(ml unsafe.Pointer, block int32, ret *int32) int32
	mainloopFree    func(ml unsafe.Pointer)
	contextNew      func(api unsafe.Pointer, name *byte) unsafe.Pointer
	contextConnect  func(ctx unsafe.Pointer, server *byte, flags int32, spawn unsafe.Pointer) int32
	contextState    func(ctx unsafe.Pointer) int32
	contextDiscon   func(ctx unsafe.Pointer)
	contextUnref    func(ctx unsafe.Pointer)
	getServerInfo   func(ctx unsafe.Pointer, cb uintptr, ud unsafe.Pointer) unsafe.Pointer
	getSourceList   func(ctx unsafe.Pointer, cb uintptr, ud unsafe.Pointer) unsafe.Pointer
	opState         func(op unsafe.Pointer) int32
	opUnref         func(op unsafe.Pointer)
	serverInfoCB    uintptr
	sourceInfoCB    uintptr
	queryMu         sync.Mutex // the callbacks write the fields below
	qDefaultSink    string
	qSources        []Device
	qDefaultSources string
}

func loadPulse() error {
	pa.once.Do(func() {
		simple, err := purego.Dlopen("libpulse-simple.so.0", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			pa.err = fmt.Errorf("libpulse-simple.so.0: %w (is PulseAudio or pipewire-pulse installed?)", err)
			return
		}
		lib, err := purego.Dlopen("libpulse.so.0", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			pa.err = fmt.Errorf("libpulse.so.0: %w", err)
			return
		}
		purego.RegisterLibFunc(&pa.simpleNew, simple, "pa_simple_new")
		purego.RegisterLibFunc(&pa.simpleRead, simple, "pa_simple_read")
		purego.RegisterLibFunc(&pa.simpleLatency, simple, "pa_simple_get_latency")
		purego.RegisterLibFunc(&pa.simpleFree, simple, "pa_simple_free")
		purego.RegisterLibFunc(&pa.strerror, lib, "pa_strerror")
		purego.RegisterLibFunc(&pa.mainloopNew, lib, "pa_mainloop_new")
		purego.RegisterLibFunc(&pa.mainloopAPI, lib, "pa_mainloop_get_api")
		purego.RegisterLibFunc(&pa.mainloopIter, lib, "pa_mainloop_iterate")
		purego.RegisterLibFunc(&pa.mainloopFree, lib, "pa_mainloop_free")
		purego.RegisterLibFunc(&pa.contextNew, lib, "pa_context_new")
		purego.RegisterLibFunc(&pa.contextConnect, lib, "pa_context_connect")
		purego.RegisterLibFunc(&pa.contextState, lib, "pa_context_get_state")
		purego.RegisterLibFunc(&pa.contextDiscon, lib, "pa_context_disconnect")
		purego.RegisterLibFunc(&pa.contextUnref, lib, "pa_context_unref")
		purego.RegisterLibFunc(&pa.getServerInfo, lib, "pa_context_get_server_info")
		purego.RegisterLibFunc(&pa.getSourceList, lib, "pa_context_get_source_info_list")
		purego.RegisterLibFunc(&pa.opState, lib, "pa_operation_get_state")
		purego.RegisterLibFunc(&pa.opUnref, lib, "pa_operation_unref")
		pa.serverInfoCB = purego.NewCallback(onServerInfo)
		pa.sourceInfoCB = purego.NewCallback(onSourceInfo)
	})
	return pa.err
}

func cstr(s string) *byte {
	b := append([]byte(s), 0)
	return &b[0]
}

func goStr(p *byte) string {
	if p == nil {
		return ""
	}
	n := 0
	for *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) != 0 {
		n++
	}
	return string(unsafe.Slice(p, n))
}

func paError(what string, code int32) error {
	return fmt.Errorf("pulse %s: %s", what, goStr(pa.strerror(code)))
}

// The leading fields of pa_server_info and pa_source_info (LP64 layout; Go
// pads these structs the way C does).
type paSampleSpec struct {
	Format   int32
	Rate     uint32
	Channels uint8
}

type paServerInfo struct {
	UserName, HostName, ServerVersion, ServerName *byte
	SampleSpec                                    paSampleSpec
	DefaultSinkName, DefaultSourceName            *byte
}

type paChannelMap struct {
	Channels uint8
	Map      [32]int32
}

type paCVolume struct {
	Channels uint8
	Values   [32]uint32
}

type paSourceInfo struct {
	Name         *byte
	Index        uint32
	Description  *byte
	SampleSpec   paSampleSpec
	ChannelMap   paChannelMap
	OwnerModule  uint32
	Volume       paCVolume
	Mute         int32
	MonitorOfSnk uint32
}

func onServerInfo(_ unsafe.Pointer, info unsafe.Pointer, _ unsafe.Pointer) {
	if info == nil {
		return
	}
	i := (*paServerInfo)(info)
	pa.qDefaultSink = goStr(i.DefaultSinkName)
	pa.qDefaultSources = goStr(i.DefaultSourceName)
}

func onSourceInfo(_ unsafe.Pointer, info unsafe.Pointer, eol int32, _ unsafe.Pointer) {
	if eol != 0 || info == nil {
		return
	}
	i := (*paSourceInfo)(info)
	pa.qSources = append(pa.qSources, Device{
		Name:        goStr(i.Name),
		Description: goStr(i.Description),
		Loopback:    i.MonitorOfSnk != paInvalidIdx,
	})
}

// query connects to the server, runs the operations start returns, and
// returns once they finish. Everything runs on this thread.
func query(start func(ctx unsafe.Pointer) []unsafe.Pointer) error {
	if err := loadPulse(); err != nil {
		return err
	}
	pa.queryMu.Lock()
	defer pa.queryMu.Unlock()
	pa.qDefaultSink, pa.qDefaultSources, pa.qSources = "", "", nil

	ml := pa.mainloopNew()
	if ml == nil {
		return errors.New("pulse: cannot create a main loop")
	}
	defer pa.mainloopFree(ml)
	ctx := pa.contextNew(pa.mainloopAPI(ml), cstr("captured"))
	if ctx == nil {
		return errors.New("pulse: cannot create a context")
	}
	defer pa.contextUnref(ctx)
	if pa.contextConnect(ctx, nil, 0, nil) < 0 {
		return errors.New("pulse: cannot connect to the server (is one running?)")
	}
	defer pa.contextDiscon(ctx)

	deadline := time.Now().Add(3 * time.Second)
	spin := func(done func() bool) error {
		for !done() {
			if time.Now().After(deadline) {
				return errors.New("pulse: server did not answer")
			}
			var ret int32
			if pa.mainloopIter(ml, 0, &ret) < 0 {
				return errors.New("pulse: main loop quit")
			}
			time.Sleep(time.Millisecond)
		}
		return nil
	}
	var st int32
	if err := spin(func() bool {
		st = pa.contextState(ctx)
		return st == paCtxReady || st == paCtxFailed || st == paCtxTerminate
	}); err != nil {
		return err
	}
	if st != paCtxReady {
		return errors.New("pulse: cannot connect to the server (is one running?)")
	}
	ops := start(ctx)
	defer func() {
		for _, op := range ops {
			pa.opUnref(op)
		}
	}()
	return spin(func() bool {
		for _, op := range ops {
			if pa.opState(op) == paOpRunning {
				return false
			}
		}
		return true
	})
}

func listSources() (devs []Device, defaultSource, defaultSink string, err error) {
	err = query(func(ctx unsafe.Pointer) []unsafe.Pointer {
		return []unsafe.Pointer{
			pa.getServerInfo(ctx, pa.serverInfoCB, nil),
			pa.getSourceList(ctx, pa.sourceInfoCB, nil),
		}
	})
	if err != nil {
		return nil, "", "", err
	}
	pa.queryMu.Lock()
	defer pa.queryMu.Unlock()
	return pa.qSources, pa.qDefaultSources, pa.qDefaultSink, nil
}

func devices() ([]Device, error) {
	devs, _, sink, err := listSources()
	if err != nil {
		return nil, err
	}
	def := sink + ".monitor"
	var out []Device
	for _, d := range devs {
		d.Default = sink != "" && d.Name == def
		if d.Default {
			out = append([]Device{d}, out...)
		} else {
			out = append(out, d)
		}
	}
	return out, nil
}

type pulseSource struct {
	s    unsafe.Pointer
	dev  string
	buf  []byte
	warn bool
}

func open(device string) (Source, error) {
	if err := loadPulse(); err != nil {
		return nil, err
	}
	dev := device
	devs, _, sink, err := listSources()
	if err != nil {
		return nil, err
	}
	switch {
	case dev == "" && sink != "":
		// Name the default monitor ourselves so audio.active_device says what
		// is captured.
		dev = sink + ".monitor"
	case dev == "":
		dev = "@DEFAULT_MONITOR@"
	case !strings.HasPrefix(dev, "@DEFAULT_"):
		// pipewire-pulse quietly falls back to another source for a name it
		// doesn't know, so check the name ourselves.
		if !slices.ContainsFunc(devs, func(d Device) bool { return d.Name == dev }) {
			return nil, fmt.Errorf("pulse: no source named %q (see audio.devices)", dev)
		}
	}
	ss := paSampleSpec{Format: paFormatFloat, Rate: pulseRate, Channels: pulseCh}
	frameBytes := pulseCh * 4
	// pa_buffer_attr: maxlength, tlength, prebuf, minreq, fragsize. Only
	// fragsize matters for recording: deliver in 10 ms pieces.
	attr := [5]uint32{^uint32(0), ^uint32(0), ^uint32(0), ^uint32(0), uint32(pulseFrames * frameBytes)}
	var code int32
	s := pa.simpleNew(nil, cstr("captured"), paRecord, cstr(dev), cstr("desktop audio"),
		unsafe.Pointer(&ss), nil, unsafe.Pointer(&attr), &code)
	if s == nil {
		err := paError("open "+dev, code)
		if device == "" && strings.Contains(err.Error(), "No such entity") {
			err = fmt.Errorf("%w (the default sink has no monitor source)", err)
		}
		return nil, err
	}
	return &pulseSource{s: s, dev: dev, buf: make([]byte, pulseFrames*frameBytes)}, nil
}

func (p *pulseSource) Format() Format { return Format{Rate: pulseRate, Channels: pulseCh, Float: true} }
func (p *pulseSource) Device() string { return p.dev }

func (p *pulseSource) Read() (Chunk, error) {
	var code int32
	if pa.simpleRead(p.s, unsafe.Pointer(&p.buf[0]), uintptr(len(p.buf)), &code) < 0 {
		return Chunk{}, paError("read", code)
	}
	now := time.Now()
	// For a recording stream the latency is how long ago the next unread
	// sample was captured: what is buffered in the server and the device,
	// plus whatever the client hasn't read. The chunk just read ends there.
	var lat time.Duration
	if us := pa.simpleLatency(p.s, &code); code == 0 {
		lat = time.Duration(us) * time.Microsecond
	}
	dur := time.Duration(pulseFrames) * time.Second / pulseRate
	return Chunk{Data: p.buf, Frames: pulseFrames, Captured: now.Add(-lat - dur)}, nil
}

func (p *pulseSource) Close() error {
	pa.simpleFree(p.s)
	p.s = nil
	return nil
}
