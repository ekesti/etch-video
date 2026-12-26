//go:build windows && (amd64 || arm64)

//go:generate go run ekesti.dev/c0/cmd/c0 -prefix c0_windows -targets windows/amd64,windows/arm64

package engine

import (
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"structs"
	"sync"
	"sync/atomic"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"

	"ekesti.dev/etch-video/media"
)

// System DLLs loaded strictly from System32 via windows.NewLazySystemDLL.
var (
	modOle32    = windows.NewLazySystemDLL("ole32.dll")
	modOleAut32 = windows.NewLazySystemDLL("oleaut32.dll")
	modMFPlat   = windows.NewLazySystemDLL("mfplat.dll")
	modD3D11    = windows.NewLazySystemDLL("d3d11.dll")

	procCoInitializeEx    = modOle32.NewProc("CoInitializeEx")
	procCoUninitialize    = modOle32.NewProc("CoUninitialize")
	procCoCreateInstance  = modOle32.NewProc("CoCreateInstance")
	procPropVariantClear  = modOle32.NewProc("PropVariantClear")
	procSysAllocString    = modOleAut32.NewProc("SysAllocString")
	procSysFreeString     = modOleAut32.NewProc("SysFreeString")
	procMFStartup         = modMFPlat.NewProc("MFStartup")
	procMFShutdown        = modMFPlat.NewProc("MFShutdown")
	procMFCreateAttrs     = modMFPlat.NewProc("MFCreateAttributes")
	procMFCreateDXGIMgr   = modMFPlat.NewProc("MFCreateDXGIDeviceManager")
	procD3D11CreateDevice = modD3D11.NewProc("D3D11CreateDevice")
)

// Win32 / COM / Media Foundation / D3D11 constants verified against Windows SDK 10.0.22621.0.
const (
	hrOK                = 0x00000000
	hrFalse             = 0x00000001
	hrNoInterface       = 0x80004002 // E_NOINTERFACE
	hrPointer           = 0x80004003 // E_POINTER
	hrFail              = 0x80004005 // E_FAIL
	hrRPCChangedMode    = 0x80010106 // RPC_E_CHANGED_MODE
	coinitMultithreaded = 0x0
	clsctxInprocServer  = 0x1
	genericAll          = 0x10000000
	mfSDKVersion        = 0x0002
	mfAPIVersion        = 0x0070
	mfVersion           = (mfSDKVersion << 16) | mfAPIVersion
	mfStartupNoSocket   = 0x1

	// MF_MEDIA_ENGINE_CREATEFLAGS
	mfMediaEngineAudioOnly = 0x1

	// MF_MEDIA_ENGINE_EVENT
	mfEventLoadStart      = 1
	mfEventProgress       = 2
	mfEventAbort          = 4
	mfEventError          = 5
	mfEventEmptied        = 6
	mfEventStalled        = 7
	mfEventPlay           = 8
	mfEventPause          = 9
	mfEventLoadedMetadata = 10
	mfEventLoadedData     = 11
	mfEventWaiting        = 12
	mfEventPlaying        = 13
	mfEventCanPlay        = 14
	mfEventCanPlayThrough = 15
	mfEventSeeking        = 16
	mfEventSeeked         = 17
	mfEventTimeUpdate     = 18
	mfEventEnded          = 19
	mfEventRateChange     = 20
	mfEventDurationChange = 21
	mfEventVolumeChange   = 22
	mfEventFormatChange   = 1000
	mfEventFirstFrame     = 1009
	mfEventResourceLost   = 1012
	mfEventStreamError    = 1014

	// MF_MEDIA_ENGINE_ERR
	mfErrNoError         = 0
	mfErrAborted         = 1
	mfErrNetwork         = 2
	mfErrDecode          = 3
	mfErrSrcNotSupported = 4
	mfErrEncrypted       = 5

	// MF_MEDIA_ENGINE_NETWORK
	mfNetworkEmpty    = 0
	mfNetworkIdle     = 1
	mfNetworkLoading  = 2
	mfNetworkNoSource = 3

	// MF_MEDIA_ENGINE_READY
	mfReadyHaveNothing     = 0
	mfReadyHaveMetadata    = 1
	mfReadyHaveCurrentData = 2
	mfReadyHaveFutureData  = 3
	mfReadyHaveEnoughData  = 4

	// MFVideoTransferMatrix
	mfTransferMatrixBT709    = 1
	mfTransferMatrixBT601    = 2
	mfTransferMatrixBT202010 = 4
	mfTransferMatrixBT202012 = 5

	// MFNominalRange
	mfNominalRange0to255  = 1
	mfNominalRange16to235 = 2

	// PROPVARIANT VT tags
	vtEmpty = 0
	vtUI4   = 19
	vtUI8   = 21
	vtCLSID = 72

	// D3D11 / DXGI constants
	d3dDriverTypeHardware = 1
	d3dDriverTypeWarp     = 5
	d3dFeatureLevel11_0   = 0xb000
	d3dFeatureLevel11_1   = 0xb100
	d3d11SDKVersion       = 7

	d3d11CreateDeviceBGRASupport  = 0x20
	d3d11CreateDeviceVideoSupport = 0x800

	d3d11UsageDefault = 0
	d3d11UsageStaging = 3

	d3d11BindShaderResource = 0x8
	d3d11BindRenderTarget   = 0x20

	d3d11CPUAccessRead = 0x20000

	d3d11ResourceMiscShared         = 0x2
	d3d11ResourceMiscSharedNTHandle = 0x800

	d3d11MapRead         = 1
	d3d11FenceFlagShared = 0x2

	dxgiSharedResourceRead  = 0x80000000
	dxgiSharedResourceWrite = 0x1

	dxgiFormatR8G8B8A8Unorm = 28
	dxgiFormatB8G8R8A8Unorm = 87
	dxgiFormatNV12          = 103
)

// Win32 / Media Foundation / D3D11 ABI structs with HostLayout for c0 lowering.

type comGUID struct {
	_     structs.HostLayout
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

type winRect struct {
	_                        structs.HostLayout
	Left, Top, Right, Bottom int32
}

type mfVideoNormalizedRect struct {
	_                        structs.HostLayout
	Left, Top, Right, Bottom float32
}

type mfARGB struct {
	_          structs.HostLayout
	B, G, R, A uint8
}

// propVariant matches 64-bit Win32 PROPVARIANT (24 bytes).
type propVariant struct {
	_         structs.HostLayout
	VT        uint16
	Reserved1 uint16
	Reserved2 uint16
	Reserved3 uint16
	Val       uint64
	Extra     uint64
}

type dxgiSampleDesc struct {
	_       structs.HostLayout
	Count   uint32
	Quality uint32
}

type d3d11Texture2DDesc struct {
	_              structs.HostLayout
	Width          uint32
	Height         uint32
	MipLevels      uint32
	ArraySize      uint32
	Format         uint32
	SampleDesc     dxgiSampleDesc
	Usage          uint32
	BindFlags      uint32
	CPUAccessFlags uint32
	MiscFlags      uint32
}

type d3d11MappedSubresource struct {
	_          structs.HostLayout
	Data       uintptr
	RowPitch   uint32
	DepthPitch uint32
}

type dxgiAdapterDesc struct {
	_                     structs.HostLayout
	Description           [128]uint16
	VendorID              uint32
	DeviceID              uint32
	SubSysID              uint32
	Revision              uint32
	DedicatedVideoMemory  uintptr
	DedicatedSystemMemory uintptr
	SharedSystemMemory    uintptr
	AdapterLUIDLow        uint32
	AdapterLUIDHigh       int32
}

// Leaf Win32 / OLE / MF / D3D11 DLL functions.
//
//c0:c noreenter
type winVideoLeafProcs interface {
	//c0:fn procCoInitializeEx.Addr()
	winCoInitializeEx(reserved uintptr, coInit uint32) uintptr
	//c0:fn procCoUninitialize.Addr()
	winCoUninitialize()
	//c0:fn procPropVariantClear.Addr()
	winPropVariantClear(pv *propVariant) uintptr
	//c0:fn procSysAllocString.Addr()
	winSysAllocString(psz *uint16) uintptr
	//c0:fn procSysFreeString.Addr()
	winSysFreeString(bstr uintptr)
	//c0:fn procMFStartup.Addr()
	winMFStartup(version, flags uint32) uintptr
	//c0:fn procMFShutdown.Addr()
	winMFShutdown() uintptr
	//c0:fn procMFCreateAttrs.Addr()
	winMFCreateAttributes(out *uintptr, initSize uint32) uintptr
	//c0:fn procMFCreateDXGIMgr.Addr()
	winMFCreateDXGIDeviceManager(resetToken *uint32, out *uintptr) uintptr
}

// Reentrant Win32 / COM / D3D11 DLL functions.
//
//c0:c
type winVideoReentrantProcs interface {
	//c0:fn procCoCreateInstance.Addr()
	winCoCreateInstance(rclsid *comGUID, outer uintptr, clsCtx uint32, riid *comGUID, out *uintptr) uintptr
	//c0:fn procD3D11CreateDevice.Addr()
	winD3D11CreateDevice(adapter uintptr, driverType uint32, software uintptr, flags uint32, featureLevels *uint32, numLevels uint32, sdkVersion uint32, outDevice *uintptr, outFeatureLevel *uint32, outContext *uintptr) uintptr
}

// COM vtable calls generated by c0.
// Every vtable slot index is verified against Windows SDK 10.0.22621.0 headers.
//
//c0:com
type winVideoCOM interface {
	// IUnknown
	//c0:slot 0
	comQI(self uintptr, riid *comGUID, out *uintptr) uintptr
	//c0:slot 1
	comAddRefRaw(self uintptr) uint32
	//c0:slot 2
	comReleaseRaw(self uintptr) uint32

	// IMFAttributes (mfobjects.h)
	//c0:slot 21
	mfAttrSetUINT32(self uintptr, key *comGUID, val uint32) uintptr
	//c0:slot 27
	mfAttrSetUnknown(self uintptr, key *comGUID, unk uintptr) uintptr

	// IMFDXGIDeviceManager (mfobjects.h)
	//c0:slot 7
	mfDXGIMgrResetDevice(self uintptr, unkDevice uintptr, resetToken uint32) uintptr

	// IMFMediaEngineClassFactory (mfmediaengine.h)
	//c0:slot 3
	mfFactoryCreateInstance(self uintptr, flags uint32, attr uintptr, outPlayer *uintptr) uintptr

	// IMFMediaError (mfmediaengine.h)
	//c0:slot 3
	mfErrGetCode(self uintptr) uint16
	//c0:slot 4
	mfErrGetExtendedCode(self uintptr) uintptr

	// IMFMediaEngine (mfmediaengine.h)
	//c0:slot 3
	mfEngineGetError(self uintptr, outErr *uintptr) uintptr
	//c0:slot 6
	mfEngineSetSource(self uintptr, bstrURL uintptr) uintptr
	//c0:slot 8
	mfEngineGetNetworkState(self uintptr) uint16
	//c0:slot 12
	mfEngineLoad(self uintptr) uintptr
	//c0:slot 14
	mfEngineGetReadyState(self uintptr) uint16
	//c0:slot 15
	mfEngineIsSeeking(self uintptr) int32
	//c0:slot 16
	mfEngineGetCurrentTime(self uintptr) float64
	//c0:slot 17
	mfEngineSetCurrentTime(self uintptr, seekTime float64) uintptr
	//c0:slot 19
	mfEngineGetDuration(self uintptr) float64
	//c0:slot 20
	mfEngineIsPaused(self uintptr) int32
	//c0:slot 22
	mfEngineSetDefaultPlaybackRate(self uintptr, rate float64) uintptr
	//c0:slot 23
	mfEngineGetPlaybackRate(self uintptr) float64
	//c0:slot 24
	mfEngineSetPlaybackRate(self uintptr, rate float64) uintptr
	//c0:slot 27
	mfEngineIsEnded(self uintptr) int32
	//c0:slot 29
	mfEngineSetAutoPlay(self uintptr, autoPlay int32) uintptr
	//c0:slot 31
	mfEngineSetLoop(self uintptr, loop int32) uintptr
	//c0:slot 32
	mfEnginePlay(self uintptr) uintptr
	//c0:slot 33
	mfEnginePause(self uintptr) uintptr
	//c0:slot 35
	mfEngineSetMuted(self uintptr, muted int32) uintptr
	//c0:slot 37
	mfEngineSetVolume(self uintptr, volume float64) uintptr
	//c0:slot 38
	mfEngineHasVideo(self uintptr) int32
	//c0:slot 39
	mfEngineHasAudio(self uintptr) int32
	//c0:slot 40
	mfEngineGetNativeVideoSize(self uintptr, cx, cy *uint32) uintptr
	//c0:slot 42
	mfEngineShutdown(self uintptr) uintptr
	//c0:slot 43
	mfEngineTransferVideoFrame(self uintptr, dstSurf uintptr, src *mfVideoNormalizedRect, dst *winRect, border *mfARGB) uintptr
	//c0:slot 44
	mfEngineOnVideoStreamTick(self uintptr, pts *int64) uintptr

	// IMFMediaEngineEx (mfmediaengine.h)
	//c0:slot 54
	mfEngineExGetNumberOfStreams(self uintptr, count *uint32) uintptr
	//c0:slot 55
	mfEngineExGetStreamAttribute(self uintptr, streamIdx uint32, guidAttr *comGUID, pv *propVariant) uintptr

	// ID3D11Device / ID3D11Device5 (d3d11.h / d3d11_4.h)
	//c0:slot 5
	d3d11CreateTexture2D(self uintptr, desc *d3d11Texture2DDesc, initData uintptr, outTex *uintptr) uintptr
	//c0:slot 29
	d3d11CheckFormatSupport(self uintptr, format uint32, outSupport *uint32) uintptr
	//c0:slot 48
	d3d11Device5OpenSharedResource1(self uintptr, hResource uintptr, riid *comGUID, outRes *uintptr) uintptr
	//c0:slot 67
	d3d11Device5OpenSharedFence(self uintptr, hFence uintptr, riid *comGUID, outFence *uintptr) uintptr
	//c0:slot 68
	d3d11Device5CreateFence(self uintptr, initVal uint64, flags uint32, riid *comGUID, outFence *uintptr) uintptr

	// ID3D11DeviceContext / ID3D11DeviceContext4 (d3d11.h / d3d11_4.h)
	//c0:slot 14
	d3d11CtxMap(self uintptr, res uintptr, subres uint32, mapType uint32, mapFlags uint32, outMapped *d3d11MappedSubresource) uintptr
	//c0:slot 15
	d3d11CtxUnmap(self uintptr, res uintptr, subres uint32)
	//c0:slot 47
	d3d11CtxCopyResource(self uintptr, dst, src uintptr)
	//c0:slot 111
	d3d11CtxFlush(self uintptr)
	//c0:slot 147
	d3d11Ctx4Signal(self uintptr, fence uintptr, val uint64) uintptr

	// ID3D11Fence (d3d11_3.h)
	//c0:slot 7
	d3d11FenceCreateSharedHandle(self uintptr, secAttrs uintptr, access uint32, name uintptr, outHandle *uintptr) uintptr
	//c0:slot 8
	d3d11FenceGetCompletedValue(self uintptr) uint64

	// ID3D11Multithread (d3d11_4.h)
	//c0:slot 5
	d3d11MultithreadSetProtected(self uintptr, protect int32) int32

	// IDXGIResource1 (dxgi1_2.h)
	//c0:slot 13
	dxgiRes1CreateSharedHandle(self uintptr, secAttrs uintptr, access uint32, name uintptr, outHandle *uintptr) uintptr

	// IDXGIDevice / IDXGIAdapter (dxgi.h)
	//c0:slot 7
	dxgiDeviceGetAdapter(self uintptr, outAdapter *uintptr) uintptr
	//c0:slot 8
	dxgiAdapterGetDesc(self uintptr, outDesc *dxgiAdapterDesc) uintptr
}

// COM callback entry points for IMFMediaEngineNotify generated by c0.

//c0:callback conv=com target=mfNotifyQIImpl
type mfNotifyQICB func(this, riid, out uintptr) uintptr

//c0:callback conv=com target=mfNotifyAddRefImpl
type mfNotifyAddRefCB func(this uintptr) uintptr

//c0:callback conv=com target=mfNotifyReleaseImpl
type mfNotifyReleaseCB func(this uintptr) uintptr

//c0:callback conv=com target=mfNotifyEventNotifyImpl
type mfNotifyEventNotifyCB func(this uintptr, event uint32, param1 uintptr, param2 uint32) uintptr

func parseGUID(s string) comGUID {
	hexStr := strings.ReplaceAll(s, "-", "")
	if len(hexStr) != 32 {
		panic("etch-video: invalid GUID: " + s)
	}
	u32 := func(a, b int) uint32 {
		v, err := strconv.ParseUint(hexStr[a:b], 16, 32)
		if err != nil {
			panic("etch-video: invalid GUID: " + s)
		}
		return uint32(v)
	}
	u16 := func(a, b int) uint16 {
		v, err := strconv.ParseUint(hexStr[a:b], 16, 16)
		if err != nil {
			panic("etch-video: invalid GUID: " + s)
		}
		return uint16(v)
	}
	var g comGUID
	g.Data1 = u32(0, 8)
	g.Data2 = u16(8, 12)
	g.Data3 = u16(12, 16)
	for i := range 8 {
		v, err := strconv.ParseUint(hexStr[16+i*2:18+i*2], 16, 8)
		if err != nil {
			panic("etch-video: invalid GUID: " + s)
		}
		g.Data4[i] = byte(v)
	}
	return g
}

// Verified COM CLSIDs, IIDs, and Media Foundation attribute GUIDs.
var (
	iidIUnknown                    = parseGUID("00000000-0000-0000-c000-000000000046")
	clsidMFMediaEngineClassFactory = parseGUID("b44392da-499b-446b-a4cb-005fead0e6d5")
	iidIMFMediaEngineClassFactory  = parseGUID("4d645ace-26aa-4688-9be1-df3516990b93")
	iidIMFMediaEngineNotify        = parseGUID("fee7c112-e776-42b5-9bbf-0048524e2bd5")
	iidIMFMediaEngineEx            = parseGUID("83015ead-b1e6-40d0-a98a-37145ffe1ad1")

	mfAttrCallback          = parseGUID("c60381b8-83a4-41f8-a3d0-de05076849a9")
	mfAttrDXGIManager       = parseGUID("065702da-1094-486d-8617-ee7cc4ee4648")
	mfAttrVideoOutputFormat = parseGUID("5066893c-8cf9-42bc-8b8a-472212e52726")
	mfAttrSynchronousClose  = parseGUID("c3c2e12f-7e0e-4e43-b91c-dc992ccdfa5e")

	mfMTSubtype           = parseGUID("f7e34c9a-42e8-4714-b74b-cb29d72c35e5")
	mfMTFrameRate         = parseGUID("c459a2e8-3d2c-4e44-b132-fee5156c7bb0")
	mfMTYUVMatrix         = parseGUID("3e23d450-2c75-4d25-a00e-b91670d12327")
	mfMTVideoNominalRange = parseGUID("c21b8ee5-b956-4071-8daf-325edf5cab11")
	mfMTVideoRotation     = parseGUID("c380465d-2271-428c-9b83-ecea3b4a85c1")

	// Well-known MF video codec subtype GUIDs (FourCC + MF base GUID).
	mfVideoFormatH264 = parseGUID("34363248-0000-0010-8000-00aa00389b71")
	mfVideoFormatHEVC = parseGUID("43564548-0000-0010-8000-00aa00389b71")
	mfVideoFormatH265 = parseGUID("35363248-0000-0010-8000-00aa00389b71")
	mfVideoFormatVP90 = parseGUID("30395056-0000-0010-8000-00aa00389b71")
	mfVideoFormatVP80 = parseGUID("30385056-0000-0010-8000-00aa00389b71")
	mfVideoFormatAV01 = parseGUID("31305641-0000-0010-8000-00aa00389b71")
	mfVideoFormatWMV3 = parseGUID("33564d57-0000-0010-8000-00aa00389b71")
	mfVideoFormatMP4V = parseGUID("5634504d-0000-0010-8000-00aa00389b71")
	mfVideoFormatMJPG = parseGUID("47504a4d-0000-0010-8000-00aa00389b71")
	mfVideoFormatNV12 = parseGUID("3231564e-0000-0010-8000-00aa00389b71")

	iidID3D11Device5        = parseGUID("8ffde202-a0e7-45df-9e01-e837801b5ea0")
	iidID3D11DeviceContext4 = parseGUID("917600da-f58c-4c33-98d8-3e15b390fa24")
	iidID3D11Fence          = parseGUID("affde9d1-1df7-4bb7-8a34-0f46251dab80")
	iidID3D11Multithread    = parseGUID("9b7e4e00-342c-4106-a19f-4f2704f689f0")
	iidIDXGIResource1       = parseGUID("30961379-4609-4a41-998e-54fe567ee0c1")
	iidIDXGIDevice          = parseGUID("54ec77fa-1377-44e6-8c32-88fd5f44c84c")
)

func nativePtr(p uintptr) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&p))
}

func hrFailed(hr uintptr) bool { return int32(uint32(hr)) < 0 }

func hrError(op string, hr uintptr) error {
	return fmt.Errorf("%s failed (HRESULT %#08x)", op, uint32(hr))
}

func boolInt32(b bool) int32 {
	if b {
		return 1
	}
	return 0
}

func comAddRef(obj uintptr) {
	if obj != 0 {
		comAddRefRaw(obj)
	}
}

func comRelease(obj uintptr) {
	if obj != 0 {
		comReleaseRaw(obj)
	}
}

func comQueryInterface(obj uintptr, iid *comGUID) uintptr {
	if obj == 0 {
		return 0
	}
	var out uintptr
	if hrFailed(comQI(obj, iid, &out)) {
		return 0
	}
	return out
}

func utf16z(s string) []uint16 {
	return utf16.Encode(append([]rune(s), 0))
}

func sysAllocString(s string) uintptr {
	u := utf16z(s)
	p := winSysAllocString(&u[0])
	runtime.KeepAlive(u)
	return p
}

func sysFreeString(bstr uintptr) {
	if bstr != 0 {
		winSysFreeString(bstr)
	}
}

func closeWinHandle(h uintptr) {
	if h != 0 {
		_ = windows.CloseHandle(windows.Handle(h))
	}
}

// Process-global refcounted MFStartup / MFShutdown.
var (
	mfStartupMu   sync.Mutex
	mfStartupRefs int
)

func mfAcquire() error {
	if err := modMFPlat.Load(); err != nil {
		return fmt.Errorf("%w: mfplat.dll: %v", media.ErrRuntimeMissing, err)
	}
	mfStartupMu.Lock()
	defer mfStartupMu.Unlock()
	if mfStartupRefs == 0 {
		if hr := winMFStartup(mfVersion, mfStartupNoSocket); hrFailed(hr) {
			return fmt.Errorf("%w: %v", media.ErrRuntimeMissing, hrError("MFStartup", hr))
		}
	}
	mfStartupRefs++
	return nil
}

func mfRelease() {
	mfStartupMu.Lock()
	defer mfStartupMu.Unlock()
	if mfStartupRefs <= 0 {
		return
	}
	mfStartupRefs--
	if mfStartupRefs == 0 {
		_ = winMFShutdown()
	}
}

// Refcounted COM IMFMediaEngineNotify implementation.
type mfNotifyObj struct {
	vtbl   *[4]uintptr
	refs   atomic.Int32
	pinner runtime.Pinner
	onEvt  func(event uint32, param1 uintptr, param2 uint32)
}

var (
	mfNotifyOnce sync.Once
	mfNotifyVtbl [4]uintptr
	mfNotifyMu   sync.Mutex
	mfNotifyLive = map[uintptr]*mfNotifyObj{}
)

func initMFNotifyVtbl() {
	mfNotifyOnce.Do(func() {
		mfNotifyVtbl = [4]uintptr{
			mfNotifyQICBAddr(),
			mfNotifyAddRefCBAddr(),
			mfNotifyReleaseCBAddr(),
			mfNotifyEventNotifyCBAddr(),
		}
	})
}

func mfNotifyRef(this uintptr, delta int32) int32 {
	mfNotifyMu.Lock()
	obj := mfNotifyLive[this]
	if obj == nil {
		mfNotifyMu.Unlock()
		return 0
	}
	refs := obj.refs.Add(delta)
	if refs <= 0 {
		delete(mfNotifyLive, this)
		mfNotifyMu.Unlock()
		obj.pinner.Unpin()
		return 0
	}
	mfNotifyMu.Unlock()
	return refs
}

func mfNotifyQIImpl(this, riid, out uintptr) uintptr {
	if out == 0 {
		return hrPointer
	}
	if riid == 0 {
		*(*uintptr)(nativePtr(out)) = 0
		return hrPointer
	}
	iid := *(*comGUID)(nativePtr(riid))
	if iid != iidIUnknown && iid != iidIMFMediaEngineNotify {
		*(*uintptr)(nativePtr(out)) = 0
		return hrNoInterface
	}
	*(*uintptr)(nativePtr(out)) = this
	mfNotifyRef(this, 1)
	return hrOK
}

func mfNotifyAddRefImpl(this uintptr) uintptr {
	return uintptr(mfNotifyRef(this, 1))
}

func mfNotifyReleaseImpl(this uintptr) uintptr {
	return uintptr(mfNotifyRef(this, -1))
}

func mfNotifyEventNotifyImpl(this uintptr, event uint32, param1 uintptr, param2 uint32) uintptr {
	mfNotifyMu.Lock()
	obj := mfNotifyLive[this]
	mfNotifyMu.Unlock()
	if obj != nil && obj.onEvt != nil {
		obj.onEvt(event, param1, param2)
	}
	return hrOK
}

func newMFNotify(onEvt func(event uint32, param1 uintptr, param2 uint32)) uintptr {
	initMFNotifyVtbl()
	obj := &mfNotifyObj{
		vtbl:  &mfNotifyVtbl,
		onEvt: onEvt,
	}
	obj.refs.Store(1)
	obj.pinner.Pin(obj)
	p := uintptr(unsafe.Pointer(obj))
	mfNotifyMu.Lock()
	mfNotifyLive[p] = obj
	mfNotifyMu.Unlock()
	return p
}

// activeMFNotifyCount returns the number of live IMFMediaEngineNotify COM
// objects (used by Windows leak verification tests).
func activeMFNotifyCount() int {
	mfNotifyMu.Lock()
	defer mfNotifyMu.Unlock()
	return len(mfNotifyLive)
}

func codecNameFromGUID(g comGUID) string {
	switch g {
	case mfVideoFormatH264:
		return "h264"
	case mfVideoFormatHEVC, mfVideoFormatH265:
		return "hevc"
	case mfVideoFormatVP90:
		return "vp9"
	case mfVideoFormatVP80:
		return "vp8"
	case mfVideoFormatAV01:
		return "av1"
	case mfVideoFormatWMV3:
		return "wmv3"
	case mfVideoFormatMP4V:
		return "mpeg4"
	case mfVideoFormatMJPG:
		return "mjpeg"
	case mfVideoFormatNV12:
		return "nv12"
	default:
		return ""
	}
}

func readStreamMetadata(engEx uintptr, meta *media.Metadata) {
	if engEx == 0 || meta == nil {
		return
	}
	var count uint32
	if hrFailed(mfEngineExGetNumberOfStreams(engEx, &count)) || count == 0 {
		return
	}
	for i := uint32(0); i < count; i++ {
		var pv propVariant
		if !hrFailed(mfEngineExGetStreamAttribute(engEx, i, &mfMTFrameRate, &pv)) {
			if pv.VT == vtUI8 {
				num := uint32(pv.Val >> 32)
				den := uint32(pv.Val & 0xffffffff)
				if num > 0 && den > 0 {
					meta.FrameRate = float64(num) / float64(den)
				}
			}
			_ = winPropVariantClear(&pv)
		}
		pv = propVariant{}
		if !hrFailed(mfEngineExGetStreamAttribute(engEx, i, &mfMTYUVMatrix, &pv)) {
			if pv.VT == vtUI4 {
				switch uint32(pv.Val) {
				case mfTransferMatrixBT601:
					meta.ColorSpace = media.ColorSpaceBT601
				case mfTransferMatrixBT202010, mfTransferMatrixBT202012:
					meta.ColorSpace = media.ColorSpaceBT2020
				case mfTransferMatrixBT709:
					meta.ColorSpace = media.ColorSpaceBT709
				}
			}
			_ = winPropVariantClear(&pv)
		}
		pv = propVariant{}
		if !hrFailed(mfEngineExGetStreamAttribute(engEx, i, &mfMTVideoNominalRange, &pv)) {
			if pv.VT == vtUI4 {
				switch uint32(pv.Val) {
				case mfNominalRange0to255:
					meta.Range = media.ColorRangeFull
				case mfNominalRange16to235:
					meta.Range = media.ColorRangeLimited
				}
			}
			_ = winPropVariantClear(&pv)
		}
		pv = propVariant{}
		if !hrFailed(mfEngineExGetStreamAttribute(engEx, i, &mfMTVideoRotation, &pv)) {
			if pv.VT == vtUI4 {
				meta.Rotation = media.NormalizeRotation(int(uint32(pv.Val)))
			}
			_ = winPropVariantClear(&pv)
		}
		pv = propVariant{}
		if !hrFailed(mfEngineExGetStreamAttribute(engEx, i, &mfMTSubtype, &pv)) {
			if pv.VT == vtCLSID && pv.Val != 0 {
				g := *(*comGUID)(nativePtr(uintptr(pv.Val)))
				if name := codecNameFromGUID(g); name != "" && meta.Codec == "" {
					meta.Codec = name
				}
			}
			_ = winPropVariantClear(&pv)
		}
	}
}

func adapterNameFromD3D11(dev uintptr) string {
	dxgiDev := comQueryInterface(dev, &iidIDXGIDevice)
	if dxgiDev == 0 {
		return ""
	}
	defer comRelease(dxgiDev)
	var adapter uintptr
	if hrFailed(dxgiDeviceGetAdapter(dxgiDev, &adapter)) || adapter == 0 {
		return ""
	}
	defer comRelease(adapter)
	var desc dxgiAdapterDesc
	if hrFailed(dxgiAdapterGetDesc(adapter, &desc)) {
		return ""
	}
	return windows.UTF16ToString(desc.Description[:])
}
