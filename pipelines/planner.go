package pipelines

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"time"

	"distancedesktop/captured/av"
	"distancedesktop/captured/frame"
)

func vaapiDeviceCandidates(configured string) []string {
	if configured != "" {
		return []string{configured}
	}
	var devices []string
	if ents, err := os.ReadDir("/dev/dri"); err == nil {
		for _, ent := range ents {
			if strings.HasPrefix(ent.Name(), "renderD") {
				devices = append(devices, "/dev/dri/"+ent.Name())
			}
		}
	}
	sort.Strings(devices)
	return append(devices, "")
}

func deviceLabel(device string) string {
	if device == "" {
		return "default"
	}
	return device
}

// withEncoderDevice maps video.hw_device onto the libav option encoders use
// when they need a device but take system memory frames.
func withEncoderDevice(opts map[string]string, encoder, device string) map[string]string {
	if device == "" {
		return opts
	}
	var key string
	switch av.Family(encoder) {
	case "nvenc":
		key = "gpu"
	default:
		return opts
	}
	if _, ok := opts[key]; ok {
		return opts
	}
	out := make(map[string]string, len(opts)+1)
	for k, v := range opts {
		out[k] = v
	}
	out[key] = device
	return out
}

// Rank complete paths before trying to open any devices. This keeps a
// compatible GPU path ahead of an earlier encoder's system-memory fallback.
type candidate struct {
	pathSpec
	name string
}

func candidates(paths []pathSpec, names []string, cfg Config, supports func(string, av.HWType) bool) []candidate {
	var out []candidate
	for _, name := range names {
		for _, p := range paths {
			if cfg.Processor != "" && cfg.Processor != "auto" && cfg.Processor != p.processor {
				continue
			}
			if p.hw != av.CPU && !supports(name, p.hw) {
				continue
			}
			// Only apply the override to devices that consume it.
			switch p.hw {
			case av.D3D11:
				if cfg.HWDevice != "" && cfg.HWDevice != p.device {
					continue
				}
			case av.VAAPI, av.CUDA:
				if cfg.HWDevice != "" {
					p.device = cfg.HWDevice
				}
			case av.CPU:
				switch av.Family(name) {
				case "vaapi":
					p.device = cfg.HWDevice
				case "nvenc":
					p.device = cfg.HWDevice
					if gpu, ok := cfg.Options["gpu"]; ok {
						p.device = gpu
					}
				}
			}
			devices := []string{p.device}
			if p.hw == av.VAAPI || (p.hw == av.CPU && av.Family(name) == "vaapi") {
				devices = vaapiDeviceCandidates(p.device)
			}
			for _, device := range devices {
				p.device = device
				out = append(out, candidate{p, name})
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].cost < out[j].cost })
	return out
}

// An idle tick requests a repeat without holding a producer buffer.
var errIdle = errors.New("source idle")

type encoder struct {
	*av.Encoder
	last      *av.Frame // retain one pooled input only for sources that signal idle ticks
	repeat    bool
	acquired  time.Time
	device    *av.HWDevice   // shared input pool or an upload target
	processor frameProcessor // nil for direct CPU capture
	first     *av.Frame      // validated first DMA image, delivered even on an idle desktop
}

func (e *encoder) close() {
	if e.last != nil {
		e.last.Free()
	}
	if e.first != nil {
		e.first.Free()
	}
	if e.processor != nil {
		e.processor.close()
	}
	if e.Encoder != nil {
		e.Close()
	}
	e.device.Close()
}

func (c candidate) openPath(g grabber, cfg av.Config, probe *frame.Frame) (*encoder, error) {
	e := &encoder{}
	fail := func(err error) (*encoder, error) { e.close(); return nil, err }
	cfg.Encoder = c.name
	var err error
	w, h := cfg.W, cfg.H
	if c.hw != av.CPU {
		e.device, err = av.NewHWDevice(c.hw, c.device)
		if err != nil {
			return fail(err)
		}
		cfg.HW, cfg.HWFormat = e.device, c.format
	} else {
		// libav converts and scales CPU inputs. Processors fill a source-sized
		// BGRA buffer even when the output resolution differs.
		w, h = cfg.SrcW, cfg.SrcH
		if av.Family(c.name) == "vaapi" {
			e.device, err = av.NewHWDevice(av.VAAPI, c.device)
			if err != nil {
				return fail(err)
			}
			cfg.UploadDev = e.device
		}
		cfg.Options = withEncoderDevice(cfg.Options, c.name, c.device)
	}
	e.Encoder, err = av.Open(cfg)
	if err != nil {
		return fail(err)
	}
	if c.open != nil {
		e.processor, err = c.open(g, cfg.HW, w, h)
		if err != nil {
			return fail(err)
		}
	}
	if probe != nil {
		f, err := e.Frame()
		if err != nil {
			return fail(err)
		}
		e.first = &f
		e.acquired = probe.Timestamp
		if err := e.processor.process(probe, f); err != nil {
			return fail(err)
		}
	}
	return e, nil
}

func acquireReady(src nativeSource) (*frame.Frame, error) {
	f, err := src.acquire()
	if err != nil {
		return nil, err
	}
	if f.Ready != nil {
		if err := f.Ready(); err != nil {
			f.Close()
			return nil, err
		}
	}
	return f, nil
}

func (e *encoder) capture(g grabber) (av.Frame, error) {
	f, err := e.next(g)
	if err == errIdle && e.last != nil {
		e.acquired = time.Now()
		return e.last.Clone()
	}
	if err == nil && e.repeat {
		if e.last != nil {
			e.last.Free()
			e.last = nil
		}
		retained, err := f.Clone()
		if err != nil {
			f.Free()
			return av.Frame{}, err
		}
		e.last = &retained
	}
	return f, err
}

func (e *encoder) next(g grabber) (av.Frame, error) {
	if e.first != nil {
		f := *e.first
		e.first = nil
		return f, nil
	}
	dst, err := e.Frame()
	if err != nil {
		return av.Frame{}, err
	}
	if e.processor == nil {
		err = g.(cpuGrabber).grab(dst.Bytes())
		e.acquired = time.Now()
	} else {
		var src *frame.Frame
		src, err = acquireReady(g.(nativeSource))
		if err == nil {
			e.acquired = src.Timestamp
			err = e.processor.process(src, dst)
			src.Close()
		}
	}
	if err != nil {
		dst.Free()
		return av.Frame{}, err
	}
	return dst, nil
}

func (s *session) openEncoder(ctx context.Context, g grabber) (*encoder, error) {
	cfg := s.cfg
	names := []string{cfg.Encoder}
	if cfg.Encoder == "" || cfg.Encoder == "auto" {
		names = av.Candidates(cfg.Codec)
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("no %s encoder in this libav build", cfg.Codec)
	}
	desc, paths := sourcePaths(g)
	sw, sh := g.size()
	w, h := sw, sh
	if cfg.Width > 0 && cfg.Height > 0 {
		w, h = cfg.Width, cfg.Height
	}
	w, h = w&^1, h&^1
	if sw <= 0 || sh <= 0 || w <= 0 || h <= 0 {
		return nil, fmt.Errorf("invalid image size %dx%d -> %dx%d", sw, sh, w, h)
	}
	base := av.Config{SrcW: sw, SrcH: sh, W: w, H: h, FPS: cfg.FPS, Bitrate: s.bitrate.Load(), GOP: cfg.GOP, Preset: cfg.Preset, Options: cfg.Options, Primaries: desc.Primaries, TRC: desc.TRC}
	choices := candidates(paths, names, cfg, av.SupportsHW)
	if len(choices) == 0 {
		return nil, fmt.Errorf("no compatible path from %s (%s) through processor %q to %v on device %q", desc.Source, desc.Memory, cfg.Processor, names, cfg.HWDevice)
	}

	// A DMA-BUF's modifier and plane layout determine whether import is
	// possible. Probe each candidate with the same borrowed image, once.
	var probe *frame.Frame
	if desc.Memory == frame.DMABuf {
		var err error
		probe, err = acquireReady(g.(nativeSource))
		if err != nil {
			return nil, fmt.Errorf("first %s image: %w", desc.Source, err)
		}
		defer probe.Close()
	}
	var errs []error
	var fallbacks []string
	for _, c := range choices {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		enc, err := c.openPath(g, base, probe)
		if err != nil {
			err = fmt.Errorf("%s/%s -> %s (%s): %w", c.processor, c.transfer, c.name, deviceLabel(c.device), err)
			errs = append(errs, err)
			fallbacks = append(fallbacks, err.Error())
			log.Printf("skipped %v", err)
			continue
		}
		enc.repeat = desc.RepeatOnIdle
		path := PathInfo{Source: desc.Source, Memory: desc.Memory, SourceDevice: desc.Device, Format: desc.Format, Width: sw, Height: sh,
			Processor: c.processor, Transfer: c.transfer, Device: c.device, Encoder: c.name, Copies: c.copies, Readback: c.readback, Fallbacks: fallbacks}
		if c.hw == av.VideoToolbox && (w != sw || h != sh) {
			path.Transfer = "blit"
		}
		if c.hw == av.CPU && av.Family(c.name) == "vaapi" {
			path.Transfer += "+upload"
		}
		s.mu.Lock()
		s.info = Info{Width: w, Height: h, Encoder: enc.Name, HW: string(enc.HW), LiveBitrate: enc.LiveBitrate(), Path: path}
		s.mu.Unlock()
		log.Printf("%s (%s %s) -> %s/%s -> %s %dx%d@%d", desc.Source, desc.Memory, desc.Format, path.Processor, path.Transfer, enc.Name, w, h, cfg.FPS)
		return enc, nil
	}
	return nil, errors.Join(errs...)
}
