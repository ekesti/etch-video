//go:build darwin && !ios

//go:generate go run ekesti.dev/c0/cmd/c0 -prefix c0_darwin -targets darwin/arm64,darwin/amd64

package engine

import (
	"errors"
	"fmt"
	"math"
	"runtime"
	"strings"
	"structs"
	"sync"
	"time"
	"unsafe"

	c0rt "ekesti.dev/c0/rt"
	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"

	"ekesti.dev/etch/gfx/gpu"

	"ekesti.dev/etch-video/media"
)

type darwinID = objc.ID

// CoreMedia CMTime layout for 64-bit macOS (arm64 and amd64).
type darwinCMTime struct {
	_         structs.HostLayout
	Value     int64
	Timescale int32
	Flags     uint32
	Epoch     int64
}

const (
	darwinCMTimeFlagValid      uint32 = 1 << 0
	darwinCMTimeFlagPosInf     uint32 = 1 << 2
	darwinCMTimeFlagNegInf     uint32 = 1 << 3
	darwinCMTimeFlagIndefinite uint32 = 1 << 4
	darwinCMTimeImpliedMask    uint32 = darwinCMTimeFlagPosInf | darwinCMTimeFlagNegInf | darwinCMTimeFlagIndefinite
)

var darwinCMTimeZero = darwinCMTime{Value: 0, Timescale: 1, Flags: darwinCMTimeFlagValid}

func darwinCMTimeFromDuration(d time.Duration) darwinCMTime {
	if d < 0 {
		d = 0
	}
	return darwinCMTime{
		Value:     d.Microseconds(),
		Timescale: 1_000_000,
		Flags:     darwinCMTimeFlagValid,
	}
}

func (t darwinCMTime) isValid() bool {
	return (t.Flags&darwinCMTimeFlagValid) != 0 && (t.Flags&darwinCMTimeImpliedMask) == 0 && t.Timescale > 0
}

func (t darwinCMTime) seconds() (float64, bool) {
	if !t.isValid() {
		return 0, false
	}
	sec := float64(t.Value) / float64(t.Timescale)
	if math.IsNaN(sec) || math.IsInf(sec, 0) {
		return 0, false
	}
	return sec, true
}

func (t darwinCMTime) duration() (time.Duration, bool) {
	sec, ok := t.seconds()
	if !ok {
		return 0, false
	}
	if sec <= 0 {
		return 0, true
	}
	return time.Duration(sec * float64(time.Second)), true
}

// CoreGraphics geometry mirrors for 64-bit macOS (arm64 and amd64).
type darwinCGSize struct {
	_      structs.HostLayout
	Width  float64
	Height float64
}

type darwinAffineTransform struct {
	_  structs.HostLayout
	A  float64
	B  float64
	C  float64
	D  float64
	Tx float64
	Ty float64
}

// FourCC pixel formats and codec identifiers.
const (
	darwinPixFmt420v uint32 = 0x34323076 // '420v' kCVPixelFormatType_420YpCbCr8BiPlanarVideoRange
	darwinPixFmt420f uint32 = 0x34323066 // '420f' kCVPixelFormatType_420YpCbCr8BiPlanarFullRange
	darwinPixFmtY420 uint32 = 0x79343230 // 'y420' kCVPixelFormatType_420YpCbCr8Planar
	darwinPixFmtF420 uint32 = 0x66343230 // 'f420' kCVPixelFormatType_420YpCbCr8PlanarFullRange
	darwinPixFmtBGRA uint32 = 0x42475241 // 'BGRA' kCVPixelFormatType_32BGRA
	darwinPixFmtRGBA uint32 = 0x52474241 // 'RGBA' kCVPixelFormatType_32RGBA
)

// AVPlayerItemStatus values.
const (
	darwinAVPlayerItemStatusUnknown     = 0
	darwinAVPlayerItemStatusReadyToPlay = 1
	darwinAVPlayerItemStatusFailed      = 2
)

// AVPlayerActionAtItemEnd values.
const (
	darwinAVPlayerActionAtItemEndPause = 1
)

// NSKeyValueObservingOptions.
const (
	darwinKVONew     uintptr = 1 << 0
	darwinKVOInitial uintptr = 1 << 2
)

var (
	darwinLoadOnce sync.Once
	darwinLoadErr  error

	darwinLibObjC         uintptr
	darwinLibFoundation   uintptr
	darwinLibCF           uintptr
	darwinLibCoreMedia    uintptr
	darwinLibCoreVideo    uintptr
	darwinLibAVFoundation uintptr
	darwinLibIOSurface    uintptr

	darwinMsgSendAddr      uintptr
	darwinMsgSendStretAddr uintptr
	darwinPoolPushAddr     uintptr
	darwinPoolPopAddr      uintptr

	// CoreFoundation / CoreMedia / CoreVideo / IOSurface symbol addresses.
	darwinSymCFRelease                       uintptr
	darwinSymCFEqual                         uintptr
	darwinSymCMClockGetHostTimeClock         uintptr
	darwinSymCMClockGetTime                  uintptr
	darwinSymCMFormatDescriptionGetSubType   uintptr
	darwinSymCVPixelBufferGetIOSurface       uintptr
	darwinSymCVPixelBufferGetWidth           uintptr
	darwinSymCVPixelBufferGetHeight          uintptr
	darwinSymCVPixelBufferGetPixelFormatType uintptr
	darwinSymCVBufferCopyAttachment          uintptr
	darwinSymCVBufferGetAttachment           uintptr
	darwinSymCVBufferRetain                  uintptr
	darwinSymCVBufferRelease                 uintptr
	darwinSymCVPixelBufferCreate             uintptr
	darwinSymCVPixelBufferLockBaseAddress    uintptr
	darwinSymCVPixelBufferUnlockBaseAddress  uintptr
	darwinSymCVPixelBufferGetBaseAddress     uintptr
	darwinSymCVPixelBufferGetBytesPerRow     uintptr
	darwinSymIOSurfaceGetID                  uintptr
	darwinSymIOSurfaceGetWidth               uintptr
	darwinSymIOSurfaceGetHeight              uintptr
	darwinSymIOSurfaceGetPlaneCount          uintptr
	darwinSymIOSurfaceGetPixelFormat         uintptr

	// CoreVideo global CFStringRef constants (dereferenced once on load).
	darwinKeyCVPixelFormatType     uintptr
	darwinKeyCVIOSurfaceProperties uintptr
	darwinKeyCVMetalCompatibility  uintptr
	darwinKeyCVYCbCrMatrix         uintptr
	darwinValCVYCbCrMatrixBT709    uintptr
	darwinValCVYCbCrMatrixBT601    uintptr
	darwinValCVYCbCrMatrixBT2020   uintptr

	// AVFoundation global NSString *const constants (dereferenced once on load).
	darwinAVMediaTypeVideo              uintptr
	darwinAVMediaTypeAudio              uintptr
	darwinAVNotifDidPlayToEndTime       uintptr
	darwinAVNotifFailedToPlayToEndTime  uintptr
	darwinAVKeyFailedToPlayToEndError   uintptr
	darwinAVURLAssetHTTPHeaderFieldsKey uintptr

	// Cached selectors for hot-path calls.
	darwinSelCurrentTime              objc.SEL
	darwinSelDuration                 objc.SEL
	darwinSelItemTimeForHostTime      objc.SEL
	darwinSelHasNewPixelBuffer        objc.SEL
	darwinSelCopyPixelBuffer          objc.SEL
	darwinSelSeekToTime               objc.SEL
	darwinSelRate                     objc.SEL
	darwinSelSetRate                  objc.SEL
	darwinSelVolume                   objc.SEL
	darwinSelSetVolume                objc.SEL
	darwinSelNaturalSize              objc.SEL
	darwinSelPreferredTransform       objc.SEL
	darwinSelNominalFrameRate         objc.SEL
	darwinSelStartSessionAtSourceTime objc.SEL
	darwinSelAppendPixelBufferAtTime  objc.SEL
	darwinSelSetTransform             objc.SEL
)

// Typed objc_msgSend wrappers for floating-point and struct signatures.
//
//c0:objc msgSend=darwinMsgSendAddr msgSendStret=darwinMsgSendStretAddr
var (
	darwinMsgCMTime              func(obj darwinID, sel objc.SEL) darwinCMTime
	darwinMsgItemTimeForHostTime func(obj darwinID, sel objc.SEL, hostTime float64) darwinCMTime
	darwinMsgHasNewPixelBuffer   func(obj darwinID, sel objc.SEL, itemTime darwinCMTime) bool
	darwinMsgCopyPixelBuffer     func(obj darwinID, sel objc.SEL, itemTime darwinCMTime, outDisplay *darwinCMTime) uintptr
	darwinMsgSeekToTime          func(obj darwinID, sel objc.SEL, target, tolBefore, tolAfter darwinCMTime, handler uintptr)
	darwinMsgGetFloat32          func(obj darwinID, sel objc.SEL) float32
	darwinMsgSetFloat32          func(obj darwinID, sel objc.SEL, v float32)
	darwinMsgCGSize              func(obj darwinID, sel objc.SEL) darwinCGSize
	darwinMsgTransform           func(obj darwinID, sel objc.SEL) darwinAffineTransform
	darwinMsgSetCMTime           func(obj darwinID, sel objc.SEL, t darwinCMTime)
	darwinMsgAppendPB            func(obj darwinID, sel objc.SEL, pb uintptr, t darwinCMTime) bool
	darwinMsgSetTransform        func(obj darwinID, sel objc.SEL, xf darwinAffineTransform)
)

// CoreFoundation, CoreMedia, CoreVideo, and IOSurface C helpers generated by c0.
//
//c0:c noreenter
var (
	//c0:fn darwinSymCFRelease reenter
	darwinCFRelease func(cf uintptr)
	//c0:fn darwinSymCFEqual
	darwinCFEqual func(a, b uintptr) bool

	//c0:fn darwinSymCMClockGetHostTimeClock
	darwinCMClockGetHostTimeClock func() uintptr
	//c0:fn darwinSymCMClockGetTime
	darwinCMClockGetTime func(clock uintptr) darwinCMTime
	//c0:fn darwinSymCMFormatDescriptionGetSubType
	darwinCMFormatDescriptionGetSubType func(desc uintptr) uint32

	//c0:fn darwinSymCVPixelBufferGetIOSurface
	darwinCVPixelBufferGetIOSurface func(pb uintptr) uintptr
	//c0:fn darwinSymCVPixelBufferGetWidth
	darwinCVPixelBufferGetWidth func(pb uintptr) uintptr
	//c0:fn darwinSymCVPixelBufferGetHeight
	darwinCVPixelBufferGetHeight func(pb uintptr) uintptr
	//c0:fn darwinSymCVPixelBufferGetPixelFormatType
	darwinCVPixelBufferGetPixelFormatType func(pb uintptr) uint32
	//c0:fn darwinSymCVBufferCopyAttachment
	darwinCVBufferCopyAttachment func(buf, key uintptr, mode *uint32) uintptr
	//c0:fn darwinSymCVBufferGetAttachment
	darwinCVBufferGetAttachment func(buf, key uintptr, mode *uint32) uintptr
	//c0:fn darwinSymCVBufferRetain
	darwinCVBufferRetain func(buf uintptr) uintptr
	//c0:fn darwinSymCVBufferRelease reenter
	darwinCVBufferRelease func(buf uintptr)

	// CoreVideo helpers used by test MP4 generation (AVAssetWriter).
	//c0:fn darwinSymCVPixelBufferCreate
	darwinCVPixelBufferCreate func(alloc uintptr, width, height uintptr, pixFmt uint32, attrs uintptr, outPB *uintptr) int32
	//c0:fn darwinSymCVPixelBufferLockBaseAddress
	darwinCVPixelBufferLockBaseAddress func(pb uintptr, flags uint64) int32
	//c0:fn darwinSymCVPixelBufferUnlockBaseAddress
	darwinCVPixelBufferUnlockBaseAddress func(pb uintptr, flags uint64) int32
	//c0:fn darwinSymCVPixelBufferGetBaseAddress
	darwinCVPixelBufferGetBaseAddress func(pb uintptr) unsafe.Pointer
	//c0:fn darwinSymCVPixelBufferGetBytesPerRow
	darwinCVPixelBufferGetBytesPerRow func(pb uintptr) uintptr

	// IOSurface inspection helpers.
	//c0:fn darwinSymIOSurfaceGetID
	darwinIOSurfaceGetID func(surf uintptr) uint32
	//c0:fn darwinSymIOSurfaceGetWidth
	darwinIOSurfaceGetWidth func(surf uintptr) uintptr
	//c0:fn darwinSymIOSurfaceGetHeight
	darwinIOSurfaceGetHeight func(surf uintptr) uintptr
	//c0:fn darwinSymIOSurfaceGetPlaneCount
	darwinIOSurfaceGetPlaneCount func(surf uintptr) uintptr
	//c0:fn darwinSymIOSurfaceGetPixelFormat
	darwinIOSurfaceGetPixelFormat func(surf uintptr) uint32
)

func darwinPoolPush() uintptr    { return c0rt.GP0(darwinPoolPushAddr) }
func darwinPoolPop(pool uintptr) { c0rt.ReenterGP1(darwinPoolPopAddr, pool) }

// darwinWithPool runs fn inside an Objective-C autorelease pool pinned to the
// current OS thread so autoreleased temporaries drain deterministically.
func darwinWithPool(fn func()) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool := darwinPoolPush()
	defer darwinPoolPop(pool)
	fn()
}

func darwinReadGlobalPtr(lib uintptr, name string) (uintptr, error) {
	sym, err := purego.Dlsym(lib, name)
	if err != nil {
		return 0, err
	}
	if sym == 0 {
		return 0, fmt.Errorf("symbol %s is null", name)
	}
	return **(**uintptr)(unsafe.Pointer(&sym)), nil
}

func ensureDarwinVideoLoaded() error {
	darwinLoadOnce.Do(func() {
		var err error
		if darwinLibObjC, err = purego.Dlopen("/usr/lib/libobjc.A.dylib", purego.RTLD_GLOBAL|purego.RTLD_NOW); err != nil {
			darwinLoadErr = fmt.Errorf("%w: load libobjc: %v", media.ErrRuntimeMissing, err)
			return
		}
		if darwinLibFoundation, err = purego.Dlopen("/System/Library/Frameworks/Foundation.framework/Foundation", purego.RTLD_GLOBAL|purego.RTLD_NOW); err != nil {
			darwinLoadErr = fmt.Errorf("%w: load Foundation: %v", media.ErrRuntimeMissing, err)
			return
		}
		if darwinLibCF, err = purego.Dlopen("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation", purego.RTLD_GLOBAL|purego.RTLD_NOW); err != nil {
			darwinLoadErr = fmt.Errorf("%w: load CoreFoundation: %v", media.ErrRuntimeMissing, err)
			return
		}
		if darwinLibCoreMedia, err = purego.Dlopen("/System/Library/Frameworks/CoreMedia.framework/CoreMedia", purego.RTLD_GLOBAL|purego.RTLD_NOW); err != nil {
			darwinLoadErr = fmt.Errorf("%w: load CoreMedia: %v", media.ErrRuntimeMissing, err)
			return
		}
		if darwinLibCoreVideo, err = purego.Dlopen("/System/Library/Frameworks/CoreVideo.framework/CoreVideo", purego.RTLD_GLOBAL|purego.RTLD_NOW); err != nil {
			darwinLoadErr = fmt.Errorf("%w: load CoreVideo: %v", media.ErrRuntimeMissing, err)
			return
		}
		if darwinLibAVFoundation, err = purego.Dlopen("/System/Library/Frameworks/AVFoundation.framework/AVFoundation", purego.RTLD_GLOBAL|purego.RTLD_NOW); err != nil {
			darwinLoadErr = fmt.Errorf("%w: load AVFoundation: %v", media.ErrRuntimeMissing, err)
			return
		}
		if darwinLibIOSurface, err = purego.Dlopen("/System/Library/Frameworks/IOSurface.framework/IOSurface", purego.RTLD_GLOBAL|purego.RTLD_NOW); err != nil {
			darwinLoadErr = fmt.Errorf("%w: load IOSurface: %v", media.ErrRuntimeMissing, err)
			return
		}

		for _, cls := range []string{"AVPlayer", "AVURLAsset", "AVPlayerItem", "AVPlayerItemVideoOutput"} {
			if objc.GetClass(cls) == 0 {
				darwinLoadErr = fmt.Errorf("%w: AVFoundation class %s unavailable", media.ErrRuntimeMissing, cls)
				return
			}
		}

		if darwinMsgSendAddr, err = purego.Dlsym(darwinLibObjC, "objc_msgSend"); err != nil {
			darwinLoadErr = fmt.Errorf("%w: dlsym objc_msgSend: %v", media.ErrRuntimeMissing, err)
			return
		}
		darwinMsgSendStretAddr = darwinMsgSendAddr
		if runtime.GOARCH == "amd64" {
			if darwinMsgSendStretAddr, err = purego.Dlsym(darwinLibObjC, "objc_msgSend_stret"); err != nil {
				darwinLoadErr = fmt.Errorf("%w: dlsym objc_msgSend_stret: %v", media.ErrRuntimeMissing, err)
				return
			}
		}
		if darwinPoolPushAddr, err = purego.Dlsym(darwinLibObjC, "objc_autoreleasePoolPush"); err != nil {
			darwinLoadErr = fmt.Errorf("%w: dlsym objc_autoreleasePoolPush: %v", media.ErrRuntimeMissing, err)
			return
		}
		if darwinPoolPopAddr, err = purego.Dlsym(darwinLibObjC, "objc_autoreleasePoolPop"); err != nil {
			darwinLoadErr = fmt.Errorf("%w: dlsym objc_autoreleasePoolPop: %v", media.ErrRuntimeMissing, err)
			return
		}

		reqSyms := []struct {
			lib  uintptr
			name string
			dst  *uintptr
		}{
			{darwinLibCF, "CFRelease", &darwinSymCFRelease},
			{darwinLibCF, "CFEqual", &darwinSymCFEqual},
			{darwinLibCoreMedia, "CMClockGetHostTimeClock", &darwinSymCMClockGetHostTimeClock},
			{darwinLibCoreMedia, "CMClockGetTime", &darwinSymCMClockGetTime},
			{darwinLibCoreMedia, "CMFormatDescriptionGetMediaSubType", &darwinSymCMFormatDescriptionGetSubType},
			{darwinLibCoreVideo, "CVPixelBufferGetIOSurface", &darwinSymCVPixelBufferGetIOSurface},
			{darwinLibCoreVideo, "CVPixelBufferGetWidth", &darwinSymCVPixelBufferGetWidth},
			{darwinLibCoreVideo, "CVPixelBufferGetHeight", &darwinSymCVPixelBufferGetHeight},
			{darwinLibCoreVideo, "CVPixelBufferGetPixelFormatType", &darwinSymCVPixelBufferGetPixelFormatType},
			{darwinLibCoreVideo, "CVBufferRetain", &darwinSymCVBufferRetain},
			{darwinLibCoreVideo, "CVBufferRelease", &darwinSymCVBufferRelease},
			{darwinLibCoreVideo, "CVPixelBufferCreate", &darwinSymCVPixelBufferCreate},
			{darwinLibCoreVideo, "CVPixelBufferLockBaseAddress", &darwinSymCVPixelBufferLockBaseAddress},
			{darwinLibCoreVideo, "CVPixelBufferUnlockBaseAddress", &darwinSymCVPixelBufferUnlockBaseAddress},
			{darwinLibCoreVideo, "CVPixelBufferGetBaseAddress", &darwinSymCVPixelBufferGetBaseAddress},
			{darwinLibCoreVideo, "CVPixelBufferGetBytesPerRow", &darwinSymCVPixelBufferGetBytesPerRow},
			{darwinLibIOSurface, "IOSurfaceGetID", &darwinSymIOSurfaceGetID},
			{darwinLibIOSurface, "IOSurfaceGetWidth", &darwinSymIOSurfaceGetWidth},
			{darwinLibIOSurface, "IOSurfaceGetHeight", &darwinSymIOSurfaceGetHeight},
			{darwinLibIOSurface, "IOSurfaceGetPlaneCount", &darwinSymIOSurfaceGetPlaneCount},
			{darwinLibIOSurface, "IOSurfaceGetPixelFormat", &darwinSymIOSurfaceGetPixelFormat},
		}
		for _, s := range reqSyms {
			addr, serr := purego.Dlsym(s.lib, s.name)
			if serr != nil {
				darwinLoadErr = fmt.Errorf("%w: dlsym %s: %v", media.ErrRuntimeMissing, s.name, serr)
				return
			}
			*s.dst = addr
		}

		// Prefer CVBufferCopyAttachment (macOS 12+); fall back to CVBufferGetAttachment.
		darwinSymCVBufferCopyAttachment, _ = purego.Dlsym(darwinLibCoreVideo, "CVBufferCopyAttachment")
		darwinSymCVBufferGetAttachment, _ = purego.Dlsym(darwinLibCoreVideo, "CVBufferGetAttachment")
		if darwinSymCVBufferCopyAttachment == 0 && darwinSymCVBufferGetAttachment == 0 {
			darwinLoadErr = fmt.Errorf("%w: neither CVBufferCopyAttachment nor CVBufferGetAttachment available", media.ErrRuntimeMissing)
			return
		}

		reqGlobals := []struct {
			lib  uintptr
			name string
			dst  *uintptr
		}{
			{darwinLibCoreVideo, "kCVPixelBufferPixelFormatTypeKey", &darwinKeyCVPixelFormatType},
			{darwinLibCoreVideo, "kCVPixelBufferIOSurfacePropertiesKey", &darwinKeyCVIOSurfaceProperties},
			{darwinLibCoreVideo, "kCVPixelBufferMetalCompatibilityKey", &darwinKeyCVMetalCompatibility},
			{darwinLibCoreVideo, "kCVImageBufferYCbCrMatrixKey", &darwinKeyCVYCbCrMatrix},
			{darwinLibCoreVideo, "kCVImageBufferYCbCrMatrix_ITU_R_709_2", &darwinValCVYCbCrMatrixBT709},
			{darwinLibCoreVideo, "kCVImageBufferYCbCrMatrix_ITU_R_601_4", &darwinValCVYCbCrMatrixBT601},
			{darwinLibCoreVideo, "kCVImageBufferYCbCrMatrix_ITU_R_2020", &darwinValCVYCbCrMatrixBT2020},
			{darwinLibAVFoundation, "AVMediaTypeVideo", &darwinAVMediaTypeVideo},
			{darwinLibAVFoundation, "AVMediaTypeAudio", &darwinAVMediaTypeAudio},
			{darwinLibAVFoundation, "AVPlayerItemDidPlayToEndTimeNotification", &darwinAVNotifDidPlayToEndTime},
			{darwinLibAVFoundation, "AVPlayerItemFailedToPlayToEndTimeNotification", &darwinAVNotifFailedToPlayToEndTime},
			{darwinLibAVFoundation, "AVPlayerItemFailedToPlayToEndTimeErrorKey", &darwinAVKeyFailedToPlayToEndError},
		}
		for _, g := range reqGlobals {
			val, gerr := darwinReadGlobalPtr(g.lib, g.name)
			if gerr != nil || val == 0 {
				darwinLoadErr = fmt.Errorf("%w: resolve %s: %v", media.ErrRuntimeMissing, g.name, gerr)
				return
			}
			*g.dst = val
		}
		darwinAVURLAssetHTTPHeaderFieldsKey, _ = darwinReadGlobalPtr(darwinLibAVFoundation, "AVURLAssetHTTPHeaderFieldsKey")

		darwinSelCurrentTime = objc.RegisterName("currentTime")
		darwinSelDuration = objc.RegisterName("duration")
		darwinSelItemTimeForHostTime = objc.RegisterName("itemTimeForHostTime:")
		darwinSelHasNewPixelBuffer = objc.RegisterName("hasNewPixelBufferForItemTime:")
		darwinSelCopyPixelBuffer = objc.RegisterName("copyPixelBufferForItemTime:itemTimeForDisplay:")
		darwinSelSeekToTime = objc.RegisterName("seekToTime:toleranceBefore:toleranceAfter:completionHandler:")
		darwinSelRate = objc.RegisterName("rate")
		darwinSelSetRate = objc.RegisterName("setRate:")
		darwinSelVolume = objc.RegisterName("volume")
		darwinSelSetVolume = objc.RegisterName("setVolume:")
		darwinSelNaturalSize = objc.RegisterName("naturalSize")
		darwinSelPreferredTransform = objc.RegisterName("preferredTransform")
		darwinSelNominalFrameRate = objc.RegisterName("nominalFrameRate")
		darwinSelStartSessionAtSourceTime = objc.RegisterName("startSessionAtSourceTime:")
		darwinSelAppendPixelBufferAtTime = objc.RegisterName("appendPixelBuffer:withPresentationTime:")
		darwinSelSetTransform = objc.RegisterName("setTransform:")
	})
	return darwinLoadErr
}

var (
	darwinCacheMu  sync.RWMutex
	darwinSelCache = map[string]objc.SEL{}
	darwinClsCache = map[string]darwinID{}
)

func darwinSel(name string) objc.SEL {
	darwinCacheMu.RLock()
	s, ok := darwinSelCache[name]
	darwinCacheMu.RUnlock()
	if ok {
		return s
	}
	s = objc.RegisterName(name)
	darwinCacheMu.Lock()
	darwinSelCache[name] = s
	darwinCacheMu.Unlock()
	return s
}

func darwinClass(name string) darwinID {
	darwinCacheMu.RLock()
	c, ok := darwinClsCache[name]
	darwinCacheMu.RUnlock()
	if ok {
		return c
	}
	c = darwinID(objc.GetClass(name))
	if c == 0 {
		panic("etch-video/darwin: Objective-C class " + name + " not found")
	}
	darwinCacheMu.Lock()
	darwinClsCache[name] = c
	darwinCacheMu.Unlock()
	return c
}

func darwinReenterMsg(fn, a0, a1 uintptr, args []uintptr) darwinID {
	switch len(args) {
	case 0:
		return darwinID(c0rt.ReenterGP2(fn, a0, a1))
	case 1:
		return darwinID(c0rt.ReenterGP3(fn, a0, a1, args[0]))
	case 2:
		return darwinID(c0rt.ReenterGP4(fn, a0, a1, args[0], args[1]))
	case 3:
		return darwinID(c0rt.ReenterGP5(fn, a0, a1, args[0], args[1], args[2]))
	case 4:
		return darwinID(c0rt.ReenterGP6(fn, a0, a1, args[0], args[1], args[2], args[3]))
	case 5:
		return darwinID(c0rt.ReenterGP7(fn, a0, a1, args[0], args[1], args[2], args[3], args[4]))
	case 6:
		return darwinID(c0rt.ReenterGP8(fn, a0, a1, args[0], args[1], args[2], args[3], args[4], args[5]))
	default:
		panic(fmt.Sprintf("etch-video/darwin: objc send supports at most 6 arguments, got %d", len(args)))
	}
}

//go:uintptrescapes
func darwinSend(obj darwinID, selector string, args ...uintptr) darwinID {
	if obj == 0 {
		return 0
	}
	return darwinReenterMsg(darwinMsgSendAddr, uintptr(obj), uintptr(darwinSel(selector)), args)
}

//go:uintptrescapes
func darwinSendBool(obj darwinID, selector string, args ...uintptr) bool {
	return byte(darwinSend(obj, selector, args...)) != 0
}

//go:uintptrescapes
func darwinSendInt(obj darwinID, selector string, args ...uintptr) int {
	return int(darwinSend(obj, selector, args...))
}

func darwinRespondsTo(obj darwinID, selector string) bool {
	return obj != 0 && darwinSendBool(obj, "respondsToSelector:", uintptr(darwinSel(selector)))
}

func darwinBoolArg(b bool) uintptr {
	if b {
		return 1
	}
	return 0
}

func darwinRetain(obj darwinID) darwinID {
	if obj == 0 {
		return 0
	}
	return darwinSend(obj, "retain")
}

func darwinRelease(obj darwinID) {
	if obj != 0 {
		darwinSend(obj, "release")
	}
}

func darwinAutorelease(obj darwinID) darwinID {
	if obj == 0 {
		return 0
	}
	return darwinSend(obj, "autorelease")
}

func darwinAlloc(className string) darwinID {
	return darwinSend(darwinSend(darwinClass(className), "alloc"), "init")
}

const darwinUTF8Encoding = 4 // NSUTF8StringEncoding

func darwinNSString(s string) darwinID {
	var ptr unsafe.Pointer
	if len(s) > 0 {
		ptr = unsafe.Pointer(unsafe.StringData(s))
	}
	str := darwinSend(darwinSend(darwinClass("NSString"), "alloc"), "initWithBytes:length:encoding:",
		uintptr(ptr), uintptr(len(s)), darwinUTF8Encoding)
	runtime.KeepAlive(s)
	return darwinAutorelease(str)
}

func darwinGoString(str darwinID) string {
	if str == 0 {
		return ""
	}
	p := darwinSend(str, "UTF8String")
	if p == 0 {
		return ""
	}
	n := darwinSendInt(str, "lengthOfBytesUsingEncoding:", darwinUTF8Encoding)
	if n <= 0 {
		return ""
	}
	return string(unsafe.Slice(*(**byte)(unsafe.Pointer(&p)), n))
}

func darwinNSNumberUint32(v uint32) darwinID {
	return darwinSend(darwinClass("NSNumber"), "numberWithUnsignedInt:", uintptr(v))
}

func darwinNSNumberInt(v int) darwinID {
	return darwinSend(darwinClass("NSNumber"), "numberWithInteger:", uintptr(v))
}

func darwinNSBool(v bool) darwinID {
	return darwinSend(darwinClass("NSNumber"), "numberWithBool:", darwinBoolArg(v))
}

func darwinNSErrorDesc(nsErr darwinID) string {
	if nsErr == 0 {
		return ""
	}
	desc := darwinGoString(darwinSend(nsErr, "localizedDescription"))
	if desc != "" {
		return desc
	}
	domain := darwinGoString(darwinSend(nsErr, "domain"))
	code := darwinSendInt(nsErr, "code")
	if domain != "" {
		return fmt.Sprintf("%s (%d)", domain, code)
	}
	return fmt.Sprintf("AVFoundation error %d", code)
}

func darwinHostTimeSeconds() float64 {
	clock := darwinCMClockGetHostTimeClock()
	if clock == 0 {
		return 0
	}
	t := darwinCMClockGetTime(clock)
	sec, _ := t.seconds()
	return sec
}

// darwinInspectYCbCrMatrix reads kCVImageBufferYCbCrMatrixKey from pb.
func darwinInspectYCbCrMatrix(pb uintptr) gpu.YCbCrColorSpace {
	if pb == 0 || darwinKeyCVYCbCrMatrix == 0 {
		return gpu.YCbCrBT709
	}
	var att uintptr
	owned := false
	if darwinSymCVBufferCopyAttachment != 0 {
		att = darwinCVBufferCopyAttachment(pb, darwinKeyCVYCbCrMatrix, nil)
		owned = true
	} else if darwinSymCVBufferGetAttachment != 0 {
		att = darwinCVBufferGetAttachment(pb, darwinKeyCVYCbCrMatrix, nil)
	}
	if att == 0 {
		return gpu.YCbCrBT709
	}
	if owned {
		defer darwinCFRelease(att)
	}
	if darwinValCVYCbCrMatrixBT601 != 0 && darwinCFEqual(att, darwinValCVYCbCrMatrixBT601) {
		return gpu.YCbCrBT601
	}
	if darwinValCVYCbCrMatrixBT2020 != 0 && darwinCFEqual(att, darwinValCVYCbCrMatrixBT2020) {
		return gpu.YCbCrBT2020
	}
	return gpu.YCbCrBT709
}

// darwinPixelFormatInfo maps a CoreVideo OSType pixel format to Etch's TextureFormat and YCbCrRange.
func darwinPixelFormatInfo(pf uint32) (gpu.TextureFormat, gpu.YCbCrRange) {
	switch pf {
	case darwinPixFmt420f:
		return gpu.TexFormatNV12, gpu.YCbCrRangeFull
	case darwinPixFmt420v:
		return gpu.TexFormatNV12, gpu.YCbCrRangeLimited
	case darwinPixFmtF420:
		return gpu.TexFormatI420, gpu.YCbCrRangeFull
	case darwinPixFmtY420:
		return gpu.TexFormatI420, gpu.YCbCrRangeLimited
	case darwinPixFmtBGRA:
		return gpu.TexFormatBGRA8Premul, gpu.YCbCrRangeFull
	case darwinPixFmtRGBA:
		return gpu.TexFormatRGBA8Premul, gpu.YCbCrRangeFull
	default:
		return gpu.TexFormatNV12, gpu.YCbCrRangeLimited
	}
}

// darwinRotationFromTransform extracts the canonical clockwise display rotation
// (0, 90, 180, 270) from an AVAssetTrack preferredTransform matrix.
func darwinRotationFromTransform(xf darwinAffineTransform) int {
	if xf.A == 0 && xf.B == 0 {
		return 0
	}
	deg := int(math.Round(math.Atan2(xf.B, xf.A) * 180.0 / math.Pi))
	return media.NormalizeRotation(deg)
}

// darwinCodecNameFromFourCC converts a CoreMedia codec FourCC to a friendly name.
func darwinCodecNameFromFourCC(cc uint32) string {
	switch cc {
	case 0x61766331, 0x61766333: // 'avc1', 'avc3'
		return "h264"
	case 0x68766331, 0x68657631: // 'hvc1', 'hev1'
		return "hevc"
	case 0x76703039: // 'vp09'
		return "vp9"
	case 0x61763031: // 'av01'
		return "av1"
	case 0x6d703476: // 'mp4v'
		return "mpeg4"
	case 0x61706368, 0x6170636e, 0x61706373, 0x6170636f, 0x61703468: // ProRes variants
		return "prores"
	}
	b := [4]byte{
		byte(cc >> 24),
		byte(cc >> 16),
		byte(cc >> 8),
		byte(cc),
	}
	var sb strings.Builder
	for _, c := range b {
		if c >= 0x20 && c <= 0x7e {
			sb.WriteByte(c)
		}
	}
	return strings.TrimSpace(sb.String())
}

// Objective-C observer class registry (thread-safe; AVFoundation KVO &
// NSNotificationCenter callbacks may fire on arbitrary GCD worker threads).
var (
	darwinObserverClassOnce sync.Once
	darwinObserverClassErr  error

	darwinObserverMu sync.RWMutex
	darwinObservers  = map[darwinID]*darwinBackend{}
)

func darwinRegisterObserver(obs darwinID, b *darwinBackend) {
	darwinObserverMu.Lock()
	darwinObservers[obs] = b
	darwinObserverMu.Unlock()
}

func darwinUnregisterObserver(obs darwinID) {
	if obs == 0 {
		return
	}
	darwinObserverMu.Lock()
	delete(darwinObservers, obs)
	darwinObserverMu.Unlock()
}

func darwinLookupObserver(obs darwinID) *darwinBackend {
	darwinObserverMu.RLock()
	b := darwinObservers[obs]
	darwinObserverMu.RUnlock()
	return b
}

func ensureDarwinObserverClass() error {
	if err := ensureDarwinVideoLoaded(); err != nil {
		return err
	}
	darwinObserverClassOnce.Do(func() {
		const className = "EtchVideoObserver"
		if objc.GetClass(className) != 0 {
			return
		}
		superCls := objc.GetClass("NSObject")
		if superCls == 0 {
			darwinObserverClassErr = errors.New("etch-video/darwin: NSObject class unavailable")
			return
		}
		_, err := objc.RegisterClass(className, superCls, nil, nil, []objc.MethodDef{
			{
				Cmd: darwinSel("observeValueForKeyPath:ofObject:change:context:"),
				Fn: func(self darwinID, _ objc.SEL, keyPath, object, change darwinID, ctx uintptr) {
					b := darwinLookupObserver(self)
					if b == nil {
						return
					}
					b.handleKVO(keyPath, object)
				},
			},
			{
				Cmd: darwinSel("playerItemDidReachEnd:"),
				Fn: func(self darwinID, _ objc.SEL, notif darwinID) {
					b := darwinLookupObserver(self)
					if b == nil {
						return
					}
					b.handleDidPlayToEnd(notif)
				},
			},
			{
				Cmd: darwinSel("playerItemFailedToReachEnd:"),
				Fn: func(self darwinID, _ objc.SEL, notif darwinID) {
					b := darwinLookupObserver(self)
					if b == nil {
						return
					}
					b.handleFailedToPlayToEnd(notif)
				},
			},
		})
		if err != nil && objc.GetClass(className) == 0 {
			darwinObserverClassErr = fmt.Errorf("etch-video/darwin: register %s: %w", className, err)
		}
	})
	return darwinObserverClassErr
}
