//go:build linux && !android && (amd64 || arm64)

package engine

import (
	"fmt"
	"strings"

	"ekesti.dev/etch/gfx/gpu"
	"ekesti.dev/etch/native/linux"

	"ekesti.dev/etch-video/media"
)

func init() {
	registerPlatform(probeLinux, newLinuxBackend)
}

func probeLinux() ProbeResult {
	lib, err := loadGStreamer()
	if err != nil {
		return ProbeResult{
			Available:  false,
			Backend:    "gstreamer",
			HandleKind: gpu.ExternalHandleNone,
			Details:    fmt.Sprintf("GStreamer 1.0 unavailable (%v); install gstreamer1.0-plugins-base and gstreamer1.0-plugins-good", err),
		}
	}

	hasPlaybin3 := lib.hasElementFactory("playbin3")
	hasPlaybin := lib.hasElementFactory("playbin")
	hasAppsink := lib.hasElementFactory("appsink")
	if (!hasPlaybin3 && !hasPlaybin) || !hasAppsink {
		return ProbeResult{
			Available:  false,
			Backend:    "gstreamer",
			HandleKind: gpu.ExternalHandleNone,
			Details:    fmt.Sprintf("GStreamer %s loaded but required plugins missing (playbin3=%v playbin=%v appsink=%v); install gstreamer1.0-plugins-base", lib.version, hasPlaybin3, hasPlaybin, hasAppsink),
		}
	}

	dmaBuf := linux.SupportsDMABuf()
	hwDecoders := lib.detectHardwareDecoders()

	handleKind := gpu.ExternalHandleSoftwareBuffer
	if dmaBuf {
		handleKind = gpu.ExternalHandleDMABuf
	}

	playbinName := "playbin3"
	if !hasPlaybin3 {
		playbinName = "playbin"
	}

	var parts []string
	parts = append(parts, fmt.Sprintf("GStreamer %s (%s + appsink)", lib.version, playbinName))
	if dmaBuf {
		parts = append(parts, "DMA-BUF zero-copy enabled")
	} else {
		parts = append(parts, "GPU-CSC CPU-plane fallback (DMA-BUF unavailable)")
	}
	if len(hwDecoders) > 0 {
		parts = append(parts, "hw-decoders="+strings.Join(hwDecoders, ","))
	} else {
		parts = append(parts, "hw-decoders=none (software decode)")
	}

	return ProbeResult{
		Available:      true,
		Backend:        "gstreamer",
		ZeroCopy:       dmaBuf,
		HandleKind:     handleKind,
		PixelFormats:   []gpu.TextureFormat{gpu.TexFormatNV12, gpu.TexFormatI420, gpu.TexFormatBGRA8Premul, gpu.TexFormatRGBA8Premul},
		HardwareDecode: len(hwDecoders) > 0,
		Details:        strings.Join(parts, "; "),
	}
}

func newLinuxBackend(opts media.Options, cb media.Callbacks) (Backend, error) {
	lib, err := loadGStreamer()
	if err != nil {
		return nil, &media.Error{Op: "new", Err: fmt.Errorf("%w: %v", media.ErrRuntimeMissing, err)}
	}
	if !lib.hasElementFactory("playbin3") && !lib.hasElementFactory("playbin") {
		return nil, &media.Error{Op: "new", Err: fmt.Errorf("%w: GStreamer playbin3/playbin plugin missing", media.ErrRuntimeMissing)}
	}
	if !lib.hasElementFactory("appsink") {
		return nil, &media.Error{Op: "new", Err: fmt.Errorf("%w: GStreamer appsink plugin missing", media.ErrRuntimeMissing)}
	}
	if opts.HardwareDecode == media.HardwareDecodeRequired && len(lib.detectHardwareDecoders()) == 0 {
		return nil, &media.Error{Op: "new", Err: fmt.Errorf("%w: hardware video decode required but no GStreamer HW decoder plugins (va/vaapi/nvcodec/v4l2codecs) are installed", media.ErrUnsupported)}
	}
	return newGSTBackend(lib, opts, cb), nil
}
