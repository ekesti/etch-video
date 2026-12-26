package view

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"sync"
	"time"

	"ekesti.dev/etch/gfx/geom"
	"ekesti.dev/etch/sys/input"
	"ekesti.dev/etch/ui"

	"ekesti.dev/etch-video/media"
)

const (
	defaultSeekStep   = 5 * time.Second
	defaultVolumeStep = 0.1
	clockPollInterval = 100 * time.Millisecond
)

var defaultPlaybackRates = []float64{0.5, 1.0, 1.25, 1.5, 2.0}

// ControlsTheme styles the default transport bar rendered by Controls.
type ControlsTheme struct {
	Background  ui.Color
	Surface     ui.Color
	Border      ui.Color
	Foreground  ui.Color
	Muted       ui.Color
	Accent      ui.Color
	Track       ui.Color
	Thumb       ui.Color
	ActiveBg    ui.Color
	Radius      float32
	Height      float32
	TrackHeight float32
	ThumbSize   float32
}

// DefaultControlsTheme returns a clean dark media transport bar theme.
func DefaultControlsTheme() ControlsTheme {
	return ControlsTheme{
		Background:  ui.RGBA(0.08, 0.09, 0.12, 0.92),
		Surface:     ui.RGBA(1, 1, 1, 0.08),
		Border:      ui.RGBA(1, 1, 1, 0.12),
		Foreground:  ui.Hex(0xF3F4F6),
		Muted:       ui.Hex(0x9CA3AF),
		Accent:      ui.Hex(0x3B82F6),
		Track:       ui.RGBA(1, 1, 1, 0.22),
		Thumb:       ui.Hex(0xFFFFFF),
		ActiveBg:    ui.RGBA(0.23, 0.51, 0.96, 0.25),
		Radius:      8,
		Height:      44,
		TrackHeight: 4,
		ThumbSize:   12,
	}
}

func mergeControlsTheme(t ControlsTheme) ControlsTheme {
	d := DefaultControlsTheme()
	if t.Background == (ui.Color{}) {
		t.Background = d.Background
	}
	if t.Surface == (ui.Color{}) {
		t.Surface = d.Surface
	}
	if t.Border == (ui.Color{}) {
		t.Border = d.Border
	}
	if t.Foreground == (ui.Color{}) {
		t.Foreground = d.Foreground
	}
	if t.Muted == (ui.Color{}) {
		t.Muted = d.Muted
	}
	if t.Accent == (ui.Color{}) {
		t.Accent = d.Accent
	}
	if t.Track == (ui.Color{}) {
		t.Track = d.Track
	}
	if t.Thumb == (ui.Color{}) {
		t.Thumb = d.Thumb
	}
	if t.ActiveBg == (ui.Color{}) {
		t.ActiveBg = d.ActiveBg
	}
	if t.Radius <= 0 {
		t.Radius = d.Radius
	}
	if t.Height <= 0 {
		t.Height = d.Height
	}
	if t.TrackHeight <= 0 {
		t.TrackHeight = d.TrackHeight
	}
	if t.ThumbSize <= 0 {
		t.ThumbSize = d.ThumbSize
	}
	return t
}

// ControlsParts exposes headless transport state, formatted labels, and bound
// actions for custom Controls renderers and per-slot overrides.
type ControlsParts struct {
	Player        *Player
	State         media.State
	Ready         bool
	Playing       bool
	Position      time.Duration
	Duration      time.Duration
	Progress      float64 // [0, 1], reflects live scrub position during drag
	Scrubbing     bool
	ScrubPosition time.Duration
	Volume        float64
	Muted         bool
	Loop          bool
	Rate          float64
	Rates         []float64
	TimeLabel     string
	DurationLabel string
	Theme         *ControlsTheme

	Play       func()
	Pause      func()
	TogglePlay func()
	Seek       func(time.Duration)
	SeekBy     func(time.Duration)
	SeekFrac   func(float64)
	SetVolume  func(float64)
	ToggleMute func()
	ToggleLoop func()
	SetRate    func(float64)
	CycleRate  func()
}

// ControlsOpts configures the headless-first Controls transport bar.
type ControlsOpts struct {
	Theme           ControlsTheme
	Label           string
	TestID          string
	SeekStep        time.Duration // default 5s
	VolumeStep      float64       // default 0.1
	Rates           []float64     // default [0.5, 1, 1.25, 1.5, 2]
	HideVolume      bool
	HideLoop        bool
	HideRate        bool
	DisableKeyboard bool

	// Render replaces the entire transport bar UI while reusing all reactive
	// state, live drag scrubbing, keyboard shortcuts, and actions in ControlsParts.
	Render func(c *ui.Ctx, p *ControlsParts)

	// Per-slot composable render hooks for customizing individual bar sections.
	RenderPlay     func(c *ui.Ctx, p *ControlsParts)
	RenderScrubber func(c *ui.Ctx, p *ControlsParts)
	RenderClock    func(c *ui.Ctx, p *ControlsParts)
	RenderVolume   func(c *ui.Ctx, p *ControlsParts)
	RenderLoop     func(c *ui.Ctx, p *ControlsParts)
	RenderRate     func(c *ui.Ctx, p *ControlsParts)
}

type controlsState struct {
	mu          sync.Mutex
	scrubbing   bool
	scrubFrac   float64
	scrubWidth  float64
	volDragging bool
	volWidth    float64
	scrubSig    ui.State[uint64]
}

func (s *controlsState) startScrub(localX float32, dur time.Duration, player *Player) {
	s.mu.Lock()
	w := s.scrubWidth
	frac := clampFrac(float64(localX), w)
	s.scrubbing = true
	s.scrubFrac = frac
	s.mu.Unlock()
	s.scrubSig.Update(func(n uint64) uint64 { return n + 1 })
	if player != nil && dur > 0 {
		_ = player.Seek(time.Duration(frac * float64(dur)))
	}
}

func (s *controlsState) moveScrub(localX float32, dur time.Duration, player *Player) {
	s.mu.Lock()
	if !s.scrubbing {
		s.mu.Unlock()
		return
	}
	frac := clampFrac(float64(localX), s.scrubWidth)
	s.scrubFrac = frac
	s.mu.Unlock()
	s.scrubSig.Update(func(n uint64) uint64 { return n + 1 })
	if player != nil && dur > 0 {
		_ = player.Seek(time.Duration(frac * float64(dur)))
	}
}

func (s *controlsState) endScrub(localX float32, dur time.Duration, player *Player, commit bool) {
	s.mu.Lock()
	if !s.scrubbing {
		s.mu.Unlock()
		return
	}
	frac := s.scrubFrac
	if commit && s.scrubWidth > 0 {
		frac = clampFrac(float64(localX), s.scrubWidth)
	}
	s.scrubbing = false
	s.scrubFrac = frac
	s.mu.Unlock()
	s.scrubSig.Update(func(n uint64) uint64 { return n + 1 })
	if commit && player != nil && dur > 0 {
		_ = player.Seek(time.Duration(frac * float64(dur)))
	}
}

func (s *controlsState) scrubSnapshot() (bool, float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.scrubbing, s.scrubFrac
}

func (s *controlsState) setScrubWidth(w float64) {
	if w <= 0 {
		return
	}
	s.mu.Lock()
	s.scrubWidth = w
	s.mu.Unlock()
}

func (s *controlsState) setVolWidth(w float64) {
	if w <= 0 {
		return
	}
	s.mu.Lock()
	s.volWidth = w
	s.mu.Unlock()
}

func (s *controlsState) startVolDrag(localX float32, player *Player) {
	s.mu.Lock()
	s.volDragging = true
	frac := clampFrac(float64(localX), s.volWidth)
	s.mu.Unlock()
	if player != nil {
		_ = player.SetVolume(frac)
		if frac > 0 && player.Muted() {
			_ = player.SetMuted(false)
		}
	}
}

func (s *controlsState) moveVolDrag(localX float32, player *Player) {
	s.mu.Lock()
	if !s.volDragging {
		s.mu.Unlock()
		return
	}
	frac := clampFrac(float64(localX), s.volWidth)
	s.mu.Unlock()
	if player != nil {
		_ = player.SetVolume(frac)
		if frac > 0 && player.Muted() {
			_ = player.SetMuted(false)
		}
	}
}

func (s *controlsState) endVolDrag() {
	s.mu.Lock()
	s.volDragging = false
	s.mu.Unlock()
}

func clampFrac(x, width float64) float64 {
	if width <= 0 || math.IsNaN(x) {
		return 0
	}
	f := x / width
	if f < 0 {
		return 0
	}
	if f > 1 {
		return 1
	}
	return f
}

// FormatClock formats a media timestamp as "M:SS" or "H:MM:SS".
func FormatClock(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	total := int64(d / time.Second)
	h := total / 3600
	m := (total % 3600) / 60
	s := total % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}

// FormatRate formats a playback speed multiplier cleanly (e.g. "1x", "1.25x").
func FormatRate(rate float64) string {
	return strconv.FormatFloat(rate, 'f', -1, 64) + "x"
}

// HandleKey processes standard video transport keyboard shortcuts on player:
//   - Space: toggle play/pause
//   - Left / Right: seek backward / forward by seekStep (3x with Shift)
//   - M: toggle mute
//   - Up / Down: increase / decrease volume by volumeStep
//
// Pass 0 for seekStep or volumeStep to use defaults (5s and 0.1).
// Returns true if the event matched a shortcut.
func HandleKey(player *Player, ev *ui.InputEvent, seekStep time.Duration, volumeStep float64) bool {
	if player == nil || player.Closed() || ev == nil {
		return false
	}
	if ev.Mods&(input.ModCtrl|input.ModSuper|input.ModAlt) != 0 {
		return false
	}
	if seekStep <= 0 {
		seekStep = defaultSeekStep
	}
	if volumeStep <= 0 {
		volumeStep = defaultVolumeStep
	}
	step := seekStep
	if ev.Mods&input.ModShift != 0 {
		step *= 3
	}

	switch ev.Key {
	case input.KeySpace:
		_ = player.TogglePlay()
		return true
	case input.KeyLeft:
		target := player.Position() - step
		if target < 0 {
			target = 0
		}
		_ = player.Seek(target)
		return true
	case input.KeyRight:
		target := player.Position() + step
		if dur := player.Duration(); dur > 0 && target > dur {
			target = dur
		}
		_ = player.Seek(target)
		return true
	case input.KeyM:
		_ = player.SetMuted(!player.Muted())
		return true
	case input.KeyUp:
		_ = player.SetVolume(player.Volume() + volumeStep)
		if player.Muted() && player.Volume() > 0 {
			_ = player.SetMuted(false)
		}
		return true
	case input.KeyDown:
		_ = player.SetVolume(player.Volume() - volumeStep)
		return true
	default:
		return false
	}
}

func nextPlaybackRate(cur float64, rates []float64) float64 {
	if len(rates) == 0 {
		rates = defaultPlaybackRates
	}
	for _, r := range rates {
		if r > cur+0.001 {
			return r
		}
	}
	return rates[0]
}

// Controls renders a headless-first, composable media transport bar for player.
// All dynamic state subscriptions (position, scrubbing, play state, volume,
// mute, loop, rate) stay inside isolated inner ui.Scopes so playback ticks
// never rebuild parent views.
func Controls(c *ui.Ctx, player *Player, opts ...ControlsOpts) ui.Node {
	var o ControlsOpts
	if len(opts) > 0 {
		o = opts[0]
	}
	th := mergeControlsTheme(o.Theme)
	seekStep := o.SeekStep
	if seekStep <= 0 {
		seekStep = defaultSeekStep
	}
	volStep := o.VolumeStep
	if volStep <= 0 {
		volStep = defaultVolumeStep
	}
	rates := o.Rates
	if len(rates) == 0 {
		rates = defaultPlaybackRates
	}
	label := o.Label
	if label == "" {
		label = "Video Controls"
	}

	st := ui.Use[controlsState](c)

	bar := ui.Box(c).
		AlignSelf(ui.AlignStretch).
		Access(ui.Access{
			Role:  input.RoleToolbar,
			Label: label,
		})
	if o.Render == nil {
		bar = bar.
			H(ui.Px(th.Height)).
			PadXY(10, 6).
			Radius(th.Radius).
			Bg(th.Background).
			Border(ui.Border{Width: 1, Color: th.Border})
	}
	if o.TestID != "" {
		bar = bar.TestID(o.TestID)
	}
	if !o.DisableKeyboard && player != nil {
		bar = bar.Focusable().Input(ui.Input{
			OnKeyDown: func(ev *ui.InputEvent) {
				if HandleKey(player, ev, seekStep, volStep) {
					ev.StopPropagation()
					ev.PreventDefault()
				}
			},
		})
	}

	buildParts := func(c *ui.Ctx) *ControlsParts {
		_ = st.scrubSig.Get(c)
		state := media.StateIdle
		var pos, dur time.Duration
		vol := 1.0
		var muted, loop bool
		rate := 1.0
		if player != nil {
			state = player.WatchState(c)
			pos = player.WatchPosition(c)
			dur = player.WatchDuration(c)
			vol = player.WatchVolume(c)
			muted = player.WatchMuted(c)
			loop = player.WatchLoop(c)
			rate = player.WatchRate(c)
			if state == media.StatePlaying {
				c.WakeAfter(clockPollInterval)
				pos = player.Position()
			}
		}
		scrubbing, scrubFrac := st.scrubSnapshot()
		var progress float64
		scrubPos := pos
		if scrubbing {
			progress = scrubFrac
			if dur > 0 {
				scrubPos = time.Duration(scrubFrac * float64(dur))
			}
		} else if dur > 0 {
			progress = clampFrac(float64(pos), float64(dur))
		}
		displayPos := pos
		if scrubbing {
			displayPos = scrubPos
		}
		themeCopy := th
		ratesCopy := slices.Clone(rates)
		return &ControlsParts{
			Player:        player,
			State:         state,
			Ready:         state.IsReady(),
			Playing:       state == media.StatePlaying,
			Position:      pos,
			Duration:      dur,
			Progress:      progress,
			Scrubbing:     scrubbing,
			ScrubPosition: scrubPos,
			Volume:        vol,
			Muted:         muted,
			Loop:          loop,
			Rate:          rate,
			Rates:         ratesCopy,
			TimeLabel:     FormatClock(displayPos),
			DurationLabel: FormatClock(dur),
			Theme:         &themeCopy,
			Play: func() {
				if player != nil {
					_ = player.Play()
				}
			},
			Pause: func() {
				if player != nil {
					_ = player.Pause()
				}
			},
			TogglePlay: func() {
				if player != nil {
					_ = player.TogglePlay()
				}
			},
			Seek: func(t time.Duration) {
				if player != nil {
					_ = player.Seek(t)
				}
			},
			SeekBy: func(delta time.Duration) {
				if player != nil {
					target := player.Position() + delta
					if target < 0 {
						target = 0
					}
					if d := player.Duration(); d > 0 && target > d {
						target = d
					}
					_ = player.Seek(target)
				}
			},
			SeekFrac: func(frac float64) {
				if player != nil {
					if d := player.Duration(); d > 0 {
						f := clampFrac(frac, 1)
						_ = player.Seek(time.Duration(f * float64(d)))
					}
				}
			},
			SetVolume: func(v float64) {
				if player != nil {
					_ = player.SetVolume(v)
				}
			},
			ToggleMute: func() {
				if player != nil {
					_ = player.SetMuted(!player.Muted())
				}
			},
			ToggleLoop: func() {
				if player != nil {
					_ = player.SetLoop(!player.Loop())
				}
			},
			SetRate: func(r float64) {
				if player != nil {
					_ = player.SetRate(r)
				}
			},
			CycleRate: func() {
				if player != nil {
					_ = player.SetRate(nextPlaybackRate(player.Rate(), rates))
				}
			},
		}
	}

	return bar.Body(func() {
		ui.Scope(c, func(c *ui.Ctx) {
			parts := buildParts(c)
			if o.Render != nil {
				o.Render(c, parts)
				return
			}

			ui.Row(c).Fill().Cross(ui.AlignCenter).Gap(8).Body(func() {
				// 1. Play / Pause button.
				if o.RenderPlay != nil {
					o.RenderPlay(c, parts)
				} else {
					renderDefaultPlayButton(c, parts)
				}

				// 2. Seek scrubber with live drag scrub.
				if o.RenderScrubber != nil {
					o.RenderScrubber(c, parts)
				} else {
					renderDefaultScrubber(c, parts, st, seekStep)
				}

				// 3. Time clock.
				if o.RenderClock != nil {
					o.RenderClock(c, parts)
				} else {
					renderDefaultClock(c, parts)
				}

				// 4. Mute + Volume slider.
				if !o.HideVolume {
					if o.RenderVolume != nil {
						o.RenderVolume(c, parts)
					} else {
						renderDefaultVolume(c, parts, st)
					}
				}

				// 5. Loop toggle.
				if !o.HideLoop {
					if o.RenderLoop != nil {
						o.RenderLoop(c, parts)
					} else {
						renderDefaultLoopButton(c, parts)
					}
				}

				// 6. Rate selector.
				if !o.HideRate {
					if o.RenderRate != nil {
						o.RenderRate(c, parts)
					} else {
						renderDefaultRateButton(c, parts)
					}
				}
			})
		})
	})
}

func renderDefaultPlayButton(c *ui.Ctx, p *ControlsParts) {
	label := "Play"
	if p.Playing {
		label = "Pause"
	}
	ui.Box(c).
		PadXY(10, 5).
		Radius(6).
		Bg(p.Theme.Surface).
		Cursor(input.CursorPointer).
		Focusable().
		TestID("video-play").
		Access(ui.Access{
			Role:  input.RoleButton,
			Label: label,
		}).
		OnClick(func(*ui.InputEvent) { p.TogglePlay() }).
		Body(func() {
			ui.Text(c, label).Fg(p.Theme.Foreground)
		})
}

func renderDefaultScrubber(c *ui.Ctx, p *ControlsParts, st *controlsState, seekStep time.Duration) {
	disabled := p.Duration <= 0
	var states input.AccessStates
	if disabled {
		states |= input.AccessDisabled
	}
	nowSec := p.Position.Seconds()
	if p.Scrubbing {
		nowSec = p.ScrubPosition.Seconds()
	}
	maxSec := p.Duration.Seconds()
	if maxSec < 0 {
		maxSec = 0
	}
	pct := float32(p.Progress * 100)
	trackH := p.Theme.TrackHeight
	thumbSz := p.Theme.ThumbSize

	scrubber := ui.Box(c).
		W(ui.Flex(1)).
		H(ui.Px(max(thumbSz+8, 22))).
		Cursor(input.CursorPointer).
		Focusable().
		TestID("video-seek").
		Access(ui.Access{
			Role:   input.RoleSlider,
			Label:  "Seek",
			Value:  p.TimeLabel,
			States: states,
			Min:    0,
			Max:    maxSec,
			Now:    nowSec,
			Step:   seekStep.Seconds(),
		}).
		OnLayout(func(bounds, _ geom.RectF) {
			st.setScrubWidth(bounds.W)
		})

	if !disabled {
		dur := p.Duration
		player := p.Player
		scrubber = scrubber.Input(ui.Input{
			Opaque: true,
			OnPointerDown: func(ev *ui.InputEvent) {
				ev.SetCapture()
				st.startScrub(ev.LocalX, dur, player)
				ev.StopPropagation()
			},
			OnPointerMove: func(ev *ui.InputEvent) {
				if ev.Buttons&1 != 0 {
					st.moveScrub(ev.LocalX, dur, player)
				}
			},
			OnPointerUp: func(ev *ui.InputEvent) {
				ev.ReleaseCapture()
				st.endScrub(ev.LocalX, dur, player, true)
			},
			OnPointerCancel: func(ev *ui.InputEvent) {
				ev.ReleaseCapture()
				st.endScrub(ev.LocalX, dur, player, false)
			},
		})
	}

	scrubber.Body(func() {
		// Background track centered vertically.
		ui.Box(c).
			Absolute().
			Pos(0, max((thumbSz+8-trackH)*0.5, 0)).
			Size(ui.Pct(100), ui.Px(trackH)).
			Radius(trackH * 0.5).
			Bg(p.Theme.Track).
			Input(ui.Input{PassThrough: true}).
			Body(func() {
				ui.Box(c).
					Size(ui.Pct(pct), ui.Pct(100)).
					Radius(trackH * 0.5).
					Bg(p.Theme.Accent).
					Input(ui.Input{PassThrough: true})
			})
	})
}

func renderDefaultClock(c *ui.Ctx, p *ControlsParts) {
	ui.Text(c, p.TimeLabel+" / "+p.DurationLabel).
		Fg(p.Theme.Muted).
		TestID("video-clock").
		Access(ui.Access{
			Role:  input.RoleStatus,
			Label: "Time",
			Value: p.TimeLabel + " / " + p.DurationLabel,
		})
}

func renderDefaultVolume(c *ui.Ctx, p *ControlsParts, st *controlsState) {
	muteLabel := "Mute"
	var muteStates input.AccessStates
	muteBg := p.Theme.Surface
	if p.Muted {
		muteLabel = "Unmute"
		muteStates |= input.AccessChecked
		muteBg = p.Theme.ActiveBg
	}

	ui.Row(c).Cross(ui.AlignCenter).Gap(6).Body(func() {
		ui.Box(c).
			PadXY(8, 5).
			Radius(6).
			Bg(muteBg).
			Cursor(input.CursorPointer).
			Focusable().
			TestID("video-mute").
			Access(ui.Access{
				Role:   input.RoleToggleButton,
				Label:  muteLabel,
				States: muteStates,
			}).
			OnClick(func(*ui.InputEvent) { p.ToggleMute() }).
			Body(func() {
				ui.Text(c, muteLabel).Fg(p.Theme.Foreground)
			})

		effectiveVol := p.Volume
		if p.Muted {
			effectiveVol = 0
		}
		volPct := float32(media.ClampVolume(effectiveVol) * 100)
		trackH := p.Theme.TrackHeight
		player := p.Player

		ui.Box(c).
			W(ui.Px(76)).
			H(ui.Px(20)).
			Cursor(input.CursorPointer).
			Focusable().
			TestID("video-volume").
			Access(ui.Access{
				Role:  input.RoleSlider,
				Label: "Volume",
				Value: fmt.Sprintf("%.0f%%", effectiveVol*100),
				Min:   0,
				Max:   100,
				Now:   effectiveVol * 100,
				Step:  5,
			}).
			OnLayout(func(bounds, _ geom.RectF) {
				st.setVolWidth(bounds.W)
			}).
			Input(ui.Input{
				Opaque: true,
				OnPointerDown: func(ev *ui.InputEvent) {
					ev.SetCapture()
					st.startVolDrag(ev.LocalX, player)
					ev.StopPropagation()
				},
				OnPointerMove: func(ev *ui.InputEvent) {
					if ev.Buttons&1 != 0 {
						st.moveVolDrag(ev.LocalX, player)
					}
				},
				OnPointerUp: func(ev *ui.InputEvent) {
					ev.ReleaseCapture()
					st.endVolDrag()
				},
				OnPointerCancel: func(ev *ui.InputEvent) {
					ev.ReleaseCapture()
					st.endVolDrag()
				},
			}).
			Body(func() {
				ui.Box(c).
					Absolute().
					Pos(0, max((20-trackH)*0.5, 0)).
					Size(ui.Pct(100), ui.Px(trackH)).
					Radius(trackH * 0.5).
					Bg(p.Theme.Track).
					Input(ui.Input{PassThrough: true}).
					Body(func() {
						ui.Box(c).
							Size(ui.Pct(volPct), ui.Pct(100)).
							Radius(trackH * 0.5).
							Bg(p.Theme.Accent).
							Input(ui.Input{PassThrough: true})
					})
			})
	})
}

func renderDefaultLoopButton(c *ui.Ctx, p *ControlsParts) {
	var states input.AccessStates
	bg := p.Theme.Surface
	if p.Loop {
		states |= input.AccessChecked
		bg = p.Theme.ActiveBg
	}
	ui.Box(c).
		PadXY(8, 5).
		Radius(6).
		Bg(bg).
		Cursor(input.CursorPointer).
		Focusable().
		TestID("video-loop").
		Access(ui.Access{
			Role:   input.RoleToggleButton,
			Label:  "Loop",
			States: states,
		}).
		OnClick(func(*ui.InputEvent) { p.ToggleLoop() }).
		Body(func() {
			ui.Text(c, "Loop").Fg(p.Theme.Foreground)
		})
}

func renderDefaultRateButton(c *ui.Ctx, p *ControlsParts) {
	rateStr := FormatRate(p.Rate)
	ui.Box(c).
		PadXY(8, 5).
		Radius(6).
		Bg(p.Theme.Surface).
		Cursor(input.CursorPointer).
		Focusable().
		TestID("video-rate").
		Access(ui.Access{
			Role:  input.RoleButton,
			Label: "Playback Speed",
			Value: rateStr,
		}).
		OnClick(func(*ui.InputEvent) { p.CycleRate() }).
		Body(func() {
			ui.Text(c, rateStr).Fg(p.Theme.Foreground)
		})
}
