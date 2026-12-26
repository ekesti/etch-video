//go:build linux && !android && (amd64 || arm64)

//go:generate go run ekesti.dev/c0/cmd/c0 -prefix c0_linux -targets linux/amd64,linux/arm64

package engine

import (
	"errors"
	"fmt"
	"structs"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// LP64 GLib / GObject / GStreamer C struct layouts verified against Linux
// GStreamer 1.x GIRepository typelibs (ABI-stable across GStreamer 1.0–1.28+).

type gValue struct {
	_     structs.HostLayout
	gType uintptr
	data  [2]uint64
}

type gError struct {
	_       structs.HostLayout
	domain  uint32
	code    int32
	message *byte
}

// gstMessageHeader covers the initial fields of GstMessage (size=120, align=8).
// Verified offsets: +64 type (uint32), +72 timestamp (uint64), +80 src (uintptr).
type gstMessageHeader struct {
	_          structs.HostLayout
	miniObject [64]byte
	msgType    uint32
	_pad0      uint32
	timestamp  uint64
	src        uintptr
}

// gstBufferHeader covers the initial fields of GstBuffer (size=112, align=8).
// Verified offsets: +64 pool, +72 pts, +80 dts, +88 duration.
type gstBufferHeader struct {
	_          structs.HostLayout
	miniObject [64]byte
	pool       uintptr
	pts        uint64
	dts        uint64
	duration   uint64
}

// gstMapInfo matches GstMapInfo (size=104, align=8).
type gstMapInfo struct {
	_        structs.HostLayout
	memory   uintptr
	flags    int32
	_pad0    uint32
	data     unsafe.Pointer
	size     uintptr
	maxsize  uintptr
	userData [4]uintptr
	reserved [4]uintptr
}

// gstVideoMeta matches GstVideoMeta (size=144, align=8).
// Verified offsets: +28 format, +36 width, +40 height, +44 n_planes, +48 offset[4], +80 stride[4].
type gstVideoMeta struct {
	_         structs.HostLayout
	meta      [16]byte
	buffer    uintptr
	flags     uint32
	format    int32
	id        int32
	width     uint32
	height    uint32
	nPlanes   uint32
	offset    [4]uintptr
	stride    [4]int32
	mapFn     uintptr
	unmapFn   uintptr
	alignment [32]byte
}

// gstVideoColorimetry matches GstVideoColorimetry (size=16, align=4).
type gstVideoColorimetry struct {
	_         structs.HostLayout
	colorRng  int32
	matrix    int32
	transfer  int32
	primaries int32
}

// gstVideoFormatInfoHead covers the initial fields of GstVideoFormatInfo.
type gstVideoFormatInfoHead struct {
	_      structs.HostLayout
	format int32
}

// gstVideoInfo matches GstVideoInfo (size=152, align=8; includes 32-byte ABI union).
// Verified against libgstvideo-1.0.so.0 disassembly:
// +0 finfo, +16 width, +20 height, +24 size, +40 colorimetry,
// +56 par_n, +60 par_d, +64 fps_n, +68 fps_d, +72 offset[4], +104 stride[4], +120 ABI[4].
type gstVideoInfo struct {
	_             structs.HostLayout
	finfo         *gstVideoFormatInfoHead
	interlaceMode int32
	flags         uint32
	width         int32
	height        int32
	size          uintptr
	views         int32
	chromaSite    uint32
	colorimetry   gstVideoColorimetry
	parN          int32
	parD          int32
	fpsN          int32
	fpsD          int32
	offset        [4]uintptr
	stride        [4]int32
	abi           [4]uintptr
}

// gstVideoInfoDmaDrm matches GstVideoInfoDmaDrm (size=248, align=8).
// Verified against libgstvideo-1.0.so.0 disassembly:
// +0 vinfo (152 bytes), +152 drm_fourcc, +160 drm_modifier.
type gstVideoInfoDmaDrm struct {
	_           structs.HostLayout
	vinfo       gstVideoInfo
	drmFourCC   uint32
	_pad0       uint32
	drmModifier uint64
	reserved    [10]uintptr
}

// gstVideoFrame matches GstVideoFrame (size=664, align=8).
// Verified against libgstvideo-1.0.so.0 disassembly (memset 0x298 = 664):
// +0 info (152 bytes), +152 flags, +160 buffer, +168 meta, +176 id,
// +184 data[4], +216 map[4] (4*104=416), +632 _gst_reserved[4].
type gstVideoFrame struct {
	_        structs.HostLayout
	info     gstVideoInfo
	flags    uint32
	_pad0    uint32
	buffer   uintptr
	meta     uintptr
	id       int32
	_pad1    uint32
	data     [4]unsafe.Pointer
	maps     [4]gstMapInfo
	reserved [4]uintptr
}

// gstAppSinkCallbacks matches GstAppSinkCallbacks (7 pointers = 56 bytes on LP64).
type gstAppSinkCallbacks struct {
	_                 structs.HostLayout
	eos               uintptr
	newPreroll        uintptr
	newSample         uintptr
	newEvent          uintptr
	proposeAllocation uintptr
	reserved          [2]uintptr
}

const (
	// Fundamental GTypes on LP64 GLib 2.x.
	gTypeBoolean uintptr = 20
	gTypeInt     uintptr = 24
	gTypeUint    uintptr = 28
	gTypeDouble  uintptr = 60
	gTypeString  uintptr = 64
	gTypeObject  uintptr = 80

	// GstClockTime sentinel.
	gstClockTimeNone uint64 = ^uint64(0)

	// GstState enum.
	gstStateVoidPending int32 = 0
	gstStateNull        int32 = 1
	gstStateReady       int32 = 2
	gstStatePaused      int32 = 3
	gstStatePlaying     int32 = 4

	// GstStateChangeReturn enum.
	gstStateChangeFailure   int32 = 0
	gstStateChangeSuccess   int32 = 1
	gstStateChangeAsync     int32 = 2
	gstStateChangeNoPreroll int32 = 3

	// GstFormat enum.
	gstFormatTime int32 = 3

	// GstSeekFlags enum.
	gstSeekFlagNone     int32 = 0
	gstSeekFlagFlush    int32 = 1 << 0
	gstSeekFlagAccurate int32 = 1 << 1
	gstSeekFlagKeyUnit  int32 = 1 << 2
	gstSeekFlagSegment  int32 = 1 << 3

	// GstSeekType enum.
	gstSeekTypeNone int32 = 0
	gstSeekTypeSet  int32 = 1

	// GstMessageType enum.
	gstMessageEOS              uint32 = 1 << 0
	gstMessageError            uint32 = 1 << 1
	gstMessageWarning          uint32 = 1 << 2
	gstMessageTag              uint32 = 1 << 4
	gstMessageStateChanged     uint32 = 1 << 6
	gstMessageApplication      uint32 = 1 << 14
	gstMessageSegmentDone      uint32 = 1 << 17
	gstMessageDurationChanged  uint32 = 1 << 18
	gstMessageAsyncDone        uint32 = 1 << 21
	gstMessageStreamCollection uint32 = 0x80000004

	// GstFlowReturn enum.
	gstFlowOK       int32 = 0
	gstFlowFlushing int32 = -2
	gstFlowEOS      int32 = -3

	// GstMapFlags enum.
	gstMapRead int32 = 1

	// GstStreamType bitmask.
	gstStreamTypeAudio uint32 = 1 << 1
	gstStreamTypeVideo uint32 = 1 << 2

	// GstVideoFormat enum.
	gstVideoFormatUnknown int32 = 0
	gstVideoFormatI420    int32 = 2
	gstVideoFormatRGBx    int32 = 7
	gstVideoFormatBGRx    int32 = 8
	gstVideoFormatRGBA    int32 = 11
	gstVideoFormatBGRA    int32 = 12
	gstVideoFormatNV12    int32 = 23
	gstVideoFormatDMADRM  int32 = 114

	// GstVideoColorRange enum.
	gstVideoColorRangeUnknown int32 = 0
	gstVideoColorRange0_255   int32 = 1
	gstVideoColorRange16_235  int32 = 2

	// GstVideoColorMatrix enum.
	gstVideoColorMatrixUnknown int32 = 0
	gstVideoColorMatrixRGB     int32 = 1
	gstVideoColorMatrixFCC     int32 = 2
	gstVideoColorMatrixBT709   int32 = 3
	gstVideoColorMatrixBT601   int32 = 4
	gstVideoColorMatrixSMPTE   int32 = 5
	gstVideoColorMatrixBT2020  int32 = 6

	// DRM FourCCs and modifier sentinel.
	drmFourCCNV12       uint32 = 0x3231564e // 'NV12'
	drmFourCCYUV420     uint32 = 0x32315559 // 'YU12' (I420)
	drmFourCCARGB8888   uint32 = 0x34325241 // 'AR24' -> little-endian BGRA8
	drmFourCCXRGB8888   uint32 = 0x34325258 // 'XR24' -> little-endian BGRX8
	drmFourCCABGR8888   uint32 = 0x34324241 // 'AB24' -> little-endian RGBA8
	drmFourCCXBGR8888   uint32 = 0x34324258 // 'XB24' -> little-endian RGBX8
	drmFormatModInvalid uint64 = 0x00ffffffffffffff
)

// Resolved C symbol addresses populated once via purego.Dlsym inside gstOnce.Do.
var (
	// GLib
	symGErrorFree uintptr
	symGMalloc    uintptr
	symGFree      uintptr

	// GObject
	symGObjectRefSink           uintptr
	symGObjectUnref             uintptr
	symGObjectSetProperty       uintptr
	symGObjectGetProperty       uintptr
	symGValueInit               uintptr
	symGValueSetBoolean         uintptr
	symGValueSetInt             uintptr
	symGValueSetUint            uintptr
	symGValueSetDouble          uintptr
	symGValueSetString          uintptr
	symGValueSetObject          uintptr
	symGValueGetInt             uintptr
	symGValueUnset              uintptr
	symGSignalConnectData       uintptr
	symGSignalHandlerDisconnect uintptr

	// GStreamer core
	symGstInitCheck                 uintptr
	symGstVersion                   uintptr
	symGstElementGetType            uintptr
	symGstElementFactoryMake        uintptr
	symGstElementFactoryFind        uintptr
	symGstElementSetState           uintptr
	symGstElementGetState           uintptr
	symGstElementGetBus             uintptr
	symGstElementSeek               uintptr
	symGstElementQueryPosition      uintptr
	symGstElementQueryDuration      uintptr
	symGstBusTimedPop               uintptr
	symGstBusSetFlushing            uintptr
	symGstBusPost                   uintptr
	symGstMessageNewApplication     uintptr
	symGstMessageParseError         uintptr
	symGstMessageParseTag           uintptr
	symGstMessageParseStateChanged  uintptr
	symGstMessageParseStreamCol     uintptr
	symGstStreamCollectionGetSize   uintptr
	symGstStreamCollectionGetStream uintptr
	symGstStreamGetStreamType       uintptr
	symGstStreamGetCaps             uintptr
	symGstTagListGetString          uintptr
	symGstCapsFromString            uintptr
	symGstCapsGetStructure          uintptr
	symGstCapsGetFeatures           uintptr
	symGstCapsFeaturesContains      uintptr
	symGstStructureNewEmpty         uintptr
	symGstStructureGetInt           uintptr
	symGstStructureGetString        uintptr
	symGstStructureGetFraction      uintptr
	symGstSampleGetBuffer           uintptr
	symGstSampleGetCaps             uintptr
	symGstBufferNMemory             uintptr
	symGstBufferPeekMemory          uintptr
	symGstBufferFindMemory          uintptr
	symGstBufferGetMeta             uintptr
	symGstBufferNew                 uintptr // optional (used in tests)
	symGstBufferAppendMemory        uintptr // optional (used in tests)
	symGstSampleNew                 uintptr // optional (used in tests)
	symGstMemoryGetSizes            uintptr
	symGstMiniObjectRef             uintptr
	symGstMiniObjectUnref           uintptr
	symGstObjectUnref               uintptr

	// GStreamer App
	symGstAppSinkSetCaps      uintptr
	symGstAppSinkSetDrop      uintptr
	symGstAppSinkSetMaxBufs   uintptr
	symGstAppSinkSetEmitSigs  uintptr
	symGstAppSinkSetCallbacks uintptr
	symGstAppSinkPullPreroll  uintptr
	symGstAppSinkPullSample   uintptr

	// GStreamer Video
	symGstVideoInfoInit           uintptr
	symGstVideoInfoFromCaps       uintptr
	symGstVideoInfoDmaDrmInit     uintptr // optional (GStreamer >= 1.24)
	symGstVideoInfoDmaDrmFromCaps uintptr // optional (GStreamer >= 1.24)
	symGstVideoMetaAPIGetType     uintptr
	symGstVideoFrameMap           uintptr
	symGstVideoFrameUnmap         uintptr
	symGstVideoColorimetryFromStr uintptr
	symGstBufferAddVideoMetaFull  uintptr // optional (used in tests)

	// GStreamer Allocators (DMA-BUF)
	symGstIsDmaBufMemory     uintptr
	symGstDmaBufMemoryGetFD  uintptr
	symGstDmaBufAllocatorNew uintptr // optional (used in tests)
	symGstDmaBufAllocatorAlc uintptr // optional (used in tests)
)

// Guaranteed-leaf C functions that cannot synchronously invoke Go callbacks.
//
//c0:c noreenter targets=linux/amd64,linux/arm64
var (
	//c0:fn symGErrorFree
	gErrorFree func(err *gError)
	//c0:fn symGMalloc
	gMalloc func(n uintptr) unsafe.Pointer
	//c0:fn symGFree
	gFree func(ptr unsafe.Pointer)

	//c0:fn symGObjectRefSink
	gObjectRefSink func(obj uintptr) uintptr
	//c0:fn symGValueInit
	gValueInit func(v *gValue, gtype uintptr) uintptr
	//c0:fn symGValueSetBoolean
	gValueSetBoolean func(v *gValue, val int32)
	//c0:fn symGValueSetInt
	gValueSetInt func(v *gValue, val int32)
	//c0:fn symGValueSetUint
	gValueSetUint func(v *gValue, val uint32)
	//c0:fn symGValueSetDouble
	gValueSetDouble func(v *gValue, val float64)
	//c0:fn symGValueSetString
	gValueSetString func(v *gValue, s *byte)
	//c0:fn symGValueGetInt
	gValueGetInt func(v *gValue) int32

	//c0:fn symGstVersion
	gstVersion func(major, minor, micro, nano *uint32)
	//c0:fn symGstElementGetType
	gstElementGetType func() uintptr
	//c0:fn symGstElementFactoryFind
	gstElementFactoryFind func(name *byte) uintptr
	//c0:fn symGstElementGetBus
	gstElementGetBus func(elem uintptr) uintptr
	//c0:fn symGstElementQueryPosition
	gstElementQueryPosition func(elem uintptr, format int32, cur *int64) int32
	//c0:fn symGstElementQueryDuration
	gstElementQueryDuration func(elem uintptr, format int32, dur *int64) int32
	//c0:fn symGstBusSetFlushing
	gstBusSetFlushing func(bus uintptr, flushing int32)
	//c0:fn symGstBusPost
	gstBusPost func(bus, msg uintptr) int32
	//c0:fn symGstMessageNewApplication
	gstMessageNewApplication func(src, structure uintptr) uintptr
	//c0:fn symGstMessageParseError
	gstMessageParseError func(msg uintptr, errOut **gError, debugOut **byte)
	//c0:fn symGstMessageParseTag
	gstMessageParseTag func(msg uintptr, tagListOut *uintptr)
	//c0:fn symGstMessageParseStateChanged
	gstMessageParseStateChanged func(msg uintptr, oldState, newState, pending *int32)
	//c0:fn symGstMessageParseStreamCol
	gstMessageParseStreamCollection func(msg uintptr, colOut *uintptr)
	//c0:fn symGstStreamCollectionGetSize
	gstStreamCollectionGetSize func(col uintptr) uint32
	//c0:fn symGstStreamCollectionGetStream
	gstStreamCollectionGetStream func(col uintptr, index uint32) uintptr
	//c0:fn symGstStreamGetStreamType
	gstStreamGetStreamType func(stream uintptr) uint32
	//c0:fn symGstStreamGetCaps
	gstStreamGetCaps func(stream uintptr) uintptr
	//c0:fn symGstTagListGetString
	gstTagListGetString func(list uintptr, tag *byte, value **byte) int32
	//c0:fn symGstCapsFromString
	gstCapsFromString func(str *byte) uintptr
	//c0:fn symGstCapsGetStructure
	gstCapsGetStructure func(caps uintptr, idx uint32) uintptr
	//c0:fn symGstCapsGetFeatures
	gstCapsGetFeatures func(caps uintptr, idx uint32) uintptr
	//c0:fn symGstCapsFeaturesContains
	gstCapsFeaturesContains func(features uintptr, feature *byte) int32
	//c0:fn symGstStructureNewEmpty
	gstStructureNewEmpty func(name *byte) uintptr
	//c0:fn symGstStructureGetInt
	gstStructureGetInt func(st uintptr, field *byte, out *int32) int32
	//c0:fn symGstStructureGetString
	gstStructureGetString func(st uintptr, field *byte) *byte
	//c0:fn symGstStructureGetFraction
	gstStructureGetFraction func(st uintptr, field *byte, num, den *int32) int32
	//c0:fn symGstSampleGetBuffer
	gstSampleGetBuffer func(sample uintptr) uintptr
	//c0:fn symGstSampleGetCaps
	gstSampleGetCaps func(sample uintptr) uintptr
	//c0:fn symGstBufferNMemory
	gstBufferNMemory func(buf uintptr) uint32
	//c0:fn symGstBufferPeekMemory
	gstBufferPeekMemory func(buf uintptr, idx uint32) uintptr
	//c0:fn symGstBufferFindMemory
	gstBufferFindMemory func(buf uintptr, offset, size uintptr, idx, length *uint32, skip *uintptr) int32
	//c0:fn symGstBufferGetMeta
	gstBufferGetMeta func(buf, api uintptr) unsafe.Pointer
	//c0:fn symGstBufferNew
	gstBufferNew func() uintptr
	//c0:fn symGstBufferAppendMemory
	gstBufferAppendMemory func(buf, mem uintptr)
	//c0:fn symGstSampleNew
	gstSampleNew func(buf, caps, seg, info uintptr) uintptr
	//c0:fn symGstMemoryGetSizes
	gstMemoryGetSizes func(mem uintptr, offset, maxsize *uintptr) uintptr
	//c0:fn symGstMiniObjectRef
	gstMiniObjectRef func(obj uintptr) uintptr

	//c0:fn symGstAppSinkSetCaps
	gstAppSinkSetCaps func(sink, caps uintptr)
	//c0:fn symGstAppSinkSetDrop
	gstAppSinkSetDrop func(sink uintptr, drop int32)
	//c0:fn symGstAppSinkSetMaxBufs
	gstAppSinkSetMaxBuffers func(sink uintptr, max uint32)
	//c0:fn symGstAppSinkSetEmitSigs
	gstAppSinkSetEmitSignals func(sink uintptr, emit int32)
	//c0:fn symGstAppSinkPullPreroll
	gstAppSinkPullPreroll func(sink uintptr) uintptr
	//c0:fn symGstAppSinkPullSample
	gstAppSinkPullSample func(sink uintptr) uintptr

	//c0:fn symGstVideoInfoInit
	gstVideoInfoInit func(info *gstVideoInfo)
	//c0:fn symGstVideoInfoFromCaps
	gstVideoInfoFromCaps func(info *gstVideoInfo, caps uintptr) int32
	//c0:fn symGstVideoInfoDmaDrmInit
	gstVideoInfoDmaDrmInit func(info *gstVideoInfoDmaDrm)
	//c0:fn symGstVideoInfoDmaDrmFromCaps
	gstVideoInfoDmaDrmFromCaps func(info *gstVideoInfoDmaDrm, caps uintptr) int32
	//c0:fn symGstVideoMetaAPIGetType
	gstVideoMetaAPIGetType func() uintptr
	//c0:fn symGstVideoFrameMap
	gstVideoFrameMap func(frame *gstVideoFrame, info *gstVideoInfo, buf uintptr, flags int32) int32
	//c0:fn symGstVideoFrameUnmap
	gstVideoFrameUnmap func(frame *gstVideoFrame)
	//c0:fn symGstVideoColorimetryFromStr
	gstVideoColorimetryFromString func(cinfo *gstVideoColorimetry, color *byte) int32
	//c0:fn symGstBufferAddVideoMetaFull
	gstBufferAddVideoMetaFull func(buf uintptr, flags uint32, format int32, w, h, nPlanes uint32, offset *uintptr, stride *int32) unsafe.Pointer

	//c0:fn symGstIsDmaBufMemory
	gstIsDmaBufMemory func(mem uintptr) int32
	//c0:fn symGstDmaBufMemoryGetFD
	gstDmaBufMemoryGetFD func(mem uintptr) int32
	//c0:fn symGstDmaBufAllocatorNew
	gstDmaBufAllocatorNew func() uintptr
	//c0:fn symGstDmaBufAllocatorAlc
	gstDmaBufAllocatorAlloc func(alloc uintptr, fd int32, size uintptr) uintptr
)

// Re-entrant C calls that may block, acquire locks, or invoke callbacks.
//
//c0:c reenter targets=linux/amd64,linux/arm64
var (
	//c0:fn symGObjectUnref
	gObjectUnref func(obj uintptr)
	//c0:fn symGObjectSetProperty
	gObjectSetProperty func(obj uintptr, name *byte, val *gValue)
	//c0:fn symGObjectGetProperty
	gObjectGetProperty func(obj uintptr, name *byte, val *gValue)
	//c0:fn symGValueSetObject
	gValueSetObject func(v *gValue, obj uintptr)
	//c0:fn symGValueUnset
	gValueUnset func(v *gValue)
	//c0:fn symGSignalConnectData
	gSignalConnectData func(inst uintptr, sig *byte, handler, data, destroy uintptr, flags int32) uintptr
	//c0:fn symGSignalHandlerDisconnect
	gSignalHandlerDisconnect func(inst, handlerID uintptr)

	//c0:fn symGstInitCheck
	gstInitCheck func(argc, argv uintptr, errOut **gError) int32
	//c0:fn symGstElementFactoryMake
	gstElementFactoryMake func(factoryName, name *byte) uintptr
	//c0:fn symGstElementSetState
	gstElementSetState func(elem uintptr, state int32) int32
	//c0:fn symGstElementGetState
	gstElementGetState func(elem uintptr, state, pending *int32, timeout uint64) int32
	//c0:fn symGstElementSeek
	gstElementSeek func(elem uintptr, rate float64, format, flags, startType int32, start int64, stopType int32, stop int64) int32
	//c0:fn symGstBusTimedPop
	gstBusTimedPop func(bus uintptr, timeout uint64) unsafe.Pointer
	//c0:fn symGstMiniObjectUnref
	gstMiniObjectUnref func(obj uintptr)
	//c0:fn symGstObjectUnref
	gstObjectUnref func(obj uintptr)
	//c0:fn symGstAppSinkSetCallbacks
	gstAppSinkSetCallbacks func(sink uintptr, cbs *gstAppSinkCallbacks, userData, notify uintptr)
)

type gstLib struct {
	handleGLib  uintptr
	handleGObj  uintptr
	handleGst   uintptr
	handleApp   uintptr
	handleVideo uintptr
	handleAlloc uintptr

	major, minor, micro, nano uint32
	version                   string
	hasDmaDrmAPI              bool
	videoMetaAPI              uintptr
}

var (
	gstOnce sync.Once
	gstInst *gstLib
	gstErr  error
)

func dlopenFirst(names []string, flags int) (uintptr, error) {
	var lastErr error
	for _, name := range names {
		h, err := purego.Dlopen(name, flags)
		if err == nil && h != 0 {
			return h, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("library not found")
	}
	return 0, lastErr
}

func resolveRequired(dst *uintptr, handle uintptr, name string) error {
	sym, err := purego.Dlsym(handle, name)
	if err != nil || sym == 0 {
		return fmt.Errorf("missing symbol %s", name)
	}
	*dst = sym
	return nil
}

func resolveOptional(dst *uintptr, handle uintptr, name string) bool {
	if handle == 0 {
		return false
	}
	sym, err := purego.Dlsym(handle, name)
	if err != nil || sym == 0 {
		return false
	}
	*dst = sym
	return true
}

func loadGStreamer() (*gstLib, error) {
	gstOnce.Do(func() {
		gstInst, gstErr = initGStreamerLib()
	})
	return gstInst, gstErr
}

func initGStreamerLib() (*gstLib, error) {
	flags := purego.RTLD_NOW | purego.RTLD_GLOBAL
	hGLib, err := dlopenFirst([]string{"libglib-2.0.so.0", "libglib-2.0.so"}, flags)
	if err != nil {
		return nil, fmt.Errorf("load libglib-2.0: %w", err)
	}
	hGObj, err := dlopenFirst([]string{"libgobject-2.0.so.0", "libgobject-2.0.so"}, flags)
	if err != nil {
		return nil, fmt.Errorf("load libgobject-2.0: %w", err)
	}
	hGst, err := dlopenFirst([]string{"libgstreamer-1.0.so.0", "libgstreamer-1.0.so"}, flags)
	if err != nil {
		return nil, fmt.Errorf("load libgstreamer-1.0: %w", err)
	}
	hApp, err := dlopenFirst([]string{"libgstapp-1.0.so.0", "libgstapp-1.0.so"}, flags)
	if err != nil {
		return nil, fmt.Errorf("load libgstapp-1.0: %w", err)
	}
	hVideo, err := dlopenFirst([]string{"libgstvideo-1.0.so.0", "libgstvideo-1.0.so"}, flags)
	if err != nil {
		return nil, fmt.Errorf("load libgstvideo-1.0: %w", err)
	}
	hAlloc, err := dlopenFirst([]string{"libgstallocators-1.0.so.0", "libgstallocators-1.0.so"}, flags)
	if err != nil {
		return nil, fmt.Errorf("load libgstallocators-1.0: %w", err)
	}

	l := &gstLib{
		handleGLib:  hGLib,
		handleGObj:  hGObj,
		handleGst:   hGst,
		handleApp:   hApp,
		handleVideo: hVideo,
		handleAlloc: hAlloc,
	}

	var firstErr error
	req := func(dst *uintptr, h uintptr, name string) {
		if firstErr != nil {
			return
		}
		if err := resolveRequired(dst, h, name); err != nil {
			firstErr = err
		}
	}

	// GLib
	req(&symGErrorFree, hGLib, "g_error_free")
	req(&symGMalloc, hGLib, "g_malloc")
	req(&symGFree, hGLib, "g_free")

	// GObject
	req(&symGObjectRefSink, hGObj, "g_object_ref_sink")
	req(&symGObjectUnref, hGObj, "g_object_unref")
	req(&symGObjectSetProperty, hGObj, "g_object_set_property")
	req(&symGObjectGetProperty, hGObj, "g_object_get_property")
	req(&symGValueInit, hGObj, "g_value_init")
	req(&symGValueSetBoolean, hGObj, "g_value_set_boolean")
	req(&symGValueSetInt, hGObj, "g_value_set_int")
	req(&symGValueSetUint, hGObj, "g_value_set_uint")
	req(&symGValueSetDouble, hGObj, "g_value_set_double")
	req(&symGValueSetString, hGObj, "g_value_set_string")
	req(&symGValueSetObject, hGObj, "g_value_set_object")
	req(&symGValueGetInt, hGObj, "g_value_get_int")
	req(&symGValueUnset, hGObj, "g_value_unset")
	req(&symGSignalConnectData, hGObj, "g_signal_connect_data")
	req(&symGSignalHandlerDisconnect, hGObj, "g_signal_handler_disconnect")

	// GStreamer core
	req(&symGstInitCheck, hGst, "gst_init_check")
	req(&symGstVersion, hGst, "gst_version")
	req(&symGstElementGetType, hGst, "gst_element_get_type")
	req(&symGstElementFactoryMake, hGst, "gst_element_factory_make")
	req(&symGstElementFactoryFind, hGst, "gst_element_factory_find")
	req(&symGstElementSetState, hGst, "gst_element_set_state")
	req(&symGstElementGetState, hGst, "gst_element_get_state")
	req(&symGstElementGetBus, hGst, "gst_element_get_bus")
	req(&symGstElementSeek, hGst, "gst_element_seek")
	req(&symGstElementQueryPosition, hGst, "gst_element_query_position")
	req(&symGstElementQueryDuration, hGst, "gst_element_query_duration")
	req(&symGstBusTimedPop, hGst, "gst_bus_timed_pop")
	req(&symGstBusSetFlushing, hGst, "gst_bus_set_flushing")
	req(&symGstBusPost, hGst, "gst_bus_post")
	req(&symGstMessageNewApplication, hGst, "gst_message_new_application")
	req(&symGstMessageParseError, hGst, "gst_message_parse_error")
	req(&symGstMessageParseTag, hGst, "gst_message_parse_tag")
	req(&symGstMessageParseStateChanged, hGst, "gst_message_parse_state_changed")
	req(&symGstMessageParseStreamCol, hGst, "gst_message_parse_stream_collection")
	req(&symGstStreamCollectionGetSize, hGst, "gst_stream_collection_get_size")
	req(&symGstStreamCollectionGetStream, hGst, "gst_stream_collection_get_stream")
	req(&symGstStreamGetStreamType, hGst, "gst_stream_get_stream_type")
	req(&symGstStreamGetCaps, hGst, "gst_stream_get_caps")
	req(&symGstTagListGetString, hGst, "gst_tag_list_get_string")
	req(&symGstCapsFromString, hGst, "gst_caps_from_string")
	req(&symGstCapsGetStructure, hGst, "gst_caps_get_structure")
	req(&symGstCapsGetFeatures, hGst, "gst_caps_get_features")
	req(&symGstCapsFeaturesContains, hGst, "gst_caps_features_contains")
	req(&symGstStructureNewEmpty, hGst, "gst_structure_new_empty")
	req(&symGstStructureGetInt, hGst, "gst_structure_get_int")
	req(&symGstStructureGetString, hGst, "gst_structure_get_string")
	req(&symGstStructureGetFraction, hGst, "gst_structure_get_fraction")
	req(&symGstSampleGetBuffer, hGst, "gst_sample_get_buffer")
	req(&symGstSampleGetCaps, hGst, "gst_sample_get_caps")
	req(&symGstBufferNMemory, hGst, "gst_buffer_n_memory")
	req(&symGstBufferPeekMemory, hGst, "gst_buffer_peek_memory")
	req(&symGstBufferFindMemory, hGst, "gst_buffer_find_memory")
	req(&symGstBufferGetMeta, hGst, "gst_buffer_get_meta")
	resolveOptional(&symGstBufferNew, hGst, "gst_buffer_new")
	resolveOptional(&symGstBufferAppendMemory, hGst, "gst_buffer_append_memory")
	resolveOptional(&symGstSampleNew, hGst, "gst_sample_new")
	req(&symGstMemoryGetSizes, hGst, "gst_memory_get_sizes")
	req(&symGstMiniObjectRef, hGst, "gst_mini_object_ref")
	req(&symGstMiniObjectUnref, hGst, "gst_mini_object_unref")
	req(&symGstObjectUnref, hGst, "gst_object_unref")

	// GStreamer App
	req(&symGstAppSinkSetCaps, hApp, "gst_app_sink_set_caps")
	req(&symGstAppSinkSetDrop, hApp, "gst_app_sink_set_drop")
	req(&symGstAppSinkSetMaxBufs, hApp, "gst_app_sink_set_max_buffers")
	req(&symGstAppSinkSetEmitSigs, hApp, "gst_app_sink_set_emit_signals")
	req(&symGstAppSinkSetCallbacks, hApp, "gst_app_sink_set_callbacks")
	req(&symGstAppSinkPullPreroll, hApp, "gst_app_sink_pull_preroll")
	req(&symGstAppSinkPullSample, hApp, "gst_app_sink_pull_sample")

	// GStreamer Video
	req(&symGstVideoInfoInit, hVideo, "gst_video_info_init")
	req(&symGstVideoInfoFromCaps, hVideo, "gst_video_info_from_caps")
	req(&symGstVideoMetaAPIGetType, hVideo, "gst_video_meta_api_get_type")
	req(&symGstVideoFrameMap, hVideo, "gst_video_frame_map")
	req(&symGstVideoFrameUnmap, hVideo, "gst_video_frame_unmap")
	req(&symGstVideoColorimetryFromStr, hVideo, "gst_video_colorimetry_from_string")
	resolveOptional(&symGstBufferAddVideoMetaFull, hVideo, "gst_buffer_add_video_meta_full")

	// Optional GStreamer >= 1.24 explicit DRM modifier API.
	if resolveOptional(&symGstVideoInfoDmaDrmInit, hVideo, "gst_video_info_dma_drm_init") &&
		resolveOptional(&symGstVideoInfoDmaDrmFromCaps, hVideo, "gst_video_info_dma_drm_from_caps") {
		l.hasDmaDrmAPI = true
	}

	// GStreamer Allocators
	req(&symGstIsDmaBufMemory, hAlloc, "gst_is_dmabuf_memory")
	req(&symGstDmaBufMemoryGetFD, hAlloc, "gst_dmabuf_memory_get_fd")
	resolveOptional(&symGstDmaBufAllocatorNew, hAlloc, "gst_dmabuf_allocator_new")
	resolveOptional(&symGstDmaBufAllocatorAlc, hAlloc, "gst_dmabuf_allocator_alloc")

	if firstErr != nil {
		return nil, fmt.Errorf("resolve GStreamer symbols: %w", firstErr)
	}

	var gerr *gError
	if gstInitCheck(0, 0, &gerr) == 0 {
		err := consumeGError(gerr)
		if err == nil {
			err = errors.New("gst_init_check failed")
		}
		return nil, err
	}

	gstVersion(&l.major, &l.minor, &l.micro, &l.nano)
	l.version = fmt.Sprintf("%d.%d.%d", l.major, l.minor, l.micro)
	l.videoMetaAPI = gstVideoMetaAPIGetType()
	return l, nil
}

func (l *gstLib) hasElementFactory(name string) bool {
	cName := cStringBytes(name)
	fac := gstElementFactoryFind(&cName[0])
	if fac == 0 {
		return false
	}
	gstObjectUnref(fac)
	return true
}

func (l *gstLib) detectHardwareDecoders() []string {
	candidates := []string{
		"vah264dec", "vah265dec", "vavp9dec", "vaav1dec",
		"vaapih264dec", "vaapih265dec", "vaapivp9dec", "vaapiav1dec",
		"nvh264dec", "nvh265dec", "nvvp9dec", "nvav1dec",
		"v4l2h264dec", "v4l2slh264dec", "v4l2h265dec", "v4l2slh265dec",
		"v4l2vp9dec", "v4l2slvp9dec", "v4l2av1dec",
	}
	var found []string
	for _, name := range candidates {
		if l.hasElementFactory(name) {
			found = append(found, name)
		}
	}
	return found
}

// Helper utilities for C strings, GError, and GObject properties.

func cStringBytes(s string) []byte {
	b := make([]byte, len(s)+1)
	copy(b, s)
	return b
}

func goStringFromC(ptr *byte) string {
	if ptr == nil {
		return ""
	}
	const maxLen = 1 << 20
	p := unsafe.Pointer(ptr)
	n := 0
	for n < maxLen {
		if *(*byte)(unsafe.Add(p, n)) == 0 {
			break
		}
		n++
	}
	if n == 0 {
		return ""
	}
	return string(unsafe.Slice(ptr, n))
}

func consumeGError(ge *gError) error {
	if ge == nil {
		return nil
	}
	msg := goStringFromC(ge.message)
	code := ge.code
	gErrorFree(ge)
	if msg == "" {
		return fmt.Errorf("glib error code %d", code)
	}
	return errors.New(msg)
}

func setObjPropString(obj uintptr, prop, value string) {
	cProp := cStringBytes(prop)
	cVal := cStringBytes(value)
	var v gValue
	gValueInit(&v, gTypeString)
	gValueSetString(&v, &cVal[0])
	gObjectSetProperty(obj, &cProp[0], &v)
	gValueUnset(&v)
}

func setObjPropBool(obj uintptr, prop string, value bool) {
	cProp := cStringBytes(prop)
	var v gValue
	gValueInit(&v, gTypeBoolean)
	if value {
		gValueSetBoolean(&v, 1)
	} else {
		gValueSetBoolean(&v, 0)
	}
	gObjectSetProperty(obj, &cProp[0], &v)
	gValueUnset(&v)
}

func setObjPropDouble(obj uintptr, prop string, value float64) {
	cProp := cStringBytes(prop)
	var v gValue
	gValueInit(&v, gTypeDouble)
	gValueSetDouble(&v, value)
	gObjectSetProperty(obj, &cProp[0], &v)
	gValueUnset(&v)
}

func setObjPropElement(obj uintptr, prop string, elem uintptr) {
	cProp := cStringBytes(prop)
	var v gValue
	gValueInit(&v, gstElementGetType())
	gValueSetObject(&v, elem)
	gObjectSetProperty(obj, &cProp[0], &v)
	gValueUnset(&v)
}

func getObjPropInt(obj uintptr, prop string) int32 {
	cProp := cStringBytes(prop)
	var v gValue
	gValueInit(&v, gTypeInt)
	gObjectGetProperty(obj, &cProp[0], &v)
	res := gValueGetInt(&v)
	gValueUnset(&v)
	return res
}
