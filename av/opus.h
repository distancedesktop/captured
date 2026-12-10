#ifndef CAPTURED_OPUS_H
#define CAPTURED_OPUS_H

#include <libavcodec/avcodec.h>
#include <libavutil/audio_fifo.h>
#include <libavutil/opt.h>
#include <libswresample/swresample.h>

typedef struct cap_opus {
	const AVCodec *codec;
	AVCodecContext *ctx;
	SwrContext *swr;
	AVAudioFifo *fifo;
	AVFrame *frame;
	AVPacket *pkt;
	uint8_t **conv; // swr output scratch, in the encoder's sample format
	int conv_cap;   // samples per channel conv holds
	enum AVSampleFormat in_fmt, enc_fmt;
	int in_ch;
	int frame_size; // samples per channel the encoder takes per send (libopus: a whole packet; native opus: 120)
	int delay;      // encoder delay in samples (initial_padding)
} cap_opus;

// in_fmt: 0 interleaved s16, 1 interleaved f32 (native endian).
int cap_opus_open(cap_opus *e, const char *name, int in_rate, int in_ch, int in_fmt, int64_t bitrate, AVDictionary **opts);
// cap_opus_write converts nb frames of pcm and queues them. Returns the
// number of 48 kHz samples queued, or <0.
int cap_opus_write(cap_opus *e, const uint8_t *pcm, int nb);
int cap_opus_queued(cap_opus *e);
// cap_opus_pad queues n samples of silence.
int cap_opus_pad(cap_opus *e, int n);
// cap_opus_send sends one frame_size block to the encoder: 1 sent, 0 not enough queued, <0 error.
int cap_opus_send(cap_opus *e);
// cap_opus_recv: 1 = packet in e->pkt, 0 = needs more input, <0 error.
int cap_opus_recv(cap_opus *e);
void cap_opus_close(cap_opus *e);

#endif
