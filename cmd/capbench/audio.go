package main

import (
	"fmt"
	"sort"
	"time"
)

// audioStats collects Opus packets (record type 1) as they arrive.
type audioStats struct {
	arrivals []time.Time
	pts      []int64
	bytes    int64
}

func (a *audioStats) add(at time.Time, pts int64, n int) {
	a.arrivals = append(a.arrivals, at)
	a.pts = append(a.pts, pts)
	a.bytes += int64(n)
}

// report prints packet rate, bitrate, arrival gaps, and how regular the pts
// are. Packets are 20 ms, so a step other than 20000 µs is a gap in capture
// (or a restart of the audio stream).
func (a *audioStats) report(firstVideoPTS int64) {
	n := len(a.pts)
	if n == 0 {
		return
	}
	if n < 2 {
		fmt.Printf("audio: %d packet\n", n)
		return
	}
	span := a.arrivals[n-1].Sub(a.arrivals[0]).Seconds()
	ptsSpan := float64(a.pts[n-1]-a.pts[0]) / 1e6
	gaps := make([]float64, 0, n)
	var back, jumps int
	var maxStep int64
	for i := 1; i < n; i++ {
		gaps = append(gaps, float64(a.arrivals[i].Sub(a.arrivals[i-1]).Microseconds())/1000)
		step := a.pts[i] - a.pts[i-1]
		switch {
		case step <= 0:
			back++
		case step != 20000:
			jumps++
		}
		maxStep = max(maxStep, step)
	}
	sort.Float64s(gaps)
	pct := func(p float64) float64 { return gaps[int(p*float64(len(gaps)-1))] }
	fmt.Printf("audio: %d packets in %.1fs = %.1f/s, %.1f kbit/s (pts span %.2fs)\n",
		n, span, float64(n-1)/span, float64(a.bytes*8)/span/1000, ptsSpan)
	fmt.Printf("audio arrival gap ms: p50 %.1f p95 %.1f p99 %.1f max %.1f\n", pct(.5), pct(.95), pct(.99), gaps[len(gaps)-1])
	fmt.Printf("audio pts: first %d µs, last %d µs, %d irregular steps (max %d µs), %d not increasing\n",
		a.pts[0], a.pts[n-1], jumps, maxStep, back)
	if firstVideoPTS >= 0 {
		fmt.Printf("audio vs video: first audio pts - first video pts = %.1f ms\n", float64(a.pts[0]-firstVideoPTS)/1000)
	}
}
