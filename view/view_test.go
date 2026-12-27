package view_test

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"ekesti.dev/etch/gfx/gpu"
	"ekesti.dev/etch/sys/input"
	"ekesti.dev/etch/ui"
	"ekesti.dev/etch/ui/uitest"

	"ekesti.dev/etch-video/engine"
	"ekesti.dev/etch-video/media"
	"ekesti.dev/etch-video/view"
)

// drainRetire renders 4 frames so Etch's 3-frame GPU texture retirement ring
// retires all deleted/replaced external textures and invokes their OnRelease callbacks.
func drainRetire(tv *uitest.TestRoot) {
	for i := 0; i < 4; i++ {
		tv.Root().RequestFrame()
		tv.StepFrame(16 * time.Millisecond)
	}
}

func TestVideoZeroParentRebuildsAndOnReleaseZeroLeaks(t *testing.T) {
	t.Parallel()

	mock := engine.NewMock(engine.MockConfig{
		Width:     160,
		Height:    90,
		Duration:  10 * time.Second,
		FrameRate: 60,
		Format:    gpu.TexFormatNV12,
	}, media.Options{AutoPlay: true}, media.Callbacks{})
	player := view.NewPlayerWithBackend(mock)
	defer player.Close()

	if err := player.Open("/tmp/clip.mp4"); err != nil {
		t.Fatalf("Open: %v", err)
	}

	var parentBuilds atomic.Int32
	tv, err := uitest.NewTestRoot(func(c *ui.Ctx) {
		parentBuilds.Add(1)
		ui.Col(c).Fill().Body(func() {
			view.Video(c, player, view.VideoOpts{
				Fit:    view.FitContain,
				Radius: 8,
				Alt:    "Demo Clip",
				TestID: "video-surface",
			}).Fill()
		})
	}, uitest.TestRootOpts{Width: 640, Height: 360})
	if err != nil {
		t.Fatalf("NewTestRoot: %v", err)
	}
	defer tv.Close()

	tv.StepFrame(0)
	buildsAfterMount := parentBuilds.Load()
	if buildsAfterMount != 1 {
		t.Fatalf("initial parentBuilds = %d, want 1", buildsAfterMount)
	}

	// Simulate 60fps playback (60 frames).
	for i := 0; i < 60; i++ {
		mock.Advance(16 * time.Millisecond)
		tv.StepFrame(16 * time.Millisecond)
	}

	if got := parentBuilds.Load(); got != buildsAfterMount {
		t.Fatalf("60fps playback triggered parent rebuilds: got %d, want %d (0 parent rebuilds)", got, buildsAfterMount)
	}
	if mock.AllocatedFrames() < 60 {
		t.Fatalf("AllocatedFrames = %d, want >= 60", mock.AllocatedFrames())
	}
	// At most the currently presented frame plus Etch's 3-frame GPU retire ring may be in flight.
	if inFlight := mock.InFlightFrames(); inFlight > 4 {
		t.Fatalf("InFlightFrames during steady playback = %d, want <= 4", inFlight)
	}

	tv.AssertNoDevWarnings(t)

	// Closing player while mounted MUST release the active GPU texture immediately.
	if err := player.Close(); err != nil {
		t.Fatalf("player.Close: %v", err)
	}
	drainRetire(tv)

	if inFlight := mock.InFlightFrames(); inFlight != 0 {
		t.Fatalf("InFlightFrames after player.Close = %d (alloc=%d rel=%d), want 0",
			inFlight, mock.AllocatedFrames(), mock.ReleasedFrames())
	}
}

func TestVideoUpdateTextureErrorPathReleasesAndRecovers(t *testing.T) {
	t.Parallel()

	mock := engine.NewMock(engine.MockConfig{
		Width:    64,
		Height:   36,
		Duration: 5 * time.Second,
		Format:   gpu.TexFormatRGBA8Premul,
	}, media.DefaultOptions(), media.Callbacks{})
	player := view.NewPlayerWithBackend(mock)
	defer player.Close()

	if err := player.Open("sample.mp4"); err != nil {
		t.Fatalf("Open: %v", err)
	}

	tv, err := uitest.NewTestRoot(func(c *ui.Ctx) {
		view.Video(c, player, view.VideoOpts{TestID: "vid"}).Fill()
	}, uitest.TestRootOpts{Width: 320, Height: 180})
	if err != nil {
		t.Fatalf("NewTestRoot: %v", err)
	}
	defer tv.Close()

	tv.StepFrame(0)
	if mock.AllocatedFrames() != 1 {
		t.Fatalf("AllocatedFrames = %d, want 1", mock.AllocatedFrames())
	}

	// Push an invalid frame descriptor (Width=0 triggers UpdateTexture validation error).
	var errFrameReleased atomic.Int32
	mock.PushCustomFrame(gpu.ExternalTextureDesc{
		Kind:      gpu.ExternalHandleSoftwareBuffer,
		Width:     0,
		Height:    0,
		Format:    gpu.TexFormatRGBA8Premul,
		OnRelease: func() { errFrameReleased.Add(1) },
	})
	drainRetire(tv)

	if errFrameReleased.Load() != 1 {
		t.Fatalf("invalid frame OnRelease count = %d, want 1", errFrameReleased.Load())
	}
	// Previous texture was also deleted on UpdateTexture failure, so 0 in-flight now!
	if mock.InFlightFrames() != 0 {
		t.Fatalf("InFlightFrames after UpdateTexture error = %d, want 0", mock.InFlightFrames())
	}

	// Subsequent valid frame must recover cleanly via RegisterTexture.
	mock.PushFrame()
	tv.StepFrame(16 * time.Millisecond)
	if mock.AllocatedFrames() != 3 {
		t.Fatalf("AllocatedFrames after recovery = %d, want 3", mock.AllocatedFrames())
	}

	tv.AssertNoDevWarnings(t)
	_ = player.Close()
	drainRetire(tv)
	if mock.InFlightFrames() != 0 {
		t.Fatalf("InFlightFrames after Close = %d, want 0", mock.InFlightFrames())
	}
}

func TestVideoSlotsLoadingErrorRetryAndFallback(t *testing.T) {
	t.Parallel()

	boom := errors.New("unsupported codec")
	mock := engine.NewMock(engine.MockConfig{
		Width:        64,
		Height:       36,
		AsyncReady:   true,
		FailOnSource: map[string]error{"bad.mp4": boom},
	}, media.DefaultOptions(), media.Callbacks{})
	player := view.NewPlayerWithBackend(mock)
	defer player.Close()

	if err := player.Open("loading.mp4"); err != nil {
		t.Fatalf("Open loading.mp4: %v", err)
	}

	activePlayer := ui.NewState(player)
	tv, err := uitest.NewTestRoot(func(c *ui.Ctx) {
		p := activePlayer.Get(c)
		view.Video(c, p, view.VideoOpts{
			TestID: "vid",
			Loading: func(c *ui.Ctx) {
				ui.Text(c, "Loading video...").TestID("slot-loading")
			},
			Error: func(c *ui.Ctx, err error) {
				msg := "unknown"
				if err != nil {
					msg = err.Error()
				}
				ui.Text(c, "ERR:"+msg).TestID("slot-error")
			},
			Fallback: func(c *ui.Ctx) {
				ui.Text(c, "No video").TestID("slot-fallback")
			},
		}).Fill()
	}, uitest.TestRootOpts{Width: 400, Height: 240})
	if err != nil {
		t.Fatalf("NewTestRoot: %v", err)
	}
	defer tv.Close()

	tv.StepFrame(0)
	if _, ok := tv.FindByTestID("slot-loading"); !ok {
		t.Fatal("expected Loading slot while AsyncReady pending")
	}

	// Complete ready -> video frame appears, loading disappears.
	mock.MarkReady()
	tv.StepFrame(16 * time.Millisecond)
	if _, ok := tv.FindByTestID("slot-loading"); ok {
		t.Fatal("Loading slot should disappear once first frame is ready")
	}

	// Open failing source -> Error slot appears.
	if err := player.Open("bad.mp4"); !errors.Is(err, boom) {
		t.Fatalf("Open bad.mp4 = %v, want %v", err, boom)
	}
	tv.StepFrame(16 * time.Millisecond)
	errNode := tv.MustFindByTestID(t, "slot-error")
	if errNode.Text != "ERR:unsupported codec" {
		t.Fatalf("Error slot text = %q, want %q", errNode.Text, "ERR:unsupported codec")
	}

	// Retry with valid source -> Loading -> Ready.
	if err := player.Open("good.mp4"); err != nil {
		t.Fatalf("retry Open good.mp4: %v", err)
	}
	mock.MarkReady()
	tv.StepFrame(16 * time.Millisecond)
	if _, ok := tv.FindByTestID("slot-error"); ok {
		t.Fatal("Error slot should clear after retry succeeds")
	}

	// Nil player -> Fallback slot.
	activePlayer.Set(nil)
	tv.StepFrame(16 * time.Millisecond)
	tv.MustFindByTestID(t, "slot-fallback")

	tv.AssertNoDevWarnings(t)
}

func TestVideoRotationAndFitModes(t *testing.T) {
	t.Parallel()

	for _, rot := range []int{0, 90, 180, 270} {
		for _, fit := range []view.Fit{view.FitContain, view.FitCover, view.FitFill} {
			mock := engine.NewMock(engine.MockConfig{
				Width:    160,
				Height:   90,
				Rotation: rot,
				Format:   gpu.TexFormatI420,
			}, media.DefaultOptions(), media.Callbacks{})
			player := view.NewPlayerWithBackend(mock)
			_ = player.Open("rotated.mp4")

			w, h := player.Size()
			if (rot == 90 || rot == 270) && (w != 90 || h != 160) {
				t.Fatalf("rot=%d Size() = (%d,%d), want (90,160)", rot, w, h)
			}
			if (rot == 0 || rot == 180) && (w != 160 || h != 90) {
				t.Fatalf("rot=%d Size() = (%d,%d), want (160,90)", rot, w, h)
			}

			tv, err := uitest.NewTestRoot(func(c *ui.Ctx) {
				view.Video(c, player, view.VideoOpts{Fit: fit, Radius: 6}).Fill()
			}, uitest.TestRootOpts{Width: 320, Height: 240})
			if err != nil {
				t.Fatalf("NewTestRoot rot=%d fit=%d: %v", rot, fit, err)
			}
			tv.StepFrame(0)
			tv.StepFrame(16 * time.Millisecond)
			tv.AssertNoDevWarnings(t)
			_ = player.Close()
			drainRetire(tv)
			tv.Close()
			if mock.InFlightFrames() != 0 {
				t.Fatalf("rot=%d fit=%d leaked %d frame(s)", rot, fit, mock.InFlightFrames())
			}
		}
	}
}

func TestControlsInteractionsScrubShortcutsAndAccessibility(t *testing.T) {
	t.Parallel()

	mock := engine.NewMock(engine.MockConfig{
		Width:    128,
		Height:   72,
		Duration: 100 * time.Second,
		Format:   gpu.TexFormatNV12,
	}, media.Options{Volume: 0.5, Rate: 1.0}, media.Callbacks{})
	player := view.NewPlayerWithBackend(mock)
	defer player.Close()
	if err := player.Open("movie.mp4"); err != nil {
		t.Fatalf("Open: %v", err)
	}

	var parentBuilds atomic.Int32
	tv, err := uitest.NewTestRoot(func(c *ui.Ctx) {
		parentBuilds.Add(1)
		ui.Col(c).Fill().Gap(8).PadAll(8).Body(func() {
			view.Video(c, player, view.VideoOpts{
				Fit:    view.FitContain,
				Alt:    "Feature Film",
				TestID: "video-view",
			}).Size(ui.Fill, ui.Flex(1))
			view.Controls(c, player, view.ControlsOpts{
				TestID: "video-controls",
			})
		})
	}, uitest.TestRootOpts{Width: 720, Height: 420})
	if err != nil {
		t.Fatalf("NewTestRoot: %v", err)
	}
	defer tv.Close()

	tv.StepFrame(0)
	initialParentBuilds := parentBuilds.Load()

	// Verify accessibility roles.
	bar := tv.MustFindByTestID(t, "video-controls")
	if bar.Role != input.RoleToolbar {
		t.Fatalf("controls role = %v, want RoleToolbar", bar.Role)
	}
	playBtn := tv.MustFindByTestID(t, "video-play")
	if playBtn.Role != input.RoleButton {
		t.Fatalf("play role = %v, want RoleButton", playBtn.Role)
	}
	seekBar := tv.MustFindByTestID(t, "video-seek")
	if seekBar.Role != input.RoleSlider {
		t.Fatalf("seek role = %v, want RoleSlider", seekBar.Role)
	}
	muteBtn := tv.MustFindByTestID(t, "video-mute")
	if muteBtn.Role != input.RoleToggleButton {
		t.Fatalf("mute role = %v, want RoleToggleButton", muteBtn.Role)
	}

	// Click Play -> Playing.
	tv.ClickTestID(t, "video-play")
	if !player.Playing() || !player.IsPlaying() {
		t.Fatal("expected player to be playing after clicking Play")
	}

	// Click Play again -> Paused.
	tv.ClickTestID(t, "video-play")
	if player.Playing() {
		t.Fatal("expected player to be paused after second click")
	}

	// Drag seek scrubber to ~50% while paused -> seeks to ~50s and refreshes frame.
	framesBeforeSeek := mock.AllocatedFrames()
	seekNode := tv.MustFindByTestID(t, "video-seek")
	midY := seekNode.Bounds.Y + seekNode.Bounds.H*0.5
	tv.Drag(seekNode.Bounds.X+4, midY, seekNode.Bounds.X+seekNode.Bounds.W*0.5, midY)
	pos := player.Position()
	if pos < 40*time.Second || pos > 60*time.Second {
		t.Fatalf("position after 50%% drag scrub = %v, want ~50s", pos)
	}
	if mock.AllocatedFrames() <= framesBeforeSeek {
		t.Fatal("expected refreshed frame on seek while paused")
	}

	// Mute toggle.
	tv.ClickTestID(t, "video-mute")
	if !player.Muted() {
		t.Fatal("expected Muted=true after clicking mute")
	}
	tv.ClickTestID(t, "video-mute")
	if player.Muted() {
		t.Fatal("expected Muted=false after clicking unmute")
	}

	// Loop toggle.
	tv.ClickTestID(t, "video-loop")
	if !player.Loop() {
		t.Fatal("expected Loop=true after clicking loop")
	}

	// Rate cycle: 1.0 -> 1.25.
	tv.ClickTestID(t, "video-rate")
	if player.Rate() != 1.25 {
		t.Fatalf("Rate after cycle = %v, want 1.25", player.Rate())
	}

	// Keyboard shortcuts on focused video surface.
	tv.ClickTestID(t, "video-view")
	tv.PressKey(input.KeySpace)
	if !player.Playing() {
		t.Fatal("Space key should start playback")
	}
	posBefore := player.Position()
	tv.PressKey(input.KeyRight)
	if player.Position() < posBefore+4*time.Second {
		t.Fatalf("Right key seek got %v from %v", player.Position(), posBefore)
	}
	tv.PressKey(input.KeyLeft)
	tv.PressKey(input.KeyM)
	if !player.Muted() {
		t.Fatal("M key should mute")
	}
	tv.PressKey(input.KeyUp)
	if player.Muted() || player.Volume() <= 0.5 {
		t.Fatalf("Up key should unmute and raise volume, got muted=%v vol=%v", player.Muted(), player.Volume())
	}
	tv.PressKey(input.KeyDown)
	if player.Volume() > 0.55 {
		t.Fatalf("Down key should lower volume, got %v", player.Volume())
	}

	// Verify parent NEVER rebuilt during all transport interactions!
	if got := parentBuilds.Load(); got != initialParentBuilds {
		t.Fatalf("parentBuilds = %d, want %d (0 parent rebuilds)", got, initialParentBuilds)
	}

	tv.AssertNoDevWarnings(t)
}

func TestControlsHeadlessPartsCustomRender(t *testing.T) {
	t.Parallel()

	mock := engine.NewMock(engine.MockConfig{Duration: 90 * time.Second}, media.DefaultOptions(), media.Callbacks{})
	player := view.NewPlayerWithBackend(mock)
	defer player.Close()
	_ = player.Open("custom.mp4")

	tv, err := uitest.NewTestRoot(func(c *ui.Ctx) {
		view.Controls(c, player, view.ControlsOpts{
			Render: func(c *ui.Ctx, p *view.ControlsParts) {
				ui.Row(c).Gap(8).Body(func() {
					ui.Text(c, p.TimeLabel+"/"+p.DurationLabel).TestID("custom-clock")
					ui.Box(c).Size(ui.Px(48), ui.Px(24)).TestID("custom-toggle").OnClick(func(*ui.InputEvent) { p.TogglePlay() })
				})
			},
		})
	}, uitest.TestRootOpts{Width: 400, Height: 80})
	if err != nil {
		t.Fatalf("NewTestRoot: %v", err)
	}
	defer tv.Close()

	tv.StepFrame(0)
	if got := tv.MustFindByTestID(t, "custom-clock").Text; got != "0:00/1:30" {
		t.Fatalf("custom clock = %q, want 0:00/1:30", got)
	}
	tv.ClickTestID(t, "custom-toggle")
	if !player.Playing() {
		t.Fatal("custom headless TogglePlay failed")
	}
	tv.AssertNoDevWarnings(t)
}

func TestRapidPlayerRebindAndCloseChurn(t *testing.T) {
	t.Parallel()

	makePlayer := func() (*engine.MockBackend, *view.Player) {
		m := engine.NewMock(engine.MockConfig{Width: 48, Height: 32}, media.DefaultOptions(), media.Callbacks{})
		p := view.NewPlayerWithBackend(m)
		_ = p.Open("clip.mp4")
		return m, p
	}

	m1, p1 := makePlayer()
	cur := ui.NewState(p1)
	tick := ui.NewState(0)
	tv, err := uitest.NewTestRoot(func(c *ui.Ctx) {
		ui.Col(c).Fill().Body(func() {
			view.Video(c, cur.Get(c)).Fill()
			ui.Scope(c, func(c *ui.Ctx) {
				if tick.Get(c)%2 == 0 {
					ui.Box(c).Size(ui.Px(1), ui.Px(1)).Bg(ui.Hex(0x010101))
				} else {
					ui.Box(c).Size(ui.Px(1), ui.Px(1)).Bg(ui.Hex(0x020202))
				}
			})
		})
	}, uitest.TestRootOpts{Width: 200, Height: 120})
	if err != nil {
		t.Fatalf("NewTestRoot: %v", err)
	}
	defer tv.Close()

	mocks := []*engine.MockBackend{m1}
	players := []*view.Player{p1}

	tv.StepFrame(0)
	for i := 0; i < 12; i++ {
		m, p := makePlayer()
		m.PushFrame()
		mocks = append(mocks, m)
		players = append(players, p)
		cur.Set(p)
		tv.StepFrame(16 * time.Millisecond)
	}
	cur.Set(nil)
	tv.StepFrame(16 * time.Millisecond)
	for _, p := range players {
		_ = p.Close()
	}
	// Render 4 frames so Etch's 3-frame GPU retire ring drains completely.
	for i := 0; i < 4; i++ {
		tick.Update(func(n int) int { return n + 1 })
		tv.StepFrame(16 * time.Millisecond)
	}
	tv.AssertNoDevWarnings(t)

	for i, m := range mocks {
		if m.InFlightFrames() != 0 {
			t.Errorf("player %d leaked %d frame(s)", i, m.InFlightFrames())
		}
	}
}

func TestVideoSoftwareRenderProducesColoredPixels(t *testing.T) {
	t.Parallel()

	for _, format := range []gpu.TextureFormat{gpu.TexFormatNV12, gpu.TexFormatI420, gpu.TexFormatRGBA8Premul} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			mock := engine.NewMock(engine.MockConfig{
				Width:  128,
				Height: 72,
				Format: format,
			}, media.DefaultOptions(), media.Callbacks{})
			player := view.NewPlayerWithBackend(mock)
			defer player.Close()
			if err := player.Open("bars.mp4"); err != nil {
				t.Fatalf("Open: %v", err)
			}

			tv, err := uitest.NewTestRoot(func(c *ui.Ctx) {
				view.Video(c, player, view.VideoOpts{Fit: view.FitFill}).Fill()
			}, uitest.TestRootOpts{Width: 128, Height: 72, Backend: uitest.BackendSoftware})
			if err != nil {
				t.Fatalf("NewTestRoot: %v", err)
			}
			defer tv.Close()

			tv.StepFrame(0)
			w, h, rgba := tv.Readback()
			if w != 128 || h != 72 || len(rgba) < w*h*4 {
				t.Fatalf("unexpected readback %dx%d len=%d", w, h, len(rgba))
			}
			var nonZero int
			for i := 0; i < len(rgba); i += 4 {
				if rgba[i] > 10 || rgba[i+1] > 10 || rgba[i+2] > 10 {
					nonZero++
				}
			}
			if nonZero < (w*h)/2 {
				t.Fatalf("format %s rendered only %d/%d non-black pixels", format, nonZero, w*h)
			}
			tv.AssertNoDevWarnings(t)
		})
	}
}

func TestVideoReopenClearsStaleTextureAndHandlesConcurrentClose(t *testing.T) {
	t.Parallel()

	mock := engine.NewMock(engine.MockConfig{
		Width:      64,
		Height:     36,
		AsyncReady: true,
		Format:     gpu.TexFormatNV12,
	}, media.DefaultOptions(), media.Callbacks{})
	player := view.NewPlayerWithBackend(mock)
	defer player.Close()

	if err := player.Open("clip1.mp4"); err != nil {
		t.Fatalf("Open clip1: %v", err)
	}
	mock.MarkReady()

	tv, err := uitest.NewTestRoot(func(c *ui.Ctx) {
		view.Video(c, player, view.VideoOpts{
			Loading: func(c *ui.Ctx) {
				ui.Text(c, "Loading...").TestID("reopen-loading")
			},
			Fallback: func(c *ui.Ctx) {
				ui.Text(c, "Fallback").TestID("reopen-fallback")
			},
		}).Fill()
	}, uitest.TestRootOpts{Width: 320, Height: 180})
	if err != nil {
		t.Fatalf("NewTestRoot: %v", err)
	}
	defer tv.Close()

	tv.StepFrame(0)
	if _, ok := tv.FindByTestID("reopen-loading"); ok {
		t.Fatal("should not show Loading once clip1 frame is presented")
	}

	// Reopening with a new async-loading clip must immediately release clip1's
	// pinned texture and render the Loading slot instead of clip1's stale frame.
	if err := player.Open("clip2.mp4"); err != nil {
		t.Fatalf("Open clip2: %v", err)
	}
	drainRetire(tv)
	tv.MustFindByTestID(t, "reopen-loading")
	if inFlight := mock.InFlightFrames(); inFlight != 0 {
		t.Fatalf("stale frame from clip1 remained pinned after reopen: inFlight=%d", inFlight)
	}

	// MarkReady for clip2 -> Loading disappears.
	mock.MarkReady()
	tv.StepFrame(16 * time.Millisecond)
	if _, ok := tv.FindByTestID("reopen-loading"); ok {
		t.Fatal("Loading should disappear after clip2 MarkReady")
	}

	// Concurrent Open + Close must not race or leave Err/State corrupted.
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = player.Close()
	}()
	_ = player.Open("clip3.mp4")
	<-done

	if !player.Closed() {
		t.Fatal("player should remain closed after concurrent Open+Close")
	}
	if st := player.State(); st != media.StateIdle {
		t.Fatalf("State after Close = %v, want idle", st)
	}
	drainRetire(tv)
	if mock.InFlightFrames() != 0 {
		t.Fatalf("InFlightFrames after concurrent Open+Close = %d, want 0", mock.InFlightFrames())
	}
	tv.AssertNoDevWarnings(t)
}

func TestFormatClock(t *testing.T) {
	t.Parallel()

	cases := []struct {
		d    time.Duration
		want string
	}{
		{-time.Second, "0:00"},
		{0, "0:00"},
		{5 * time.Second, "0:05"},
		{65 * time.Second, "1:05"},
		{3661 * time.Second, "1:01:01"},
	}
	for _, tc := range cases {
		if got := view.FormatClock(tc.d); got != tc.want {
			t.Errorf("FormatClock(%v) = %q, want %q", tc.d, got, tc.want)
		}
	}
}

func TestControlsSeekAndVolumeTrackBoundsNoOverflow(t *testing.T) {
	t.Parallel()

	mock := engine.NewMock(engine.MockConfig{
		Width:    160,
		Height:   90,
		Duration: 100 * time.Second,
		Format:   gpu.TexFormatNV12,
	}, media.Options{Volume: 0.65, Rate: 1.0}, media.Callbacks{})
	player := view.NewPlayerWithBackend(mock)
	defer player.Close()
	if err := player.Open("clip.mp4"); err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := player.Seek(45 * time.Second); err != nil {
		t.Fatalf("Seek: %v", err)
	}

	tv, err := uitest.NewTestRoot(func(c *ui.Ctx) {
		ui.Col(c).Fill().PadAll(8).Body(func() {
			view.Controls(c, player, view.ControlsOpts{
				TestID: "video-controls",
			})
		})
	}, uitest.TestRootOpts{Width: 720, Height: 120, Scale: 1, Backend: uitest.BackendSoftware})
	if err != nil {
		t.Fatalf("NewTestRoot: %v", err)
	}
	defer tv.Close()

	tv.StepFrame(0)
	tv.AssertNoDevWarnings(t)

	absDiff := func(a, b float64) float64 {
		if a > b {
			return a - b
		}
		return b - a
	}

	inspect := func(wantSeekFrac, wantVolFrac float64) {
		t.Helper()
		snap := tv.Root().Dev().TreeSnapshot()
		byID := make(map[ui.NodeID]ui.DevNodeInfo, len(snap))
		children := make(map[ui.NodeID][]ui.DevNodeInfo, len(snap))
		var seekNode, volNode ui.DevNodeInfo
		for _, n := range snap {
			byID[n.ID] = n
			children[n.Parent] = append(children[n.Parent], n)
			switch n.TestID {
			case "video-seek":
				seekNode = n
			case "video-volume":
				volNode = n
			}
		}
		if seekNode.ID == 0 || volNode.ID == 0 {
			t.Fatalf("missing controls nodes: seek=%v vol=%v", seekNode.ID, volNode.ID)
		}

		// Every visible node must stay strictly inside its parent bounds (no 100x Pct explosion).
		for _, n := range snap {
			p, ok := byID[n.Parent]
			if !ok || !n.Visible || p.Bounds.W <= 0 || p.Bounds.H <= 0 {
				continue
			}
			if n.Bounds.X < p.Bounds.X-0.5 || n.Bounds.X+n.Bounds.W > p.Bounds.X+p.Bounds.W+0.5 ||
				n.Bounds.Y < p.Bounds.Y-0.5 || n.Bounds.Y+n.Bounds.H > p.Bounds.Y+p.Bounds.H+0.5 {
				t.Fatalf("parent_overflow: node id=%d testid=%q bounds=%+v overflows parent id=%d testid=%q bounds=%+v",
					n.ID, n.TestID, n.Bounds, p.ID, p.TestID, p.Bounds)
			}
		}

		checkSlider := func(name string, slider ui.DevNodeInfo, wantFrac float64) {
			t.Helper()
			tracks := children[slider.ID]
			if len(tracks) != 1 {
				t.Fatalf("%s track children = %d, want 1", name, len(tracks))
			}
			track := tracks[0]
			if absDiff(track.Bounds.W, slider.Bounds.W) > 1.0 {
				t.Fatalf("%s track width = %.2f, want %.2f (100%% of slider)", name, track.Bounds.W, slider.Bounds.W)
			}
			fills := children[track.ID]
			if len(fills) != 1 {
				t.Fatalf("%s fill children = %d, want 1", name, len(fills))
			}
			fill := fills[0]
			wantFillW := track.Bounds.W * wantFrac
			if absDiff(fill.Bounds.W, wantFillW) > 1.5 {
				t.Fatalf("%s fill width = %.2f, want %.2f (%.0f%% of %.2f)", name, fill.Bounds.W, wantFillW, wantFrac*100, track.Bounds.W)
			}
			if absDiff(fill.Bounds.H, track.Bounds.H) > 0.5 {
				t.Fatalf("%s fill height = %.2f, want %.2f (100%% of track)", name, fill.Bounds.H, track.Bounds.H)
			}
		}

		checkSlider("video-seek", seekNode, wantSeekFrac)
		checkSlider("video-volume", volNode, wantVolFrac)
	}

	inspect(0.45, 0.65)

	// Mute should collapse volume fill width to 0 without overflowing.
	tv.ClickTestID(t, "video-mute")
	tv.StepFrame(16 * time.Millisecond)
	inspect(0.45, 0.0)
}
