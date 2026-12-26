// Package etchvideo is the root module documentation package for
// ekesti.dev/etch-video, a strictly layered, pure-Go (CGO_ENABLED=0),
// zero-copy hardware video playback library for Etch.
//
// Packages:
//   - media: platform-agnostic video sources, playback state, metadata,
//     options, telemetry stats, callbacks, and error types (Go stdlib only).
//   - engine: OS-specific hardware video decoders (AVFoundation on macOS,
//     Media Foundation + D3D11/DXGI on Windows, GStreamer + DMA-BUF on Linux)
//     exporting gpu.ExternalTextureDesc frames, plus a deterministic
//     MockBackend for headless testing.
//   - view: Etch UI Player controller, narrow-scope zero-rebuild Video
//     component, and headless-first composable Controls transport bar.
package etchvideo
