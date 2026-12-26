//go:build darwin && !ios

package engine_test

import (
	"os"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"ekesti.dev/etch/ui"
	"ekesti.dev/etch/ui/uitest"

	"ekesti.dev/etch-video/engine"
	"ekesti.dev/etch-video/media"
	"ekesti.dev/etch-video/view"
)

func init() {
	runtime.LockOSThread()
}

func TestMain(m *testing.M) {
	done := make(chan struct{})
	var code int
	go func() {
		code = m.Run()
		close(done)
	}()
	engine.DarwinPumpMainRunLoop(done)
	os.Exit(code)
}

func readbackCenterRGB(tv *uitest.TestRoot) (r, g, b uint8, ok bool) {
	w, h, rgba := tv.Readback()
	if w <= 0 || h <= 0 || len(rgba) < w*h*4 {
		return 0, 0, 0, false
	}
	off := ((h/2)*w + (w / 2)) * 4
	return rgba[off+0], rgba[off+1], rgba[off+2], true
}

// TestDarwinLiveMetalVideoCapture renders a real H.264 MP4 decoded by
// AVFoundation -> VideoToolbox IOSurface NV12 -> Etch Metal shader via the
// real Metal GPU renderer, verifying accurate BT.709 color output, paused-seek
// live frame refresh, zero parent rebuilds, and zero leaked CVPixelBuffers.
func TestDarwinLiveMetalVideoCapture(t *testing.T) {
	baselineBufs := engine.DarwinGlobalActivePixelBuffers()
	mp4Path := engine.DarwinGenerateTestMP4(t, 320, 240, 30, 36, 0) // 0..0.6s red (220,20,20), 0.6..1.2s green (20,200,30)

	readyCh := make(chan media.Metadata, 1)
	player, err := view.NewPlayerWithOptions(view.PlayerOptions{
		Options: media.Options{
			AutoPlay: false,
			Muted:    true,
		},
		Callbacks: media.Callbacks{
			OnReady: func(m media.Metadata) {
				select {
				case readyCh <- m:
				default:
				}
			},
		},
	})
	if err != nil {
		t.Fatalf("NewPlayerWithOptions: %v", err)
	}
	defer player.Close()

	if err := player.Open(mp4Path); err != nil {
		t.Fatalf("player.Open: %v", err)
	}

	select {
	case <-readyCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for player OnReady (state=%v err=%v)", player.State(), player.Err())
	}

	var parentBuilds atomic.Int32
	tv, err := uitest.NewTestRoot(func(c *ui.Ctx) {
		parentBuilds.Add(1)
		ui.Box(c).Fill().Bg(ui.Hex(0x112233)).Body(func() {
			view.Video(c, player, view.VideoOpts{
				Fit:        view.FitFill,
				Background: ui.Hex(0x223344),
				TestID:     "live-video",
			}).Fill()
		})
	}, uitest.TestRootOpts{
		Width:   320,
		Height:  240,
		Scale:   1,
		Backend: uitest.BackendMetal,
	})
	if err != nil {
		t.Fatalf("uitest.NewTestRoot(BackendMetal): %v", err)
	}
	defer tv.Close()

	// Step frames until the initial paused red frame (t=0s) renders through Metal's NV12 shader.
	var lastR, lastG, lastB uint8
	gotRed := false
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tv.StepFrame(16 * time.Millisecond)
		if r, g, b, ok := readbackCenterRGB(tv); ok {
			lastR, lastG, lastB = r, g, b
			if r > 170 && g < 70 && b < 70 {
				gotRed = true
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !gotRed {
		t.Fatalf("expected vivid RED initial frame on Metal readback, got RGB=(%d,%d,%d) activeBufs=%d stats=%+v",
			lastR, lastG, lastB, engine.DarwinGlobalActivePixelBuffers(), player.Stats())
	}

	// Verify active zero-copy IOSurface NV12 stats.
	st := player.Stats()
	if !st.ZeroCopy || st.HandleKind != "iosurface" || st.PixelFormat != "nv12" {
		t.Fatalf("expected zero-copy iosurface nv12, got stats=%+v", st)
	}

	// Seek while paused into the green second half (t=0.9s) and verify live Metal pixels turn GREEN!
	buildsBeforeSeek := parentBuilds.Load()
	if err := player.Seek(900 * time.Millisecond); err != nil {
		t.Fatalf("player.Seek(900ms): %v", err)
	}

	gotGreen := false
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tv.StepFrame(16 * time.Millisecond)
		if r, g, b, ok := readbackCenterRGB(tv); ok {
			lastR, lastG, lastB = r, g, b
			if g > 150 && r < 70 && b < 80 {
				gotGreen = true
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !gotGreen {
		t.Fatalf("expected vivid GREEN frame after paused Seek(900ms), got RGB=(%d,%d,%d)", lastR, lastG, lastB)
	}

	if got := parentBuilds.Load(); got != buildsBeforeSeek {
		t.Fatalf("video frame update rebuilt parent component: before=%d after=%d", buildsBeforeSeek, got)
	}

	tv.AssertNoDevWarnings(t)

	// Close player and drain Etch's 3-frame Metal retirement ring so every CVPixelBuffer releases.
	if err := player.Close(); err != nil {
		t.Fatalf("player.Close: %v", err)
	}
	for i := 0; i < 6; i++ {
		tv.Root().RequestFrame()
		tv.StepFrame(16 * time.Millisecond)
	}
	tv.Close()

	if leaked := engine.DarwinGlobalActivePixelBuffers() - baselineBufs; leaked != 0 {
		t.Fatalf("leaked %d CVPixelBuffers after live Metal renderer teardown", leaked)
	}
}
