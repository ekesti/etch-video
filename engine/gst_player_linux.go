//go:build linux && !android && (amd64 || arm64)

package engine

import (
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"ekesti.dev/etch/gfx/gpu"
	"ekesti.dev/etch/native/linux"

	"ekesti.dev/etch-video/media"
)

// gstHandleRegistry maps opaque uintptr tokens passed through C user_data to
// active *gstSession instances without leaking Go pointers across C FFI.
type gstHandleRegistry struct {
	mu   sync.RWMutex
	next uintptr
	m    map[uintptr]*gstSession
}

var gstSessions = &gstHandleRegistry{
	m: make(map[uintptr]*gstSession),
}

func (r *gstHandleRegistry) add(s *gstSession) uintptr {
	r.mu.Lock()
	r.next++
	if r.next == 0 {
		r.next = 1
	}
	id := r.next
	r.m[id] = s
	r.mu.Unlock()
	return id
}

func (r *gstHandleRegistry) get(id uintptr) (*gstSession, bool) {
	r.mu.RLock()
	s, ok := r.m[id]
	r.mu.RUnlock()
	return s, ok
}

func (r *gstHandleRegistry) del(id uintptr) {
	r.mu.Lock()
	delete(r.m, id)
	r.mu.Unlock()
}

// Compile-time GstAppSinkCallbacks C->Go trampolines.
//
//c0:callback conv=c target=gstAppSinkEOSCBImpl targets=linux/amd64,linux/arm64
type gstAppSinkEOSCB func(sink, userData uintptr) //nolint:unused // consumed by c0 codegen

//c0:callback conv=c target=gstAppSinkNewPrerollCBImpl targets=linux/amd64,linux/arm64
type gstAppSinkNewPrerollCB func(sink, userData uintptr) int32 //nolint:unused // consumed by c0 codegen

//c0:callback conv=c target=gstAppSinkNewSampleCBImpl targets=linux/amd64,linux/arm64
type gstAppSinkNewSampleCB func(sink, userData uintptr) int32 //nolint:unused // consumed by c0 codegen

func gstAppSinkEOSCBImpl(_ uintptr, userData uintptr) {
	// EOS is handled authoritatively via GST_MESSAGE_EOS on the pipeline bus.
	_ = userData
}

func gstAppSinkNewPrerollCBImpl(sink, userData uintptr) int32 {
	sess, ok := gstSessions.get(userData)
	if !ok || sess.stopping.Load() {
		return gstFlowFlushing
	}
	sample := gstAppSinkPullPreroll(sink)
	if sample == 0 {
		return gstFlowOK
	}
	sess.onSample(sample)
	return gstFlowOK
}

func gstAppSinkNewSampleCBImpl(sink, userData uintptr) int32 {
	sess, ok := gstSessions.get(userData)
	if !ok || sess.stopping.Load() {
		return gstFlowFlushing
	}
	sample := gstAppSinkPullSample(sink)
	if sample == 0 {
		return gstFlowOK
	}
	sess.onSample(sample)
	return gstFlowOK
}

// gstSession owns a single GStreamer playbin3/playbin + appsink pipeline instance.
type gstSession struct {
	owner      *gstBackend
	lib        *gstLib
	pipeline   uintptr
	appsink    uintptr
	bus        uintptr
	isPlaybin3 bool
	allowDMA   bool
	token      uintptr

	// useMu guards active C pipeline calls against teardown's final unref.
	// Callers hold RLock while invoking GStreamer APIs on pipeline; teardown
	// sets stopping=true, transitions pipeline to NULL, then takes Lock before
	// calling gst_object_unref so no concurrent call can ever touch a freed object.
	useMu      sync.RWMutex
	stopping   atomic.Bool
	busStarted atomic.Bool
	busDone    chan struct{}
}

func (s *gstSession) use(fn func(pipeline uintptr)) bool {
	if s == nil {
		return false
	}
	s.useMu.RLock()
	if s.stopping.Load() {
		s.useMu.RUnlock()
		return false
	}
	fn(s.pipeline)
	s.useMu.RUnlock()
	return true
}

type gstBackend struct {
	lib  *gstLib
	opts media.Options

	mu sync.Mutex

	cb      media.Callbacks
	src     media.Source
	session *gstSession

	state    media.State
	meta     media.Metadata
	ready    bool
	closed   bool
	lastPos  time.Duration
	volume   float64
	muted    bool
	loop     bool
	rate     float64
	rateSync bool // true once non-1.0 rate has been applied to the active pipeline

	// Latest unconsumed decoded frame.
	pending    gpu.ExternalTextureDesc
	hasPending bool

	// Live presentation stats.
	lastHandleKind  gpu.ExternalHandleKind
	lastPixelFormat gpu.TextureFormat
	hasLastFrame    bool
	framesPresented atomic.Uint64
	framesDropped   atomic.Uint64
	fpsLastTime     time.Time
	fpsWindowCount  int
	currentFPS      float64

	// Dedicated async FIFO callback dispatcher so user callbacks (OnReady,
	// OnState, OnEnded, OnError, OnFrame) can safely call Close() or Open(next)
	// re-entrantly without deadlocking the bus goroutine or GStreamer streaming thread.
	cbMu            sync.Mutex
	cbCond          *sync.Cond
	cbQueue         []func()
	cbClosed        bool
	frameEmitQueued bool
}

func newGSTBackend(lib *gstLib, opts media.Options, cb media.Callbacks) *gstBackend {
	norm := opts.Normalize()
	b := &gstBackend{
		lib:    lib,
		opts:   norm,
		cb:     cb,
		state:  media.StateIdle,
		volume: norm.Volume,
		muted:  norm.Muted,
		loop:   norm.Loop,
		rate:   norm.Rate,
	}
	b.cbCond = sync.NewCond(&b.cbMu)
	go b.runCallbackLoop()
	return b
}

func (b *gstBackend) runCallbackLoop() {
	for {
		b.cbMu.Lock()
		for len(b.cbQueue) == 0 && !b.cbClosed {
			b.cbCond.Wait()
		}
		if b.cbClosed {
			b.cbQueue = nil
			b.frameEmitQueued = false
			b.cbMu.Unlock()
			return
		}
		batch := b.cbQueue
		b.cbQueue = nil
		b.cbMu.Unlock()

		for _, fn := range batch {
			b.cbMu.Lock()
			closed := b.cbClosed
			b.cbMu.Unlock()
			if closed {
				return
			}
			if fn != nil {
				fn()
			}
		}
	}
}

func (b *gstBackend) dispatchCallback(fn func()) {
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

func (b *gstBackend) dispatchFrame(cb media.Callbacks) {
	if cb.OnFrame == nil {
		return
	}
	b.cbMu.Lock()
	if b.cbClosed || b.frameEmitQueued {
		b.cbMu.Unlock()
		return
	}
	b.frameEmitQueued = true
	b.cbQueue = append(b.cbQueue, func() {
		b.cbMu.Lock()
		b.frameEmitQueued = false
		closed := b.cbClosed
		b.cbMu.Unlock()
		if !closed {
			cb.EmitFrame()
		}
	})
	b.cbCond.Signal()
	b.cbMu.Unlock()
}

func (b *gstBackend) stopCallbacks() {
	b.cbMu.Lock()
	b.cbClosed = true
	b.cbQueue = nil
	b.frameEmitQueued = false
	b.cbCond.Broadcast()
	b.cbMu.Unlock()
}

func (b *gstBackend) SetCallbacks(cb media.Callbacks) {
	b.mu.Lock()
	b.cb = cb
	b.mu.Unlock()
}

func (b *gstBackend) Open(src media.Source) error {
	uri, err := src.ResolvedURI()
	if err != nil {
		return err
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return media.ErrClosed
	}
	oldSess := b.session
	b.session = nil
	oldPending, hadPending := b.takePendingLocked()
	cb := b.cb
	b.src = src
	b.meta = media.Metadata{}
	b.ready = false
	b.lastPos = 0
	b.rateSync = false
	b.hasLastFrame = false
	b.lastHandleKind = gpu.ExternalHandleNone
	b.fpsLastTime = time.Time{}
	b.fpsWindowCount = 0
	b.currentFPS = 0
	vol := b.volume
	muted := b.muted
	allowDMA := linux.SupportsDMABuf() && b.opts.HardwareDecode != media.HardwareDecodeDisabled
	b.mu.Unlock()

	if hadPending {
		ReleaseDesc(&oldPending)
	}
	if oldSess != nil {
		oldSess.teardown()
	}

	// Fast-fail missing local files AFTER stopping any prior active session so
	// old media cannot continue playing or overwrite StateError.
	if p := strings.TrimSpace(src.Path); p != "" {
		if st, statErr := os.Stat(p); statErr != nil || st.IsDir() {
			err := &media.Error{Op: "open", Source: src.String(), Err: fmt.Errorf("%w: %v", media.ErrInvalidSource, statErr)}
			if statErr == nil && st.IsDir() {
				err = &media.Error{Op: "open", Source: src.String(), Err: fmt.Errorf("%w: path is a directory", media.ErrInvalidSource)}
			}
			b.failOpen(src, err)
			return err
		}
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return media.ErrClosed
	}
	b.state = media.StateLoading
	b.mu.Unlock()

	b.dispatchCallback(func() { cb.EmitState(media.StateLoading) })

	sess, err := b.createSession(uri, vol, muted, allowDMA)
	if err != nil {
		b.failOpen(src, err)
		return err
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		sess.teardown()
		return media.ErrClosed
	}
	b.session = sess
	b.mu.Unlock()

	// Start in PAUSED to preroll first frame & query accurate metadata/duration;
	// handleAsyncDone transitions to PLAYING automatically when opts.AutoPlay is set.
	ret := gstElementSetState(sess.pipeline, gstStatePaused)
	if ret == gstStateChangeFailure {
		b.mu.Lock()
		if b.session == sess {
			b.session = nil
		}
		b.mu.Unlock()
		sess.teardown()
		err := &media.Error{Op: "open", Source: src.String(), Err: fmt.Errorf("%w: GStreamer failed to preroll pipeline", media.ErrDecode)}
		b.failOpen(src, err)
		return err
	}

	sess.busStarted.Store(true)
	go sess.runBusLoop()
	return nil
}

func (b *gstBackend) failOpen(src media.Source, err error) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.src = src
	b.state = media.StateError
	cb := b.cb
	b.mu.Unlock()

	b.dispatchCallback(func() {
		cb.EmitState(media.StateError)
		cb.EmitError(err)
	})
}

func (b *gstBackend) createSession(uri string, volume float64, muted, allowDMA bool) (*gstSession, error) {
	isPlaybin3 := true
	cPB3 := cStringBytes("playbin3")
	pipeline := gstElementFactoryMake(&cPB3[0], nil)
	if pipeline == 0 {
		isPlaybin3 = false
		cPB := cStringBytes("playbin")
		pipeline = gstElementFactoryMake(&cPB[0], nil)
	}
	if pipeline == 0 {
		return nil, &media.Error{Op: "open", Err: fmt.Errorf("%w: failed to create playbin3/playbin element", media.ErrRuntimeMissing)}
	}

	cAppSink := cStringBytes("appsink")
	appsink := gstElementFactoryMake(&cAppSink[0], nil)
	if appsink == 0 {
		gstObjectUnref(pipeline)
		return nil, &media.Error{Op: "open", Err: fmt.Errorf("%w: failed to create appsink element", media.ErrRuntimeMissing)}
	}
	// Hold our own reference to appsink in addition to playbin's video-sink reference.
	gObjectRefSink(appsink)

	capsStr := buildAppSinkCaps(allowDMA)
	cCaps := cStringBytes(capsStr)
	caps := gstCapsFromString(&cCaps[0])
	if caps != 0 {
		gstAppSinkSetCaps(appsink, caps)
		gstMiniObjectUnref(caps)
	}
	gstAppSinkSetDrop(appsink, 1)
	gstAppSinkSetMaxBuffers(appsink, 2)
	gstAppSinkSetEmitSignals(appsink, 0)
	setObjPropBool(appsink, "sync", true)
	setObjPropBool(appsink, "enable-last-sample", false)
	setObjPropBool(appsink, "qos", true)

	setObjPropString(pipeline, "uri", uri)
	setObjPropElement(pipeline, "video-sink", appsink)
	setObjPropDouble(pipeline, "volume", volume)
	setObjPropBool(pipeline, "mute", muted)

	bus := gstElementGetBus(pipeline)
	if bus == 0 {
		gstObjectUnref(appsink)
		gstObjectUnref(pipeline)
		return nil, &media.Error{Op: "open", Err: fmt.Errorf("%w: failed to obtain pipeline bus", media.ErrDecode)}
	}

	sess := &gstSession{
		owner:      b,
		lib:        b.lib,
		pipeline:   pipeline,
		appsink:    appsink,
		bus:        bus,
		isPlaybin3: isPlaybin3,
		allowDMA:   allowDMA,
		busDone:    make(chan struct{}),
	}
	sess.token = gstSessions.add(sess)

	cbs := gstAppSinkCallbacks{
		eos:        gstAppSinkEOSCBAddr(),
		newPreroll: gstAppSinkNewPrerollCBAddr(),
		newSample:  gstAppSinkNewSampleCBAddr(),
	}
	gstAppSinkSetCallbacks(appsink, &cbs, sess.token, 0)

	return sess, nil
}

func (s *gstSession) teardown() {
	if s == nil {
		return
	}
	if !s.stopping.CompareAndSwap(false, true) {
		return
	}
	gstSessions.del(s.token)

	// Detach callbacks before transitioning to NULL so no streaming thread enters Go.
	var emptyCBs gstAppSinkCallbacks
	gstAppSinkSetCallbacks(s.appsink, &emptyCBs, 0, 0)

	// Wake the bus watcher promptly with an application message.
	cName := cStringBytes("etch-video-stop")
	if st := gstStructureNewEmpty(&cName[0]); st != 0 {
		if msg := gstMessageNewApplication(s.pipeline, st); msg != 0 {
			gstBusPost(s.bus, msg)
		}
	}

	// Transition pipeline to NULL (stops streaming threads and closes media FDs).
	gstElementSetState(s.pipeline, gstStateNull)
	gstBusSetFlushing(s.bus, 1)

	// Wait for bus goroutine if it was launched.
	if s.busStarted.Load() && s.busDone != nil {
		<-s.busDone
	}

	// Drain any in-flight pipeline API calls before unreffing GStreamer objects.
	s.useMu.Lock()
	s.useMu.Unlock()

	gstObjectUnref(s.bus)
	gstObjectUnref(s.appsink)
	gstObjectUnref(s.pipeline)
}

func (s *gstSession) onSample(sample uintptr) {
	desc, fmeta, ok := extractSampleDescriptor(s.lib, sample, s.allowDMA)
	if !ok {
		return
	}

	b := s.owner
	now := time.Now()

	b.mu.Lock()
	if b.closed || b.session != s {
		b.mu.Unlock()
		ReleaseDesc(&desc)
		return
	}

	var oldPending gpu.ExternalTextureDesc
	hadOld := b.hasPending
	if hadOld {
		oldPending = b.pending
	}
	b.pending = desc
	b.hasPending = true

	b.lastHandleKind = desc.Kind
	b.lastPixelFormat = desc.Format
	b.hasLastFrame = true

	// Populate video metadata from the decoded stream caps.
	b.meta.HasVideo = true
	if fmeta.width > 0 && fmeta.height > 0 {
		b.meta.Width = fmeta.width
		b.meta.Height = fmeta.height
	}
	if fmeta.fps > 0 {
		b.meta.FrameRate = fmeta.fps
	}
	b.meta.ColorSpace = fmeta.colorSpace
	b.meta.Range = fmeta.colorRange

	// Update rolling FPS estimate over a 500ms window.
	if b.fpsLastTime.IsZero() {
		b.fpsLastTime = now
		b.fpsWindowCount = 1
	} else {
		b.fpsWindowCount++
		if dt := now.Sub(b.fpsLastTime); dt >= 500*time.Millisecond {
			b.currentFPS = float64(b.fpsWindowCount) / dt.Seconds()
			b.fpsLastTime = now
			b.fpsWindowCount = 0
		}
	}

	cb := b.cb
	b.mu.Unlock()

	if hadOld {
		b.framesDropped.Add(1)
		ReleaseDesc(&oldPending)
	}
	b.framesPresented.Add(1)
	b.dispatchFrame(cb)
}

func (s *gstSession) runBusLoop() {
	defer close(s.busDone)

	const pollTimeoutNs = uint64(25 * time.Millisecond)
	for !s.stopping.Load() {
		msgPtr := gstBusTimedPop(s.bus, pollTimeoutNs)
		if msgPtr == nil {
			continue
		}
		s.handleBusMessage(msgPtr)
		gstMiniObjectUnref(uintptr(msgPtr))
	}
}

func (s *gstSession) handleBusMessage(msgPtr unsafe.Pointer) {
	if s.stopping.Load() {
		return
	}
	msg := uintptr(msgPtr)
	hdr := (*gstMessageHeader)(msgPtr)
	switch hdr.msgType {
	case gstMessageApplication:
		// Used to wake runBusLoop during teardown.
		return

	case gstMessageError:
		var gerr *gError
		var dbg *byte
		gstMessageParseError(msg, &gerr, &dbg)
		err := consumeGError(gerr)
		if dbg != nil {
			gFree(unsafe.Pointer(dbg))
		}
		if err == nil {
			err = media.ErrDecode
		}
		s.owner.handlePipelineError(s, err)

	case gstMessageEOS:
		s.owner.handleEOS(s)

	case gstMessageAsyncDone:
		s.owner.handleAsyncDone(s)

	case gstMessageDurationChanged:
		s.owner.refreshDuration(s)

	case gstMessageTag:
		var tagList uintptr
		gstMessageParseTag(msg, &tagList)
		if tagList != 0 {
			s.owner.handleTags(s, tagList)
			gstMiniObjectUnref(tagList)
		}

	case gstMessageStreamCollection:
		var col uintptr
		gstMessageParseStreamCollection(msg, &col)
		if col != 0 {
			s.owner.handleStreamCollection(s, col)
			gstObjectUnref(col)
		}

	case gstMessageStateChanged:
		if hdr.src != s.pipeline {
			return
		}
		var oldSt, newSt, pendSt int32
		gstMessageParseStateChanged(msg, &oldSt, &newSt, &pendSt)
		// Audio-only streams or live streams with NO_PREROLL may reach PAUSED/PLAYING
		// without an ASYNC_DONE message.
		if newSt == gstStatePaused || newSt == gstStatePlaying {
			s.owner.maybeMarkReady(s)
		}
	}
}

func (b *gstBackend) handlePipelineError(s *gstSession, err error) {
	b.mu.Lock()
	if b.closed || b.session != s {
		b.mu.Unlock()
		return
	}
	src := b.src.String()
	b.state = media.StateError
	cb := b.cb
	b.mu.Unlock()

	wrapped := &media.Error{Op: "decode", Source: src, Err: fmt.Errorf("%w: %v", media.ErrDecode, err)}
	b.dispatchCallback(func() {
		cb.EmitState(media.StateError)
		cb.EmitError(wrapped)
	})
}

func (b *gstBackend) handleEOS(s *gstSession) {
	b.mu.Lock()
	if b.closed || b.session != s {
		b.mu.Unlock()
		return
	}
	loop := b.loop
	rate := b.rate
	dur := b.meta.Duration
	cb := b.cb
	if !loop {
		b.state = media.StateEnded
		if dur > 0 {
			b.lastPos = dur
		}
	} else {
		b.lastPos = 0
	}
	b.mu.Unlock()

	if loop {
		// Flushing accurate seek back to 0 and keep playing seamlessly.
		gstElementSeek(
			s.pipeline,
			rate,
			gstFormatTime,
			gstSeekFlagFlush|gstSeekFlagAccurate,
			gstSeekTypeSet,
			0,
			gstSeekTypeNone,
			-1,
		)
		gstElementSetState(s.pipeline, gstStatePlaying)
		return
	}

	b.dispatchCallback(func() {
		cb.EmitState(media.StateEnded)
		cb.EmitEnded()
	})
}

func (b *gstBackend) handleAsyncDone(s *gstSession) {
	b.refreshDuration(s)
	b.maybeMarkReady(s)
}

func (b *gstBackend) maybeMarkReady(s *gstSession) {
	b.refreshDuration(s)
	if !s.isPlaybin3 {
		nVid := getObjPropInt(s.pipeline, "n-video")
		nAud := getObjPropInt(s.pipeline, "n-audio")
		b.mu.Lock()
		if b.session == s {
			if nVid > 0 {
				b.meta.HasVideo = true
			}
			if nAud > 0 {
				b.meta.HasAudio = true
			}
		}
		b.mu.Unlock()
	}

	b.mu.Lock()
	if b.closed || b.session != s || b.ready {
		b.mu.Unlock()
		return
	}
	b.ready = true
	autoPlay := b.opts.AutoPlay
	rate := b.rate
	needsRate := rate != 1.0 && !b.rateSync
	if needsRate {
		b.rateSync = true
	}
	nextState := media.StateReady
	if autoPlay {
		nextState = media.StatePlaying
	}
	b.state = nextState
	meta := b.meta
	cb := b.cb
	b.mu.Unlock()

	if needsRate {
		gstElementSeek(
			s.pipeline,
			rate,
			gstFormatTime,
			gstSeekFlagFlush|gstSeekFlagAccurate,
			gstSeekTypeSet,
			0,
			gstSeekTypeNone,
			-1,
		)
	}
	if autoPlay {
		gstElementSetState(s.pipeline, gstStatePlaying)
	}

	b.dispatchCallback(func() {
		cb.EmitReady(meta)
		cb.EmitState(nextState)
	})
}

func (b *gstBackend) refreshDuration(s *gstSession) {
	var durNs int64
	if gstElementQueryDuration(s.pipeline, gstFormatTime, &durNs) == 0 || durNs <= 0 {
		return
	}
	b.mu.Lock()
	if b.session == s {
		b.meta.Duration = time.Duration(durNs)
	}
	b.mu.Unlock()
}

func (b *gstBackend) handleTags(s *gstSession, tagList uintptr) {
	cOrient := cStringBytes("image-orientation")
	cVideoCodec := cStringBytes("video-codec")
	cAudioCodec := cStringBytes("audio-codec")

	var (
		hasOrient  bool
		rotation   int
		videoCodec string
		hasAudio   bool
	)

	var ptr *byte
	if gstTagListGetString(tagList, &cOrient[0], &ptr) != 0 && ptr != nil {
		rotation = parseImageOrientationTag(goStringFromC(ptr))
		hasOrient = true
		gFree(unsafe.Pointer(ptr))
	}

	ptr = nil
	if gstTagListGetString(tagList, &cVideoCodec[0], &ptr) != 0 && ptr != nil {
		videoCodec = normalizeCodecName(goStringFromC(ptr))
		gFree(unsafe.Pointer(ptr))
	}

	ptr = nil
	if gstTagListGetString(tagList, &cAudioCodec[0], &ptr) != 0 && ptr != nil {
		hasAudio = true
		gFree(unsafe.Pointer(ptr))
	}

	if !hasOrient && videoCodec == "" && !hasAudio {
		return
	}

	b.mu.Lock()
	if b.session == s {
		if hasOrient {
			b.meta.Rotation = media.NormalizeRotation(rotation)
		}
		if videoCodec != "" {
			b.meta.Codec = videoCodec
			b.meta.HasVideo = true
		}
		if hasAudio {
			b.meta.HasAudio = true
		}
	}
	b.mu.Unlock()
}

func (b *gstBackend) handleStreamCollection(s *gstSession, col uintptr) {
	n := gstStreamCollectionGetSize(col)
	var hasVideo, hasAudio bool
	var codec string
	for i := range n {
		stream := gstStreamCollectionGetStream(col, i)
		if stream == 0 {
			continue
		}
		stType := gstStreamGetStreamType(stream)
		if stType&gstStreamTypeVideo != 0 {
			hasVideo = true
			if caps := gstStreamGetCaps(stream); caps != 0 {
				if st := gstCapsGetStructure(caps, 0); st != 0 && codec == "" {
					// Parse media type name from caps if available later via tags.
					_ = st
				}
				gstMiniObjectUnref(caps)
			}
		}
		if stType&gstStreamTypeAudio != 0 {
			hasAudio = true
		}
	}

	b.mu.Lock()
	if b.session == s {
		if hasVideo {
			b.meta.HasVideo = true
		}
		if hasAudio {
			b.meta.HasAudio = true
		}
	}
	b.mu.Unlock()
}

func normalizeCodecName(raw string) string {
	l := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case strings.Contains(l, "h.264") || strings.Contains(l, "h264") || strings.Contains(l, "avc"):
		return "h264"
	case strings.Contains(l, "h.265") || strings.Contains(l, "h265") || strings.Contains(l, "hevc"):
		return "hevc"
	case strings.Contains(l, "vp9"):
		return "vp9"
	case strings.Contains(l, "vp8"):
		return "vp8"
	case strings.Contains(l, "av1"):
		return "av1"
	case strings.Contains(l, "mpeg-2") || strings.Contains(l, "mpeg2"):
		return "mpeg2"
	case strings.Contains(l, "mpeg-4") || strings.Contains(l, "mpeg4"):
		return "mpeg4"
	case strings.Contains(l, "theora"):
		return "theora"
	default:
		return strings.TrimSpace(raw)
	}
}

func (b *gstBackend) Play() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return media.ErrClosed
	}
	if b.src.IsZero() || b.session == nil {
		b.mu.Unlock()
		return media.ErrNoMedia
	}
	if !b.state.IsReady() {
		b.mu.Unlock()
		return media.ErrNotReady
	}
	sess := b.session
	wasEnded := b.state == media.StateEnded
	rate := b.rate
	if wasEnded {
		b.lastPos = 0
	}
	b.state = media.StatePlaying
	cb := b.cb
	b.mu.Unlock()

	var stateErr error
	used := sess.use(func(pipeline uintptr) {
		if wasEnded {
			gstElementSeek(
				pipeline,
				rate,
				gstFormatTime,
				gstSeekFlagFlush|gstSeekFlagAccurate,
				gstSeekTypeSet,
				0,
				gstSeekTypeNone,
				-1,
			)
		}
		if gstElementSetState(pipeline, gstStatePlaying) == gstStateChangeFailure {
			stateErr = &media.Error{Op: "play", Err: media.ErrDecode}
		}
	})
	if !used {
		return media.ErrClosed
	}
	if stateErr != nil {
		return stateErr
	}
	b.dispatchCallback(func() { cb.EmitState(media.StatePlaying) })
	return nil
}

func (b *gstBackend) Pause() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return media.ErrClosed
	}
	if b.src.IsZero() || b.session == nil {
		b.mu.Unlock()
		return media.ErrNoMedia
	}
	if !b.state.IsReady() {
		b.mu.Unlock()
		return media.ErrNotReady
	}
	sess := b.session
	b.state = media.StatePaused
	cb := b.cb
	b.mu.Unlock()

	var stateErr error
	used := sess.use(func(pipeline uintptr) {
		if gstElementSetState(pipeline, gstStatePaused) == gstStateChangeFailure {
			stateErr = &media.Error{Op: "pause", Err: media.ErrDecode}
		}
	})
	if !used {
		return media.ErrClosed
	}
	if stateErr != nil {
		return stateErr
	}
	b.dispatchCallback(func() { cb.EmitState(media.StatePaused) })
	return nil
}

func (b *gstBackend) Seek(pos time.Duration) error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return media.ErrClosed
	}
	if b.src.IsZero() || b.session == nil {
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
	if b.meta.Duration > 0 && pos > b.meta.Duration {
		pos = b.meta.Duration
	}
	sess := b.session
	rate := b.rate
	b.lastPos = pos
	wasEnded := b.state == media.StateEnded
	if wasEnded {
		b.state = media.StatePaused
	}
	cb := b.cb
	b.mu.Unlock()

	// Flushing accurate seek forces preroll frame delivery even while PAUSED.
	var seekOK int32
	used := sess.use(func(pipeline uintptr) {
		seekOK = gstElementSeek(
			pipeline,
			rate,
			gstFormatTime,
			gstSeekFlagFlush|gstSeekFlagAccurate,
			gstSeekTypeSet,
			int64(pos),
			gstSeekTypeNone,
			-1,
		)
		if seekOK != 0 && wasEnded {
			gstElementSetState(pipeline, gstStatePaused)
		}
	})
	if !used {
		return media.ErrClosed
	}
	if seekOK == 0 {
		return &media.Error{Op: "seek", Err: media.ErrDecode}
	}
	if wasEnded {
		b.dispatchCallback(func() { cb.EmitState(media.StatePaused) })
	}
	return nil
}

func (b *gstBackend) Position() time.Duration {
	b.mu.Lock()
	if b.closed || b.session == nil {
		pos := b.lastPos
		b.mu.Unlock()
		return pos
	}
	if b.state == media.StateEnded && b.meta.Duration > 0 {
		dur := b.meta.Duration
		b.mu.Unlock()
		return dur
	}
	sess := b.session
	fallback := b.lastPos
	b.mu.Unlock()

	var posNs int64
	var queried bool
	sess.use(func(pipeline uintptr) {
		if gstElementQueryPosition(pipeline, gstFormatTime, &posNs) != 0 && posNs >= 0 {
			queried = true
		}
	})
	if queried {
		pos := time.Duration(posNs)
		b.mu.Lock()
		if b.session == sess {
			b.lastPos = pos
		}
		b.mu.Unlock()
		return pos
	}
	return fallback
}

func (b *gstBackend) Duration() time.Duration {
	b.mu.Lock()
	sess := b.session
	dur := b.meta.Duration
	b.mu.Unlock()

	if dur > 0 || sess == nil {
		return dur
	}
	var durNs int64
	var queried bool
	sess.use(func(pipeline uintptr) {
		if gstElementQueryDuration(pipeline, gstFormatTime, &durNs) != 0 && durNs > 0 {
			queried = true
		}
	})
	if queried {
		dur = time.Duration(durNs)
		b.mu.Lock()
		if b.session == sess {
			b.meta.Duration = dur
		}
		b.mu.Unlock()
	}
	return dur
}

func (b *gstBackend) Metadata() media.Metadata {
	b.mu.Lock()
	meta := b.meta
	b.mu.Unlock()
	return meta
}

func (b *gstBackend) State() media.State {
	b.mu.Lock()
	st := b.state
	b.mu.Unlock()
	return st
}

func (b *gstBackend) Volume() float64 {
	b.mu.Lock()
	v := b.volume
	b.mu.Unlock()
	return v
}

func (b *gstBackend) SetVolume(v float64) error {
	clamped := media.ClampVolume(v)
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return media.ErrClosed
	}
	b.volume = clamped
	sess := b.session
	b.mu.Unlock()

	if sess != nil {
		sess.use(func(pipeline uintptr) {
			setObjPropDouble(pipeline, "volume", clamped)
		})
	}
	return nil
}

func (b *gstBackend) Muted() bool {
	b.mu.Lock()
	m := b.muted
	b.mu.Unlock()
	return m
}

func (b *gstBackend) SetMuted(muted bool) error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return media.ErrClosed
	}
	b.muted = muted
	sess := b.session
	b.mu.Unlock()

	if sess != nil {
		sess.use(func(pipeline uintptr) {
			setObjPropBool(pipeline, "mute", muted)
		})
	}
	return nil
}

func (b *gstBackend) Loop() bool {
	b.mu.Lock()
	l := b.loop
	b.mu.Unlock()
	return l
}

func (b *gstBackend) SetLoop(loop bool) error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return media.ErrClosed
	}
	b.loop = loop
	b.mu.Unlock()
	return nil
}

func (b *gstBackend) Rate() float64 {
	b.mu.Lock()
	r := b.rate
	b.mu.Unlock()
	return r
}

func (b *gstBackend) SetRate(rate float64) error {
	clamped := media.ClampRate(rate)
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return media.ErrClosed
	}
	b.rate = clamped
	sess := b.session
	isReady := b.state.IsReady()
	if isReady {
		b.rateSync = true
	}
	b.mu.Unlock()

	if sess != nil && isReady {
		pos := b.Position()
		var ok int32
		used := sess.use(func(pipeline uintptr) {
			ok = gstElementSeek(
				pipeline,
				clamped,
				gstFormatTime,
				gstSeekFlagFlush|gstSeekFlagAccurate,
				gstSeekTypeSet,
				int64(pos),
				gstSeekTypeNone,
				-1,
			)
		})
		if used && ok == 0 {
			return &media.Error{Op: "set_rate", Err: media.ErrDecode}
		}
	}
	return nil
}

func (b *gstBackend) Stats() media.Stats {
	b.mu.Lock()
	hk := b.lastHandleKind
	pf := b.lastPixelFormat
	hasFrame := b.hasLastFrame
	fps := b.currentFPS
	if math.IsNaN(fps) || math.IsInf(fps, 0) || fps < 0 {
		fps = 0
	}
	b.mu.Unlock()

	pixelFmt := ""
	if hasFrame {
		pixelFmt = pf.String()
	}
	return media.Stats{
		Backend:         "gstreamer",
		ZeroCopy:        hk == gpu.ExternalHandleDMABuf,
		HandleKind:      hk.String(),
		PixelFormat:     pixelFmt,
		FramesPresented: b.framesPresented.Load(),
		FramesDropped:   b.framesDropped.Load(),
		CurrentFPS:      fps,
	}
}

func (b *gstBackend) takePendingLocked() (gpu.ExternalTextureDesc, bool) {
	if !b.hasPending {
		return gpu.ExternalTextureDesc{}, false
	}
	desc := b.pending
	b.pending = gpu.ExternalTextureDesc{}
	b.hasPending = false
	return desc, true
}

func (b *gstBackend) NextFrame() (gpu.ExternalTextureDesc, bool) {
	b.mu.Lock()
	desc, ok := b.takePendingLocked()
	b.mu.Unlock()
	return desc, ok
}

func (b *gstBackend) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	sess := b.session
	b.session = nil
	pending, hadPending := b.takePendingLocked()
	b.mu.Unlock()

	// Stop pending async callbacks without waiting on the callback goroutine,
	// since Close() itself may be invoked re-entrantly from inside a callback.
	b.stopCallbacks()

	if hadPending {
		ReleaseDesc(&pending)
	}
	if sess != nil {
		sess.teardown()
	}
	return nil
}
