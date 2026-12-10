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
			for i := 1; i < len(pts); i++ {
				if pts[i]-pts[i-1] != OpusFrameUs {
					t.Fatalf("pts step %d at %d", pts[i]-pts[i-1], i)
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
	want := []int64{1_000_000, 1_020_000, 1_530_000}
	if len(pts) != len(want) {
		t.Fatalf("pts %v, want %v", pts, want)
	}
	for i := range want {
		if pts[i] != want[i] {
			t.Fatalf("pts %v, want %v", pts, want)
		}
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
