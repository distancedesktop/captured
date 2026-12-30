// Package pipelines owns source discovery, frame processing and capture sessions.
// Platform sources and processors register independently behind build tags.
package pipelines

import (
	"context"
	"errors"
	"fmt"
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

// Auto returns the highest-priority pipeline whose probe passes, plus the
// probe errors of everything it skipped.
func Auto(ctx context.Context) (Pipeline, []error) {
	var skipped []error
	for _, e := range registry {
		if err := e.p.Probe(ctx); err != nil {
			skipped = append(skipped, fmt.Errorf("%s: %w", e.p.Name(), err))
			continue
		}
		// The agent lists displays in the first usable source's namespace.
		// Preserve that namespace, but only pin legacy processors when
		// an alias was explicitly requested.
		if a, ok := e.p.(interface{ automatic() Pipeline }); ok {
			return a.automatic(), skipped
		}
		return e.p, skipped
	}
	return nil, append(skipped, ErrNoPipeline)
}

func pickDisplay(ds []Display, id uint32) (int, error) {
	for i, d := range ds {
		if d.ID == id {
			return i, nil
		}
	}
	return 0, fmt.Errorf("display %d not found (%d available)", id, len(ds))
}
