package engine

import (
	"sync"
	"sync/atomic"
	"time"

	"ekesti.dev/etch/gfx/gpu"

	"ekesti.dev/etch-video/media"
)

// MockConfig configures synthetic media generation and error injection for MockBackend.
type MockConfig struct {
	Width      int
	Height     int
	Duration   time.Duration
	FrameRate  float64
	Format     gpu.TextureFormat
	ColorSpace gpu.YCbCrColorSpace
	Range      gpu.YCbCrRange
	Rotation   int
	HasAudio   *bool // nil defaults to true
	HasVideo   *bool // nil defaults to true
	Codec      string
	ZeroCopy   bool

	// AsyncReady keeps Open in StateLoading until the test calls MarkReady() or Fail(err).
	AsyncReady bool
	// OpenErr forces Open to fail with this error.
	OpenErr error
	// FailOnSource maps specific Source.String() values to injected open errors.
	FailOnSource map[string]error
}

// MockBackend is a deterministic, thread-safe in-memory Backend implementation
// producing valid synthetic NV12, I420, RGBA8, or BGRA8 frames with strict
// OnRelease leak accounting for headless unit and UI tests.
type MockBackend struct {
	mu sync.Mutex

	cfg  MockConfig
	opts media.Options
	cb   media.Callbacks

	src      media.Source
	meta     media.Metadata
	state    media.State
	pos      time.Duration
	volume   float64
	muted    bool
	loop     bool
	rate     float64
	lastErr  error
	closed   bool
	frameSeq uint64

	pending   *gpu.ExternalTextureDesc
	presented atomic.Uint64
	dropped   atomic.Uint64
	allocated atomic.Int64
	released  atomic.Int64
	relCalls  atomic.Int64
}

// NewMock constructs a deterministic MockBackend with normalized defaults.
func NewMock(cfg MockConfig, opts media.Options, cb media.Callbacks) *MockBackend {
	if cfg.Width <= 0 {
		cfg.Width = 320
	}
	if cfg.Height <= 0 {
		cfg.Height = 180
	}
	if cfg.Duration == 0 {
		cfg.Duration = 10 * time.Second
	}
	if cfg.FrameRate <= 0 {
		cfg.FrameRate = 30
	}
	if cfg.Codec == "" {
		cfg.Codec = "h264"
	}
	if cfg.Format != gpu.TexFormatRGBA8Premul &&
		cfg.Format != gpu.TexFormatBGRA8Premul &&
		cfg.Format != gpu.TexFormatNV12 &&
		cfg.Format != gpu.TexFormatI420 {
		cfg.Format = gpu.TexFormatNV12
	}
	hasAudio := true
	if cfg.HasAudio != nil {
		hasAudio = *cfg.HasAudio
	}
	hasVideo := true
	if cfg.HasVideo != nil {
		hasVideo = *cfg.HasVideo
	}
	norm := opts.Normalize()
	m := &MockBackend{
		cfg:    cfg,
		opts:   norm,
		cb:     cb,
		state:  media.StateIdle,
		volume: norm.Volume,
		muted:  norm.Muted,
		loop:   norm.Loop,
		rate:   norm.Rate,
		meta: media.Metadata{
			Width:      cfg.Width,
			Height:     cfg.Height,
			Duration:   cfg.Duration,
			FrameRate:  cfg.FrameRate,
			Rotation:   media.NormalizeRotation(cfg.Rotation),
			HasAudio:   hasAudio,
			HasVideo:   hasVideo,
			Codec:      cfg.Codec,
			ColorSpace: FromGPUColorSpace(cfg.ColorSpace),
			Range:      FromGPUColorRange(cfg.Range),
		},
	}
	return m
}

// SetCallbacks updates the callbacks invoked by m. Safe from any goroutine.
func (m *MockBackend) SetCallbacks(cb media.Callbacks) {
	m.mu.Lock()
	m.cb = cb
	m.mu.Unlock()
}

// Open loads src into the mock backend.
func (m *MockBackend) Open(src media.Source) error {
	if err := src.Validate(); err != nil {
		return err
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return media.ErrClosed
	}
	cb := m.cb
	var injected error
	if m.cfg.OpenErr != nil {
		injected = m.cfg.OpenErr
	} else if m.cfg.FailOnSource != nil {
		if err, ok := m.cfg.FailOnSource[src.String()]; ok {
			injected = err
		}
	}
	if injected != nil {
		m.src = src
		m.lastErr = injected
		m.state = media.StateError
		m.mu.Unlock()
		cb.EmitState(media.StateError)
		cb.EmitError(injected)
		return injected
	}

	m.src = src
	m.pos = 0
	m.lastErr = nil
	m.state = media.StateLoading
	asyncReady := m.cfg.AsyncReady
	m.mu.Unlock()

	cb.EmitState(media.StateLoading)
	if !asyncReady {
		m.MarkReady()
	}
	return nil
}

// MarkReady completes an async Open transition, publishes metadata, pushes an
// initial preroll frame (when HasVideo), and transitions to StatePlaying (if
// AutoPlay) or StateReady.
func (m *MockBackend) MarkReady() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	cb := m.cb
	meta := m.meta
	nextState := media.StateReady
	if m.opts.AutoPlay {
		nextState = media.StatePlaying
	}
	m.state = nextState
	hasVideo := m.meta.HasVideo
	m.mu.Unlock()

	cb.EmitReady(meta)
	cb.EmitState(nextState)
	if hasVideo {
		m.PushFrame()
	}
}

// Fail transitions m to StateError with err and fires OnState and OnError.
func (m *MockBackend) Fail(err error) {
	if err == nil {
		err = media.ErrDecode
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.lastErr = err
	m.state = media.StateError
	cb := m.cb
	m.mu.Unlock()

	cb.EmitState(media.StateError)
	cb.EmitError(err)
}

func (m *MockBackend) Play() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return media.ErrClosed
	}
	if m.src.IsZero() {
		m.mu.Unlock()
		return media.ErrNoMedia
	}
	if !m.state.IsReady() {
		m.mu.Unlock()
		return media.ErrNotReady
	}
	if m.state == media.StateEnded {
		m.pos = 0
	}
	m.state = media.StatePlaying
	cb := m.cb
	m.mu.Unlock()

	cb.EmitState(media.StatePlaying)
	return nil
}

func (m *MockBackend) Pause() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return media.ErrClosed
	}
	if m.src.IsZero() {
		m.mu.Unlock()
		return media.ErrNoMedia
	}
	if !m.state.IsReady() {
		m.mu.Unlock()
		return media.ErrNotReady
	}
	m.state = media.StatePaused
	cb := m.cb
	m.mu.Unlock()

	cb.EmitState(media.StatePaused)
	return nil
}

func (m *MockBackend) Seek(pos time.Duration) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return media.ErrClosed
	}
	if m.src.IsZero() {
		m.mu.Unlock()
		return media.ErrNoMedia
	}
	if !m.state.IsReady() {
		m.mu.Unlock()
		return media.ErrNotReady
	}
	if pos < 0 {
		pos = 0
	}
	if m.meta.Duration > 0 && pos > m.meta.Duration {
		pos = m.meta.Duration
	}
	m.pos = pos
	stateChanged := false
	nextState := m.state
	if m.state == media.StateEnded && (m.meta.Duration == 0 || pos < m.meta.Duration) {
		m.state = media.StatePaused
		nextState = media.StatePaused
		stateChanged = true
	}
	hasVideo := m.meta.HasVideo
	cb := m.cb
	m.mu.Unlock()

	if stateChanged {
		cb.EmitState(nextState)
	}
	if hasVideo {
		m.PushFrame()
	}
	return nil
}

// Advance steps simulated playback time by dt (scaled by Rate) when playing,
// handles looping or end-of-stream transitions, and emits a new frame.
func (m *MockBackend) Advance(dt time.Duration) {
	if dt <= 0 {
		return
	}
	m.mu.Lock()
	if m.closed || m.state != media.StatePlaying {
		m.mu.Unlock()
		return
	}
	step := time.Duration(float64(dt) * m.rate)
	m.pos += step
	ended := false
	if m.meta.Duration > 0 && m.pos >= m.meta.Duration {
		if m.loop {
			m.pos = m.pos % m.meta.Duration
		} else {
			m.pos = m.meta.Duration
			m.state = media.StateEnded
			ended = true
		}
	}
	hasVideo := m.meta.HasVideo
	cb := m.cb
	m.mu.Unlock()

	if hasVideo {
		m.PushFrame()
	}
	if ended {
		cb.EmitState(media.StateEnded)
		cb.EmitEnded()
	}
}

// PushFrame synthesizes a new deterministic frame for the current position and
// notifies Callbacks.OnFrame. Any unconsumed pending frame is released cleanly
// and counted as dropped.
func (m *MockBackend) PushFrame() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.frameSeq++
	seq := m.frameSeq
	pos := m.pos
	cfg := m.cfg
	m.mu.Unlock()

	desc := m.makeSyntheticDesc(cfg, seq, pos)
	m.PushCustomFrame(desc)
}

// PushCustomFrame queues desc as the latest pending frame (wrapping OnRelease
// with accounting if not already tracked) and fires Callbacks.OnFrame. Useful
// for injecting custom or invalid descriptors in error-path tests.
func (m *MockBackend) PushCustomFrame(desc gpu.ExternalTextureDesc) {
	m.allocated.Add(1)
	inner := desc.OnRelease
	var once sync.Once
	desc.OnRelease = func() {
		m.relCalls.Add(1)
		once.Do(func() {
			m.released.Add(1)
			if inner != nil {
				inner()
			}
		})
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		ReleaseDesc(&desc)
		return
	}
	prev := m.pending
	cp := desc
	m.pending = &cp
	cb := m.cb
	m.mu.Unlock()

	if prev != nil {
		m.dropped.Add(1)
		ReleaseDesc(prev)
	}
	cb.EmitFrame()
}

func (m *MockBackend) makeSyntheticDesc(cfg MockConfig, seq uint64, pos time.Duration) gpu.ExternalTextureDesc {
	w, h := cfg.Width, cfg.Height
	desc := gpu.ExternalTextureDesc{
		Kind:        gpu.ExternalHandleSoftwareBuffer,
		Width:       w,
		Height:      h,
		Format:      cfg.Format,
		ColorSpace:  cfg.ColorSpace,
		Range:       cfg.Range,
		BackendHint: gpu.BackendSoftware,
	}

	// Deterministic pattern that varies smoothly with seq and seek position so
	// pixel-inspection tests can distinguish initial, advancing, and seeked frames.
	phase := byte((seq*37 + uint64(pos/time.Millisecond)) & 0xFF)

	switch cfg.Format {
	case gpu.TexFormatNV12:
		yPlane := make([]byte, w*h)
		cw, ch := (w+1)/2, (h+1)/2
		uvPlane := make([]byte, cw*ch*2)
		for row := 0; row < h; row++ {
			for col := 0; col < w; col++ {
				bar := (col * 4) / max(w, 1)
				yVal := byte(40 + bar*50 + int(phase%32))
				yPlane[row*w+col] = yVal
			}
		}
		for row := 0; row < ch; row++ {
			for col := 0; col < cw; col++ {
				off := (row*cw + col) * 2
				bar := (col * 4) / max(cw, 1)
				switch bar {
				case 0: // red-ish
					uvPlane[off], uvPlane[off+1] = 90, 210
				case 1: // green-ish
					uvPlane[off], uvPlane[off+1] = 70, 70
				case 2: // blue-ish
					uvPlane[off], uvPlane[off+1] = 210, 110
				default: // neutral shifting with phase
					uvPlane[off], uvPlane[off+1] = 128, byte(128+(int(phase%40)-20))
				}
			}
		}
		desc.CPUPixels = yPlane
		desc.CPUStride = w
		desc.CPUChroma = uvPlane
		desc.CPUChromaStride = cw * 2

	case gpu.TexFormatI420:
		yPlane := make([]byte, w*h)
		cw, ch := (w+1)/2, (h+1)/2
		uPlane := make([]byte, cw*ch)
		vPlane := make([]byte, cw*ch)
		for i := range yPlane {
			yPlane[i] = byte(60 + (i % 120) + int(phase%20))
		}
		for i := range uPlane {
			uPlane[i] = byte(96 + (i % 64))
			vPlane[i] = byte(160 - (i % 64))
		}
		desc.CPUPixels = yPlane
		desc.CPUStride = w
		desc.CPUChroma = uPlane
		desc.CPUChromaStride = cw
		desc.CPUChromaV = vPlane

	case gpu.TexFormatBGRA8Premul:
		pix := make([]byte, w*h*4)
		for row := 0; row < h; row++ {
			for col := 0; col < w; col++ {
				off := (row*w + col) * 4
				pix[off+0] = byte((col + int(phase)) & 0xFF) // B
				pix[off+1] = byte((row * 2) & 0xFF)          // G
				pix[off+2] = byte(200 - (col*100)/max(w, 1)) // R
				pix[off+3] = 255                             // A
			}
		}
		desc.CPUPixels = pix
		desc.CPUStride = w * 4

	default: // TexFormatRGBA8Premul
		pix := make([]byte, w*h*4)
		for row := 0; row < h; row++ {
			for col := 0; col < w; col++ {
				off := (row*w + col) * 4
				pix[off+0] = byte(200 - (col*100)/max(w, 1)) // R
				pix[off+1] = byte((row * 2) & 0xFF)          // G
				pix[off+2] = byte((col + int(phase)) & 0xFF) // B
				pix[off+3] = 255                             // A
			}
		}
		desc.CPUPixels = pix
		desc.CPUStride = w * 4
	}
	return desc
}

func (m *MockBackend) NextFrame() (gpu.ExternalTextureDesc, bool) {
	m.mu.Lock()
	if m.closed || m.pending == nil {
		m.mu.Unlock()
		return gpu.ExternalTextureDesc{}, false
	}
	desc := *m.pending
	m.pending = nil
	m.mu.Unlock()
	m.presented.Add(1)
	return desc, true
}

func (m *MockBackend) Position() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pos
}

func (m *MockBackend) Duration() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.meta.Duration
}

func (m *MockBackend) Metadata() media.Metadata {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.meta
}

func (m *MockBackend) State() media.State {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state
}

func (m *MockBackend) Volume() float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.volume
}

func (m *MockBackend) SetVolume(v float64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return media.ErrClosed
	}
	m.volume = media.ClampVolume(v)
	return nil
}

func (m *MockBackend) Muted() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.muted
}

func (m *MockBackend) SetMuted(muted bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return media.ErrClosed
	}
	m.muted = muted
	return nil
}

func (m *MockBackend) Loop() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.loop
}

func (m *MockBackend) SetLoop(loop bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return media.ErrClosed
	}
	m.loop = loop
	return nil
}

func (m *MockBackend) Rate() float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.rate
}

func (m *MockBackend) SetRate(rate float64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return media.ErrClosed
	}
	m.rate = media.ClampRate(rate)
	return nil
}

func (m *MockBackend) Stats() media.Stats {
	m.mu.Lock()
	fps := 0.0
	if m.state == media.StatePlaying {
		fps = m.meta.FrameRate * m.rate
	}
	zc := m.cfg.ZeroCopy
	fmtStr := m.cfg.Format.String()
	m.mu.Unlock()

	return media.Stats{
		Backend:         "mock",
		ZeroCopy:        zc,
		HandleKind:      gpu.ExternalHandleSoftwareBuffer.String(),
		PixelFormat:     fmtStr,
		FramesPresented: m.presented.Load(),
		FramesDropped:   m.dropped.Load(),
		CurrentFPS:      fps,
	}
}

func (m *MockBackend) Close() error {
	m.mu.Lock()
	m.closed = true
	pending := m.pending
	m.pending = nil
	m.cb = media.Callbacks{}
	m.mu.Unlock()

	if pending != nil {
		ReleaseDesc(pending)
	}
	return nil
}

// AllocatedFrames returns the total number of frames created by m.
func (m *MockBackend) AllocatedFrames() int64 { return m.allocated.Load() }

// ReleasedFrames returns the total number of frames whose OnRelease has completed.
func (m *MockBackend) ReleasedFrames() int64 { return m.released.Load() }

// InFlightFrames returns AllocatedFrames() - ReleasedFrames(). Must reach 0 after teardown.
func (m *MockBackend) InFlightFrames() int64 { return m.allocated.Load() - m.released.Load() }

// ReleaseCallCount returns total invocations of frame OnRelease closures (including idempotent repeats).
func (m *MockBackend) ReleaseCallCount() int64 { return m.relCalls.Load() }

var (
	_ Backend        = (*MockBackend)(nil)
	_ CallbackSetter = (*MockBackend)(nil)
)
