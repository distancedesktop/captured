package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"distancedesktop/captured/av"
)

// Media records, back to back:
//
//	u32 BE  payload length
//	u8      type: 0 video packet, 1 audio packet (Opus), 2 video stream
//	        format (JSON), 3 audio stream format (JSON)
//	u8      flags: bit 0 keyframe (every audio packet sets it)
//	u16     reserved
//	u64 BE  pts in microseconds
//	payload
//
// A format record comes before the first packet of every session and again
// whenever the stream is reconfigured. Video payloads are Annex B for
// h264/hevc and OBU (low overhead) for av1, one access unit per record. An
// audio payload is one Opus packet of 20 ms. Video and audio pts share one
// clock (see README). Readers skip types they don't know by length, which is
// why audio gets its own format type: a reader that only knows video never
// mistakes it for a video format.
const (
	recVideo       = 0
	recAudio       = 1
	recFormat      = 2
	recAudioFormat = 3

	flagKey = 1

	headerLen = 16
	queueLen  = 128
)

func openMedia(spec string) (*os.File, error) {
	if n, ok := strings.CutPrefix(spec, "fd:"); ok {
		fd, err := strconv.ParseUint(n, 10, 64)
		if err != nil {
			return nil, err
		}
		f := os.NewFile(uintptr(fd), "media")
		if f == nil {
			return nil, fmt.Errorf("fd %d is not open", fd)
		}
		return f, nil
	}
	return os.Create(spec)
}

// writer moves records to the media output off the capture thread. When the
// reader falls behind, the queue fills and packets are dropped up to the next
// keyframe, which gets requested right away, so a slow reader costs a
// stutter instead of building latency.
//
// Audio shares the queue but not the policy: an Opus packet is decodable on
// its own, so audio is never held back for a keyframe and a video drop never
// discards it. When the queue is full an audio packet is dropped alone and
// counted in audioDropped.
type writer struct {
	q            chan []byte
	mu           sync.Mutex // serializes enqueues, so drains can requeue audio in order
	waitKey      atomic.Bool
	dropped      atomic.Uint64 // video packets (and stale records) dropped
	audioDropped atomic.Uint64
	written      atomic.Uint64
	err          atomic.Value
	onDrop       func()
	pool         sync.Pool
}

func newWriter(f *os.File) *writer {
	w := &writer{q: make(chan []byte, queueLen)}
	go w.run(f)
	return w
}

func (w *writer) run(f *os.File) {
	for b := range w.q {
		if _, err := f.Write(b); err != nil {
			w.err.Store(err.Error())
			log.Printf("media output: %v", err)
			for range w.q {
			}
			return
		}
		w.written.Add(1)
		w.pool.Put(b[:0])
	}
}

func (w *writer) record(typ, flags byte, pts int64, payload []byte) []byte {
	b, _ := w.pool.Get().([]byte)
	b = append(b[:0], make([]byte, headerLen)...)
	binary.BigEndian.PutUint32(b[0:], uint32(len(payload)))
	b[4], b[5] = typ, flags
	binary.BigEndian.PutUint64(b[8:], uint64(pts))
	return append(b, payload...)
}

// isAudio reports whether a queued record belongs to the audio stream.
func isAudio(rec []byte) bool {
	return rec[4] == recAudio || rec[4] == recAudioFormat
}

// format queues a video format record. The previous video session is already
// closed, so any video still queued belongs to it. It never blocks: if the
// reader is stuck, the old video records go, since the new stream starts on a
// keyframe. Audio records are not part of that session and stay queued.
func (w *writer) format(js []byte) {
	rec := w.record(recFormat, 0, 0, js)
	w.mu.Lock()
	defer w.mu.Unlock()
	select {
	case w.q <- rec:
		w.waitKey.Store(false)
		return
	default:
	}
	// Full. Drain once, keep the audio, and requeue at most cap-1 of it (the
	// newest) so there is always room for the format record. Every enqueue
	// holds w.mu, so nothing can refill the queue between the drain and the
	// send; the reader only ever makes more room.
	var keep [][]byte
drain:
	for {
		select {
		case old := <-w.q:
			if isAudio(old) {
				keep = append(keep, old)
			} else {
				w.dropped.Add(1)
			}
		default:
			break drain
		}
	}
	if room := cap(w.q) - 1; len(keep) > room {
		w.audioDropped.Add(uint64(len(keep) - room))
		keep = keep[len(keep)-room:]
	}
	for _, k := range keep {
		w.q <- k
	}
	w.q <- rec
	w.waitKey.Store(false)
}

// audioFormat queues the audio format record. Like packets it is dropped, and
// reported as an error, only when the queue is full; the audio session retries
// by restarting, so it is not silently lost.
func (w *writer) audioFormat(js []byte) error {
	rec := w.record(recAudioFormat, 0, 0, js)
	w.mu.Lock()
	defer w.mu.Unlock()
	select {
	case w.q <- rec:
		return nil
	default:
		return errors.New("media output is backed up")
	}
}

// audioPacket queues one Opus packet. Called on the audio thread.
func (w *writer) audioPacket(p av.Packet) error {
	if e, _ := w.err.Load().(string); e != "" {
		return errors.New("media output: " + e)
	}
	rec := w.record(recAudio, flagKey, p.PTS, p.Data)
	w.mu.Lock()
	defer w.mu.Unlock()
	select {
	case w.q <- rec:
	default:
		w.audioDropped.Add(1)
	}
	return nil
}

// packet copies p into the queue. Called on the capture thread.
func (w *writer) packet(p av.Packet) error {
	if e, _ := w.err.Load().(string); e != "" {
		return errors.New("media output: " + e)
	}
	if w.waitKey.Load() {
		if !p.Key {
			w.dropped.Add(1)
			return nil
		}
		w.waitKey.Store(false)
	}
	var flags byte
	if p.Key {
		flags |= flagKey
	}
	rec := w.record(recVideo, flags, p.PTS, p.Data)
	w.mu.Lock()
	defer w.mu.Unlock()
	select {
	case w.q <- rec:
	default:
		w.dropped.Add(1)
		w.waitKey.Store(true)
		if w.onDrop != nil {
			w.onDrop()
		}
	}
	return nil
}
