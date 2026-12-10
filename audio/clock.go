package audio

import "time"

// Clock turns the capture times of consecutive chunks into steady
// timestamps on the caller's epoch.
//
// A chunk's capture time is noisy: reads wake up late, latency estimates
// wobble. Timestamps built from them directly would jitter by milliseconds and
// could even go backwards. Instead the stream is timed by counting samples, as
// the device does, and anchored to the host clock by an offset that follows
// the measured capture times slowly. That tracks real drift between the audio
// device's clock and the host's, ignores jitter, and keeps timestamps
// strictly increasing.
type Clock struct {
	Rate  int
	Epoch time.Time

	n    int64         // sample frames stamped so far
	off  time.Duration // host time of sample 0, relative to Epoch
	last time.Duration // start of the previous chunk
	set  bool
	// Resyncs counts jumps the smoothing refused to follow (a stall, a
	// suspended device, a long scheduling hiccup).
	Resyncs int
}

const (
	// A chunk this far from where counting says it should be is a
	// discontinuity, not jitter.
	clockJump = 100 * time.Millisecond
	// How much of the measured error each chunk corrects, as a divisor.
	clockGain = 32
)

// Stamp returns the timestamp in microseconds of the first of frames sample
// frames captured at captured.
func (c *Clock) Stamp(captured time.Time, frames int) int64 {
	at := captured.Sub(c.Epoch)
	counted := time.Duration(c.n) * time.Second / time.Duration(c.Rate)
	raw := at - counted
	switch {
	case !c.set:
		c.off, c.set = raw, true
	case raw-c.off > clockJump:
		// Data arrived much later than counting says: there was a gap.
		c.off = raw
		c.Resyncs++
	case c.off-raw > clockJump:
		// Data is far earlier than counted (we're running ahead, or a burst
		// is catching up). Never step backwards: close the gap in steps.
		c.off -= clockJump / clockGain
		c.Resyncs++
	default:
		c.off += (raw - c.off) / clockGain
	}
	ts := counted + c.off
	// Strictly increasing, though not necessarily gapless: when the device
	// clock runs fast, chunks are stamped slightly closer than their length.
	if c.n > 0 && ts <= c.last {
		ts = c.last + time.Microsecond
	}
	c.n += int64(frames)
	c.last = ts
	return ts.Microseconds()
}
