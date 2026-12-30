package av

import "testing"

func TestCPUEncode(t *testing.T) {
	cands := Candidates("h264")
	name := ""
	for _, c := range cands {
		if Family(c) == "libx264" || c == "libopenh264" {
			name = c
		}
	}
	if name == "" {
		t.Skip("no software h264 encoder", cands)
	}
	for _, size := range [][2]int{{640, 360}, {320, 180}} {
		e, err := Open(Config{Encoder: name, SrcW: 640, SrcH: 360, W: size[0], H: size[1], FPS: 60, Bitrate: 2e6})
		if err != nil {
			t.Fatal(err)
		}
		n, keys := 0, 0
		for i := 0; i < 30; i++ {
			f, err := e.Frame()
			if err != nil {
				t.Fatal(err)
			}
			b := f.Bytes()
			for j := range b {
				b[j] = byte(i + j)
			}
			if i == 20 {
				e.Keyframe()
			}
			if i == 10 {
				e.SetBitrate(1e6)
			}
			err = e.Encode(f, int64(i)*16666, func(p Packet) error {
				n++
				if p.Key {
					keys++
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		e.Close()
		if n != 30 || keys != 2 {
			t.Fatalf("%v: got %d packets, %d keys", size, n, keys)
		}
	}
}

func TestValidateEncoder(t *testing.T) {
	for _, codec := range []string{"h264", "hevc", "av1"} {
		for _, name := range []string{"", "auto"} {
			if err := ValidateEncoder(codec, name); err != nil {
				t.Error(err)
			}
		}
	}
	for _, tc := range [][2]string{{"", "auto"}, {"vp9", ""}, {"h264\x00", "auto"}, {"h264", "missing_encoder"}, {"av1", "auto\x00"}, {"hevc", "rawvideo"}} {
		if ValidateEncoder(tc[0], tc[1]) == nil {
			t.Errorf("accepted %q", tc)
		}
	}
	for name, codec := range map[string]string{"libx264rgb": "h264", "libx264": "h264", "libx265": "hevc", "libaom-av1": "av1", "libsvtav1": "av1"} {
		t.Run(name, func(t *testing.T) {
			if !Available(name) {
				t.Skip("encoder unavailable")
			}
			if err := ValidateEncoder(codec, name); err != nil {
				t.Fatal(err)
			}
			wrong := "h264"
			if codec == wrong {
				wrong = "hevc"
			}
			if ValidateEncoder(wrong, name) == nil {
				t.Errorf("accepted %s for %s", name, wrong)
			}
			bad := name + "\x00suffix"
			if Available(bad) || ValidateEncoder(codec, bad) == nil {
				t.Error("accepted truncated name")
			}
		})
	}
}

func TestOpenRejectsOversizedCPUFrame(t *testing.T) {
	if !Available("libx264") {
		t.Skip("libx264 unavailable")
	}
	// A tight BGR0 frame this large wraps a signed 32-bit byte count.
	e, err := Open(Config{Encoder: "libx264", SrcW: 32768, SrcH: 32768, W: 320, H: 180, FPS: 60, Bitrate: 2e6})
	if err == nil {
		e.Close()
		t.Fatal("opened encoder with oversized CPU frame")
	}
}
