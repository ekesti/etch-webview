// Package engine wires platform-specific, CGO_ENABLED=0 system WebView engines
// (WKWebView on macOS, Edge WebView2 on Windows, WPE WebKit on Linux Wayland)
// to Etch's generic native-view and external-texture hosting primitives.
package engine

import (
	"ekesti.dev/etch"
	"ekesti.dev/etch/gfx/gpu"
	"ekesti.dev/etch/sys/input"

	"ekesti.dev/etch-webview/protocol"
)

// Backend is a live platform WebView instance bound to an Etch window (or
// running headlessly via NewHeadless on texture-backed platforms).
//
// On macOS and Windows, NativeView returns a host-managed *etch.NativeView
// mounted underneath the Etch surface via ui.NativeView.
//
// On Linux Wayland (WPE WebKit), NativeView returns nil and the Backend also
// implements TextureBackend to supply zero-copy DMA-BUF or CPU pixel frames
// and receive forwarded Etch UI input.
type Backend interface {
	protocol.Page

	// NativeView returns the underlying *etch.NativeView on platforms that
	// composite under Etch's surface (macOS, Windows), or nil on texture-based
	// backends (Linux Wayland).
	NativeView() *etch.NativeView
}

// TextureFrameKind identifies how a TextureFrame carries rendered pixel data.
type TextureFrameKind uint8

const (
	// TextureFrameNone indicates no valid frame payload.
	TextureFrameNone TextureFrameKind = iota
	// TextureFrameExternal carries a zero-copy GPU external texture descriptor
	// in TextureFrame.Desc (e.g. Linux DMA-BUF or ExternalHandleSoftwareBuffer)
	// registered via ui.Resources.RegisterTexture / UpdateTexture.
	TextureFrameExternal
	// TextureFramePixels carries premultiplied RGBA8 or BGRA8 CPU pixel rows in
	// TextureFrame.Pixels uploaded via ui.Resources.UploadImageBytes /
	// UpdateImageBytes (enabling zero-rebuild in-place frame updates when
	// dimensions and format are unchanged).
	TextureFramePixels
)

// TextureFrame carries a single rendered WebView frame returned by
// TextureBackend.ConsumeFrame.
type TextureFrame struct {
	Kind TextureFrameKind

	// Desc carries the external texture descriptor when
	// Kind == TextureFrameExternal. When registered with ui.Resources, Etch
	// takes ownership of Desc.OnRelease and invokes it strictly after in-flight
	// GPU frames referencing this generation have retired (or on Delete/Close).
	// If the consumer discards the frame without registering it, the consumer
	// MUST call Release().
	Desc gpu.ExternalTextureDesc

	// Width, Height, Stride, Format, and Pixels carry CPU pixel bytes when
	// Kind == TextureFramePixels. Pixels must contain premultiplied RGBA8 or
	// BGRA8 rows (Stride == 0 defaults to Width*4).
	Width  int
	Height int
	Stride int
	Format gpu.TextureFormat
	Pixels []byte

	// Scale is the device pixel ratio at which this frame was rasterized.
	Scale float64

	// OnRelease is invoked once a TextureFramePixels buffer has been copied or
	// dropped (or as a fallback for TextureFrameExternal if Desc.OnRelease is nil).
	OnRelease func()
}

// ExternalTextureFrame constructs a zero-copy external texture frame.
func ExternalTextureFrame(desc gpu.ExternalTextureDesc, scale float64) TextureFrame {
	return TextureFrame{
		Kind:  TextureFrameExternal,
		Desc:  desc,
		Scale: scale,
	}
}

// PixelTextureFrame constructs a premultiplied CPU pixel fallback frame.
func PixelTextureFrame(w, h, stride int, format gpu.TextureFormat, pixels []byte, scale float64, onRelease func()) TextureFrame {
	if stride <= 0 {
		stride = w * 4
	}
	return TextureFrame{
		Kind:      TextureFramePixels,
		Width:     w,
		Height:    h,
		Stride:    stride,
		Format:    format,
		Pixels:    pixels,
		Scale:     scale,
		OnRelease: onRelease,
	}
}

// Release invokes any pending release callback on f at most once. Call Release
// when discarding a consumed frame without passing f.Desc to ui.Resources, or
// immediately after copying f.Pixels on a TextureFramePixels frame.
func (f *TextureFrame) Release() {
	if f == nil {
		return
	}
	if fn := f.Desc.OnRelease; fn != nil {
		f.Desc.OnRelease = nil
		fn()
	}
	if fn := f.OnRelease; fn != nil {
		f.OnRelease = nil
		fn()
	}
}

// TextureBackend is optionally implemented by texture-backed WebView engines
// (such as Linux Wayland WPE WebKit) whose Backend.NativeView() returns nil.
// All methods MUST be safe to call from any goroutine.
type TextureBackend interface {
	// Resize updates the WebView viewport size in logical DIPs and display
	// scale factor (e.g. 1.0, 2.0). Redundant identical sizes should be coalesced.
	Resize(w, h, scale float64)

	// SetOnFrame registers a wakeup callback invoked when a new frame is ready
	// for ConsumeFrame. Pass nil to unregister. The callback may run on a
	// background engine thread and must not block.
	SetOnFrame(fn func())

	// ConsumeFrame pops the latest available frame, or returns (zero, false) if
	// no new frame has arrived since the previous ConsumeFrame call.
	ConsumeFrame() (TextureFrame, bool)

	// Input forwarding from Etch UI. Coordinates (x, y) are logical DIPs
	// relative to the WebView content box.
	OnPointerMove(x, y float64, buttons uint8, mods input.Modifiers)
	OnPointerDown(x, y float64, button, clicks int, mods input.Modifiers)
	OnPointerUp(x, y float64, button int, mods input.Modifiers)
	OnPointerLeave()
	// OnScroll forwards wheel/trackpad scrolling and reports whether the
	// WebView consumed the event. When Options.ScrollToContainer is true,
	// OnScroll returns false so enclosing Etch scroll containers scroll instead.
	OnScroll(x, y, dx, dy float64, precise bool, phase input.ScrollPhase, mods input.Modifiers) bool
	OnKeyDown(key, physical input.Key, code input.KeyCode, mods input.Modifiers, repeat bool)
	OnKeyUp(key, physical input.Key, code input.KeyCode, mods input.Modifiers)
	OnTextInput(text string)
	OnFocus(focused bool)

	// Cursor returns the pointer shape requested by the page under the pointer.
	Cursor() input.Cursor
}

// CompositionBackend is optionally implemented by texture-backed WebView engines
// (such as Linux Wayland WPE WebKit) to support inline IME preedit composition
// alongside TextureBackend.OnTextInput.
//
// All offsets (caret, selStart, selEnd) are Unicode rune offsets within text.
// Calling TextureBackend.OnTextInput while a composition is active commits the
// text and ends the active composition.
// All methods MUST be safe to call from any goroutine.
type CompositionBackend interface {
	// OnComposition starts or updates the active IME preedit (marked) text and
	// cursor / clause selection range (in rune offsets within text).
	// An empty text clears any active composition (equivalent to ClearComposition).
	OnComposition(text string, caret, selStart, selEnd int)

	// ClearComposition cancels or clears any active IME preedit composition
	// without committing text (for example on Escape, cancel, or focus loss).
	ClearComposition()
}

// newHeadlessPlatformHook may be registered by OS engine init() functions
// (e.g. Linux WPE WebKit) to enable windowless offscreen WebView creation.
var newHeadlessPlatformHook func(opts protocol.Options, cb protocol.Callbacks) (Backend, error)

// Probe inspects the current host OS and reports whether a system WebView
// engine is available.
func Probe() protocol.RuntimeInfo {
	return probePlatform()
}

// New creates a platform WebView backend bound to win.
func New(win *etch.Window, opts protocol.Options, cb protocol.Callbacks) (Backend, error) {
	if win == nil || win.IsDestroyed() {
		return nil, protocol.ErrClosed
	}
	return newPlatform(win, opts, cb)
}

// NewHeadless creates a windowless offscreen WebView backend on platforms that
// support headless texture rendering (such as Linux WPE WebKit). On platforms
// requiring a host window, it returns protocol.ErrUnsupported.
func NewHeadless(opts protocol.Options, cb protocol.Callbacks) (Backend, error) {
	if newHeadlessPlatformHook == nil {
		return nil, protocol.ErrUnsupported
	}
	return newHeadlessPlatformHook(opts, cb)
}
