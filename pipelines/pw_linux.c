//go:build linux && cgo

#include "pw_linux.h"
#include <pipewire/pipewire.h>
#include <spa/param/video/format-utils.h>
#include <spa/param/buffers.h>
#include <limits.h>
#include <fcntl.h>
#include <unistd.h>

#ifndef SPA_CHUNK_FLAG_EMPTY
#define SPA_CHUNK_FLAG_EMPTY (1u << 1)
#endif

struct capture_pw {
    struct pw_thread_loop *loop;
    struct pw_stream *stream;
    struct pw_buffer *pending, *held;
    struct spa_rectangle size;
    uint32_t format;
    int error;
    bool dma;
    int borrowed_fd;
    uint8_t *pixels;
};

// All callbacks run under the thread loop lock (no RT_PROCESS).
static void fail(struct capture_pw *s, int err) {
    if (!s->error)
        s->error = err;
    pw_thread_loop_signal(s->loop, false);
}

static void state_changed(void *data, enum pw_stream_state old,
                          enum pw_stream_state state, const char *msg) {
    if (state == PW_STREAM_STATE_ERROR || state == PW_STREAM_STATE_UNCONNECTED)
        fail(data, -EPIPE);
}

static void param_changed(void *data, uint32_t id, const struct spa_pod *param) {
    struct capture_pw *s = data;
    if (id != SPA_PARAM_Format || !param)
        return;
    struct spa_video_info_raw v = {0};
    if (spa_format_video_raw_parse(param, &v) < 0 ||
        (v.format != SPA_VIDEO_FORMAT_BGRA && v.format != SPA_VIDEO_FORMAT_BGRx) ||
        v.size.width != s->size.width || v.size.height != s->size.height ||
        v.modifier != 0) {
        fail(s, -ENOTSUP);
        return;
    }
    bool dma = (v.flags & SPA_VIDEO_FLAG_MODIFIER) != 0;
    if (s->format && (v.format != s->format || dma != s->dma)) {
        fail(s, -EPROTO);
        return;
    }
    s->format = v.format;
    s->dma = dma;
    int types = dma ? (1 << SPA_DATA_DmaBuf) :
                      (1 << SPA_DATA_MemFd) | (1 << SPA_DATA_MemPtr);
    uint8_t buf[512];
    struct spa_pod_builder b = SPA_POD_BUILDER_INIT(buf, sizeof(buf));
    const struct spa_pod *buffers = spa_pod_builder_add_object(&b,
        SPA_TYPE_OBJECT_ParamBuffers, SPA_PARAM_Buffers,
        SPA_PARAM_BUFFERS_buffers, SPA_POD_CHOICE_RANGE_Int(4, 2, 32),
        SPA_PARAM_BUFFERS_blocks, SPA_POD_Int(1),
        SPA_PARAM_BUFFERS_dataType, SPA_POD_CHOICE_FLAGS_Int(types));
    int res = pw_stream_update_params(s->stream, &buffers, 1);
    if (res < 0)
        fail(s, res);
}

static bool skip_update(const struct spa_buffer *b) {
    if (b->n_datas != 1)
        return b->n_datas == 0; // inspect reports unsupported multi-plane layouts.
    const struct spa_chunk *c = b->datas[0].chunk;
    return !c || !c->size || (c->flags & (SPA_CHUNK_FLAG_CORRUPTED | SPA_CHUNK_FLAG_EMPTY));
}

static void process(void *data) {
    struct capture_pw *s = data;
    struct pw_buffer *p;
    while ((p = pw_stream_dequeue_buffer(s->stream))) {
        // Ignore metadata-only and damaged updates before replacing a good frame.
        if (skip_update(p->buffer)) {
            int res = pw_stream_queue_buffer(s->stream, p);
            if (res < 0) {
                fail(s, res);
                return;
            }
            continue;
        }
        if (s->pending)
            pw_stream_queue_buffer(s->stream, s->pending);
        s->pending = p;
    }
    if (s->pending)
        pw_thread_loop_signal(s->loop, false);
}

static void removed(void *data, struct pw_buffer *p) {
    struct capture_pw *s = data;
    if (p == s->pending)
        s->pending = NULL;
    if (p == s->held) {
        s->held = NULL;
        fail(s, -EPIPE);
    }
}

static const struct pw_stream_events events = {
    PW_VERSION_STREAM_EVENTS,
    .state_changed = state_changed,
    .param_changed = param_changed,
    .process = process,
    .remove_buffer = removed,
};

struct capture_pw *capture_create(void) {
    struct capture_pw *s = calloc(1, sizeof(*s));
    if (!s)
        return NULL;
    s->borrowed_fd = -1;
    s->loop = pw_thread_loop_new("captured", NULL);
    if (!s->loop || pw_thread_loop_start(s->loop) < 0) {
        if (s->loop)
            pw_thread_loop_destroy(s->loop);
        free(s);
        return NULL;
    }
    return s;
}

int capture_connect(struct capture_pw *s, uint32_t node, int w, int h, int fps) {
    pw_thread_loop_lock(s->loop);
    s->size = SPA_RECTANGLE(w, h);
    s->stream = pw_stream_new_simple(pw_thread_loop_get_loop(s->loop), "captured",
        pw_properties_new(PW_KEY_MEDIA_TYPE, "Video", PW_KEY_MEDIA_CATEGORY, "Capture",
                          PW_KEY_MEDIA_ROLE, "Screen", NULL), &events, s);
    uint8_t buf[2048];
    struct spa_pod_builder b = SPA_POD_BUILDER_INIT(buf, sizeof(buf));
    const struct spa_pod *params[4];
    for (int i = 0; i < 4; i++) {
        // A mandatory LINEAR modifier distinguishes DMA from shared memory.
        struct spa_pod_frame f;
        spa_pod_builder_push_object(&b, &f, SPA_TYPE_OBJECT_Format, SPA_PARAM_EnumFormat);
        spa_pod_builder_add(&b,
            SPA_FORMAT_mediaType, SPA_POD_Id(SPA_MEDIA_TYPE_video),
            SPA_FORMAT_mediaSubtype, SPA_POD_Id(SPA_MEDIA_SUBTYPE_raw),
            SPA_FORMAT_VIDEO_format, SPA_POD_Id(i % 2 ? SPA_VIDEO_FORMAT_BGRA : SPA_VIDEO_FORMAT_BGRx),
            SPA_FORMAT_VIDEO_size, SPA_POD_Rectangle(&s->size),
            SPA_FORMAT_VIDEO_framerate, SPA_POD_CHOICE_RANGE_Fraction(
                &SPA_FRACTION(0, 1), &SPA_FRACTION(0, 1), &SPA_FRACTION(fps, 1)),
            SPA_FORMAT_VIDEO_maxFramerate, SPA_POD_CHOICE_RANGE_Fraction(
                &SPA_FRACTION(fps, 1), &SPA_FRACTION(1, 1), &SPA_FRACTION(fps, 1)),
            0);
        if (i < 2) {
            spa_pod_builder_prop(&b, SPA_FORMAT_VIDEO_modifier, SPA_POD_PROP_FLAG_MANDATORY);
            spa_pod_builder_long(&b, 0);
        }
        params[i] = spa_pod_builder_pop(&b, &f);
    }
    int res = s->stream ? pw_stream_connect(s->stream, PW_DIRECTION_INPUT, node,
        PW_STREAM_FLAG_AUTOCONNECT | PW_STREAM_FLAG_MAP_BUFFERS, params, 4) : -ENOMEM;
    pw_thread_loop_unlock(s->loop);
    return res;
}

static int inspect(struct capture_pw *s, struct capture_image *out) {
    struct spa_buffer *b = s->held->buffer;
    if (!s->format || b->n_datas != 1)
        return -EPROTO;
    struct spa_data *d = b->datas;
    struct spa_chunk *c = d->chunk;
    if (c->stride < (int)s->size.width * 4)
        return -EIO;
    uint64_t need = (uint64_t)c->stride * (s->size.height - 1) + s->size.width * 4;
    if (need > c->size || (d->maxsize && (uint64_t)c->offset + need > d->maxsize))
        return -EINVAL;
    out->stride = c->stride;
    out->opaque = s->format == SPA_VIDEO_FORMAT_BGRx;
    if (s->dma) {
        if (d->type != SPA_DATA_DmaBuf || d->fd < 0 || d->fd > INT_MAX ||
            c->offset > UINT32_MAX - d->mapoffset)
            return -EINVAL;
        // PipeWire can remove a buffer on disconnect even while dequeued.
        s->borrowed_fd = fcntl(d->fd, F_DUPFD_CLOEXEC, 0);
        if (s->borrowed_fd < 0)
            return -errno;
        out->fd = s->borrowed_fd;
        out->offset = d->mapoffset + c->offset;
        out->modifier = 0;
    } else {
        if ((d->type != SPA_DATA_MemFd && d->type != SPA_DATA_MemPtr) ||
            !d->data || !d->maxsize)
            return -EINVAL;
        out->fd = -1;
        size_t row = s->size.width * 4;
        if (!s->pixels)
            s->pixels = malloc(row * s->size.height);
        if (!s->pixels)
            return -ENOMEM;
        const uint8_t *src = (uint8_t *)d->data + c->offset;
        for (size_t y = 0; y < s->size.height; y++)
            memcpy(s->pixels + y * row, src + y * c->stride, row);
        out->pixels = s->pixels;
    }
    return 0;
}

int capture_next(struct capture_pw *s, struct capture_image *out, int first) {
    pw_thread_loop_lock(s->loop);
    struct timespec deadline;
    pw_thread_loop_get_time(s->loop, &deadline, (first ? 5 : 1) * SPA_NSEC_PER_SEC);
    while (!s->error && !s->pending) {
        int res = pw_thread_loop_timed_wait_full(s->loop, &deadline);
        if (res == -ETIMEDOUT && !first && !s->error && !s->pending) {
            pw_thread_loop_unlock(s->loop);
            return CAPTURE_IDLE;
        }
        if (res < 0 && !s->pending)
            fail(s, res);
    }
    int res = s->error;
    if (!res) {
        s->held = s->pending;
        s->pending = NULL;
        res = inspect(s, out);
        if (res < 0) {
            pw_stream_queue_buffer(s->stream, s->held);
            s->held = NULL;
        }
    }
    pw_thread_loop_unlock(s->loop);
    return res;
}

void capture_release(struct capture_pw *s) {
    pw_thread_loop_lock(s->loop);
    if (s->borrowed_fd >= 0) {
        close(s->borrowed_fd);
        s->borrowed_fd = -1;
    }
    if (s->held) {
        int res = pw_stream_queue_buffer(s->stream, s->held);
        s->held = NULL;
        if (res < 0)
            fail(s, res);
    }
    pw_thread_loop_unlock(s->loop);
}

void capture_interrupt(struct capture_pw *s) {
    pw_thread_loop_lock(s->loop);
    fail(s, -ECANCELED);
    pw_thread_loop_unlock(s->loop);
}

void capture_destroy(struct capture_pw *s) {
    capture_release(s);
    pw_thread_loop_stop(s->loop);
    free(s->pixels);
    if (s->stream)
        pw_stream_destroy(s->stream);
    pw_thread_loop_destroy(s->loop);
    free(s);
}
