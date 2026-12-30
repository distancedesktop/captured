//go:build linux

package pipelines

import "testing"

func TestCursorLayoutPosition(t *testing.T) {
	plane := drmModePlane{FbID: 42, CrtcID: 7}
	layout := cursorLayout{x: 2, y: 0, fb: 1, crtc: 3}
	for _, tc := range []struct {
		name   string
		layout cursorLayout
		values []uint64
		x, y   int
		ok     bool
	}{
		{"negative edges", layout, []uint64{^uint64(4), 42, 0xfffffff0, 7}, -16, -5, true},
		{"origin", layout, []uint64{0, 42, 0, 7}, 0, 0, true},
		{"new framebuffer", layout, []uint64{1, 43, 2, 7}, 0, 0, false},
		{"new crtc", layout, []uint64{1, 42, 2, 8}, 0, 0, false},
		{"no binding properties", cursorLayout{x: 1, y: 0, fb: -1, crtc: -1}, []uint64{12, 34}, 34, 12, true},
		{"missing x", cursorLayout{x: -1, y: 0, fb: -1, crtc: -1}, []uint64{12}, 0, 0, false},
		{"missing y", cursorLayout{x: 0, y: -1, fb: -1, crtc: -1}, []uint64{12}, 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x, y, ok := tc.layout.position(plane, tc.values)
			if x != tc.x || y != tc.y || ok != tc.ok {
				t.Fatalf("got (%d,%d,%t), want (%d,%d,%t)", x, y, ok, tc.x, tc.y, tc.ok)
			}
		})
	}
}
