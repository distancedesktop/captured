package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"distancedesktop/captured/audio"
	"distancedesktop/captured/av"
)

// fakeSource plays a sine at the pace of the wall clock, like a device.
type fakeSource struct {
	mu     sync.Mutex
	n      int
	closed bool
	fail   error // returned by Read after failAfter chunks
	failAt int
	format audio.Format
	t0     time.Time
}

func (f *fakeSource) Format() audio.Format { return f.format }
func (f *fakeSource) Device() string       { return "fake.monitor" }
func (f *fakeSource) Close() error         { f.mu.Lock(); f.closed = true; f.mu.Unlock(); return nil }

func (f *fakeSource) Read() (audio.Chunk, error) {
	if f.fail != nil && f.n >= f.failAt {
		return audio.Chunk{}, f.fail
	}
	if f.n == 0 {
		f.t0 = time.Now()
	}
	time.Sleep(time.Until(f.t0.Add(time.Duration(f.n+1) * 10 * time.Millisecond))) // a device's steady clock
	frames := f.format.Rate / 100
	b := make([]byte, 0, frames*f.format.BytesPerFrame())
	for i := 0; i < frames; i++ {
		v := float32(0.3 * math.Sin(2*math.Pi*440*float64(f.n*frames+i)/float64(f.format.Rate)))
		for c := 0; c < f.format.Channels; c++ {
			b = binary.NativeEndian.AppendUint32(b, math.Float32bits(v))
		}
	}
	f.n++
	return audio.Chunk{Data: b, Frames: frames, Captured: f.t0.Add(time.Duration(f.n-1) * 10 * time.Millisecond)}, nil
}

func newFake() *fakeSource {
	return &fakeSource{format: audio.Format{Rate: 48000, Channels: 2, Float: true}}
}

type rec struct {
	typ, flags byte
	pts        int64
	payload    []byte
}

func readRecords(t *testing.T, b []byte) []rec {
	t.Helper()
	var out []rec
	for len(b) > 0 {
		if len(b) < headerLen {
			t.Fatalf("truncated header, %d bytes left", len(b))
		}
		n := int(binary.BigEndian.Uint32(b))
		if len(b) < headerLen+n {
			t.Fatalf("truncated payload")
		}
		out = append(out, rec{b[4], b[5], int64(binary.BigEndian.Uint64(b[8:])), b[headerLen : headerLen+n]})
		b = b[headerLen+n:]
	}
	return out
}

func tempWriter(t *testing.T) (*writer, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "media")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	// Close before TempDir's cleanup (cleanups run last-in first-out):
	// Windows can't remove a file that is still open.
	t.Cleanup(func() { f.Close() })
	return newWriter(f), path
}

func waitWritten(t *testing.T, w *writer, n uint64) {
	t.Helper()
	for i := 0; i < 200 && w.written.Load() < n; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if w.written.Load() < n {
		t.Fatalf("only %d of %d records written", w.written.Load(), n)
	}
}

func TestWriterFraming(t *testing.T) {
	w, path := tempWriter(t)
	w.format([]byte(`{"kind":"video"}`))
	if err := w.audioFormat([]byte(`{"kind":"audio"}`)); err != nil {
		t.Fatal(err)
	}
	w.packet(av.Packet{Data: []byte{1, 2, 3}, PTS: 40_000, Key: true})
	w.audioPacket(av.Packet{Data: []byte{9, 9}, PTS: 20_000, Key: true})
	waitWritten(t, w, 4)
	b, _ := os.ReadFile(path)
	got := readRecords(t, b)
	want := []rec{
		{recFormat, 0, 0, []byte(`{"kind":"video"}`)},
		{recAudioFormat, 0, 0, []byte(`{"kind":"audio"}`)},
		{recVideo, flagKey, 40_000, []byte{1, 2, 3}},
		{recAudio, flagKey, 20_000, []byte{9, 9}},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d records", len(got))
	}
	for i := range want {
		if got[i].typ != want[i].typ || got[i].flags != want[i].flags || got[i].pts != want[i].pts || !bytes.Equal(got[i].payload, want[i].payload) {
			t.Fatalf("record %d: got %+v want %+v", i, got[i], want[i])
		}
	}
}

// A stalled reader fills the queue. Video then waits for a keyframe, audio
// does not wait for anything.
func TestWriterAudioUnaffectedByVideoDropPolicy(t *testing.T) {
	w := &writer{q: make(chan []byte, 4)} // no reader goroutine: nothing drains
	for i := 0; i < 4; i++ {
		w.packet(av.Packet{Data: []byte{1}, Key: i == 0})
	}
	w.packet(av.Packet{Data: []byte{1}, Key: true}) // queue full
	if !w.waitKey.Load() || w.dropped.Load() != 1 {
		t.Fatalf("video: waitKey %v dropped %d", w.waitKey.Load(), w.dropped.Load())
	}
	<-w.q // the reader makes room
	// A delta frame is discarded while waiting for a keyframe...
	w.packet(av.Packet{Data: []byte{1}})
	if w.dropped.Load() != 2 {
		t.Fatalf("delta frame not dropped: %d", w.dropped.Load())
	}
	// ...but an audio packet goes straight in, key or not.
	w.audioPacket(av.Packet{Data: []byte{7}, PTS: 5})
	if w.audioDropped.Load() != 0 || len(w.q) != 4 {
		t.Fatalf("audio stalled: dropped %d, queued %d", w.audioDropped.Load(), len(w.q))
	}
	// Full queue: audio drops are counted apart from video's.
	w.audioPacket(av.Packet{Data: []byte{7}})
	if w.audioDropped.Load() != 1 || w.dropped.Load() != 2 {
		t.Fatalf("audio %d video %d", w.audioDropped.Load(), w.dropped.Load())
	}
}

// A video restart drains stale video from the queue but keeps audio, in order.
func TestWriterFormatKeepsAudio(t *testing.T) {
	w := &writer{q: make(chan []byte, 4)}
	w.packet(av.Packet{Data: []byte{1}, PTS: 1, Key: true})
	w.audioPacket(av.Packet{Data: []byte{2}, PTS: 2})
	w.packet(av.Packet{Data: []byte{3}, PTS: 3})
	w.audioPacket(av.Packet{Data: []byte{4}, PTS: 4})
	w.format([]byte(`{"kind":"video"}`))
	close(w.q)
	var got []rec
	for r := range w.q {
		got = append(got, rec{r[4], r[5], int64(binary.BigEndian.Uint64(r[8:])), r[headerLen:]})
	}
	if len(got) != 3 || got[0].typ != recAudio || got[0].pts != 2 || got[1].typ != recAudio || got[1].pts != 4 || got[2].typ != recFormat {
		t.Fatalf("got %+v", got)
	}
	if w.dropped.Load() != 2 {
		t.Fatalf("dropped %d video records, want 2", w.dropped.Load())
	}
}

func TestAudioSession(t *testing.T) {
	if len(av.OpusEncoders()) == 0 {
		t.Skip("no Opus encoder")
	}
	w, path := tempWriter(t)
	epoch := time.Now().Add(-time.Second) // pts start at about 1 s
	a, err := startAudio(context.Background(), audioConfig{Bitrate: 96_000, Epoch: epoch},
		func(dev string) (audio.Source, error) { return newFake(), nil }, w)
	if err != nil {
		t.Fatal(err)
	}
	if a.device != "fake.monitor" || a.encoder == "" {
		t.Fatalf("device %q encoder %q", a.device, a.encoder)
	}
	time.Sleep(600 * time.Millisecond)
	a.Close()
	waitWritten(t, w, a.packets.Load()+1)
	b, _ := os.ReadFile(path)
	recs := readRecords(t, b)
	if recs[0].typ != recAudioFormat {
		t.Fatalf("first record %+v", recs[0])
	}
	var f audioFormatRecord
	if err := json.Unmarshal(recs[0].payload, &f); err != nil {
		t.Fatal(err)
	}
	if f.Kind != "audio" || f.Codec != "opus" || f.SampleRate != 48000 || f.Channels != 2 || f.FrameMs != 20 ||
		f.Bitrate != 96000 || len(f.Extradata) < 19 || string(f.Extradata[:8]) != "OpusHead" {
		t.Fatalf("format %+v", f)
	}
	var last int64
	n := 0
	for _, r := range recs[1:] {
		if r.typ != recAudio || r.flags&flagKey == 0 || len(r.payload) == 0 {
			t.Fatalf("bad record %+v", r)
		}
		// The second packet is early by the encoder delay (< 10 ms).
		if d := r.pts - last; n > 1 && d != av.OpusFrameUs || n == 1 && (d <= av.OpusFrameUs/2 || d > av.OpusFrameUs) {
			t.Fatalf("pts step %d", r.pts-last)
		}
		if n == 0 && (r.pts < 900_000 || r.pts > 1_300_000) {
			t.Fatalf("first pts %d is not near the 1 s epoch offset", r.pts)
		}
		last = r.pts
		n++
	}
	if n < 20 || n > 35 {
		t.Fatalf("%d packets in 600 ms", n)
	}
}

func TestAudioSessionOpenError(t *testing.T) {
	w, _ := tempWriter(t)
	_, err := startAudio(context.Background(), audioConfig{Epoch: time.Now()},
		func(string) (audio.Source, error) { return nil, errors.New("no such device") }, w)
	if err == nil || err.Error() != "no such device" {
		t.Fatalf("got %v", err)
	}
}

func TestAudioSessionCaptureFailure(t *testing.T) {
	if len(av.OpusEncoders()) == 0 {
		t.Skip("no Opus encoder")
	}
	w, _ := tempWriter(t)
	src := newFake()
	src.fail, src.failAt = errors.New("device unplugged"), 5
	a, err := startAudio(context.Background(), audioConfig{Epoch: time.Now()},
		func(string) (audio.Source, error) { return src, nil }, w)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-a.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("session did not end")
	}
	if a.err() != "device unplugged" {
		t.Fatalf("err %q", a.err())
	}
	src.mu.Lock()
	defer src.mu.Unlock()
	if !src.closed {
		t.Fatal("source not closed")
	}
}

func TestAudioProperties(t *testing.T) {
	s := newServer(context.Background(), &bytes.Buffer{}, &writer{q: make(chan []byte, 4)})
	get := func(k string) any {
		m, err := s.get([]string{k})
		if err != nil {
			t.Fatal(err)
		}
		return m[k]
	}
	if get("audio.enabled") != false || get("audio.device") != "" || get("audio.bitrate") != int64(128000) {
		t.Fatal("bad defaults")
	}
	if get("audio.active_device") != nil || get("state") != "idle" {
		t.Fatal("idle server reports an active audio device")
	}
	bad := map[string]string{
		"audio.enabled":       `"yes"`,
		"audio.bitrate":       `1000`,
		"audio.bitrate ":      `128000`,
		"audio.device":        `5`,
		"audio.active_device": `"x"`,
		"stats.audio_packets": `1`,
		"audio.nonexistent":   `true`,
	}
	for k, v := range bad {
		if _, err := s.set(map[string]json.RawMessage{k: json.RawMessage(v)}, true); err == nil {
			t.Errorf("set %s=%s should fail", k, v)
		}
	}
	if _, err := s.set(map[string]json.RawMessage{"audio.bitrate": json.RawMessage(`64000`), "audio.device": json.RawMessage(`"x.monitor"`)}, true); err != nil {
		t.Fatal(err)
	}
	if get("audio.bitrate") != int64(64000) || get("audio.device") != "x.monitor" {
		t.Fatal("set did not stick")
	}
	// get with no keys leaves out audio.devices, which asks the sound server.
	all, _ := s.get(nil)
	if _, ok := all["audio.devices"]; ok {
		t.Fatal("audio.devices in the default listing")
	}
	if _, ok := all["audio.enabled"]; !ok {
		t.Fatal("audio.enabled missing from the default listing")
	}
}

// With audio on and video idle, set audio.enabled does nothing until a start,
// and a running audio session follows the properties live.
func TestAudioFollowsProperties(t *testing.T) {
	if len(av.OpusEncoders()) == 0 {
		t.Skip("no Opus encoder")
	}
	w, _ := tempWriter(t)
	s := newServer(context.Background(), &bytes.Buffer{}, w)
	var mu sync.Mutex
	var opened []string
	s.openAudio = func(dev string) (audio.Source, error) {
		mu.Lock()
		opened = append(opened, dev)
		mu.Unlock()
		return newFake(), nil
	}
	set := func(kv string) {
		t.Helper()
		var m map[string]json.RawMessage
		json.Unmarshal([]byte(kv), &m)
		if _, err := s.set(m, true); err != nil {
			t.Fatal(err)
		}
	}
	set(`{"audio.enabled":true}`)
	if s.audio != nil {
		t.Fatal("audio started while idle")
	}
	// Pretend video is streaming: audio follows.
	s.mu.Lock()
	s.epoch = time.Now()
	s.mu.Unlock()
	if err := s.startAudioFor(t); err != nil {
		t.Fatal(err)
	}
	if s.audio == nil || s.audio.device != "fake.monitor" {
		t.Fatal("audio not running")
	}
	first := s.audio
	set(`{"audio.bitrate":64000}`)
	if s.audio == nil || s.audio == first || s.audio.cfg.Bitrate != 64000 {
		t.Fatal("bitrate change did not reopen audio")
	}
	set(`{"audio.device":"other.monitor"}`)
	mu.Lock()
	if opened[len(opened)-1] != "other.monitor" {
		t.Fatalf("opened %v", opened)
	}
	mu.Unlock()
	set(`{"audio.enabled":false}`)
	if s.audio != nil {
		t.Fatal("audio still running after disable")
	}
	if got, _ := s.get([]string{"state"}); got["state"] != "idle" {
		t.Fatalf("state %v", got["state"])
	}
}

// startAudioFor runs the "streaming" branch of applyAudio, which needs a
// video session to count as streaming; tests make the audio the only stream.
func (s *server) startAudioFor(t *testing.T) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.startAudioLocked()
}

// A stuck reader and a queue full of audio: format must still return, keeping
// the newest audio and counting what it had to drop.
func TestWriterFormatProgressWithFullAudioQueue(t *testing.T) {
	w := &writer{q: make(chan []byte, 4)} // nothing reads
	for i := 1; i <= 4; i++ {
		w.audioPacket(av.Packet{Data: []byte{byte(i)}, PTS: int64(i)})
	}
	done := make(chan struct{})
	go func() { w.format([]byte(`{"kind":"video"}`)); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("format spins on a queue full of audio")
	}
	close(w.q)
	var got []rec
	for r := range w.q {
		got = append(got, rec{r[4], r[5], int64(binary.BigEndian.Uint64(r[8:])), r[headerLen:]})
	}
	if len(got) != 4 || got[0].pts != 2 || got[2].pts != 4 || got[3].typ != recFormat {
		t.Fatalf("got %+v", got)
	}
	if w.audioDropped.Load() != 1 {
		t.Fatalf("audioDropped %d, want 1", w.audioDropped.Load())
	}
}

// A start from idle whose video fails must not leave audio running.
func TestFailedStartStopsAudio(t *testing.T) {
	if len(av.OpusEncoders()) == 0 {
		t.Skip("no Opus encoder")
	}
	w, _ := tempWriter(t)
	s := newServer(context.Background(), &bytes.Buffer{}, w)
	s.openAudio = func(string) (audio.Source, error) { return newFake(), nil }
	set := func(kv string) {
		t.Helper()
		var m map[string]json.RawMessage
		json.Unmarshal([]byte(kv), &m)
		if _, err := s.set(m, true); err != nil {
			t.Fatal(err)
		}
	}
	set(`{"audio.enabled":true,"pipeline":"no-such-pipeline"}`)
	if err := s.start(); err == nil {
		t.Fatal("start should fail")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.audio != nil {
		t.Fatal("audio left running after a failed start")
	}
}
