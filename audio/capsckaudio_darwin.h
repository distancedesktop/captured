#ifndef CAPTURED_CAPSCKAUDIO_DARWIN_H
#define CAPTURED_CAPSCKAUDIO_DARWIN_H

#include <stdint.h>

// System audio from ScreenCaptureKit (macOS 13+), as interleaved float32
// stereo at the requested rate. The stream is its own SCStream, separate from
// the video one, so video restarts don't touch it. Audio from captured itself
// is excluded.

// cap_sckaudio_start opens the stream. Returns an opaque handle or NULL with
// errbuf set.
void *cap_sckaudio_start(int rate, char *errbuf, int errlen);

// cap_sckaudio_read waits up to timeout_ms for the next buffer and copies it
// into buf (cap bytes). 0 = data: *frames sample frames, captured *age_s
// seconds ago on the host clock. 1 = timed out, <0 = stream error (errbuf set).
int cap_sckaudio_read(void *h, void *buf, int cap, int timeout_ms, int *frames, double *age_s,
	char *errbuf, int errlen);

// cap_sckaudio_stop tears the stream down and frees the handle.
void cap_sckaudio_stop(void *h);

#endif
