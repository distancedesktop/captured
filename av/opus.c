#include "opus.h"
#include <string.h>

#define OPUS_RATE 48000

static const enum AVSampleFormat *sample_fmts(const AVCodec *c) {
#if LIBAVCODEC_VERSION_INT >= AV_VERSION_INT(61, 13, 100)
	const void *out = NULL;
	if (avcodec_get_supported_config(NULL, c, AV_CODEC_CONFIG_SAMPLE_FORMAT, 0, &out, NULL) < 0)
		return NULL;
	return out;
#else
	return c->sample_fmts;
#endif
}

// libopus takes s16 and flt, the native encoder fltp. Prefer float.
static enum AVSampleFormat pick_fmt(const AVCodec *c) {
	static const enum AVSampleFormat pref[] = {AV_SAMPLE_FMT_FLT, AV_SAMPLE_FMT_FLTP, AV_SAMPLE_FMT_S16, AV_SAMPLE_FMT_S16P};
	const enum AVSampleFormat *p;
	for (int i = 0; i < 4; i++)
		for (p = sample_fmts(c); p && *p != AV_SAMPLE_FMT_NONE; p++)
			if (*p == pref[i])
				return pref[i];
	return AV_SAMPLE_FMT_NONE;
}

int cap_opus_open(cap_opus *e, const char *name, int in_rate, int in_ch, int in_fmt, int64_t bitrate, AVDictionary **opts) {
	int ret;
	memset(e, 0, sizeof *e);
	if (!(e->codec = avcodec_find_encoder_by_name(name)))
		return AVERROR_ENCODER_NOT_FOUND;
	if (!(e->ctx = avcodec_alloc_context3(e->codec)) || !(e->pkt = av_packet_alloc()) || !(e->frame = av_frame_alloc()))
		return AVERROR(ENOMEM);
	AVCodecContext *c = e->ctx;
	if ((e->enc_fmt = pick_fmt(e->codec)) == AV_SAMPLE_FMT_NONE)
		return AVERROR(ENOTSUP);
	e->in_fmt = in_fmt ? AV_SAMPLE_FMT_FLT : AV_SAMPLE_FMT_S16;
	e->in_ch = in_ch;
	c->sample_rate = OPUS_RATE;
	c->sample_fmt = e->enc_fmt;
	c->bit_rate = bitrate;
	c->time_base = (AVRational){1, OPUS_RATE};
	c->flags |= AV_CODEC_FLAG_LOW_DELAY;
	c->strict_std_compliance = FF_COMPLIANCE_EXPERIMENTAL; // the native encoder still asks for it
	av_channel_layout_default(&c->ch_layout, 2);
	if ((ret = avcodec_open2(c, e->codec, opts)) < 0)
		return ret;
	e->frame_size = c->frame_size;

	AVChannelLayout in_layout;
	av_channel_layout_default(&in_layout, in_ch);
	ret = swr_alloc_set_opts2(&e->swr, &c->ch_layout, e->enc_fmt, OPUS_RATE, &in_layout, e->in_fmt, in_rate, 0, NULL);
	av_channel_layout_uninit(&in_layout);
	if (ret < 0)
		return ret;
	if ((ret = swr_init(e->swr)) < 0)
		return ret;
	if (!(e->fifo = av_audio_fifo_alloc(e->enc_fmt, 2, e->frame_size * 4)))
		return AVERROR(ENOMEM);
	e->frame->format = e->enc_fmt;
	e->frame->nb_samples = e->frame_size;
	e->frame->sample_rate = OPUS_RATE;
	if ((ret = av_channel_layout_copy(&e->frame->ch_layout, &c->ch_layout)) < 0)
		return ret;
	return av_frame_get_buffer(e->frame, 0);
}

int cap_opus_write(cap_opus *e, const uint8_t *pcm, int nb) {
	int ret;
	int cap = swr_get_out_samples(e->swr, nb);
	if (cap < 0)
		return cap;
	if (cap > e->conv_cap) {
		if (e->conv)
			av_freep(&e->conv[0]);
		av_freep(&e->conv);
		if ((ret = av_samples_alloc_array_and_samples(&e->conv, NULL, 2, cap, e->enc_fmt, 0)) < 0) {
			e->conv_cap = 0;
			return ret;
		}
		e->conv_cap = cap;
	}
	const uint8_t *in[1] = {pcm};
	int n = swr_convert(e->swr, e->conv, e->conv_cap, in, nb);
	if (n < 0)
		return n;
	if (n == 0)
		return 0;
	if ((ret = av_audio_fifo_write(e->fifo, (void **)e->conv, n)) < 0)
		return ret;
	return n;
}

int cap_opus_queued(cap_opus *e) { return av_audio_fifo_size(e->fifo); }

int cap_opus_pad(cap_opus *e) {
	int have = av_audio_fifo_size(e->fifo) % e->frame_size;
	if (have == 0)
		return 0;
	int n = e->frame_size - have;
	uint8_t **z = NULL;
	int ret = av_samples_alloc_array_and_samples(&z, NULL, 2, n, e->enc_fmt, 0);
	if (ret < 0)
		return ret;
	av_samples_set_silence(z, 0, n, 2, e->enc_fmt);
	ret = av_audio_fifo_write(e->fifo, (void **)z, n);
	av_freep(&z[0]);
	av_freep(&z);
	return ret < 0 ? ret : 0;
}

int cap_opus_send(cap_opus *e) {
	if (av_audio_fifo_size(e->fifo) < e->frame_size)
		return 0;
	int ret = av_frame_make_writable(e->frame);
	if (ret < 0)
		return ret;
	if ((ret = av_audio_fifo_read(e->fifo, (void **)e->frame->data, e->frame_size)) < 0)
		return ret;
	if ((ret = avcodec_send_frame(e->ctx, e->frame)) < 0)
		return ret;
	return 1;
}

int cap_opus_recv(cap_opus *e) {
	av_packet_unref(e->pkt);
	int ret = avcodec_receive_packet(e->ctx, e->pkt);
	if (ret == AVERROR(EAGAIN) || ret == AVERROR_EOF)
		return 0;
	return ret < 0 ? ret : 1;
}

void cap_opus_close(cap_opus *e) {
	if (e->ctx && avcodec_is_open(e->ctx)) {
		// Flush so libopus doesn't log frames left in its queue.
		avcodec_send_frame(e->ctx, NULL);
		while (avcodec_receive_packet(e->ctx, e->pkt) >= 0)
			av_packet_unref(e->pkt);
	}
	avcodec_free_context(&e->ctx);
	swr_free(&e->swr);
	av_audio_fifo_free(e->fifo);
	av_frame_free(&e->frame);
	av_packet_free(&e->pkt);
	if (e->conv)
		av_freep(&e->conv[0]);
	av_freep(&e->conv);
	memset(e, 0, sizeof *e);
}
