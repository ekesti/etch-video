// Package media defines platform-agnostic video media types, options,
// metadata, telemetry statistics, callbacks, and sentinel errors for
// ekesti.dev/etch-video. It depends only on the Go standard library.
package media

import (
	"fmt"
	"math"
	"time"
)

// MinRate and MaxRate bound supported playback speeds.
const (
	MinRate = 0.0625
	MaxRate = 16.0
)

// State represents the playback lifecycle state of a video player or backend.
type State uint8

const (
	StateIdle State = iota
	StateLoading
	StateReady
	StatePlaying
	StatePaused
	StateEnded
	StateError
)

// String returns a lowercase symbolic name for s.
func (s State) String() string {
	switch s {
	case StateIdle:
		return "idle"
	case StateLoading:
		return "loading"
	case StateReady:
		return "ready"
	case StatePlaying:
		return "playing"
	case StatePaused:
		return "paused"
	case StateEnded:
		return "ended"
	case StateError:
		return "error"
	default:
		return fmt.Sprintf("state(%d)", s)
	}
}

// IsReady reports whether media metadata has been loaded and the player can
// render frames, play, pause, or seek.
func (s State) IsReady() bool {
	return s == StateReady || s == StatePlaying || s == StatePaused || s == StateEnded
}

// ColorSpace identifies the YCbCr color matrix reported in stream metadata.
type ColorSpace uint8

const (
	ColorSpaceBT709 ColorSpace = iota
	ColorSpaceBT601
	ColorSpaceBT2020
)

// String returns a symbolic name for c.
func (c ColorSpace) String() string {
	switch c {
	case ColorSpaceBT709:
		return "bt709"
	case ColorSpaceBT601:
		return "bt601"
	case ColorSpaceBT2020:
		return "bt2020"
	default:
		return fmt.Sprintf("colorspace(%d)", c)
	}
}

// ColorRange identifies limited (video/TV) vs full (PC) YCbCr sample scaling.
type ColorRange uint8

const (
	ColorRangeLimited ColorRange = iota
	ColorRangeFull
)

// String returns a symbolic name for r.
func (r ColorRange) String() string {
	switch r {
	case ColorRangeLimited:
		return "limited"
	case ColorRangeFull:
		return "full"
	default:
		return fmt.Sprintf("range(%d)", r)
	}
}

// HardwareDecodeMode controls whether OS hardware video decoding is preferred,
// forced, or disabled. The zero value (HardwareDecodeAuto) prefers hardware
// decoding with automatic software fallback.
type HardwareDecodeMode uint8

const (
	HardwareDecodeAuto HardwareDecodeMode = iota
	HardwareDecodeRequired
	HardwareDecodeDisabled
)

// String returns a symbolic name for m.
func (m HardwareDecodeMode) String() string {
	switch m {
	case HardwareDecodeAuto:
		return "auto"
	case HardwareDecodeRequired:
		return "required"
	case HardwareDecodeDisabled:
		return "disabled"
	default:
		return fmt.Sprintf("hwdecode(%d)", m)
	}
}

// Metadata describes decoded stream properties for the currently opened source.
type Metadata struct {
	// Width and Height are the coded pixel dimensions prior to display rotation.
	Width  int
	Height int
	// Duration is the total media duration, or 0 for live/unknown streams.
	Duration time.Duration
	// FrameRate is the nominal video frame rate in frames per second.
	FrameRate float64
	// Rotation is clockwise display rotation in degrees (0, 90, 180, or 270).
	Rotation int
	HasAudio bool
	HasVideo bool
	// Codec is an informational codec name such as "h264", "hevc", "vp9", or "av1".
	Codec      string
	ColorSpace ColorSpace
	Range      ColorRange
}

// NormalizeRotation maps any angle in degrees to its nearest canonical
// clockwise quadrant: 0, 90, 180, or 270.
func NormalizeRotation(deg int) int {
	r := ((deg % 360) + 360) % 360
	switch {
	case r >= 45 && r < 135:
		return 90
	case r >= 135 && r < 225:
		return 180
	case r >= 225 && r < 315:
		return 270
	default:
		return 0
	}
}

// DisplaySize returns the effective display dimensions after applying Rotation.
// For 90° and 270° rotations, Width and Height are swapped.
func (m Metadata) DisplaySize() (width, height int) {
	rot := NormalizeRotation(m.Rotation)
	if rot == 90 || rot == 270 {
		return m.Height, m.Width
	}
	return m.Width, m.Height
}

// Options configures initial playback and decoder preferences.
// The zero value is valid: Volume defaults to 1.0, Rate defaults to 1.0, and
// HardwareDecode defaults to HardwareDecodeAuto (prefer HW with SW fallback).
type Options struct {
	AutoPlay       bool
	Loop           bool
	Muted          bool
	Volume         float64 // initial gain in (0, 1]; 0 defaults to 1.0 (use Muted: true to start silent)
	Rate           float64 // initial playback rate; <= 0 defaults to 1.0
	HardwareDecode HardwareDecodeMode
}

// DefaultOptions returns the recommended baseline playback options.
func DefaultOptions() Options {
	return Options{
		Volume:         1.0,
		Rate:           1.0,
		HardwareDecode: HardwareDecodeAuto,
	}
}

// Normalize returns a sanitized copy of o with defaults applied and Volume and
// Rate clamped to valid ranges.
func (o Options) Normalize() Options {
	if math.IsNaN(o.Volume) || math.IsInf(o.Volume, 0) || o.Volume <= 0 {
		o.Volume = 1.0
	} else {
		o.Volume = ClampVolume(o.Volume)
	}
	o.Rate = ClampRate(o.Rate)
	return o
}

// ClampVolume clamps an audio gain level into [0, 1]. NaN maps to 0.
func ClampVolume(v float64) float64 {
	if math.IsNaN(v) || v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// ClampRate clamps a playback speed into [MinRate, MaxRate]. Non-positive,
// NaN, or infinite inputs default to 1.0.
func ClampRate(rate float64) float64 {
	if math.IsNaN(rate) || math.IsInf(rate, 0) || rate <= 0 {
		return 1.0
	}
	if rate < MinRate {
		return MinRate
	}
	if rate > MaxRate {
		return MaxRate
	}
	return rate
}

// Stats reports live decoder and presentation telemetry.
type Stats struct {
	Backend         string // e.g. "avfoundation", "mediafoundation", "gstreamer", "mock"
	ZeroCopy        bool
	HandleKind      string // e.g. "iosurface", "dxgi_shared", "dma_buf", "software_buffer", "none"
	PixelFormat     string // e.g. "nv12", "i420", "bgra8", "rgba8"
	FramesPresented uint64
	FramesDropped   uint64
	CurrentFPS      float64
}

// Callbacks receives asynchronous lifecycle and frame notifications from a
// video engine. Handlers may be invoked from background engine goroutines and
// must not block.
type Callbacks struct {
	OnReady func(Metadata)
	OnState func(State)
	OnEnded func()
	OnError func(error)
	OnFrame func()
}

// EmitReady safely invokes OnReady if non-nil.
func (cb Callbacks) EmitReady(meta Metadata) {
	if cb.OnReady != nil {
		cb.OnReady(meta)
	}
}

// EmitState safely invokes OnState if non-nil.
func (cb Callbacks) EmitState(st State) {
	if cb.OnState != nil {
		cb.OnState(st)
	}
}

// EmitEnded safely invokes OnEnded if non-nil.
func (cb Callbacks) EmitEnded() {
	if cb.OnEnded != nil {
		cb.OnEnded()
	}
}

// EmitError safely invokes OnError if non-nil and err is non-nil.
func (cb Callbacks) EmitError(err error) {
	if cb.OnError != nil && err != nil {
		cb.OnError(err)
	}
}

// EmitFrame safely invokes OnFrame if non-nil.
func (cb Callbacks) EmitFrame() {
	if cb.OnFrame != nil {
		cb.OnFrame()
	}
}
