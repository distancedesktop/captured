# captured

Captures a display, and optionally the desktop audio, and encodes them in the same process. The Distance agent spawns it as a child, drives it over JSON-RPC on stdin/stdout and reads encoded video and audio from fd 3. Frames stay on the GPU from capture to encoder wherever the platform allows.

## Layout

`main.go`, `server.go` (JSON-RPC and properties) and `writer.go` (media records) are the process. Encoding is in `av/`, a small cgo wrapper around libavcodec (H.264/HEVC/AV1 video, Opus audio via libswresample and libopus). Video capture lives in `pipelines/`, one file per pipeline, named `<source>_<capturer>_<os>.go`:

| Pipeline | File | What it does |
|---|---|---|
| `kms_nvidia` | `kms_nvidia_linux.go` | Imports the NVIDIA scanout dma-buf into EGL, blits (and scales) it into a texture, composites the DRM cursor plane (or the XFixes cursor when X is present), copies that into a CUDA frame over CUDA-GL interop and hands it to NVENC. Scanout pixels stay on the GPU. Falls back to `glReadPixels` for software encoders. Needs `CAP_SYS_ADMIN`. |
| `pipewire_mutter` | `pipewire_mutter_linux.go` | GNOME Mutter ScreenCast → PipeWire → `gst-launch-1.0`. Cursor included. Frames only arrive when the screen changes. Run as the desktop user. |
| `kms_linear` | `kms_linear_linux.go` | Maps a linear scanout buffer and copies it (virtio-gpu, simpledrm, some iGPUs). Refuses tiled buffers. |
| `x11_xshm` | `x11_xshm_linux.go` | X11 root window (display 0), using MIT-SHM with an XGetImage fallback. XFixes supplies the cursor, composited over the frame. Needs `DISPLAY` and X server authorization. Lower priority than KMS. |
| `screencapturekit` | `screencapturekit_darwin.go`, `capsck_darwin.m` | macOS ScreenCaptureKit. Frames arrive as CVPixelBuffers and go to VideoToolbox encoders without leaving the GPU (wrapped in place at native size, `VTPixelTransferSession` blit when scaling). CPU encoders lock and copy the same buffer. |
| `dxgi` | `dxgi_windows.go` | Windows DXGI Desktop Duplication. When the encoder takes D3D11 frames at the capture size (nvenc, amf, mf, qsv), the duplication moves onto the encoder's device and frames are copied GPU to GPU straight into it; scaled or rotated outputs fall back to a staging texture copy, and `video.options` `dxgi.zerocopy=0` forces that path. Cursor included. Repeats the last frame when the screen is idle and recreates the duplication on access loss (UAC, mode change, fullscreen). |

Shared bits: `pipeline.go` (interface and registry), `session.go` (the capture and encode loop, encoder choice, stats), `drm_linux.go`, `egl_linux.go`, `cuda_linux.go`. Capture libraries are loaded at runtime with purego (golang.org/x/sys/windows on Windows). libav is linked with cgo.

Nothing falls back to a fake image. If a pipeline can't capture, it says why.

Desktop audio is separate from the video pipelines: `audio/` captures what the host is playing, one file per platform behind build tags, and `audio.go` encodes it as Opus and queues it on the media output.

| OS | File | Source |
|---|---|---|
| Linux | `audio/pulse_linux.go` | PulseAudio API, loaded at runtime with purego (`libpulse-simple.so.0`, `libpulse.so.0`; PipeWire serves it through pipewire-pulse). Default: the monitor of the default sink. Any other source can be named. |
| macOS | `audio/sck_darwin.go`, `capsckaudio_darwin.m` | ScreenCaptureKit audio (macOS 13+) on its own audio-only `SCStream`, excluding captured's own audio. System mix only. Same Screen Recording permission as video. |
| Windows | `audio/wasapi_windows.go` | WASAPI loopback on the default render endpoint, or one named by endpoint id or friendly name. |
| other | `audio/stub.go` | reports unsupported |

## Building

Needs a C compiler and the libavcodec, libavutil, libswscale and libswresample dev packages (found with pkg-config). Audio needs an Opus encoder in libav (libopus, or the built-in `opus` encoder as a fallback); the distro ffmpeg packages have it.

```sh
sudo apt install build-essential pkg-config libavcodec-dev libavutil-dev libswscale-dev libswresample-dev  # Debian/Ubuntu
brew install ffmpeg pkg-config                                                         # macOS
pacman -S mingw-w64-ucrt-x86_64-{gcc,pkgconf,ffmpeg}                                   # Windows, MSYS2 UCRT64
go build -o captured .
sudo setcap cap_sys_admin+ep captured  # for kms_nvidia, same as Sunshine's KMS capture
./captured --list                      # every pipeline, whether it works here, and its displays
```

## Running

captured is meant to be spawned. stdin/stdout carry JSON-RPC 2.0, one message per line. Logs go to stderr. Encoded records go to `--media` (default `fd:3`, an inherited fd or Windows handle, or a file path). When stdin closes, captured stops and exits.

## Control

| Method | Params | Result |
|---|---|---|
| `list` | none | pipelines, whether each works here and its displays |
| `get` | `["key", ...]` or nothing for all | `{key: value}` |
| `set` | `{key: value}` | the changed keys and their new values |
| `start` | `{key: value}` (optional, applied like `set`) | every property |
| `stop` | none | `{}` |

captured sends a `stopped` notification with `{"error": "..."}` when the video stream ends without `stop`, and `audio_stopped` (same shape) when audio does.

Settable properties:

| Key | Default | Notes |
|---|---|---|
| `pipeline` | `auto` | a pipeline name, or `auto` for the best one that works |
| `display` | `0` | display id from `list` |
| `video.codec` | `h264` | `h264`, `hevc`, `av1` |
| `video.encoder` | `auto` | a libav encoder name (`h264_nvenc`, `hevc_vaapi`, `libx264`, ...). `auto` tries hardware first |
| `video.hw_device` | `""` | hardware device for encoders that take one. For VAAPI this is a DRM render node (`/dev/dri/renderD128`); empty tries each `/dev/dri/renderD*` and then libav's default. For NVENC this is the CUDA GPU index |
| `video.fps` | `60` | |
| `video.width`, `video.height` | `0` | output size, 0 keeps the capture size |
| `video.bitrate` | `10000000` | bits per second. Live on NVENC and x264, the encoder reopens on the others |
| `video.gop` | `0` | frames between keyframes, 0 means only on request |
| `video.preset` | `""` | encoder preset, empty picks a low latency one |
| `video.options` | `{}` | extra libav encoder options |
| `video.keyframe` | | set to `true` to force a keyframe on the next frame |

Changing anything except bitrate and keyframe while streaming restarts the stream.

Audio properties (all of them only touch the audio session; video keeps running):

| Key | Default | Notes |
|---|---|---|
| `audio.enabled` | `false` | capture desktop audio and send it as Opus. Takes effect on the next `start`, or right away when something is streaming |
| `audio.device` | `""` | `""` is the default loopback (what the host plays). Linux: a PulseAudio source name, usually `<sink>.monitor`, a microphone works too. Windows: an endpoint id or friendly name of a render device. macOS: only `""` or `system` |
| `audio.bitrate` | `128000` | Opus bits per second, 6000..510000. Reopens the audio encoder (a short gap), video is untouched |

Read-only: `audio.active_device` (what `""` resolved to; null when audio is off), `audio.active_encoder` (`libopus` or `opus`), `audio.devices` (the capturable devices, `[{"name", "description", "default", "loopback"}]`, only returned when asked for by name), and `stats.audio_packets`, `stats.audio_bitrate` (measured over the last second), `stats.audio_dropped` (packets dropped because the media reader fell behind), `stats.audio_resyncs` (times the capture clock had to jump), `stats.audio_error`. `list` also reports `audio.devices` and `audio.encoders`.

Audio runs on its own. A video restart (changing a video property) leaves it running, and so does the video stream ending by itself or sitting idle (`pipewire_mutter` sends nothing on a still screen). It stops on `stop`, on `audio.enabled=false`, or when capture fails, in which case captured sends an `audio_stopped` notification with `{"error": "..."}` and `stats.audio_error` says why. If audio can't open when `start` runs, video starts anyway and the same notification reports it; `set audio.enabled=true` while streaming returns the error to the caller instead. A device that goes away or changes (a Windows default endpoint switch, a PulseAudio source removed) ends the audio session the same way; set `audio.enabled` again to reopen on the new default.

Read-only: `version`, `state`, `video.active_pipeline`, `video.active_encoder`, `video.hw` (the hardware frame type, empty for system memory), `video.size`, and `stats.fps`, `stats.frames`, `stats.bitrate`, `stats.capture_avg_ms`, `stats.encode_avg_ms`, `stats.encode_max_ms`, `stats.dropped`, `stats.error`.

```json
{"jsonrpc":"2.0","id":1,"method":"start","params":{"video.encoder":"h264_nvenc","video.width":1920,"video.height":1080}}
{"jsonrpc":"2.0","id":2,"method":"set","params":{"video.bitrate":4000000}}
{"jsonrpc":"2.0","id":3,"method":"get","params":["stats.fps","stats.encode_avg_ms"]}
```

## Media

Every record is a 16 byte header and a payload:

```
u32 BE payload length | u8 type | u8 flags | u16 reserved | u64 BE pts (µs) | payload
```

- type `2` is a video format record, a JSON object with `kind` (`"video"`), `codec`, `encoder`, `pipeline`, `hw`, `width`, `height`, `fps` and `display`. One comes before the first video packet of every video stream, including restarts.
- type `3` is an audio format record, a JSON object with `kind` (`"audio"`), `codec` (`opus`), `encoder`, `sample_rate` (48000), `channels` (2), `frame_ms` (20), `bitrate`, `device` (what was captured) and `extradata`, the base64 OpusHead (RFC 7845, with the pre-skip a decoder wants). One comes before the first audio packet of every audio stream, including a restart for a new bitrate or device.
- type `0` is one encoded access unit (Annex B for H.264 and HEVC, OBU for AV1). Flag bit 0 marks a keyframe.
- type `1` is one Opus packet of exactly 20 ms (48 kHz stereo), payload is the raw packet, no Ogg. Flag bit 0 is always set, every packet decodes on its own.

Audio is off by default, and its records are new types (1 and 3), so a reader that only knows video skips them by length and never sees an audio format where it expects a video one. The only change to existing records is the extra `kind` field in the video format JSON.

### Clock

`pts` is microseconds for both video and audio, on one clock: the time since captured began streaming from idle (the `start` that found nothing running). The epoch is kept while either stream is up, so a video restart does not reset it, and audio and video lined up by `pts` stay in sync across restarts. A `start` from idle starts the epoch over, as it always started pts at about zero. Video `pts` is when the frame was grabbed. Audio `pts` is when the first sample of the packet was captured: the time the data was read minus the capture latency the platform reports (PulseAudio's stream latency, the QPC position WASAPI gives each packet, the host-clock timestamp ScreenCaptureKit puts on each buffer). Timestamps count samples, so packets are exactly 20 ms apart, and follow the host clock slowly so audio device drift doesn't build up. If capture stalls for more than 100 ms the timeline jumps forward to the new capture time (the packets before and after are not 20 ms apart, and `stats.audio_resyncs` counts it). Windows loopback produces no data while nothing plays, so that source fills the quiet with silence and keeps the stream continuous.

The first audio packet usually has a lower `pts` than the first video packet: audio capture is up before the video encoder is.

### Drops

The queue holds 128 records. When the reader falls behind and it fills, video packets are dropped until the next keyframe, and captured asks the encoder for one (`stats.dropped`). Audio is not held back for keyframes and a video drop never discards it: a video restart leaves queued audio in place, and an audio packet is dropped only if the queue has no room when it arrives (`stats.audio_dropped`, separate from video).

## Bench

`go run ./cmd/capbench -captured ./captured -duration 10s -set video.encoder=h264_nvenc` spawns captured, streams, and prints fps, packet gaps, bitrate, keyframes, captured's own stats and its CPU use. `-o out.h264` keeps the bitstream and `-bitrate-at 5s=2000000` changes the bitrate mid run. With `-set audio.enabled=true` it also reports the Opus packets (count, bitrate, arrival gaps, pts spacing and irregular steps, offset to the first video pts), and `-audio-o out.ogg` (which turns audio on) writes them as an Ogg Opus file that ffprobe and ffmpeg can play.
