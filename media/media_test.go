package media_test

import (
	"errors"
	"math"
	"strings"
	"testing"

	"ekesti.dev/etch-video/media"
)

func TestStateStringsAndReadiness(t *testing.T) {
	t.Parallel()

	cases := []struct {
		st    media.State
		name  string
		ready bool
	}{
		{media.StateIdle, "idle", false},
		{media.StateLoading, "loading", false},
		{media.StateReady, "ready", true},
		{media.StatePlaying, "playing", true},
		{media.StatePaused, "paused", true},
		{media.StateEnded, "ended", true},
		{media.StateError, "error", false},
	}
	for _, tc := range cases {
		if got := tc.st.String(); got != tc.name {
			t.Errorf("State(%d).String() = %q, want %q", tc.st, got, tc.name)
		}
		if got := tc.st.IsReady(); got != tc.ready {
			t.Errorf("State(%s).IsReady() = %v, want %v", tc.st, got, tc.ready)
		}
	}
}

func TestMetadataDisplaySize(t *testing.T) {
	t.Parallel()

	m := media.Metadata{Width: 1920, Height: 1080}
	for _, tc := range []struct {
		rot  int
		w, h int
	}{
		{0, 1920, 1080},
		{90, 1080, 1920},
		{180, 1920, 1080},
		{270, 1080, 1920},
		{-90, 1080, 1920},
		{360, 1920, 1080},
	} {
		m.Rotation = tc.rot
		gotW, gotH := m.DisplaySize()
		if gotW != tc.w || gotH != tc.h {
			t.Errorf("Rotation=%d DisplaySize() = (%d,%d), want (%d,%d)", tc.rot, gotW, gotH, tc.w, tc.h)
		}
	}
}

func TestOptionsNormalizeAndClamps(t *testing.T) {
	t.Parallel()

	norm := (media.Options{}).Normalize()
	if norm.Volume != 1.0 || norm.Rate != 1.0 || norm.HardwareDecode != media.HardwareDecodeAuto {
		t.Fatalf("zero Options.Normalize() = %+v, want Volume=1 Rate=1 HW=Auto", norm)
	}
	if v := media.ClampVolume(-0.5); v != 0 {
		t.Errorf("ClampVolume(-0.5) = %v, want 0", v)
	}
	if v := media.ClampVolume(2.5); v != 1 {
		t.Errorf("ClampVolume(2.5) = %v, want 1", v)
	}
	if v := media.ClampVolume(math.NaN()); v != 0 {
		t.Errorf("ClampVolume(NaN) = %v, want 0", v)
	}
	if r := media.ClampRate(0); r != 1.0 {
		t.Errorf("ClampRate(0) = %v, want 1.0", r)
	}
	if r := media.ClampRate(100); r != media.MaxRate {
		t.Errorf("ClampRate(100) = %v, want %v", r, media.MaxRate)
	}
	if r := media.ClampRate(0.01); r != media.MinRate {
		t.Errorf("ClampRate(0.01) = %v, want %v", r, media.MinRate)
	}
}

func TestSourceParseAndResolve(t *testing.T) {
	t.Parallel()

	if !media.ParseSource("").IsZero() {
		t.Fatal("empty ParseSource must be zero")
	}
	if err := (media.Source{}).Validate(); !errors.Is(err, media.ErrInvalidSource) {
		t.Fatalf("empty Source.Validate() = %v, want ErrInvalidSource", err)
	}

	uSrc := media.ParseSource("https://example.com/movie.mp4")
	if !uSrc.IsURL() || uSrc.IsFile() {
		t.Fatalf("URL source misclassified: %+v", uSrc)
	}
	uri, err := uSrc.ResolvedURI()
	if err != nil || uri != "https://example.com/movie.mp4" {
		t.Fatalf("URL ResolvedURI() = %q, %v", uri, err)
	}

	fSrc := media.ParseSource("clip with space.mp4")
	if !fSrc.IsFile() || fSrc.IsURL() {
		t.Fatalf("file source misclassified: %+v", fSrc)
	}
	fileURI, err := fSrc.ResolvedURI()
	if err != nil || !strings.HasPrefix(fileURI, "file:///") || !strings.Contains(fileURI, "clip%20with%20space.mp4") {
		t.Fatalf("file ResolvedURI() = %q, %v", fileURI, err)
	}

	winSrc := media.ParseSource(`C:\videos\demo.mp4`)
	if winSrc.IsURL() || !winSrc.IsFile() {
		t.Fatalf("Windows path misclassified as URL: %+v", winSrc)
	}

	if !media.IsVideoPath("movie.MP4") || !media.IsVideoPath("/tmp/a.mkv") || media.IsVideoPath("https://a.b/c.mp4") || media.IsVideoPath("notes.txt") {
		t.Fatal("IsVideoPath mismatch")
	}
}

func TestCallbacksNilSafe(t *testing.T) {
	t.Parallel()

	var cb media.Callbacks
	cb.EmitReady(media.Metadata{})
	cb.EmitState(media.StateReady)
	cb.EmitEnded()
	cb.EmitError(media.ErrDecode)
	cb.EmitFrame()
}
