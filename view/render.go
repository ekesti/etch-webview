package view

import (
	"sync"

	"ekesti.dev/etch/gfx/geom"
	"ekesti.dev/etch/gfx/gpu"
	"ekesti.dev/etch/sys/input"
	"ekesti.dev/etch/ui"

	"ekesti.dev/etch-webview/engine"
)

// RenderOptions configures how Render mounts a WebView inside an Etch UI tree.
type RenderOptions struct {
	// NativeHandle overrides the ui.NativeViewHandle mounted for tests
	// (e.g. *uitest.MockNativeView) when WebView is backed by a test double.
	NativeHandle ui.NativeViewHandle
	// Fallback renders inside the stretched container when the WebView is nil,
	// closed, or unavailable on the current platform.
	Fallback func(c *ui.Ctx)
}

type textureSnapshot struct {
	kind      engine.TextureFrameKind
	texHandle gpu.TextureHandle
	imgHandle gpu.ImageHandle
}

// textureMountState is retained per mounted Render call via ui.Use and manages
// GPU external textures, in-place CPU pixel images, OnFrame wakeups, layout
// resize coalescing, and deterministic GPU handle disposal on unmount.
type textureMountState struct {
	mu sync.Mutex

	res ui.Resources
	tb  engine.TextureBackend

	activeKind engine.TextureFrameKind
	texHandle  gpu.TextureHandle

	imgHandle gpu.ImageHandle
	imgW      int
	imgH      int
	imgFmt    gpu.TextureFormat

	// Serialization state for ingestFrame: at most one caller drains frames and
	// touches packBuf at a time without holding mu across backend/GPU callbacks.
	// Re-entrant onFrame() calls (e.g. triggered synchronously from OnRelease)
	// set ingestAgain and return immediately with zero risk of deadlock.
	ingesting    bool
	ingestAgain  bool
	ingestNotify bool
	packBuf      []byte // owned exclusively by the active ingesting goroutine

	lastW     float64
	lastH     float64
	lastScale float64

	// Narrow reactive signals read ONLY inside Render's isolated inner ui.Scope
	// so frame arrivals and cursor updates never rebuild parent components.
	frameGen ui.State[uint64]
	cursor   ui.State[input.Cursor]

	disposed bool
}

func (st *textureMountState) bind(tb engine.TextureBackend, res ui.Resources) {
	var oldTB engine.TextureBackend
	var oldRes ui.Resources
	var oldTex gpu.TextureHandle
	var oldImg gpu.ImageHandle
	register := false

	st.mu.Lock()
	st.disposed = false
	prevRes := st.res
	st.res = res
	if st.tb != tb {
		oldTB = st.tb
		oldRes = prevRes
		oldTex = st.texHandle
		oldImg = st.imgHandle
		st.tb = tb
		st.texHandle = gpu.TextureHandle{}
		st.imgHandle = gpu.ImageHandle{}
		st.imgW, st.imgH, st.imgFmt = 0, 0, 0
		st.activeKind = engine.TextureFrameNone
		st.lastW, st.lastH, st.lastScale = 0, 0, 0
		register = tb != nil
	} else if prevRes != res && prevRes != nil {
		// Surface changed; release handles tied to old surface.
		oldRes = prevRes
		oldTex = st.texHandle
		oldImg = st.imgHandle
		st.texHandle = gpu.TextureHandle{}
		st.imgHandle = gpu.ImageHandle{}
		st.imgW, st.imgH, st.imgFmt = 0, 0, 0
		st.activeKind = engine.TextureFrameNone
	}
	st.mu.Unlock()

	if oldTB != nil {
		oldTB.SetOnFrame(nil)
	}
	releaseResources(oldRes, oldTex, oldImg)

	if register {
		tb.SetOnFrame(st.onFrame)
	}
	if tb != nil {
		// Consume any frame already queued before mount without firing State.Set
		// during the active build pass.
		st.ingestFrame(false)
	}
}

func (st *textureMountState) detach() {
	st.bind(nil, nil)
}

// Dispose implements Etch's ui.Use deterministic unmount hook.
func (st *textureMountState) Dispose() {
	st.mu.Lock()
	st.disposed = true
	oldTB := st.tb
	oldRes := st.res
	oldTex := st.texHandle
	oldImg := st.imgHandle
	st.tb = nil
	st.res = nil
	st.texHandle = gpu.TextureHandle{}
	st.imgHandle = gpu.ImageHandle{}
	st.imgW, st.imgH, st.imgFmt = 0, 0, 0
	st.activeKind = engine.TextureFrameNone
	st.mu.Unlock()

	if oldTB != nil {
		oldTB.SetOnFrame(nil)
	}
	releaseResources(oldRes, oldTex, oldImg)
}

func releaseResources(res ui.Resources, tex gpu.TextureHandle, img gpu.ImageHandle) {
	if res == nil {
		return
	}
	if tex.Valid() {
		res.DeleteTexture(tex)
	}
	if img.Valid() {
		res.DeleteImage(img)
	}
}

func (st *textureMountState) onFrame() {
	st.ingestFrame(true)
}

// ingestFrame drains pending frames strictly in order without ever holding
// st.mu across tb.ConsumeFrame, ui.Resources GPU calls, or frame.Release /
// OnRelease callbacks. Re-entrant calls coalesce via ingestAgain.
func (st *textureMountState) ingestFrame(notify bool) {
	st.mu.Lock()
	if st.disposed || st.tb == nil {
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
		if !st.ingestAgain || st.disposed || st.tb == nil {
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

func (st *textureMountState) ingestOne(notify bool) {
	st.mu.Lock()
	if st.disposed || st.tb == nil {
		st.mu.Unlock()
		return
	}
	tb := st.tb
	res := st.res
	prevKind := st.activeKind
	prevTex := st.texHandle
	prevImg := st.imgHandle
	prevImgW, prevImgH, prevImgFmt := st.imgW, st.imgH, st.imgFmt
	st.mu.Unlock()

	frame, ok := tb.ConsumeFrame()
	if !ok {
		return
	}
	if res == nil {
		frame.Release()
		return
	}

	var needsScopeRebuild bool

	switch frame.Kind {
	case engine.TextureFrameExternal:
		desc := frame.Desc
		if desc.OnRelease == nil && frame.OnRelease != nil {
			desc.OnRelease = frame.OnRelease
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
				// UpdateTexture invoked desc.OnRelease on error, while prevTex
				// remains registered until explicitly deleted. Clear st.texHandle
				// first so Dispose/bind never double-deletes prevTex.
				var toDelete gpu.TextureHandle
				st.mu.Lock()
				if st.texHandle == prevTex && st.res == res {
					st.texHandle = gpu.TextureHandle{}
					if st.activeKind == engine.TextureFrameExternal {
						st.activeKind = engine.TextureFrameNone
					}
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
			return
		}

		var staleImg gpu.ImageHandle
		var dropNew bool
		st.mu.Lock()
		if st.disposed || st.tb != tb || st.res != res {
			dropNew = true
		} else {
			if st.imgHandle.Valid() {
				staleImg = st.imgHandle
				st.imgHandle = gpu.ImageHandle{}
				st.imgW, st.imgH, st.imgFmt = 0, 0, 0
			}
			st.texHandle = nextHandle
			st.activeKind = engine.TextureFrameExternal
			needsScopeRebuild = true
		}
		st.mu.Unlock()

		if dropNew {
			res.DeleteTexture(nextHandle)
			return
		}
		if staleImg.Valid() {
			res.DeleteImage(staleImg)
		}

	case engine.TextureFramePixels:
		packed, okPack := st.packPixels(frame)
		if !okPack {
			frame.Release()
			return
		}

		// Zero-rebuild fast path: update existing GPU image bytes in place when
		// dimensions and pixel format match! Etch's UpdateImageBytes wakes the
		// owning surface directly with 0 UI rebuilds.
		if prevKind == engine.TextureFramePixels &&
			prevImg.Valid() &&
			prevImgW == frame.Width &&
			prevImgH == frame.Height &&
			prevImgFmt == frame.Format {
			err := res.UpdateImageBytes(prevImg, frame.Width, frame.Height, packed, frame.Format)
			frame.Release()
			if err == nil {
				if notify {
					st.cursor.Set(tb.Cursor())
				}
				return
			}
			var toDelete gpu.ImageHandle
			st.mu.Lock()
			if st.imgHandle == prevImg && st.res == res {
				st.imgHandle = gpu.ImageHandle{}
				st.imgW, st.imgH, st.imgFmt = 0, 0, 0
				if st.activeKind == engine.TextureFramePixels {
					st.activeKind = engine.TextureFrameNone
				}
				toDelete = prevImg
			}
			st.mu.Unlock()
			if toDelete.Valid() {
				res.DeleteImage(toDelete)
				if notify {
					st.frameGen.Update(func(n uint64) uint64 { return n + 1 })
				}
			}
			return
		}

		newH, err := res.UploadImageBytes(frame.Width, frame.Height, packed, frame.Format)
		frame.Release()
		if err != nil || !newH.Valid() {
			return
		}

		var staleImg gpu.ImageHandle
		var staleTex gpu.TextureHandle
		var dropNew bool
		st.mu.Lock()
		if st.disposed || st.tb != tb || st.res != res {
			dropNew = true
		} else {
			if st.imgHandle.Valid() {
				staleImg = st.imgHandle
			}
			if st.texHandle.Valid() {
				staleTex = st.texHandle
				st.texHandle = gpu.TextureHandle{}
			}
			st.imgHandle = newH
			st.imgW = frame.Width
			st.imgH = frame.Height
			st.imgFmt = frame.Format
			st.activeKind = engine.TextureFramePixels
			needsScopeRebuild = true
		}
		st.mu.Unlock()

		if dropNew {
			res.DeleteImage(newH)
			return
		}
		releaseResources(res, staleTex, staleImg)

	default:
		frame.Release()
		return
	}

	if notify {
		cur := tb.Cursor()
		if needsScopeRebuild {
			st.frameGen.Update(func(n uint64) uint64 { return n + 1 })
		}
		st.cursor.Set(cur)
	}
}

func (st *textureMountState) packPixels(frame engine.TextureFrame) ([]byte, bool) {
	if frame.Width <= 0 || frame.Height <= 0 {
		return nil, false
	}
	rowBytes := frame.Width * 4
	stride := frame.Stride
	if stride <= 0 {
		stride = rowBytes
	}
	if stride < rowBytes {
		return nil, false
	}
	needLen := (frame.Height-1)*stride + rowBytes
	if len(frame.Pixels) < needLen {
		return nil, false
	}
	tightLen := frame.Height * rowBytes
	if stride == rowBytes {
		return frame.Pixels[:tightLen], true
	}
	if cap(st.packBuf) < tightLen {
		st.packBuf = make([]byte, tightLen)
	}
	dst := st.packBuf[:tightLen]
	for y := range frame.Height {
		srcOff := y * stride
		dstOff := y * rowBytes
		copy(dst[dstOff:dstOff+rowBytes], frame.Pixels[srcOff:srcOff+rowBytes])
	}
	return dst, true
}

func (st *textureMountState) snapshot() textureSnapshot {
	st.mu.Lock()
	defer st.mu.Unlock()
	return textureSnapshot{
		kind:      st.activeKind,
		texHandle: st.texHandle,
		imgHandle: st.imgHandle,
	}
}

func (st *textureMountState) handleResize(w, h, scale float64) {
	if w <= 0 || h <= 0 {
		return
	}
	if scale <= 0 {
		scale = 1
	}
	st.mu.Lock()
	tb := st.tb
	if tb == nil || st.disposed || (st.lastW == w && st.lastH == h && st.lastScale == scale) {
		st.mu.Unlock()
		return
	}
	st.lastW, st.lastH, st.lastScale = w, h, scale
	st.mu.Unlock()

	tb.Resize(w, h, scale)
}

func (st *textureMountState) syncCursor(tb engine.TextureBackend) {
	if tb == nil {
		return
	}
	st.cursor.Set(tb.Cursor())
}

// Render mounts wv inside the current Etch layout tree.
//
//   - On macOS and Windows (or when RenderOptions.NativeHandle is provided),
//     Render mounts ui.NativeView so Etch punches a rounded transparent hole
//     under the surface while Etch popovers, menus, and overlay children paint
//     seamlessly on top.
//   - On Linux Wayland (WPE WebKit) or any engine.TextureBackend, Render mounts
//     a focusable input-forwarding container with an isolated inner ui.Scope
//     that renders zero-copy ui.Texture (DMA-BUF) or in-place ui.Image (CPU
//     fallback) frames with zero parent rebuilds.
//   - When wv is nil, closed, or unavailable, Render degrades gracefully to a
//     stretched Box running RenderOptions.Fallback.
func Render(c *ui.Ctx, wv *WebView, opts ...RenderOptions) ui.Node {
	var o RenderOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	// Always acquire use-slot in stable order across renders.
	texState := ui.Use[textureMountState](c)

	if o.NativeHandle != nil && !o.NativeHandle.IsDestroyed() {
		texState.detach()
		return ui.NativeView(c, o.NativeHandle)
	}

	if be := wv.liveBackend(); be != nil {
		if nv := be.NativeView(); nv != nil && !nv.IsDestroyed() {
			texState.detach()
			return ui.NativeView(c, nv)
		}
		if tb, ok := be.(engine.TextureBackend); ok {
			texState.bind(tb, c.Resources())
			scale := float64(c.Scale())
			if scale <= 0 {
				scale = 1
			}
			return ui.Box(c).
				AlignSelf(ui.AlignStretch).
				Focusable().
				OnFocus(func(bool) { tb.OnFocus(true) }).
				OnBlur(func() { tb.OnFocus(false) }).
				OnLayout(func(bounds, _ geom.RectF) {
					texState.handleResize(bounds.W, bounds.H, scale)
				}).
				Input(ui.Input{
					Opaque: true,
					OnPointerMove: func(ev *ui.InputEvent) {
						tb.OnPointerMove(float64(ev.LocalX), float64(ev.LocalY), ev.Buttons, ev.Mods)
						texState.syncCursor(tb)
					},
					OnPointerDown: func(ev *ui.InputEvent) {
						tb.OnPointerDown(float64(ev.LocalX), float64(ev.LocalY), ev.Button, ev.Clicks, ev.Mods)
						texState.syncCursor(tb)
					},
					OnPointerUp: func(ev *ui.InputEvent) {
						tb.OnPointerUp(float64(ev.LocalX), float64(ev.LocalY), ev.Button, ev.Mods)
						texState.syncCursor(tb)
					},
					OnPointerHover: func(entered bool, _ *ui.InputEvent) {
						if !entered {
							tb.OnPointerLeave()
						} else {
							texState.syncCursor(tb)
						}
					},
					OnScroll: func(ev *ui.InputEvent) {
						if tb.OnScroll(float64(ev.LocalX), float64(ev.LocalY), float64(ev.DX), float64(ev.DY), ev.Precise, ev.ScrollPhase, ev.Mods) {
							ev.StopPropagation()
							ev.PreventDefault()
						}
					},
					OnKeyDown: func(ev *ui.InputEvent) {
						tb.OnKeyDown(ev.Key, ev.PhysicalKey, ev.Code, ev.Mods, ev.Repeat)
					},
					OnKeyUp: func(ev *ui.InputEvent) {
						tb.OnKeyUp(ev.Key, ev.PhysicalKey, ev.Code, ev.Mods)
					},
					OnTextInput: func(ev *ui.InputEvent) {
						tb.OnTextInput(ev.Text)
					},
				}).
				Body(func() {
					ui.Scope(c, func(c *ui.Ctx) {
						_ = texState.frameGen.Get(c)
						cur := texState.cursor.Get(c)
						snap := texState.snapshot()
						switch snap.kind {
						case engine.TextureFrameExternal:
							if snap.texHandle.Valid() {
								ui.Texture(c, snap.texHandle, ui.TextureOpts{Fit: ui.ImageFitFill}).
									Fill().
									Cursor(cur)
								return
							}
						case engine.TextureFramePixels:
							if snap.imgHandle.Valid() {
								ui.Image(c, snap.imgHandle, ui.ImageOpts{Fit: ui.ImageFitFill}).
									Fill().
									Cursor(cur)
								return
							}
						}
						ui.Box(c).Fill().Cursor(cur)
					})
				})
		}
	}

	texState.detach()
	box := ui.Box(c).AlignSelf(ui.AlignStretch)
	if o.Fallback != nil {
		return box.Body(func() { o.Fallback(c) })
	}
	return box
}
