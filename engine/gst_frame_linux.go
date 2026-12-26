//go:build linux && !android && (amd64 || arm64)

package engine

import (
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"

	"ekesti.dev/etch/gfx/gpu"

	"ekesti.dev/etch-video/media"
)

const gstDMABufCapsFeature = "memory:DMABuf"

// buildAppSinkCaps returns the GStreamer caps string negotiated by appsink in
// strict preference order:
//   - Tier 1: zero-copy multi-plane NV12 / I420 DMA-BUF (and explicit-modifier DMA_DRM)
//   - Tier 2: zero-copy single-plane BGRA / RGBA DMA-BUF
//   - Tier 3: GPU-CSC CPU-plane NV12 / I420 / RGBA / BGRA
func buildAppSinkCaps(allowDMABuf bool) string {
	cpuCaps := "video/x-raw, format=(string){ NV12, I420, RGBA, BGRA }"
	if !allowDMABuf {
		return cpuCaps
	}
	return strings.Join([]string{
		"video/x-raw(memory:DMABuf), format=(string){ NV12, I420 }",
		"video/x-raw(memory:DMABuf), format=(string)DMA_DRM",
		"video/x-raw(memory:DMABuf), format=(string){ BGRA, RGBA }",
		cpuCaps,
	}, "; ")
}

type gstFrameMeta struct {
	width      int
	height     int
	fps        float64
	colorSpace media.ColorSpace
	colorRange media.ColorRange
}

// extractSampleDescriptor converts a pulled GstSample (caller transfers 1 ref)
// into a gpu.ExternalTextureDesc. On success, ownership of the GstSample ref
// moves into desc.OnRelease (wrapped with OnceRelease). On failure, sample is
// unreffed before returning (_, _, false).
func extractSampleDescriptor(lib *gstLib, sample uintptr, allowDMABuf bool) (gpu.ExternalTextureDesc, gstFrameMeta, bool) {
	if sample == 0 {
		return gpu.ExternalTextureDesc{}, gstFrameMeta{}, false
	}
	buf := gstSampleGetBuffer(sample)
	caps := gstSampleGetCaps(sample)
	if buf == 0 || caps == 0 {
		gstMiniObjectUnref(sample)
		return gpu.ExternalTextureDesc{}, gstFrameMeta{}, false
	}

	var vinfo gstVideoInfo
	gstVideoInfoInit(&vinfo)

	var (
		hasExplicitMod bool
		drmModifier    uint64
		drmFourCC      uint32
		isDMADRM       bool
	)

	// Detect DMA-BUF caps feature and optional DMA_DRM explicit modifier.
	isDMABufCaps := false
	if feats := gstCapsGetFeatures(caps, 0); feats != 0 {
		cFeat := cStringBytes(gstDMABufCapsFeature)
		isDMABufCaps = gstCapsFeaturesContains(feats, &cFeat[0]) != 0
	}

	st := gstCapsGetStructure(caps, 0)
	if st != 0 {
		cFmtField := cStringBytes("format")
		fmtStr := goStringFromC(gstStructureGetString(st, &cFmtField[0]))
		if fmtStr == "DMA_DRM" {
			isDMADRM = true
			if lib.hasDmaDrmAPI {
				var dinfo gstVideoInfoDmaDrm
				gstVideoInfoDmaDrmInit(&dinfo)
				if gstVideoInfoDmaDrmFromCaps(&dinfo, caps) != 0 {
					vinfo = dinfo.vinfo
					drmFourCC = dinfo.drmFourCC
					drmModifier = dinfo.drmModifier
					if drmModifier != drmFormatModInvalid {
						hasExplicitMod = true
					}
				}
			}
			// Fallback parsing of drm-format string ("NV12:0300000000606010" or "NV12:0x...") if vinfo wasn't filled.
			if vinfo.width <= 0 || vinfo.height <= 0 || drmFourCC == 0 || drmFourCC == 0xffffffff {
				cDRMField := cStringBytes("drm-format")
				drmStr := goStringFromC(gstStructureGetString(st, &cDRMField[0]))
				if fcc, mod, hasMod, ok := parseDRMFormatString(drmStr); ok {
					drmFourCC = fcc
					drmModifier = mod
					hasExplicitMod = hasMod
				}
				if vinfo.width <= 0 || vinfo.height <= 0 {
					fillBasicVideoInfoFromStructure(&vinfo, st)
				}
			}
		}
	}

	if !isDMADRM {
		if gstVideoInfoFromCaps(&vinfo, caps) == 0 {
			gstMiniObjectUnref(sample)
			return gpu.ExternalTextureDesc{}, gstFrameMeta{}, false
		}
		// In GStreamer, non-DMA_DRM memory:DMABuf caps (format={NV12,I420,BGRA,RGBA})
		// always represent linear memory (DRM_FORMAT_MOD_LINEAR == 0); tiled/vendor
		// modifiers use format=DMA_DRM. Setting HasDRMModifier=true ensures Vulkan
		// honors GstVideoMeta strides and non-4K-aligned plane offsets.
		hasExplicitMod = true
		drmModifier = 0
	}

	w := int(vinfo.width)
	h := int(vinfo.height)
	if w <= 0 || h <= 0 {
		gstMiniObjectUnref(sample)
		return gpu.ExternalTextureDesc{}, gstFrameMeta{}, false
	}

	cs, cr := mapGSTColorimetry(vinfo.colorimetry, h)
	var fps float64
	if vinfo.fpsN > 0 && vinfo.fpsD > 0 {
		fps = float64(vinfo.fpsN) / float64(vinfo.fpsD)
	}
	fmeta := gstFrameMeta{
		width:      w,
		height:     h,
		fps:        fps,
		colorSpace: cs,
		colorRange: cr,
	}

	var texFmt gpu.TextureFormat
	var fmtOK bool
	if isDMADRM {
		texFmt, fmtOK = drmFourCCToTexFormat(drmFourCC)
	} else if vinfo.finfo != nil {
		texFmt, fmtOK = gstVideoFormatToTexFormat(vinfo.finfo.format)
	}
	if !fmtOK {
		gstMiniObjectUnref(sample)
		return gpu.ExternalTextureDesc{}, gstFrameMeta{}, false
	}

	// Tier 1 & Tier 2: Zero-copy DMA-BUF export (NV12/I420 multi-plane or BGRA/RGBA single-plane).
	if allowDMABuf && (isDMABufCaps || bufferIsAllDMABuf(buf)) {
		if desc, ok := extractDMABufDesc(lib, sample, buf, &vinfo, texFmt, cs, cr, drmModifier, hasExplicitMod); ok {
			return desc, fmeta, true
		}
	}

	// Tier 3: GPU-CSC CPU-plane fallback (ExternalHandleSoftwareBuffer).
	// Note: DMA_DRM buffers cannot be mapped via gst_video_frame_map unless vinfo.finfo is populated.
	if !isDMADRM {
		if desc, ok := extractCPUFrameDesc(sample, buf, &vinfo, texFmt, cs, cr); ok {
			return desc, fmeta, true
		}
	}

	gstMiniObjectUnref(sample)
	return gpu.ExternalTextureDesc{}, gstFrameMeta{}, false
}

func bufferIsAllDMABuf(buf uintptr) bool {
	n := gstBufferNMemory(buf)
	if n == 0 {
		return false
	}
	for i := range n {
		mem := gstBufferPeekMemory(buf, i)
		if mem == 0 || gstIsDmaBufMemory(mem) == 0 {
			return false
		}
	}
	return true
}

func extractDMABufDesc(
	lib *gstLib,
	sample, buf uintptr,
	vinfo *gstVideoInfo,
	texFmt gpu.TextureFormat,
	cs media.ColorSpace,
	cr media.ColorRange,
	drmModifier uint64,
	hasExplicitMod bool,
) (gpu.ExternalTextureDesc, bool) {
	w := int(vinfo.width)
	h := int(vinfo.height)
	nPlanes := texFmt.Planes()

	// Resolve plane offsets and strides from GstVideoMeta if attached, else GstVideoInfo.
	var logicalOffsets [4]uintptr
	var planeStrides [4]uint32

	var vmeta *gstVideoMeta
	if lib.videoMetaAPI != 0 {
		if ptr := gstBufferGetMeta(buf, lib.videoMetaAPI); ptr != nil {
			vmeta = (*gstVideoMeta)(ptr)
		}
	}
	for p := range nPlanes {
		if vmeta != nil && int(vmeta.nPlanes) >= nPlanes {
			logicalOffsets[p] = vmeta.offset[p]
			if vmeta.stride[p] <= 0 {
				return gpu.ExternalTextureDesc{}, false
			}
			planeStrides[p] = uint32(vmeta.stride[p])
		} else {
			logicalOffsets[p] = vinfo.offset[p]
			if vinfo.stride[p] > 0 {
				planeStrides[p] = uint32(vinfo.stride[p])
			} else {
				// Derive tightly packed stride for DMA_DRM fallback when vmeta is absent.
				planeStrides[p] = defaultPlaneStride(texFmt, w, p)
				logicalOffsets[p] = defaultPlaneOffset(texFmt, w, h, p)
			}
		}
	}

	// Map each logical plane offset to its GstMemory and DMA-BUF FD.
	var rawFDs [4]int
	var actualOffsets [4]uint32
	for p := range nPlanes {
		var memIdx, memLen uint32
		var skip uintptr
		if gstBufferFindMemory(buf, logicalOffsets[p], 1, &memIdx, &memLen, &skip) == 0 {
			return gpu.ExternalTextureDesc{}, false
		}
		mem := gstBufferPeekMemory(buf, memIdx)
		if mem == 0 || gstIsDmaBufMemory(mem) == 0 {
			return gpu.ExternalTextureDesc{}, false
		}
		rawFD := int(gstDmaBufMemoryGetFD(mem))
		if rawFD < 0 {
			return gpu.ExternalTextureDesc{}, false
		}
		var memOff, memMax uintptr
		gstMemoryGetSizes(mem, &memOff, &memMax)
		rawFDs[p] = rawFD
		actualOffsets[p] = uint32(memOff + skip)
	}

	// Determine whether all planes share one FD or have separate per-plane FDs.
	singleFD := true
	for p := 1; p < nPlanes; p++ {
		if rawFDs[p] != rawFDs[0] {
			singleFD = false
			break
		}
	}

	desc := gpu.ExternalTextureDesc{
		Kind:           gpu.ExternalHandleDMABuf,
		Width:          w,
		Height:         h,
		Format:         texFmt,
		ColorSpace:     ToGPUColorSpace(cs),
		Range:          ToGPUColorRange(cr),
		BackendHint:    gpu.BackendVulkan,
		PlaneCount:     nPlanes,
		Strides:        planeStrides,
		Offsets:        actualOffsets,
		DRMModifier:    drmModifier,
		HasDRMModifier: hasExplicitMod,
	}

	if singleFD {
		dupFD, err := unix.FcntlInt(uintptr(rawFDs[0]), unix.F_DUPFD_CLOEXEC, 0)
		if err != nil || dupFD < 0 {
			return gpu.ExternalTextureDesc{}, false
		}
		desc.FD = int32(dupFD)
		desc.HasPlaneFDs = false
		desc.OnRelease = OnceRelease(func() {
			_ = unix.Close(dupFD)
			gstMiniObjectUnref(sample)
		})
		return desc, true
	}

	// Separate per-plane FDs: dup each plane FD cleanly with partial-failure cleanup.
	var dupFDs [4]int
	for i := range dupFDs {
		dupFDs[i] = -1
	}
	for p := range nPlanes {
		dupFD, err := unix.FcntlInt(uintptr(rawFDs[p]), unix.F_DUPFD_CLOEXEC, 0)
		if err != nil || dupFD < 0 {
			for j := range p {
				if dupFDs[j] >= 0 {
					_ = unix.Close(dupFDs[j])
				}
			}
			return gpu.ExternalTextureDesc{}, false
		}
		dupFDs[p] = dupFD
		desc.PlaneFDs[p] = int32(dupFD)
	}
	desc.FD = desc.PlaneFDs[0]
	desc.HasPlaneFDs = true

	ownedFDs := make([]int, nPlanes)
	copy(ownedFDs, dupFDs[:nPlanes])
	desc.OnRelease = OnceRelease(func() {
		for _, fd := range ownedFDs {
			if fd >= 0 {
				_ = unix.Close(fd)
			}
		}
		gstMiniObjectUnref(sample)
	})
	return desc, true
}

func extractCPUFrameDesc(
	sample, buf uintptr,
	vinfo *gstVideoInfo,
	texFmt gpu.TextureFormat,
	cs media.ColorSpace,
	cr media.ColorRange,
) (gpu.ExternalTextureDesc, bool) {
	w := int(vinfo.width)
	h := int(vinfo.height)

	// Allocate GstVideoFrame in C heap so C never holds or mutates a Go pointer.
	vfMem := gMalloc(unsafe.Sizeof(gstVideoFrame{}))
	if vfMem == nil {
		return gpu.ExternalTextureDesc{}, false
	}
	vf := (*gstVideoFrame)(vfMem)
	if gstVideoFrameMap(vf, vinfo, buf, gstMapRead) == 0 {
		gFree(vfMem)
		return gpu.ExternalTextureDesc{}, false
	}

	desc := gpu.ExternalTextureDesc{
		Kind:       gpu.ExternalHandleSoftwareBuffer,
		Width:      w,
		Height:     h,
		Format:     texFmt,
		ColorSpace: ToGPUColorSpace(cs),
		Range:      ToGPUColorRange(cr),
	}

	cw, ch := (w+1)/2, (h+1)/2

	switch texFmt {
	case gpu.TexFormatNV12:
		yStride := int(vf.info.stride[0])
		uvStride := int(vf.info.stride[1])
		if vf.data[0] == nil || vf.data[1] == nil || yStride < w || uvStride < cw*2 {
			gstVideoFrameUnmap(vf)
			gFree(vfMem)
			return gpu.ExternalTextureDesc{}, false
		}
		yBytes := (h-1)*yStride + w
		uvBytes := (ch-1)*uvStride + cw*2
		desc.CPUPixels = unsafe.Slice((*byte)(vf.data[0]), yBytes)
		desc.CPUStride = yStride
		desc.CPUChroma = unsafe.Slice((*byte)(vf.data[1]), uvBytes)
		desc.CPUChromaStride = uvStride

	case gpu.TexFormatI420:
		yStride := int(vf.info.stride[0])
		uStride := int(vf.info.stride[1])
		vStride := int(vf.info.stride[2])
		if vf.data[0] == nil || vf.data[1] == nil || vf.data[2] == nil || yStride < w || uStride < cw || vStride < cw {
			gstVideoFrameUnmap(vf)
			gFree(vfMem)
			return gpu.ExternalTextureDesc{}, false
		}
		yBytes := (h-1)*yStride + w
		uBytes := (ch-1)*uStride + cw
		desc.CPUPixels = unsafe.Slice((*byte)(vf.data[0]), yBytes)
		desc.CPUStride = yStride
		desc.CPUChroma = unsafe.Slice((*byte)(vf.data[1]), uBytes)
		desc.CPUChromaStride = uStride
		if vStride == uStride {
			vBytes := (ch-1)*vStride + cw
			desc.CPUChromaV = unsafe.Slice((*byte)(vf.data[2]), vBytes)
		} else {
			// Etch uses a shared CPUChromaStride for U and V; repacking V handles mismatched strides.
			srcV := unsafe.Slice((*byte)(vf.data[2]), (ch-1)*vStride+cw)
			dstV := make([]byte, (ch-1)*uStride+cw)
			for row := range ch {
				copy(dstV[row*uStride:row*uStride+cw], srcV[row*vStride:row*vStride+cw])
			}
			desc.CPUChromaV = dstV
		}

	case gpu.TexFormatRGBA8Premul, gpu.TexFormatBGRA8Premul:
		stride := int(vf.info.stride[0])
		if vf.data[0] == nil || stride < w*4 {
			gstVideoFrameUnmap(vf)
			gFree(vfMem)
			return gpu.ExternalTextureDesc{}, false
		}
		bytesNeeded := (h-1)*stride + w*4
		desc.CPUPixels = unsafe.Slice((*byte)(vf.data[0]), bytesNeeded)
		desc.CPUStride = stride

	default:
		gstVideoFrameUnmap(vf)
		gFree(vfMem)
		return gpu.ExternalTextureDesc{}, false
	}

	desc.OnRelease = OnceRelease(func() {
		gstVideoFrameUnmap(vf)
		gFree(vfMem)
		gstMiniObjectUnref(sample)
	})
	return desc, true
}

func gstVideoFormatToTexFormat(gstFmt int32) (gpu.TextureFormat, bool) {
	switch gstFmt {
	case gstVideoFormatNV12:
		return gpu.TexFormatNV12, true
	case gstVideoFormatI420:
		return gpu.TexFormatI420, true
	case gstVideoFormatRGBA, gstVideoFormatRGBx:
		return gpu.TexFormatRGBA8Premul, true
	case gstVideoFormatBGRA, gstVideoFormatBGRx:
		return gpu.TexFormatBGRA8Premul, true
	default:
		return 0, false
	}
}

func drmFourCCToTexFormat(fourcc uint32) (gpu.TextureFormat, bool) {
	switch fourcc {
	case drmFourCCNV12:
		return gpu.TexFormatNV12, true
	case drmFourCCYUV420:
		return gpu.TexFormatI420, true
	case drmFourCCARGB8888, drmFourCCXRGB8888:
		return gpu.TexFormatBGRA8Premul, true
	case drmFourCCABGR8888, drmFourCCXBGR8888:
		return gpu.TexFormatRGBA8Premul, true
	default:
		return 0, false
	}
}

func parseDRMFormatString(s string) (fourcc uint32, modifier uint64, hasModifier bool, ok bool) {
	s = strings.TrimSpace(s)
	if len(s) < 4 {
		return 0, 0, false, false
	}
	fccPart := s
	modPart := ""
	if idx := strings.IndexByte(s, ':'); idx >= 0 {
		fccPart = s[:idx]
		modPart = s[idx+1:]
	}
	if len(fccPart) != 4 {
		return 0, 0, false, false
	}
	fourcc = uint32(fccPart[0]) | uint32(fccPart[1])<<8 | uint32(fccPart[2])<<16 | uint32(fccPart[3])<<24
	if modPart == "" {
		return fourcc, 0, true, true
	}
	var modVal uint64
	var err error
	if strings.HasPrefix(modPart, "0x") || strings.HasPrefix(modPart, "0X") {
		modVal, err = strconv.ParseUint(modPart[2:], 16, 64)
	} else {
		modVal, err = strconv.ParseUint(modPart, 16, 64)
	}
	if err != nil {
		return fourcc, 0, false, true
	}
	if modVal == drmFormatModInvalid {
		return fourcc, drmFormatModInvalid, false, true
	}
	return fourcc, modVal, true, true
}

func fillBasicVideoInfoFromStructure(vinfo *gstVideoInfo, st uintptr) {
	cW := cStringBytes("width")
	cH := cStringBytes("height")
	cFPS := cStringBytes("framerate")
	cCol := cStringBytes("colorimetry")
	var w, h, fpsN, fpsD int32
	if gstStructureGetInt(st, &cW[0], &w) != 0 {
		vinfo.width = w
	}
	if gstStructureGetInt(st, &cH[0], &h) != 0 {
		vinfo.height = h
	}
	if gstStructureGetFraction(st, &cFPS[0], &fpsN, &fpsD) != 0 {
		vinfo.fpsN = fpsN
		vinfo.fpsD = fpsD
	}
	if colStr := gstStructureGetString(st, &cCol[0]); colStr != nil {
		gstVideoColorimetryFromString(&vinfo.colorimetry, colStr)
	}
}

func defaultPlaneStride(fmt gpu.TextureFormat, w, plane int) uint32 {
	switch fmt {
	case gpu.TexFormatNV12:
		if plane == 0 {
			return uint32(w)
		}
		return uint32(((w + 1) / 2) * 2)
	case gpu.TexFormatI420:
		if plane == 0 {
			return uint32(w)
		}
		return uint32((w + 1) / 2)
	default:
		return uint32(w * 4)
	}
}

func defaultPlaneOffset(fmt gpu.TextureFormat, w, h, plane int) uintptr {
	if plane == 0 {
		return 0
	}
	ySize := uintptr(w) * uintptr(h)
	switch fmt {
	case gpu.TexFormatNV12:
		return ySize
	case gpu.TexFormatI420:
		if plane == 1 {
			return ySize
		}
		cw, ch := uintptr((w+1)/2), uintptr((h+1)/2)
		return ySize + cw*ch
	default:
		return 0
	}
}

func mapGSTColorimetry(c gstVideoColorimetry, height int) (media.ColorSpace, media.ColorRange) {
	var cs media.ColorSpace
	switch c.matrix {
	case gstVideoColorMatrixBT709:
		cs = media.ColorSpaceBT709
	case gstVideoColorMatrixBT601, gstVideoColorMatrixFCC, gstVideoColorMatrixSMPTE:
		cs = media.ColorSpaceBT601
	case gstVideoColorMatrixBT2020:
		cs = media.ColorSpaceBT2020
	default:
		// Standard heuristic when color matrix is unspecified: SD -> BT.601, HD+ -> BT.709.
		if height > 0 && height < 720 {
			cs = media.ColorSpaceBT601
		} else {
			cs = media.ColorSpaceBT709
		}
	}

	cr := media.ColorRangeLimited
	if c.colorRng == gstVideoColorRange0_255 {
		cr = media.ColorRangeFull
	}
	return cs, cr
}

// parseImageOrientationTag parses GStreamer's "image-orientation" tag value
// (e.g. "rotate-90", "rotate-180", "rotate-270", "flip-rotate-90") into a
// clockwise display rotation in degrees (0, 90, 180, or 270).
func parseImageOrientationTag(tag string) int {
	t := strings.ToLower(strings.TrimSpace(tag))
	t = strings.TrimPrefix(t, "flip-")
	switch t {
	case "rotate-90":
		return 90
	case "rotate-180":
		return 180
	case "rotate-270":
		return 270
	default:
		return 0
	}
}
