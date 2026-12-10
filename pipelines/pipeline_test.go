package pipelines

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type fakePipe struct {
	name     string
	probeErr error
	startErr error
	started  *[]string
}

func (f fakePipe) Name() string                { return f.name }
func (f fakePipe) Probe(context.Context) error { return f.probeErr }
func (f fakePipe) ListDisplays(context.Context) ([]Display, error) {
	return []Display{{ID: 7}}, nil
}
func (f fakePipe) Start(_ context.Context, id uint32, _ Config) (Session, error) {
	*f.started = append(*f.started, f.name)
	if id != 7 {
		return nil, errors.New("wrong display")
	}
	return nil, f.startErr
}

func TestStartFirstFallsBackAfterDecline(t *testing.T) {
	var started []string
	portal := fakePipe{name: "portal", startErr: errors.New("cancelled"), started: &started}
	kms := fakePipe{name: "kms", started: &started}
	ps, skipped := candidates(context.Background(), []Pipeline{
		fakePipe{name: "nv", probeErr: errors.New("no cap"), started: &started}, portal, kms})
	if len(ps) != 2 || len(skipped) != 1 {
		t.Fatalf("%v %v", ps, skipped)
	}
	p, _, err := StartFirst(context.Background(), ps, 0, Config{})
	if err != nil || p.Name() != "kms" || strings.Join(started, ",") != "portal,kms" {
		t.Fatalf("%v %v %v", p, err, started)
	}
}

func TestStartFirstSingleCandidateKeepsError(t *testing.T) {
	var started []string
	_, _, err := StartFirst(context.Background(), []Pipeline{fakePipe{name: "portal", startErr: errors.New("cancelled"), started: &started}}, 0, Config{})
	if err == nil || err.Error() != "portal: cancelled" {
		t.Fatal(err)
	}
}

func TestStartFirstStopsOnCancel(t *testing.T) {
	var started []string
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ps := []Pipeline{fakePipe{name: "a", startErr: errors.New("x"), started: &started}, fakePipe{name: "b", started: &started}}
	if _, _, err := StartFirst(ctx, ps, 0, Config{}); err == nil || len(started) != 1 {
		t.Fatal(err, started)
	}
}

func TestStartFirstAllFail(t *testing.T) {
	var started []string
	ps := []Pipeline{fakePipe{name: "a", startErr: errors.New("x"), started: &started}, fakePipe{name: "b", startErr: errors.New("y"), started: &started}}
	if _, _, err := StartFirst(context.Background(), ps, 0, Config{}); err == nil || !strings.Contains(err.Error(), "a: x") || !strings.Contains(err.Error(), "b: y") {
		t.Fatal(err)
	}
}
