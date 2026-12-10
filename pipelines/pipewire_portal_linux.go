//go:build linux

package pipelines

// pipewire_portal: org.freedesktop.portal.ScreenCast + PipeWire, the generic
// Wayland (and GNOME, KDE, COSMIC, wlroots with xdg-desktop-portal-wlr) way to
// capture a monitor. It replaces pipewire_mutter, which used GNOME's private
// D-Bus API and so only ever worked on GNOME.
//
// Consuming the PipeWire node: two options were weighed.
//
//  (a) Native libpipewire through purego. This is the way to get DMA-BUF with
//      modifiers and zero-copy into EGL -> CUDA/VAAPI. It is not shipped here:
//      there are no libpipewire/SPA headers on the build machine, and SPA is
//      mostly inline functions and macros, so the pod builder for
//      EnumFormat/ParamBuffers, the spa_hook/pw_stream_events vtables and the
//      thread loop would all be hand-rolled and could only be checked against
//      one desktop. A subtly wrong pod negotiates nothing or corrupts buffers,
//      and that is hard to debug in the field. Half-working native code is
//      worse than none.
//  (b) gst-launch-1.0 pipewiresrc, handed the portal's PipeWire fd (a pipe
//      end inherited as fd 3, `pipewiresrc fd=3 path=<node>`), converting to
//      BGRA in system memory into the existing grab path. GStreamer already
//      negotiates formats correctly on every compositor. Shipped.
//
// The consumer sits behind portalSource so a native backend can replace the
// subprocess later without touching the portal handshake, restore tokens or
// session code. Follow-up: native DMA-BUF import into the EGL/CUDA code in
// egl_linux.go and kms_nvidia_linux.go.
//
// Frames arrive when the compositor has something new to show; an idle
// desktop sends about one keepalive frame a second.
//
// Consent: the first Start per display shows a dialog on the desktop. The
// portal returns a restore token (persist_mode=2) which is stored per display
// (portal_tokens_linux.go) so later starts show nothing. Probe and
// ListDisplays never open a session, so they never show a dialog.
//
// Priority 20, below kms_nvidia and dxgi (30) and above kms_linear (10) and
// x11_xshm (5): kms_nvidia needs no prompt and is zero-copy on the GPU, so
// when its probe passes (it has CAP_SYS_ADMIN) it wins; otherwise the portal
// is better than KMS linear (only works on a few drivers, no cursor) and X11
// (not available on Wayland). If the user declines or the timeout hits, auto
// falls back to the next pipeline.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"sync"
	"time"
)

type pipewirePortal struct {
	newAPI func() (portalAPI, error) // nil: the real session bus
	store  func() tokenStore         // nil: the default state dir
}

func init() { Register(pipewirePortal{}, 20) }

func (pipewirePortal) Name() string { return "pipewire_portal" }

func (p pipewirePortal) api() (portalAPI, error) {
	if p.newAPI != nil {
		return p.newAPI()
	}
	return dialPortal()
}

func (p pipewirePortal) tokens() tokenStore {
	if p.store != nil {
		return p.store()
	}
	return defaultTokenStore()
}

// Probe only reads portal properties; it never creates a session.
func (p pipewirePortal) Probe(ctx context.Context) error {
	if _, err := exec.LookPath("gst-launch-1.0"); err != nil {
		return errors.New("gst-launch-1.0 not found (gstreamer1.0-tools + gstreamer1.0-pipewire)")
	}
	// Check the plugin too, before any dialog: with gst-launch present but
	// pipewiresrc missing, the user would approve capture and then get no frames.
	for _, el := range gstElements {
		if !gstHasElement(ctx, el.name) {
			return fmt.Errorf("the GStreamer %s element is missing (%s)", el.name, el.pkg)
		}
	}
	api, err := p.api()
	if err != nil {
		return err
	}
	defer api.close()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err = portalCheck(ctx, api)
	return err
}

// gstElements are what gstArgs uses, with the Debian/Ubuntu package that
// ships each.
var gstElements = []struct{ name, pkg string }{
	{"pipewiresrc", "gstreamer1.0-pipewire"},
	{"videoconvert", "gstreamer1.0-plugins-base"},
	{"videoscale", "gstreamer1.0-plugins-base"},
	{"fdsink", "gstreamer1.0-plugins-core"},
}

// gstHasElement reports whether gst-inspect-1.0 knows the element.
func gstHasElement(ctx context.Context, name string) bool {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "gst-inspect-1.0", "--exists", name).Run() == nil
}

// ListDisplays: the portal cannot enumerate monitors without a dialog, so one
// placeholder display is listed. The user picks the real monitor in the portal
// dialog. The display id is the slot the restore token is stored under:
// id 1 is the default; any other id is an independent slot with its own token
// and its own dialog, which is how a second monitor is captured.
func (pipewirePortal) ListDisplays(ctx context.Context) ([]Display, error) {
	return []Display{{ID: 1, Name: "portal (chosen by user)"}}, nil
}

func (p pipewirePortal) Start(ctx context.Context, displayID uint32, cfg Config) (Session, error) {
	fps := clampFPS(cfg.FPS)
	return startSession(ctx, func() (grabber, error) {
		api, err := p.api()
		if err != nil {
			return nil, err
		}
		st, err := portalOpen(ctx, api, portalOptions{
			key: "display-" + strconv.FormatUint(uint64(displayID), 10), store: p.tokens(),
			timeout: cfg.ConsentTimeout, status: cfg.Status,
		})
		if err != nil {
			api.close()
			return nil, err
		}
		g, err := newPortalGrabber(ctx, api, st, fps)
		if err != nil {
			api.closeSession(st.session)
			st.remote.Close()
			api.close()
			return nil, err
		}
		return g, nil
	}, cfg, false)
}

// portalGrabber pulls BGRA frames out of a gst-launch-1.0 child.
type portalGrabber struct {
	api  portalAPI
	st   *portalStream
	cmd  *exec.Cmd
	out  io.ReadCloser
	w, h int
	once sync.Once
}

func gstArgs(node uint32, w, h int) []string {
	return []string{"-q",
		"pipewiresrc", "fd=3", "path=" + strconv.FormatUint(uint64(node), 10), "keepalive-time=1000",
		"!", "videoconvert", "chroma-mode=none", "dither=none",
		"!", "videoscale",
		"!", fmt.Sprintf("video/x-raw,format=BGRA,width=%d,height=%d", w, h),
		"!", "fdsink", "fd=1", "sync=false",
	}
}

var capsRe = regexp.MustCompile(`width=\(int\)(\d+), height=\(int\)(\d+)`)

// probeSize learns the stream size from negotiated caps when the portal did
// not report one.
func probeSize(ctx context.Context, st *portalStream) (int, int, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "gst-launch-1.0", "-v",
		"pipewiresrc", "fd=3", "path="+strconv.FormatUint(uint64(st.node), 10), "num-buffers=1",
		"!", "fakesink")
	cmd.ExtraFiles = []*os.File{st.remote}
	out, err := cmd.Output()
	if m := capsRe.FindSubmatch(out); m != nil {
		w, _ := strconv.Atoi(string(m[1]))
		h, _ := strconv.Atoi(string(m[2]))
		return w, h, nil
	}
	if err == nil {
		err = errors.New("no caps in gst output")
	}
	return 0, 0, fmt.Errorf("could not determine stream size: %w", err)
}

func newPortalGrabber(ctx context.Context, api portalAPI, st *portalStream, fps int) (*portalGrabber, error) {
	w, h := st.w, st.h
	if w == 0 || h == 0 {
		var err error
		if w, h, err = probeSize(ctx, st); err != nil {
			return nil, err
		}
	}
	w, h = w&^1, h&^1
	g := &portalGrabber{api: api, st: st, w: w, h: h}
	g.cmd = exec.Command("gst-launch-1.0", gstArgs(st.node, w, h)...)
	g.cmd.Stderr = os.Stderr
	g.cmd.ExtraFiles = []*os.File{st.remote}
	out, err := g.cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	g.out = out
	if err := g.cmd.Start(); err != nil {
		return nil, fmt.Errorf("gst-launch-1.0: %w", err)
	}
	log.Printf("pipewire_portal: node %d, %dx%d", st.node, w, h)
	return g, nil
}

func (g *portalGrabber) size() (int, int) { return g.w, g.h }

func (g *portalGrabber) grab(dst []byte) error {
	_, err := io.ReadFull(g.out, dst)
	if err != nil {
		return fmt.Errorf("pipewire stream ended: %w", err)
	}
	return nil
}

func (g *portalGrabber) interrupt() {
	if g.cmd != nil && g.cmd.Process != nil {
		g.cmd.Process.Kill()
	}
}

// close ends the child, closes the portal session (stopping the compositor's
// "sharing" indicator), the PipeWire fd and the bus connection.
func (g *portalGrabber) close() error {
	g.once.Do(func() {
		g.interrupt()
		if g.cmd != nil && g.cmd.Process != nil {
			g.cmd.Wait()
		}
		g.api.closeSession(g.st.session)
		g.st.remote.Close()
		g.api.close()
	})
	return nil
}
