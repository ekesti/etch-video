## ekesti.dev/etch-video

A pure-Go (`CGO_ENABLED=0`), strictly layered, zero-copy hardware video playback library for [Etch](https://ekesti.dev/etch).

### Features

- **Zero CGo across every desktop target** (`darwin/arm64`, `darwin/amd64`, `windows/amd64`, `windows/arm64`, `linux/amd64`, `linux/arm64`).
- **Native OS hardware video decoders with zero-copy GPU presentation:**
  - **macOS (`AVFoundation` + VideoToolbox)** — Decodes directly into `IOSurface`-backed NV12 buffers presented via Etch Metal external textures with display rotation and colorimetry metadata.
  - **Windows (`Media Foundation` + D3D11/DXGI)** — Blits decoded frames via a 3-slot shared NT-handle texture ring and `ID3D11Fence`/`ID3D12Fence` synchronization directly into Etch D3D12 with clean CPU fallback when DXGI sharing is unavailable.
  - **Linux (`GStreamer 1.0` + DMA-BUF)** — Dynamically loads GStreamer at runtime with a 3-tier pipeline: zero-copy multi-plane NV12/I420 DMA-BUF, single-plane RGBA/BGRA DMA-BUF, and GPU color-space-converted planar CPU fallback.
- **Zero parent rebuilds during playback** — `view.Video` updates `ui.Texture` inside an isolated leaf `ui.Scope` with strict, idempotent `OnRelease` frame lifecycle management.
- **Headless-first composable transport bar** — `view.Controls` exposes every piece of playback state and action through `ControlsParts` for full custom rendering or per-slot overrides, plus built-in drag scrubbing, keyboard shortcuts (`Space`, `Left`/`Right`, `M`, `Up`/`Down`), and accessibility roles.
- **Deterministic headless testing** — `engine.MockBackend` synthesizes NV12, I420, RGBA8, and BGRA8 frames with exact `OnRelease` leak accounting for `ui/uitest`.

### Packages

- `media` — Platform-agnostic sources (`FromFile`, `FromURL`, `ParseSource`), playback state, stream metadata, display rotation helpers, options, telemetry stats, callbacks, and error types (Go stdlib only).
- `engine` — Platform runtime discovery (`Probe`), `Backend` contract, OS hardware decoders, GPU color-space helpers, and deterministic `MockBackend` (UI-agnostic; zero `etch/ui` imports).
- `view` — Ergonomic `Player` controller (`io.Closer` for `ui.Use`), narrow-scope `Video` component (`FitContain`/`FitCover`/`FitFill`, display rotation, `Loading`/`Error`/`Fallback` slots), and headless-first `Controls` transport bar.

### Install

```bash
go get ekesti.dev/etch-video
```

### Quick Start

```go
player, err := view.Open("/path/to/movie.mp4", media.Options{
	AutoPlay: true,
	Loop:     true,
})
if err != nil {
	log.Fatal(err)
}
defer player.Close()
```

Mount inside any Etch UI tree:

```go
ui.Col(c).Fill().Gap(8).Body(func() {
	view.Video(c, player, view.VideoOpts{
		Fit:    view.FitContain,
		Radius: 8,
		Alt:    "Movie Preview",
	}).Size(ui.Fill, ui.Flex(1))
	view.Controls(c, player)
})
```

### Verification

```bash
CGO_ENABLED=0 go build ./...
CGO_ENABLED=0 go vet ./...
CGO_ENABLED=0 go test -count=1 ./...
CGO_ENABLED=1 go test -race -count=1 ./...
```

### Examples

- `go run ./examples/player /path/to/video.mp4`
