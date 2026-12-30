//go:build windows

package pipelines

import (
	"errors"
	"testing"

	"distancedesktop/captured/av"
	"distancedesktop/captured/frame"
)

func TestDXGIPaths(t *testing.T) {
	g := &dxgiGrabber{adapter: 2, w: 1920, h: 1080, tw: 1920, th: 1080, rot: rotIdentity, zerocopy: true}
	d := g.describe()
	if d.Source != "dxgi" || d.Memory != frame.D3D11 || d.Device != "2" || d.Width != 1920 || d.Height != 1080 {
		t.Fatalf("description: %+v", d)
	}
	paths := dxgiPaths(g, d)
	if len(paths) != 2 || paths[0].hw != av.D3D11 || paths[0].device != "2" || paths[0].cost != 20 || paths[0].copies != 2 {
		t.Fatalf("paths: %+v", paths)
	}
	if _, err := paths[0].open(g, nil, 1280, 720); err == nil {
		t.Fatal("scaled output accepted by GPU path")
	}
	checkCPU := func() {
		t.Helper()
		paths := dxgiPaths(g, g.describe())
		if len(paths) != 1 || paths[0].hw != av.CPU || !paths[0].readback || paths[0].cost != 50 {
			t.Fatalf("expected staging only, got %+v", paths)
		}
	}
	g.zerocopy = false
	checkCPU()
	g.zerocopy = true
	g.rot = rot90
	checkCPU()
}

func TestDXGIInterruptedAcquire(t *testing.T) {
	g := &dxgiGrabber{}
	g.interrupt()
	if f, err := g.acquire(); f != nil || !errors.Is(err, errInterrupted) {
		t.Fatalf("interrupted acquire returned %v, %v", f, err)
	}
}
