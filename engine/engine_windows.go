//go:build windows && (amd64 || arm64)

package engine

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"ekesti.dev/etch/gfx/gpu"

	"ekesti.dev/etch-video/media"
)

const (
	winRingSlots       = 3
	winTickInterval    = 8 * time.Millisecond
	winIdleTickPeriod  = 50 * time.Millisecond
	winSeekGraceWindow = 2 * time.Second
	winOpenGraceWindow = 5 * time.Second
)

// Global monotonic AuxHandle generator and leak counters (for tests).
var (
	winNextAuxID        atomic.Uintptr
	winLiveTexSlots     atomic.Int64
	winLiveSharedFences atomic.Int64
	winLiveNTHandles    atomic.Int64
)

func init() {
	registerPlatform(probeWindows, newWindowsBackend)
}

func probeWindows() ProbeResult {
	res := ProbeResult{
		Backend:    "mediafoundation",
		HandleKind: gpu.ExternalHandleNone,
	}
	if err := modOle32.Load(); err != nil {
		res.Details = "ole32.dll unavailable: " + err.Error()
		return res
	}
	if err := modOleAut32.Load(); err != nil {
		res.Details = "oleaut32.dll unavailable: " + err.Error()
		return res
	}
	if err := modMFPlat.Load(); err != nil {
		res.Details = "mfplat.dll unavailable: " + err.Error()
		return res
	}
	if err := modD3D11.Load(); err != nil {
		res.Details = "d3d11.dll unavailable: " + err.Error()
		return res
	}

	dev, ctx, hw, err := createD3D11Device(media.HardwareDecodeAuto)
	if err != nil {
		res.Details = "D3D11 device creation failed: " + err.Error()
		return res
	}
	defer comRelease(ctx)
	defer comRelease(dev)

	adapter := adapterNameFromD3D11(dev)
	res.Available = true
	res.HardwareDecode = hw

	// Probe shared NT handle + shared fence capability for zero-copy D3D12 interop.
	fence, fenceErr := newWinSharedFence(dev)
	if fenceErr == nil {
		nv12OK := probeSharedFormat(dev, dxgiFormatNV12)
		bgraOK := probeSharedFormat(dev, dxgiFormatB8G8R8A8Unorm)
		fence.release()

		if nv12OK || bgraOK {
			res.ZeroCopy = true
			res.HandleKind = gpu.ExternalHandleDXGIShared
			if nv12OK {
				res.PixelFormats = append(res.PixelFormats, gpu.TexFormatNV12)
			}
			if bgraOK {
				res.PixelFormats = append(res.PixelFormats, gpu.TexFormatBGRA8Premul)
			}
			res.Details = fmt.Sprintf("Media Foundation + D3D11/DXGI zero-copy (%s)", adapter)
			return res
		}
	}

	res.ZeroCopy = false
	res.HandleKind = gpu.ExternalHandleSoftwareBuffer
	res.PixelFormats = []gpu.TextureFormat{gpu.TexFormatBGRA8Premul, gpu.TexFormatNV12}
	res.Details = fmt.Sprintf("Media Foundation + D3D11 CPU staging fallback (%s)", adapter)
	return res
}

func probeSharedFormat(dev uintptr, dxgiFmt uint32) bool {
	slot, err := newWinTexSlot(dev, 64, 64, dxgiFmt)
	if err != nil {
		return false
	}
	slot.release()
	return true
}

func createD3D11Device(mode media.HardwareDecodeMode) (dev, ctx uintptr, hardware bool, err error) {
	levels := [2]uint32{d3dFeatureLevel11_1, d3dFeatureLevel11_0}
	var chosen uint32

	tryCreate := func(driverType, flags uint32) (uintptr, uintptr, uintptr) {
		var d, c uintptr
		hr := winD3D11CreateDevice(
			0, driverType, 0, flags,
			&levels[0], uint32(len(levels)),
			d3d11SDKVersion,
			&d, &chosen, &c,
		)
		return d, c, hr
	}

	if mode != media.HardwareDecodeDisabled {
		if d, c, hr := tryCreate(d3dDriverTypeHardware, d3d11CreateDeviceVideoSupport|d3d11CreateDeviceBGRASupport); !hrFailed(hr) && d != 0 && c != 0 {
			return d, c, true, nil
		}
		if d, c, hr := tryCreate(d3dDriverTypeHardware, d3d11CreateDeviceBGRASupport); !hrFailed(hr) && d != 0 && c != 0 {
			return d, c, true, nil
		}
		if mode == media.HardwareDecodeRequired {
			return 0, 0, false, fmt.Errorf("%w: hardware D3D11 video device unavailable", media.ErrUnsupported)
		}
	}

	if d, c, hr := tryCreate(d3dDriverTypeWarp, d3d11CreateDeviceBGRASupport); !hrFailed(hr) && d != 0 && c != 0 {
		return d, c, false, nil
	} else {
		return 0, 0, false, hrError("D3D11CreateDevice(WARP)", hr)
	}
}

func enableD3D11Multithread(dev, ctx uintptr) {
	mt := comQueryInterface(ctx, &iidID3D11Multithread)
	if mt == 0 {
		mt = comQueryInterface(dev, &iidID3D11Multithread)
	}
	if mt != 0 {
		d3d11MultithreadSetProtected(mt, 1)
		comRelease(mt)
	}
}

// winSharedFence wraps a shared ID3D11Fence and its NT handle with refcounted
// lifetime so in-flight frames keep the NT handle valid until OnRelease fires.
type winSharedFence struct {
	fence    uintptr
	ntHandle uintptr
	val      atomic.Uint64
	refs     atomic.Int32
}

func newWinSharedFence(dev uintptr) (*winSharedFence, error) {
	dev5 := comQueryInterface(dev, &iidID3D11Device5)
	if dev5 == 0 {
		return nil, errors.New("ID3D11Device5 unavailable")
	}
	defer comRelease(dev5)

	var fence uintptr
	if hr := d3d11Device5CreateFence(dev5, 0, d3d11FenceFlagShared, &iidID3D11Fence, &fence); hrFailed(hr) || fence == 0 {
		return nil, hrError("ID3D11Device5::CreateFence", hr)
	}
	var h uintptr
	if hr := d3d11FenceCreateSharedHandle(fence, 0, genericAll, 0, &h); hrFailed(hr) || h == 0 {
		comRelease(fence)
		return nil, hrError("ID3D11Fence::CreateSharedHandle", hr)
	}
	sf := &winSharedFence{fence: fence, ntHandle: h}
	sf.refs.Store(1)
	winLiveSharedFences.Add(1)
	winLiveNTHandles.Add(1)
	return sf, nil
}

func (f *winSharedFence) addRef() {
	if f != nil {
		f.refs.Add(1)
	}
}

func (f *winSharedFence) release() {
	if f == nil {
		return
	}
	if f.refs.Add(-1) == 0 {
		closeWinHandle(f.ntHandle)
		f.ntHandle = 0
		comRelease(f.fence)
		f.fence = 0
		winLiveNTHandles.Add(-1)
		winLiveSharedFences.Add(-1)
	}
}

// winTexSlot owns one shared ID3D11Texture2D + its NT handle + monotonic AuxHandle.
type winTexSlot struct {
	tex      uintptr
	ntHandle uintptr
	auxID    uintptr
	inFlight atomic.Bool
	refs     atomic.Int32
}

func newWinTexSlot(dev uintptr, w, h int, dxgiFmt uint32) (*winTexSlot, error) {
	if w <= 0 || h <= 0 {
		return nil, fmt.Errorf("invalid texture size %dx%d", w, h)
	}
	// NV12 requires even dimensions in D3D11.
	if dxgiFmt == dxgiFormatNV12 && (w%2 != 0 || h%2 != 0) {
		return nil, fmt.Errorf("NV12 requires even dimensions, got %dx%d", w, h)
	}

	bindAttempts := []uint32{d3d11BindRenderTarget | d3d11BindShaderResource}
	if dxgiFmt == dxgiFormatNV12 {
		bindAttempts = append(bindAttempts, d3d11BindShaderResource)
	}

	var tex uintptr
	var lastHR uintptr
	for _, bindFlags := range bindAttempts {
		desc := d3d11Texture2DDesc{
			Width:          uint32(w),
			Height:         uint32(h),
			MipLevels:      1,
			ArraySize:      1,
			Format:         dxgiFmt,
			SampleDesc:     dxgiSampleDesc{Count: 1, Quality: 0},
			Usage:          d3d11UsageDefault,
			BindFlags:      bindFlags,
			CPUAccessFlags: 0,
			MiscFlags:      d3d11ResourceMiscShared | d3d11ResourceMiscSharedNTHandle,
		}
		lastHR = d3d11CreateTexture2D(dev, &desc, 0, &tex)
		if !hrFailed(lastHR) && tex != 0 {
			break
		}
		tex = 0
	}
	if tex == 0 {
		return nil, hrError(fmt.Sprintf("ID3D11Device::CreateTexture2D(fmt=%d %dx%d)", dxgiFmt, w, h), lastHR)
	}

	res1 := comQueryInterface(tex, &iidIDXGIResource1)
	if res1 == 0 {
		comRelease(tex)
		return nil, errors.New("IDXGIResource1 unavailable on shared texture")
	}
	var ntHandle uintptr
	hr := dxgiRes1CreateSharedHandle(res1, 0, dxgiSharedResourceRead|dxgiSharedResourceWrite, 0, &ntHandle)
	comRelease(res1)
	if hrFailed(hr) || ntHandle == 0 {
		comRelease(tex)
		return nil, hrError("IDXGIResource1::CreateSharedHandle", hr)
	}

	slot := &winTexSlot{
		tex:      tex,
		ntHandle: ntHandle,
		auxID:    winNextAuxID.Add(1),
	}
	slot.refs.Store(1)
	winLiveTexSlots.Add(1)
	winLiveNTHandles.Add(1)
	return slot, nil
}

func (s *winTexSlot) addRef() {
	if s != nil {
		s.refs.Add(1)
	}
}

func (s *winTexSlot) release() {
	if s == nil {
		return
	}
	if s.refs.Add(-1) == 0 {
		closeWinHandle(s.ntHandle)
		s.ntHandle = 0
		comRelease(s.tex)
		s.tex = 0
		winLiveNTHandles.Add(-1)
		winLiveTexSlots.Add(-1)
	}
}

// winTexRing manages a 3-slot zero-copy D3D11 shared texture ring.
type winTexRing struct {
	slots    [winRingSlots]*winTexSlot
	width    int
	height   int
	dxgiFmt  uint32
	gpuFmt   gpu.TextureFormat
	lastSlot int
}

func newWinTexRing(dev uintptr, w, h int, dxgiFmt uint32) (*winTexRing, error) {
	ring := &winTexRing{
		width:    w,
		height:   h,
		dxgiFmt:  dxgiFmt,
		gpuFmt:   gpuFormatFromDXGI(dxgiFmt),
		lastSlot: -1,
	}
	for i := range winRingSlots {
		slot, err := newWinTexSlot(dev, w, h, dxgiFmt)
		if err != nil {
			ring.close()
			return nil, err
		}
		ring.slots[i] = slot
	}
	return ring, nil
}

// acquireSlot picks a retired ring slot. Checking lastSlot first lets Etch's
// D3D12 backend reuse the already-opened ID3D12Resource + SRVs with zero
// OpenSharedHandle churn whenever the prior frame has already retired.
func (r *winTexRing) acquireSlot() (*winTexSlot, int) {
	if r == nil {
		return nil, -1
	}
	start := 0
	if r.lastSlot >= 0 && r.lastSlot < winRingSlots {
		start = r.lastSlot
	}
	for offset := range winRingSlots {
		idx := (start + offset) % winRingSlots
		slot := r.slots[idx]
		if slot != nil && !slot.inFlight.Load() {
			return slot, idx
		}
	}
	return nil, -1
}

func (r *winTexRing) close() {
	if r == nil {
		return
	}
	for i := range r.slots {
		if r.slots[i] != nil {
			r.slots[i].release()
			r.slots[i] = nil
		}
	}
}

// winStagingSurface implements the CPU staging fallback (ExternalHandleSoftwareBuffer)
// used only when DXGI shared handles are unavailable or HardwareDecodeDisabled is set.
type winStagingSurface struct {
	renderTex  uintptr
	stagingTex uintptr
	width      int
	height     int
	dxgiFmt    uint32
	gpuFmt     gpu.TextureFormat
}

func newWinStagingSurface(dev uintptr, w, h int, dxgiFmt uint32) (*winStagingSurface, error) {
	if w <= 0 || h <= 0 {
		return nil, fmt.Errorf("invalid staging surface size %dx%d", w, h)
	}
	if dxgiFmt == dxgiFormatNV12 && (w%2 != 0 || h%2 != 0) {
		dxgiFmt = dxgiFormatB8G8R8A8Unorm
	}

	renderDesc := d3d11Texture2DDesc{
		Width:      uint32(w),
		Height:     uint32(h),
		MipLevels:  1,
		ArraySize:  1,
		Format:     dxgiFmt,
		SampleDesc: dxgiSampleDesc{Count: 1, Quality: 0},
		Usage:      d3d11UsageDefault,
		BindFlags:  d3d11BindRenderTarget | d3d11BindShaderResource,
	}
	var renderTex uintptr
	if hr := d3d11CreateTexture2D(dev, &renderDesc, 0, &renderTex); hrFailed(hr) || renderTex == 0 {
		return nil, hrError("CreateTexture2D(render)", hr)
	}

	stagingDesc := d3d11Texture2DDesc{
		Width:          uint32(w),
		Height:         uint32(h),
		MipLevels:      1,
		ArraySize:      1,
		Format:         dxgiFmt,
		SampleDesc:     dxgiSampleDesc{Count: 1, Quality: 0},
		Usage:          d3d11UsageStaging,
		BindFlags:      0,
		CPUAccessFlags: d3d11CPUAccessRead,
	}
	var stagingTex uintptr
	if hr := d3d11CreateTexture2D(dev, &stagingDesc, 0, &stagingTex); hrFailed(hr) || stagingTex == 0 {
		comRelease(renderTex)
		return nil, hrError("CreateTexture2D(staging)", hr)
	}
	winLiveTexSlots.Add(2)
	return &winStagingSurface{
		renderTex:  renderTex,
		stagingTex: stagingTex,
		width:      w,
		height:     h,
		dxgiFmt:    dxgiFmt,
		gpuFmt:     gpuFormatFromDXGI(dxgiFmt),
	}, nil
}

func (s *winStagingSurface) close() {
	if s == nil {
		return
	}
	if s.stagingTex != 0 {
		comRelease(s.stagingTex)
		s.stagingTex = 0
		winLiveTexSlots.Add(-1)
	}
	if s.renderTex != 0 {
		comRelease(s.renderTex)
		s.renderTex = 0
		winLiveTexSlots.Add(-1)
	}
}

func gpuFormatFromDXGI(dxgiFmt uint32) gpu.TextureFormat {
	switch dxgiFmt {
	case dxgiFormatNV12:
		return gpu.TexFormatNV12
	case dxgiFormatR8G8B8A8Unorm:
		return gpu.TexFormatRGBA8Premul
	default:
		return gpu.TexFormatBGRA8Premul
	}
}

type mfEventMsg struct {
	event  uint32
	param1 uintptr
	param2 uint32
}

// windowsBackend implements engine.Backend using Windows Media Foundation
// (IMFMediaEngine) + D3D11/DXGI zero-copy shared surfaces and fences.
type windowsBackend struct {
	opts media.Options

	cbMu sync.RWMutex
	cb   media.Callbacks

	stateMu         sync.RWMutex
	state           media.State
	meta            media.Metadata
	duration        time.Duration
	position        time.Duration
	volume          float64
	muted           bool
	loop            bool
	rate            float64
	hasSource       bool
	zeroCopy        bool
	handleKind      gpu.ExternalHandleKind
	pixelFormat     gpu.TextureFormat
	framesPresented uint64
	framesDropped   uint64
	fpsTimes        []time.Time

	frameMu      sync.Mutex
	pendingFrame gpu.ExternalTextureDesc
	hasPending   bool

	// Actor goroutine state (touched ONLY on the pinned MTA goroutine).
	d3dDev         uintptr
	d3dCtx         uintptr
	d3dCtx4        uintptr
	dxgiMgr        uintptr
	dxgiResetToken uint32
	sharedFence    *winSharedFence
	mfEngine       uintptr
	mfEngineEx     uintptr
	mfNotify       uintptr
	engineOutFmt   uint32
	hwActive       bool
	useZeroCopy    bool
	nv12Rejected   bool
	ring           *winTexRing
	staging        *winStagingSurface
	lastPTS        int64
	wantFrame      bool
	forceTransfer  bool
	graceUntil     time.Time
	loadStarted    bool
	seeking        bool
	metadataReady  bool
	currentSource  string

	cmdCh     chan func()
	evtCh     chan mfEventMsg
	stopCh    chan struct{}
	doneCh    chan struct{}
	closeOnce sync.Once
	closed    atomic.Bool

	// Asynchronous FIFO callback dispatcher so user callbacks never run on
	// the MF/COM thread or deadlock on re-entrant Backend calls.
	cbQueueMu      sync.Mutex
	cbQueueCond    *sync.Cond
	cbQueue        []func()
	cbFramePending bool
	cbClosed       bool
}

var (
	_ Backend        = (*windowsBackend)(nil)
	_ CallbackSetter = (*windowsBackend)(nil)
)

func newWindowsBackend(opts media.Options, cb media.Callbacks) (Backend, error) {
	opts = opts.Normalize()
	if err := modOle32.Load(); err != nil {
		return nil, fmt.Errorf("%w: ole32.dll: %v", media.ErrRuntimeMissing, err)
	}
	if err := modOleAut32.Load(); err != nil {
		return nil, fmt.Errorf("%w: oleaut32.dll: %v", media.ErrRuntimeMissing, err)
	}
	if err := modMFPlat.Load(); err != nil {
		return nil, fmt.Errorf("%w: mfplat.dll: %v", media.ErrRuntimeMissing, err)
	}
	if err := modD3D11.Load(); err != nil {
		return nil, fmt.Errorf("%w: d3d11.dll: %v", media.ErrRuntimeMissing, err)
	}

	b := &windowsBackend{
		opts:       opts,
		cb:         cb,
		state:      media.StateIdle,
		volume:     opts.Volume,
		muted:      opts.Muted,
		loop:       opts.Loop,
		rate:       opts.Rate,
		handleKind: gpu.ExternalHandleNone,
		lastPTS:    math.MinInt64,
		cmdCh:      make(chan func(), 16),
		evtCh:      make(chan mfEventMsg, 64),
		stopCh:     make(chan struct{}),
		doneCh:     make(chan struct{}),
	}
	b.cbQueueCond = sync.NewCond(&b.cbQueueMu)

	initErrCh := make(chan error, 1)
	go b.runCallbackDispatcher()
	go b.runActor(initErrCh)

	if err := <-initErrCh; err != nil {
		_ = b.Close()
		return nil, err
	}
	return b, nil
}

func (b *windowsBackend) SetCallbacks(cb media.Callbacks) {
	b.cbMu.Lock()
	b.cb = cb
	b.cbMu.Unlock()
}

func (b *windowsBackend) callbacks() media.Callbacks {
	b.cbMu.RLock()
	cb := b.cb
	b.cbMu.RUnlock()
	return cb
}

func (b *windowsBackend) runCallbackDispatcher() {
	for {
		b.cbQueueMu.Lock()
		for len(b.cbQueue) == 0 && !b.cbFramePending && !b.cbClosed {
			b.cbQueueCond.Wait()
		}
		if b.cbClosed {
			b.cbQueue = nil
			b.cbFramePending = false
			b.cbQueueMu.Unlock()
			return
		}
		var fn func()
		if len(b.cbQueue) > 0 {
			fn = b.cbQueue[0]
			b.cbQueue[0] = nil
			b.cbQueue = b.cbQueue[1:]
		} else if b.cbFramePending {
			b.cbFramePending = false
			fn = func() {
				b.callbacks().EmitFrame()
			}
		}
		b.cbQueueMu.Unlock()
		if fn != nil {
			fn()
		}
	}
}

func (b *windowsBackend) enqueueCB(fn func()) {
	if fn == nil || b.closed.Load() {
		return
	}
	b.cbQueueMu.Lock()
	if !b.cbClosed {
		b.cbQueue = append(b.cbQueue, fn)
		b.cbQueueCond.Signal()
	}
	b.cbQueueMu.Unlock()
}

func (b *windowsBackend) enqueueFrameCB() {
	if b.closed.Load() {
		return
	}
	b.cbQueueMu.Lock()
	if !b.cbClosed && !b.cbFramePending {
		b.cbFramePending = true
		b.cbQueueCond.Signal()
	}
	b.cbQueueMu.Unlock()
}

func (b *windowsBackend) runActor(initErrCh chan<- error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(b.doneCh)

	coHR := winCoInitializeEx(0, coinitMultithreaded)
	coOwned := !hrFailed(coHR)
	if hrFailed(coHR) && uint32(coHR) != hrRPCChangedMode {
		initErrCh <- hrError("CoInitializeEx", coHR)
		return
	}
	defer func() {
		if coOwned {
			winCoUninitialize()
		}
	}()

	if err := mfAcquire(); err != nil {
		initErrCh <- err
		return
	}
	defer mfRelease()

	if err := b.initResourcesLocked(); err != nil {
		b.teardownResourcesLocked()
		initErrCh <- err
		return
	}
	defer b.teardownResourcesLocked()

	initErrCh <- nil

	ticker := time.NewTicker(winIdleTickPeriod)
	defer ticker.Stop()
	fastMode := false

	updateTicker := func() {
		wantFast := b.wantFastTickLocked()
		if wantFast != fastMode {
			fastMode = wantFast
			if fastMode {
				ticker.Reset(winTickInterval)
			} else {
				ticker.Reset(winIdleTickPeriod)
			}
		}
	}

	for {
		select {
		case <-b.stopCh:
			return
		case fn := <-b.cmdCh:
			fn()
			updateTicker()
		case evt := <-b.evtCh:
			b.handleMFEventLocked(evt)
			updateTicker()
		case <-ticker.C:
			b.tickLocked()
			updateTicker()
		}
	}
}

func (b *windowsBackend) initResourcesLocked() error {
	dev, ctx, hw, err := createD3D11Device(b.opts.HardwareDecode)
	if err != nil {
		return err
	}
	b.d3dDev = dev
	b.d3dCtx = ctx
	b.hwActive = hw
	enableD3D11Multithread(dev, ctx)

	b.d3dCtx4 = comQueryInterface(ctx, &iidID3D11DeviceContext4)

	wantZeroCopy := b.opts.HardwareDecode != media.HardwareDecodeDisabled
	if wantZeroCopy && b.d3dCtx4 != 0 {
		if sf, ferr := newWinSharedFence(dev); ferr == nil {
			b.sharedFence = sf
			b.useZeroCopy = true
		}
	}
	if b.opts.HardwareDecode == media.HardwareDecodeRequired && !b.useZeroCopy {
		return fmt.Errorf("%w: DXGI shared fence unavailable for zero-copy playback", media.ErrUnsupported)
	}

	var resetToken uint32
	var dxgiMgr uintptr
	if hr := winMFCreateDXGIDeviceManager(&resetToken, &dxgiMgr); hrFailed(hr) || dxgiMgr == 0 {
		return hrError("MFCreateDXGIDeviceManager", hr)
	}
	if hr := mfDXGIMgrResetDevice(dxgiMgr, dev, resetToken); hrFailed(hr) {
		comRelease(dxgiMgr)
		return hrError("IMFDXGIDeviceManager::ResetDevice", hr)
	}
	b.dxgiMgr = dxgiMgr
	b.dxgiResetToken = resetToken

	// Probe whether the adapter supports creating shared NV12 textures.
	initialOutFmt := uint32(dxgiFormatB8G8R8A8Unorm)
	if b.useZeroCopy && probeSharedFormat(dev, dxgiFormatNV12) {
		initialOutFmt = dxgiFormatNV12
	}

	if err := b.createMediaEngineLocked(initialOutFmt); err != nil {
		if initialOutFmt != dxgiFormatB8G8R8A8Unorm {
			b.nv12Rejected = true
			if err2 := b.createMediaEngineLocked(dxgiFormatB8G8R8A8Unorm); err2 == nil {
				goto ready
			}
		}
		return err
	}

ready:
	b.stateMu.Lock()
	b.zeroCopy = b.useZeroCopy
	if b.useZeroCopy {
		b.handleKind = gpu.ExternalHandleDXGIShared
	} else {
		b.handleKind = gpu.ExternalHandleSoftwareBuffer
	}
	b.pixelFormat = gpuFormatFromDXGI(b.engineOutFmt)
	b.stateMu.Unlock()
	return nil
}

func (b *windowsBackend) createMediaEngineLocked(outputFmt uint32) error {
	if b.mfEngine != 0 {
		_ = mfEngineShutdown(b.mfEngine)
		comRelease(b.mfEngineEx)
		comRelease(b.mfEngine)
		b.mfEngineEx = 0
		b.mfEngine = 0
	}
	if b.mfNotify != 0 {
		comRelease(b.mfNotify)
		b.mfNotify = 0
	}

	var factory uintptr
	if hr := winCoCreateInstance(&clsidMFMediaEngineClassFactory, 0, clsctxInprocServer, &iidIMFMediaEngineClassFactory, &factory); hrFailed(hr) || factory == 0 {
		return fmt.Errorf("%w: %v", media.ErrRuntimeMissing, hrError("CoCreateInstance(CLSID_MFMediaEngineClassFactory)", hr))
	}
	defer comRelease(factory)

	var attrs uintptr
	if hr := winMFCreateAttributes(&attrs, 4); hrFailed(hr) || attrs == 0 {
		return hrError("MFCreateAttributes", hr)
	}
	defer comRelease(attrs)

	notify := newMFNotify(func(event uint32, param1 uintptr, param2 uint32) {
		if b.closed.Load() {
			return
		}
		select {
		case b.evtCh <- mfEventMsg{event: event, param1: param1, param2: param2}:
		default:
			// Keep critical lifecycle events from being lost if the channel is full.
			if event != mfEventTimeUpdate && event != mfEventProgress {
				select {
				case <-b.evtCh:
				default:
				}
				select {
				case b.evtCh <- mfEventMsg{event: event, param1: param1, param2: param2}:
				default:
				}
			}
		}
	})
	b.mfNotify = notify

	if hr := mfAttrSetUnknown(attrs, &mfAttrCallback, notify); hrFailed(hr) {
		return hrError("IMFAttributes::SetUnknown(MF_MEDIA_ENGINE_CALLBACK)", hr)
	}
	if b.dxgiMgr != 0 {
		if hr := mfAttrSetUnknown(attrs, &mfAttrDXGIManager, b.dxgiMgr); hrFailed(hr) {
			return hrError("IMFAttributes::SetUnknown(MF_MEDIA_ENGINE_DXGI_MANAGER)", hr)
		}
	}
	if hr := mfAttrSetUINT32(attrs, &mfAttrVideoOutputFormat, outputFmt); hrFailed(hr) {
		return hrError("IMFAttributes::SetUINT32(MF_MEDIA_ENGINE_VIDEO_OUTPUT_FORMAT)", hr)
	}
	_ = mfAttrSetUINT32(attrs, &mfAttrSynchronousClose, 1)

	var eng uintptr
	if hr := mfFactoryCreateInstance(factory, 0, attrs, &eng); hrFailed(hr) || eng == 0 {
		return hrError("IMFMediaEngineClassFactory::CreateInstance", hr)
	}
	b.mfEngine = eng
	b.mfEngineEx = comQueryInterface(eng, &iidIMFMediaEngineEx)
	b.engineOutFmt = outputFmt
	b.applyControlSettingsLocked()
	return nil
}

func (b *windowsBackend) applyControlSettingsLocked() {
	if b.mfEngine == 0 {
		return
	}
	b.stateMu.RLock()
	vol := b.volume
	muted := b.muted
	loop := b.loop
	rate := b.rate
	autoPlay := b.opts.AutoPlay
	b.stateMu.RUnlock()

	_ = mfEngineSetVolume(b.mfEngine, vol)
	_ = mfEngineSetMuted(b.mfEngine, boolInt32(muted))
	_ = mfEngineSetLoop(b.mfEngine, boolInt32(loop))
	_ = mfEngineSetDefaultPlaybackRate(b.mfEngine, rate)
	_ = mfEngineSetPlaybackRate(b.mfEngine, rate)
	_ = mfEngineSetAutoPlay(b.mfEngine, boolInt32(autoPlay))
}

func (b *windowsBackend) teardownResourcesLocked() {
	b.clearPendingFrame()

	if b.mfEngine != 0 {
		_ = mfEngineShutdown(b.mfEngine)
		comRelease(b.mfEngineEx)
		comRelease(b.mfEngine)
		b.mfEngineEx = 0
		b.mfEngine = 0
	}
	if b.mfNotify != 0 {
		comRelease(b.mfNotify)
		b.mfNotify = 0
	}
	if b.ring != nil {
		b.ring.close()
		b.ring = nil
	}
	if b.staging != nil {
		b.staging.close()
		b.staging = nil
	}
	if b.sharedFence != nil {
		b.sharedFence.release()
		b.sharedFence = nil
	}
	if b.dxgiMgr != 0 {
		comRelease(b.dxgiMgr)
		b.dxgiMgr = 0
	}
	if b.d3dCtx4 != 0 {
		comRelease(b.d3dCtx4)
		b.d3dCtx4 = 0
	}
	if b.d3dCtx != 0 {
		comRelease(b.d3dCtx)
		b.d3dCtx = 0
	}
	if b.d3dDev != 0 {
		comRelease(b.d3dDev)
		b.d3dDev = 0
	}
}

func (b *windowsBackend) doActor(fn func() error) error {
	if b.closed.Load() {
		return media.ErrClosed
	}
	errCh := make(chan error, 1)
	wrapped := func() {
		errCh <- fn()
	}
	select {
	case b.cmdCh <- wrapped:
	case <-b.doneCh:
		return media.ErrClosed
	}
	select {
	case err := <-errCh:
		return err
	case <-b.doneCh:
		return media.ErrClosed
	}
}

func (b *windowsBackend) wantFastTickLocked() bool {
	b.stateMu.RLock()
	st := b.state
	b.stateMu.RUnlock()
	if st == media.StatePlaying || st == media.StateLoading {
		return true
	}
	if b.wantFrame || b.forceTransfer {
		return true
	}
	return !b.graceUntil.IsZero() && time.Now().Before(b.graceUntil)
}

func (b *windowsBackend) Open(src media.Source) error {
	if b.closed.Load() {
		return media.ErrClosed
	}
	if err := src.Validate(); err != nil {
		return err
	}

	return b.doActor(func() error {
		return b.openSourceLocked(src)
	})
}

func (b *windowsBackend) stopActiveSourceLocked() {
	if b.mfEngine != 0 {
		_ = mfEnginePause(b.mfEngine)
		_ = mfEngineSetSource(b.mfEngine, 0)
	}
	b.clearPendingFrame()
	if b.ring != nil {
		b.ring.close()
		b.ring = nil
	}
	if b.staging != nil {
		b.staging.close()
		b.staging = nil
	}
	b.lastPTS = math.MinInt64
	b.wantFrame = false
	b.forceTransfer = false
	b.loadStarted = false
	b.seeking = false
	b.metadataReady = false
	b.graceUntil = time.Time{}

	// Drain any stale events queued from the previous source.
	for {
		select {
		case <-b.evtCh:
		default:
			goto drained
		}
	}
drained:
	b.stateMu.Lock()
	b.hasSource = false
	b.meta = media.Metadata{}
	b.duration = 0
	b.position = 0
	b.stateMu.Unlock()
}

func (b *windowsBackend) openSourceLocked(src media.Source) error {
	if b.mfEngine == 0 {
		return media.ErrClosed
	}
	b.stopActiveSourceLocked()

	target := ""
	if p := strings.TrimSpace(src.Path); p != "" {
		abs, err := filepath.Abs(p)
		if err != nil {
			b.currentSource = p
			merr := &media.Error{Op: "open", Source: p, Err: fmt.Errorf("%w: %v", media.ErrInvalidSource, err)}
			b.setError(merr)
			return merr
		}
		info, err := os.Stat(abs)
		if err != nil {
			b.currentSource = p
			merr := &media.Error{Op: "open", Source: p, Err: err}
			b.setError(merr)
			return merr
		}
		if info.IsDir() {
			b.currentSource = p
			merr := &media.Error{Op: "open", Source: p, Err: fmt.Errorf("%w: path is a directory", media.ErrInvalidSource)}
			b.setError(merr)
			return merr
		}
		target = abs
	} else {
		target = strings.TrimSpace(src.URL)
	}

	b.currentSource = target
	b.wantFrame = true
	b.forceTransfer = true
	b.graceUntil = time.Now().Add(winOpenGraceWindow)

	b.stateMu.Lock()
	b.hasSource = true
	b.state = media.StateLoading
	b.stateMu.Unlock()
	b.emitState(media.StateLoading)

	b.applyControlSettingsLocked()

	bstr := sysAllocString(target)
	if bstr == 0 {
		b.stopActiveSourceLocked()
		merr := &media.Error{Op: "open", Source: target, Err: errors.New("SysAllocString failed")}
		b.setError(merr)
		return merr
	}
	defer sysFreeString(bstr)

	if hr := mfEngineSetSource(b.mfEngine, bstr); hrFailed(hr) {
		b.stopActiveSourceLocked()
		merr := &media.Error{Op: "open", Source: target, Err: hrError("IMFMediaEngine::SetSource", hr)}
		b.setError(merr)
		return merr
	}
	return nil
}

func (b *windowsBackend) Play() error {
	return b.doActor(func() error {
		b.stateMu.RLock()
		hasSrc := b.hasSource
		st := b.state
		b.stateMu.RUnlock()
		if !hasSrc {
			return media.ErrNoMedia
		}
		if b.mfEngine == 0 {
			return media.ErrClosed
		}
		if st == media.StateEnded || mfEngineIsEnded(b.mfEngine) != 0 {
			_ = mfEngineSetCurrentTime(b.mfEngine, 0)
			b.stateMu.Lock()
			b.position = 0
			b.stateMu.Unlock()
		}
		if hr := mfEnginePlay(b.mfEngine); hrFailed(hr) {
			return &media.Error{Op: "play", Source: b.currentSource, Err: hrError("IMFMediaEngine::Play", hr)}
		}
		b.wantFrame = true
		if b.metadataReady {
			b.setState(media.StatePlaying)
		}
		return nil
	})
}

func (b *windowsBackend) Pause() error {
	return b.doActor(func() error {
		b.stateMu.RLock()
		hasSrc := b.hasSource
		b.stateMu.RUnlock()
		if !hasSrc {
			return media.ErrNoMedia
		}
		if b.mfEngine == 0 {
			return media.ErrClosed
		}
		if hr := mfEnginePause(b.mfEngine); hrFailed(hr) {
			return &media.Error{Op: "pause", Source: b.currentSource, Err: hrError("IMFMediaEngine::Pause", hr)}
		}
		b.syncPositionLocked()
		if b.metadataReady {
			b.setState(media.StatePaused)
		}
		return nil
	})
}

func (b *windowsBackend) Seek(pos time.Duration) error {
	return b.doActor(func() error {
		b.stateMu.RLock()
		hasSrc := b.hasSource
		dur := b.duration
		st := b.state
		b.stateMu.RUnlock()
		if !hasSrc {
			return media.ErrNoMedia
		}
		if b.mfEngine == 0 {
			return media.ErrClosed
		}
		if pos < 0 {
			pos = 0
		}
		if dur > 0 && pos > dur {
			pos = dur
		}
		if hr := mfEngineSetCurrentTime(b.mfEngine, pos.Seconds()); hrFailed(hr) {
			return &media.Error{Op: "seek", Source: b.currentSource, Err: hrError("IMFMediaEngine::SetCurrentTime", hr)}
		}
		b.clearPendingFrame()
		b.stateMu.Lock()
		b.position = pos
		b.stateMu.Unlock()
		if st == media.StateEnded {
			if mfEngineIsPaused(b.mfEngine) != 0 {
				b.setState(media.StatePaused)
			} else {
				b.setState(media.StatePlaying)
			}
		}
		b.seeking = true
		b.wantFrame = true
		b.forceTransfer = true
		b.graceUntil = time.Now().Add(winSeekGraceWindow)
		return nil
	})
}

func (b *windowsBackend) Position() time.Duration {
	b.stateMu.RLock()
	pos := b.position
	b.stateMu.RUnlock()
	return pos
}

func (b *windowsBackend) Duration() time.Duration {
	b.stateMu.RLock()
	dur := b.duration
	b.stateMu.RUnlock()
	return dur
}

func (b *windowsBackend) Metadata() media.Metadata {
	b.stateMu.RLock()
	m := b.meta
	b.stateMu.RUnlock()
	return m
}

func (b *windowsBackend) State() media.State {
	b.stateMu.RLock()
	st := b.state
	b.stateMu.RUnlock()
	return st
}

func (b *windowsBackend) Volume() float64 {
	b.stateMu.RLock()
	v := b.volume
	b.stateMu.RUnlock()
	return v
}

func (b *windowsBackend) SetVolume(v float64) error {
	clamped := media.ClampVolume(v)
	return b.doActor(func() error {
		if b.mfEngine == 0 {
			return media.ErrClosed
		}
		if hr := mfEngineSetVolume(b.mfEngine, clamped); hrFailed(hr) {
			return &media.Error{Op: "set_volume", Err: hrError("IMFMediaEngine::SetVolume", hr)}
		}
		b.stateMu.Lock()
		b.volume = clamped
		b.stateMu.Unlock()
		return nil
	})
}

func (b *windowsBackend) Muted() bool {
	b.stateMu.RLock()
	m := b.muted
	b.stateMu.RUnlock()
	return m
}

func (b *windowsBackend) SetMuted(muted bool) error {
	return b.doActor(func() error {
		if b.mfEngine == 0 {
			return media.ErrClosed
		}
		if hr := mfEngineSetMuted(b.mfEngine, boolInt32(muted)); hrFailed(hr) {
			return &media.Error{Op: "set_muted", Err: hrError("IMFMediaEngine::SetMuted", hr)}
		}
		b.stateMu.Lock()
		b.muted = muted
		b.stateMu.Unlock()
		return nil
	})
}

func (b *windowsBackend) Loop() bool {
	b.stateMu.RLock()
	l := b.loop
	b.stateMu.RUnlock()
	return l
}

func (b *windowsBackend) SetLoop(loop bool) error {
	return b.doActor(func() error {
		if b.mfEngine == 0 {
			return media.ErrClosed
		}
		if hr := mfEngineSetLoop(b.mfEngine, boolInt32(loop)); hrFailed(hr) {
			return &media.Error{Op: "set_loop", Err: hrError("IMFMediaEngine::SetLoop", hr)}
		}
		b.stateMu.Lock()
		b.loop = loop
		b.stateMu.Unlock()
		return nil
	})
}

func (b *windowsBackend) Rate() float64 {
	b.stateMu.RLock()
	r := b.rate
	b.stateMu.RUnlock()
	return r
}

func (b *windowsBackend) SetRate(rate float64) error {
	clamped := media.ClampRate(rate)
	return b.doActor(func() error {
		if b.mfEngine == 0 {
			return media.ErrClosed
		}
		_ = mfEngineSetDefaultPlaybackRate(b.mfEngine, clamped)
		if hr := mfEngineSetPlaybackRate(b.mfEngine, clamped); hrFailed(hr) {
			return &media.Error{Op: "set_rate", Err: hrError("IMFMediaEngine::SetPlaybackRate", hr)}
		}
		b.stateMu.Lock()
		b.rate = clamped
		b.stateMu.Unlock()
		return nil
	})
}

func (b *windowsBackend) Stats() media.Stats {
	b.stateMu.RLock()
	defer b.stateMu.RUnlock()

	now := time.Now()
	cutoff := now.Add(-time.Second)
	var fps float64
	if len(b.fpsTimes) > 0 {
		count := 0
		for _, ts := range b.fpsTimes {
			if ts.After(cutoff) {
				count++
			}
		}
		fps = float64(count)
	}

	return media.Stats{
		Backend:         "mediafoundation",
		ZeroCopy:        b.zeroCopy,
		HandleKind:      b.handleKind.String(),
		PixelFormat:     b.pixelFormat.String(),
		FramesPresented: b.framesPresented,
		FramesDropped:   b.framesDropped,
		CurrentFPS:      fps,
	}
}

func (b *windowsBackend) NextFrame() (gpu.ExternalTextureDesc, bool) {
	b.frameMu.Lock()
	if !b.hasPending {
		b.frameMu.Unlock()
		return gpu.ExternalTextureDesc{}, false
	}
	desc := b.pendingFrame
	b.pendingFrame = gpu.ExternalTextureDesc{}
	b.hasPending = false
	b.frameMu.Unlock()
	return desc, true
}

func (b *windowsBackend) Close() error {
	b.closeOnce.Do(func() {
		b.closed.Store(true)
		close(b.stopCh)
		<-b.doneCh
		b.clearPendingFrame()

		b.cbQueueMu.Lock()
		b.cbClosed = true
		b.cbQueueCond.Broadcast()
		b.cbQueueMu.Unlock()
	})
	return nil
}

func (b *windowsBackend) clearPendingFrame() {
	b.frameMu.Lock()
	var old gpu.ExternalTextureDesc
	had := b.hasPending
	if had {
		old = b.pendingFrame
		b.pendingFrame = gpu.ExternalTextureDesc{}
		b.hasPending = false
	}
	b.frameMu.Unlock()
	if had {
		ReleaseDesc(&old)
	}
}

func (b *windowsBackend) setState(st media.State) {
	b.stateMu.Lock()
	changed := b.state != st
	b.state = st
	b.stateMu.Unlock()
	if changed {
		b.emitState(st)
	}
}

func (b *windowsBackend) emitState(st media.State) {
	b.enqueueCB(func() {
		b.callbacks().EmitState(st)
	})
}

func (b *windowsBackend) setError(err error) {
	if err == nil {
		return
	}
	b.stateMu.Lock()
	changed := b.state != media.StateError
	b.state = media.StateError
	b.stateMu.Unlock()
	b.enqueueCB(func() {
		cb := b.callbacks()
		if changed {
			cb.EmitState(media.StateError)
		}
		cb.EmitError(err)
	})
}

func (b *windowsBackend) syncPositionLocked() {
	if b.mfEngine == 0 || b.seeking {
		return
	}
	secs := mfEngineGetCurrentTime(b.mfEngine)
	if math.IsNaN(secs) || math.IsInf(secs, 0) || secs < 0 {
		return
	}
	pos := time.Duration(secs * float64(time.Second))
	b.stateMu.Lock()
	if b.duration > 0 && pos > b.duration {
		pos = b.duration
	}
	b.position = pos
	b.stateMu.Unlock()
}

func (b *windowsBackend) refreshMetadataLocked() media.Metadata {
	meta := media.Metadata{
		HasVideo:   mfEngineHasVideo(b.mfEngine) != 0,
		HasAudio:   mfEngineHasAudio(b.mfEngine) != 0,
		ColorSpace: media.ColorSpaceBT709,
		Range:      media.ColorRangeLimited,
	}
	if meta.HasVideo {
		var w, h uint32
		if !hrFailed(mfEngineGetNativeVideoSize(b.mfEngine, &w, &h)) {
			meta.Width = int(w)
			meta.Height = int(h)
		}
	}
	durSecs := mfEngineGetDuration(b.mfEngine)
	if !math.IsNaN(durSecs) && !math.IsInf(durSecs, 0) && durSecs > 0 {
		meta.Duration = time.Duration(durSecs * float64(time.Second))
	}
	readStreamMetadata(b.mfEngineEx, &meta)

	b.stateMu.Lock()
	b.meta = meta
	b.duration = meta.Duration
	b.stateMu.Unlock()
	return meta
}

func (b *windowsBackend) handleMFEventLocked(evt mfEventMsg) {
	if b.mfEngine == 0 {
		return
	}
	b.stateMu.RLock()
	hasSrc := b.hasSource
	curState := b.state
	b.stateMu.RUnlock()
	if !hasSrc || curState == media.StateError || curState == media.StateIdle {
		return
	}
	switch evt.event {
	case mfEventLoadStart:
		b.loadStarted = true

	case mfEventLoadedMetadata:
		meta := b.refreshMetadataLocked()
		firstReady := !b.metadataReady
		b.metadataReady = true
		nextState := media.StateReady
		if b.opts.AutoPlay || mfEngineIsPaused(b.mfEngine) == 0 {
			nextState = media.StatePlaying
		}
		b.setState(nextState)
		if firstReady {
			b.enqueueCB(func() {
				b.callbacks().EmitReady(meta)
			})
		}
		if b.opts.AutoPlay && mfEngineIsPaused(b.mfEngine) != 0 {
			_ = mfEnginePlay(b.mfEngine)
		}
		if meta.HasVideo {
			b.wantFrame = true
			b.forceTransfer = true
			b.tryDeliverFrameLocked()
		}

	case mfEventFormatChange:
		_ = b.refreshMetadataLocked()
		b.wantFrame = true
		b.forceTransfer = true
		b.tryDeliverFrameLocked()

	case mfEventDurationChange:
		durSecs := mfEngineGetDuration(b.mfEngine)
		if !math.IsNaN(durSecs) && !math.IsInf(durSecs, 0) && durSecs > 0 {
			dur := time.Duration(durSecs * float64(time.Second))
			b.stateMu.Lock()
			b.duration = dur
			b.meta.Duration = dur
			b.stateMu.Unlock()
		}

	case mfEventLoadedData, mfEventCanPlay, mfEventCanPlayThrough, mfEventFirstFrame:
		if !b.metadataReady && mfEngineGetReadyState(b.mfEngine) >= mfReadyHaveMetadata {
			meta := b.refreshMetadataLocked()
			b.metadataReady = true
			nextState := media.StateReady
			if b.opts.AutoPlay || mfEngineIsPaused(b.mfEngine) == 0 {
				nextState = media.StatePlaying
			}
			b.setState(nextState)
			b.enqueueCB(func() {
				b.callbacks().EmitReady(meta)
			})
		}
		b.wantFrame = true
		b.forceTransfer = true
		b.tryDeliverFrameLocked()

	case mfEventPlaying, mfEventPlay:
		if b.metadataReady {
			b.setState(media.StatePlaying)
		}
		b.wantFrame = true
		b.tryDeliverFrameLocked()

	case mfEventPause:
		b.syncPositionLocked()
		b.stateMu.RLock()
		cur := b.state
		b.stateMu.RUnlock()
		if b.metadataReady && cur != media.StateEnded && cur != media.StateError {
			b.setState(media.StatePaused)
		}

	case mfEventSeeked:
		b.seeking = false
		b.syncPositionLocked()
		b.wantFrame = true
		b.forceTransfer = true
		b.graceUntil = time.Now().Add(winSeekGraceWindow)
		b.tryDeliverFrameLocked()

	case mfEventTimeUpdate:
		b.syncPositionLocked()

	case mfEventEnded:
		b.stateMu.RLock()
		loop := b.loop
		dur := b.duration
		b.stateMu.RUnlock()
		if loop {
			_ = mfEngineSetCurrentTime(b.mfEngine, 0)
			_ = mfEnginePlay(b.mfEngine)
			b.stateMu.Lock()
			b.position = 0
			b.stateMu.Unlock()
			b.setState(media.StatePlaying)
			b.wantFrame = true
			b.forceTransfer = true
			return
		}
		b.stateMu.Lock()
		if dur > 0 {
			b.position = dur
		}
		b.stateMu.Unlock()
		b.setState(media.StateEnded)
		b.enqueueCB(func() {
			b.callbacks().EmitEnded()
		})

	case mfEventError, mfEventStreamError:
		err := b.readMFErrorLocked(evt.param1, evt.param2)
		b.setError(err)

	case mfEventAbort, mfEventEmptied:
		// If loading failed into NETWORK_NO_SOURCE or left an IMFMediaError, surface it.
		b.checkPendingErrorLocked()
	}
}

func (b *windowsBackend) checkPendingErrorLocked() {
	if b.mfEngine == 0 {
		return
	}
	b.stateMu.RLock()
	st := b.state
	b.stateMu.RUnlock()
	if st == media.StateError || st == media.StateIdle {
		return
	}
	var errObj uintptr
	if !hrFailed(mfEngineGetError(b.mfEngine, &errObj)) && errObj != 0 {
		code := mfErrGetCode(errObj)
		extHR := mfErrGetExtendedCode(errObj)
		comRelease(errObj)
		if code != mfErrNoError {
			b.setError(b.formatMFError(code, extHR))
			return
		}
	}
	if st == media.StateLoading && b.loadStarted && mfEngineGetNetworkState(b.mfEngine) == mfNetworkNoSource {
		b.setError(&media.Error{
			Op:     "decode",
			Source: b.currentSource,
			Err:    fmt.Errorf("%w: Media Foundation reported NETWORK_NO_SOURCE", media.ErrInvalidSource),
		})
	}
}

func (b *windowsBackend) readMFErrorLocked(param1 uintptr, param2 uint32) error {
	code := uint16(param1)
	extHR := uintptr(param2)
	var errObj uintptr
	if b.mfEngine != 0 && !hrFailed(mfEngineGetError(b.mfEngine, &errObj)) && errObj != 0 {
		code = mfErrGetCode(errObj)
		extHR = mfErrGetExtendedCode(errObj)
		comRelease(errObj)
	}
	return b.formatMFError(code, extHR)
}

func (b *windowsBackend) formatMFError(code uint16, extHR uintptr) error {
	base := media.ErrDecode
	switch code {
	case mfErrSrcNotSupported:
		base = media.ErrInvalidSource
	case mfErrNoError:
		base = media.ErrDecode
	}
	return &media.Error{
		Op:     "decode",
		Source: b.currentSource,
		Err:    fmt.Errorf("%w: Media Foundation error code=%d HRESULT=%#08x", base, code, uint32(extHR)),
	}
}

func (b *windowsBackend) tickLocked() {
	if b.mfEngine == 0 {
		return
	}
	b.stateMu.RLock()
	hasSrc := b.hasSource
	st := b.state
	hasVideo := b.meta.HasVideo
	b.stateMu.RUnlock()

	if !hasSrc || st == media.StateError || st == media.StateIdle {
		return
	}
	if st == media.StateLoading {
		b.checkPendingErrorLocked()
	}
	if st == media.StatePlaying {
		b.syncPositionLocked()
	}
	if !hasVideo && b.metadataReady {
		return
	}
	if st == media.StatePlaying || b.wantFrame || b.forceTransfer || (!b.graceUntil.IsZero() && time.Now().Before(b.graceUntil)) {
		b.tryDeliverFrameLocked()
	}
}

func (b *windowsBackend) tryDeliverFrameLocked() {
	if b.mfEngine == 0 {
		return
	}
	// Always pump OnVideoStreamTick first: Media Foundation in frame-server mode
	// requires OnVideoStreamTick calls to complete paused seeks and fire SEEKED.
	var pts int64
	hr := mfEngineOnVideoStreamTick(b.mfEngine, &pts)
	if b.seeking {
		if mfEngineIsSeeking(b.mfEngine) == 0 {
			b.seeking = false
			b.syncPositionLocked()
		} else if !b.graceUntil.IsZero() && time.Now().Before(b.graceUntil) {
			return
		} else {
			b.seeking = false
		}
	}
	if hr != hrOK {
		// S_FALSE (1) means no new video frame ready at this tick.
		return
	}
	if pts == b.lastPTS && !b.forceTransfer {
		return
	}

	var w, h uint32
	if hrFailed(mfEngineGetNativeVideoSize(b.mfEngine, &w, &h)) || w == 0 || h == 0 {
		b.stateMu.RLock()
		w = uint32(b.meta.Width)
		h = uint32(b.meta.Height)
		b.stateMu.RUnlock()
		if w == 0 || h == 0 {
			return
		}
	}
	width, height := int(w), int(h)

	var (
		desc gpu.ExternalTextureDesc
		ok   bool
	)
	if b.useZeroCopy && b.sharedFence != nil && b.d3dCtx4 != 0 {
		var status winTransferStatus
		desc, status = b.transferZeroCopyLocked(width, height)
		switch status {
		case winTransferOK:
			ok = true
		case winTransferDropped:
			// All zero-copy ring slots are currently in flight (backpressure).
			// Drop this tick without downgrading to CPU staging.
			return
		}
	}
	if !ok && b.opts.HardwareDecode != media.HardwareDecodeRequired {
		desc, ok = b.transferStagingLocked(width, height)
	}
	if !ok {
		return
	}

	b.lastPTS = pts
	b.wantFrame = false
	b.forceTransfer = false
	b.syncPositionLocked()

	now := time.Now()
	b.stateMu.Lock()
	b.meta.Width = width
	b.meta.Height = height
	b.meta.HasVideo = true
	b.zeroCopy = desc.Kind == gpu.ExternalHandleDXGIShared
	b.handleKind = desc.Kind
	b.pixelFormat = desc.Format
	b.framesPresented++
	cutoff := now.Add(-time.Second)
	kept := b.fpsTimes[:0]
	for _, ts := range b.fpsTimes {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	b.fpsTimes = append(kept, now)
	b.stateMu.Unlock()

	var dropped gpu.ExternalTextureDesc
	hadOld := false
	b.frameMu.Lock()
	if b.hasPending {
		dropped = b.pendingFrame
		hadOld = true
	}
	b.pendingFrame = desc
	b.hasPending = true
	b.frameMu.Unlock()

	if hadOld {
		ReleaseDesc(&dropped)
		b.stateMu.Lock()
		b.framesDropped++
		b.stateMu.Unlock()
	}

	b.enqueueFrameCB()
}

func (b *windowsBackend) ensureRingLocked(w, h int) error {
	wantFmt := uint32(dxgiFormatNV12)
	if b.nv12Rejected || b.engineOutFmt == dxgiFormatB8G8R8A8Unorm || w%2 != 0 || h%2 != 0 {
		wantFmt = dxgiFormatB8G8R8A8Unorm
	}
	if b.ring != nil && b.ring.width == w && b.ring.height == h && b.ring.dxgiFmt == wantFmt {
		return nil
	}
	if b.ring != nil {
		b.ring.close()
		b.ring = nil
	}
	ring, err := newWinTexRing(b.d3dDev, w, h, wantFmt)
	if err != nil && wantFmt == dxgiFormatNV12 {
		b.nv12Rejected = true
		ring, err = newWinTexRing(b.d3dDev, w, h, dxgiFormatB8G8R8A8Unorm)
	}
	if err != nil {
		return err
	}
	b.ring = ring
	return nil
}

type winTransferStatus uint8

const (
	winTransferFallback winTransferStatus = iota
	winTransferOK
	winTransferDropped
)

func (b *windowsBackend) transferZeroCopyLocked(w, h int) (gpu.ExternalTextureDesc, winTransferStatus) {
	if err := b.ensureRingLocked(w, h); err != nil {
		// Shared texture allocation failed; downgrade to staging fallback if allowed.
		if b.opts.HardwareDecode != media.HardwareDecodeRequired {
			b.useZeroCopy = false
		}
		return gpu.ExternalTextureDesc{}, winTransferFallback
	}

	slot, slotIdx := b.ring.acquireSlot()
	if slot == nil {
		b.stateMu.Lock()
		b.framesDropped++
		b.stateMu.Unlock()
		return gpu.ExternalTextureDesc{}, winTransferDropped
	}

	srcRect := mfVideoNormalizedRect{Left: 0, Top: 0, Right: 1, Bottom: 1}
	dstRect := winRect{Left: 0, Top: 0, Right: int32(w), Bottom: int32(h)}
	border := mfARGB{B: 0, G: 0, R: 0, A: 255}

	hr := mfEngineTransferVideoFrame(b.mfEngine, slot.tex, &srcRect, &dstRect, &border)
	if hrFailed(hr) && b.ring.dxgiFmt == dxgiFormatNV12 {
		// Active driver/MF pipeline requires BGRA for TransferVideoFrame.
		b.nv12Rejected = true
		if err := b.ensureRingLocked(w, h); err != nil {
			return gpu.ExternalTextureDesc{}, winTransferFallback
		}
		slot, slotIdx = b.ring.acquireSlot()
		if slot == nil {
			b.stateMu.Lock()
			b.framesDropped++
			b.stateMu.Unlock()
			return gpu.ExternalTextureDesc{}, winTransferDropped
		}
		hr = mfEngineTransferVideoFrame(b.mfEngine, slot.tex, &srcRect, &dstRect, &border)
	}
	if hrFailed(hr) {
		return gpu.ExternalTextureDesc{}, winTransferFallback
	}

	fence := b.sharedFence
	sigVal := fence.val.Add(1)
	if hr := d3d11Ctx4Signal(b.d3dCtx4, fence.fence, sigVal); hrFailed(hr) {
		return gpu.ExternalTextureDesc{}, winTransferFallback
	}
	// Flush D3D11 immediate context so the GPU command buffer containing
	// TransferVideoFrame + Signal is submitted before D3D12 waits on the fence.
	d3d11CtxFlush(b.d3dCtx)

	b.ring.lastSlot = slotIdx
	slot.inFlight.Store(true)
	slot.addRef()
	fence.addRef()

	b.stateMu.RLock()
	cs := ToGPUColorSpace(b.meta.ColorSpace)
	rng := ToGPUColorRange(b.meta.Range)
	b.stateMu.RUnlock()

	desc := gpu.ExternalTextureDesc{
		Kind:        gpu.ExternalHandleDXGIShared,
		Width:       w,
		Height:      h,
		Format:      b.ring.gpuFmt,
		ColorSpace:  cs,
		Range:       rng,
		BackendHint: gpu.BackendD3D12,
		Handle:      slot.ntHandle,
		AuxHandle:   slot.auxID,
		SyncFence:   fence.ntHandle,
		SyncValue:   sigVal,
		OnRelease: OnceRelease(func() {
			slot.inFlight.Store(false)
			slot.release()
			fence.release()
		}),
	}
	return desc, winTransferOK
}

func (b *windowsBackend) ensureStagingLocked(w, h int) error {
	wantFmt := uint32(dxgiFormatB8G8R8A8Unorm)
	if b.staging != nil && b.staging.width == w && b.staging.height == h && b.staging.dxgiFmt == wantFmt {
		return nil
	}
	if b.staging != nil {
		b.staging.close()
		b.staging = nil
	}
	st, err := newWinStagingSurface(b.d3dDev, w, h, wantFmt)
	if err != nil {
		return err
	}
	b.staging = st
	return nil
}

func (b *windowsBackend) transferStagingLocked(w, h int) (gpu.ExternalTextureDesc, bool) {
	if err := b.ensureStagingLocked(w, h); err != nil {
		return gpu.ExternalTextureDesc{}, false
	}
	srcRect := mfVideoNormalizedRect{Left: 0, Top: 0, Right: 1, Bottom: 1}
	dstRect := winRect{Left: 0, Top: 0, Right: int32(w), Bottom: int32(h)}
	border := mfARGB{B: 0, G: 0, R: 0, A: 255}

	if hr := mfEngineTransferVideoFrame(b.mfEngine, b.staging.renderTex, &srcRect, &dstRect, &border); hrFailed(hr) {
		return gpu.ExternalTextureDesc{}, false
	}
	d3d11CtxCopyResource(b.d3dCtx, b.staging.stagingTex, b.staging.renderTex)

	var mapped d3d11MappedSubresource
	if hr := d3d11CtxMap(b.d3dCtx, b.staging.stagingTex, 0, d3d11MapRead, 0, &mapped); hrFailed(hr) || mapped.Data == 0 {
		return gpu.ExternalTextureDesc{}, false
	}
	defer d3d11CtxUnmap(b.d3dCtx, b.staging.stagingTex, 0)

	rowBytes := w * 4
	pix := make([]byte, rowBytes*h)
	pitch := int(mapped.RowPitch)
	if pitch < rowBytes {
		return gpu.ExternalTextureDesc{}, false
	}
	srcSlice := unsafe.Slice((*byte)(nativePtr(mapped.Data)), pitch*h)
	for y := range h {
		copy(pix[y*rowBytes:(y+1)*rowBytes], srcSlice[y*pitch:y*pitch+rowBytes])
	}

	b.stateMu.RLock()
	cs := ToGPUColorSpace(b.meta.ColorSpace)
	rng := ToGPUColorRange(b.meta.Range)
	b.stateMu.RUnlock()

	return gpu.ExternalTextureDesc{
		Kind:       gpu.ExternalHandleSoftwareBuffer,
		Width:      w,
		Height:     h,
		Format:     gpu.TexFormatBGRA8Premul,
		ColorSpace: cs,
		Range:      rng,
		CPUPixels:  pix,
		CPUStride:  rowBytes,
		OnRelease:  OnceRelease(func() {}),
	}, true
}
