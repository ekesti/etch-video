package main

import (
	"fmt"
	"log"
	"os"

	"ekesti.dev/etch"
	"ekesti.dev/etch/ui"

	"ekesti.dev/etch-video/engine"
	"ekesti.dev/etch-video/media"
	"ekesti.dev/etch-video/view"
)

func main() {
	etch.App.SetName("Etch Video Player")

	probe := engine.Probe()
	log.Printf("video backend probe: available=%v backend=%s zeroCopy=%v handle=%s hw=%v (%s)",
		probe.Available, probe.Backend, probe.ZeroCopy, probe.HandleKind, probe.HardwareDecode, probe.Details)

	var (
		player  *view.Player
		openErr error
		source  string
	)
	if len(os.Args) > 1 {
		source = os.Args[1]
		player, openErr = view.Open(source, media.Options{
			AutoPlay: true,
			Loop:     true,
		})
	}
	if player != nil {
		defer player.Close()
	}

	rootView := ui.New(func(c *ui.Ctx) {
		ui.Col(c).Fill().Bg(ui.Hex(0x0B0D12)).PadAll(12).Gap(10).Body(func() {
			// Compact header showing backend probe and active stream metadata.
			ui.Scope(c, func(c *ui.Ctx) {
				title := "Etch Video Player"
				if source != "" {
					title = source
				}
				status := fmt.Sprintf("%s (%s)", probe.Backend, probe.HandleKind)
				if player != nil {
					st := player.WatchState(c)
					meta := player.WatchMetadata(c)
					w, h := meta.DisplaySize()
					if w > 0 && h > 0 {
						stats := player.Stats()
						status = fmt.Sprintf("%s • %dx%d • %s • %s", st, w, h, stats.PixelFormat, stats.HandleKind)
					} else {
						status = st.String()
					}
				}
				ui.Row(c).AlignSelf(ui.AlignStretch).Cross(ui.AlignCenter).Gap(12).Body(func() {
					ui.Text(c, title).Fg(ui.Hex(0xF3F4F6))
					ui.Spacer(c)
					ui.Text(c, status).Fg(ui.Hex(0x9CA3AF))
				})
			})

			// Zero-copy GPU video surface.
			ui.Box(c).Size(ui.Fill, ui.Flex(1)).MinH(ui.Px(0)).Body(func() {
				view.Video(c, player, view.VideoOpts{
					Fit:        view.FitContain,
					Radius:     10,
					Background: ui.Hex(0x050608),
					Alt:        "Video Playback Surface",
					Loading: func(c *ui.Ctx) {
						ui.Col(c).Fill().Center().Body(func() {
							ui.Text(c, "Loading video...").Fg(ui.Hex(0x9CA3AF))
						})
					},
					Error: func(c *ui.Ctx, err error) {
						ui.Col(c).Fill().Center().Gap(8).Body(func() {
							ui.Text(c, "Playback failed").Fg(ui.Hex(0xF87171))
							if err != nil {
								ui.Text(c, err.Error()).Fg(ui.Hex(0x9CA3AF))
							}
						})
					},
					Fallback: func(c *ui.Ctx) {
						ui.Col(c).Fill().Center().Gap(6).Body(func() {
							if openErr != nil {
								ui.Text(c, "Failed to open media: "+openErr.Error()).Fg(ui.Hex(0xF87171))
							} else {
								ui.Text(c, "Pass a video file path or URL as an argument:").Fg(ui.Hex(0xF3F4F6))
								ui.Text(c, "go run ./examples/player /path/to/video.mp4").Fg(ui.Hex(0x9CA3AF))
							}
						})
					},
				}).Fill()
			})

			if player != nil {
				view.Controls(c, player)
			}
		})
	})

	etch.App.WhenReady(func() {
		if _, err := etch.NewWindow(etch.WindowOptions{
			Title:           "Etch Video Player",
			Width:           960,
			Height:          600,
			BackgroundColor: "#0b0d12",
			Content:         rootView.Content(),
		}); err != nil {
			log.Fatal(err)
		}
	})
	log.Fatal(etch.App.Run())
}
