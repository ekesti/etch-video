//go:build darwin && !ios

package engine

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/ebitengine/purego/objc"

	"ekesti.dev/etch/gfx/gpu"

	"ekesti.dev/etch-video/media"
)

// darwinGenerateTestMP4 encodes a real H.264 MP4 test clip via macOS
// AVAssetWriter + VideoToolbox hardware encoder (zero external dependencies).
// Frames [0, frameCount/2) are filled with solid BT.709 red (220, 20, 20) and
// frames [frameCount/2, frameCount) are filled with solid BT.709 green (20, 200, 30),
// making seek-while-paused and Metal color accuracy directly verifiable.
func darwinGenerateTestMP4(t testing.TB, width, height, fps, frameCount, rotation int) string {
	t.Helper()
	if err := ensureDarwinVideoLoaded(); err != nil {
		t.Fatalf("ensureDarwinVideoLoaded: %v", err)
	}

	outPath := filepath.Join(t.TempDir(), fmt.Sprintf("test_%dx%d_r%d.mp4", width, height, rotation))

	mustAVConst := func(name string) uintptr {
		v, err := darwinReadGlobalPtr(darwinLibAVFoundation, name)
		if err != nil || v == 0 {
			t.Fatalf("resolve AVFoundation %s: %v", name, err)
		}
		return v
	}
	mustCVConst := func(name string) uintptr {
		v, err := darwinReadGlobalPtr(darwinLibCoreVideo, name)
		if err != nil || v == 0 {
			t.Fatalf("resolve CoreVideo %s: %v", name, err)
		}
		return v
	}

	avFileTypeMPEG4 := mustAVConst("AVFileTypeMPEG4")
	avVideoCodecKey := mustAVConst("AVVideoCodecKey")
	avVideoCodecTypeH264 := mustAVConst("AVVideoCodecTypeH264")
	avVideoWidthKey := mustAVConst("AVVideoWidthKey")
	avVideoHeightKey := mustAVConst("AVVideoHeightKey")
	avVideoColorPropsKey := mustAVConst("AVVideoColorPropertiesKey")
	avColorPrimariesKey := mustAVConst("AVVideoColorPrimariesKey")
	avTransferFnKey := mustAVConst("AVVideoTransferFunctionKey")
	avYCbCrMatrixKey := mustAVConst("AVVideoYCbCrMatrixKey")
	avPrimaries709 := mustAVConst("AVVideoColorPrimaries_ITU_R_709_2")
	avTransfer709 := mustAVConst("AVVideoTransferFunction_ITU_R_709_2")
	avMatrix709 := mustAVConst("AVVideoYCbCrMatrix_ITU_R_709_2")
	cvWidthKey := mustCVConst("kCVPixelBufferWidthKey")
	cvHeightKey := mustCVConst("kCVPixelBufferHeightKey")

	done := make(chan error, 1)
	var writer, input, adaptor darwinID

	darwinWithPool(func() {
		nsURL := darwinSend(darwinClass("NSURL"), "fileURLWithPath:", uintptr(darwinNSString(outPath)))
		var nsErr darwinID
		writer = darwinSend(darwinSend(darwinClass("AVAssetWriter"), "alloc"),
			"initWithURL:fileType:error:", uintptr(nsURL), avFileTypeMPEG4, uintptr(unsafe.Pointer(&nsErr)))
		if writer == 0 {
			t.Fatalf("AVAssetWriter init failed: %s", darwinNSErrorDesc(nsErr))
		}

		colorProps := darwinSend(darwinClass("NSMutableDictionary"), "dictionary")
		darwinSend(colorProps, "setObject:forKey:", avPrimaries709, avColorPrimariesKey)
		darwinSend(colorProps, "setObject:forKey:", avTransfer709, avTransferFnKey)
		darwinSend(colorProps, "setObject:forKey:", avMatrix709, avYCbCrMatrixKey)

		settings := darwinSend(darwinClass("NSMutableDictionary"), "dictionary")
		darwinSend(settings, "setObject:forKey:", avVideoCodecTypeH264, avVideoCodecKey)
		darwinSend(settings, "setObject:forKey:", uintptr(darwinNSNumberInt(width)), avVideoWidthKey)
		darwinSend(settings, "setObject:forKey:", uintptr(darwinNSNumberInt(height)), avVideoHeightKey)
		darwinSend(settings, "setObject:forKey:", uintptr(colorProps), avVideoColorPropsKey)

		input = darwinRetain(darwinSend(darwinClass("AVAssetWriterInput"),
			"assetWriterInputWithMediaType:outputSettings:", darwinAVMediaTypeVideo, uintptr(settings)))
		if input == 0 {
			t.Fatal("AVAssetWriterInput creation failed")
		}
		darwinSend(input, "setExpectsMediaDataInRealTime:", 0)

		if rotation != 0 {
			var xf darwinAffineTransform
			switch media.NormalizeRotation(rotation) {
			case 90:
				xf = darwinAffineTransform{A: 0, B: 1, C: -1, D: 0}
			case 180:
				xf = darwinAffineTransform{A: -1, B: 0, C: 0, D: -1}
			case 270:
				xf = darwinAffineTransform{A: 0, B: -1, C: 1, D: 0}
			default:
				xf = darwinAffineTransform{A: 1, B: 0, C: 0, D: 1}
			}
			darwinMsgSetTransform(input, darwinSelSetTransform, xf)
		}

		if !darwinSendBool(writer, "canAddInput:", uintptr(input)) {
			t.Fatal("AVAssetWriter cannot add video input")
		}
		darwinSend(writer, "addInput:", uintptr(input))

		srcAttrs := darwinSend(darwinClass("NSMutableDictionary"), "dictionary")
		darwinSend(srcAttrs, "setObject:forKey:", uintptr(darwinNSNumberUint32(darwinPixFmtBGRA)), darwinKeyCVPixelFormatType)
		darwinSend(srcAttrs, "setObject:forKey:", uintptr(darwinNSNumberInt(width)), cvWidthKey)
		darwinSend(srcAttrs, "setObject:forKey:", uintptr(darwinNSNumberInt(height)), cvHeightKey)

		adaptor = darwinRetain(darwinSend(darwinClass("AVAssetWriterInputPixelBufferAdaptor"),
			"assetWriterInputPixelBufferAdaptorWithAssetWriterInput:sourcePixelBufferAttributes:",
			uintptr(input), uintptr(srcAttrs)))
		if adaptor == 0 {
			t.Fatal("AVAssetWriterInputPixelBufferAdaptor creation failed")
		}

		if !darwinSendBool(writer, "startWriting") {
			werr := darwinSend(writer, "error")
			t.Fatalf("AVAssetWriter startWriting failed: %s", darwinNSErrorDesc(werr))
		}
		darwinMsgSetCMTime(writer, darwinSelStartSessionAtSourceTime, darwinCMTimeZero)
	})

	defer darwinWithPool(func() {
		darwinRelease(adaptor)
		darwinRelease(input)
		darwinRelease(writer)
	})

	half := frameCount / 2
	for i := 0; i < frameCount; i++ {
		deadline := time.Now().Add(5 * time.Second)
		for {
			var ready bool
			darwinWithPool(func() {
				ready = darwinSendBool(input, "isReadyForMoreMediaData")
			})
			if ready {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("AVAssetWriterInput timed out waiting for readiness at frame %d", i)
			}
			time.Sleep(time.Millisecond)
		}

		var pb uintptr
		if st := darwinCVPixelBufferCreate(0, uintptr(width), uintptr(height), darwinPixFmtBGRA, 0, &pb); st != 0 || pb == 0 {
			t.Fatalf("CVPixelBufferCreate failed: status=%d", st)
		}
		darwinCVPixelBufferLockBaseAddress(pb, 0)
		base := darwinCVPixelBufferGetBaseAddress(pb)
		bpr := int(darwinCVPixelBufferGetBytesPerRow(pb))
		buf := unsafe.Slice((*byte)(base), bpr*height)

		// BGRA pixel order: solid red for first half, solid green for second half.
		var r, g, b byte = 220, 20, 20
		if i >= half {
			r, g, b = 20, 200, 30
		}
		for y := 0; y < height; y++ {
			row := buf[y*bpr : y*bpr+width*4]
			for x := 0; x < width; x++ {
				off := x * 4
				row[off+0] = b
				row[off+1] = g
				row[off+2] = r
				row[off+3] = 255
			}
		}
		darwinCVPixelBufferUnlockBaseAddress(pb, 0)

		pts := darwinCMTime{Value: int64(i), Timescale: int32(fps), Flags: darwinCMTimeFlagValid}
		var appended bool
		darwinWithPool(func() {
			appended = darwinMsgAppendPB(adaptor, darwinSelAppendPixelBufferAtTime, pb, pts)
		})
		darwinCVBufferRelease(pb)
		if !appended {
			var errStr string
			darwinWithPool(func() {
				errStr = darwinNSErrorDesc(darwinSend(writer, "error"))
			})
			t.Fatalf("appendPixelBuffer failed at frame %d: %s", i, errStr)
		}
	}

	darwinWithPool(func() {
		darwinSend(input, "markAsFinished")
		blk := objc.NewBlock(func(_ objc.Block) {
			var werr error
			darwinWithPool(func() {
				if st := darwinSendInt(writer, "status"); st != 2 { // AVAssetWriterStatusCompleted = 2
					werr = fmt.Errorf("writer status=%d err=%s", st, darwinNSErrorDesc(darwinSend(writer, "error")))
				}
			})
			done <- werr
		})
		defer blk.Release()
		darwinSend(writer, "finishWritingWithCompletionHandler:", uintptr(blk))
	})

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("finishWriting: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for AVAssetWriter finishWriting")
	}

	return outPath
}

func waitForDarwinFrame(t *testing.T, b Backend, frameCh <-chan struct{}, timeout time.Duration) gpu.ExternalTextureDesc {
	t.Helper()
	deadline := time.After(timeout)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if desc, ok := b.NextFrame(); ok {
			return desc
		}
		select {
		case <-frameCh:
		case <-tick.C:
		case <-deadline:
			t.Fatalf("timed out after %v waiting for video frame (state=%v)", timeout, b.State())
		}
	}
}

func TestDarwinProbe(t *testing.T) {
	p := Probe()
	if !p.Available {
		t.Fatalf("Probe().Available = false, details=%q", p.Details)
	}
	if p.Backend != "avfoundation" {
		t.Fatalf("Probe().Backend = %q, want avfoundation", p.Backend)
	}
	if !p.ZeroCopy {
		t.Fatal("Probe().ZeroCopy = false, want true")
	}
	if p.HandleKind != gpu.ExternalHandleIOSurface {
		t.Fatalf("Probe().HandleKind = %v, want ExternalHandleIOSurface", p.HandleKind)
	}
	if !p.HardwareDecode {
		t.Fatal("Probe().HardwareDecode = false, want true")
	}
	if len(p.PixelFormats) == 0 || p.PixelFormats[0] != gpu.TexFormatNV12 {
		t.Fatalf("Probe().PixelFormats = %v, want NV12 first", p.PixelFormats)
	}
}

func TestDarwinZeroCopyPlaybackSeekLoopAndLeakCheck(t *testing.T) {
	mp4Path := darwinGenerateTestMP4(t, 320, 240, 30, 36, 0) // 1.2 seconds @ 30fps

	readyCh := make(chan media.Metadata, 1)
	frameCh := make(chan struct{}, 64)
	endedCh := make(chan struct{}, 4)
	errCh := make(chan error, 4)

	be, err := New(media.Options{
		AutoPlay: false,
		Volume:   0.75,
		Muted:    true,
		Rate:     1.0,
	}, media.Callbacks{
		OnReady: func(m media.Metadata) {
			select {
			case readyCh <- m:
			default:
			}
		},
		OnFrame: func() {
			select {
			case frameCh <- struct{}{}:
			default:
			}
		},
		OnEnded: func() {
			select {
			case endedCh <- struct{}{}:
			default:
			}
		},
		OnError: func(e error) {
			select {
			case errCh <- e:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	db := be.(*darwinBackend)
	defer func() {
		_ = be.Close()
		if leaked := db.ActivePixelBuffers(); leaked != 0 {
			t.Errorf("leaked %d CVPixelBuffers after Close", leaked)
		}
	}()

	if err := be.Open(media.FromFile(mp4Path)); err != nil {
		t.Fatalf("Open: %v", err)
	}

	var meta media.Metadata
	select {
	case meta = <-readyCh:
	case e := <-errCh:
		t.Fatalf("unexpected OnError during Open: %v", e)
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for OnReady (state=%v)", be.State())
	}

	if !meta.HasVideo || meta.Width != 320 || meta.Height != 240 {
		t.Fatalf("unexpected video metadata: %+v", meta)
	}
	if meta.Duration < 900*time.Millisecond || meta.Duration > 2*time.Second {
		t.Fatalf("Duration = %v, want ~1.2s", meta.Duration)
	}
	if meta.Codec != "h264" {
		t.Fatalf("Codec = %q, want h264", meta.Codec)
	}
	if meta.Rotation != 0 {
		t.Fatalf("Rotation = %d, want 0", meta.Rotation)
	}

	// Verify initial paused frame is zero-copy IOSurface NV12 with non-zero IOSurfaceRef.
	desc1 := waitForDarwinFrame(t, be, frameCh, 5*time.Second)
	if desc1.Kind != gpu.ExternalHandleIOSurface {
		desc1.OnRelease()
		t.Fatalf("Kind = %v, want ExternalHandleIOSurface", desc1.Kind)
	}
	if desc1.Format != gpu.TexFormatNV12 {
		desc1.OnRelease()
		t.Fatalf("Format = %v, want TexFormatNV12", desc1.Format)
	}
	if desc1.BackendHint != gpu.BackendMetal {
		desc1.OnRelease()
		t.Fatalf("BackendHint = %v, want BackendMetal", desc1.BackendHint)
	}
	if desc1.Handle == 0 {
		desc1.OnRelease()
		t.Fatal("IOSurface handle is 0")
	}
	if id := darwinIOSurfaceGetID(desc1.Handle); id == 0 {
		desc1.OnRelease()
		t.Fatal("IOSurfaceGetID returned 0")
	}
	if planes := darwinIOSurfaceGetPlaneCount(desc1.Handle); planes != 2 {
		desc1.OnRelease()
		t.Fatalf("IOSurface plane count = %d, want 2 (NV12)", planes)
	}
	if desc1.Width != 320 || desc1.Height != 240 {
		desc1.OnRelease()
		t.Fatalf("frame size = %dx%d, want 320x240", desc1.Width, desc1.Height)
	}
	if desc1.ColorSpace != gpu.YCbCrBT709 {
		desc1.OnRelease()
		t.Fatalf("ColorSpace = %v, want BT.709", desc1.ColorSpace)
	}
	if desc1.Range != gpu.YCbCrRangeLimited {
		desc1.OnRelease()
		t.Fatalf("Range = %v, want limited", desc1.Range)
	}
	if db.ActivePixelBuffers() != 1 {
		desc1.OnRelease()
		t.Fatalf("ActivePixelBuffers = %d, want 1 before release", db.ActivePixelBuffers())
	}
	// Verify OnRelease is idempotent and decrements buffer count strictly once.
	desc1.OnRelease()
	desc1.OnRelease()
	if db.ActivePixelBuffers() != 0 {
		t.Fatalf("ActivePixelBuffers = %d, want 0 after release", db.ActivePixelBuffers())
	}

	// Verify Volume, Muted, and Rate controls.
	if err := be.SetVolume(0.4); err != nil || be.Volume() != 0.4 {
		t.Fatalf("SetVolume(0.4): err=%v got=%v", err, be.Volume())
	}
	if err := be.SetVolume(2.5); err != nil || be.Volume() != 1.0 {
		t.Fatalf("SetVolume clamp(2.5): err=%v got=%v", err, be.Volume())
	}
	if err := be.SetMuted(false); err != nil || be.Muted() {
		t.Fatalf("SetMuted(false): err=%v got=%v", err, be.Muted())
	}
	if err := be.SetMuted(true); err != nil || !be.Muted() {
		t.Fatalf("SetMuted(true): err=%v got=%v", err, be.Muted())
	}
	if err := be.SetRate(2.0); err != nil || be.Rate() != 2.0 {
		t.Fatalf("SetRate(2.0): err=%v got=%v", err, be.Rate())
	}

	// Seek while paused MUST update PTS and deliver a refreshed zero-copy frame.
	if err := be.Seek(800 * time.Millisecond); err != nil {
		t.Fatalf("Seek while paused: %v", err)
	}
	descSeek := waitForDarwinFrame(t, be, frameCh, 5*time.Second)
	if descSeek.Kind != gpu.ExternalHandleIOSurface || descSeek.Handle == 0 {
		descSeek.OnRelease()
		t.Fatalf("seek frame invalid: %+v", descSeek)
	}
	pts, hasPTS := db.LastFramePTS()
	descSeek.OnRelease()
	if !hasPTS || pts < 600*time.Millisecond {
		t.Fatalf("seek-while-paused frame PTS = %v (ok=%v), want >= 600ms", pts, hasPTS)
	}
	if pos := be.Position(); pos < 600*time.Millisecond {
		t.Fatalf("Position after paused seek = %v, want >= 600ms", pos)
	}

	// Play from 800ms at 2x speed without loop -> reaches StateEnded + OnEnded quickly.
	if err := be.Play(); err != nil {
		t.Fatalf("Play: %v", err)
	}
	var gotEnded bool
	endDeadline := time.After(5 * time.Second)
	for !gotEnded {
		select {
		case <-endedCh:
			gotEnded = true
		case <-frameCh:
			if d, ok := be.NextFrame(); ok {
				d.OnRelease()
			}
		case e := <-errCh:
			t.Fatalf("unexpected OnError during playback: %v", e)
		case <-endDeadline:
			t.Fatalf("timed out waiting for OnEnded (state=%v pos=%v dur=%v)", be.State(), be.Position(), be.Duration())
		}
	}
	if be.State() != media.StateEnded {
		t.Fatalf("State = %v, want ended", be.State())
	}
	if d, ok := be.NextFrame(); ok {
		d.OnRelease()
	}

	// Enable Loop and play through end -> must wrap around and stay Playing without OnEnded.
	if err := be.SetLoop(true); err != nil || !be.Loop() {
		t.Fatalf("SetLoop(true): err=%v got=%v", err, be.Loop())
	}
	if err := be.Seek(900 * time.Millisecond); err != nil {
		t.Fatalf("Seek before loop test: %v", err)
	}
	if err := be.Play(); err != nil {
		t.Fatalf("Play for loop test: %v", err)
	}

	// Wait for position to wrap back below 500ms while playing at 2x rate (~150ms to end + wrap).
	wrapped := false
	loopDeadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(loopDeadline) {
		if d, ok := be.NextFrame(); ok {
			d.OnRelease()
		}
		select {
		case <-endedCh:
			t.Fatal("OnEnded must not fire when Loop is enabled")
		default:
		}
		if pos := be.Position(); pos < 500*time.Millisecond && be.State() == media.StatePlaying {
			wrapped = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !wrapped {
		t.Fatalf("loop playback did not wrap cleanly (state=%v pos=%v)", be.State(), be.Position())
	}

	// Pause and verify Stats telemetry.
	if err := be.Pause(); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if be.State() != media.StatePaused {
		t.Fatalf("State after Pause = %v, want paused", be.State())
	}
	stats := be.Stats()
	if stats.Backend != "avfoundation" || !stats.ZeroCopy || stats.HandleKind != "iosurface" || stats.PixelFormat != "nv12" {
		t.Fatalf("unexpected Stats: %+v", stats)
	}
	if stats.FramesPresented == 0 {
		t.Fatal("Stats.FramesPresented = 0, want > 0")
	}

	// Close must be idempotent and leave zero active CVPixelBuffers.
	if err := be.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := be.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if err := be.Play(); !errors.Is(err, media.ErrClosed) {
		t.Fatalf("Play after Close = %v, want ErrClosed", err)
	}
	if db.ActivePixelBuffers() != 0 {
		t.Fatalf("ActivePixelBuffers after Close = %d, want 0", db.ActivePixelBuffers())
	}
}

func TestDarwinPreferredTransformRotation(t *testing.T) {
	mp4Path := darwinGenerateTestMP4(t, 160, 120, 30, 12, 90)

	readyCh := make(chan media.Metadata, 1)
	be, err := New(media.Options{AutoPlay: false, Muted: true}, media.Callbacks{
		OnReady: func(m media.Metadata) {
			select {
			case readyCh <- m:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer be.Close()

	if err := be.Open(media.FromFile(mp4Path)); err != nil {
		t.Fatalf("Open: %v", err)
	}

	select {
	case meta := <-readyCh:
		if meta.Rotation != 90 {
			t.Fatalf("Rotation = %d, want 90", meta.Rotation)
		}
		dw, dh := meta.DisplaySize()
		if dw != 120 || dh != 160 {
			t.Fatalf("DisplaySize = %dx%d, want 120x160 for 90-deg rotated 160x120 clip", dw, dh)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for rotated clip OnReady (state=%v)", be.State())
	}
}

func TestDarwinHTTPStreamingURL(t *testing.T) {
	mp4Path := darwinGenerateTestMP4(t, 160, 120, 30, 15, 0)
	var sawHeader atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Etch-Test") == "video" {
			sawHeader.Store(true)
		}
		http.ServeFile(w, r, mp4Path)
	}))
	defer srv.Close()

	readyCh := make(chan media.Metadata, 1)
	frameCh := make(chan struct{}, 16)
	errCh := make(chan error, 4)

	be, err := New(media.Options{AutoPlay: false, Muted: true}, media.Callbacks{
		OnReady: func(m media.Metadata) {
			select {
			case readyCh <- m:
			default:
			}
		},
		OnFrame: func() {
			select {
			case frameCh <- struct{}{}:
			default:
			}
		},
		OnError: func(e error) {
			select {
			case errCh <- e:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	db := be.(*darwinBackend)
	defer func() {
		_ = be.Close()
		if leaked := db.ActivePixelBuffers(); leaked != 0 {
			t.Errorf("leaked %d CVPixelBuffers after HTTP close", leaked)
		}
	}()

	src := media.Source{
		URL:     srv.URL + "/clip.mp4",
		Headers: map[string]string{"X-Etch-Test": "video"},
	}
	if err := be.Open(src); err != nil {
		t.Fatalf("Open HTTP URL: %v", err)
	}

	select {
	case meta := <-readyCh:
		if !meta.HasVideo || meta.Width != 160 || meta.Height != 120 {
			t.Fatalf("HTTP metadata mismatch: %+v", meta)
		}
	case e := <-errCh:
		t.Fatalf("HTTP OnError: %v", e)
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for HTTP OnReady (state=%v)", be.State())
	}

	desc := waitForDarwinFrame(t, be, frameCh, 5*time.Second)
	if desc.Kind != gpu.ExternalHandleIOSurface || desc.Handle == 0 {
		desc.OnRelease()
		t.Fatalf("expected IOSurface frame over HTTP, got %+v", desc)
	}
	desc.OnRelease()
	if !sawHeader.Load() {
		t.Log("note: AVURLAsset did not forward custom HTTP header on this macOS version")
	}
}

func TestDarwinErrorsAndRapidChurnNoLeaks(t *testing.T) {
	// 1. Missing file fails cleanly.
	errCh := make(chan error, 4)
	be, err := New(media.Options{Muted: true}, media.Callbacks{
		OnError: func(e error) {
			select {
			case errCh <- e:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := be.Open(media.FromFile(filepath.Join(t.TempDir(), "does-not-exist.mp4"))); err == nil {
		t.Fatal("expected error opening missing file")
	}
	if be.State() != media.StateError {
		t.Fatalf("State after missing file = %v, want error", be.State())
	}

	// 2. Corrupt file transitions to StateError + OnError asynchronously.
	corrupt := filepath.Join(t.TempDir(), "corrupt.mp4")
	if err := os.WriteFile(corrupt, []byte("not a valid mp4 container at all"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	// Drain previous error.
	for len(errCh) > 0 {
		<-errCh
	}
	if err := be.Open(media.FromFile(corrupt)); err != nil {
		t.Fatalf("Open corrupt returned sync error: %v", err)
	}
	select {
	case e := <-errCh:
		if !errors.Is(e, media.ErrDecode) {
			t.Fatalf("corrupt OnError = %v, want ErrDecode", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for corrupt file OnError (state=%v)", be.State())
	}
	_ = be.Close()

	// 3. Rapid Open/Close/re-open churn leaks zero CVPixelBuffers.
	mp4Path := darwinGenerateTestMP4(t, 160, 120, 30, 10, 0)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b, err := New(media.Options{AutoPlay: true, Muted: true}, media.Callbacks{})
			if err != nil {
				t.Errorf("New in churn: %v", err)
				return
			}
			db := b.(*darwinBackend)
			for j := 0; j < 3; j++ {
				if err := b.Open(media.FromFile(mp4Path)); err != nil {
					t.Errorf("Open in churn: %v", err)
					break
				}
				time.Sleep(25 * time.Millisecond)
				if d, ok := b.NextFrame(); ok {
					d.OnRelease()
				}
			}
			_ = b.Close()
			if leaked := db.ActivePixelBuffers(); leaked != 0 {
				t.Errorf("churn leaked %d CVPixelBuffers", leaked)
			}
		}()
	}
	wg.Wait()
}

func TestDarwinReentrantCallbacksOpenNextAndClose(t *testing.T) {
	clip1 := darwinGenerateTestMP4(t, 160, 120, 30, 12, 0) // 0.4s
	clip2 := darwinGenerateTestMP4(t, 240, 160, 30, 12, 0) // 0.4s

	// 1. Re-entrant OnEnded -> Open(clip2) -> OnEnded -> Close() MUST NOT deadlock!
	var (
		be         Backend
		endedCount atomic.Int32
		clip2Ready = make(chan media.Metadata, 1)
		closedDone = make(chan error, 1)
		errCh      = make(chan error, 4)
	)

	var err error
	be, err = New(media.Options{AutoPlay: true, Muted: true, Rate: 2.0}, media.Callbacks{
		OnReady: func(m media.Metadata) {
			if m.Width == 240 && m.Height == 160 {
				select {
				case clip2Ready <- m:
				default:
				}
			}
		},
		OnFrame: func() {
			if d, ok := be.NextFrame(); ok {
				d.OnRelease()
			}
		},
		OnEnded: func() {
			n := endedCount.Add(1)
			if n == 1 {
				// Re-entrantly open the next clip directly inside OnEnded.
				if oerr := be.Open(media.FromFile(clip2)); oerr != nil {
					errCh <- oerr
				}
				return
			}
			// Re-entrantly Close directly inside OnEnded.
			closedDone <- be.Close()
		},
		OnError: func(e error) {
			select {
			case errCh <- e:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	db := be.(*darwinBackend)
	defer be.Close()

	if err := be.Open(media.FromFile(clip1)); err != nil {
		t.Fatalf("Open(clip1): %v", err)
	}

	select {
	case meta2 := <-clip2Ready:
		if meta2.Width != 240 || meta2.Height != 160 {
			t.Fatalf("clip2 metadata = %+v, want 240x160", meta2)
		}
	case e := <-errCh:
		t.Fatalf("unexpected error before clip2 ready: %v", e)
	case <-time.After(6 * time.Second):
		t.Fatalf("timed out waiting for clip2 OnReady after re-entrant OnEnded->Open (ended=%d state=%v)", endedCount.Load(), be.State())
	}

	select {
	case cerr := <-closedDone:
		if cerr != nil {
			t.Fatalf("re-entrant Close inside OnEnded returned error: %v", cerr)
		}
	case e := <-errCh:
		t.Fatalf("unexpected error during clip2 playback: %v", e)
	case <-time.After(6 * time.Second):
		t.Fatalf("timed out waiting for re-entrant OnEnded->Close (ended=%d state=%v)", endedCount.Load(), be.State())
	}

	if leaked := db.ActivePixelBuffers(); leaked != 0 {
		t.Fatalf("leaked %d CVPixelBuffers after re-entrant OnEnded->Open->Close", leaked)
	}

	// 2. Re-entrant OnFrame -> Close() MUST NOT deadlock and leaks 0 CVPixelBuffers.
	frameClosed := make(chan error, 1)
	var be2 Backend
	be2, err = New(media.Options{AutoPlay: false, Muted: true}, media.Callbacks{
		OnFrame: func() {
			if d, ok := be2.NextFrame(); ok {
				d.OnRelease()
			}
			select {
			case frameClosed <- be2.Close():
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("New(be2): %v", err)
	}
	db2 := be2.(*darwinBackend)
	defer be2.Close()

	if err := be2.Open(media.FromFile(clip1)); err != nil {
		t.Fatalf("Open(be2): %v", err)
	}
	select {
	case cerr := <-frameClosed:
		if cerr != nil {
			t.Fatalf("re-entrant Close inside OnFrame returned error: %v", cerr)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for re-entrant OnFrame->Close (state=%v)", be2.State())
	}
	if leaked := db2.ActivePixelBuffers(); leaked != 0 {
		t.Fatalf("leaked %d CVPixelBuffers after re-entrant OnFrame->Close", leaked)
	}
}
