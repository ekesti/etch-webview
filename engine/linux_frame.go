//go:build linux && !android && (amd64 || arm64)

package engine

import (
	"bytes"
	"fmt"
	"image"
	"image/png"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/unix"

	"ekesti.dev/etch/gfx/gpu"
	"ekesti.dev/etch/sys/input"
)

const (
	eglOpenGLESAPI          uint32 = 0x30A0
	eglContextClientVersion int32  = 0x3098
	eglRenderableType       int32  = 0x3040
	eglOpenGLES2Bit         int32  = 0x0004
	eglNone                 int32  = 0x3038

	glTexture2D           uint32 = 0x0DE1
	glFramebuffer         uint32 = 0x8D40
	glColorAttachment0    uint32 = 0x8CE0
	glFramebufferComplete uint32 = 0x8CD5
	glRGBA                uint32 = 0x1908
	glUnsignedByte        uint32 = 0x1401
)

// wpeViews maps raw WPEView* pointers to live *linuxWebView instances for
// WPEViewHeadless class vfunc dispatch (render_buffer, set_cursor_from_name).
var (
	wpeViewsMu sync.RWMutex
	wpeViews   = make(map[uintptr]*linuxWebView)

	wpeViewHooksOnce sync.Once
	wpeViewClassRef  unsafe.Pointer
)

// Compile-time WPEViewClass::render_buffer C->Go callback trampoline.
//
//c0:callback conv=c target=wpeRenderBufferCBImpl targets=linux/amd64,linux/arm64
type wpeRenderBufferCB func(view, buf, damageRects uintptr, nDamageRects uint32, errOut uintptr) int32 //nolint:unused // consumed by c0 codegen

// Compile-time WPEViewClass::set_cursor_from_name C->Go callback trampoline.
//
//c0:callback conv=c target=wpeSetCursorCBImpl targets=linux/amd64,linux/arm64
type wpeSetCursorCB func(view uintptr, name *byte) //nolint:unused // consumed by c0 codegen

func wpeRenderBufferCBImpl(view, buf, _ uintptr, _ uint32, _ uintptr) int32 {
	wv, ok := lookupWPEView(view)
	if !ok {
		wpeViewBufferRendered(view, buf)
		wpeViewBufferReleased(view, buf)
		return 1
	}
	wv.handleRenderBuffer(view, buf)
	return 1
}

func wpeSetCursorCBImpl(view uintptr, name *byte) {
	if wv, ok := lookupWPEView(view); ok {
		wv.cursor.Store(uint32(mapCSSCursorName(goStringFromC(name))))
	}
}

func registerWPEView(wpeView uintptr, wv *linuxWebView) {
	if wpeView == 0 || wv == nil {
		return
	}
	wpeViewsMu.Lock()
	wpeViews[wpeView] = wv
	wpeViewsMu.Unlock()
}

func unregisterWPEView(wpeView uintptr) {
	if wpeView == 0 {
		return
	}
	wpeViewsMu.Lock()
	delete(wpeViews, wpeView)
	wpeViewsMu.Unlock()
}

func lookupWPEView(wpeView uintptr) (*linuxWebView, bool) {
	wpeViewsMu.RLock()
	wv, ok := wpeViews[wpeView]
	wpeViewsMu.RUnlock()
	return wv, ok
}

// installWPEViewClassHooks overrides WPEViewHeadlessClass::render_buffer and
// set_cursor_from_name once on the GLib thread so Etch controls DMA-BUF
// release fencing (calling wpe_view_buffer_released strictly after Vulkan GPU
// retirement) and tracks live CSS cursor shapes.
// Must be called on the GLib thread.
func installWPEViewClassHooks() {
	wpeViewHooksOnce.Do(func() {
		cls := gTypeClassRef(wpeViewHeadlessGetType())
		if cls == nil {
			return
		}
		// Intentionally retain class ref for process lifetime so vtable patches stay valid.
		wpeViewClassRef = cls

		renderSlot := (*uintptr)(unsafe.Add(cls, wpeViewClassOffsetRenderBuffer))
		*renderSlot = wpeRenderBufferCBAddr()

		cursorSlot := (*uintptr)(unsafe.Add(cls, wpeViewClassOffsetSetCursorFromName))
		*cursorSlot = wpeSetCursorCBAddr()
	})
}

// eglReadbackState holds a reusable surfaceless GLES2 context + texture + FBO
// on the GLib thread for converting GPU-only WPEBufferDMABuf frames into CPU
// pixels when DMA-BUF import is unavailable (e.g. headless/software Etch or
// NVIDIA tiled buffers where gbm_bo_map fails).
type eglReadbackState struct {
	tried bool
	ok    bool
	dpy   uintptr
	ctx   uintptr
	tex   uint32
	fbo   uint32
}

func (rt *glibRuntime) readEGLImagePixels(eimg uintptr, w, h int) ([]byte, bool) {
	if !rt.lib.hasEGLRead || rt.eglDisplay == 0 || eimg == 0 || w <= 0 || h <= 0 {
		return nil, false
	}
	st := &rt.eglReadback
	if !st.tried {
		st.tried = true
		st.dpy = rt.eglDisplay
		eglBindAPI(eglOpenGLESAPI)
		ctxAttrs := [3]int32{eglContextClientVersion, 2, eglNone}
		ectx := eglCreateContext(st.dpy, 0, 0, &ctxAttrs[0])
		if ectx == 0 {
			var cfg uintptr
			var ncfg int32
			cfgAttrs := [3]int32{eglRenderableType, eglOpenGLES2Bit, eglNone}
			if eglChooseConfig(st.dpy, &cfgAttrs[0], &cfg, 1, &ncfg) != 0 && ncfg > 0 {
				ectx = eglCreateContext(st.dpy, cfg, 0, &ctxAttrs[0])
			}
		}
		if ectx != 0 && eglMakeCurrent(st.dpy, 0, 0, ectx) != 0 {
			st.ctx = ectx
			glGenTextures(1, &st.tex)
			glGenFramebuffers(1, &st.fbo)
			st.ok = st.tex != 0 && st.fbo != 0
		}
	}
	if !st.ok {
		return nil, false
	}
	if eglMakeCurrent(st.dpy, 0, 0, st.ctx) == 0 {
		return nil, false
	}
	glBindTexture(glTexture2D, st.tex)
	glEGLImageTargetTexture2DOE(glTexture2D, eimg)
	glBindFramebuffer(glFramebuffer, st.fbo)
	glFramebufferTexture2D(glFramebuffer, glColorAttachment0, glTexture2D, st.tex, 0)
	if glCheckFramebufferStatus(glFramebuffer) != glFramebufferComplete {
		return nil, false
	}
	pix := make([]byte, w*h*4)
	glReadPixels(0, 0, int32(w), int32(h), glRGBA, glUnsignedByte, &pix[0])
	return pix, true
}

func drmFourCCToTextureFormat(fourcc uint32) (gpu.TextureFormat, bool) {
	switch fourcc {
	case drmFormatARGB8888, drmFormatXRGB8888:
		return gpu.TexFormatBGRA8Premul, true
	case drmFormatABGR8888, drmFormatXBGR8888:
		return gpu.TexFormatRGBA8Premul, true
	default:
		return 0, false
	}
}

// handleRenderBuffer runs on the GLib thread whenever WPE commits a new frame.
func (wv *linuxWebView) handleRenderBuffer(view, buf uintptr) {
	if buf == 0 || wv.closed.Load() {
		if buf != 0 {
			wpeViewBufferRendered(view, buf)
			wpeViewBufferReleased(view, buf)
		}
		return
	}

	w := int(wpeBufferGetWidth(buf))
	h := int(wpeBufferGetHeight(buf))
	if w <= 0 || h <= 0 {
		wpeViewBufferRendered(view, buf)
		wpeViewBufferReleased(view, buf)
		return
	}

	scale := wv.currentScale()
	isDMABuf := gTypeCheckInstanceIsA(buf, wpeBufferDMABufGetType()) != 0
	isSHM := gTypeCheckInstanceIsA(buf, wpeBufferSHMGetType()) != 0

	// Path 1: Zero-copy DMA-BUF export when Etch Vulkan DMA-BUF import is active.
	if isDMABuf && wv.allowDMABuf.Load() {
		nPlanes := int(wpeBufferDMABufGetNPlanes(buf))
		fourcc := wpeBufferDMABufGetFormat(buf)
		fd0 := int(wpeBufferDMABufGetFD(buf, 0))
		stride0 := wpeBufferDMABufGetStride(buf, 0)
		texFmt, fmtOK := drmFourCCToTextureFormat(fourcc)
		if nPlanes == 1 && fd0 >= 0 && stride0 >= uint32(w*4) && fmtOK {
			dupFD, err := unix.FcntlInt(uintptr(fd0), unix.F_DUPFD_CLOEXEC, 0)
			if err == nil && dupFD >= 0 {
				mod := wpeBufferDMABufGetMod(buf)
				wv.lastDMABufFourCC.Store(fourcc)
				gObjectRef(buf)
				var relOnce sync.Once
				onRelease := func() {
					relOnce.Do(func() {
						_ = unix.Close(dupFD)
						wv.rt.postOnGLib(func() {
							if !wv.viewDestroyed.Load() {
								wpeViewBufferReleased(view, buf)
							}
							gObjectUnref(buf)
						})
					})
				}
				desc := gpu.ExternalTextureDesc{
					Kind:           gpu.ExternalHandleDMABuf,
					Width:          w,
					Height:         h,
					Format:         texFmt,
					BackendHint:    gpu.BackendVulkan,
					FD:             int32(dupFD),
					PlaneCount:     1,
					Strides:        [4]uint32{stride0},
					Offsets:        [4]uint32{wpeBufferDMABufGetOffset(buf, 0)},
					DRMModifier:    mod,
					HasDRMModifier: mod != drmFormatModInvalid,
					OnRelease:      onRelease,
				}
				// Acknowledge presentation so WPE paces subsequent VSync frames cleanly;
				// wpe_view_buffer_released stays deferred until Vulkan retires the texture.
				wpeViewBufferRendered(view, buf)
				wv.publishFrame(ExternalTextureFrame(desc, scale))
				return
			}
		}
	}

	// Path 2: Direct WPEBufferSHM CPU buffer.
	var (
		pix    []byte
		stride int
		format gpu.TextureFormat
		gotPix bool
	)
	if isSHM {
		gb := wpeBufferSHMGetData(buf)
		st := int(wpeBufferSHMGetStride(buf))
		if gb != 0 && st >= w*4 {
			if copied, ok := wv.copyGBytes(gb, st*h); ok {
				pix = copied
				stride = st
				format = gpu.TexFormatBGRA8Premul
				gotPix = true
			}
		}
	}

	// Path 3a: Generic wpe_buffer_import_to_pixels (works on Intel/AMD/linear GBM & SHM).
	if !gotPix {
		var perr *gError
		gb := wpeBufferImportToPixels(buf, &perr)
		if perr != nil {
			_ = consumeGError(perr)
		}
		if gb != 0 {
			if copied, ok := wv.copyGBytes(gb, w*h*4); ok {
				pix = copied
				stride = w * 4
				format = gpu.TexFormatBGRA8Premul
				gotPix = true
			}
			gBytesUnref(gb)
		}
	}

	// Path 3b: Surfaceless EGLImage -> GLES2 FBO glReadPixels (works on NVIDIA tiled GBM).
	if !gotPix {
		var eerr *gError
		eimg := wpeBufferImportToEGLImage(buf, &eerr)
		if eerr != nil {
			_ = consumeGError(eerr)
		}
		if eimg != 0 {
			if readPix, ok := wv.rt.readEGLImagePixels(eimg, w, h); ok {
				pix = readPix
				stride = w * 4
				format = gpu.TexFormatRGBA8Premul
				gotPix = true
			}
		}
	}

	// Pixels are already copied to Go memory (or readback failed): immediately
	// mark both rendered and released so WPE can recycle the buffer slot.
	wpeViewBufferRendered(view, buf)
	wpeViewBufferReleased(view, buf)

	if !gotPix {
		return
	}

	// If DMA-BUF format was opaque XRGB/XBGR (no alpha), force alpha to 0xFF so
	// premultiplied compositing renders fully opaque pixels cleanly.
	if isDMABuf && !wv.transparent.Load() {
		fourcc := wpeBufferDMABufGetFormat(buf)
		if fourcc == drmFormatXRGB8888 || fourcc == drmFormatXBGR8888 {
			forceOpaqueAlpha(pix, w, h, stride)
		}
	}

	wv.publishFrame(PixelTextureFrame(w, h, stride, format, pix, scale, nil))
}

func (wv *linuxWebView) copyGBytes(gb uintptr, minBytes int) ([]byte, bool) {
	var sz uintptr
	ptr := gBytesGetData(gb, &sz)
	if ptr == nil || int(sz) < minBytes || minBytes <= 0 {
		return nil, false
	}
	src := unsafe.Slice(ptr, int(sz))
	out := make([]byte, minBytes)
	copy(out, src[:minBytes])
	return out, true
}

func forceOpaqueAlpha(pix []byte, w, h, stride int) {
	for y := 0; y < h; y++ {
		row := pix[y*stride : y*stride+w*4]
		for x := 3; x < len(row); x += 4 {
			row[x] = 0xFF
		}
	}
}

func (wv *linuxWebView) publishFrame(frame TextureFrame) {
	wv.frameMu.Lock()
	if wv.hasPendingFrame {
		wv.pendingFrame.Release()
	}
	if wv.closed.Load() {
		wv.hasPendingFrame = false
		wv.pendingFrame = TextureFrame{}
		wv.frameMu.Unlock()
		frame.Release()
		return
	}
	wv.pendingFrame = frame
	wv.hasPendingFrame = true
	onFrame := wv.onFrame
	wv.frameMu.Unlock()

	if onFrame != nil {
		onFrame()
	}
}

// encodePixelsToPNG converts premultiplied BGRA8 or RGBA8 rows into PNG bytes.
func encodePixelsToPNG(w, h, stride int, pix []byte, isBGRA bool) ([]byte, error) {
	if w <= 0 || h <= 0 || stride < w*4 || len(pix) < (h-1)*stride+w*4 {
		return nil, fmt.Errorf("etch-webview: invalid snapshot buffer %dx%d stride=%d len=%d", w, h, stride, len(pix))
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		srcRow := pix[y*stride : y*stride+w*4]
		dstRow := img.Pix[y*img.Stride : y*img.Stride+w*4]
		if isBGRA {
			for x := 0; x < w*4; x += 4 {
				dstRow[x+0] = srcRow[x+2] // R
				dstRow[x+1] = srcRow[x+1] // G
				dstRow[x+2] = srcRow[x+0] // B
				dstRow[x+3] = srcRow[x+3] // A
			}
		} else {
			copy(dstRow, srcRow)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func mapCSSCursorName(name string) input.Cursor {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", "default", "auto", "left_ptr", "arrow":
		return input.CursorDefault
	case "pointer", "hand", "hand2":
		return input.CursorPointer
	case "text", "xterm", "ibeam":
		return input.CursorText
	case "vertical-text":
		return input.CursorVerticalText
	case "move", "fleur":
		return input.CursorMove
	case "ew-resize", "e-resize", "w-resize", "sb_h_double_arrow":
		return input.CursorResizeEW
	case "ns-resize", "n-resize", "s-resize", "sb_v_double_arrow":
		return input.CursorResizeNS
	case "nwse-resize", "nw-resize", "se-resize":
		return input.CursorResizeNWSE
	case "nesw-resize", "ne-resize", "sw-resize":
		return input.CursorResizeNESW
	case "col-resize":
		return input.CursorResizeColumn
	case "row-resize":
		return input.CursorResizeRow
	case "not-allowed", "crossed_circle":
		return input.CursorNotAllowed
	case "no-drop":
		return input.CursorNoDrop
	case "crosshair", "cross":
		return input.CursorCrosshair
	case "grab", "openhand":
		return input.CursorGrab
	case "grabbing", "closedhand":
		return input.CursorGrabbing
	case "copy", "dnd-copy":
		return input.CursorCopy
	case "alias", "dnd-link":
		return input.CursorAlias
	case "context-menu":
		return input.CursorContextMenu
	case "none":
		return input.CursorNone
	case "progress", "left_ptr_watch":
		return input.CursorProgress
	case "wait", "watch":
		return input.CursorWait
	case "help", "question_arrow":
		return input.CursorHelp
	case "cell", "plus":
		return input.CursorCell
	case "zoom-in":
		return input.CursorZoomIn
	case "zoom-out":
		return input.CursorZoomOut
	case "all-scroll":
		return input.CursorAllScroll
	default:
		return input.CursorDefault
	}
}
