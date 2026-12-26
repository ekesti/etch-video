//go:build windows && (amd64 || arm64)

package engine

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"ekesti.dev/etch/gfx/gpu"

	"ekesti.dev/etch-video/media"
)

func findFFmpeg(t *testing.T) string {
	t.Helper()
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		return p
	}
	candidates := []string{
		`F:\clq\ffmpeg\bin\ffmpeg.exe`,
		`C:\ffmpeg\bin\ffmpeg.exe`,
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	t.Skip("ffmpeg not installed; skipping live media generation test")
	return ""
}

// generateTestColorBarsMP4 creates a 1.5s 320x240 30fps H.264 MP4 with three
// vertical color bands (left=Red, middle=Green, right=Blue) and an AAC tone.
func generateTestColorBarsMP4(t *testing.T) string {
	t.Helper()
	ffmpeg := findFFmpeg(t)
	out := filepath.Join(t.TempDir(), "colorbars.mp4")
	// Use geq/drawbox to make crisp solid Red / Green / Blue vertical bands.
	filter := "color=c=black:s=320x240:r=30:d=1.5," +
		"drawbox=x=0:y=0:w=106:h=240:color=red@1.0:t=fill," +
		"drawbox=x=106:y=0:w=108:h=240:color=lime@1.0:t=fill," +
		"drawbox=x=214:y=0:w=106:h=240:color=blue@1.0:t=fill," +
		"format=yuv420p"
	cmd := exec.Command(ffmpeg,
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", filter,
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1.5",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-colorspace", "bt709", "-color_trc", "bt709", "-color_primaries", "bt709",
		"-profile:v", "baseline", "-level", "3.0", "-g", "15",
		"-c:a", "aac", "-b:a", "64k",
		"-movflags", "+faststart",
		out,
	)
	if outBytes, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg generate colorbars.mp4 failed: %v\n%s", err, string(outBytes))
	}
	return out
}

func generateTestAudioOnlyMP4(t *testing.T) string {
	t.Helper()
	ffmpeg := findFFmpeg(t)
	out := filepath.Join(t.TempDir(), "audioonly.m4a")
	cmd := exec.Command(ffmpeg,
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "sine=frequency=520:duration=1.0",
		"-c:a", "aac", "-b:a", "64k",
		out,
	)
	if outBytes, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg generate audioonly.m4a failed: %v\n%s", err, string(outBytes))
	}
	return out
}

func assertZeroWindowsLeaks(t *testing.T, baseNotify int, baseSlots, baseFences, baseHandles int64) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		n := activeMFNotifyCount()
		s := winLiveTexSlots.Load()
		f := winLiveSharedFences.Load()
		h := winLiveNTHandles.Load()
		if n == baseNotify && s == baseSlots && f == baseFences && h == baseHandles {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("Windows resource leak detected: notify=%d(want %d) slots=%d(want %d) fences=%d(want %d) ntHandles=%d(want %d)",
				n, baseNotify, s, baseSlots, f, baseFences, h, baseHandles)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestWindowsProbe(t *testing.T) {
	baseN := activeMFNotifyCount()
	baseS := winLiveTexSlots.Load()
	baseF := winLiveSharedFences.Load()
	baseH := winLiveNTHandles.Load()

	res := Probe()
	t.Logf("Probe() = %+v", res)
	if !res.Available {
		t.Fatalf("Probe().Available = false, want true (Details=%q)", res.Details)
	}
	if res.Backend != "mediafoundation" {
		t.Fatalf("Probe().Backend = %q, want mediafoundation", res.Backend)
	}
	if len(res.PixelFormats) == 0 {
		t.Fatal("Probe().PixelFormats empty")
	}
	if res.Details == "" {
		t.Fatal("Probe().Details empty")
	}
	assertZeroWindowsLeaks(t, baseN, baseS, baseF, baseH)
}

func TestWindowsCOMNotifyRefcounting(t *testing.T) {
	baseN := activeMFNotifyCount()
	var gotEvent uint32
	var gotP1 uintptr
	var gotP2 uint32

	notify := newMFNotify(func(event uint32, p1 uintptr, p2 uint32) {
		gotEvent, gotP1, gotP2 = event, p1, p2
	})
	if activeMFNotifyCount() != baseN+1 {
		t.Fatalf("activeMFNotifyCount = %d, want %d", activeMFNotifyCount(), baseN+1)
	}

	var qiOut uintptr
	if hr := comQI(notify, &iidIMFMediaEngineNotify, &qiOut); hrFailed(hr) || qiOut != notify {
		t.Fatalf("QI(IMFMediaEngineNotify) failed: hr=%#x out=%#x", uint32(hr), qiOut)
	}
	var badOut uintptr
	if hr := comQI(notify, &iidID3D11Device5, &badOut); uint32(hr) != hrNoInterface || badOut != 0 {
		t.Fatalf("QI(unknown) = hr=%#x out=%#x, want E_NOINTERFACE", uint32(hr), badOut)
	}

	// Call EventNotify directly via the Go callback implementation.
	mfNotifyEventNotifyImpl(notify, mfEventFirstFrame, 42, 7)
	if gotEvent != mfEventFirstFrame || gotP1 != 42 || gotP2 != 7 {
		t.Fatalf("EventNotify got (%d,%d,%d), want (%d,42,7)", gotEvent, gotP1, gotP2, mfEventFirstFrame)
	}

	comRelease(qiOut)
	if activeMFNotifyCount() != baseN+1 {
		t.Fatalf("expected notify still alive after releasing QI ref")
	}
	comRelease(notify)
	if activeMFNotifyCount() != baseN {
		t.Fatalf("activeMFNotifyCount = %d after final release, want %d", activeMFNotifyCount(), baseN)
	}
}

func TestWindowsTexRingReuseAndLifetime(t *testing.T) {
	baseN := activeMFNotifyCount()
	baseS := winLiveTexSlots.Load()
	baseF := winLiveSharedFences.Load()
	baseH := winLiveNTHandles.Load()

	dev, ctx, _, err := createD3D11Device(media.HardwareDecodeAuto)
	if err != nil {
		t.Fatalf("createD3D11Device: %v", err)
	}
	defer comRelease(ctx)
	defer comRelease(dev)

	fence, err := newWinSharedFence(dev)
	if err != nil {
		t.Skipf("ID3D11Fence unavailable on this adapter: %v", err)
	}

	ring, err := newWinTexRing(dev, 128, 128, dxgiFormatB8G8R8A8Unorm)
	if err != nil {
		fence.release()
		t.Fatalf("newWinTexRing: %v", err)
	}

	// Distinct NT handles and monotonic AuxHandle values across all 3 slots.
	seenH := map[uintptr]bool{}
	seenAux := map[uintptr]bool{}
	for i, s := range ring.slots {
		if s == nil || s.tex == 0 || s.ntHandle == 0 || s.auxID == 0 {
			t.Fatalf("slot %d incomplete: %+v", i, s)
		}
		if seenH[s.ntHandle] {
			t.Fatalf("duplicate ntHandle %#x", s.ntHandle)
		}
		if seenAux[s.auxID] {
			t.Fatalf("duplicate auxID %#x", s.auxID)
		}
		seenH[s.ntHandle] = true
		seenAux[s.auxID] = true
	}

	// Acquire slot 0, mark in-flight, verify next acquire picks slot 1, then slot 2, then nil.
	s0, i0 := ring.acquireSlot()
	if s0 == nil || i0 != 0 {
		t.Fatalf("first acquire = (%v, %d), want slot 0", s0, i0)
	}
	ring.lastSlot = i0
	s0.inFlight.Store(true)
	s0.addRef()
	fence.addRef()

	s1, i1 := ring.acquireSlot()
	if s1 == nil || i1 != 1 {
		t.Fatalf("second acquire = (%v, %d), want slot 1", s1, i1)
	}
	s1.inFlight.Store(true)

	s2, i2 := ring.acquireSlot()
	if s2 == nil || i2 != 2 {
		t.Fatalf("third acquire = (%v, %d), want slot 2", s2, i2)
	}
	s2.inFlight.Store(true)

	if sNone, _ := ring.acquireSlot(); sNone != nil {
		t.Fatal("expected nil when all 3 slots are in flight")
	}

	// Retire slot 0 -> acquireSlot prefers lastSlot (0) for zero-churn D3D12 reuse!
	s0.inFlight.Store(false)
	sReuse, iReuse := ring.acquireSlot()
	if sReuse != s0 || iReuse != 0 {
		t.Fatalf("expected MRU slot 0 reuse, got idx=%d", iReuse)
	}

	// Close ring & fence while s0 still holds an extra ref (simulating in-flight GPU frame).
	s1.inFlight.Store(false)
	s2.inFlight.Store(false)
	ring.close()
	fence.release()

	if s0.ntHandle == 0 || s0.tex == 0 {
		t.Fatal("in-flight slot 0 handle/tex was prematurely closed before OnRelease")
	}
	if winLiveNTHandles.Load() != baseH+2 { // s0 ntHandle + fence ntHandle
		t.Fatalf("expected 2 live NT handles while frame in flight, got %d", winLiveNTHandles.Load()-baseH)
	}

	// Simulate OnRelease firing after teardown.
	s0.release()
	fence.release()
	assertZeroWindowsLeaks(t, baseN, baseS, baseF, baseH)
}

func TestWindowsLiveMediaFoundationPlayback(t *testing.T) {
	mp4 := generateTestColorBarsMP4(t)
	baseN := activeMFNotifyCount()
	baseS := winLiveTexSlots.Load()
	baseF := winLiveSharedFences.Load()
	baseH := winLiveNTHandles.Load()

	readyCh := make(chan media.Metadata, 4)
	endedCh := make(chan struct{}, 4)
	errCh := make(chan error, 4)
	frameCh := make(chan struct{}, 32)

	be, err := New(media.Options{
		AutoPlay:       false,
		Loop:           false,
		Muted:          true,
		Volume:         0.75,
		Rate:           1.0,
		HardwareDecode: media.HardwareDecodeAuto,
	}, media.Callbacks{
		OnReady: func(m media.Metadata) {
			select {
			case readyCh <- m:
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
		OnFrame: func() {
			select {
			case frameCh <- struct{}{}:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("engine.New failed: %v", err)
	}
	defer func() { _ = be.Close() }()

	if err := be.Open(media.FromFile(mp4)); err != nil {
		t.Fatalf("Open(%q): %v", mp4, err)
	}
	t0 := time.Now()
	step := func(name string) {
		t.Logf("[+%v] %s", time.Since(t0).Round(time.Millisecond), name)
	}

	// Wait for OnReady.
	var meta media.Metadata
	select {
	case meta = <-readyCh:
	case e := <-errCh:
		t.Fatalf("unexpected OnError during Open: %v", e)
	case <-time.After(10 * time.Second):
		t.Fatalf("timeout waiting for OnReady (state=%s)", be.State())
	}
	t.Logf("Metadata: %+v", meta)
	step("ready")
	if !meta.HasVideo || meta.Width != 320 || meta.Height != 240 {
		t.Fatalf("unexpected video metadata: %+v", meta)
	}
	if meta.Duration < time.Second {
		t.Fatalf("unexpected duration: %v", meta.Duration)
	}

	waitFrame := func(timeout time.Duration) gpu.ExternalTextureDesc {
		t.Helper()
		deadline := time.Now().Add(timeout)
		for {
			if desc, ok := be.NextFrame(); ok {
				return desc
			}
			rem := time.Until(deadline)
			if rem <= 0 {
				t.Fatalf("timeout waiting for NextFrame (state=%s pos=%v stats=%+v)", be.State(), be.Position(), be.Stats())
			}
			select {
			case <-frameCh:
			case e := <-errCh:
				t.Fatalf("unexpected OnError while waiting for frame: %v", e)
			case <-time.After(min(rem, 50*time.Millisecond)):
			}
		}
	}

	// 1. Preroll frame before Play().
	f0 := waitFrame(5 * time.Second)
	t.Logf("First frame: kind=%s fmt=%s %dx%d handle=%#x aux=%#x fence=%#x val=%d cs=%s rng=%s",
		f0.Kind, f0.Format, f0.Width, f0.Height, f0.Handle, f0.AuxHandle, f0.SyncFence, f0.SyncValue, f0.ColorSpace, f0.Range)
	if f0.Width != 320 || f0.Height != 240 {
		ReleaseDesc(&f0)
		t.Fatalf("frame size = %dx%d, want 320x240", f0.Width, f0.Height)
	}
	if Probe().ZeroCopy {
		if f0.Kind != gpu.ExternalHandleDXGIShared {
			ReleaseDesc(&f0)
			t.Fatalf("expected ExternalHandleDXGIShared on HW host, got %s", f0.Kind)
		}
		if f0.BackendHint != gpu.BackendD3D12 || f0.Handle == 0 || f0.AuxHandle == 0 || f0.SyncFence == 0 || f0.SyncValue == 0 {
			ReleaseDesc(&f0)
			t.Fatalf("invalid DXGIShared descriptor fields: %+v", f0)
		}
		// Verify another D3D11 device (representing cross-device interop like D3D12)
		// can open BOTH the shared texture NT handle AND the shared fence NT handle,
		// wait on the fence, and read back actual non-blank Red/Green/Blue color-bar pixels!
		verifySharedHandlesOpenable(t, f0)
	}
	// Idempotent OnRelease check: calling twice must be a safe no-op.
	rel0 := f0.OnRelease
	if rel0 == nil {
		t.Fatal("f0.OnRelease is nil")
	}
	rel0()
	rel0()

	// 2. Play & verify multi-frame zero-copy stream, advancing SyncValue, and AuxHandle reuse.
	if err := be.Play(); err != nil {
		t.Fatalf("Play: %v", err)
	}
	var lastVal uint64 = f0.SyncValue
	auxSeen := map[uintptr]int{}
	framesGot := 0
	for framesGot < 8 {
		d := waitFrame(3 * time.Second)
		if d.Kind == gpu.ExternalHandleDXGIShared {
			if d.SyncValue <= lastVal {
				ReleaseDesc(&d)
				t.Fatalf("SyncValue did not strictly increase: prev=%d cur=%d", lastVal, d.SyncValue)
			}
			lastVal = d.SyncValue
			auxSeen[d.AuxHandle]++
		}
		ReleaseDesc(&d)
		framesGot++
	}
	t.Logf("Collected %d live frames; unique AuxHandles=%d (%v); stats=%+v", framesGot, len(auxSeen), auxSeen, be.Stats())
	step("8-frames")
	if Probe().ZeroCopy && len(auxSeen) > winRingSlots {
		t.Fatalf("saw %d distinct AuxHandles, expected <= %d ring slots", len(auxSeen), winRingSlots)
	}
	if st := be.Stats(); st.FramesPresented < 9 || (Probe().ZeroCopy && !st.ZeroCopy) {
		t.Fatalf("unexpected stats: %+v", st)
	}

	// 3. Controls: Volume, Muted, Rate, Loop.
	if err := be.SetVolume(0.4); err != nil || be.Volume() != 0.4 {
		t.Fatalf("SetVolume(0.4): err=%v got=%v", err, be.Volume())
	}
	if err := be.SetVolume(3.5); err != nil || be.Volume() != 1.0 {
		t.Fatalf("SetVolume(3.5) clamp: err=%v got=%v", err, be.Volume())
	}
	if err := be.SetMuted(false); err != nil || be.Muted() {
		t.Fatalf("SetMuted(false): err=%v got=%v", err, be.Muted())
	}
	if err := be.SetMuted(true); err != nil || !be.Muted() {
		t.Fatalf("SetMuted(true): err=%v got=%v", err, be.Muted())
	}
	if err := be.SetRate(1.5); err != nil || be.Rate() != 1.5 {
		t.Fatalf("SetRate(1.5): err=%v got=%v", err, be.Rate())
	}
	if err := be.SetRate(1.0); err != nil || be.Rate() != 1.0 {
		t.Fatalf("SetRate(1.0): err=%v got=%v", err, be.Rate())
	}

	// 4. Pause + Seek-while-paused MUST deliver a refreshed frame.
	if err := be.Pause(); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if be.State() != media.StatePaused {
		t.Fatalf("State after Pause = %s, want paused", be.State())
	}
	// Drain any already-queued frame.
	for {
		if d, ok := be.NextFrame(); ok {
			ReleaseDesc(&d)
		} else {
			break
		}
	}
	if err := be.Seek(800 * time.Millisecond); err != nil {
		t.Fatalf("Seek while paused: %v", err)
	}
	seekFrame := waitFrame(5 * time.Second)
	ReleaseDesc(&seekFrame)
	step("seek-while-paused")
	if be.Position() < 400*time.Millisecond {
		t.Fatalf("Position after Seek(800ms) = %v, want >= 400ms", be.Position())
	}

	// 5. Loop=true playback across the end of the clip.
	if err := be.SetLoop(true); err != nil || !be.Loop() {
		t.Fatalf("SetLoop(true): err=%v got=%v", err, be.Loop())
	}
	if err := be.Seek(meta.Duration - 250*time.Millisecond); err != nil {
		t.Fatalf("Seek near end: %v", err)
	}
	if err := be.Play(); err != nil {
		t.Fatalf("Play for loop: %v", err)
	}
	// Let it play past the 250ms remaining; with Loop=true it must NOT end.
	loopDeadline := time.Now().Add(700 * time.Millisecond)
	for time.Now().Before(loopDeadline) {
		if d, ok := be.NextFrame(); ok {
			ReleaseDesc(&d)
		}
		select {
		case <-endedCh:
			t.Fatal("OnEnded fired while Loop=true")
		default:
		}
		time.Sleep(15 * time.Millisecond)
	}

	// 6. Loop=false -> OnEnded + StateEnded.
	if err := be.SetLoop(false); err != nil {
		t.Fatalf("SetLoop(false): %v", err)
	}
	if err := be.Seek(meta.Duration - 250*time.Millisecond); err != nil {
		t.Fatalf("Seek near end (no loop): %v", err)
	}
	if err := be.Play(); err != nil {
		t.Fatalf("Play to end: %v", err)
	}
	endTimeout := time.After(5 * time.Second)
	ended := false
	for !ended {
		if d, ok := be.NextFrame(); ok {
			ReleaseDesc(&d)
		}
		select {
		case <-endedCh:
			ended = true
		case <-endTimeout:
			t.Fatalf("timeout waiting for OnEnded (state=%s pos=%v dur=%v)", be.State(), be.Position(), be.Duration())
		case <-time.After(20 * time.Millisecond):
		}
	}
	if be.State() != media.StateEnded {
		t.Fatalf("State after OnEnded = %s, want ended", be.State())
	}
	step("ended")

	// 7. Close (idempotent) + ErrClosed checks + ZERO leak check!
	if err := be.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	step("closed")
	if err := be.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if !errors.Is(be.Play(), media.ErrClosed) {
		t.Fatalf("Play after Close = %v, want ErrClosed", be.Play())
	}
	if !errors.Is(be.Pause(), media.ErrClosed) {
		t.Fatalf("Pause after Close = %v, want ErrClosed", be.Pause())
	}
	if !errors.Is(be.Seek(0), media.ErrClosed) {
		t.Fatalf("Seek after Close = %v, want ErrClosed", be.Seek(0))
	}

	assertZeroWindowsLeaks(t, baseN, baseS, baseF, baseH)
}

// verifySharedHandlesOpenable opens the shared texture NT handle and shared fence
// NT handle from a brand-new independent D3D11 device (verifying true cross-device
// WDDM NT handle + fence interop just like Etch's D3D12 renderer), waits for the
// GPU fence, and reads back the Red/Green/Blue color bars from the shared surface.
func verifySharedHandlesOpenable(t *testing.T, desc gpu.ExternalTextureDesc) {
	t.Helper()
	dev, ctx, _, err := createD3D11Device(media.HardwareDecodeAuto)
	if err != nil {
		t.Fatalf("consumer createD3D11Device: %v", err)
	}
	defer comRelease(ctx)
	defer comRelease(dev)

	dev5 := comQueryInterface(dev, &iidID3D11Device5)
	if dev5 == 0 {
		t.Fatal("consumer ID3D11Device5 unavailable")
	}
	defer comRelease(dev5)

	// Open shared texture via ID3D11Device1::OpenSharedResource1 (slot 48).
	var openedTex uintptr
	hr := d3d11Device5OpenSharedResource1(dev5, desc.Handle, &iidID3D11Texture2D, &openedTex)
	if hrFailed(hr) || openedTex == 0 {
		t.Fatalf("consumer OpenSharedResource1(%#x) failed: HRESULT %#08x", desc.Handle, uint32(hr))
	}
	defer comRelease(openedTex)

	// Open shared fence via ID3D11Device5::OpenSharedFence (slot 67).
	var openedFence uintptr
	hr = d3d11Device5OpenSharedFence(dev5, desc.SyncFence, &iidID3D11Fence, &openedFence)
	if hrFailed(hr) || openedFence == 0 {
		t.Fatalf("consumer OpenSharedFence(%#x) failed: HRESULT %#08x", desc.SyncFence, uint32(hr))
	}
	defer comRelease(openedFence)

	// Wait briefly for GPU fence to reach desc.SyncValue.
	deadline := time.Now().Add(2 * time.Second)
	for d3d11FenceGetCompletedValue(openedFence) < desc.SyncValue {
		if time.Now().After(deadline) {
			t.Fatalf("shared fence completed=%d < signaled=%d", d3d11FenceGetCompletedValue(openedFence), desc.SyncValue)
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Copy shared texture into a consumer staging texture and verify decoded color bars!
	dxgiFmt := uint32(dxgiFormatB8G8R8A8Unorm)
	if desc.Format == gpu.TexFormatNV12 {
		dxgiFmt = dxgiFormatNV12
	}
	stgDesc := d3d11Texture2DDesc{
		Width:          uint32(desc.Width),
		Height:         uint32(desc.Height),
		MipLevels:      1,
		ArraySize:      1,
		Format:         dxgiFmt,
		SampleDesc:     dxgiSampleDesc{Count: 1, Quality: 0},
		Usage:          d3d11UsageStaging,
		CPUAccessFlags: d3d11CPUAccessRead,
	}
	var stgTex uintptr
	if hr := d3d11CreateTexture2D(dev, &stgDesc, 0, &stgTex); hrFailed(hr) || stgTex == 0 {
		t.Fatalf("consumer CreateTexture2D(staging) failed: HRESULT %#08x", uint32(hr))
	}
	defer comRelease(stgTex)

	d3d11CtxCopyResource(ctx, stgTex, openedTex)
	var mapped d3d11MappedSubresource
	if hr := d3d11CtxMap(ctx, stgTex, 0, d3d11MapRead, 0, &mapped); hrFailed(hr) || mapped.Data == 0 {
		t.Fatalf("consumer Map(staging) failed: HRESULT %#08x", uint32(hr))
	}
	defer d3d11CtxUnmap(ctx, stgTex, 0)

	pitch := int(mapped.RowPitch)
	if desc.Format == gpu.TexFormatNV12 {
		totalBytes := pitch * (desc.Height + desc.Height/2)
		buf := unsafe.Slice((*byte)(nativePtr(mapped.Data)), totalBytes)
		// Sample Y and UV at y=120 for left(Red x=50), mid(Green x=160), right(Blue x=270).
		sampleNV12 := func(x, y int) (yy, cb, cr byte) {
			yy = buf[y*pitch+x]
			uvOff := pitch*desc.Height + (y/2)*pitch + (x &^ 1)
			return yy, buf[uvOff], buf[uvOff+1]
		}
		ry, rcb, rcr := sampleNV12(50, 120)
		gy, gcb, gcr := sampleNV12(160, 120)
		by, bcb, bcr := sampleNV12(270, 120)
		t.Logf("DXGIShared NV12 cross-device readback: red(Y=%d,Cb=%d,Cr=%d) green(Y=%d,Cb=%d,Cr=%d) blue(Y=%d,Cb=%d,Cr=%d)",
			ry, rcb, rcr, gy, gcb, gcr, by, bcb, bcr)
		// BT.709 limited-range expectations:
		// Red: Cr high (>190), Cb low (<115)
		// Green: Y high (>130), Cb low (<100), Cr low (<100)
		// Blue: Cb high (>190), Cr low (<130)
		if rcr < 190 || rcb > 115 {
			t.Fatalf("DXGIShared NV12 left band not red: Y=%d Cb=%d Cr=%d", ry, rcb, rcr)
		}
		if gy < 120 || gcb > 105 || gcr > 105 {
			t.Fatalf("DXGIShared NV12 mid band not green: Y=%d Cb=%d Cr=%d", gy, gcb, gcr)
		}
		if bcb < 190 || bcr > 130 {
			t.Fatalf("DXGIShared NV12 right band not blue: Y=%d Cb=%d Cr=%d", by, bcb, bcr)
		}
	} else {
		buf := unsafe.Slice((*byte)(nativePtr(mapped.Data)), pitch*desc.Height)
		px := func(x, y int) (r, g, b byte) {
			o := y*pitch + x*4
			return buf[o+2], buf[o+1], buf[o+0]
		}
		rr, rg, rb := px(50, 120)
		gr, gg, gb := px(160, 120)
		br, bg, bb := px(270, 120)
		t.Logf("DXGIShared BGRA cross-device readback: red(%d,%d,%d) green(%d,%d,%d) blue(%d,%d,%d)",
			rr, rg, rb, gr, gg, gb, br, bg, bb)
		if rr < 180 || rg > 60 || rb > 60 || gg < 180 || gr > 60 || gb > 60 || bb < 180 || br > 60 || bg > 60 {
			t.Fatalf("DXGIShared BGRA color bars mismatch")
		}
	}
}

var iidID3D11Texture2D = parseGUID("6f15aaf2-d208-4e89-9ab4-489535d34f9c")

func TestWindowsLiveSoftwareFallbackAndPixels(t *testing.T) {
	mp4 := generateTestColorBarsMP4(t)
	baseN := activeMFNotifyCount()
	baseS := winLiveTexSlots.Load()
	baseF := winLiveSharedFences.Load()
	baseH := winLiveNTHandles.Load()

	frameCh := make(chan struct{}, 8)
	errCh := make(chan error, 4)

	be, err := New(media.Options{
		AutoPlay:       false,
		Muted:          true,
		HardwareDecode: media.HardwareDecodeDisabled,
	}, media.Callbacks{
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
		t.Fatalf("New(HardwareDecodeDisabled): %v", err)
	}
	defer func() { _ = be.Close() }()

	if err := be.Open(media.FromFile(mp4)); err != nil {
		t.Fatalf("Open: %v", err)
	}

	var desc gpu.ExternalTextureDesc
	deadline := time.Now().Add(10 * time.Second)
	for {
		if d, ok := be.NextFrame(); ok {
			desc = d
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for software fallback frame (state=%s)", be.State())
		}
		select {
		case <-frameCh:
		case e := <-errCh:
			t.Fatalf("OnError: %v", e)
		case <-time.After(30 * time.Millisecond):
		}
	}
	defer ReleaseDesc(&desc)

	if desc.Kind != gpu.ExternalHandleSoftwareBuffer {
		t.Fatalf("Kind = %s, want software_buffer", desc.Kind)
	}
	if desc.Format != gpu.TexFormatBGRA8Premul || desc.Width != 320 || desc.Height != 240 {
		t.Fatalf("unexpected desc: fmt=%s %dx%d", desc.Format, desc.Width, desc.Height)
	}
	if len(desc.CPUPixels) < desc.CPUStride*desc.Height {
		t.Fatalf("CPUPixels too small: %d", len(desc.CPUPixels))
	}

	// Sample BGRA pixels in the 3 vertical color bands:
	// x=50 (Red), x=160 (Green), x=270 (Blue) at y=120.
	pxAt := func(x, y int) (r, g, b, a byte) {
		o := y*desc.CPUStride + x*4
		return desc.CPUPixels[o+2], desc.CPUPixels[o+1], desc.CPUPixels[o+0], desc.CPUPixels[o+3]
	}
	rr, rg, rb, ra := pxAt(50, 120)
	gr, gg, gb, ga := pxAt(160, 120)
	br, bg, bb, ba := pxAt(270, 120)
	t.Logf("Color bar pixels: left=(%d,%d,%d,%d) mid=(%d,%d,%d,%d) right=(%d,%d,%d,%d)",
		rr, rg, rb, ra, gr, gg, gb, ga, br, bg, bb, ba)

	if rr < 180 || rg > 60 || rb > 60 {
		t.Fatalf("left band not red: RGBA=(%d,%d,%d,%d)", rr, rg, rb, ra)
	}
	if gg < 180 || gr > 60 || gb > 60 {
		t.Fatalf("middle band not green: RGBA=(%d,%d,%d,%d)", gr, gg, gb, ga)
	}
	if bb < 180 || br > 60 || bg > 60 {
		t.Fatalf("right band not blue: RGBA=(%d,%d,%d,%d)", br, bg, bb, ba)
	}

	ReleaseDesc(&desc)
	_ = be.Close()
	assertZeroWindowsLeaks(t, baseN, baseS, baseF, baseH)
}

func TestWindowsEdgeCases(t *testing.T) {
	baseN := activeMFNotifyCount()
	baseS := winLiveTexSlots.Load()
	baseF := winLiveSharedFences.Load()
	baseH := winLiveNTHandles.Load()

	// 1. Missing file returns error immediately.
	t.Run("missing-file", func(t *testing.T) {
		be, err := New(media.DefaultOptions(), media.Callbacks{})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = be.Close() }()
		if err := be.Open(media.FromFile(filepath.Join(t.TempDir(), "does-not-exist.mp4"))); err == nil {
			t.Fatal("expected error opening missing file")
		}
		if be.State() != media.StateError {
			t.Fatalf("State = %s, want error", be.State())
		}
	})

	// 2. Corrupt file triggers OnError & StateError.
	t.Run("corrupt-file", func(t *testing.T) {
		corrupt := filepath.Join(t.TempDir(), "corrupt.mp4")
		if err := os.WriteFile(corrupt, []byte("not a valid mp4 file at all"), 0o600); err != nil {
			t.Fatal(err)
		}
		errCh := make(chan error, 4)
		be, err := New(media.DefaultOptions(), media.Callbacks{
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
		defer func() { _ = be.Close() }()
		_ = be.Open(media.FromFile(corrupt))
		select {
		case e := <-errCh:
			t.Logf("Corrupt file produced expected error: %v", e)
		case <-time.After(10 * time.Second):
			t.Fatalf("timeout waiting for OnError on corrupt file (state=%s)", be.State())
		}
		if be.State() != media.StateError {
			t.Fatalf("State = %s, want error", be.State())
		}
	})

	// 3. Audio-only file opens cleanly with HasVideo=false, HasAudio=true.
	t.Run("audio-only", func(t *testing.T) {
		m4a := generateTestAudioOnlyMP4(t)
		readyCh := make(chan media.Metadata, 4)
		errCh := make(chan error, 4)
		be, err := New(media.Options{Muted: true}, media.Callbacks{
			OnReady: func(m media.Metadata) {
				select {
				case readyCh <- m:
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
		defer func() { _ = be.Close() }()
		if err := be.Open(media.FromFile(m4a)); err != nil {
			t.Fatalf("Open audio-only: %v", err)
		}
		select {
		case m := <-readyCh:
			t.Logf("Audio-only metadata: %+v", m)
			if m.HasVideo || !m.HasAudio {
				t.Fatalf("expected HasVideo=false HasAudio=true, got %+v", m)
			}
		case e := <-errCh:
			t.Fatalf("unexpected error on audio-only: %v", e)
		case <-time.After(10 * time.Second):
			t.Fatalf("timeout waiting for audio-only OnReady (state=%s)", be.State())
		}
		if err := be.Play(); err != nil {
			t.Fatalf("Play audio-only: %v", err)
		}
		time.Sleep(150 * time.Millisecond)
		if err := be.Pause(); err != nil {
			t.Fatalf("Pause audio-only: %v", err)
		}
	})

	// 4. Rapid Open/Close churn with zero leaks or deadlocks.
	t.Run("rapid-open-close-churn", func(t *testing.T) {
		mp4 := generateTestColorBarsMP4(t)
		var wg sync.WaitGroup
		var closedFromCB atomic.Int32
		for i := range 5 {
			be, err := New(media.Options{AutoPlay: i%2 == 0, Muted: true}, media.Callbacks{
				OnFrame: func() {
					closedFromCB.Add(1)
				},
			})
			if err != nil {
				t.Fatalf("iter %d New: %v", i, err)
			}
			if err := be.Open(media.FromFile(mp4)); err != nil {
				_ = be.Close()
				t.Fatalf("iter %d Open: %v", i, err)
			}
			time.Sleep(40 * time.Millisecond)
			if d, ok := be.NextFrame(); ok {
				ReleaseDesc(&d)
			}
			wg.Add(1)
			go func(b Backend) {
				defer wg.Done()
				_ = b.Close()
			}(be)
		}
		wg.Wait()
	})

	// 5. Re-opening a missing file while another video is playing must stop prior playback and stay in StateError.
	t.Run("reopen-missing-stops-prior", func(t *testing.T) {
		mp4 := generateTestColorBarsMP4(t)
		frameCh := make(chan struct{}, 16)
		be, err := New(media.Options{AutoPlay: true, Loop: true, Muted: true}, media.Callbacks{
			OnFrame: func() {
				select {
				case frameCh <- struct{}{}:
				default:
				}
			},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = be.Close() }()
		if err := be.Open(media.FromFile(mp4)); err != nil {
			t.Fatalf("Open valid mp4: %v", err)
		}
		// Wait for at least one active frame from the first file.
		deadline := time.Now().Add(5 * time.Second)
		gotFirst := false
		for !gotFirst {
			if d, ok := be.NextFrame(); ok {
				ReleaseDesc(&d)
				gotFirst = true
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("timeout waiting for initial frame before reopen (state=%s)", be.State())
			}
			select {
			case <-frameCh:
			case <-time.After(20 * time.Millisecond):
			}
		}

		// Reopen a missing path -> must fail, stop prior playback, and remain in StateError.
		if err := be.Open(media.FromFile(filepath.Join(t.TempDir(), "missing-reopen.mp4"))); err == nil {
			t.Fatal("expected error reopening missing file")
		}
		if be.State() != media.StateError {
			t.Fatalf("State immediately after failed reopen = %s, want error", be.State())
		}
		time.Sleep(250 * time.Millisecond)
		if be.State() != media.StateError {
			t.Fatalf("State 250ms after failed reopen = %s, want error (stale events overwrote error!)", be.State())
		}
		if d, ok := be.NextFrame(); ok {
			ReleaseDesc(&d)
			t.Fatal("received stale video frame after failed reopen")
		}
	})

	// 6. Holding all 3 zero-copy ring slots in flight must drop under backpressure WITHOUT downgrading to CPU staging.
	t.Run("ring-backpressure-stays-zero-copy", func(t *testing.T) {
		if !Probe().ZeroCopy {
			t.Skip("zero-copy unavailable on host")
		}
		mp4 := generateTestColorBarsMP4(t)
		frameCh := make(chan struct{}, 32)
		be, err := New(media.Options{AutoPlay: true, Loop: true, Muted: true, HardwareDecode: media.HardwareDecodeAuto}, media.Callbacks{
			OnFrame: func() {
				select {
				case frameCh <- struct{}{}:
				default:
				}
			},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = be.Close() }()
		if err := be.Open(media.FromFile(mp4)); err != nil {
			t.Fatalf("Open: %v", err)
		}

		var held []gpu.ExternalTextureDesc
		defer func() {
			for i := range held {
				ReleaseDesc(&held[i])
			}
		}()

		deadline := time.Now().Add(5 * time.Second)
		for len(held) < winRingSlots {
			if d, ok := be.NextFrame(); ok {
				if d.Kind != gpu.ExternalHandleDXGIShared {
					ReleaseDesc(&d)
					t.Fatalf("slot %d frame kind = %s, want dxgi_shared", len(held), d.Kind)
				}
				held = append(held, d)
				continue
			}
			if time.Now().After(deadline) {
				t.Fatalf("timeout collecting %d held frames (got %d)", winRingSlots, len(held))
			}
			select {
			case <-frameCh:
			case <-time.After(15 * time.Millisecond):
			}
		}

		// Let playback tick while all 3 slots are held -> must drop frames, NOT fall back to software_buffer.
		time.Sleep(250 * time.Millisecond)
		if d, ok := be.NextFrame(); ok {
			kind := d.Kind
			ReleaseDesc(&d)
			t.Fatalf("unexpected frame delivered while all %d slots held (kind=%s)", winRingSlots, kind)
		}
		st := be.Stats()
		t.Logf("Backpressure stats while 3 slots held: %+v", st)
		if !st.ZeroCopy || st.HandleKind != gpu.ExternalHandleDXGIShared.String() {
			t.Fatalf("ring backpressure downgraded zero-copy: %+v", st)
		}
		if st.FramesDropped == 0 {
			t.Fatalf("expected FramesDropped > 0 under backpressure, got %+v", st)
		}

		// Release all held slots -> zero-copy DXGIShared frames must resume cleanly.
		for i := range held {
			ReleaseDesc(&held[i])
		}
		held = nil

		resumeDeadline := time.Now().Add(3 * time.Second)
		for {
			if d, ok := be.NextFrame(); ok {
				kind := d.Kind
				ReleaseDesc(&d)
				if kind != gpu.ExternalHandleDXGIShared {
					t.Fatalf("resumed frame kind = %s, want dxgi_shared", kind)
				}
				break
			}
			if time.Now().After(resumeDeadline) {
				t.Fatalf("timeout waiting for resumed zero-copy frame (stats=%+v)", be.Stats())
			}
			select {
			case <-frameCh:
			case <-time.After(15 * time.Millisecond):
			}
		}
	})

	assertZeroWindowsLeaks(t, baseN, baseS, baseF, baseH)
}
