// Package pipelines holds every capture pipeline captured knows about.
//
// One pipeline per file, named <source>_<capturer>_<os>.go (kms_nvidia_linux.go,
// pipewire_portal_linux.go, ...). Each file registers itself from init() behind
// a build tag, so a binary only ever contains the pipelines its OS can run.
package pipelines

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
)

type Display struct {
	ID          uint32  `json:"id"`
	Name        string  `json:"name,omitempty"`
	Width       int     `json:"width"`
	Height      int     `json:"height"`
	X           int     `json:"x"`
	Y           int     `json:"y"`
	RefreshRate float64 `json:"refresh_rate"`
}

type Pipeline interface {
	Name() string
	// Probe returns nil when the pipeline can run on this machine right now.
	Probe(ctx context.Context) error
	ListDisplays(ctx context.Context) ([]Display, error)
	// Start captures the display and encodes it as cfg says until Close.
	Start(ctx context.Context, displayID uint32, cfg Config) (Session, error)
}

var ErrNoPipeline = errors.New("no capture pipeline available on this machine")

type entry struct {
	p        Pipeline
	priority int
}

var registry []entry

// Register adds a pipeline. Higher priority wins when picking automatically.
func Register(p Pipeline, priority int) {
	registry = append(registry, entry{p, priority})
	sort.SliceStable(registry, func(i, j int) bool { return registry[i].priority > registry[j].priority })
}

func All() []Pipeline {
	out := make([]Pipeline, len(registry))
	for i, e := range registry {
		out[i] = e.p
	}
	return out
}

func Get(name string) (Pipeline, error) {
	for _, e := range registry {
		if e.p.Name() == name {
			return e.p, nil
		}
	}
	return nil, fmt.Errorf("unknown pipeline %q", name)
}

// States reported through Config.Status while Start blocks.
const (
	StateStarting          = "starting"
	StateWaitingForConsent = "waiting_for_consent"
)

// Candidates returns every pipeline whose probe passes, best first, plus the
// probe errors of the ones it skipped.
func Candidates(ctx context.Context) ([]Pipeline, []error) {
	return candidates(ctx, All())
}

func candidates(ctx context.Context, all []Pipeline) ([]Pipeline, []error) {
	var ok []Pipeline
	var skipped []error
	for _, p := range all {
		if err := p.Probe(ctx); err != nil {
			skipped = append(skipped, fmt.Errorf("%s: %w", p.Name(), err))
			continue
		}
		ok = append(ok, p)
	}
	return ok, skipped
}

// Auto returns the highest-priority pipeline whose probe passes, plus the
// probe errors of everything it skipped.
func Auto(ctx context.Context) (Pipeline, []error) {
	ok, skipped := Candidates(ctx)
	if len(ok) == 0 {
		return nil, append(skipped, ErrNoPipeline)
	}
	return ok[0], skipped
}

// StartFirst starts the first candidate that works. displayID 0 means the
// first display each candidate lists. A candidate that fails to start (say the
// user dismissed the portal dialog) is logged and the next is tried; ctx
// cancellation stops the walk. With one candidate its error is returned as is.
func StartFirst(ctx context.Context, cands []Pipeline, displayID uint32, cfg Config) (Pipeline, Session, error) {
	var errs []error
	for _, p := range cands {
		id := displayID
		if id == 0 {
			ds, err := p.ListDisplays(ctx)
			if err == nil && len(ds) == 0 {
				err = errors.New("no displays")
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", p.Name(), err))
				continue
			}
			id = ds[0].ID
		}
		sess, err := p.Start(ctx, id, cfg)
		if err == nil {
			return p, sess, nil
		}
		err = fmt.Errorf("%s: %w", p.Name(), err)
		if ctx.Err() != nil || len(cands) == 1 {
			return nil, nil, err
		}
		log.Printf("%v; trying the next pipeline", err)
		errs = append(errs, err)
	}
	if len(errs) == 0 {
		return nil, nil, ErrNoPipeline
	}
	return nil, nil, errors.Join(errs...)
}

func pickDisplay(ds []Display, id uint32) (int, error) {
	for i, d := range ds {
		if d.ID == id {
			return i, nil
		}
	}
	return 0, fmt.Errorf("display %d not found (%d available)", id, len(ds))
}
