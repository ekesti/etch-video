package view

import (
	"math"
	"sync"

	"ekesti.dev/etch/gfx/geom"
	"ekesti.dev/etch/gfx/gpu"
	"ekesti.dev/etch/sys/input"
	"ekesti.dev/etch/ui"

	"ekesti.dev/etch-video/engine"
	"ekesti.dev/etch-video/media"
)

// Fit controls how decoded video frames are scaled inside the Video container.
type Fit uint8

const (
	// FitContain scales the video uniformly to fit completely inside the box,
	// preserving aspect ratio (letterboxing/pillarboxing as needed).
	FitContain Fit = iota
	// FitCover scales the video uniformly to fill the box completely, cropping
	// any overflow while preserving aspect ratio.
	FitCover
	// FitFill stretches the video to match the container bounds exactly.
	FitFill
)

func (f Fit) toImageFit() ui.ImageFit {
	switch f {
	case FitCover:
		return ui.ImageFitCover
	case FitFill:
		return ui.ImageFitFill
	default:
		return ui.ImageFitContain
	}
}

// VideoOpts configures the Video rendering component.
type VideoOpts struct {
	Fit           Fit
	Radius        float32
	FilterNearest bool
	Alt           string
	TestID        string
	// Background sets the letterbox fill color behind the video surface.
	// Leave zero for transparent/default container background.
	Background ui.Color
	// DisableKeyboard disables built-in Space/Arrow/M shortcuts on the Video surface.
	DisableKeyboard bool
	// Fallback renders when player is nil or closed.
	Fallback func(c *ui.Ctx)
	// Loading renders while media is loading and no video frame is available yet.
	Loading func(c *ui.Ctx)
	// Error renders when playback enters StateError.
	Error func(c *ui.Ctx, err error)
}

type videoFrameSnapshot struct {
	texHandle gpu.TextureHandle
	srcW      int
	srcH      int
	boxW      float64
	boxH      float64
}

// videoMountState is retained per mounted Video call via ui.Use and manages
// GPU external texture registration/updates, OnFrame wakeups, strict OnRelease
// ownership, and deterministic cleanup on player close or unmount.
type videoMountState struct {
	mu sync.Mutex

	res        ui.Resources
	player     *Player
	unsubFrame func()

	texHandle gpu.TextureHandle
	srcW      int
	srcH      int
	boxW      float64
	boxH      float64

	ingesting    bool
	ingestAgain  bool
	ingestNotify bool
	disposed     bool

	// Narrow reactive signal read ONLY inside Video's isolated inner ui.Scope
	// so 60fps frame updates NEVER rebuild parent components.
	frameGen ui.State[uint64]
}

func (st *videoMountState) bind(player *Player, res ui.Resources) {
	var oldUnsub func()
	var oldRes ui.Resources
	var oldTex gpu.TextureHandle
	register := false

	st.mu.Lock()
	st.disposed = false
	prevRes := st.res
	st.res = res

	if st.player != player {
		oldUnsub = st.unsubFrame
		oldRes = prevRes
		oldTex = st.texHandle
		st.player = player
		st.unsubFrame = nil
		st.texHandle = gpu.TextureHandle{}
		st.srcW, st.srcH = 0, 0
		register = player != nil && !player.Closed()
	} else if prevRes != res && prevRes != nil {
		oldRes = prevRes
		oldTex = st.texHandle
		st.texHandle = gpu.TextureHandle{}
		st.srcW, st.srcH = 0, 0
	}
	st.mu.Unlock()

	if oldUnsub != nil {
		oldUnsub()
	}
	deleteTextureSafe(oldRes, oldTex)

	if register {
		unsub := player.addFrameListener(st.onFrame, st.onPlayerClosed)
		st.mu.Lock()
		if st.disposed || st.player != player {
			st.mu.Unlock()
			unsub()
			return
		}
		st.unsubFrame = unsub
		st.mu.Unlock()
	}
	if player != nil && !player.Closed() {
		// Consume any preroll frame already queued before mount without calling
		// State.Set during the active build pass.
		st.ingestFrame(false)
	}
}

func (st *videoMountState) detach() {
	st.bind(nil, nil)
}

func (st *videoMountState) onPlayerClosed() {
	st.mu.Lock()
	oldRes := st.res
	oldTex := st.texHandle
	st.texHandle = gpu.TextureHandle{}
	st.srcW, st.srcH = 0, 0
	disposed := st.disposed
	st.mu.Unlock()

	deleteTextureSafe(oldRes, oldTex)
	if !disposed && oldTex.Valid() {
		st.frameGen.Update(func(n uint64) uint64 { return n + 1 })
	}
}

// Dispose implements Etch's ui.Use deterministic unmount hook.
func (st *videoMountState) Dispose() {
	st.mu.Lock()
	st.disposed = true
	oldUnsub := st.unsubFrame
	oldRes := st.res
	oldTex := st.texHandle
	st.player = nil
	st.unsubFrame = nil
	st.res = nil
	st.texHandle = gpu.TextureHandle{}
	st.srcW, st.srcH = 0, 0
	st.mu.Unlock()

	if oldUnsub != nil {
		oldUnsub()
	}
	deleteTextureSafe(oldRes, oldTex)
}

func deleteTextureSafe(res ui.Resources, tex gpu.TextureHandle) {
	if res != nil && tex.Valid() {
		res.DeleteTexture(tex)
	}
}

func (st *videoMountState) onFrame() {
	st.ingestFrame(true)
}

// ingestFrame drains pending decoded frames in order without holding st.mu
// across backend, ui.Resources, or OnRelease callbacks. Re-entrant onFrame
// calls coalesce via ingestAgain to prevent recursion or deadlocks.
func (st *videoMountState) ingestFrame(notify bool) {
	st.mu.Lock()
	if st.disposed || st.player == nil {
		st.mu.Unlock()
		return
	}
	if st.ingesting {
		st.ingestAgain = true
		if notify {
			st.ingestNotify = true
		}
		st.mu.Unlock()
		return
	}
	st.ingesting = true
	curNotify := notify
	st.mu.Unlock()

	defer func() {
		st.mu.Lock()
		st.ingesting = false
		st.ingestAgain = false
		st.ingestNotify = false
		st.mu.Unlock()
	}()

	for {
		st.ingestOne(curNotify)

		st.mu.Lock()
		if !st.ingestAgain || st.disposed || st.player == nil {
			st.ingesting = false
			st.ingestAgain = false
			st.ingestNotify = false
			st.mu.Unlock()
			return
		}
		st.ingestAgain = false
		curNotify = curNotify || st.ingestNotify
		st.ingestNotify = false
		st.mu.Unlock()
	}
}

func (st *videoMountState) ingestOne(notify bool) {
	st.mu.Lock()
	if st.disposed || st.player == nil {
		st.mu.Unlock()
		return
	}
	player := st.player
	res := st.res
	prevTex := st.texHandle
	st.mu.Unlock()

	desc, ok := player.nextFrame()
	if !ok {
		return
	}

	// Always wrap OnRelease with sync.Once so error-path cleanup is guaranteed
	// leak-free and idempotent regardless of whether ui.Resources invoked it.
	safeRelease := engine.OnceRelease(desc.OnRelease)
	desc.OnRelease = safeRelease

	if res == nil {
		if safeRelease != nil {
			safeRelease()
		}
		return
	}

	var (
		nextHandle gpu.TextureHandle
		err        error
	)
	if !prevTex.Valid() {
		nextHandle, err = res.RegisterTexture(desc)
	} else {
		nextHandle, err = res.UpdateTexture(prevTex, desc)
		if err != nil {
			// Guarantee desc.OnRelease fires even if a custom Resources impl skipped it.
			if safeRelease != nil {
				safeRelease()
			}
			// Clear and delete prevTex so its held frame releases cleanly too.
			var toDelete gpu.TextureHandle
			st.mu.Lock()
			if st.texHandle == prevTex && st.res == res {
				st.texHandle = gpu.TextureHandle{}
				st.srcW, st.srcH = 0, 0
				toDelete = prevTex
			}
			st.mu.Unlock()
			if toDelete.Valid() {
				res.DeleteTexture(toDelete)
				if notify {
					st.frameGen.Update(func(n uint64) uint64 { return n + 1 })
				}
			}
			return
		}
	}
	if err != nil || !nextHandle.Valid() {
		if safeRelease != nil {
			safeRelease()
		}
		return
	}

	var dropNew bool
	st.mu.Lock()
	if st.disposed || st.player != player || st.res != res {
		dropNew = true
	} else {
		st.texHandle = nextHandle
		st.srcW = desc.Width
		st.srcH = desc.Height
	}
	st.mu.Unlock()

	if dropNew {
		res.DeleteTexture(nextHandle)
		return
	}
	if notify {
		st.frameGen.Update(func(n uint64) uint64 { return n + 1 })
	}
}

func (st *videoMountState) setBoxSize(w, h float64, notify bool) {
	if w <= 0 || h <= 0 {
		return
	}
	st.mu.Lock()
	if st.disposed || (st.boxW == w && st.boxH == h) {
		st.mu.Unlock()
		return
	}
	st.boxW = w
	st.boxH = h
	st.mu.Unlock()
	if notify {
		st.frameGen.Update(func(n uint64) uint64 { return n + 1 })
	}
}

func (st *videoMountState) snapshot() videoFrameSnapshot {
	st.mu.Lock()
	defer st.mu.Unlock()
	return videoFrameSnapshot{
		texHandle: st.texHandle,
		srcW:      st.srcW,
		srcH:      st.srcH,
		boxW:      st.boxW,
		boxH:      st.boxH,
	}
}

// Video mounts a GPU-accelerated video surface driven by player inside the
// current Etch layout tree.
//
// Frame updates execute inside an isolated leaf ui.Scope using ui.Texture +
// ui.Resources.UpdateTexture so 60fps playback triggers zero parent component
// rebuilds.
func Video(c *ui.Ctx, player *Player, opts ...VideoOpts) ui.Node {
	var o VideoOpts
	if len(opts) > 0 {
		o = opts[0]
	}

	// Acquire ui.Use slot unconditionally in stable hook order.
	mount := ui.Use[videoMountState](c)
	if player != nil && !player.Closed() {
		mount.bind(player, c.Resources())
	} else {
		mount.detach()
	}

	box := ui.Box(c).AlignSelf(ui.AlignStretch)
	if o.Background != (ui.Color{}) {
		box = box.Bg(o.Background)
	}
	if o.Radius > 0 {
		box = box.Radius(o.Radius).Clip(ui.ClipRounded)
	} else if o.Fit == FitCover {
		box = box.Clip(ui.ClipRect)
	}
	if o.TestID != "" {
		box = box.TestID(o.TestID)
	}
	alt := o.Alt
	if alt == "" {
		alt = "Video"
	}
	box = box.Access(ui.Access{
		Role:            input.RoleImage,
		Label:           alt,
		RoleDescription: "video",
	})
	if !o.DisableKeyboard && player != nil {
		box = box.Focusable().Input(ui.Input{
			Opaque: true,
			OnKeyDown: func(ev *ui.InputEvent) {
				if HandleKey(player, ev, 0, 0) {
					ev.StopPropagation()
					ev.PreventDefault()
				}
			},
		})
	}
	box = box.OnLayout(func(bounds, _ geom.RectF) {
		mount.setBoxSize(bounds.W, bounds.H, true)
	})

	return box.Body(func() {
		// Narrow leaf ui.Scope isolates all 60fps frame updates, state changes,
		// and metadata updates from enclosing parent components.
		ui.Scope(c, func(c *ui.Ctx) {
			_ = mount.frameGen.Get(c)
			if player == nil || player.Closed() {
				if o.Fallback != nil {
					o.Fallback(c)
				}
				return
			}

			st := player.WatchState(c)
			meta := player.WatchMetadata(c)
			snap := mount.snapshot()

			if st == media.StateError {
				err := player.WatchErr(c)
				if o.Error != nil {
					o.Error(c, err)
					return
				}
				if o.Fallback != nil {
					o.Fallback(c)
					return
				}
				return
			}

			if snap.texHandle.Valid() {
				renderVideoTexture(c, snap, meta, o)
				return
			}

			if st == media.StateLoading || st == media.StateIdle {
				if o.Loading != nil {
					o.Loading(c)
					return
				}
			}
			if o.Fallback != nil {
				o.Fallback(c)
			}
		})
	})
}

func renderVideoTexture(c *ui.Ctx, snap videoFrameSnapshot, meta media.Metadata, o VideoOpts) {
	rot := media.NormalizeRotation(meta.Rotation)
	imgFit := o.Fit.toImageFit()

	if rot == 0 {
		ui.Texture(c, snap.texHandle, ui.TextureOpts{
			Fit:           imgFit,
			FilterNearest: o.FilterNearest,
		}).Fill()
		return
	}

	if rot == 180 {
		ui.Texture(c, snap.texHandle, ui.TextureOpts{
			Fit:           imgFit,
			FilterNearest: o.FilterNearest,
		}).Fill().TransformOrigin(0.5, 0.5).Rotate(math.Pi)
		return
	}

	// 90° or 270° clockwise rotation: size a centered pre-rotation texture node
	// so after ±90° rotation it matches FitContain / FitCover / FitFill accurately.
	srcW := float64(snap.srcW)
	srcH := float64(snap.srcH)
	if srcW <= 0 || srcH <= 0 {
		srcW, srcH = float64(meta.Width), float64(meta.Height)
	}
	boxW, boxH := snap.boxW, snap.boxH
	if boxW <= 0 || boxH <= 0 || srcW <= 0 || srcH <= 0 {
		rad := float32(math.Pi / 2)
		if rot == 270 {
			rad = -rad
		}
		ui.Texture(c, snap.texHandle, ui.TextureOpts{
			Fit:           imgFit,
			FilterNearest: o.FilterNearest,
		}).Fill().TransformOrigin(0.5, 0.5).Rotate(rad)
		return
	}

	var preW, preH float64
	switch o.Fit {
	case FitFill:
		preW, preH = boxH, boxW
	case FitCover:
		dispW, dispH := srcH, srcW
		sc := max(boxW/dispW, boxH/dispH)
		preW, preH = srcW*sc, srcH*sc
	default: // FitContain
		dispW, dispH := srcH, srcW
		sc := min(boxW/dispW, boxH/dispH)
		preW, preH = srcW*sc, srcH*sc
	}

	rad := float32(math.Pi / 2)
	if rot == 270 {
		rad = -rad
	}
	left := float32((boxW - preW) * 0.5)
	top := float32((boxH - preH) * 0.5)
	ui.Texture(c, snap.texHandle, ui.TextureOpts{
		Fit:           ui.ImageFitFill,
		FilterNearest: o.FilterNearest,
	}).Absolute().Pos(left, top).Size(ui.Px(float32(preW)), ui.Px(float32(preH))).
		TransformOrigin(0.5, 0.5).Rotate(rad)
}
