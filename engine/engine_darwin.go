//go:build darwin && !ios

package engine

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ebitengine/purego/objc"

	"ekesti.dev/etch/gfx/gpu"

	"ekesti.dev/etch-video/media"
)

// Compile-time interface assertion.
var _ Backend = (*darwinBackend)(nil)

// darwinGlobalActiveBuffers tracks total retained CVPixelBufferRefs across all
// darwinBackend instances for end-to-end leak verification in tests.
var darwinGlobalActiveBuffers atomic.Int64

func init() {
	registerPlatform(probeDarwin, newDarwinBackend)
}

func probeDarwin() ProbeResult {
	if err := ensureDarwinVideoLoaded(); err != nil {
		return ProbeResult{
			Available:  false,
			Backend:    "avfoundation",
			HandleKind: gpu.ExternalHandleNone,
			Details:    err.Error(),
		}
	}
	return ProbeResult{
		Available:      true,
		Backend:        "avfoundation",
		ZeroCopy:       true,
		HandleKind:     gpu.ExternalHandleIOSurface,
		PixelFormats:   []gpu.TextureFormat{gpu.TexFormatNV12, gpu.TexFormatBGRA8Premul, gpu.TexFormatRGBA8Premul},
		HardwareDecode: true,
		Details:        "AVFoundation + VideoToolbox IOSurface NV12 zero-copy",
	}
}

type darwinBackend struct {
	mu     sync.Mutex
	pullMu sync.Mutex // serializes AVPlayerItemVideoOutput pulls so NextFrame and pump never duplicate a frame

	opts media.Options
	cb   media.Callbacks

	// Active Objective-C handles (guarded by mu).
	gen         uint64
	player      darwinID
	item        darwinID
	videoOutput darwinID
	observer    darwinID
	observing   bool

	// Playback state.
	src           media.Source
	meta          media.Metadata
	state         media.State
	duration      time.Duration
	pos           time.Duration
	volume        float64
	muted         bool
	loop          bool
	rate          float64
	lastErr       error
	closed        bool
	seekSeq       uint64
	seekInFlight  bool
	seekTarget    time.Duration
	seekStartedAt time.Time
	playStartedAt time.Time

	// Frame delivery state.
	needRefresh     bool
	refreshDeadline time.Time
	lastFramePTS    time.Duration
	hasLastFramePTS bool
	pending         *gpu.ExternalTextureDesc
	lastPixFmt      gpu.TextureFormat

	// Telemetry.
	presented     atomic.Uint64
	dropped       atomic.Uint64
	activeBuffers atomic.Int64
	fpsWindow     []time.Time

	// Background frame pump.
	wakeCh   chan struct{}
	stopCh   chan struct{}
	pumpDone chan struct{}

	// Dedicated async FIFO callback dispatcher so re-entrant calls to Close()
	// or Open(next) from OnEnded/OnError/OnReady/OnFrame never deadlock.
	cbMu          sync.Mutex
	cbCond        *sync.Cond
	cbQueue       []func()
	cbFrameQueued bool
	cbClosed      bool
}

func newDarwinBackend(opts media.Options, cb media.Callbacks) (Backend, error) {
	if err := ensureDarwinObserverClass(); err != nil {
		return nil, err
	}
	norm := opts.Normalize()
	b := &darwinBackend{
		opts:       norm,
		cb:         cb,
		state:      media.StateIdle,
		volume:     norm.Volume,
		muted:      norm.Muted,
		loop:       norm.Loop,
		rate:       norm.Rate,
		lastPixFmt: gpu.TexFormatNV12,
		wakeCh:     make(chan struct{}, 1),
		stopCh:     make(chan struct{}),
		pumpDone:   make(chan struct{}),
	}
	b.cbCond = sync.NewCond(&b.cbMu)
	go b.cbDispatchLoop()
	go b.framePumpLoop()
	return b, nil
}

func (b *darwinBackend) cbDispatchLoop() {
	for {
		b.cbMu.Lock()
		for len(b.cbQueue) == 0 && !b.cbClosed {
			b.cbCond.Wait()
		}
		if b.cbClosed {
			b.cbQueue = nil
			b.cbFrameQueued = false
			b.cbMu.Unlock()
			return
		}
		fn := b.cbQueue[0]
		b.cbQueue[0] = nil
		b.cbQueue = b.cbQueue[1:]
		if len(b.cbQueue) == 0 {
			b.cbQueue = b.cbQueue[:0]
		}
		b.cbMu.Unlock()

		fn()
	}
}

func (b *darwinBackend) enqueueCB(fn func()) {
	if fn == nil {
		return
	}
	b.cbMu.Lock()
	if b.cbClosed {
		b.cbMu.Unlock()
		return
	}
	b.cbQueue = append(b.cbQueue, fn)
	b.cbCond.Signal()
	b.cbMu.Unlock()
}

func (b *darwinBackend) emitReady(meta media.Metadata) {
	cb := b.cb
	if cb.OnReady == nil {
		return
	}
	b.enqueueCB(func() { cb.EmitReady(meta) })
}

func (b *darwinBackend) emitState(st media.State) {
	cb := b.cb
	if cb.OnState == nil {
		return
	}
	b.enqueueCB(func() { cb.EmitState(st) })
}

func (b *darwinBackend) emitEnded() {
	cb := b.cb
	if cb.OnEnded == nil {
		return
	}
	b.enqueueCB(func() { cb.EmitEnded() })
}

func (b *darwinBackend) emitError(err error) {
	cb := b.cb
	if cb.OnError == nil || err == nil {
		return
	}
	b.enqueueCB(func() { cb.EmitError(err) })
}

func (b *darwinBackend) emitFrame() {
	cb := b.cb
	if cb.OnFrame == nil {
		return
	}
	b.cbMu.Lock()
	if b.cbClosed || b.cbFrameQueued {
		b.cbMu.Unlock()
		return
	}
	b.cbFrameQueued = true
	b.cbQueue = append(b.cbQueue, func() {
		b.cbMu.Lock()
		b.cbFrameQueued = false
		closed := b.cbClosed
		b.cbMu.Unlock()
		if !closed {
			cb.EmitFrame()
		}
	})
	b.cbCond.Signal()
	b.cbMu.Unlock()
}

func (b *darwinBackend) stopCallbacks() {
	b.cbMu.Lock()
	b.cbClosed = true
	b.cbQueue = nil
	b.cbFrameQueued = false
	b.cbCond.Broadcast()
	b.cbMu.Unlock()
}

// ActivePixelBuffers returns the count of CVPixelBufferRefs currently retained
// by frames handed out or queued by b (used by leak tests).
func (b *darwinBackend) ActivePixelBuffers() int64 {
	return b.activeBuffers.Load()
}

// LastFramePTS returns the presentation timestamp of the most recently pulled
// video frame and whether any frame has been pulled yet.
func (b *darwinBackend) LastFramePTS() (time.Duration, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lastFramePTS, b.hasLastFramePTS
}

func (b *darwinBackend) wakePump() {
	select {
	case b.wakeCh <- struct{}{}:
	default:
	}
}

func (b *darwinBackend) Open(src media.Source) error {
	if err := src.Validate(); err != nil {
		return err
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return media.ErrClosed
	}
	b.mu.Unlock()

	// Validate local files up front so missing paths fail immediately and clearly.
	var (
		absPath string
		isLocal bool
	)
	if p := strings.TrimSpace(src.Path); p != "" {
		abs, err := filepath.Abs(p)
		if err != nil {
			oerr := &media.Error{Op: "open", Source: p, Err: fmt.Errorf("%w: %v", media.ErrInvalidSource, err)}
			b.failOpen(src, oerr)
			return oerr
		}
		info, err := os.Stat(abs)
		if err != nil {
			oerr := &media.Error{Op: "open", Source: p, Err: err}
			b.failOpen(src, oerr)
			return oerr
		}
		if info.IsDir() {
			oerr := &media.Error{Op: "open", Source: p, Err: fmt.Errorf("%w: path is a directory", media.ErrInvalidSource)}
			b.failOpen(src, oerr)
			return oerr
		}
		absPath = abs
		isLocal = true
	}

	// Build AVURLAsset, AVPlayerItem, AVPlayerItemVideoOutput, and AVPlayer.
	var (
		player      darwinID
		item        darwinID
		videoOutput darwinID
		observer    darwinID
		buildErr    error
	)
	darwinWithPool(func() {
		var nsURL darwinID
		if isLocal {
			nsURL = darwinSend(darwinClass("NSURL"), "fileURLWithPath:", uintptr(darwinNSString(absPath)))
		} else {
			nsURL = darwinSend(darwinClass("NSURL"), "URLWithString:", uintptr(darwinNSString(strings.TrimSpace(src.URL))))
		}
		if nsURL == 0 {
			buildErr = &media.Error{Op: "open", Source: src.String(), Err: media.ErrInvalidSource}
			return
		}

		var assetOpts darwinID
		if !isLocal && len(src.Headers) > 0 && darwinAVURLAssetHTTPHeaderFieldsKey != 0 {
			hdrs := darwinSend(darwinClass("NSMutableDictionary"), "dictionary")
			for k, v := range src.Headers {
				darwinSend(hdrs, "setObject:forKey:", uintptr(darwinNSString(v)), uintptr(darwinNSString(k)))
			}
			assetOpts = darwinSend(darwinClass("NSMutableDictionary"), "dictionary")
			darwinSend(assetOpts, "setObject:forKey:", uintptr(hdrs), darwinAVURLAssetHTTPHeaderFieldsKey)
		}

		asset := darwinSend(darwinClass("AVURLAsset"), "URLAssetWithURL:options:", uintptr(nsURL), uintptr(assetOpts))
		if asset == 0 {
			buildErr = &media.Error{Op: "open", Source: src.String(), Err: media.ErrDecode}
			return
		}

		item = darwinSend(darwinSend(darwinClass("AVPlayerItem"), "alloc"), "initWithAsset:", uintptr(asset))
		if item == 0 {
			buildErr = &media.Error{Op: "open", Source: src.String(), Err: media.ErrDecode}
			return
		}

		// Configure VideoToolbox -> IOSurface NV12 zero-copy output attributes.
		attrs := darwinSend(darwinClass("NSMutableDictionary"), "dictionary")
		darwinSend(attrs, "setObject:forKey:", uintptr(darwinNSNumberUint32(darwinPixFmt420v)), darwinKeyCVPixelFormatType)
		emptyDict := darwinSend(darwinClass("NSDictionary"), "dictionary")
		darwinSend(attrs, "setObject:forKey:", uintptr(emptyDict), darwinKeyCVIOSurfaceProperties)
		darwinSend(attrs, "setObject:forKey:", uintptr(darwinNSBool(true)), darwinKeyCVMetalCompatibility)

		videoOutput = darwinSend(darwinSend(darwinClass("AVPlayerItemVideoOutput"), "alloc"),
			"initWithPixelBufferAttributes:", uintptr(attrs))
		if videoOutput == 0 {
			darwinRelease(item)
			item = 0
			buildErr = &media.Error{Op: "open", Source: src.String(), Err: media.ErrDecode}
			return
		}
		if darwinRespondsTo(videoOutput, "setSuppressesPlayerRendering:") {
			darwinSend(videoOutput, "setSuppressesPlayerRendering:", 1)
		}
		darwinSend(item, "addOutput:", uintptr(videoOutput))

		player = darwinSend(darwinSend(darwinClass("AVPlayer"), "alloc"), "initWithPlayerItem:", uintptr(item))
		if player == 0 {
			darwinSend(item, "removeOutput:", uintptr(videoOutput))
			darwinRelease(videoOutput)
			darwinRelease(item)
			videoOutput, item = 0, 0
			buildErr = &media.Error{Op: "open", Source: src.String(), Err: media.ErrDecode}
			return
		}
		darwinSend(player, "setActionAtItemEnd:", darwinAVPlayerActionAtItemEndPause)

		observer = darwinAlloc("EtchVideoObserver")
	})
	if buildErr != nil {
		b.failOpen(src, buildErr)
		return buildErr
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		darwinWithPool(func() {
			darwinSend(player, "pause")
			darwinSend(item, "removeOutput:", uintptr(videoOutput))
			darwinRelease(player)
			darwinRelease(videoOutput)
			darwinRelease(item)
			darwinRelease(observer)
		})
		return media.ErrClosed
	}

	// Tear down any previous media item cleanly.
	oldPending := b.detachItemLocked()

	b.gen++
	b.src = src
	b.meta = media.Metadata{}
	b.duration = 0
	b.pos = 0
	b.lastErr = nil
	b.seekInFlight = false
	b.needRefresh = false
	b.hasLastFramePTS = false
	b.lastFramePTS = 0
	b.state = media.StateLoading
	b.player = player
	b.item = item
	b.videoOutput = videoOutput
	b.observer = observer
	b.observing = true
	vol := float32(b.volume)
	muted := b.muted
	b.mu.Unlock()

	ReleaseDesc(oldPending)

	// Register observer before attaching KVO/notifications so the initial KVO
	// delivery can immediately look up b.
	darwinRegisterObserver(observer, b)

	darwinWithPool(func() {
		darwinMsgSetFloat32(player, darwinSelSetVolume, vol)
		darwinSend(player, "setMuted:", darwinBoolArg(muted))

		nc := darwinSend(darwinClass("NSNotificationCenter"), "defaultCenter")
		darwinSend(nc, "addObserver:selector:name:object:",
			uintptr(observer), uintptr(darwinSel("playerItemDidReachEnd:")),
			darwinAVNotifDidPlayToEndTime, uintptr(item))
		darwinSend(nc, "addObserver:selector:name:object:",
			uintptr(observer), uintptr(darwinSel("playerItemFailedToReachEnd:")),
			darwinAVNotifFailedToPlayToEndTime, uintptr(item))

		darwinSend(item, "addObserver:forKeyPath:options:context:",
			uintptr(observer), uintptr(darwinNSString("status")),
			darwinKVONew|darwinKVOInitial, 0)
	})

	// Emit Loading only if KVO Initial didn't already advance to Ready/Error.
	b.mu.Lock()
	curState := b.state
	b.mu.Unlock()
	if curState == media.StateLoading {
		b.emitState(media.StateLoading)
	}
	b.wakePump()
	return nil
}

func (b *darwinBackend) failOpen(src media.Source, err error) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	oldPending := b.detachItemLocked()
	b.gen++
	b.src = src
	b.lastErr = err
	b.state = media.StateError
	b.mu.Unlock()

	ReleaseDesc(oldPending)
	b.emitState(media.StateError)
	b.emitError(err)
}

// detachItemLocked releases the active AVPlayer/AVPlayerItem/AVPlayerItemVideoOutput
// and observer, returning any unconsumed pending frame for release outside mu.
func (b *darwinBackend) detachItemLocked() *gpu.ExternalTextureDesc {
	player := b.player
	item := b.item
	vo := b.videoOutput
	obs := b.observer
	observing := b.observing
	pending := b.pending

	b.player = 0
	b.item = 0
	b.videoOutput = 0
	b.observer = 0
	b.observing = false
	b.pending = nil
	b.needRefresh = false
	b.seekInFlight = false

	if obs != 0 {
		darwinUnregisterObserver(obs)
	}
	if player != 0 || item != 0 || vo != 0 || obs != 0 {
		darwinWithPool(func() {
			if obs != 0 {
				nc := darwinSend(darwinClass("NSNotificationCenter"), "defaultCenter")
				darwinSend(nc, "removeObserver:", uintptr(obs))
				if observing && item != 0 {
					darwinSend(item, "removeObserver:forKeyPath:", uintptr(obs), uintptr(darwinNSString("status")))
				}
			}
			if player != 0 {
				darwinSend(player, "pause")
				darwinSend(player, "replaceCurrentItemWithPlayerItem:", 0)
			}
			if item != 0 && vo != 0 {
				darwinSend(item, "removeOutput:", uintptr(vo))
			}
			darwinRelease(player)
			darwinRelease(vo)
			darwinRelease(item)
			// Autorelease observer so any unwinding notification finishes safely.
			darwinAutorelease(obs)
		})
	}
	return pending
}

func (b *darwinBackend) handleKVO(keyPath, object darwinID) {
	b.mu.Lock()
	if b.closed || b.item == 0 || object != b.item {
		b.mu.Unlock()
		return
	}
	gen := b.gen
	item := b.item
	darwinWithPool(func() {
		darwinRetain(item)
	})
	b.mu.Unlock()

	defer darwinWithPool(func() {
		darwinRelease(item)
	})

	var (
		kp     string
		status int
	)
	darwinWithPool(func() {
		kp = darwinGoString(keyPath)
		if kp == "status" {
			status = darwinSendInt(item, "status")
		}
	})
	if kp != "status" {
		return
	}
	b.processItemStatus(gen, item, status)
}

func (b *darwinBackend) processItemStatus(gen uint64, item darwinID, status int) {
	switch status {
	case darwinAVPlayerItemStatusReadyToPlay:
		var (
			meta media.Metadata
			dur  time.Duration
		)
		darwinWithPool(func() {
			meta, dur = darwinExtractMetadata(item)
		})

		b.mu.Lock()
		if b.closed || b.gen != gen || b.item != item || b.state != media.StateLoading {
			b.mu.Unlock()
			return
		}
		if !meta.HasVideo && !meta.HasAudio {
			err := &media.Error{Op: "decode", Source: b.src.String(), Err: fmt.Errorf("%w: no playable video or audio tracks", media.ErrDecode)}
			b.lastErr = err
			b.state = media.StateError
			b.mu.Unlock()
			b.emitState(media.StateError)
			b.emitError(err)
			return
		}
		b.meta = meta
		b.duration = dur
		nextState := media.StateReady
		startPlay := b.opts.AutoPlay
		if startPlay {
			nextState = media.StatePlaying
			b.playStartedAt = time.Now()
		}
		b.state = nextState
		if meta.HasVideo {
			b.needRefresh = true
			b.refreshDeadline = time.Now().Add(2 * time.Second)
		}
		player := b.player
		rate := float32(b.rate)
		if startPlay && player != 0 {
			darwinWithPool(func() {
				darwinRetain(player)
			})
		} else {
			player = 0
		}
		b.mu.Unlock()

		if player != 0 {
			darwinWithPool(func() {
				darwinMsgSetFloat32(player, darwinSelSetRate, rate)
				darwinRelease(player)
			})
		}

		b.emitReady(meta)
		b.emitState(nextState)
		b.wakePump()

	case darwinAVPlayerItemStatusFailed:
		var desc string
		darwinWithPool(func() {
			nsErr := darwinSend(item, "error")
			desc = darwinNSErrorDesc(nsErr)
		})
		if desc == "" {
			desc = "failed to load media item"
		}
		b.mu.Lock()
		if b.closed || b.gen != gen || b.item != item || b.state == media.StateError {
			b.mu.Unlock()
			return
		}
		goErr := &media.Error{Op: "decode", Source: b.src.String(), Err: fmt.Errorf("%w: %s", media.ErrDecode, desc)}
		b.lastErr = goErr
		b.state = media.StateError
		b.mu.Unlock()

		b.emitState(media.StateError)
		b.emitError(goErr)
	}
}

func darwinExtractMetadata(item darwinID) (media.Metadata, time.Duration) {
	var meta media.Metadata
	durTime := darwinMsgCMTime(item, darwinSelDuration)
	dur, ok := durTime.duration()
	if !ok {
		dur = 0
	}
	meta.Duration = dur

	asset := darwinSend(item, "asset")
	if asset == 0 {
		return meta, dur
	}

	videoTracks := darwinSend(asset, "tracksWithMediaType:", darwinAVMediaTypeVideo)
	if videoTracks != 0 && darwinSendInt(videoTracks, "count") > 0 {
		meta.HasVideo = true
		trk := darwinSend(videoTracks, "objectAtIndex:", 0)
		if trk != 0 {
			sz := darwinMsgCGSize(trk, darwinSelNaturalSize)
			meta.Width = int(math.Round(math.Abs(sz.Width)))
			meta.Height = int(math.Round(math.Abs(sz.Height)))
			xf := darwinMsgTransform(trk, darwinSelPreferredTransform)
			meta.Rotation = darwinRotationFromTransform(xf)
			fps := darwinMsgGetFloat32(trk, darwinSelNominalFrameRate)
			if !math.IsNaN(float64(fps)) && !math.IsInf(float64(fps), 0) && fps > 0 {
				meta.FrameRate = float64(fps)
			}
			fmts := darwinSend(trk, "formatDescriptions")
			if fmts != 0 && darwinSendInt(fmts, "count") > 0 {
				desc := darwinSend(fmts, "objectAtIndex:", 0)
				if desc != 0 {
					cc := darwinCMFormatDescriptionGetSubType(uintptr(desc))
					meta.Codec = darwinCodecNameFromFourCC(cc)
				}
			}
		}
	}

	audioTracks := darwinSend(asset, "tracksWithMediaType:", darwinAVMediaTypeAudio)
	if audioTracks != 0 && darwinSendInt(audioTracks, "count") > 0 {
		meta.HasAudio = true
	}

	meta.ColorSpace = media.ColorSpaceBT709
	meta.Range = media.ColorRangeLimited
	return meta, dur
}

func (b *darwinBackend) handleDidPlayToEnd(notif darwinID) {
	var obj darwinID
	darwinWithPool(func() {
		obj = darwinSend(notif, "object")
	})

	b.mu.Lock()
	if b.closed || b.item == 0 || (obj != 0 && obj != b.item) {
		b.mu.Unlock()
		return
	}
	gen := b.gen
	item := b.item
	b.mu.Unlock()

	b.handleEndOfItem(gen, item)
}

func (b *darwinBackend) handleEndOfItem(gen uint64, item darwinID) {
	b.mu.Lock()
	if b.closed || b.gen != gen || b.item != item || b.state != media.StatePlaying || b.seekInFlight {
		b.mu.Unlock()
		return
	}
	loop := b.loop

	if loop {
		b.pos = 0
		b.seekSeq++
		seq := b.seekSeq
		b.seekInFlight = true
		b.seekTarget = 0
		b.seekStartedAt = time.Now()
		b.playStartedAt = time.Now()
		b.state = media.StatePlaying
		darwinWithPool(func() {
			darwinRetain(item)
		})
		b.mu.Unlock()

		defer darwinWithPool(func() {
			darwinRelease(item)
		})

		darwinWithPool(func() {
			blk := objc.NewBlock(func(_ objc.Block, finished bool) {
				b.mu.Lock()
				if b.closed || b.gen != gen || b.seekSeq != seq {
					b.mu.Unlock()
					return
				}
				b.seekInFlight = false
				p := b.player
				shouldPlay := b.state == media.StatePlaying
				r := float32(b.rate)
				b.playStartedAt = time.Now()
				if b.meta.HasVideo {
					b.needRefresh = true
					b.refreshDeadline = time.Now().Add(500 * time.Millisecond)
				}
				if p != 0 {
					darwinWithPool(func() {
						darwinRetain(p)
					})
				}
				b.mu.Unlock()

				if p != 0 {
					darwinWithPool(func() {
						if shouldPlay {
							darwinMsgSetFloat32(p, darwinSelSetRate, r)
						}
						darwinRelease(p)
					})
				}
				b.wakePump()
			})
			defer blk.Release()
			darwinMsgSeekToTime(item, darwinSelSeekToTime, darwinCMTimeZero, darwinCMTimeZero, darwinCMTimeZero, uintptr(blk))
		})
		return
	}

	if b.duration > 0 {
		b.pos = b.duration
	}
	b.state = media.StateEnded
	b.mu.Unlock()

	b.emitState(media.StateEnded)
	b.emitEnded()
}

func (b *darwinBackend) handleFailedToPlayToEnd(notif darwinID) {
	var (
		obj  darwinID
		desc string
	)
	darwinWithPool(func() {
		obj = darwinSend(notif, "object")
		info := darwinSend(notif, "userInfo")
		if info != 0 {
			nsErr := darwinSend(info, "objectForKey:", darwinAVKeyFailedToPlayToEndError)
			desc = darwinNSErrorDesc(nsErr)
		}
	})
	if desc == "" {
		desc = "failed to play to end"
	}

	b.mu.Lock()
	if b.closed || b.item == 0 || (obj != 0 && obj != b.item) {
		b.mu.Unlock()
		return
	}
	goErr := &media.Error{Op: "decode", Source: b.src.String(), Err: fmt.Errorf("%w: %s", media.ErrDecode, desc)}
	b.lastErr = goErr
	b.state = media.StateError
	b.mu.Unlock()

	b.emitState(media.StateError)
	b.emitError(goErr)
}

func (b *darwinBackend) Play() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return media.ErrClosed
	}
	if b.src.IsZero() {
		b.mu.Unlock()
		return media.ErrNoMedia
	}
	if !b.state.IsReady() {
		b.mu.Unlock()
		return media.ErrNotReady
	}
	wasEnded := b.state == media.StateEnded
	if wasEnded {
		b.pos = 0
	}
	b.state = media.StatePlaying
	b.playStartedAt = time.Now()
	if b.meta.HasVideo {
		b.needRefresh = true
		b.refreshDeadline = time.Now().Add(500 * time.Millisecond)
	}
	player := b.player
	item := b.item
	rate := float32(b.rate)
	darwinWithPool(func() {
		darwinRetain(player)
		darwinRetain(item)
	})
	b.mu.Unlock()

	if player != 0 {
		darwinWithPool(func() {
			if wasEnded && item != 0 {
				darwinMsgSeekToTime(item, darwinSelSeekToTime, darwinCMTimeZero, darwinCMTimeZero, darwinCMTimeZero, 0)
			}
			darwinMsgSetFloat32(player, darwinSelSetRate, rate)
			darwinRelease(player)
			darwinRelease(item)
		})
	} else if item != 0 {
		darwinWithPool(func() {
			darwinRelease(item)
		})
	}
	b.wakePump()
	b.emitState(media.StatePlaying)
	return nil
}

func (b *darwinBackend) Pause() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return media.ErrClosed
	}
	if b.src.IsZero() {
		b.mu.Unlock()
		return media.ErrNoMedia
	}
	if !b.state.IsReady() {
		b.mu.Unlock()
		return media.ErrNotReady
	}
	player := b.player
	b.state = media.StatePaused
	darwinWithPool(func() {
		darwinRetain(player)
	})
	b.mu.Unlock()

	if player != 0 {
		var curPos time.Duration
		var ok bool
		darwinWithPool(func() {
			darwinSend(player, "pause")
			curPos, ok = darwinMsgCMTime(player, darwinSelCurrentTime).duration()
			darwinRelease(player)
		})
		if ok {
			b.mu.Lock()
			if !b.closed && !b.seekInFlight {
				b.pos = curPos
			}
			b.mu.Unlock()
		}
	}
	b.wakePump()
	b.emitState(media.StatePaused)
	return nil
}

func (b *darwinBackend) Seek(pos time.Duration) error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return media.ErrClosed
	}
	if b.src.IsZero() {
		b.mu.Unlock()
		return media.ErrNoMedia
	}
	if !b.state.IsReady() {
		b.mu.Unlock()
		return media.ErrNotReady
	}
	if pos < 0 {
		pos = 0
	}
	if b.duration > 0 && pos > b.duration {
		pos = b.duration
	}
	b.pos = pos
	b.seekSeq++
	seq := b.seekSeq
	gen := b.gen
	b.seekInFlight = true
	b.seekTarget = pos
	b.seekStartedAt = time.Now()
	stateChanged := false
	if b.state == media.StateEnded {
		b.state = media.StatePaused
		stateChanged = true
	}
	item := b.item
	darwinWithPool(func() {
		darwinRetain(item)
	})
	b.mu.Unlock()

	targetCM := darwinCMTimeFromDuration(pos)
	if item != 0 {
		darwinWithPool(func() {
			blk := objc.NewBlock(func(_ objc.Block, finished bool) {
				b.mu.Lock()
				if b.closed || b.gen != gen || b.seekSeq != seq {
					b.mu.Unlock()
					return
				}
				b.seekInFlight = false
				if b.meta.HasVideo {
					b.needRefresh = true
					b.refreshDeadline = time.Now().Add(1 * time.Second)
				}
				b.mu.Unlock()
				b.wakePump()
			})
			defer blk.Release()
			darwinMsgSeekToTime(item, darwinSelSeekToTime, targetCM, darwinCMTimeZero, darwinCMTimeZero, uintptr(blk))
			darwinRelease(item)
		})
	}

	b.wakePump()
	if stateChanged {
		b.emitState(media.StatePaused)
	}
	return nil
}

func (b *darwinBackend) Position() time.Duration {
	b.mu.Lock()
	if b.closed || b.player == 0 {
		pos := b.pos
		b.mu.Unlock()
		return pos
	}
	if b.seekInFlight {
		target := b.seekTarget
		b.mu.Unlock()
		return target
	}
	if b.state == media.StateEnded && b.duration > 0 {
		dur := b.duration
		b.mu.Unlock()
		return dur
	}
	player := b.player
	fallback := b.pos
	dur := b.duration
	darwinWithPool(func() {
		darwinRetain(player)
	})
	b.mu.Unlock()

	var cur time.Duration
	var ok bool
	darwinWithPool(func() {
		cur, ok = darwinMsgCMTime(player, darwinSelCurrentTime).duration()
		darwinRelease(player)
	})
	if !ok {
		return fallback
	}
	if dur > 0 && cur > dur {
		cur = dur
	}
	b.mu.Lock()
	if !b.closed && !b.seekInFlight && b.player == player {
		b.pos = cur
	}
	b.mu.Unlock()
	return cur
}

func (b *darwinBackend) Duration() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.duration
}

func (b *darwinBackend) Metadata() media.Metadata {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.meta
}

func (b *darwinBackend) State() media.State {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

func (b *darwinBackend) Volume() float64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.volume
}

func (b *darwinBackend) SetVolume(v float64) error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return media.ErrClosed
	}
	v = media.ClampVolume(v)
	b.volume = v
	player := b.player
	darwinWithPool(func() {
		darwinRetain(player)
	})
	b.mu.Unlock()

	if player != 0 {
		darwinWithPool(func() {
			darwinMsgSetFloat32(player, darwinSelSetVolume, float32(v))
			darwinRelease(player)
		})
	}
	return nil
}

func (b *darwinBackend) Muted() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.muted
}

func (b *darwinBackend) SetMuted(muted bool) error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return media.ErrClosed
	}
	b.muted = muted
	player := b.player
	darwinWithPool(func() {
		darwinRetain(player)
	})
	b.mu.Unlock()

	if player != 0 {
		darwinWithPool(func() {
			darwinSend(player, "setMuted:", darwinBoolArg(muted))
			darwinRelease(player)
		})
	}
	return nil
}

func (b *darwinBackend) Loop() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.loop
}

func (b *darwinBackend) SetLoop(loop bool) error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return media.ErrClosed
	}
	b.loop = loop
	b.mu.Unlock()
	return nil
}

func (b *darwinBackend) Rate() float64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.rate
}

func (b *darwinBackend) SetRate(rate float64) error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return media.ErrClosed
	}
	rate = media.ClampRate(rate)
	b.rate = rate
	player := b.player
	playing := b.state == media.StatePlaying
	if playing && player != 0 {
		darwinWithPool(func() {
			darwinRetain(player)
		})
	} else {
		player = 0
	}
	b.mu.Unlock()

	if player != 0 {
		darwinWithPool(func() {
			darwinMsgSetFloat32(player, darwinSelSetRate, float32(rate))
			darwinRelease(player)
		})
	}
	return nil
}

func (b *darwinBackend) Stats() media.Stats {
	b.mu.Lock()
	pixFmt := b.lastPixFmt.String()
	fps := b.computeFPSLocked(time.Now())
	b.mu.Unlock()

	return media.Stats{
		Backend:         "avfoundation",
		ZeroCopy:        true,
		HandleKind:      gpu.ExternalHandleIOSurface.String(),
		PixelFormat:     pixFmt,
		FramesPresented: b.presented.Load(),
		FramesDropped:   b.dropped.Load(),
		CurrentFPS:      fps,
	}
}

func (b *darwinBackend) computeFPSLocked(now time.Time) float64 {
	cutoff := now.Add(-time.Second)
	n := 0
	for _, ts := range b.fpsWindow {
		if ts.After(cutoff) {
			b.fpsWindow[n] = ts
			n++
		}
	}
	b.fpsWindow = b.fpsWindow[:n]
	return float64(n)
}

func (b *darwinBackend) NextFrame() (gpu.ExternalTextureDesc, bool) {
	b.pullMu.Lock()
	defer b.pullMu.Unlock()

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return gpu.ExternalTextureDesc{}, false
	}
	if b.pending != nil {
		desc := *b.pending
		b.pending = nil
		b.mu.Unlock()
		return desc, true
	}
	b.mu.Unlock()

	// Pull synchronously if a frame is already ready in AVPlayerItemVideoOutput.
	desc, ok := b.pullFrameLocked(false)
	return desc, ok
}

func (b *darwinBackend) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	b.gen++
	close(b.stopCh)
	b.mu.Unlock()

	// Stop dispatching any queued callbacks without waiting on an in-flight
	// callback (so Close() invoked from inside a callback never deadlocks).
	b.stopCallbacks()

	// Wait for the frame pump goroutine to exit before releasing ObjC handles.
	<-b.pumpDone

	b.mu.Lock()
	pending := b.detachItemLocked()
	b.state = media.StateIdle
	b.mu.Unlock()

	ReleaseDesc(pending)
	return nil
}

// framePumpLoop drives frame extraction at ~120Hz while loading, playing, or
// awaiting a paused refresh frame, sleeping idly otherwise. Polling item status
// and end-of-item here also guarantees full functionality in headless CLI/test
// processes where macOS's main NSRunLoop is not pumping KVO/NSNotificationCenter.
func (b *darwinBackend) framePumpLoop() {
	defer close(b.pumpDone)

	const tickInterval = 8 * time.Millisecond
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()
	tickerActive := false
	ticker.Stop()

	for {
		b.mu.Lock()
		if b.closed {
			b.mu.Unlock()
			return
		}
		state := b.state
		item := b.item
		player := b.player
		gen := b.gen
		dur := b.duration
		seekInFlight := b.seekInFlight
		seekTarget := b.seekTarget
		seekStartedAt := b.seekStartedAt
		playStartedAt := b.playStartedAt
		hasVideo := b.meta.HasVideo
		needRefresh := b.needRefresh
		if needRefresh && !seekInFlight && !b.refreshDeadline.IsZero() && time.Now().After(b.refreshDeadline) {
			b.needRefresh = false
			needRefresh = false
		}
		loadingActive := state == media.StateLoading && item != 0
		frameActive := b.videoOutput != 0 && hasVideo && (state == media.StatePlaying || (needRefresh && !seekInFlight))
		active := loadingActive || frameActive || seekInFlight
		if loadingActive || (state == media.StatePlaying && player != 0) || seekInFlight {
			darwinWithPool(func() {
				if item != 0 {
					darwinRetain(item)
				}
				if player != 0 {
					darwinRetain(player)
				}
			})
		} else {
			item, player = 0, 0
		}
		b.mu.Unlock()

		if loadingActive && item != 0 {
			var status int
			darwinWithPool(func() {
				status = darwinSendInt(item, "status")
			})
			if status == darwinAVPlayerItemStatusReadyToPlay || status == darwinAVPlayerItemStatusFailed {
				b.processItemStatus(gen, item, status)
			}
		}

		// Headless fallback if a seek completion block hasn't fired yet after target settled.
		if seekInFlight && player != 0 && time.Since(seekStartedAt) > 150*time.Millisecond {
			var cur time.Duration
			var ok bool
			darwinWithPool(func() {
				cur, ok = darwinMsgCMTime(player, darwinSelCurrentTime).duration()
			})
			if ok && (cur-seekTarget).Abs() < 60*time.Millisecond {
				b.mu.Lock()
				if !b.closed && b.gen == gen && b.seekInFlight && b.seekStartedAt.Equal(seekStartedAt) {
					b.seekInFlight = false
					if b.meta.HasVideo {
						b.needRefresh = true
						b.refreshDeadline = time.Now().Add(1 * time.Second)
					}
					if b.state == media.StatePlaying {
						r := float32(b.rate)
						b.playStartedAt = time.Now()
						b.mu.Unlock()
						darwinWithPool(func() {
							darwinMsgSetFloat32(player, darwinSelSetRate, r)
						})
					} else {
						b.mu.Unlock()
					}
				} else {
					b.mu.Unlock()
				}
			}
		}

		// Headless fallback for end-of-item detection when main NSRunLoop isn't running.
		if state == media.StatePlaying && !seekInFlight && player != 0 && item != 0 && dur > 0 && time.Since(playStartedAt) > 60*time.Millisecond {
			var (
				curRate float32
				curPos  time.Duration
				posOK   bool
			)
			darwinWithPool(func() {
				curRate = darwinMsgGetFloat32(player, darwinSelRate)
				curPos, posOK = darwinMsgCMTime(player, darwinSelCurrentTime).duration()
			})
			if curRate == 0 && posOK && curPos >= dur-60*time.Millisecond {
				b.handleEndOfItem(gen, item)
			}
		}

		if item != 0 || player != 0 {
			darwinWithPool(func() {
				darwinRelease(item)
				darwinRelease(player)
			})
		}

		if active && !tickerActive {
			ticker.Reset(tickInterval)
			tickerActive = true
		} else if !active && tickerActive {
			ticker.Stop()
			tickerActive = false
		}

		if frameActive {
			b.pumpOneFrame()
		}

		if tickerActive {
			select {
			case <-b.stopCh:
				return
			case <-b.wakeCh:
			case <-ticker.C:
			}
		} else {
			select {
			case <-b.stopCh:
				return
			case <-b.wakeCh:
			}
		}
	}
}

func (b *darwinBackend) pumpOneFrame() {
	b.pullMu.Lock()
	desc, ok := b.pullFrameLocked(true)
	if !ok {
		b.pullMu.Unlock()
		return
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		b.pullMu.Unlock()
		ReleaseDesc(&desc)
		return
	}
	old := b.pending
	if old != nil {
		b.dropped.Add(1)
	}
	dcopy := desc
	b.pending = &dcopy
	b.mu.Unlock()
	b.pullMu.Unlock()

	if old != nil {
		ReleaseDesc(old)
	}
	b.emitFrame()
}

// pullFrameLocked queries AVPlayerItemVideoOutput for a new CVPixelBuffer and wraps
// its backing IOSurface in a zero-copy ExternalTextureDesc. Caller MUST hold b.pullMu.
func (b *darwinBackend) pullFrameLocked(allowPlaying bool) (gpu.ExternalTextureDesc, bool) {
	b.mu.Lock()
	if b.closed || b.videoOutput == 0 || b.player == 0 || !b.meta.HasVideo || !b.state.IsReady() || b.seekInFlight {
		b.mu.Unlock()
		return gpu.ExternalTextureDesc{}, false
	}
	vo := b.videoOutput
	player := b.player
	playing := b.state == media.StatePlaying
	needRefresh := b.needRefresh
	gen := b.gen
	// Retain vo and player across the unlocked ObjC call so concurrent Close/Open
	// cannot deallocate them mid-call.
	darwinWithPool(func() {
		darwinRetain(vo)
		darwinRetain(player)
	})
	b.mu.Unlock()

	defer darwinWithPool(func() {
		darwinRelease(vo)
		darwinRelease(player)
	})

	if !playing && !needRefresh {
		return gpu.ExternalTextureDesc{}, false
	}

	var (
		pb       uintptr
		dispTime darwinCMTime
	)
	darwinWithPool(func() {
		if playing && allowPlaying {
			hostSec := darwinHostTimeSeconds()
			itemTime := darwinMsgItemTimeForHostTime(vo, darwinSelItemTimeForHostTime, hostSec)
			if itemTime.isValid() && darwinMsgHasNewPixelBuffer(vo, darwinSelHasNewPixelBuffer, itemTime) {
				pb = darwinMsgCopyPixelBuffer(vo, darwinSelCopyPixelBuffer, itemTime, &dispTime)
			}
		}
		if pb == 0 && needRefresh {
			curTime := darwinMsgCMTime(player, darwinSelCurrentTime)
			if curTime.isValid() {
				pb = darwinMsgCopyPixelBuffer(vo, darwinSelCopyPixelBuffer, curTime, &dispTime)
			}
			if pb == 0 {
				hostSec := darwinHostTimeSeconds()
				itemTime := darwinMsgItemTimeForHostTime(vo, darwinSelItemTimeForHostTime, hostSec)
				if itemTime.isValid() && darwinMsgHasNewPixelBuffer(vo, darwinSelHasNewPixelBuffer, itemTime) {
					pb = darwinMsgCopyPixelBuffer(vo, darwinSelCopyPixelBuffer, itemTime, &dispTime)
				}
			}
		}
	})

	if pb == 0 {
		return gpu.ExternalTextureDesc{}, false
	}

	iosurf := darwinCVPixelBufferGetIOSurface(pb)
	w := int(darwinCVPixelBufferGetWidth(pb))
	h := int(darwinCVPixelBufferGetHeight(pb))
	if iosurf == 0 || w <= 0 || h <= 0 {
		darwinCVBufferRelease(pb)
		return gpu.ExternalTextureDesc{}, false
	}

	pf := darwinCVPixelBufferGetPixelFormatType(pb)
	texFmt, rng := darwinPixelFormatInfo(pf)
	cs := darwinInspectYCbCrMatrix(pb)

	b.activeBuffers.Add(1)
	darwinGlobalActiveBuffers.Add(1)
	desc := gpu.ExternalTextureDesc{
		Kind:        gpu.ExternalHandleIOSurface,
		Width:       w,
		Height:      h,
		Format:      texFmt,
		ColorSpace:  cs,
		Range:       rng,
		BackendHint: gpu.BackendMetal,
		Handle:      iosurf,
		OnRelease: OnceRelease(func() {
			darwinCVBufferRelease(pb)
			b.activeBuffers.Add(-1)
			darwinGlobalActiveBuffers.Add(-1)
		}),
	}

	now := time.Now()
	b.mu.Lock()
	if b.closed || b.gen != gen {
		b.mu.Unlock()
		ReleaseDesc(&desc)
		return gpu.ExternalTextureDesc{}, false
	}
	b.needRefresh = false
	b.lastPixFmt = texFmt
	b.meta.ColorSpace = FromGPUColorSpace(cs)
	b.meta.Range = FromGPUColorRange(rng)
	if pts, ok := dispTime.duration(); ok {
		b.lastFramePTS = pts
		b.hasLastFramePTS = true
	}
	b.fpsWindow = append(b.fpsWindow, now)
	b.computeFPSLocked(now)
	b.mu.Unlock()

	b.presented.Add(1)
	return desc, true
}
