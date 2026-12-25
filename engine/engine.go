// Package engine wires platform-specific, CGO_ENABLED=0 system WebView engines
// (WKWebView on macOS, Edge WebView2 on Windows, WPE WebKit on Linux Wayland)
// to Etch's generic native-view and external-texture hosting primitives.
package engine

import (
	"ekesti.dev/etch"
	"ekesti.dev/etch/gfx/gpu"

	"ekesti.dev/etch-webview/protocol"
)

// Backend is a live platform WebView instance bound to an Etch window.
//
// On macOS and Windows, NativeView returns a host-managed *etch.NativeView
// mounted underneath the Etch surface via ui.NativeView. On Linux Wayland
// (WPE WebKit), NativeView is nil and TextureSource supplies zero-copy DMA-BUF
// frames rendered via ui.Texture.
type Backend interface {
	protocol.Page

	// NativeView returns the underlying *etch.NativeView on platforms that
	// composite under Etch's surface (macOS, Windows), or nil on texture-based
	// backends (Linux Wayland).
	NativeView() *etch.NativeView

	// TextureDesc returns the latest external GPU texture descriptor for
	// texture-backed engines (e.g. Linux WPE WebKit DMA-BUF), or (zero, false)
	// on native-view backends.
	TextureDesc() (gpu.ExternalTextureDesc, bool)
}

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
