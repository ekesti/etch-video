//go:build darwin && !ios

package engine

import (
	"testing"

	"github.com/ebitengine/purego"
)

// DarwinGenerateTestMP4 exposes the AVAssetWriter synthetic H.264 MP4 generator
// for external package engine_test live Metal rendering tests.
func DarwinGenerateTestMP4(t testing.TB, width, height, fps, frameCount, rotation int) string {
	return darwinGenerateTestMP4(t, width, height, fps, frameCount, rotation)
}

// DarwinGlobalActivePixelBuffers reports total retained CVPixelBufferRefs
// across all darwinBackend instances.
func DarwinGlobalActivePixelBuffers() int64 {
	return darwinGlobalActiveBuffers.Load()
}

// DarwinPumpMainRunLoop pumps macOS's main CFRunLoop (draining dispatch_get_main_queue()
// so AVPlayerItem status KVO and end-of-item notifications fire in headless go test
// processes without requiring AppKit/WindowServer) until stop is closed.
// MUST be called on the main OS thread (runtime.LockOSThread in init).
func DarwinPumpMainRunLoop(stop <-chan struct{}) {
	if err := ensureDarwinVideoLoaded(); err != nil {
		<-stop
		return
	}
	defaultMode, err := darwinReadGlobalPtr(darwinLibCF, "kCFRunLoopDefaultMode")
	if err != nil || defaultMode == 0 {
		<-stop
		return
	}
	var cfRunLoopRunInMode func(mode uintptr, seconds float64, returnAfterSourceHandled bool) int32
	purego.RegisterLibFunc(&cfRunLoopRunInMode, darwinLibCF, "CFRunLoopRunInMode")

	for {
		select {
		case <-stop:
			return
		default:
			cfRunLoopRunInMode(defaultMode, 0.01, false)
		}
	}
}
