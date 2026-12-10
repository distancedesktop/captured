//go:build linux

package pipelines

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/godbus/dbus/v5"
)

// Client side of org.freedesktop.portal.ScreenCast, behind portalAPI so the
// flow (request tokens, response codes, restore tokens, consent timeout) can be
// tested with a fake in CI, where no portal exists.

const (
	portalDest      = "org.freedesktop.portal.Desktop"
	portalPath      = "/org/freedesktop/portal/desktop"
	portalSC        = "org.freedesktop.portal.ScreenCast"
	portalRequestIf = "org.freedesktop.portal.Request"
	portalSessionIf = "org.freedesktop.portal.Session"

	sourceMonitor = uint32(1)
	cursorHidden  = uint32(1)
	cursorEmbed   = uint32(2)
	persistUntil  = uint32(2) // persist until revoked
)

const (
	defaultConsentTimeout   = 60 * time.Second
	consentNoticeAfterToken = 1500 * time.Millisecond
)

var (
	errPortalCancelled = errors.New("the screen share request was cancelled on the desktop")
	errPortalFailed    = errors.New("the portal refused the screen share")
)

type portalAPI interface {
	// property reads a uint32 property of org.freedesktop.portal.ScreenCast.
	property(ctx context.Context, name string) (uint32, error)
	// request calls a method that returns a Request handle and waits for its
	// Response signal. token is the handle_token already placed in the options
	// argument. The signal is subscribed to before the call is made.
	request(ctx context.Context, method, token string, args ...any) (code uint32, results map[string]dbus.Variant, err error)
	openRemote(ctx context.Context, session dbus.ObjectPath) (*os.File, error)
	closeSession(session dbus.ObjectPath)
	close()
}

// dbusPortal is the real thing, on its own private bus connection so closing
// it also ends every portal session it created, even if we crash.
type dbusPortal struct {
	conn   *dbus.Conn
	obj    dbus.BusObject
	sender string
}

func dialPortal() (*dbusPortal, error) {
	conn, err := dbus.SessionBusPrivate()
	if err != nil {
		return nil, fmt.Errorf("no session bus: %w", err)
	}
	if err := conn.Auth(nil); err != nil {
		conn.Close()
		return nil, err
	}
	if err := conn.Hello(); err != nil {
		conn.Close()
		return nil, err
	}
	if !conn.SupportsUnixFDs() {
		conn.Close()
		return nil, errors.New("session bus does not pass file descriptors")
	}
	sender := strings.ReplaceAll(strings.TrimPrefix(conn.Names()[0], ":"), ".", "_")
	return &dbusPortal{conn: conn, obj: conn.Object(portalDest, portalPath), sender: sender}, nil
}

func (p *dbusPortal) close() { p.conn.Close() }

func (p *dbusPortal) property(ctx context.Context, name string) (uint32, error) {
	var v dbus.Variant
	if err := p.obj.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, portalSC, name).Store(&v); err != nil {
		return 0, err
	}
	n, ok := v.Value().(uint32)
	if !ok {
		return 0, fmt.Errorf("%s: unexpected type %T", name, v.Value())
	}
	return n, nil
}

func (p *dbusPortal) request(ctx context.Context, method, token string, args ...any) (uint32, map[string]dbus.Variant, error) {
	path := dbus.ObjectPath(fmt.Sprintf("%s/request/%s/%s", portalPath, p.sender, token))
	match := []dbus.MatchOption{
		dbus.WithMatchObjectPath(path),
		dbus.WithMatchInterface(portalRequestIf),
		dbus.WithMatchMember("Response"),
	}
	if err := p.conn.AddMatchSignalContext(ctx, match...); err != nil {
		return 0, nil, err
	}
	sigs := make(chan *dbus.Signal, 8)
	p.conn.Signal(sigs)
	defer func() {
		p.conn.RemoveSignal(sigs)
		p.conn.RemoveMatchSignal(match...)
	}()
	var handle dbus.ObjectPath
	if err := p.obj.CallWithContext(ctx, portalSC+"."+method, 0, args...).Store(&handle); err != nil {
		return 0, nil, err
	}
	if handle != path {
		return 0, nil, fmt.Errorf("portal returned request %s, expected %s", handle, path)
	}
	for {
		select {
		case s, ok := <-sigs:
			if !ok {
				return 0, nil, errors.New("session bus connection closed")
			}
			if s.Path != path || len(s.Body) < 2 {
				continue
			}
			code, _ := s.Body[0].(uint32)
			res, _ := s.Body[1].(map[string]dbus.Variant)
			return code, res, nil
		case <-ctx.Done():
			// Dismisses a pending dialog.
			p.conn.Object(portalDest, path).Call(portalRequestIf+".Close", 0)
			return 0, nil, ctx.Err()
		}
	}
}

func (p *dbusPortal) openRemote(ctx context.Context, session dbus.ObjectPath) (*os.File, error) {
	var fd dbus.UnixFD
	err := p.obj.CallWithContext(ctx, portalSC+".OpenPipeWireRemote", 0, session, map[string]dbus.Variant{}).Store(&fd)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), "pipewire-remote"), nil
}

func (p *dbusPortal) closeSession(session dbus.ObjectPath) {
	p.conn.Object(portalDest, session).Call(portalSessionIf+".Close", 0)
}

// portalStream is one granted screen cast.
type portalStream struct {
	node    uint32
	w, h    int // 0 when the portal didn't say
	session dbus.ObjectPath
	remote  *os.File // PipeWire connection fd, owned by the stream
}

// portalOptions are the knobs of a start.
type portalOptions struct {
	key     string // restore token key (per display)
	store   tokenStore
	timeout time.Duration
	status  func(state, msg string)
}

func (o *portalOptions) notify(state, msg string) {
	log.Printf("portal: %s: %s", state, msg)
	if o.status != nil {
		o.status(state, msg)
	}
}

var tokenSeq atomic.Uint64

func newToken(prefix string) string {
	var b [6]byte
	rand.Read(b[:])
	return fmt.Sprintf("%s_%s_%d", prefix, hex.EncodeToString(b[:]), tokenSeq.Add(1))
}

func selectSourcesOptions(handle string, version, cursorModes uint32, restore string) map[string]dbus.Variant {
	cursor := cursorEmbed // nothing downstream renders metadata cursors yet
	if cursorModes&cursorEmbed == 0 {
		cursor = cursorHidden
	}
	o := map[string]dbus.Variant{
		"handle_token": dbus.MakeVariant(handle),
		"types":        dbus.MakeVariant(sourceMonitor),
		"multiple":     dbus.MakeVariant(false),
		"cursor_mode":  dbus.MakeVariant(cursor),
	}
	if version >= 4 {
		o["persist_mode"] = dbus.MakeVariant(persistUntil)
		if restore != "" {
			o["restore_token"] = dbus.MakeVariant(restore)
		}
	}
	return o
}

func startOptions(handle string) map[string]dbus.Variant {
	return map[string]dbus.Variant{"handle_token": dbus.MakeVariant(handle)}
}

// responseErr maps a Response code: 0 success, 1 user cancelled, 2 other.
func responseErr(step string, code uint32) error {
	switch code {
	case 0:
		return nil
	case 1:
		return fmt.Errorf("%s: %w", step, errPortalCancelled)
	default:
		return fmt.Errorf("%s: %w (code %d)", step, errPortalFailed, code)
	}
}

// portalCheck is what Probe does: no session, so no dialog.
func portalCheck(ctx context.Context, api portalAPI) (version uint32, err error) {
	version, err = api.property(ctx, "version")
	if err != nil {
		return 0, fmt.Errorf("no ScreenCast portal (xdg-desktop-portal and a backend for this desktop): %w", err)
	}
	types, err := api.property(ctx, "AvailableSourceTypes")
	if err != nil {
		return 0, err
	}
	if types&sourceMonitor == 0 {
		return 0, errors.New("portal backend cannot share monitors")
	}
	return version, nil
}

// portalOpen runs CreateSession -> SelectSources -> Start -> OpenPipeWireRemote.
// A stored restore token that the portal rejects is dropped and the whole
// sequence is retried once without it.
func portalOpen(ctx context.Context, api portalAPI, o portalOptions) (*portalStream, error) {
	if o.timeout <= 0 {
		o.timeout = defaultConsentTimeout
	}
	token := o.store.load(o.key)
	st, err := portalOpenOnce(ctx, api, o, token)
	if err != nil && token != "" && ctx.Err() == nil &&
		!errors.Is(err, errPortalCancelled) && !errors.Is(err, errConsentTimeout) {
		log.Printf("portal: restore token rejected (%v); asking again", err)
		o.store.drop(o.key)
		return portalOpenOnce(ctx, api, o, "")
	}
	return st, err
}

var errConsentTimeout = errors.New("timed out")

func portalOpenOnce(ctx context.Context, api portalAPI, o portalOptions, restore string) (st *portalStream, err error) {
	o.notify(StateStarting, "opening ScreenCast portal session")
	version, err := portalCheck(ctx, api)
	if err != nil {
		return nil, err
	}
	var cursorModes uint32
	if version >= 2 {
		cursorModes, _ = api.property(ctx, "AvailableCursorModes")
	}

	step := func(d time.Duration) (context.Context, context.CancelFunc) { return context.WithTimeout(ctx, d) }

	// CreateSession
	cctx, cancel := step(15 * time.Second)
	ht := newToken("captured")
	code, res, err := api.request(cctx, "CreateSession", ht, map[string]dbus.Variant{
		"handle_token":         dbus.MakeVariant(ht),
		"session_handle_token": dbus.MakeVariant(newToken("captured_s")),
	})
	cancel()
	if err != nil {
		return nil, fmt.Errorf("CreateSession: %w", err)
	}
	if err := responseErr("CreateSession", code); err != nil {
		return nil, err
	}
	sh, _ := res["session_handle"].Value().(string)
	if sh == "" {
		return nil, errors.New("CreateSession: no session_handle in response")
	}
	session := dbus.ObjectPath(sh)
	defer func() {
		if err != nil {
			api.closeSession(session)
			if st != nil && st.remote != nil {
				st.remote.Close()
			}
			st = nil
		}
	}()

	// SelectSources
	cctx, cancel = step(15 * time.Second)
	ht = newToken("captured")
	code, _, err = api.request(cctx, "SelectSources", ht, session, selectSourcesOptions(ht, version, cursorModes, restore))
	cancel()
	if err != nil {
		return nil, fmt.Errorf("SelectSources: %w", err)
	}
	if err = responseErr("SelectSources", code); err != nil {
		return nil, err
	}

	// Start: the only step that may wait for a human.
	if restore == "" {
		o.notify(StateWaitingForConsent, fmt.Sprintf("waiting for consent: pick a screen in the dialog on the desktop (gives up after %v)", o.timeout))
	}
	sctx, scancel := context.WithTimeout(ctx, o.timeout)
	defer scancel()
	if restore != "" {
		// With a token no dialog is expected; say so only if it drags on.
		t := time.AfterFunc(consentNoticeAfterToken, func() {
			o.notify(StateWaitingForConsent, "the portal is asking for consent again; answer the dialog on the desktop")
		})
		defer t.Stop()
	}
	ht = newToken("captured")
	code, res, err = api.request(sctx, "Start", ht, session, "", startOptions(ht))
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			return nil, fmt.Errorf("Start: %w after %v waiting for consent on the desktop; nobody answered the portal dialog", errConsentTimeout, o.timeout)
		}
		return nil, fmt.Errorf("Start: %w", err)
	}
	if err = responseErr("Start", code); err != nil {
		return nil, err
	}
	var streams []struct {
		Node  uint32
		Props map[string]dbus.Variant
	}
	if v, ok := res["streams"]; ok {
		if serr := v.Store(&streams); serr != nil {
			return nil, fmt.Errorf("Start: bad streams: %w", serr)
		}
	}
	if len(streams) == 0 {
		return nil, errors.New("Start: portal granted no streams")
	}
	st = &portalStream{node: streams[0].Node, session: session}
	if sv, ok := streams[0].Props["size"]; ok {
		var sz struct{ W, H int32 }
		if sv.Store(&sz) == nil && sz.W > 0 && sz.H > 0 {
			st.w, st.h = int(sz.W), int(sz.H)
		}
	}
	if tv, ok := res["restore_token"]; ok {
		if t, _ := tv.Value().(string); t != "" {
			if serr := o.store.save(o.key, t); serr != nil {
				log.Printf("portal: not saving restore token: %v", serr)
			}
		}
	}

	cctx, cancel = step(15 * time.Second)
	defer cancel()
	st.remote, err = api.openRemote(cctx, session)
	if err != nil {
		st = nil
		return nil, fmt.Errorf("OpenPipeWireRemote: %w", err)
	}
	return st, nil
}
