package engine_test

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"ekesti.dev/etch/gfx/gpu"

	"ekesti.dev/etch-video/engine"
	"ekesti.dev/etch-video/media"
)

func TestMockBackendLifecycleAndFormats(t *testing.T) {
	t.Parallel()

	for _, format := range []gpu.TextureFormat{
		gpu.TexFormatNV12,
		gpu.TexFormatI420,
		gpu.TexFormatRGBA8Premul,
		gpu.TexFormatBGRA8Premul,
	} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			var readyCalled, frameCalled, endedCalled atomic.Int32
			m := engine.NewMock(engine.MockConfig{
				Width:     64,
				Height:    36,
				Duration:  2 * time.Second,
				FrameRate: 30,
				Format:    format,
			}, media.Options{AutoPlay: false}, media.Callbacks{
				OnReady: func(media.Metadata) { readyCalled.Add(1) },
				OnFrame: func() { frameCalled.Add(1) },
				OnEnded: func() { endedCalled.Add(1) },
			})
			defer m.Close()

			if err := m.Open(media.FromFile("/tmp/demo.mp4")); err != nil {
				t.Fatalf("Open: %v", err)
			}
			if readyCalled.Load() != 1 {
				t.Fatalf("OnReady count = %d, want 1", readyCalled.Load())
			}
			if frameCalled.Load() != 1 {
				t.Fatalf("initial OnFrame count = %d, want 1", frameCalled.Load())
			}

			desc, ok := m.NextFrame()
			if !ok {
				t.Fatal("NextFrame returned false after Open")
			}
			if desc.Format != format || desc.Width != 64 || desc.Height != 36 {
				t.Fatalf("unexpected desc: %+v", desc)
			}
			if desc.OnRelease == nil {
				t.Fatal("desc.OnRelease must be non-nil")
			}
			// Idempotent double release must only count once in ReleasedFrames.
			desc.OnRelease()
			desc.OnRelease()
			if m.ReleasedFrames() != 1 || m.InFlightFrames() != 0 {
				t.Fatalf("release accounting broken: alloc=%d rel=%d inFlight=%d", m.AllocatedFrames(), m.ReleasedFrames(), m.InFlightFrames())
			}

			// Seek while paused refreshes frame.
			if err := m.Seek(time.Second); err != nil {
				t.Fatalf("Seek while paused: %v", err)
			}
			if m.Position() != time.Second {
				t.Fatalf("Position = %v, want 1s", m.Position())
			}
			desc2, ok := m.NextFrame()
			if !ok {
				t.Fatal("expected refreshed frame after Seek while paused")
			}
			desc2.OnRelease()

			// Play to end without loop.
			if err := m.Play(); err != nil {
				t.Fatalf("Play: %v", err)
			}
			m.Advance(1500 * time.Millisecond)
			if m.State() != media.StateEnded {
				t.Fatalf("State = %v, want ended", m.State())
			}
			if endedCalled.Load() != 1 {
				t.Fatalf("OnEnded count = %d, want 1", endedCalled.Load())
			}
			if d, ok := m.NextFrame(); ok {
				d.OnRelease()
			}

			// Loop playback wraps around cleanly.
			if err := m.SetLoop(true); err != nil {
				t.Fatalf("SetLoop: %v", err)
			}
			if err := m.Play(); err != nil {
				t.Fatalf("Play after ended: %v", err)
			}
			m.Advance(2500 * time.Millisecond)
			if m.State() != media.StatePlaying || m.Position() != 500*time.Millisecond {
				t.Fatalf("loop wrap got state=%v pos=%v, want playing @ 500ms", m.State(), m.Position())
			}

			// Close must release any unconsumed pending frame.
			if err := m.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if m.InFlightFrames() != 0 {
				t.Fatalf("InFlightFrames after Close = %d, want 0", m.InFlightFrames())
			}
			if err := m.Play(); !errors.Is(err, media.ErrClosed) {
				t.Fatalf("Play after Close = %v, want ErrClosed", err)
			}
		})
	}
}

func TestMockBackendDroppedFramesAndErrorInjection(t *testing.T) {
	t.Parallel()

	boom := errors.New("corrupt container")
	var gotErr atomic.Value
	m := engine.NewMock(engine.MockConfig{
		FailOnSource: map[string]error{"bad.mp4": boom},
	}, media.DefaultOptions(), media.Callbacks{
		OnError: func(err error) { gotErr.Store(err) },
	})
	defer m.Close()

	if err := m.Open(media.FromFile("bad.mp4")); !errors.Is(err, boom) {
		t.Fatalf("Open bad.mp4 = %v, want %v", err, boom)
	}
	if m.State() != media.StateError {
		t.Fatalf("State = %v, want error", m.State())
	}
	if v, _ := gotErr.Load().(error); !errors.Is(v, boom) {
		t.Fatalf("OnError got %v, want %v", v, boom)
	}

	// Open valid file and overwrite pending frames to verify drop release accounting.
	if err := m.Open(media.FromFile("good.mp4")); err != nil {
		t.Fatalf("Open good.mp4: %v", err)
	}
	m.PushFrame()
	m.PushFrame()
	if st := m.Stats(); st.FramesDropped != 2 {
		t.Fatalf("FramesDropped = %d, want 2", st.FramesDropped)
	}
	if desc, ok := m.NextFrame(); ok {
		desc.OnRelease()
	}
	if m.InFlightFrames() != 0 {
		t.Fatalf("InFlightFrames = %d, want 0", m.InFlightFrames())
	}
}

func TestColorSpaceAndRangeRoundTrip(t *testing.T) {
	t.Parallel()

	for _, cs := range []media.ColorSpace{media.ColorSpaceBT709, media.ColorSpaceBT601, media.ColorSpaceBT2020} {
		if got := engine.FromGPUColorSpace(engine.ToGPUColorSpace(cs)); got != cs {
			t.Errorf("ColorSpace round-trip %v -> %v", cs, got)
		}
	}
	for _, r := range []media.ColorRange{media.ColorRangeLimited, media.ColorRangeFull} {
		if got := engine.FromGPUColorRange(engine.ToGPUColorRange(r)); got != r {
			t.Errorf("ColorRange round-trip %v -> %v", r, got)
		}
	}
}

func TestOnceReleaseIdempotent(t *testing.T) {
	t.Parallel()

	if engine.OnceRelease(nil) != nil {
		t.Fatal("OnceRelease(nil) must return nil")
	}
	var count atomic.Int32
	fn := engine.OnceRelease(func() { count.Add(1) })
	fn()
	fn()
	fn()
	if count.Load() != 1 {
		t.Fatalf("OnceRelease executed %d times, want 1", count.Load())
	}
}
