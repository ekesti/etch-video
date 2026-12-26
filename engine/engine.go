// Package engine defines the hardware video decoder backend interface,
// platform runtime probing, GPU descriptor conversion helpers, and a
// deterministic MockBackend for headless testing.
package engine

import (
	"sync"
	"time"

	"ekesti.dev/etch/gfx/gpu"

	"ekesti.dev/etch-video/media"
)

// ProbeResult reports the host OS video playback capabilities discovered by Probe.
type ProbeResult struct {
	Available      bool
	Backend        string                 // "avfoundation", "mediafoundation", "gstreamer", "unsupported"
	ZeroCopy       bool                   // true when zero-copy GPU texture interop is supported
	HandleKind     gpu.ExternalHandleKind // primary handle kind offered on this host
	PixelFormats   []gpu.TextureFormat    // supported frame formats in preference order
	HardwareDecode bool                   // true when OS hardware video decoding is available
	Details        string                 // human-readable runtime/driver diagnostics
}

// Backend is a live platform video decoder and playback engine.
// All methods MUST be safe to call concurrently from any goroutine.
type Backend interface {
	// Open loads src and prepares playback. Implementations may load metadata
	// synchronously or asynchronously, invoking Callbacks.OnReady when ready or
	// Callbacks.OnError on failure.
	Open(src media.Source) error

	// Play starts or resumes playback.
	Play() error
	// Pause pauses playback while keeping the current video frame available.
	Pause() error
	// Seek seeks to pos (clamped to [0, Duration]). Seeking while paused MUST
	// decode and deliver an updated frame via OnFrame / NextFrame when media has video.
	Seek(pos time.Duration) error

	Position() time.Duration
	Duration() time.Duration
	Metadata() media.Metadata
	State() media.State

	Volume() float64
	SetVolume(v float64) error
	Muted() bool
	SetMuted(muted bool) error
	Loop() bool
	SetLoop(loop bool) error
	Rate() float64
	SetRate(rate float64) error

	Stats() media.Stats

	// NextFrame pops the latest decoded frame descriptor, or returns (zero, false)
	// if no new frame has arrived since the previous NextFrame call.
	//
	// Ownership contract:
	//   - When ok is true, the caller owns desc.OnRelease (if non-nil).
	//   - Passing desc to ui.Resources.RegisterTexture / UpdateTexture transfers
	//     OnRelease ownership to Etch, which invokes it after GPU retirement or
	//     immediately on error.
	//   - If the caller discards desc without registering it, the caller MUST
	//     call desc.OnRelease() itself.
	//   - Backends MUST wrap desc.OnRelease with OnceRelease (sync.Once) so
	//     repeated invocation is always a safe no-op.
	NextFrame() (gpu.ExternalTextureDesc, bool)

	// Close stops playback, releases all OS/GPU resources and any unconsumed
	// pending frames, and makes subsequent control operations return media.ErrClosed.
	// Close MUST be idempotent.
	Close() error
}

// CallbackSetter is an optional interface implemented by backends (such as
// MockBackend) that allow attaching or replacing callbacks after construction.
type CallbackSetter interface {
	SetCallbacks(cb media.Callbacks)
}

var (
	platformMu    sync.RWMutex
	platformProbe func() ProbeResult
	platformNew   func(opts media.Options, cb media.Callbacks) (Backend, error)
)

// registerPlatform wires the active OS backend from a platform-tagged init().
func registerPlatform(probe func() ProbeResult, create func(media.Options, media.Callbacks) (Backend, error)) {
	platformMu.Lock()
	platformProbe = probe
	platformNew = create
	platformMu.Unlock()
}

// Probe inspects the current host OS and reports available video backend
// capabilities without opening any media file.
func Probe() ProbeResult {
	platformMu.RLock()
	fn := platformProbe
	platformMu.RUnlock()
	if fn != nil {
		return fn()
	}
	return unsupportedProbeResult()
}

// New creates a new platform video Backend configured with opts and cb.
func New(opts media.Options, cb media.Callbacks) (Backend, error) {
	platformMu.RLock()
	fn := platformNew
	platformMu.RUnlock()
	if fn == nil {
		return nil, media.ErrUnsupported
	}
	return fn(opts.Normalize(), cb)
}

func unsupportedProbeResult() ProbeResult {
	return ProbeResult{
		Available:  false,
		Backend:    "unsupported",
		HandleKind: gpu.ExternalHandleNone,
		Details:    "no native video backend registered for this target",
	}
}

// OnceRelease wraps fn in a sync.Once so OnRelease callbacks are guaranteed
// idempotent even if invoked from multiple cleanup paths. Returns nil if fn is nil.
func OnceRelease(fn func()) func() {
	if fn == nil {
		return nil
	}
	var once sync.Once
	return func() {
		once.Do(fn)
	}
}

// ReleaseDesc safely invokes desc.OnRelease if non-nil.
func ReleaseDesc(desc *gpu.ExternalTextureDesc) {
	if desc == nil {
		return
	}
	if fn := desc.OnRelease; fn != nil {
		desc.OnRelease = nil
		fn()
	}
}

// ToGPUColorSpace converts a media.ColorSpace to gpu.YCbCrColorSpace.
func ToGPUColorSpace(cs media.ColorSpace) gpu.YCbCrColorSpace {
	switch cs {
	case media.ColorSpaceBT601:
		return gpu.YCbCrBT601
	case media.ColorSpaceBT2020:
		return gpu.YCbCrBT2020
	default:
		return gpu.YCbCrBT709
	}
}

// FromGPUColorSpace converts a gpu.YCbCrColorSpace to media.ColorSpace.
func FromGPUColorSpace(cs gpu.YCbCrColorSpace) media.ColorSpace {
	switch cs {
	case gpu.YCbCrBT601:
		return media.ColorSpaceBT601
	case gpu.YCbCrBT2020:
		return media.ColorSpaceBT2020
	default:
		return media.ColorSpaceBT709
	}
}

// ToGPUColorRange converts a media.ColorRange to gpu.YCbCrRange.
func ToGPUColorRange(r media.ColorRange) gpu.YCbCrRange {
	if r == media.ColorRangeFull {
		return gpu.YCbCrRangeFull
	}
	return gpu.YCbCrRangeLimited
}

// FromGPUColorRange converts a gpu.YCbCrRange to media.ColorRange.
func FromGPUColorRange(r gpu.YCbCrRange) media.ColorRange {
	if r == gpu.YCbCrRangeFull {
		return media.ColorRangeFull
	}
	return media.ColorRangeLimited
}
