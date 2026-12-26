// Package view provides the Etch UI Player controller, narrow-scope Video
// rendering component, and headless-first composable Controls transport bar.
package view

import (
	"sync"
	"sync/atomic"
	"time"

	"ekesti.dev/etch/gfx/gpu"
	"ekesti.dev/etch/ui"

	"ekesti.dev/etch-video/engine"
	"ekesti.dev/etch-video/media"
)

type playerErrBox struct {
	seq uint64
	err error
}

// PlayerOptions configures Player creation when using NewPlayerWithOptions.
type PlayerOptions struct {
	media.Options
	media.Callbacks
}

// Player owns a live engine.Backend and exposes ergonomic, goroutine-safe
// playback controls plus narrow reactive Etch signals. Player implements
// io.Closer so ui.Use disposes it automatically when its owning scope unmounts.
type Player struct {
	mu      sync.RWMutex
	backend engine.Backend
	userCB  media.Callbacks
	src     media.Source
	lastErr error
	errSeq  uint64
	closed  bool

	nextListenerID uint64
	frameListeners map[uint64]func()
	resetListeners map[uint64]func()

	// Narrow reactive signals subscribed ONLY by leaf UI scopes.
	stateSig ui.State[media.State]
	posSig   ui.State[time.Duration]
	durSig   ui.State[time.Duration]
	metaSig  ui.State[media.Metadata]
	errSig   ui.State[playerErrBox]
	volSig   ui.State[float64]
	mutedSig ui.State[bool]
	loopSig  ui.State[bool]
	rateSig  ui.State[float64]

	inCallback atomic.Int32
}

// Open creates a Player using the current platform's native video engine and
// opens source (a local file path or URL).
func Open(source string, opts ...media.Options) (*Player, error) {
	return OpenSource(media.ParseSource(source), opts...)
}

// OpenSource creates a Player using the current platform's native video engine
// and opens src.
func OpenSource(src media.Source, opts ...media.Options) (*Player, error) {
	p, err := NewPlayer(opts...)
	if err != nil {
		return nil, err
	}
	if err := p.OpenSource(src); err != nil {
		_ = p.Close()
		return nil, err
	}
	return p, nil
}

// NewPlayer creates an idle Player backed by the current platform's native
// video engine. Call Open or OpenSource to begin loading media.
func NewPlayer(opts ...media.Options) (*Player, error) {
	var o media.Options
	if len(opts) > 0 {
		o = opts[0]
	}
	return NewPlayerWithOptions(PlayerOptions{Options: o})
}

// NewPlayerWithOptions creates an idle Player with explicit playback options
// and lifecycle callbacks.
func NewPlayerWithOptions(opts PlayerOptions) (*Player, error) {
	norm := opts.Options.Normalize()
	p := newPlayerShell(norm, opts.Callbacks)
	be, err := engine.New(norm, p.engineCallbacks())
	if err != nil {
		p.mu.Lock()
		p.closed = true
		p.lastErr = err
		p.errSeq++
		seq := p.errSeq
		p.mu.Unlock()
		p.errSig.Set(playerErrBox{seq: seq, err: err})
		p.stateSig.Set(media.StateError)
		return nil, err
	}
	p.attachBackend(be)
	return p, nil
}

// NewPlayerWithBackend wraps a custom or mock engine.Backend (such as
// *engine.MockBackend) in a Player. If be implements engine.CallbackSetter,
// Player automatically wires its callbacks to be.
func NewPlayerWithBackend(be engine.Backend, cb ...media.Callbacks) *Player {
	var userCB media.Callbacks
	if len(cb) > 0 {
		userCB = cb[0]
	}
	opts := media.DefaultOptions()
	if be != nil {
		opts.Volume = be.Volume()
		opts.Muted = be.Muted()
		opts.Loop = be.Loop()
		opts.Rate = be.Rate()
	}
	p := newPlayerShell(opts, userCB)
	if be != nil {
		p.attachBackend(be)
		if setter, ok := be.(engine.CallbackSetter); ok {
			setter.SetCallbacks(p.engineCallbacks())
		}
	}
	return p
}

func newPlayerShell(opts media.Options, userCB media.Callbacks) *Player {
	p := &Player{
		userCB: userCB,
	}
	p.stateSig.Set(media.StateIdle)
	p.volSig.Set(media.ClampVolume(opts.Volume))
	p.mutedSig.Set(opts.Muted)
	p.loopSig.Set(opts.Loop)
	p.rateSig.Set(media.ClampRate(opts.Rate))
	return p
}

func (p *Player) attachBackend(be engine.Backend) {
	p.mu.Lock()
	p.backend = be
	p.mu.Unlock()

	if be == nil {
		return
	}
	st := be.State()
	meta := be.Metadata()
	dur := be.Duration()
	if dur <= 0 && meta.Duration > 0 {
		dur = meta.Duration
	}
	p.stateSig.Set(st)
	p.metaSig.Set(meta)
	p.durSig.Set(dur)
	p.posSig.Set(be.Position())
	p.volSig.Set(be.Volume())
	p.mutedSig.Set(be.Muted())
	p.loopSig.Set(be.Loop())
	p.rateSig.Set(be.Rate())
}

func (p *Player) engineCallbacks() media.Callbacks {
	return media.Callbacks{
		OnReady: func(meta media.Metadata) {
			p.inCallback.Add(1)
			defer p.inCallback.Add(-1)

			p.mu.Lock()
			if p.closed {
				p.mu.Unlock()
				return
			}
			p.lastErr = nil
			p.errSeq++
			seq := p.errSeq
			userCB := p.userCB
			be := p.backend
			p.mu.Unlock()

			p.errSig.Set(playerErrBox{seq: seq, err: nil})
			p.metaSig.Set(meta)
			dur := meta.Duration
			if dur <= 0 && be != nil {
				dur = be.Duration()
			}
			p.durSig.Set(dur)
			if be != nil {
				p.stateSig.Set(be.State())
				p.posSig.Set(be.Position())
			}
			userCB.EmitReady(meta)
		},
		OnState: func(st media.State) {
			p.inCallback.Add(1)
			defer p.inCallback.Add(-1)

			p.mu.RLock()
			if p.closed {
				p.mu.RUnlock()
				return
			}
			userCB := p.userCB
			p.mu.RUnlock()

			p.stateSig.Set(st)
			userCB.EmitState(st)
		},
		OnEnded: func() {
			p.inCallback.Add(1)
			defer p.inCallback.Add(-1)

			p.mu.RLock()
			if p.closed {
				p.mu.RUnlock()
				return
			}
			userCB := p.userCB
			be := p.backend
			p.mu.RUnlock()

			if be != nil {
				p.posSig.Set(be.Position())
			}
			p.stateSig.Set(media.StateEnded)
			userCB.EmitEnded()
		},
		OnError: func(err error) {
			if err == nil {
				return
			}
			p.inCallback.Add(1)
			defer p.inCallback.Add(-1)

			p.mu.Lock()
			if p.closed {
				p.mu.Unlock()
				return
			}
			p.lastErr = err
			p.errSeq++
			seq := p.errSeq
			userCB := p.userCB
			p.mu.Unlock()

			p.errSig.Set(playerErrBox{seq: seq, err: err})
			p.stateSig.Set(media.StateError)
			userCB.EmitError(err)
		},
		OnFrame: func() {
			p.notifyFrame()
		},
	}
}

func (p *Player) notifyFrame() {
	p.mu.RLock()
	if p.closed {
		p.mu.RUnlock()
		return
	}
	be := p.backend
	userCB := p.userCB
	var listeners []func()
	if len(p.frameListeners) > 0 {
		listeners = make([]func(), 0, len(p.frameListeners))
		for _, fn := range p.frameListeners {
			listeners = append(listeners, fn)
		}
	}
	p.mu.RUnlock()

	for _, fn := range listeners {
		fn()
	}
	if be != nil {
		p.posSig.Set(be.Position())
	}
	userCB.EmitFrame()
}

func (p *Player) addFrameListener(onFrame, onReset func()) func() {
	if p == nil {
		return func() {}
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return func() {}
	}
	p.nextListenerID++
	id := p.nextListenerID
	if onFrame != nil {
		if p.frameListeners == nil {
			p.frameListeners = make(map[uint64]func(), 2)
		}
		p.frameListeners[id] = onFrame
	}
	if onReset != nil {
		if p.resetListeners == nil {
			p.resetListeners = make(map[uint64]func(), 2)
		}
		p.resetListeners[id] = onReset
	}
	p.mu.Unlock()

	return func() {
		p.mu.Lock()
		delete(p.frameListeners, id)
		delete(p.resetListeners, id)
		p.mu.Unlock()
	}
}

func (p *Player) copyResetListenersLocked() []func() {
	if len(p.resetListeners) == 0 {
		return nil
	}
	fns := make([]func(), 0, len(p.resetListeners))
	for _, fn := range p.resetListeners {
		fns = append(fns, fn)
	}
	return fns
}

func (p *Player) nextFrame() (gpu.ExternalTextureDesc, bool) {
	be := p.liveBackend()
	if be == nil {
		return gpu.ExternalTextureDesc{}, false
	}
	return be.NextFrame()
}

func (p *Player) liveBackend() engine.Backend {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.closed {
		return nil
	}
	return p.backend
}

// Open loads source (file path or URL) into p.
func (p *Player) Open(source string) error {
	return p.OpenSource(media.ParseSource(source))
}

// OpenSource loads src into p, releasing any previously presented GPU texture
// handle on mounted Video views before opening the new source.
func (p *Player) OpenSource(src media.Source) error {
	if p == nil {
		return media.ErrClosed
	}
	p.mu.Lock()
	if p.closed || p.backend == nil {
		p.mu.Unlock()
		return media.ErrClosed
	}
	be := p.backend
	p.src = src
	p.lastErr = nil
	p.errSeq++
	seq := p.errSeq
	resetFns := p.copyResetListenersLocked()
	p.mu.Unlock()

	for _, fn := range resetFns {
		fn()
	}
	p.errSig.Set(playerErrBox{seq: seq, err: nil})

	err := be.Open(src)
	if err != nil {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return media.ErrClosed
		}
		p.lastErr = err
		p.errSeq++
		seq = p.errSeq
		p.mu.Unlock()
		p.errSig.Set(playerErrBox{seq: seq, err: err})
		p.stateSig.Set(media.StateError)
		return err
	}

	p.mu.RLock()
	closed := p.closed
	p.mu.RUnlock()
	if closed {
		return media.ErrClosed
	}
	p.stateSig.Set(be.State())
	p.metaSig.Set(be.Metadata())
	p.durSig.Set(be.Duration())
	p.posSig.Set(be.Position())
	return nil
}

// Play starts or resumes playback.
func (p *Player) Play() error {
	be := p.liveBackend()
	if be == nil {
		return media.ErrClosed
	}
	if err := be.Play(); err != nil {
		return err
	}
	if !p.Closed() {
		p.stateSig.Set(be.State())
	}
	return nil
}

// Pause pauses playback.
func (p *Player) Pause() error {
	be := p.liveBackend()
	if be == nil {
		return media.ErrClosed
	}
	if err := be.Pause(); err != nil {
		return err
	}
	if !p.Closed() {
		p.stateSig.Set(be.State())
	}
	return nil
}

// TogglePlay pauses playback if currently playing, or starts playback otherwise.
func (p *Player) TogglePlay() error {
	if p.Playing() {
		return p.Pause()
	}
	return p.Play()
}

// Seek jumps playback to pos (clamped to [0, Duration]).
func (p *Player) Seek(pos time.Duration) error {
	be := p.liveBackend()
	if be == nil {
		return media.ErrClosed
	}
	if pos < 0 {
		pos = 0
	}
	if err := be.Seek(pos); err != nil {
		return err
	}
	if !p.Closed() {
		p.posSig.Set(be.Position())
		p.stateSig.Set(be.State())
	}
	return nil
}

// Position returns the current playback position without subscribing any UI scope.
func (p *Player) Position() time.Duration {
	be := p.liveBackend()
	if be == nil {
		return 0
	}
	return be.Position()
}

// Duration returns the total media duration, or 0 if unknown/live.
func (p *Player) Duration() time.Duration {
	be := p.liveBackend()
	if be == nil {
		return 0
	}
	d := be.Duration()
	if d <= 0 {
		d = be.Metadata().Duration
	}
	return d
}

// Metadata returns the decoded media metadata for the active source.
func (p *Player) Metadata() media.Metadata {
	be := p.liveBackend()
	if be == nil {
		return media.Metadata{}
	}
	return be.Metadata()
}

// State returns the current playback lifecycle state.
func (p *Player) State() media.State {
	be := p.liveBackend()
	if be == nil {
		return media.StateIdle
	}
	return be.State()
}

// Ready reports whether media has loaded and is ready for display/control.
func (p *Player) Ready() bool {
	return p.State().IsReady()
}

// Playing reports whether media is actively playing.
func (p *Player) Playing() bool {
	return p.State() == media.StatePlaying
}

// IsPlaying is an alias for Playing for ergonomic compatibility.
func (p *Player) IsPlaying() bool {
	return p.Playing()
}

// Volume returns the current audio gain in [0, 1].
func (p *Player) Volume() float64 {
	be := p.liveBackend()
	if be == nil {
		return 0
	}
	return be.Volume()
}

// SetVolume sets the audio gain in [0, 1].
func (p *Player) SetVolume(v float64) error {
	be := p.liveBackend()
	if be == nil {
		return media.ErrClosed
	}
	v = media.ClampVolume(v)
	if err := be.SetVolume(v); err != nil {
		return err
	}
	p.volSig.Set(be.Volume())
	return nil
}

// Muted reports whether audio output is muted.
func (p *Player) Muted() bool {
	be := p.liveBackend()
	if be == nil {
		return false
	}
	return be.Muted()
}

// SetMuted mutes or unmutes audio output.
func (p *Player) SetMuted(muted bool) error {
	be := p.liveBackend()
	if be == nil {
		return media.ErrClosed
	}
	if err := be.SetMuted(muted); err != nil {
		return err
	}
	p.mutedSig.Set(be.Muted())
	return nil
}

// Loop reports whether playback restarts from the beginning on end-of-stream.
func (p *Player) Loop() bool {
	be := p.liveBackend()
	if be == nil {
		return false
	}
	return be.Loop()
}

// SetLoop enables or disables end-of-stream looping.
func (p *Player) SetLoop(loop bool) error {
	be := p.liveBackend()
	if be == nil {
		return media.ErrClosed
	}
	if err := be.SetLoop(loop); err != nil {
		return err
	}
	p.loopSig.Set(be.Loop())
	return nil
}

// Rate returns the current playback speed multiplier.
func (p *Player) Rate() float64 {
	be := p.liveBackend()
	if be == nil {
		return 1.0
	}
	return be.Rate()
}

// SetRate sets the playback speed multiplier (clamped to [media.MinRate, media.MaxRate]).
func (p *Player) SetRate(rate float64) error {
	be := p.liveBackend()
	if be == nil {
		return media.ErrClosed
	}
	rate = media.ClampRate(rate)
	if err := be.SetRate(rate); err != nil {
		return err
	}
	p.rateSig.Set(be.Rate())
	return nil
}

// Size returns the display dimensions (width, height) after applying stream rotation.
func (p *Player) Size() (width, height int) {
	return p.Metadata().DisplaySize()
}

// Stats returns live decoder and frame presentation telemetry.
func (p *Player) Stats() media.Stats {
	be := p.liveBackend()
	if be == nil {
		return media.Stats{}
	}
	return be.Stats()
}

// Err returns the most recent playback or open error, if any.
func (p *Player) Err() error {
	if p == nil {
		return media.ErrClosed
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.lastErr
}

// Source returns the most recently opened media.Source.
func (p *Player) Source() media.Source {
	if p == nil {
		return media.Source{}
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.src
}

// Closed reports whether Close has been called.
func (p *Player) Closed() bool {
	if p == nil {
		return true
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.closed
}

// Close stops playback, notifies mounted Video views to release active GPU
// texture handles immediately, and closes the underlying engine.Backend.
// Close is idempotent and implements io.Closer for ui.Use disposal.
func (p *Player) Close() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	be := p.backend
	p.backend = nil
	p.frameListeners = nil
	resetFns := p.copyResetListenersLocked()
	p.resetListeners = nil
	p.mu.Unlock()

	// Detach mounted GPU textures before closing the backend so any in-flight
	// frame OnRelease closures run while the backend can safely release resources.
	for _, fn := range resetFns {
		fn()
	}
	p.stateSig.Set(media.StateIdle)
	if be != nil {
		return be.Close()
	}
	return nil
}

// WatchState returns the playback state and subscribes c's active UI scope.
func (p *Player) WatchState(c *ui.Ctx) media.State {
	if p == nil {
		return media.StateIdle
	}
	return p.stateSig.Get(c)
}

// WatchPosition returns the playback position and subscribes c's active UI scope.
func (p *Player) WatchPosition(c *ui.Ctx) time.Duration {
	if p == nil {
		return 0
	}
	return p.posSig.Get(c)
}

// WatchDuration returns the media duration and subscribes c's active UI scope.
func (p *Player) WatchDuration(c *ui.Ctx) time.Duration {
	if p == nil {
		return 0
	}
	return p.durSig.Get(c)
}

// WatchMetadata returns stream metadata and subscribes c's active UI scope.
func (p *Player) WatchMetadata(c *ui.Ctx) media.Metadata {
	if p == nil {
		return media.Metadata{}
	}
	return p.metaSig.Get(c)
}

// WatchErr returns the latest error and subscribes c's active UI scope.
func (p *Player) WatchErr(c *ui.Ctx) error {
	if p == nil {
		return media.ErrClosed
	}
	return p.errSig.Get(c).err
}

// WatchReady reports readiness and subscribes c's active UI scope.
func (p *Player) WatchReady(c *ui.Ctx) bool {
	return p.WatchState(c).IsReady()
}

// WatchPlaying reports whether playback is active and subscribes c's active UI scope.
func (p *Player) WatchPlaying(c *ui.Ctx) bool {
	return p.WatchState(c) == media.StatePlaying
}

// WatchVolume returns audio volume and subscribes c's active UI scope.
func (p *Player) WatchVolume(c *ui.Ctx) float64 {
	if p == nil {
		return 0
	}
	return p.volSig.Get(c)
}

// WatchMuted returns mute state and subscribes c's active UI scope.
func (p *Player) WatchMuted(c *ui.Ctx) bool {
	if p == nil {
		return false
	}
	return p.mutedSig.Get(c)
}

// WatchLoop returns loop state and subscribes c's active UI scope.
func (p *Player) WatchLoop(c *ui.Ctx) bool {
	if p == nil {
		return false
	}
	return p.loopSig.Get(c)
}

// WatchRate returns playback rate and subscribes c's active UI scope.
func (p *Player) WatchRate(c *ui.Ctx) float64 {
	if p == nil {
		return 1.0
	}
	return p.rateSig.Get(c)
}
