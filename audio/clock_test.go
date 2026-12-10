package audio

import (
	"math/rand"
	"testing"
	"time"
)

func TestClockSteadyUnderJitter(t *testing.T) {
	epoch := time.Now()
	c := &Clock{Rate: 48000, Epoch: epoch}
	rng := rand.New(rand.NewSource(1))
	var prev, first int64
	for i := 0; i < 2000; i++ { // 20 s of 10 ms chunks
		jitter := time.Duration(rng.Intn(6000)-3000) * time.Microsecond
		at := epoch.Add(time.Second + time.Duration(i)*10*time.Millisecond + jitter)
		ts := c.Stamp(at, 480)
		if i == 0 {
			first = ts
		} else if ts <= prev {
			t.Fatalf("chunk %d: pts %d after %d", i, ts, prev)
		} else if d := ts - prev; d < 9000 || d > 11000 {
			t.Fatalf("chunk %d: step %d µs under ±3 ms of jitter", i, d)
		}
		prev = ts
	}
	if first < 990_000 || first > 1_010_000 {
		t.Fatalf("first pts %d", first)
	}
	if c.Resyncs != 0 {
		t.Fatalf("%d resyncs on jitter alone", c.Resyncs)
	}
}

// The device clock runs 0.1% fast: timestamps follow the host clock.
func TestClockTracksDrift(t *testing.T) {
	epoch := time.Now()
	c := &Clock{Rate: 48000, Epoch: epoch}
	var ts int64
	const chunks = 3000 // 30 s of device time
	for i := 0; i < chunks; i++ {
		// device delivers 480 frames every 9.99 ms of host time
		at := epoch.Add(time.Duration(i) * 9990 * time.Microsecond)
		ts = c.Stamp(at, 480)
	}
	host := int64(chunks-1) * 9990
	if d := ts - host; d < -3000 || d > 3000 {
		t.Fatalf("pts %d is %d µs from host time %d", ts, d, host)
	}
}

func TestClockGap(t *testing.T) {
	epoch := time.Now()
	c := &Clock{Rate: 48000, Epoch: epoch}
	c.Stamp(epoch, 480)
	c.Stamp(epoch.Add(10*time.Millisecond), 480)
	ts := c.Stamp(epoch.Add(2*time.Second), 480) // device stalled for 2 s
	if ts < 1_990_000 || c.Resyncs != 1 {
		t.Fatalf("pts %d, resyncs %d", ts, c.Resyncs)
	}
}

// Data arriving implausibly early never moves time backwards.
func TestClockNeverGoesBack(t *testing.T) {
	epoch := time.Now()
	c := &Clock{Rate: 48000, Epoch: epoch}
	c.Stamp(epoch.Add(time.Second), 480)
	prev := c.Stamp(epoch.Add(1010*time.Millisecond), 480)
	for i := 0; i < 200; i++ {
		ts := c.Stamp(epoch.Add(500*time.Millisecond), 480)
		if ts <= prev {
			t.Fatalf("step %d: %d after %d", i, ts, prev)
		}
		prev = ts
	}
}
