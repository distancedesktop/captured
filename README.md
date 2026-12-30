# captured

Captures a display and encodes it in the same process. The Distance agent spawns it as a child, drives it over JSON-RPC on stdin/stdout and reads encoded video from fd 3. Frames stay on the GPU from capture to encoder wherever the platform allows.

## How capture works

The agent chooses a source with the existing `pipeline` property. Each source describes its native memory, adapter, dimensions, pixel format and color metadata. The session matches that description to a processor and encoder. Use `video.processor` and `video.encoder` to constrain them independently.

| Source | Image delivered to the session |
|---|---|
| `kms` | Current scanout DMA-BUF on any active DRM output, plus a separate cursor when available. Requires access to framebuffer handles. |
| `pipewire_mutter` | GNOME ScreenCast with an embedded cursor. The native PipeWire client negotiates a linear BGRx/BGRA DMA-BUF or shared memory. If opening the native stream fails, it tries GStreamer. Run as the desktop user. |
| `x11_xshm` | X11 root window via MIT-SHM or XGetImage, with XFixes cursor compositing. Requires an authorized `DISPLAY`. |
| `dxgi` | Windows Desktop Duplication texture on the output adapter, including cursor updates. |
| `screencapturekit` | Retained macOS CVPixelBuffer with display color metadata. |

The explicit Linux aliases `kms_nvidia` and `kms_linear` preserve their old display numbering and select OpenGL on NVIDIA and CPU mapping on non-NVIDIA outputs, respectively. Use `kms` to select from all drivers. Display IDs are local to the listed source. In automatic mode, the original probe order and display numbering are preserved, and the session can choose any compatible processor even when the selected display list uses a legacy name.

### Frame processing

| Input | Processor | Encoder input |
|---|---|---|
| DMA-BUF | `vaapi` | DRM PRIME 2 import and VA video processing into an NV12 surface on the encoder device. Scaling, color conversion and cursor blending depend on driver support. |
| DMA-BUF | `opengl` | EGL import, GPU scaling and cursor blending. Copy to a CUDA frame or read BGRA back for a system-memory encoder input. Requires accelerated OpenGL ES. |
| Linear DMA-BUF | `cpu` | Synchronized mapping of XRGB8888 or ARGB8888. Rejects explicit non-linear modifiers. |
| D3D11 texture | `d3d11` or `cpu` | Shared-device GPU copy at native size. Scaling, rotation or `video.options` with `dxgi.zerocopy=0` uses staging and CPU processing. |
| CVPixelBuffer | `videotoolbox` or `cpu` | Wrap at native size, blit to scale, or copy to CPU memory. |
| CPU pixels | `cpu` | Tight BGRA. Libav performs any required scaling, conversion or upload. A CPU input can still feed a hardware encoder. |

The planner ranks whole paths at startup and on restart. A compatible native or GPU path wins over a readback. Encoder preference breaks ties. For DMA-BUF, startup tries the first real image against each candidate so the driver can reject unsupported layouts. It sends the successfully prepared image as the first frame. A later source format change or fatal transfer error ends the session and sends `stopped`. Native PipeWire repeats the last prepared encoder input after one idle second, releasing the producer buffer as soon as processing completes.

KMS reads the current framebuffer and optional cursor plane. Other overlay planes and compositor effects may be absent. If the cursor plane cannot be read, KMS tries XFixes when available. A cursor that becomes unreadable midstream can temporarily disappear without ending desktop capture.

### Code layout

- `frame/` describes borrowed storage, DMA-BUF identities, synchronization and release. A reference to a descriptor alone does not freeze scanout contents.
- `pipelines/pipeline.go` registers sources. `path.go` registers processors by input memory type, and `planner.go` matches and opens the path. `session.go` owns pacing, keyframes, bitrate changes and stats. These run in a single capture loop on one locked OS thread.
- `av/` wraps libavcodec, hardware devices and encoder input pools.
- `server.go` owns JSON-RPC and properties. `writer.go` handles framed media and backpressure.

## Building

Needs a C compiler and development packages for libavcodec, libavutil and libswscale. Linux also links libva and PipeWire and uses the system PipeWire and SPA headers. GStreamer is optional for the Mutter fallback.

```sh
sudo apt install build-essential pkg-config libavcodec-dev libavutil-dev libswscale-dev libva-dev libdrm-dev libpipewire-0.3-dev  # Debian/Ubuntu
brew install ffmpeg pkg-config                                                         # macOS
pacman -S mingw-w64-ucrt-x86_64-{gcc,pkgconf,ffmpeg}                                   # Windows, MSYS2 UCRT64
go build -o captured .
sudo setcap cap_sys_admin+ep captured  # optional, for trusted KMS installations only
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

captured sends a `stopped` notification with `{"error": "..."}` when a stream ends without `stop`.

Settable properties:

| Key | Default | Notes |
|---|---|---|
| `pipeline` | `auto` | a pipeline name, or `auto` for the best one that works |
| `display` | `0` | display id from `list` |
| `video.codec` | `h264` | `h264`, `hevc`, `av1` |
| `video.processor` | `auto` | `cpu`, `opengl`, `vaapi`, `d3d11` or `videotoolbox`. An unavailable explicit choice fails startup. |
| `video.encoder` | `auto` | a libav encoder name (`h264_nvenc`, `hevc_vaapi`, `libx264`, ...). `auto` tries hardware first |
| `video.hw_device` | `""` | hardware device for encoders that take one. For VAAPI this is a DRM render node (`/dev/dri/renderD128`); empty tries each `/dev/dri/renderD*` and then libav's default. For NVENC this is the CUDA GPU index |
| `video.fps` | `60` | |
| `video.width`, `video.height` | `0` | output size, 0 keeps the capture size |
| `video.bitrate` | `10000000` | bits per second. Live on NVENC and x264, the encoder reopens on the others |
| `video.gop` | `0` | frames between keyframes, 0 means only on request |
| `video.preset` | `""` | encoder preset, empty picks a low latency one |
| `video.options` | `{}` | extra libav encoder options |
| `video.keyframe` | | set to `true` to force a keyframe on the next frame |

Changing anything except bitrate and keyframe while streaming restarts the stream. The server checks that an explicit encoder implements the requested codec before applying any properties. `audio.*` keys are reserved and return an error for now.

Read-only properties include `video.active_path`, `version`, `state`, `video.active_pipeline`, `video.active_encoder`, `video.hw` (the hardware frame type, empty for system memory), `video.size`, and `stats.fps`, `stats.frames`, `stats.bitrate`, `stats.capture_avg_ms`, `stats.encode_avg_ms`, `stats.encode_max_ms`, `stats.dropped`, `stats.error`.

```json
{"jsonrpc":"2.0","id":1,"method":"start","params":{"video.encoder":"h264_nvenc","video.width":1920,"video.height":1080}}
{"jsonrpc":"2.0","id":2,"method":"set","params":{"video.bitrate":4000000}}
{"jsonrpc":"2.0","id":3,"method":"get","params":["stats.fps","stats.encode_avg_ms"]}
```

### Inspect a running path

```json
{"jsonrpc":"2.0","id":1,"method":"start","params":{"pipeline":"kms","video.processor":"auto","video.encoder":"auto"}}
{"jsonrpc":"2.0","id":2,"method":"get","params":["video.active_pipeline","video.active_path","video.hw","video.size"]}
```

`video.active_path` is null when idle. During capture it reports the source, input memory and format, input dimensions, processor, transfer, encoder and any selected devices. `fallbacks` contains errors from earlier attempts. `gpu_copies` counts explicit full-frame copies for a fresh image, excluding transforms and driver-internal work. `cpu_readback` indicates a full image read into CPU memory. Both are properties of the selected path, not hardware counters.

## Media

Every record is a 16 byte header and a payload:

```
u32 BE payload length | u8 type | u8 flags | u16 reserved | u64 BE pts (µs) | payload
```

- type `2` is a format record, a JSON object with `codec`, `encoder`, `pipeline`, `hw`, `width`, `height`, `fps` and `display`. One comes before the first packet of every stream, including restarts.
- type `0` is one encoded access unit (Annex B for H.264 and HEVC, OBU for AV1). Flag bit 0 marks a keyframe.

If the reader falls behind and the queue fills, packets are dropped until the next keyframe, and captured asks the encoder for one.

## Bench

`go run ./cmd/capbench -captured ./captured -duration 10s -set video.encoder=h264_nvenc` spawns captured, streams, and prints fps, packet gaps, bitrate, keyframes, captured's own stats and its CPU use. `-o out.h264` keeps the bitstream and `-bitrate-at 5s=2000000` changes the bitrate mid run.

## Testing

```sh
go vet ./...
go test ./...
CAPTURED_TEST_XVFB=1 xvfb-run -a -s '-screen 0 320x240x24 -noreset' go test -race ./...
scripts/test-pipewire.sh
CAPTURED_TEST_GPU=1 go test ./pipelines -run TestGLOverlayComposite -count=1 -v
```

The Xvfb restart test needs MIT-SHM and libx264. The PipeWire script creates a private graph with fixed-rate and variable-rate red test patterns. It needs PipeWire tools, WirePlumber, dbus-run-session, jq and GStreamer tools with the base, good and PipeWire plugins. The GL test needs a usable DRM render node. A passing overlay test does not exercise DMA-BUF import or CUDA interop.

The macOS 15 arm64 job runs `CAPTURED_TEST_SCK=1 go test ./pipelines -run '^TestScreenCaptureKitLive$' -count=1 -timeout=120s -v`. This opens a red and blue test window and captures the main display. It needs a logged-in graphical session, Screen Recording permission, Swift, FFmpeg and ffprobe. It checks the decoded dimensions and both colors for native VideoToolbox wrapping, scaled blitting and CPU readback. Video stays in memory.

On real displays, test native and scaled output, move the cursor over all four edges, request a keyframe while idle and stop and restart the session. Check `video.active_path` for the expected transfer and inspect a decoded recording for geometry, cursor placement and colors.
