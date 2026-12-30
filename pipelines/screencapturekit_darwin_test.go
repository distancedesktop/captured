package pipelines

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"distancedesktop/captured/av"
	"distancedesktop/captured/frame"
)

// This test captures the main display. Keep it opt-in outside the hosted VM.
// Only decoded color checks and dimensions leave the test process.
func TestScreenCaptureKitLive(t *testing.T) {
	if os.Getenv("CAPTURED_TEST_SCK") != "1" {
		t.Skip("set CAPTURED_TEST_SCK=1 in a graphical macOS session")
	}
	target := exec.CommandContext(t.Context(), "xcrun", "swift", "testdata/capture.swift")
	target.Stderr = os.Stderr
	stdout, err := target.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := target.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { target.Process.Kill(); target.Wait() })
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("test window failed to start: %q, %v", line, err)
	}
	source, err := Get("screencapturekit")
	if err != nil {
		t.Fatal(err)
	}
	ds, err := source.ListDisplays(t.Context())
	if err != nil {
		t.Fatalf("ScreenCaptureKit enumeration failed (check Screen Recording permission): %v", err)
	}
	if len(ds) == 0 {
		t.Fatal("no display to capture")
	}
	d := ds[0]
	for _, tc := range []struct {
		transfer, processor, encoder string
		w, h                         int
	}{
		{"wrap", "videotoolbox", "h264_videotoolbox", d.Width, d.Height},
		{"blit", "videotoolbox", "h264_videotoolbox", d.Width / 2 &^ 1, d.Height / 2 &^ 1},
		{"readback", "cpu", "libx264", 640, 360},
	} {
		t.Run(tc.transfer, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			var video bytes.Buffer
			var packets int
			enough := make(chan struct{})
			cfg := Config{Codec: "h264", Processor: tc.processor, Encoder: tc.encoder, Width: tc.w, Height: tc.h, FPS: 15,
				Sink: func(p av.Packet) error {
					video.Write(p.Data)
					packets++
					if packets == 24 {
						close(enough)
					}
					return nil
				}}
			sess, err := source.Start(ctx, d.ID, cfg)
			if err != nil {
				t.Fatalf("start %s: %v", tc.transfer, err)
			}
			info := sess.Info()
			select {
			case <-enough:
			case <-sess.Done():
			case <-ctx.Done():
			}
			// The sink owns video until Close joins the capture thread.
			if err := sess.Close(); err != nil {
				t.Fatal(err)
			}
			if st := sess.Stats(); st.Err != "" || packets < 24 {
				t.Fatalf("received %d packets, stats=%+v, context=%v", packets, st, ctx.Err())
			}
			p := info.Path
			if p.Source != source.Name() || p.Memory != frame.CVPixelBuffer || p.Processor != tc.processor ||
				p.Transfer != tc.transfer || p.Readback != (tc.processor == "cpu") || info.Encoder != tc.encoder {
				t.Fatalf("unexpected path: %+v", info)
			}
			checkScreenCaptureVideo(t, video.Bytes(), tc.w, tc.h)
			t.Logf("%s -> %s -> %s, %d packets, decoded red and blue at %dx%d", p.Memory, p.Transfer, info.Encoder, packets, tc.w, tc.h)
		})
	}
}

func checkScreenCaptureVideo(t *testing.T, video []byte, w, h int) {
	t.Helper()
	run := func(name string, args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), name, args...)
		cmd.Stdin = bytes.NewReader(video)
		cmd.Stderr = os.Stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return out
	}
	size := run("ffprobe", "-v", "error", "-f", "h264", "-show_entries", "stream=width,height", "-of", "csv=p=0:s=x", "pipe:0")
	if strings.TrimSpace(string(size)) != fmt.Sprintf("%dx%d", w, h) {
		t.Fatalf("decoded size %q, want %dx%d", size, w, h)
	}
	// Sample the center of the test window. No desktop video is written to disk.
	rgb := run("ffmpeg", "-v", "error", "-xerror", "-f", "h264", "-i", "pipe:0", "-vf", "crop=16:16", "-pix_fmt", "rgb24", "-f", "rawvideo", "pipe:1")
	const stride = 16 * 16 * 3
	var red, blue bool
	for len(rgb) >= stride {
		r, g, b := rgb[0], rgb[1], rgb[2]
		red = red || r > 160 && g < 90 && b < 90
		blue = blue || b > 160 && r < 90 && g < 90
		rgb = rgb[stride:]
	}
	if !red || !blue {
		t.Fatalf("missing test window colors: red=%v blue=%v", red, blue)
	}
}
