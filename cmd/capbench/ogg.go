package main

import (
	"encoding/binary"
	"io"
)

// oggWriter wraps Opus packets in an Ogg stream (RFC 7845) so ffprobe and
// ffmpeg can open a dump. One packet per page: simple, and the overhead
// doesn't matter for a test file. Gaps in capture time are not represented;
// the packets are played back to back.
type oggWriter struct {
	w       io.Writer
	serial  uint32
	seq     uint32
	granule uint64
	preSkip uint64
}

var oggCRC = func() (t [256]uint32) {
	for i := range t {
		r := uint32(i) << 24
		for j := 0; j < 8; j++ {
			if r&0x80000000 != 0 {
				r = r<<1 ^ 0x04c11db7
			} else {
				r <<= 1
			}
		}
		t[i] = r
	}
	return
}()

func (o *oggWriter) page(kind byte, granule uint64, data []byte) error {
	var segs []byte
	for n := len(data); ; n -= 255 {
		if n >= 255 {
			segs = append(segs, 255)
			continue
		}
		segs = append(segs, byte(n))
		break
	}
	p := make([]byte, 27, 27+len(segs)+len(data))
	copy(p, "OggS")
	p[5] = kind
	binary.LittleEndian.PutUint64(p[6:], granule)
	binary.LittleEndian.PutUint32(p[14:], o.serial)
	binary.LittleEndian.PutUint32(p[18:], o.seq)
	p[26] = byte(len(segs))
	p = append(append(p, segs...), data...)
	var crc uint32
	for _, b := range p {
		crc = crc<<8 ^ oggCRC[byte(crc>>24)^b]
	}
	binary.LittleEndian.PutUint32(p[22:], crc)
	o.seq++
	_, err := o.w.Write(p)
	return err
}

// start writes the identification and comment headers. head is the OpusHead
// from the audio format record.
func (o *oggWriter) start(head []byte) error {
	if len(head) >= 12 {
		o.preSkip = uint64(binary.LittleEndian.Uint16(head[10:]))
	}
	if err := o.page(0x02, 0, head); err != nil {
		return err
	}
	tags := append([]byte("OpusTags"), 8, 0, 0, 0)
	tags = append(tags, "captured"...)
	tags = append(tags, 0, 0, 0, 0)
	return o.page(0, 0, tags)
}

// packet writes one 20 ms packet.
func (o *oggWriter) packet(data []byte) error {
	o.granule += 960
	return o.page(0, o.granule+o.preSkip, data)
}
