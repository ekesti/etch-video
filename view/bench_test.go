package view_test

import (
	"testing"
	"time"

	"ekesti.dev/etch/gfx/gpu"
	"ekesti.dev/etch/ui"
	"ekesti.dev/etch/ui/uitest"

	"ekesti.dev/etch-video/engine"
	"ekesti.dev/etch-video/media"
	"ekesti.dev/etch-video/view"
)

func BenchmarkVideoFrameUpdate(b *testing.B) {
	mock := engine.NewMock(engine.MockConfig{
		Width:     160,
		Height:    90,
		Duration:  time.Hour,
		FrameRate: 60,
		Format:    gpu.TexFormatNV12,
	}, media.Options{AutoPlay: true}, media.Callbacks{})
	player := view.NewPlayerWithBackend(mock)
	defer player.Close()
	if err := player.Open("bench.mp4"); err != nil {
		b.Fatalf("Open: %v", err)
	}

	tv, err := uitest.NewTestRoot(func(c *ui.Ctx) {
		ui.Col(c).Fill().Body(func() {
			view.Video(c, player, view.VideoOpts{Fit: view.FitContain}).Fill()
		})
	}, uitest.TestRootOpts{Width: 640, Height: 360, Backend: uitest.BackendNoop})
	if err != nil {
		b.Fatalf("NewTestRoot: %v", err)
	}
	defer tv.Close()

	tv.StepFrame(0)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		mock.Advance(16 * time.Millisecond)
		tv.StepFrame(16 * time.Millisecond)
	}
}

func BenchmarkControlsRender(b *testing.B) {
	mock := engine.NewMock(engine.MockConfig{
		Width:    160,
		Height:   90,
		Duration: 10 * time.Minute,
	}, media.DefaultOptions(), media.Callbacks{})
	player := view.NewPlayerWithBackend(mock)
	defer player.Close()
	_ = player.Open("bench.mp4")

	tv, err := uitest.NewTestRoot(func(c *ui.Ctx) {
		view.Controls(c, player)
	}, uitest.TestRootOpts{Width: 720, Height: 60, Backend: uitest.BackendNoop})
	if err != nil {
		b.Fatalf("NewTestRoot: %v", err)
	}
	defer tv.Close()

	tv.StepFrame(0)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = player.Seek(time.Duration(i%600) * time.Second)
		tv.StepFrame(16 * time.Millisecond)
	}
}
