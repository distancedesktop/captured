package av

import (
	"encoding/binary"
	"math"
	"testing"
)

func sinePCM(n, ch int, rate, hz float64, f SampleFormat, start int) []byte {
	b := make([]byte, 0, n*ch*f.Size())
	for i := 0; i < n; i++ {
		v := 0.5 * math.Sin(2*math.Pi*hz*float64(start+i)/rate)
		for c := 0; c < ch; c++ {
			if f == F32 {
				b = binary.NativeEndian.AppendUint32(b, math.Float32bits(float32(v)))
			} else {
				b = binary.NativeEndian.AppendUint16(b, uint16(int16(v*32767)))
			}
		}
	}
	return b
}

func needOpus(t *testing.T) {
	if len(OpusEncoders()) == 0 {
		t.Skip("no Opus encoder in this libav build")
	}
}

func TestOpusEncode(t *testing.T) {
	needOpus(t)
	cases := []struct {
		name string
		rate int
		ch   int
		f    SampleFormat
	}{
		{"48k stereo f32", 48000, 2, F32},
		{"48k stereo s16", 48000, 2, S16},
		{"44.1k mono s16", 44100, 1, S16},
		{"96k stereo f32", 96000, 2, F32},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, err := OpenOpus(OpusConfig{Rate: tc.rate, Channels: tc.ch, Format: tc.f, Bitrate: 96000})
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			if h := e.Extradata(); len(h) < 19 || string(h[:8]) != "OpusHead" {
				t.Fatalf("extradata %q", h)
			}
			const start = 5_000_000 // pts of the first sample, µs
			chunk := tc.rate / 100  // 10 ms reads, not aligned to packets
			var pts []int64
			var bytes int
			total := 0
			for total < tc.rate*2 {
				at := start + int64(total)*1_000_000/int64(tc.rate)
				err := e.Encode(sinePCM(chunk, tc.ch, float64(tc.rate), 440, tc.f, total), at, func(p Packet) error {
					if len(p.Data) == 0 || !p.Key {
						t.Errorf("bad packet %+v", p)
					}
					pts = append(pts, p.PTS)
					bytes += len(p.Data)
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				total += chunk
			}
			if len(pts) < 95 || len(pts) > 100 {
				t.Fatalf("got %d packets for 2 s", len(pts))
			}
			if pts[0] != start {
				t.Fatalf("first pts %d, want %d", pts[0], start)
			}
			// The first packet carries the encoder delay's worth of priming.
			first := int64(OpusFrameUs) - int64(e.delay)*1_000_000/OpusRate
			for i := 1; i < len(pts); i++ {
				want := int64(OpusFrameUs)
				if i == 1 {
					want = first
				}
				if d := pts[i] - pts[i-1]; d < want-1 || d > want+1 {
					t.Fatalf("pts step %d at %d, want %d", d, i, want)
				}
			}
			if bps := bytes * 8 / 2; bps < 40000 || bps > 130000 {
				t.Fatalf("bitrate %d for a 96k target", bps)
			}
		})
	}
}

// A gap in capture time pads the partial packet and restarts at the new pts.
func TestOpusDiscontinuity(t *testing.T) {
	needOpus(t)
	e, err := OpenOpus(OpusConfig{Rate: 48000, Channels: 2, Format: F32})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	var pts []int64
	emit := func(p Packet) error { pts = append(pts, p.PTS); return nil }
	// 30 ms: one packet, 10 ms stays queued.
	if err := e.Encode(sinePCM(1440, 2, 48000, 440, F32, 0), 1_000_000, emit); err != nil {
		t.Fatal(err)
	}
	// Next chunk is 500 ms late.
	if err := e.Encode(sinePCM(960, 2, 48000, 440, F32, 0), 1_530_000, emit); err != nil {
		t.Fatal(err)
	}
	if len(pts) != 3 || pts[0] != 1_000_000 || pts[2] != 1_530_000 {
		t.Fatalf("pts %v", pts)
	}
	d := int64(e.delay) * 1_000_000 / OpusRate
	if w := int64(1_020_000) - d; pts[1] < w-1 || pts[1] > w+1 {
		t.Fatalf("second pts %d, want %d", pts[1], w)
	}
}

// The native encoder takes 2.5 ms frames and groups them into 20 ms packets.
func TestOpusNative(t *testing.T) {
	if !Available("opus") {
		t.Skip("no native opus encoder")
	}
	e, err := OpenOpus(OpusConfig{Encoder: "opus", Rate: 48000, Channels: 2, Format: S16})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if e.Name != "opus" {
		t.Fatalf("encoder %s", e.Name)
	}
	var pts []int64
	total := 0
	for total < 48000 {
		at := 2_000_000 + int64(total)*1_000_000/48000
		if err := e.Encode(sinePCM(480, 2, 48000, 440, S16, total), at, func(p Packet) error { pts = append(pts, p.PTS); return nil }); err != nil {
			t.Fatal(err)
		}
		total += 480
	}
	if len(pts) < 48 || pts[0] != 2_000_000 {
		t.Fatalf("%d packets, first %v", len(pts), pts[:1])
	}
	for i := 2; i < len(pts); i++ {
		if d := pts[i] - pts[i-1]; d < OpusFrameUs-1 || d > OpusFrameUs+1 {
			t.Fatalf("step %d at %d", d, i)
		}
	}
}

// Steady drift either way keeps pts strictly increasing, and each packet
// starts after the previous one's captured audio ends.
func TestOpusDrift(t *testing.T) {
	needOpus(t)
	for _, tc := range []struct {
		name string
		step int64 // µs between 480-sample chunks (10000 is exact)
	}{{"fast device", 9_997}, {"slow device", 10_003}} {
		t.Run(tc.name, func(t *testing.T) {
			e, err := OpenOpus(OpusConfig{Rate: 48000, Channels: 2, Format: S16})
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			var pts []int64
			emit := func(p Packet) error { pts = append(pts, p.PTS); return nil }
			at := int64(1_000_000)
			// 490 s of audio: far more than the 10 ms drift threshold, with
			// chunks that leave partial packets in the FIFO (7 ms).
			for i := 0; i < 70000; i++ {
				if err := e.Encode(sinePCM(336, 2, 48000, 440, S16, i*336), at, emit); err != nil {
					t.Fatal(err)
				}
				at += tc.step * 336 / 480
			}
			if len(pts) < 24000 {
				t.Fatalf("only %d packets", len(pts))
			}
			for i := 1; i < len(pts); i++ {
				if pts[i] <= pts[i-1] {
					t.Fatalf("pts %d then %d at packet %d", pts[i-1], pts[i], i)
				}
			}
		})
	}
}

func TestOpusBadInput(t *testing.T) {
	if _, err := OpenOpus(OpusConfig{Rate: 0, Channels: 2}); err == nil {
		t.Fatal("want an error for a zero rate")
	}
	if _, err := OpenOpus(OpusConfig{Encoder: "nonexistent", Rate: 48000, Channels: 2}); err == nil {
		t.Fatal("want an error for an unknown encoder")
	}
}
