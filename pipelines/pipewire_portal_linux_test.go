//go:build linux

package pipelines

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

func TestTokenStore(t *testing.T) {
	s := tokenStore{filepath.Join(t.TempDir(), "state", "distance")}
	if s.load("display-1") != "" {
		t.Fatal("empty store returned a token")
	}
	if err := s.save("display-1", "tok-a"); err != nil {
		t.Fatal(err)
	}
	if err := s.save("display-2", "tok-b"); err != nil {
		t.Fatal(err)
	}
	if s.load("display-1") != "tok-a" || s.load("display-2") != "tok-b" {
		t.Fatal("tokens are not keyed per display")
	}
	fi, err := os.Stat(s.path("display-1"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v err %v", fi.Mode(), err)
	}
	di, _ := os.Stat(s.dir)
	if di.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v", di.Mode())
	}
	// replace
	s.save("display-1", "tok-c")
	if s.load("display-1") != "tok-c" {
		t.Fatal("not replaced")
	}
	// no temp files left behind
	ents, _ := os.ReadDir(s.dir)
	if len(ents) != 2 {
		t.Fatalf("leftover files: %v", ents)
	}
	s.drop("display-1")
	if s.load("display-1") != "" || s.load("display-2") != "tok-b" {
		t.Fatal("drop touched the wrong token")
	}
	if s.save("x", "bad\ntoken") == nil {
		t.Fatal("accepted invalid token")
	}
	if strings.Contains(s.path("../../etc/x"), "..") {
		t.Fatal("key escaped the dir")
	}
}

func TestTokenStoreDefaultDir(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "/tmp/xs")
	if d := defaultTokenStore().dir; d != "/tmp/xs/distance" {
		t.Fatal(d)
	}
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("HOME", "/home/u")
	if d := defaultTokenStore().dir; d != "/home/u/.local/state/distance" {
		t.Fatal(d)
	}
}

func TestSelectSourcesOptions(t *testing.T) {
	o := selectSourcesOptions("h", 5, 7, "rt")
	if o["types"].Value() != uint32(1) || o["multiple"].Value() != false ||
		o["cursor_mode"].Value() != uint32(2) || o["persist_mode"].Value() != uint32(2) ||
		o["restore_token"].Value() != "rt" || o["handle_token"].Value() != "h" {
		t.Fatalf("%v", o)
	}
	o = selectSourcesOptions("h", 3, 1, "rt") // portal v3: no persistence, hidden cursor only
	if _, ok := o["persist_mode"]; ok {
		t.Fatal("persist_mode on v3")
	}
	if _, ok := o["restore_token"]; ok {
		t.Fatal("restore_token on v3")
	}
	if o["cursor_mode"].Value() != uint32(1) {
		t.Fatal("cursor fallback")
	}
	if _, ok := selectSourcesOptions("h", 5, 7, "")["restore_token"]; ok {
		t.Fatal("empty restore token sent")
	}
}

func TestResponseErr(t *testing.T) {
	if responseErr("x", 0) != nil {
		t.Fatal()
	}
	if !errors.Is(responseErr("x", 1), errPortalCancelled) || !errors.Is(responseErr("x", 2), errPortalFailed) {
		t.Fatal()
	}
}

type fakePortal struct {
	mu       sync.Mutex
	props    map[string]uint32
	codes    map[string]uint32 // method -> response code
	startFor map[string]uint32 // restore token -> Start code override
	hang     bool              // Start never answers
	calls    []string
	selects  []map[string]dbus.Variant
	newToken string
	closed   int
}

func newFake() *fakePortal {
	return &fakePortal{props: map[string]uint32{"version": 5, "AvailableSourceTypes": 3, "AvailableCursorModes": 7},
		codes: map[string]uint32{}, startFor: map[string]uint32{}, newToken: "new-token"}
}

func (f *fakePortal) property(ctx context.Context, name string) (uint32, error) {
	v, ok := f.props[name]
	if !ok {
		return 0, errors.New("no such name")
	}
	return v, nil
}

func (f *fakePortal) request(ctx context.Context, method, token string, args ...any) (uint32, map[string]dbus.Variant, error) {
	f.mu.Lock()
	f.calls = append(f.calls, method)
	f.mu.Unlock()
	switch method {
	case "CreateSession":
		return f.codes[method], map[string]dbus.Variant{"session_handle": dbus.MakeVariant("/sess/1")}, nil
	case "SelectSources":
		o := args[1].(map[string]dbus.Variant)
		f.mu.Lock()
		f.selects = append(f.selects, o)
		f.mu.Unlock()
		return f.codes[method], nil, nil
	case "Start":
		if f.hang {
			<-ctx.Done()
			return 0, nil, ctx.Err()
		}
		f.mu.Lock()
		o := f.selects[len(f.selects)-1]
		f.mu.Unlock()
		if rt, ok := o["restore_token"]; ok {
			if c := f.startFor[rt.Value().(string)]; c != 0 {
				return c, nil, nil
			}
		}
		if c := f.codes[method]; c != 0 {
			return c, nil, nil
		}
		type stream = struct {
			Node  uint32
			Props map[string]dbus.Variant
		}
		return 0, map[string]dbus.Variant{
			"streams":       dbus.MakeVariant([]stream{{Node: 42, Props: map[string]dbus.Variant{"size": dbus.MakeVariant(struct{ W, H int32 }{1920, 1080})}}}),
			"restore_token": dbus.MakeVariant(f.newToken),
		}, nil
	}
	return 0, nil, errors.New("unexpected " + method)
}

func (f *fakePortal) openRemote(ctx context.Context, s dbus.ObjectPath) (*os.File, error) {
	return os.Open(os.DevNull)
}
func (f *fakePortal) closeSession(dbus.ObjectPath) { f.mu.Lock(); f.closed++; f.mu.Unlock() }
func (f *fakePortal) close()                       {}

func opts(t *testing.T) (portalOptions, *[]string) {
	var states []string
	return portalOptions{key: "display-1", store: tokenStore{t.TempDir()}, timeout: time.Second,
		status: func(s, m string) { states = append(states, s) }}, &states
}

func TestPortalOpenFirstRunWaitsForConsentAndStoresToken(t *testing.T) {
	f := newFake()
	o, states := opts(t)
	st, err := portalOpen(context.Background(), f, o)
	if err != nil {
		t.Fatal(err)
	}
	defer st.remote.Close()
	if st.node != 42 || st.w != 1920 || st.h != 1080 {
		t.Fatalf("%+v", st)
	}
	if got := strings.Join(f.calls, ","); got != "CreateSession,SelectSources,Start" {
		t.Fatal(got)
	}
	if len(*states) != 2 || (*states)[1] != StateWaitingForConsent {
		t.Fatalf("states %v", *states)
	}
	if o.store.load("display-1") != "new-token" {
		t.Fatal("token not stored")
	}
	if _, ok := f.selects[0]["restore_token"]; ok {
		t.Fatal("restore token sent on first run")
	}
}

func TestPortalOpenReusesAndReplacesToken(t *testing.T) {
	f := newFake()
	o, states := opts(t)
	o.store.save("display-1", "old")
	f.newToken = "rotated"
	st, err := portalOpen(context.Background(), f, o)
	if err != nil {
		t.Fatal(err)
	}
	st.remote.Close()
	if f.selects[0]["restore_token"].Value() != "old" {
		t.Fatal("stored token not used")
	}
	if o.store.load("display-1") != "rotated" {
		t.Fatal("token not replaced")
	}
	for _, s := range *states {
		if s == StateWaitingForConsent {
			t.Fatal("reported consent wait with a valid token")
		}
	}
}

func TestPortalOpenDropsRejectedToken(t *testing.T) {
	f := newFake()
	f.startFor["stale"] = 2
	o, _ := opts(t)
	o.store.save("display-1", "stale")
	st, err := portalOpen(context.Background(), f, o)
	if err != nil {
		t.Fatal(err)
	}
	st.remote.Close()
	if len(f.selects) != 2 {
		t.Fatalf("expected a retry without the token, got %d selects", len(f.selects))
	}
	if _, ok := f.selects[1]["restore_token"]; ok {
		t.Fatal("retry still sent the rejected token")
	}
	if o.store.load("display-1") != "new-token" || f.closed != 1 {
		t.Fatalf("token %q closed sessions %d", o.store.load("display-1"), f.closed)
	}
}

func TestPortalOpenCancelled(t *testing.T) {
	f := newFake()
	f.codes["Start"] = 1
	o, _ := opts(t)
	o.store.save("display-1", "keep")
	_, err := portalOpen(context.Background(), f, o)
	if !errors.Is(err, errPortalCancelled) {
		t.Fatal(err)
	}
	if o.store.load("display-1") != "keep" {
		t.Fatal("token dropped on a user cancel")
	}
	if f.closed != 1 {
		t.Fatal("session not closed")
	}
}

func TestPortalOpenFailureAndNoStreams(t *testing.T) {
	f := newFake()
	f.codes["SelectSources"] = 2
	o, _ := opts(t)
	if _, err := portalOpen(context.Background(), f, o); !errors.Is(err, errPortalFailed) {
		t.Fatal(err)
	}
}

func TestPortalOpenTimeout(t *testing.T) {
	f := newFake()
	f.hang = true
	o, _ := opts(t)
	o.timeout = 50 * time.Millisecond
	_, err := portalOpen(context.Background(), f, o)
	if !errors.Is(err, errConsentTimeout) || !strings.Contains(err.Error(), "consent") {
		t.Fatal(err)
	}
	if f.closed != 1 {
		t.Fatal("session not closed")
	}
}

func TestPortalOpenParentCancel(t *testing.T) {
	f := newFake()
	f.hang = true
	o, _ := opts(t)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(30 * time.Millisecond); cancel() }()
	_, err := portalOpen(ctx, f, o)
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestProbeNeverCreatesSession(t *testing.T) {
	f := newFake()
	if _, err := portalCheck(context.Background(), f); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("probe made requests: %v", f.calls)
	}
	f.props["AvailableSourceTypes"] = 2
	if _, err := portalCheck(context.Background(), f); err == nil {
		t.Fatal("window-only portal accepted")
	}
	delete(f.props, "version")
	if _, err := portalCheck(context.Background(), f); err == nil {
		t.Fatal("missing portal accepted")
	}
}

func TestGstArgs(t *testing.T) {
	a := strings.Join(gstArgs(7, 1920, 1080), " ")
	for _, w := range []string{"fd=3", "path=7", "width=1920,height=1080", "format=BGRA"} {
		if !strings.Contains(a, w) {
			t.Fatalf("%q missing from %s", w, a)
		}
	}
}

func TestPriorityOrder(t *testing.T) {
	idx := map[string]int{}
	for i, p := range All() {
		idx[p.Name()] = i
	}
	if !(idx["kms_nvidia"] < idx["pipewire_portal"] && idx["pipewire_portal"] < idx["kms_linear"] && idx["kms_linear"] < idx["x11_xshm"]) {
		t.Fatalf("order %v", idx)
	}
	if _, ok := idx["pipewire_mutter"]; ok {
		t.Fatal("mutter still registered")
	}
}

func TestListDisplaysNeedsNoPortal(t *testing.T) {
	ds, err := pipewirePortal{newAPI: func() (portalAPI, error) { t.Fatal("dialled"); return nil, nil }}.ListDisplays(context.Background())
	if err != nil || len(ds) != 1 || ds[0].ID != 1 {
		t.Fatal(ds, err)
	}
}

func TestGstHasElementMissing(t *testing.T) {
	// False whether gst-inspect-1.0 is absent or just doesn't know the element.
	if gstHasElement(context.Background(), "no-such-element-distance") {
		t.Fatal("unknown element reported present")
	}
}

// Every element gstArgs names must be checked by Probe, or a machine missing
// one would show the consent dialog and then capture nothing.
func TestGstElementsCoverArgs(t *testing.T) {
	args := strings.Join(gstArgs(1, 2, 2), " ")
	for _, el := range gstElements {
		if !strings.Contains(args, el.name) {
			t.Errorf("gstElements lists %s but gstArgs doesn't use it", el.name)
		}
	}
	for _, name := range []string{"pipewiresrc", "videoconvert", "videoscale", "fdsink"} {
		found := false
		for _, el := range gstElements {
			found = found || el.name == name
		}
		if !found || !strings.Contains(args, name) {
			t.Errorf("%s: used by gstArgs but not probed", name)
		}
	}
}
