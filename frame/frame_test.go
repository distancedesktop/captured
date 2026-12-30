package frame

import "testing"

func TestCloseIdempotent(t *testing.T) {
	calls := 0
	f := Frame{Release: func() { calls++ }}
	f.Close()
	f.Close()
	if calls != 1 {
		t.Fatalf("Release called %d times, want 1", calls)
	}
}
