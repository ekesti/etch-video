//go:build linux && !android && (amd64 || arm64)

package engine

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"ekesti.dev/etch/gfx/gpu"

	"ekesti.dev/etch-video/media"
)

func countOpenFDs(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatalf("read /proc/self/fd: %v", err)
	}
	return len(entries)
}

func TestLinuxStructLayouts(t *testing.T) {
	if got := unsafe.Offsetof(gstMessageHeader{}.msgType); got != 64 {
		t.Fatalf("GstMessage.type offset = %d, want 64", got)
	}
	if got := unsafe.Offsetof(gstMessageHeader{}.src); got != 80 {
		t.Fatalf("GstMessage.src offset = %d, want 80", got)
	}
	if got := unsafe.Offsetof(gstBufferHeader{}.pts); got != 72 {
		t.Fatalf("GstBuffer.pts offset = %d, want 72", got)
	}
	if got := unsafe.Sizeof(gstMapInfo{}); got != 104 {
		t.Fatalf("sizeof(GstMapInfo) = %d, want 104", got)
	}
	if got := unsafe.Sizeof(gstVideoMeta{}); got != 144 {
		t.Fatalf("sizeof(GstVideoMeta) = %d, want 144", got)
	}
	if got := unsafe.Offsetof(gstVideoMeta{}.offset); got != 48 {
		t.Fatalf("GstVideoMeta.offset offset = %d, want 48", got)
	}
	if got := unsafe.Offsetof(gstVideoMeta{}.stride); got != 80 {
		t.Fatalf("GstVideoMeta.stride offset = %d, want 80", got)
	}
	if got := unsafe.Sizeof(gstVideoColorimetry{}); got != 16 {
		t.Fatalf("sizeof(GstVideoColorimetry) = %d, want 16", got)
	}
	if got := unsafe.Sizeof(gstVideoInfo{}); got != 152 {
		t.Fatalf("sizeof(GstVideoInfo) = %d, want 152", got)
	}
	if got := unsafe.Offsetof(gstVideoInfo{}.colorimetry); got != 40 {
		t.Fatalf("GstVideoInfo.colorimetry offset = %d, want 40", got)
	}
	if got := unsafe.Offsetof(gstVideoInfo{}.offset); got != 72 {
		t.Fatalf("GstVideoInfo.offset offset = %d, want 72", got)
	}
	if got := unsafe.Offsetof(gstVideoInfo{}.stride); got != 104 {
		t.Fatalf("GstVideoInfo.stride offset = %d, want 104", got)
	}
	if got := unsafe.Sizeof(gstVideoInfoDmaDrm{}); got != 248 {
		t.Fatalf("sizeof(GstVideoInfoDmaDrm) = %d, want 248", got)
	}
	if got := unsafe.Offsetof(gstVideoInfoDmaDrm{}.drmFourCC); got != 152 {
		t.Fatalf("GstVideoInfoDmaDrm.drm_fourcc offset = %d, want 152", got)
	}
	if got := unsafe.Offsetof(gstVideoInfoDmaDrm{}.drmModifier); got != 160 {
		t.Fatalf("GstVideoInfoDmaDrm.drm_modifier offset = %d, want 160", got)
	}
	if got := unsafe.Sizeof(gstVideoFrame{}); got != 664 {
		t.Fatalf("sizeof(GstVideoFrame) = %d, want 664", got)
	}
	if got := unsafe.Offsetof(gstVideoFrame{}.data); got != 184 {
		t.Fatalf("GstVideoFrame.data offset = %d, want 184", got)
	}
	if got := unsafe.Offsetof(gstVideoFrame{}.maps); got != 216 {
		t.Fatalf("GstVideoFrame.map offset = %d, want 216", got)
	}
	if got := unsafe.Sizeof(gstAppSinkCallbacks{}); got != 56 {
		t.Fatalf("sizeof(GstAppSinkCallbacks) = %d, want 56", got)
	}
}

func TestLinuxCapsAndParsers(t *testing.T) {
	dmaCaps := buildAppSinkCaps(true)
	cpuCaps := buildAppSinkCaps(false)
	if dmaCaps == cpuCaps {
		t.Fatalf("expected DMA-BUF caps to include memory:DMABuf tiers")
	}

	// Parse DRM format strings with explicit linear, tiled, and invalid modifiers.
	if fcc, mod, hasMod, ok := parseDRMFormatString("NV12:0x0300000000606010"); !ok || fcc != drmFourCCNV12 || !hasMod || mod != 0x0300000000606010 {
		t.Fatalf("parseDRMFormatString tiled NV12 got (%#x, %#x, %v, %v)", fcc, mod, hasMod, ok)
	}
	if fcc, mod, hasMod, ok := parseDRMFormatString("NV12:0x0"); !ok || fcc != drmFourCCNV12 || !hasMod || mod != 0 {
		t.Fatalf("parseDRMFormatString linear NV12 got (%#x, %#x, %v, %v)", fcc, mod, hasMod, ok)
	}
	if fcc, _, hasMod, ok := parseDRMFormatString("AR24:0x00ffffffffffffff"); !ok || fcc != drmFourCCARGB8888 || hasMod {
		t.Fatalf("parseDRMFormatString invalid mod AR24 got (%#x, hasMod=%v, ok=%v)", fcc, hasMod, ok)
	}

	// Parse image-orientation tags.
	cases := map[string]int{
		"rotate-0":        0,
		"rotate-90":       90,
		"rotate-180":      180,
		"rotate-270":      270,
		"flip-rotate-90":  90,
		"flip-rotate-270": 270,
		"unknown":         0,
	}
	for tag, want := range cases {
		if got := parseImageOrientationTag(tag); got != want {
			t.Errorf("parseImageOrientationTag(%q) = %d, want %d", tag, got, want)
		}
	}

	// Colorimetry mapping.
	if cs, cr := mapGSTColorimetry(gstVideoColorimetry{colorRng: gstVideoColorRange16_235, matrix: gstVideoColorMatrixBT709}, 1080); cs != media.ColorSpaceBT709 || cr != media.ColorRangeLimited {
		t.Fatalf("BT.709 limited got (%v, %v)", cs, cr)
	}
	if cs, cr := mapGSTColorimetry(gstVideoColorimetry{colorRng: gstVideoColorRange0_255, matrix: gstVideoColorMatrixBT601}, 480); cs != media.ColorSpaceBT601 || cr != media.ColorRangeFull {
		t.Fatalf("BT.601 full got (%v, %v)", cs, cr)
	}
	if cs, cr := mapGSTColorimetry(gstVideoColorimetry{colorRng: gstVideoColorRange16_235, matrix: gstVideoColorMatrixBT2020}, 2160); cs != media.ColorSpaceBT2020 || cr != media.ColorRangeLimited {
		t.Fatalf("BT.2020 limited got (%v, %v)", cs, cr)
	}
}

func makeMemFD(t *testing.T, size int) int {
	t.Helper()
	fd, err := unix.MemfdCreate("etch-video-test", unix.MFD_CLOEXEC)
	if err != nil {
		t.Fatalf("memfd_create: %v", err)
	}
	if err := unix.Ftruncate(fd, int64(size)); err != nil {
		_ = unix.Close(fd)
		t.Fatalf("ftruncate: %v", err)
	}
	return fd
}

func TestLinuxDMABufExtractionAndZeroFDLeak(t *testing.T) {
	lib, err := loadGStreamer()
	if err != nil {
		t.Skipf("GStreamer not available: %v", err)
	}
	if symGstDmaBufAllocatorNew == 0 || symGstDmaBufAllocatorAlc == 0 || symGstBufferNew == 0 || symGstBufferAppendMemory == 0 || symGstSampleNew == 0 || symGstBufferAddVideoMetaFull == 0 {
		t.Skip("optional GStreamer test allocator/buffer symbols unavailable")
	}

	alloc := gstDmaBufAllocatorNew()
	if alloc == 0 {
		t.Fatal("gst_dmabuf_allocator_new returned NULL")
	}
	defer gstObjectUnref(alloc)

	fdBefore := countOpenFDs(t)

	// Tier 1a: Single-FD 2-plane NV12 DMA-BUF with padded strides and BT.709 limited.
	t.Run("NV12SingleFD", func(t *testing.T) {
		const w, h = 160, 90
		const yStride, uvStride = 192, 192
		const uvOff = yStride * h
		const totalSize = uvOff + uvStride*(h/2)

		rawFD := makeMemFD(t, totalSize)
		// gst_dmabuf_allocator_alloc takes ownership of rawFD on GstMemory free.
		mem := gstDmaBufAllocatorAlloc(alloc, int32(rawFD), uintptr(totalSize))
		if mem == 0 {
			_ = unix.Close(rawFD)
			t.Fatal("gst_dmabuf_allocator_alloc failed")
		}
		buf := gstBufferNew()
		gstBufferAppendMemory(buf, mem)
		offsets := [4]uintptr{0, uvOff}
		strides := [4]int32{yStride, uvStride}
		gstBufferAddVideoMetaFull(buf, 0, gstVideoFormatNV12, w, h, 2, &offsets[0], &strides[0])

		cCaps := cStringBytes("video/x-raw(memory:DMABuf), format=NV12, width=160, height=90, framerate=30/1, colorimetry=bt709")
		caps := gstCapsFromString(&cCaps[0])
		sample := gstSampleNew(buf, caps, 0, 0)
		gstMiniObjectUnref(caps)
		gstMiniObjectUnref(buf)

		desc, fmeta, ok := extractSampleDescriptor(lib, sample, true)
		if !ok {
			t.Fatal("extractSampleDescriptor failed for single-FD NV12 DMA-BUF")
		}
		if desc.Kind != gpu.ExternalHandleDMABuf || desc.Format != gpu.TexFormatNV12 {
			t.Fatalf("got kind=%v fmt=%v, want dma_buf/nv12", desc.Kind, desc.Format)
		}
		if desc.HasPlaneFDs || desc.FD < 0 || desc.PlaneCount != 2 {
			t.Fatalf("unexpected FD layout: HasPlaneFDs=%v FD=%d PlaneCount=%d", desc.HasPlaneFDs, desc.FD, desc.PlaneCount)
		}
		if !desc.HasDRMModifier || desc.DRMModifier != 0 {
			t.Fatalf("expected explicit linear modifier (HasDRMModifier=true, DRMModifier=0), got has=%v mod=%#x", desc.HasDRMModifier, desc.DRMModifier)
		}
		if desc.Strides[0] != yStride || desc.Strides[1] != uvStride || desc.Offsets[0] != 0 || desc.Offsets[1] != uvOff {
			t.Fatalf("unexpected strides/offsets: strides=%v offsets=%v", desc.Strides, desc.Offsets)
		}
		if desc.ColorSpace != gpu.YCbCrBT709 || desc.Range != gpu.YCbCrRangeLimited {
			t.Fatalf("unexpected colorimetry: cs=%v range=%v", desc.ColorSpace, desc.Range)
		}
		if fmeta.width != w || fmeta.height != h || fmeta.fps != 30 {
			t.Fatalf("unexpected fmeta: %+v", fmeta)
		}
		// Calling OnRelease twice must be idempotent and close the dup'd FD cleanly.
		desc.OnRelease()
		desc.OnRelease()
	})

	// Tier 1b: Separate per-plane-FD 2-plane NV12 DMA-BUF (odd resolution 63x47).
	t.Run("NV12PerPlaneFDs", func(t *testing.T) {
		const w, h = 63, 47
		const cw, ch = (w + 1) / 2, (h + 1) / 2
		const yStride, uvStride = 64, 64
		const ySize = yStride * h
		const uvSize = uvStride * ch

		fdY := makeMemFD(t, ySize)
		fdUV := makeMemFD(t, uvSize)
		memY := gstDmaBufAllocatorAlloc(alloc, int32(fdY), uintptr(ySize))
		memUV := gstDmaBufAllocatorAlloc(alloc, int32(fdUV), uintptr(uvSize))
		buf := gstBufferNew()
		gstBufferAppendMemory(buf, memY)
		gstBufferAppendMemory(buf, memUV)
		offsets := [4]uintptr{0, ySize}
		strides := [4]int32{yStride, uvStride}
		gstBufferAddVideoMetaFull(buf, 0, gstVideoFormatNV12, w, h, 2, &offsets[0], &strides[0])

		cCaps := cStringBytes("video/x-raw(memory:DMABuf), format=NV12, width=63, height=47, framerate=24/1, colorimetry=bt601")
		caps := gstCapsFromString(&cCaps[0])
		sample := gstSampleNew(buf, caps, 0, 0)
		gstMiniObjectUnref(caps)
		gstMiniObjectUnref(buf)

		desc, _, ok := extractSampleDescriptor(lib, sample, true)
		if !ok {
			t.Fatal("extractSampleDescriptor failed for per-plane-FD NV12 DMA-BUF")
		}
		if !desc.HasPlaneFDs || desc.PlaneFDs[0] < 0 || desc.PlaneFDs[1] < 0 || desc.PlaneFDs[0] == desc.PlaneFDs[1] {
			t.Fatalf("expected distinct per-plane FDs, got HasPlaneFDs=%v PlaneFDs=%v", desc.HasPlaneFDs, desc.PlaneFDs)
		}
		if desc.Offsets[0] != 0 || desc.Offsets[1] != 0 {
			t.Fatalf("expected per-plane offsets [0,0], got %v", desc.Offsets)
		}
		if !desc.HasDRMModifier || desc.DRMModifier != 0 {
			t.Fatalf("expected explicit linear modifier on per-plane NV12, got has=%v mod=%#x", desc.HasDRMModifier, desc.DRMModifier)
		}
		desc.OnRelease()
		desc.OnRelease()
	})

	// Tier 1c: Explicit DRM modifier via DMA_DRM caps (linear 0 and tiled).
	t.Run("NV12ExplicitModifierDMADRM", func(t *testing.T) {
		const w, h = 64, 64
		const totalSize = w*h + w*(h/2)
		rawFD := makeMemFD(t, totalSize)
		mem := gstDmaBufAllocatorAlloc(alloc, int32(rawFD), uintptr(totalSize))
		buf := gstBufferNew()
		gstBufferAppendMemory(buf, mem)
		offsets := [4]uintptr{0, w * h}
		strides := [4]int32{w, w}
		gstBufferAddVideoMetaFull(buf, 0, gstVideoFormatNV12, w, h, 2, &offsets[0], &strides[0])

		cCaps := cStringBytes(`video/x-raw(memory:DMABuf), format=DMA_DRM, drm-format=(string)"NV12:0300000000606010", width=64, height=64, framerate=60/1`)
		caps := gstCapsFromString(&cCaps[0])
		sample := gstSampleNew(buf, caps, 0, 0)
		gstMiniObjectUnref(caps)
		gstMiniObjectUnref(buf)

		desc, _, ok := extractSampleDescriptor(lib, sample, true)
		if !ok {
			t.Fatal("extractSampleDescriptor failed for DMA_DRM NV12")
		}
		if desc.Format != gpu.TexFormatNV12 || !desc.HasDRMModifier || desc.DRMModifier != 0x0300000000606010 {
			t.Fatalf("unexpected DMA_DRM desc: fmt=%v hasMod=%v mod=%#x", desc.Format, desc.HasDRMModifier, desc.DRMModifier)
		}
		desc.OnRelease()
	})

	// Tier 1d: 3-plane I420 DMA-BUF.
	t.Run("I420SingleFD", func(t *testing.T) {
		const w, h = 128, 72
		const ySize = w * h
		const uSize = (w / 2) * (h / 2)
		const totalSize = ySize + 2*uSize

		rawFD := makeMemFD(t, totalSize)
		mem := gstDmaBufAllocatorAlloc(alloc, int32(rawFD), uintptr(totalSize))
		buf := gstBufferNew()
		gstBufferAppendMemory(buf, mem)
		offsets := [4]uintptr{0, ySize, ySize + uSize}
		strides := [4]int32{w, w / 2, w / 2}
		gstBufferAddVideoMetaFull(buf, 0, gstVideoFormatI420, w, h, 3, &offsets[0], &strides[0])

		cCaps := cStringBytes("video/x-raw(memory:DMABuf), format=I420, width=128, height=72, colorimetry=1:4:7:1")
		caps := gstCapsFromString(&cCaps[0])
		sample := gstSampleNew(buf, caps, 0, 0)
		gstMiniObjectUnref(caps)
		gstMiniObjectUnref(buf)

		desc, _, ok := extractSampleDescriptor(lib, sample, true)
		if !ok {
			t.Fatal("extractSampleDescriptor failed for I420 DMA-BUF")
		}
		if desc.Format != gpu.TexFormatI420 || desc.PlaneCount != 3 || desc.Range != gpu.YCbCrRangeFull || !desc.HasDRMModifier || desc.DRMModifier != 0 {
			t.Fatalf("unexpected I420 desc: fmt=%v planes=%d range=%v hasMod=%v mod=%#x", desc.Format, desc.PlaneCount, desc.Range, desc.HasDRMModifier, desc.DRMModifier)
		}
		desc.OnRelease()
	})

	// Tier 2: Single-plane BGRA DMA-BUF.
	t.Run("BGRASinglePlane", func(t *testing.T) {
		const w, h = 64, 48
		const stride = w * 4
		const totalSize = stride * h

		rawFD := makeMemFD(t, totalSize)
		mem := gstDmaBufAllocatorAlloc(alloc, int32(rawFD), uintptr(totalSize))
		buf := gstBufferNew()
		gstBufferAppendMemory(buf, mem)
		offsets := [4]uintptr{0}
		strides := [4]int32{stride}
		gstBufferAddVideoMetaFull(buf, 0, gstVideoFormatBGRA, w, h, 1, &offsets[0], &strides[0])

		cCaps := cStringBytes("video/x-raw(memory:DMABuf), format=BGRA, width=64, height=48")
		caps := gstCapsFromString(&cCaps[0])
		sample := gstSampleNew(buf, caps, 0, 0)
		gstMiniObjectUnref(caps)
		gstMiniObjectUnref(buf)

		desc, _, ok := extractSampleDescriptor(lib, sample, true)
		if !ok {
			t.Fatal("extractSampleDescriptor failed for BGRA DMA-BUF")
		}
		if desc.Format != gpu.TexFormatBGRA8Premul || desc.PlaneCount != 1 || !desc.HasDRMModifier || desc.DRMModifier != 0 {
			t.Fatalf("unexpected BGRA desc: fmt=%v planes=%d hasMod=%v mod=%#x", desc.Format, desc.PlaneCount, desc.HasDRMModifier, desc.DRMModifier)
		}
		desc.OnRelease()
	})

	fdAfter := countOpenFDs(t)
	if fdAfter != fdBefore {
		t.Fatalf("FD leak detected in DMA-BUF extraction tests: before=%d after=%d", fdBefore, fdAfter)
	}
}

func generateTestMP4(t *testing.T, lib *gstLib, dir string, durSec float64, rotate90 bool) string {
	t.Helper()
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed; skipping live GStreamer MP4 test")
	}

	// Pick a codec whose GStreamer decoder is installed on this host.
	var vcodec []string
	var ext = ".mp4"
	switch {
	case lib.hasElementFactory("avdec_h264") || lib.hasElementFactory("openh264dec") ||
		lib.hasElementFactory("vah264dec") || lib.hasElementFactory("vaapih264dec") ||
		lib.hasElementFactory("nvh264dec") || lib.hasElementFactory("v4l2h264dec"):
		vcodec = []string{"-c:v", "libx264", "-pix_fmt", "yuv420p", "-g", "15"}
	case lib.hasElementFactory("vp9dec") || lib.hasElementFactory("vavp9dec") || lib.hasElementFactory("nvvp9dec"):
		vcodec = []string{"-c:v", "libvpx-vp9", "-pix_fmt", "yuv420p", "-b:v", "200k", "-deadline", "realtime", "-cpu-used", "8"}
	case lib.hasElementFactory("mpeg2dec"):
		vcodec = []string{"-c:v", "mpeg2video", "-pix_fmt", "yuv420p"}
	default:
		t.Skip("no supported GStreamer video decoder plugin installed (h264/vp9/mpeg2)")
	}

	name := fmt.Sprintf("test_%.1fs", durSec)
	if rotate90 {
		name += "_rot90"
	}
	outPath := filepath.Join(dir, name+ext)

	args := []string{
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=160x120:rate=25:duration=%.2f", durSec),
		"-color_primaries", "bt709", "-color_trc", "bt709", "-colorspace", "bt709",
	}
	args = append(args, vcodec...)
	if rotate90 {
		args = append(args, "-metadata:s:v:0", "rotate=90")
	}
	args = append(args, "-movflags", "+faststart", outPath)

	cmd := exec.Command(ffmpegPath, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg generate %s failed: %v\n%s", outPath, err, string(out))
	}
	return outPath
}

func TestLinuxGStreamerLivePlayback(t *testing.T) {
	probe := Probe()
	if !probe.Available {
		t.Skipf("Linux GStreamer backend unavailable: %s", probe.Details)
	}
	if probe.Backend != "gstreamer" {
		t.Fatalf("Probe.Backend = %q, want gstreamer", probe.Backend)
	}
	t.Logf("Probe: available=%v zeroCopy=%v handleKind=%v hwDecode=%v details=%s",
		probe.Available, probe.ZeroCopy, probe.HandleKind, probe.HardwareDecode, probe.Details)

	lib, err := loadGStreamer()
	if err != nil {
		t.Fatalf("loadGStreamer: %v", err)
	}

	tmpDir := t.TempDir()
	mp4Path := generateTestMP4(t, lib, tmpDir, 1.2, false)
	rotPath := generateTestMP4(t, lib, tmpDir, 0.5, true)
	shortPath := generateTestMP4(t, lib, tmpDir, 0.4, false)

	// Warm up GStreamer plugin registry / threads once before subtests.
	{
		b, err := New(media.DefaultOptions(), media.Callbacks{})
		if err != nil {
			t.Fatalf("New warmup: %v", err)
		}
		_ = b.Close()
	}

	// 1. Open -> Ready -> Preroll frame -> Paused Seek -> Play -> Pause -> Volume/Mute/Rate -> Close.
	t.Run("PlaybackSeekControls", func(t *testing.T) {
		readyCh := make(chan media.Metadata, 2)
		frameCh := make(chan struct{}, 64)
		errCh := make(chan error, 4)

		b, err := New(media.Options{
			AutoPlay: false,
			Volume:   0.75,
			Muted:    false,
			Rate:     1.0,
		}, media.Callbacks{
			OnReady: func(m media.Metadata) {
				select {
				case readyCh <- m:
				default:
				}
			},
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
			t.Fatalf("New: %v", err)
		}
		defer func() {
			if err := b.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
			// Idempotent close + post-close ErrClosed checks.
			if err := b.Close(); err != nil {
				t.Errorf("second Close: %v", err)
			}
			if !errors.Is(b.Play(), media.ErrClosed) {
				t.Errorf("Play after Close: expected ErrClosed")
			}
		}()

		if err := b.Open(media.FromFile(mp4Path)); err != nil {
			t.Fatalf("Open: %v", err)
		}

		var meta media.Metadata
		select {
		case meta = <-readyCh:
		case err := <-errCh:
			t.Fatalf("OnError during Open: %v", err)
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for OnReady (state=%v)", b.State())
		}

		if meta.Width != 160 || meta.Height != 120 || !meta.HasVideo {
			t.Fatalf("unexpected metadata: %+v stats=%+v", meta, b.Stats())
		}
		if meta.Duration < 900*time.Millisecond || meta.Duration > 2*time.Second {
			t.Fatalf("unexpected duration: %v", meta.Duration)
		}

		// Pull initial preroll frame and inspect descriptor.
		var desc gpu.ExternalTextureDesc
		var got bool
		deadline := time.After(5 * time.Second)
		for !got {
			if d, ok := b.NextFrame(); ok {
				desc, got = d, true
				break
			}
			select {
			case <-frameCh:
			case <-deadline:
				t.Fatal("timed out waiting for preroll frame")
			}
		}
		t.Logf("Active frame path: kind=%v fmt=%v %dx%d cs=%v range=%v",
			desc.Kind, desc.Format, desc.Width, desc.Height, desc.ColorSpace, desc.Range)
		if desc.Width != 160 || desc.Height != 120 {
			t.Fatalf("frame size = %dx%d, want 160x120", desc.Width, desc.Height)
		}
		if desc.Kind != gpu.ExternalHandleDMABuf && desc.Kind != gpu.ExternalHandleSoftwareBuffer {
			t.Fatalf("unexpected handle kind: %v", desc.Kind)
		}
		if desc.Kind == gpu.ExternalHandleSoftwareBuffer && len(desc.CPUPixels) == 0 {
			t.Fatal("expected non-empty CPUPixels in software buffer fallback")
		}
		// Release idempotently.
		desc.OnRelease()
		desc.OnRelease()

		// Drain any extra queued frame notifications before testing paused seek.
		for len(frameCh) > 0 {
			<-frameCh
		}
		if leftover, ok := b.NextFrame(); ok {
			ReleaseDesc(&leftover)
		}

		// Paused seek MUST deliver a refreshed preroll frame!
		targetPos := 600 * time.Millisecond
		if err := b.Seek(targetPos); err != nil {
			t.Fatalf("Seek while paused: %v", err)
		}
		seekGot := false
		seekDeadline := time.After(5 * time.Second)
		for !seekGot {
			if d, ok := b.NextFrame(); ok {
				ReleaseDesc(&d)
				seekGot = true
				break
			}
			select {
			case <-frameCh:
			case <-seekDeadline:
				t.Fatal("timed out waiting for refreshed frame after paused Seek")
			}
		}

		// Controls: Volume, Mute, Rate, Play, Pause.
		if err := b.SetVolume(0.4); err != nil || b.Volume() != 0.4 {
			t.Fatalf("SetVolume(0.4) failed: err=%v vol=%v", err, b.Volume())
		}
		if err := b.SetMuted(true); err != nil || !b.Muted() {
			t.Fatalf("SetMuted(true) failed: err=%v muted=%v", err, b.Muted())
		}
		if err := b.SetRate(1.5); err != nil || b.Rate() != 1.5 {
			t.Fatalf("SetRate(1.5) failed: err=%v rate=%v", err, b.Rate())
		}
		if err := b.Play(); err != nil {
			t.Fatalf("Play: %v", err)
		}
		time.Sleep(150 * time.Millisecond)
		for {
			if d, ok := b.NextFrame(); ok {
				ReleaseDesc(&d)
			} else {
				break
			}
		}
		if err := b.Pause(); err != nil {
			t.Fatalf("Pause: %v", err)
		}
		st := b.Stats()
		if st.Backend != "gstreamer" || st.FramesPresented == 0 {
			t.Fatalf("unexpected Stats: %+v", st)
		}
	})

	// 2. Loop playback + non-loop EOS playback.
	t.Run("LoopAndEOS", func(t *testing.T) {
		var endedCount atomic.Int32
		readyCh := make(chan struct{}, 2)
		endedCh := make(chan struct{}, 2)

		b, err := New(media.Options{
			AutoPlay: true,
			Loop:     true,
			Muted:    true,
		}, media.Callbacks{
			OnReady: func(media.Metadata) {
				select {
				case readyCh <- struct{}{}:
				default:
				}
			},
			OnEnded: func() {
				endedCount.Add(1)
				select {
				case endedCh <- struct{}{}:
				default:
				}
			},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer b.Close()

		if err := b.Open(media.FromFile(shortPath)); err != nil {
			t.Fatalf("Open short clip: %v", err)
		}
		select {
		case <-readyCh:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for ready on short clip")
		}

		// Play longer than clip duration (0.4s) with Loop=true; must NOT end.
		stopDrain := make(chan struct{})
		var drainWG sync.WaitGroup
		drainWG.Add(1)
		go func() {
			defer drainWG.Done()
			ticker := time.NewTicker(20 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stopDrain:
					return
				case <-ticker.C:
					if d, ok := b.NextFrame(); ok {
						ReleaseDesc(&d)
					}
				}
			}
		}()

		time.Sleep(800 * time.Millisecond)
		if endedCount.Load() != 0 {
			close(stopDrain)
			drainWG.Wait()
			t.Fatalf("expected 0 OnEnded events while Loop=true, got %d", endedCount.Load())
		}

		// Disable loop -> should reach EOS and emit OnEnded.
		if err := b.SetLoop(false); err != nil {
			t.Fatalf("SetLoop(false): %v", err)
		}
		select {
		case <-endedCh:
		case <-time.After(5 * time.Second):
			close(stopDrain)
			drainWG.Wait()
			t.Fatalf("timed out waiting for OnEnded after SetLoop(false) (state=%v)", b.State())
		}
		close(stopDrain)
		drainWG.Wait()

		if b.State() != media.StateEnded {
			t.Fatalf("state after EOS = %v, want ended", b.State())
		}
	})

	// 3. Rotation tag parsing on rotated MP4 (display matrix rotation without baking pixels).
	t.Run("RotationMetadata", func(t *testing.T) {
		ffmpegPath, err := exec.LookPath("ffmpeg")
		if err != nil {
			t.Skip("ffmpeg not installed")
		}
		remuxRot := filepath.Join(tmpDir, "remux_rot90.mp4")
		cmd := exec.Command(ffmpegPath, "-y", "-hide_banner", "-loglevel", "error",
			"-noautorotate", "-display_rotation", "270", "-i", shortPath, "-c", "copy", "-movflags", "+faststart", remuxRot)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg remux rotation: %v\n%s", err, string(out))
		}
		_ = rotPath

		readyCh := make(chan media.Metadata, 2)
		b, err := New(media.Options{Muted: true}, media.Callbacks{
			OnReady: func(m media.Metadata) {
				select {
				case readyCh <- m:
				default:
				}
			},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer b.Close()

		if err := b.Open(media.FromFile(remuxRot)); err != nil {
			t.Fatalf("Open rotated clip: %v", err)
		}
		select {
		case <-readyCh:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for rotated clip OnReady")
		}
		deadline := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(deadline) && b.Metadata().Rotation == 0 {
			time.Sleep(20 * time.Millisecond)
		}
		meta := b.Metadata()
		t.Logf("Rotated clip metadata: %+v", meta)
		if meta.Rotation != 90 {
			t.Fatalf("expected Rotation=90 from tkhd display matrix, got %d", meta.Rotation)
		}
	})

	// 3b. Solid red frame pixel verification (proves Y/U/V planes decode cleanly with zero pointer shift).
	t.Run("SolidRedPixelAccuracy", func(t *testing.T) {
		ffmpegPath, err := exec.LookPath("ffmpeg")
		if err != nil {
			t.Skip("ffmpeg not installed")
		}
		redPath := filepath.Join(tmpDir, "red.mp4")
		var vcodec []string
		switch {
		case lib.hasElementFactory("vp9dec"):
			vcodec = []string{"-c:v", "libvpx-vp9", "-pix_fmt", "yuv420p", "-b:v", "200k", "-deadline", "realtime", "-cpu-used", "8"}
		case lib.hasElementFactory("avdec_h264") || lib.hasElementFactory("vah264dec"):
			vcodec = []string{"-c:v", "libx264", "-pix_fmt", "yuv420p"}
		default:
			t.Skip("no vp9/h264 decoder")
		}
		args := append([]string{"-y", "-hide_banner", "-loglevel", "error",
			"-f", "lavfi", "-i", "color=c=red:s=64x64:r=25:d=0.3"}, vcodec...)
		args = append(args, "-movflags", "+faststart", redPath)
		if out, err := exec.Command(ffmpegPath, args...).CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg solid red: %v\n%s", err, string(out))
		}

		frameCh := make(chan struct{}, 8)
		b, err := New(media.Options{Muted: true, HardwareDecode: media.HardwareDecodeDisabled}, media.Callbacks{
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
		defer b.Close()

		if err := b.Open(media.FromFile(redPath)); err != nil {
			t.Fatalf("Open red: %v", err)
		}
		deadline := time.After(5 * time.Second)
		for {
			if d, ok := b.NextFrame(); ok {
				defer ReleaseDesc(&d)
				if d.Kind != gpu.ExternalHandleSoftwareBuffer {
					t.Fatalf("expected SoftwareBuffer with HardwareDecodeDisabled, got %v", d.Kind)
				}
				// Center pixel of pure red in limited YCbCr: Y≈63-82, U≈90-110, V≈235-245.
				y := d.CPUPixels[32*d.CPUStride+32]
				var u, v byte
				switch d.Format {
				case gpu.TexFormatI420:
					u = d.CPUChroma[16*d.CPUChromaStride+16]
					v = d.CPUChromaV[16*d.CPUChromaStride+16]
				case gpu.TexFormatNV12:
					u = d.CPUChroma[16*d.CPUChromaStride+16*2]
					v = d.CPUChroma[16*d.CPUChromaStride+16*2+1]
				default:
					t.Fatalf("expected YCbCr format (I420/NV12), got %v", d.Format)
				}
				t.Logf("Solid red center sample (%v): Y=%d U=%d V=%d", d.Format, y, u, v)
				if y < 40 || y > 110 || u > 130 || v < 210 {
					t.Fatalf("decoded red YUV out of expected range: Y=%d U=%d V=%d", y, u, v)
				}
				break
			}
			select {
			case <-frameCh:
			case <-deadline:
				t.Fatal("timed out waiting for red frame")
			}
		}
	})

	// 3c. Audio+Video MP4 + Audio-only OGG + HTTP URL streaming.
	t.Run("AudioVideoAndHTTPStream", func(t *testing.T) {
		if lib.hasElementFactory("souphttpsrc") {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.ServeFile(w, r, shortPath)
			}))
			defer srv.Close()

			readyCh := make(chan media.Metadata, 2)
			b, err := New(media.Options{Muted: true}, media.Callbacks{
				OnReady: func(m media.Metadata) {
					select {
					case readyCh <- m:
					default:
					}
				},
			})
			if err != nil {
				t.Fatalf("New HTTP: %v", err)
			}
			defer b.Close()
			if err := b.Open(media.FromURL(srv.URL + "/clip.mp4")); err != nil {
				t.Fatalf("Open HTTP URL: %v", err)
			}
			select {
			case m := <-readyCh:
				if m.Width != 160 || m.Height != 120 || !m.HasVideo {
					t.Fatalf("HTTP stream metadata = %+v", m)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("timed out waiting for HTTP stream OnReady")
			}
			if d, ok := b.NextFrame(); ok {
				ReleaseDesc(&d)
			}
		}

		if lib.hasElementFactory("opusdec") && lib.hasElementFactory("oggdemux") {
			ffmpegPath, err := exec.LookPath("ffmpeg")
			if err == nil {
				oggPath := filepath.Join(tmpDir, "tone.ogg")
				if out, err := exec.Command(ffmpegPath, "-y", "-hide_banner", "-loglevel", "error",
					"-f", "lavfi", "-i", "sine=frequency=440:duration=0.4", "-c:a", "libopus", oggPath).CombinedOutput(); err == nil {
					readyCh := make(chan media.Metadata, 2)
					b, err := New(media.Options{Muted: true}, media.Callbacks{
						OnReady: func(m media.Metadata) {
							select {
							case readyCh <- m:
							default:
							}
						},
					})
					if err != nil {
						t.Fatalf("New audio-only: %v", err)
					}
					defer b.Close()
					if err := b.Open(media.FromFile(oggPath)); err != nil {
						t.Fatalf("Open audio-only: %v", err)
					}
					select {
					case m := <-readyCh:
						if !m.HasAudio || m.HasVideo {
							t.Fatalf("audio-only metadata = %+v, want HasAudio=true HasVideo=false", m)
						}
					case <-time.After(10 * time.Second):
						t.Fatalf("timed out waiting for audio-only OnReady (state=%v)", b.State())
					}
				} else {
					t.Logf("skipping opus audio-only test (ffmpeg libopus failed: %v %s)", err, string(out))
				}
			}
		}
	})

	// 3d. Re-Open on same backend + concurrent control/Close stress test.
	t.Run("ReopenAndConcurrentClose", func(t *testing.T) {
		readyCh := make(chan struct{}, 4)
		b, err := New(media.Options{Muted: true}, media.Callbacks{
			OnReady: func(media.Metadata) {
				select {
				case readyCh <- struct{}{}:
				default:
				}
			},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := b.Open(media.FromFile(mp4Path)); err != nil {
			_ = b.Close()
			t.Fatalf("Open 1: %v", err)
		}
		select {
		case <-readyCh:
		case <-time.After(10 * time.Second):
			_ = b.Close()
			t.Fatal("timeout ready 1")
		}
		// Re-open second clip on same backend without closing first.
		if err := b.Open(media.FromFile(shortPath)); err != nil {
			_ = b.Close()
			t.Fatalf("Open 2: %v", err)
		}
		select {
		case <-readyCh:
		case <-time.After(10 * time.Second):
			_ = b.Close()
			t.Fatal("timeout ready 2")
		}

		// Concurrently hammer Position/Volume/Muted/Stats while calling Close().
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 30 {
					_ = b.Position()
					_ = b.SetVolume(0.5)
					_ = b.SetMuted(true)
					_ = b.Stats()
					if d, ok := b.NextFrame(); ok {
						ReleaseDesc(&d)
					}
				}
			}()
		}
		time.Sleep(5 * time.Millisecond)
		if err := b.Close(); err != nil {
			t.Fatalf("Close under contention: %v", err)
		}
		wg.Wait()
	})

	// 3e. Re-entrant callbacks: OnEnded -> Open(next) -> OnEnded -> Close(), and OnFrame -> Close().
	t.Run("ReentrantCallbacksNoDeadlock", func(t *testing.T) {
		var b Backend
		var endedNum atomic.Int32
		doneCh := make(chan error, 1)

		var err error
		b, err = New(media.Options{AutoPlay: true, Muted: true}, media.Callbacks{
			OnFrame: func() {
				if d, ok := b.NextFrame(); ok {
					ReleaseDesc(&d)
				}
			},
			OnEnded: func() {
				n := endedNum.Add(1)
				if n == 1 {
					if openErr := b.Open(media.FromFile(shortPath)); openErr != nil {
						doneCh <- fmt.Errorf("re-entrant Open from OnEnded: %w", openErr)
					}
					return
				}
				doneCh <- b.Close()
			},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer b.Close()

		if err := b.Open(media.FromFile(shortPath)); err != nil {
			t.Fatalf("Open: %v", err)
		}
		select {
		case err := <-doneCh:
			if err != nil {
				t.Fatalf("OnEnded re-entrant Open/Close failed: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("deadlock or timeout on re-entrant OnEnded Open/Close (endedNum=%d state=%v)", endedNum.Load(), b.State())
		}

		// Verify OnFrame -> Close() never deadlocks GStreamer's streaming thread.
		var b2 Backend
		frameClosed := make(chan error, 1)
		var closeOnce sync.Once
		b2, err = New(media.Options{AutoPlay: false, Muted: true}, media.Callbacks{
			OnFrame: func() {
				if d, ok := b2.NextFrame(); ok {
					ReleaseDesc(&d)
				}
				closeOnce.Do(func() {
					frameClosed <- b2.Close()
				})
			},
		})
		if err != nil {
			t.Fatalf("New b2: %v", err)
		}
		defer b2.Close()

		if err := b2.Open(media.FromFile(shortPath)); err != nil {
			t.Fatalf("Open b2: %v", err)
		}
		select {
		case err := <-frameClosed:
			if err != nil {
				t.Fatalf("re-entrant Close from OnFrame failed: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("deadlock or timeout calling Close() from OnFrame")
		}
	})

	// 4. Error handling: missing file and corrupt file.
	t.Run("ErrorHandling", func(t *testing.T) {
		b, err := New(media.DefaultOptions(), media.Callbacks{})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer b.Close()

		if err := b.Open(media.FromFile(filepath.Join(tmpDir, "does-not-exist.mp4"))); err == nil {
			t.Fatal("expected error opening missing file")
		}

		corruptPath := filepath.Join(tmpDir, "corrupt.mp4")
		if err := os.WriteFile(corruptPath, []byte("not-a-valid-mp4-stream-at-all"), 0o600); err != nil {
			t.Fatalf("write corrupt file: %v", err)
		}
		errCh := make(chan error, 4)
		b2, err := New(media.DefaultOptions(), media.Callbacks{
			OnError: func(e error) {
				select {
				case errCh <- e:
				default:
				}
			},
		})
		if err != nil {
			t.Fatalf("New b2: %v", err)
		}
		defer b2.Close()

		if openErr := b2.Open(media.FromFile(corruptPath)); openErr == nil {
			select {
			case <-errCh:
			case <-time.After(5 * time.Second):
				t.Fatalf("expected OnError for corrupt MP4 (state=%v)", b2.State())
			}
		}

		// Re-opening a missing file while playing must stop prior media and stay StateError.
		readyCh := make(chan struct{}, 2)
		b3, err := New(media.Options{AutoPlay: true, Loop: true, Muted: true}, media.Callbacks{
			OnReady: func(media.Metadata) {
				select {
				case readyCh <- struct{}{}:
				default:
				}
			},
		})
		if err != nil {
			t.Fatalf("New b3: %v", err)
		}
		defer b3.Close()
		if err := b3.Open(media.FromFile(mp4Path)); err != nil {
			t.Fatalf("b3 Open valid: %v", err)
		}
		select {
		case <-readyCh:
		case <-time.After(10 * time.Second):
			t.Fatal("b3 timeout waiting for ready")
		}
		if err := b3.Open(media.FromFile(filepath.Join(tmpDir, "missing-after-play.mp4"))); err == nil {
			t.Fatal("expected error reopening missing file")
		}
		time.Sleep(150 * time.Millisecond)
		if b3.State() != media.StateError {
			t.Fatalf("state after failed reopen = %v, want error", b3.State())
		}
		if d, ok := b3.NextFrame(); ok {
			ReleaseDesc(&d)
			t.Fatal("expected no stale frame after failed reopen")
		}
	})

	// 5. Rapid Open/Close churn + strict /proc/self/fd zero-FD-leak verification.
	// Measured after one-time process singletons (GStreamer registry, libsoup/GIO,
	// audio sink) are initialized so any per-session leak is caught immediately.
	t.Run("OpenCloseZeroFDLeak", func(t *testing.T) {
		time.Sleep(100 * time.Millisecond)
		fdBefore := countOpenFDs(t)
		for i := range 6 {
			readyCh := make(chan struct{}, 2)
			b, err := New(media.Options{Muted: true}, media.Callbacks{
				OnReady: func(media.Metadata) {
					select {
					case readyCh <- struct{}{}:
					default:
					}
				},
			})
			if err != nil {
				t.Fatalf("iter %d New: %v", i, err)
			}
			if err := b.Open(media.FromFile(shortPath)); err != nil {
				_ = b.Close()
				t.Fatalf("iter %d Open: %v", i, err)
			}
			select {
			case <-readyCh:
			case <-time.After(10 * time.Second):
				_ = b.Close()
				t.Fatalf("iter %d timed out waiting for ready", i)
			}
			if d, ok := b.NextFrame(); ok {
				ReleaseDesc(&d)
			}
			if err := b.Close(); err != nil {
				t.Fatalf("iter %d Close: %v", i, err)
			}
		}
		time.Sleep(150 * time.Millisecond)
		fdAfter := countOpenFDs(t)
		if fdAfter != fdBefore {
			t.Fatalf("FD leak detected across 6 Open/Close cycles: before=%d after=%d", fdBefore, fdAfter)
		}
		t.Logf("FD leak check PASS across 6 Open/Close cycles: before=%d after=%d", fdBefore, fdAfter)
	})
}
