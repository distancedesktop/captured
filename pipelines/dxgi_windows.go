//go:build windows

package pipelines

import (
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"distancedesktop/captured/av"
	"distancedesktop/captured/frame"
	"golang.org/x/sys/windows"
)

// dxgi: DXGI Desktop Duplication. AcquireNextFrame blocks until the compositor
// presents something, so the source sets the rate (capped at the requested
// fps). When nothing changes, the last frame is sent again at the requested
// fps so the stream never goes quiet.
//
// Two paths to the encoder:
// - zero copy (default when the encoder accepts it): when the encoder takes
//   D3D11 frames at the capture size, frames are copied GPU to GPU straight
//   into the encoder's texture. The duplication is re-created on the encoder's
//   device (D3D11 objects can't cross devices). video.options dxgi.zerocopy=0
//   disables this path.
// - system memory: each frame is copied into a staging texture, mapped, and
//   packed into BGRA. Scaled or rotated outputs take this path: there's no
//   GPU-side scaler/rotator here.
//
// Runs in the interactive user's session. The secure desktop (UAC, lock
// screen) can only be duplicated by SYSTEM; for everyone else the stream keeps
// repeating the last frame until the normal desktop is back. DXGI reports the
// cursor separately; it is composited into the frames sent to the encoder.

type dxgi struct{}

func init() {
	Register(dxgi{}, 30)
	registerPaths(frame.D3D11, dxgiPaths)
}

func (dxgi) Name() string { return "dxgi" }

func (dxgi) Probe(ctx context.Context) error {
	outs, err := dxgiOutputs()
	if err != nil {
		return err
	}
	if len(outs) == 0 {
		return errors.New("no outputs attached to the desktop")
	}
	// Duplication can fail per output (e.g. an output on another adapter), so
	// the pipeline is usable if any output opens.
	var first error
	for _, o := range outs {
		err := onOwnThread(func() error {
			g, err := openDXGI(o, 60, false)
			if err != nil {
				return err
			}
			return g.close()
		})
		if err == nil {
			return nil
		}
		if first == nil {
			first = err
		}
	}
	return first
}

func (dxgi) ListDisplays(ctx context.Context) ([]Display, error) {
	outs, err := dxgiOutputs()
	if err != nil {
		return nil, err
	}
	return dxgiDisplays(outs), nil
}

func (dxgi) Start(ctx context.Context, displayID uint32, cfg Config) (Session, error) {
	outs, err := dxgiOutputs()
	if err != nil {
		return nil, err
	}
	i, err := pickDisplay(dxgiDisplays(outs), displayID)
	if err != nil {
		return nil, err
	}
	o := outs[i]
	// Zero copy is the default. dxgi.zerocopy=0 forces the staging path; a
	// device, encoder, size, or rotation that can't do zero copy falls back the
	// same way.
	zerocopy := cfg.Options["dxgi.zerocopy"] != "0" && cfg.Options["dxgi.zerocopy"] != "false"
	// dxgi.zerocopy is a pipeline flag, not an encoder option; drop it from a
	// copy rather than the shared video.options map, so a restart keeps it.
	opts := make(map[string]string, len(cfg.Options))
	for k, v := range cfg.Options {
		if k != "dxgi.zerocopy" {
			opts[k] = v
		}
	}
	cfg.Options = opts
	return startSession(ctx, func() (grabber, error) { return openDXGI(o, cfg.FPS, zerocopy) }, cfg, false)
}

// COM plumbing. A COM object is a pointer to a vtable pointer.

type com struct{ vtbl *[128]uintptr }

func (o *com) call(method int, args ...uintptr) uintptr {
	r, _, _ := syscall.SyscallN(o.vtbl[method], append([]uintptr{uintptr(unsafe.Pointer(o))}, args...)...)
	return r
}

func (o *com) release() {
	if o != nil {
		o.call(2)
	}
}

func ptr[T any](p *T) uintptr { return uintptr(unsafe.Pointer(p)) }

// vtable slots (IUnknown 0-2, IDXGIObject 3-6, ID3D11DeviceChild 3-6).
const (
	vQueryInterface        = 0
	vFactoryEnumAdapters1  = 12
	vAdapterEnumOutputs    = 7
	vOutputGetDesc         = 7
	vOutput1DuplicateOut   = 22
	vDuplGetDesc           = 7
	vDuplAcquireNextFrame  = 8
	vDuplGetPointerShape   = 11
	vDuplReleaseFrame      = 14
	vDeviceCreateTexture2D = 5
	vDeviceImmediateCtx    = 40
	vContextMap            = 14
	vContextUnmap          = 15
	vContextCopySubregion  = 46
	vContextCopyResource   = 47
	vTexture2DGetDesc      = 10
)

var (
	iidIDXGIFactory1   = mustGUID("{770aae78-f26f-4dba-a829-253c83d1b387}")
	iidIDXGIOutput1    = mustGUID("{00cddea8-939b-4b83-a340-a685226666cc}")
	iidID3D11Texture2D = mustGUID("{6f15aaf2-d208-4e89-9ab4-489535d34f9c}")
)

func mustGUID(s string) windows.GUID {
	g, err := windows.GUIDFromString(s)
	if err != nil {
		panic(err)
	}
	return g
}

var (
	dxgiDLL  = windows.NewLazySystemDLL("dxgi.dll")
	d3d11DLL = windows.NewLazySystemDLL("d3d11.dll")
	user32   = windows.NewLazySystemDLL("user32.dll")

	procCreateDXGIFactory1            = dxgiDLL.NewProc("CreateDXGIFactory1")
	procD3D11CreateDevice             = d3d11DLL.NewProc("D3D11CreateDevice")
	procSetProcessDpiAwarenessContext = user32.NewProc("SetProcessDpiAwarenessContext")
	procGetDisplayConfigBufferSizes   = user32.NewProc("GetDisplayConfigBufferSizes")
	procQueryDisplayConfig            = user32.NewProc("QueryDisplayConfig")
	procDisplayConfigGetDeviceInfo    = user32.NewProc("DisplayConfigGetDeviceInfo")
	procEnumDisplaySettingsW          = user32.NewProc("EnumDisplaySettingsW")
	procOpenInputDesktop              = user32.NewProc("OpenInputDesktop")
	procSetThreadDesktop              = user32.NewProc("SetThreadDesktop")
	procCloseDesktop                  = user32.NewProc("CloseDesktop")
	procGetThreadDesktop              = user32.NewProc("GetThreadDesktop")
	winmm                             = windows.NewLazySystemDLL("winmm.dll")
	procTimeBeginPeriod               = winmm.NewProc("timeBeginPeriod")
	procTimeEndPeriod                 = winmm.NewProc("timeEndPeriod")
)

// HRESULTs, with what they mean for capture.

type hresult uint32

const (
	hrAccessDenied        hresult = 0x80070005
	hrNoInterface         hresult = 0x80004002
	hrInvalidArg          hresult = 0x80070057
	hrOutOfMemory         hresult = 0x8007000E
	hrInvalidCall         hresult = 0x887A0001
	hrNotFound            hresult = 0x887A0002
	hrUnsupported         hresult = 0x887A0004
	hrDeviceRemoved       hresult = 0x887A0005
	hrDeviceReset         hresult = 0x887A0007
	hrNotCurrentlyAvail   hresult = 0x887A0022
	hrAccessLost          hresult = 0x887A0026
	hrWaitTimeout         hresult = 0x887A0027
	hrSessionDisconnected hresult = 0x887A0028
)

var hrText = map[hresult]string{
	hrAccessDenied:        "E_ACCESSDENIED: the secure desktop (UAC, lock screen) is showing, or captured isn't running in the logged-in user's session",
	hrNoInterface:         "E_NOINTERFACE",
	hrInvalidArg:          "E_INVALIDARG",
	hrOutOfMemory:         "E_OUTOFMEMORY",
	hrInvalidCall:         "DXGI_ERROR_INVALID_CALL",
	hrNotFound:            "DXGI_ERROR_NOT_FOUND",
	hrUnsupported:         "DXGI_ERROR_UNSUPPORTED: this GPU/driver can't duplicate this output",
	hrDeviceRemoved:       "DXGI_ERROR_DEVICE_REMOVED: the GPU was removed or its driver restarted",
	hrDeviceReset:         "DXGI_ERROR_DEVICE_RESET",
	hrNotCurrentlyAvail:   "DXGI_ERROR_NOT_CURRENTLY_AVAILABLE: too many apps are already duplicating this output",
	hrAccessLost:          "DXGI_ERROR_ACCESS_LOST",
	hrWaitTimeout:         "DXGI_ERROR_WAIT_TIMEOUT",
	hrSessionDisconnected: "DXGI_ERROR_SESSION_DISCONNECTED: the remote desktop session is disconnected",
}

func (h hresult) Error() string {
	if s, ok := hrText[h]; ok {
		return fmt.Sprintf("%s (0x%08X)", s, uint32(h))
	}
	return fmt.Sprintf("HRESULT 0x%08X", uint32(h))
}

func hrErr(r uintptr) error {
	if int32(r) >= 0 {
		return nil
	}
	return hresult(r)
}

// transient: the desktop is temporarily out of reach (secure desktop, mode
// switch, fullscreen app taking over, RDP reconnect). Worth retrying.
func transient(err error) bool {
	var h hresult
	if !errors.As(err, &h) {
		return false
	}
	switch h {
	case hrAccessDenied, hrAccessLost, hrNotCurrentlyAvail, hrSessionDisconnected:
		return true
	}
	return false
}

// Without this, a scaled desktop reports virtualized (DPI-scaled) sizes.
var dpiOnce sync.Once

func dpiAware() {
	dpiOnce.Do(func() {
		if procSetProcessDpiAwarenessContext.Find() == nil {
			procSetProcessDpiAwarenessContext.Call(^uintptr(3)) // DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 (-4)
		}
	})
}

// onOwnThread runs f on a fresh OS thread that is thrown away afterwards, so
// SetThreadDesktop can't leak onto a thread other goroutines use.
func onOwnThread(f func() error) error {
	ch := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		ch <- f()
	}()
	return <-ch
}

// Output enumeration.

type dxgiRect struct{ Left, Top, Right, Bottom int32 }

type dxgiOutputDesc struct {
	DeviceName         [32]uint16
	DesktopCoordinates dxgiRect
	AttachedToDesktop  int32
	Rotation           uint32
	Monitor            uintptr
}

type dxgiOutput struct {
	device   string // GDI name, \\.\DISPLAY1
	name     string
	rect     dxgiRect
	rotation uint32
	hz       float64
	adapter  int // its adapter's index in DXGI enumeration order
}

func newFactory() (*com, error) {
	if err := procCreateDXGIFactory1.Find(); err != nil {
		return nil, fmt.Errorf("dxgi.dll: %w", err)
	}
	var f *com
	r, _, _ := procCreateDXGIFactory1.Call(ptr(&iidIDXGIFactory1), ptr(&f))
	if err := hrErr(r); err != nil {
		return nil, fmt.Errorf("CreateDXGIFactory1: %w", err)
	}
	return f, nil
}

// eachOutput calls fn for every output of every adapter, in DXGI order, with
// the adapter's index (what ffmpeg's d3d11va device string means). fn owns
// neither object; returning true stops the walk with both still alive (the
// caller releases them).
func eachOutput(f *com, fn func(a, o *com, ai int, d *dxgiOutputDesc) bool) (a, o *com, err error) {
	for ai := 0; ; ai++ {
		var ad *com
		r := f.call(vFactoryEnumAdapters1, uintptr(ai), ptr(&ad))
		if hresult(r) == hrNotFound {
			return nil, nil, nil
		}
		if err := hrErr(r); err != nil {
			return nil, nil, fmt.Errorf("EnumAdapters1: %w", err)
		}
		for oi := 0; ; oi++ {
			var out *com
			r := ad.call(vAdapterEnumOutputs, uintptr(oi), ptr(&out))
			if hresult(r) == hrNotFound {
				break
			}
			if err := hrErr(r); err != nil {
				ad.release()
				return nil, nil, fmt.Errorf("EnumOutputs: %w", err)
			}
			var d dxgiOutputDesc
			if err := hrErr(out.call(vOutputGetDesc, ptr(&d))); err != nil {
				out.release()
				ad.release()
				return nil, nil, fmt.Errorf("IDXGIOutput::GetDesc: %w", err)
			}
			if fn(ad, out, ai, &d) {
				return ad, out, nil
			}
			out.release()
		}
		ad.release()
	}
}

func dxgiOutputs() ([]dxgiOutput, error) {
	dpiAware()
	f, err := newFactory()
	if err != nil {
		return nil, err
	}
	defer f.release()
	info := displayConfigInfo()
	var outs []dxgiOutput
	_, _, err = eachOutput(f, func(_, _ *com, ai int, d *dxgiOutputDesc) bool {
		if d.AttachedToDesktop == 0 {
			return false
		}
		o := dxgiOutput{device: windows.UTF16ToString(d.DeviceName[:]), rect: d.DesktopCoordinates, rotation: d.Rotation, adapter: ai}
		o.name = strings.TrimPrefix(o.device, `\\.\`)
		if i, ok := info[o.device]; ok {
			if i.name != "" {
				o.name += " (" + i.name + ")"
			}
			o.hz = i.hz
		}
		if o.hz == 0 {
			o.hz = gdiRefresh(o.device)
		}
		outs = append(outs, o)
		return false
	})
	return outs, err
}

func dxgiDisplays(outs []dxgiOutput) []Display {
	ds := make([]Display, len(outs))
	for i, o := range outs {
		ds[i] = Display{
			ID:          uint32(i),
			Name:        o.name,
			Width:       int(o.rect.Right - o.rect.Left),
			Height:      int(o.rect.Bottom - o.rect.Top),
			X:           int(o.rect.Left),
			Y:           int(o.rect.Top),
			RefreshRate: o.hz,
		}
	}
	return ds
}

// Monitor names and exact refresh rates come from the DisplayConfig API,
// keyed by GDI device name.

type dcPathInfo struct {
	SrcAdapterLow, SrcAdapterHigh, SrcID, SrcModeIdx, SrcFlags     uint32
	TgtAdapterLow, TgtAdapterHigh, TgtID, TgtModeIdx               uint32
	TgtTech, TgtRotation, TgtScaling, TgtRefreshNum, TgtRefreshDen uint32
	TgtScanline, TgtAvailable, TgtFlags                            uint32
	Flags                                                          uint32
}

type dcHeader struct{ Type, Size, AdapterLow, AdapterHigh, ID uint32 }

type dcSourceName struct {
	Header dcHeader
	GDI    [32]uint16
}

type dcTargetName struct {
	Header            dcHeader
	Flags, Tech       uint32
	EdidMfg, EdidProd uint16
	ConnectorInstance uint32
	FriendlyName      [64]uint16
	MonitorDevicePath [128]uint16
}

type dcInfo struct {
	name string
	hz   float64
}

func displayConfigInfo() map[string]dcInfo {
	const qdcOnlyActivePaths = 2
	out := map[string]dcInfo{}
	if procQueryDisplayConfig.Find() != nil {
		return out
	}
	var np, nm uint32
	if r, _, _ := procGetDisplayConfigBufferSizes.Call(qdcOnlyActivePaths, ptr(&np), ptr(&nm)); r != 0 || np == 0 {
		return out
	}
	paths := make([]dcPathInfo, np)
	modes := make([][64]byte, nm+1)
	if r, _, _ := procQueryDisplayConfig.Call(qdcOnlyActivePaths, ptr(&np), ptr(&paths[0]), ptr(&nm), ptr(&modes[0]), 0); r != 0 {
		return out
	}
	for _, p := range paths[:np] {
		src := dcSourceName{Header: dcHeader{Type: 1, Size: uint32(unsafe.Sizeof(dcSourceName{})), AdapterLow: p.SrcAdapterLow, AdapterHigh: p.SrcAdapterHigh, ID: p.SrcID}}
		if r, _, _ := procDisplayConfigGetDeviceInfo.Call(ptr(&src)); r != 0 {
			continue
		}
		tgt := dcTargetName{Header: dcHeader{Type: 2, Size: uint32(unsafe.Sizeof(dcTargetName{})), AdapterLow: p.TgtAdapterLow, AdapterHigh: p.TgtAdapterHigh, ID: p.TgtID}}
		var i dcInfo
		if r, _, _ := procDisplayConfigGetDeviceInfo.Call(ptr(&tgt)); r == 0 {
			i.name = windows.UTF16ToString(tgt.FriendlyName[:])
		}
		if p.TgtRefreshDen != 0 {
			i.hz = math.Round(float64(p.TgtRefreshNum)/float64(p.TgtRefreshDen)*1000) / 1000
		}
		out[windows.UTF16ToString(src.GDI[:])] = i
	}
	return out
}

func gdiRefresh(device string) float64 {
	name, err := windows.UTF16PtrFromString(device)
	if err != nil {
		return 0
	}
	var dm [220]byte // DEVMODEW
	*(*uint16)(unsafe.Pointer(&dm[68])) = uint16(len(dm))
	const enumCurrentSettings = ^uintptr(0)
	if r, _, _ := procEnumDisplaySettingsW.Call(uintptr(unsafe.Pointer(name)), enumCurrentSettings, ptr(&dm)); r == 0 {
		return 0
	}
	hz := *(*uint32)(unsafe.Pointer(&dm[184]))
	if hz <= 1 { // 0 and 1 mean "hardware default"
		return 0
	}
	return float64(hz)
}

// The grabber.

type dxgiModeDesc struct {
	Width, Height             uint32
	RefreshNum, RefreshDen    uint32
	Format, Scanline, Scaling uint32
}

type dxgiDuplDesc struct {
	Mode           dxgiModeDesc
	Rotation       uint32
	InSystemMemory int32
}

type dxgiFrameInfo struct {
	LastPresentTime     int64
	LastMouseUpdateTime int64
	AccumulatedFrames   uint32
	RectsCoalesced      int32
	ProtectedMaskedOut  int32
	PointerX, PointerY  int32
	PointerVisible      int32
	TotalMetadataSize   uint32
	PointerShapeSize    uint32
}

type dxgiPointerShapeInfo struct {
	Type, Width, Height, Pitch uint32
	HotX, HotY                 int32
}

type d3d11Texture2DDesc struct {
	Width, Height, MipLevels, ArraySize, Format uint32
	SampleCount, SampleQuality                  uint32
	Usage, BindFlags, CPUAccessFlags, MiscFlags uint32
}

type d3d11Mapped struct {
	Data       unsafe.Pointer
	RowPitch   uint32
	DepthPitch uint32
}

type d3d11Box struct {
	Left, Top, Front    uint32
	Right, Bottom, Back uint32
}

const (
	rotIdentity = 1
	rot90       = 2
	rot180      = 3
	rot270      = 4

	d3d11UsageDefault = 0

	fmtB8G8R8A8       = 87
	fmtB8G8R8X8       = 88
	fmtB8G8R8A8sRGB   = 91
	d3d11UsageStaging = 3
	d3d11CPUWrite     = 0x10000
	d3d11CPURead      = 0x20000
	d3d11MapRead      = 1
	d3d11MapReadWrite = 3

	pointerShapeMono        = 1
	pointerShapeColor       = 2
	pointerShapeMaskedColor = 4
)

var errInterrupted = errors.New("interrupted")

type dxgiCursor struct {
	x, y    int
	visible bool
	kind    uint32
	width   int
	height  int // the drawn height; monochrome shape data is twice this tall
	pitch   int
	shape   []byte
}

type dxgiGrabber struct {
	device  string
	adapter int
	out1    *com // IDXGIOutput1
	dev     *com // ID3D11Device
	ctx     *com // ID3D11DeviceContext
	dup     *com // IDXGIOutputDuplication, nil while the desktop is out of reach
	stage   *com // staging ID3D11Texture2D (system memory path)
	desk    uintptr
	orig    uintptr // the thread's desktop before useInputDesktop; not ours to close

	// zero copy: duplication runs on the encoder's D3D11 device; fdev/fctx are
	// its borrowed device and the immediate context we hold a reference to.
	// hwLast is the default-usage texture take() copies into and the processor
	// copies out of. zerocopy opts the pipeline into this path at all.
	zerocopy    bool
	hwMode      bool
	fdev        *com
	fctx        *com
	hwLast      *com
	cursorStage *com
	cursor      dxgiCursor

	w, h   int // as the user sees it
	tw, th int // as the texture is laid out (unrotated scanout)
	rot    uint32

	interval time.Duration
	sent     time.Time
	have     bool // stage or hwLast holds a frame
	fresh    bool // copy the next frame even if only the cursor moved
	timer    bool // timeBeginPeriod(1) is held
	stop     atomic.Bool
}

func openDXGI(o dxgiOutput, fps int, zerocopy bool) (*dxgiGrabber, error) {
	fps = clampFPS(fps)
	dpiAware()
	if err := procD3D11CreateDevice.Find(); err != nil {
		return nil, fmt.Errorf("d3d11.dll: %w", err)
	}
	g := &dxgiGrabber{device: o.device, adapter: o.adapter, zerocopy: zerocopy, interval: time.Second / time.Duration(fps)}
	// AcquireNextFrame's timeout rounds to the system tick (15.6 ms by
	// default), which caps an idle 60 fps stream near 40 fps.
	if procTimeBeginPeriod.Find() == nil {
		procTimeBeginPeriod.Call(1)
		g.timer = true
	}
	fail := func(err error) (*dxgiGrabber, error) {
		g.close()
		return nil, fmt.Errorf("dxgi %s: %w", o.name, err)
	}
	f, err := newFactory()
	if err != nil {
		return fail(err)
	}
	adapter, out, err := eachOutput(f, func(_, _ *com, _ int, d *dxgiOutputDesc) bool {
		return windows.UTF16ToString(d.DeviceName[:]) == o.device
	})
	f.release()
	if err != nil {
		return fail(err)
	}
	if out == nil {
		return fail(errors.New("output is gone"))
	}
	err = hrErr(out.call(vQueryInterface, ptr(&iidIDXGIOutput1), ptr(&g.out1)))
	out.release()
	if err != nil {
		adapter.release()
		return fail(fmt.Errorf("IDXGIOutput1 (needs Windows 8+): %w", err))
	}
	const driverTypeUnknown, bgraSupport, sdkVersion = 0, 0x20, 7
	r, _, _ := procD3D11CreateDevice.Call(uintptr(unsafe.Pointer(adapter)), driverTypeUnknown, 0, bgraSupport, 0, 0, sdkVersion, ptr(&g.dev), 0, ptr(&g.ctx))
	adapter.release()
	if err := hrErr(r); err != nil {
		return fail(fmt.Errorf("D3D11CreateDevice: %w", err))
	}
	if err := g.duplicate(); err != nil {
		return fail(err)
	}
	return g, nil
}

// useInputDesktop moves this thread onto whichever desktop has input. That
// only works for SYSTEM on the secure desktop; for a normal user it's a no-op
// and DuplicateOutput keeps failing until the user's desktop is back.
func (g *dxgiGrabber) useInputDesktop() {
	const genericAll = 0x10000000
	h, _, _ := procOpenInputDesktop.Call(0, 0, genericAll)
	if h == 0 {
		return
	}
	if g.orig == 0 {
		g.orig, _, _ = procGetThreadDesktop.Call(uintptr(windows.GetCurrentThreadId()))
	}
	if r, _, _ := procSetThreadDesktop.Call(h); r == 0 {
		procCloseDesktop.Call(h)
		return
	}
	if g.desk != 0 {
		procCloseDesktop.Call(g.desk)
	}
	g.desk = h
}

func (g *dxgiGrabber) duplicate() error {
	g.useInputDesktop()
	dev := g.dev // the encoder's device in zero copy mode
	if g.hwMode {
		dev = g.fdev
	}
	var dup *com
	if err := hrErr(g.out1.call(vOutput1DuplicateOut, uintptr(unsafe.Pointer(dev)), ptr(&dup))); err != nil {
		return fmt.Errorf("DuplicateOutput: %w", err)
	}
	var d dxgiDuplDesc
	dup.call(vDuplGetDesc, ptr(&d))
	tw, th := int(d.Mode.Width), int(d.Mode.Height)
	w, h := tw, th
	if d.Rotation == rot90 || d.Rotation == rot270 {
		w, h = th, tw
	}
	if g.w != 0 && (w != g.w || h != g.h || d.Rotation != g.rot) {
		dup.release()
		return fmt.Errorf("%s changed mode from %dx%d to %dx%d; start a new stream", g.device, g.w, g.h, w, h)
	}
	if tw != g.tw || th != g.th {
		g.stage.release()
		g.stage = nil
		g.hwLast.release()
		g.hwLast = nil
		g.cursorStage.release()
		g.cursorStage = nil
		g.have = false
	}
	g.dup, g.w, g.h, g.tw, g.th, g.rot = dup, w, h, tw, th, d.Rotation
	g.fresh = true
	return nil
}

func (g *dxgiGrabber) size() (int, int) { return g.w, g.h }

// next returns once a frame should go out: a new one arrived and the previous
// went out at least an interval ago, or an interval passed with nothing new
// (then the last frame goes out again).
func (g *dxgiGrabber) next() error {
	deadline := g.sent.Add(g.interval)
	for !g.stop.Load() {
		if g.dup == nil {
			err := g.duplicate()
			if err != nil {
				if !transient(err) {
					return err
				}
				// UAC, lock screen, mode switch: keep the stream alive
				// with the last frame until the desktop is back.
				if g.have && !time.Now().Before(deadline) {
					return nil
				}
				time.Sleep(min(50*time.Millisecond, max(time.Until(deadline), time.Millisecond)))
				continue
			}
		}
		wait := time.Until(deadline)
		if !g.have {
			wait = 100 * time.Millisecond
		}
		ms := uintptr(max(0, int64(math.Ceil(float64(wait)/float64(time.Millisecond)))))
		var info dxgiFrameInfo
		var res *com
		r := g.dup.call(vDuplAcquireNextFrame, ms, ptr(&info), ptr(&res))
		switch hresult(r) {
		case hrWaitTimeout:
			if g.have {
				return nil
			}
			continue
		case hrAccessLost:
			g.dup.release()
			g.dup = nil
			continue
		}
		if err := hrErr(r); err != nil {
			return fmt.Errorf("AcquireNextFrame: %w", err)
		}
		err := g.take(res, &info)
		res.release()
		g.dup.call(vDuplReleaseFrame)
		if err != nil {
			if transient(err) {
				// e.g. a desktop switch hit the cursor-shape read;
				// recover the same way as an acquisition failure.
				g.dup.release()
				g.dup = nil
				continue
			}
			return err
		}
		if g.have && !time.Now().Before(deadline) {
			return nil
		}
	}
	return errInterrupted
}

var _ nativeSource = (*dxgiGrabber)(nil)

func (g *dxgiGrabber) describe() frame.Description {
	return frame.Description{Source: "dxgi", Device: strconv.Itoa(g.adapter), Memory: frame.D3D11, Format: "BGRA", Width: g.w, Height: g.h}
}

func (g *dxgiGrabber) acquire() (*frame.Frame, error) {
	if err := g.next(); err != nil {
		return nil, err
	}
	// The source has already released the duplication frame's resource by the time
	// next returns. Borrow our cached texture until the next acquisition so
	// idle frames and cursor-only updates can reuse it without another copy.
	tex := g.stage
	if g.hwMode {
		tex = g.hwLast
	}
	g.sent = time.Now()
	return &frame.Frame{Description: g.describe(), Timestamp: g.sent, Native: tex}, nil
}

// updatePointer consumes the cursor metadata DXGI attaches to an acquired
// frame. PointerPosition is relative to this output's top-left corner and is
// the shape's top-left corner, not its hotspot.
func (g *dxgiGrabber) updatePointer(info *dxgiFrameInfo) error {
	if info.LastMouseUpdateTime == 0 {
		return nil
	}
	g.cursor.x, g.cursor.y = int(info.PointerX), int(info.PointerY)
	g.cursor.visible = info.PointerVisible != 0
	if info.PointerShapeSize == 0 {
		return nil
	}
	buf := make([]byte, int(info.PointerShapeSize))
	var shape dxgiPointerShapeInfo
	var required uint32
	r := g.dup.call(vDuplGetPointerShape, uintptr(len(buf)), uintptr(unsafe.Pointer(&buf[0])), ptr(&required), ptr(&shape))
	if err := hrErr(r); err != nil {
		return fmt.Errorf("GetFramePointerShape: %w", err)
	}
	if int(required) > len(buf) {
		return fmt.Errorf("GetFramePointerShape: required %d bytes with a %d byte buffer", required, len(buf))
	}
	height := int(shape.Height)
	if shape.Type == pointerShapeMono {
		height /= 2
	}
	if shape.Width == 0 || height <= 0 || shape.Pitch == 0 || int(shape.Pitch)*int(shape.Height) > len(buf) {
		g.cursor.shape = nil
		return nil
	}
	if shape.Type != g.cursor.kind || int(shape.Width) != g.cursor.width || height != g.cursor.height {
		g.cursorStage.release()
		g.cursorStage = nil
	}
	g.cursor.kind = shape.Type
	g.cursor.width = int(shape.Width)
	g.cursor.height = height
	g.cursor.pitch = int(shape.Pitch)
	g.cursor.shape = append(g.cursor.shape[:0], buf[:int(shape.Pitch)*int(shape.Height)]...)
	return nil
}

// clip returns the cursor/screen intersection: x,y are screen coordinates,
// and skipX/skipY are where that intersection starts in the cursor shape.
func (c *dxgiCursor) clip(fw, fh int) (x, y, w, h, skipX, skipY int, ok bool) {
	if !c.visible || len(c.shape) == 0 || c.width <= 0 || c.height <= 0 {
		return 0, 0, 0, 0, 0, 0, false
	}
	x0, y0 := max(c.x, 0), max(c.y, 0)
	x1, y1 := min(c.x+c.width, fw), min(c.y+c.height, fh)
	if x1 <= x0 || y1 <= y0 {
		return 0, 0, 0, 0, 0, 0, false
	}
	return x0, y0, x1 - x0, y1 - y0, x0 - c.x, y0 - c.y, true
}

func blendChannel(src, dst byte, alpha uint32) byte {
	return byte((uint32(src)*alpha + uint32(dst)*(255-alpha) + 127) / 255)
}

// compositeCursor alpha-blends, replaces, or XORs c over tightly pitched or
// strided BGRA pixels. It implements the three DXGI pointer shape encodings;
// monochrome and masked-color cursors inherently depend on the pixels behind
// them, so compositing is done in software even on the GPU path (over only
// the cursor-sized rectangle).
func compositeCursor(dst []byte, stride, fw, fh int, c *dxgiCursor) {
	x, y, cw, ch, skipX, skipY, ok := c.clip(fw, fh)
	if !ok {
		return
	}
	for row := 0; row < ch; row++ {
		for col := 0; col < cw; col++ {
			sx, sy := skipX+col, skipY+row
			di := (y+row)*stride + (x+col)*4
			if di+3 >= len(dst) {
				return
			}
			switch c.kind {
			case pointerShapeColor:
				si := sy*c.pitch + sx*4
				if si+3 >= len(c.shape) {
					return
				}
				a := uint32(c.shape[si+3])
				if a == 0 {
					continue
				}
				if a == 255 {
					dst[di], dst[di+1], dst[di+2] = c.shape[si], c.shape[si+1], c.shape[si+2]
				} else {
					dst[di] = blendChannel(c.shape[si], dst[di], a)
					dst[di+1] = blendChannel(c.shape[si+1], dst[di+1], a)
					dst[di+2] = blendChannel(c.shape[si+2], dst[di+2], a)
				}
				dst[di+3] = 255
			case pointerShapeMaskedColor:
				si := sy*c.pitch + sx*4
				if si+3 >= len(c.shape) {
					return
				}
				if c.shape[si+3] != 0 {
					dst[di] ^= c.shape[si]
					dst[di+1] ^= c.shape[si+1]
					dst[di+2] ^= c.shape[si+2]
				} else {
					dst[di], dst[di+1], dst[di+2] = c.shape[si], c.shape[si+1], c.shape[si+2]
				}
				dst[di+3] = 255
			case pointerShapeMono:
				mask := byte(0x80 >> (sx % 8))
				andI := sy*c.pitch + sx/8
				xorI := (sy+c.height)*c.pitch + sx/8
				if andI >= len(c.shape) || xorI >= len(c.shape) {
					return
				}
				andSet := c.shape[andI]&mask != 0
				xorSet := c.shape[xorI]&mask != 0
				for chn := 0; chn < 3; chn++ {
					if !andSet {
						dst[di+chn] = 0
					}
					if xorSet {
						dst[di+chn] ^= 0xff
					}
				}
				dst[di+3] = 255
			default:
				return
			}
		}
	}
}

// overlayCursorGPU composites the cursor into an encoder texture. The desktop
// itself stays on the GPU; only the cursor-sized rectangle makes a readback
// round trip because monochrome and masked-color cursor pixels are defined as
// operations against the pixels underneath them.
func (g *dxgiGrabber) overlayCursorGPU(dstTex *com, dstSubresource uintptr) error {
	x, y, cw, ch, skipX, skipY, ok := g.cursor.clip(g.tw, g.th)
	if !ok {
		return nil
	}
	var desc d3d11Texture2DDesc
	dstTex.call(vTexture2DGetDesc, ptr(&desc))
	switch desc.Format {
	case fmtB8G8R8A8, fmtB8G8R8X8, fmtB8G8R8A8sRGB:
	default:
		return fmt.Errorf("encoder texture format %d isn't 8-bit BGRA; cursor compositing can't run", desc.Format)
	}
	if g.cursorStage == nil {
		desc.Width, desc.Height = uint32(g.cursor.width), uint32(g.cursor.height)
		desc.MipLevels, desc.ArraySize, desc.SampleCount, desc.SampleQuality = 1, 1, 1, 0
		desc.Usage, desc.BindFlags, desc.CPUAccessFlags, desc.MiscFlags = d3d11UsageStaging, 0, d3d11CPURead|d3d11CPUWrite, 0
		if err := hrErr(g.fdev.call(vDeviceCreateTexture2D, ptr(&desc), 0, ptr(&g.cursorStage))); err != nil {
			return fmt.Errorf("CreateTexture2D (cursor): %w", err)
		}
	}
	screenBox := d3d11Box{Left: uint32(x), Top: uint32(y), Right: uint32(x + cw), Bottom: uint32(y + ch), Back: 1}
	g.fctx.call(vContextCopySubregion, uintptr(unsafe.Pointer(g.cursorStage)), 0, uintptr(skipX), uintptr(skipY), 0, uintptr(unsafe.Pointer(dstTex)), dstSubresource, ptr(&screenBox))
	var m d3d11Mapped
	if err := hrErr(g.fctx.call(vContextMap, uintptr(unsafe.Pointer(g.cursorStage)), 0, d3d11MapReadWrite, 0, ptr(&m))); err != nil {
		return fmt.Errorf("Map (cursor): %w", err)
	}
	pix := unsafe.Slice((*byte)(m.Data), int(m.RowPitch)*g.cursor.height)
	local := g.cursor
	local.x, local.y = 0, 0
	compositeCursor(pix, int(m.RowPitch), g.cursor.width, g.cursor.height, &local)
	g.fctx.call(vContextUnmap, uintptr(unsafe.Pointer(g.cursorStage)), 0)
	cursorBox := d3d11Box{Left: uint32(skipX), Top: uint32(skipY), Right: uint32(skipX + cw), Bottom: uint32(skipY + ch), Back: 1}
	g.fctx.call(vContextCopySubregion, uintptr(unsafe.Pointer(dstTex)), dstSubresource, uintptr(x), uintptr(y), 0, uintptr(unsafe.Pointer(g.cursorStage)), 0, ptr(&cursorBox))
	return nil
}

func dxgiPaths(src grabber, desc frame.Description) []pathSpec {
	g, ok := src.(*dxgiGrabber)
	if !ok {
		return nil
	}
	cpu := pathSpec{processor: "cpu", transfer: "readback", hw: av.CPU, format: av.BGRA, cost: 50, readback: true,
		open: func(src grabber, _ *av.HWDevice, _, _ int) (frameProcessor, error) {
			return &dxgiProcessor{source: src.(*dxgiGrabber)}, nil
		}}
	if !g.zerocopy || g.rot != rotIdentity {
		return []pathSpec{cpu}
	}
	gpu := pathSpec{processor: "d3d11", transfer: "copy", hw: av.D3D11, format: av.BGRA, device: desc.Device, cost: 20, copies: 2,
		open: func(src grabber, dev *av.HWDevice, w, h int) (frameProcessor, error) {
			g := src.(*dxgiGrabber)
			if err := g.bindHW(dev, w, h); err != nil {
				return nil, err
			}
			return &dxgiProcessor{source: g, gpu: true}, nil
		}}
	return []pathSpec{gpu, cpu}
}

type dxgiProcessor struct {
	source *dxgiGrabber
	gpu    bool
}

func (p *dxgiProcessor) close() {
	if p.gpu {
		p.source.unbindHW()
	}
}

// bindHW moves the duplication onto the encoder's device. Only unscaled,
// unrotated output can go straight into an encoder frame; anything else falls
// back to the staging path.
func (g *dxgiGrabber) bindHW(dev *av.HWDevice, w, h int) error {
	if g.rot != rotIdentity {
		return fmt.Errorf("rotated output (%d): encoding needs system memory frames", g.rot)
	}
	if w != g.tw || h != g.th {
		return fmt.Errorf("no gpu scaler: %dx%d capture into %dx%d needs system memory frames", g.tw, g.th, w, h)
	}
	fdev := dev.D3D11Device()
	if fdev == nil {
		return errors.New("d3d11va device context has no device")
	}
	var fctx *com
	(*com)(fdev).call(vDeviceImmediateCtx, ptr(&fctx))
	if fctx == nil {
		return errors.New("ID3D11Device::GetImmediateContext failed")
	}
	// DXGI rejects a second duplication of one output within a process, so the
	// current dup has to go before the new one is created. If that fails the
	// staging path re-duplicates on its own device at the next grab.
	g.dup.release()
	g.dup = nil
	var dup *com
	if err := hrErr(g.out1.call(vOutput1DuplicateOut, uintptr(fdev), ptr(&dup))); err != nil {
		fctx.release()
		return fmt.Errorf("DuplicateOutput on the encoder's device: %w", err)
	}
	g.dup = dup
	g.fdev = (*com)(fdev) // not ours: the HWDevice owns the device
	g.fctx = fctx         // ours to release (GetImmediateContext adds a ref)
	g.hwMode = true
	g.hwLast.release()
	g.hwLast = nil
	g.cursorStage.release()
	g.cursorStage = nil
	g.have, g.fresh = false, true
	return nil
}

func (g *dxgiGrabber) unbindHW() {
	g.hwMode = false
	g.hwLast.release()
	g.hwLast = nil
	g.cursorStage.release()
	g.cursorStage = nil
	g.fctx.release()
	g.fctx, g.fdev = nil, nil
	// The dup was created on the encoder's device, which goes away with the
	// encoder; the next grab re-duplicates on our own device.
	g.dup.release()
	g.dup = nil
	g.have = false
}

func (p *dxgiProcessor) process(src *frame.Frame, dst av.Frame) error {
	g := p.source
	tex, ok := src.Native.(*com)
	if !ok || tex == nil || p.gpu != g.hwMode {
		return errors.New("invalid DXGI frame for processor")
	}
	if !p.gpu {
		return g.deliver(tex, dst.Bytes())
	}
	// D3D11 encoder frames carry a texture and a slice index.
	target := (*com)(dst.Data(0))
	subresource := uintptr(dst.Data(1))
	g.fctx.call(vContextCopySubregion, uintptr(unsafe.Pointer(target)), subresource, 0, 0, 0, uintptr(unsafe.Pointer(tex)), 0, 0)
	return g.overlayCursorGPU(target, subresource)
}

// take copies the acquired desktop texture into the hold texture (staging for
// the cpu path, hwLast for zero copy). A frame without a present time is only
// a cursor update; the image is unchanged.
func (g *dxgiGrabber) take(res *com, info *dxgiFrameInfo) error {
	if err := g.updatePointer(info); err != nil {
		return err
	}
	if info.LastPresentTime == 0 && !g.fresh {
		return nil
	}
	var tex *com
	if err := hrErr(res.call(vQueryInterface, ptr(&iidID3D11Texture2D), ptr(&tex))); err != nil {
		return fmt.Errorf("desktop resource isn't a texture: %w", err)
	}
	defer tex.release()
	dst, ctx, dev := &g.stage, g.ctx, g.dev
	if g.hwMode {
		dst, ctx, dev = &g.hwLast, g.fctx, g.fdev
	}
	if *dst == nil {
		var d d3d11Texture2DDesc
		tex.call(vTexture2DGetDesc, ptr(&d))
		switch d.Format {
		case fmtB8G8R8A8, fmtB8G8R8X8, fmtB8G8R8A8sRGB:
		default:
			return fmt.Errorf("desktop texture format %d isn't 8-bit BGRA", d.Format)
		}
		if int(d.Width) != g.tw || int(d.Height) != g.th {
			return fmt.Errorf("desktop texture is %dx%d, duplication says %dx%d", d.Width, d.Height, g.tw, g.th)
		}
		d.MipLevels, d.ArraySize, d.SampleCount, d.SampleQuality = 1, 1, 1, 0
		if g.hwMode {
			d.Usage, d.BindFlags, d.CPUAccessFlags, d.MiscFlags = d3d11UsageDefault, 0, 0, 0
		} else {
			d.Usage, d.BindFlags, d.CPUAccessFlags, d.MiscFlags = d3d11UsageStaging, 0, d3d11CPURead, 0
		}
		if err := hrErr(dev.call(vDeviceCreateTexture2D, ptr(&d), 0, uintptr(unsafe.Pointer(dst)))); err != nil {
			return fmt.Errorf("CreateTexture2D (hold): %w", err)
		}
	}
	ctx.call(vContextCopyResource, uintptr(unsafe.Pointer(*dst)), uintptr(unsafe.Pointer(tex)))
	g.have, g.fresh = true, false
	return nil
}

func (g *dxgiGrabber) deliver(tex *com, dst []byte) error {
	var m d3d11Mapped
	if err := hrErr(g.ctx.call(vContextMap, uintptr(unsafe.Pointer(tex)), 0, d3d11MapRead, 0, ptr(&m))); err != nil {
		return fmt.Errorf("Map (staging): %w", err)
	}
	defer g.ctx.call(vContextUnmap, uintptr(unsafe.Pointer(tex)), 0)
	pitch := int(m.RowPitch)
	src := unsafe.Slice((*byte)(m.Data), pitch*(g.th-1)+g.tw*4)
	packBGRA(dst, src, pitch, g.tw, g.th, g.rot)
	compositeCursor(dst, g.w*4, g.w, g.h, &g.cursor)
	return nil
}

// packBGRA writes the tw x th texture (rows pitch bytes apart) into dst as
// tightly packed BGRA, undoing the output's rotation so dst is upright.
func packBGRA(dst, src []byte, pitch, tw, th int, rot uint32) {
	row := tw * 4
	switch rot {
	case rot90, rot180, rot270:
	default:
		if pitch == row {
			copy(dst, src[:row*th])
			return
		}
		for y := 0; y < th; y++ {
			copy(dst[y*row:(y+1)*row], src[y*pitch:y*pitch+row])
		}
		return
	}
	p := pitch / 4
	s := unsafe.Slice((*uint32)(unsafe.Pointer(&src[0])), p*(th-1)+tw)
	d := unsafe.Slice((*uint32)(unsafe.Pointer(&dst[0])), tw*th)
	switch rot {
	case rot90: // dst is th wide, tw tall
		for y := 0; y < tw; y++ {
			for x := 0; x < th; x++ {
				d[y*th+x] = s[(th-1-x)*p+y]
			}
		}
	case rot180:
		for y := 0; y < th; y++ {
			for x := 0; x < tw; x++ {
				d[y*tw+x] = s[(th-1-y)*p+tw-1-x]
			}
		}
	case rot270:
		for y := 0; y < tw; y++ {
			for x := 0; x < th; x++ {
				d[y*th+x] = s[x*p+tw-1-y]
			}
		}
	}
}

func (g *dxgiGrabber) interrupt() { g.stop.Store(true) }

func (g *dxgiGrabber) close() error {
	g.unbindHW()
	g.stage.release()
	g.cursorStage.release()
	g.dup.release()
	g.ctx.release()
	g.dev.release()
	g.out1.release()
	g.stage, g.cursorStage, g.dup, g.ctx, g.dev, g.out1 = nil, nil, nil, nil, nil, nil
	if g.desk != 0 {
		// CloseDesktop fails while this thread is still assigned to the desktop.
		if g.orig != 0 {
			procSetThreadDesktop.Call(g.orig)
		}
		procCloseDesktop.Call(g.desk)
		g.desk = 0
	}
	if g.timer {
		procTimeEndPeriod.Call(1)
		g.timer = false
	}
	return nil
}
