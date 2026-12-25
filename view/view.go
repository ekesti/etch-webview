// Package view provides the Etch UI WebView component, mounting either an
// under-surface native view (ui.NativeView) or a zero-copy external texture
// (ui.Texture) with customizable fallback rendering.
package view

import (
	"context"
	"sync"

	"ekesti.dev/etch"
	"ekesti.dev/etch/gfx/gpu"
	"ekesti.dev/etch/ui"

	"ekesti.dev/etch-webview/bridge"
	"ekesti.dev/etch-webview/engine"
	"ekesti.dev/etch-webview/protocol"
)

// Options configures WebView creation.
type Options struct {
	protocol.Options
	protocol.Callbacks
}

// RenderOptions configures how Render mounts a WebView inside an Etch UI tree.
type RenderOptions struct {
	// NativeHandle overrides the ui.NativeViewHandle mounted for tests
	// (e.g. *uitest.MockNativeView) when WebView is backed by a test double.
	NativeHandle ui.NativeViewHandle
	// Fallback renders inside the stretched container when the WebView is nil,
	// closed, or unavailable on the current platform.
	Fallback func(c *ui.Ctx)
}

// WebView owns a live platform engine.Backend and its JS <-> Go bridge.
// Safe to pass across goroutines; implements io.Closer for ui.Use cleanup.
type WebView struct {
	mu      sync.RWMutex
	backend engine.Backend
	bridge  *bridge.Bridge
	closed  bool
}

// New creates a WebView bound to win using the current platform's system engine.
func New(win *etch.Window, opts Options) (*WebView, error) {
	var b *bridge.Bridge
	var wv *WebView

	br, err := bridge.New(bridge.Config{
		TrustedOrigins: opts.TrustedOrigins,
		SendJS: func(js string) error {
			if wv == nil {
				return protocol.ErrClosed
			}
			return wv.Eval(js)
		},
	})
	if err != nil {
		return nil, err
	}
	b = br

	userCB := opts.Callbacks
	opts.UserScripts = append([]protocol.UserScript{{
		Source:        b.InitScript(),
		InjectionTime: protocol.InjectDocumentStart,
	}}, opts.UserScripts...)
	opts.Callbacks.OnMessage = func(ev protocol.MessageEvent) {
		if err := b.HandleRawMessage(context.Background(), ev); err == nil {
			return
		}
		if userCB.OnMessage != nil {
			userCB.OnMessage(ev)
		}
	}

	be, err := engine.New(win, opts.Options, opts.Callbacks)
	if err != nil {
		_ = b.Close()
		return nil, err
	}
	wv = &WebView{backend: be, bridge: b}
	return wv, nil
}

// NewWithBackend constructs a WebView around a custom or mock engine.Backend.
func NewWithBackend(be engine.Backend, br *bridge.Bridge) *WebView {
	return &WebView{backend: be, bridge: br}
}

// Bridge returns the WebView's JS <-> Go RPC/event bridge.
func (w *WebView) Bridge() *bridge.Bridge {
	if w == nil {
		return nil
	}
	return w.bridge
}

// Page returns the underlying protocol.Page control surface, or nil if closed.
func (w *WebView) Page() protocol.Page {
	if w == nil {
		return nil
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.closed {
		return nil
	}
	return w.backend
}

// Eval evaluates JavaScript inside the active page.
func (w *WebView) Eval(js string) error {
	p := w.Page()
	if p == nil {
		return protocol.ErrClosed
	}
	return p.Eval(js)
}

// IsClosed reports whether the WebView has been closed.
func (w *WebView) IsClosed() bool {
	if w == nil {
		return true
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.closed || w.backend == nil || w.backend.IsClosed()
}

// Close releases the bridge and platform WebView resources.
func (w *WebView) Close() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	be, br := w.backend, w.bridge
	w.backend = nil
	w.mu.Unlock()

	var firstErr error
	if br != nil {
		firstErr = br.Close()
	}
	if be != nil {
		if err := be.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

type textureState struct {
	handle gpu.TextureHandle
}

// Render mounts wv inside the current Etch layout tree.
//
// When wv exposes an *etch.NativeView (macOS/Windows) or RenderOptions.NativeHandle
// is provided, Render mounts ui.NativeView so Etch punches a rounded transparent
// hole under the surface. When wv exposes an external DMA-BUF texture (Linux
// Wayland WPE WebKit), Render registers/updates it and mounts ui.Texture. When
// wv is nil or closed, Render degrades to a stretched Box running Fallback.
func Render(c *ui.Ctx, wv *WebView, opts ...RenderOptions) ui.Node {
	var o RenderOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	texState := ui.Use[textureState](c)

	if o.NativeHandle != nil && !o.NativeHandle.IsDestroyed() {
		return ui.NativeView(c, o.NativeHandle)
	}
	if wv != nil && !wv.IsClosed() {
		wv.mu.RLock()
		be := wv.backend
		wv.mu.RUnlock()
		if be != nil {
			if nv := be.NativeView(); nv != nil && !nv.IsDestroyed() {
				return ui.NativeView(c, nv)
			}
			if tb, ok := be.(engine.TextureBackend); ok {
				if frame, hasFrame := tb.ConsumeFrame(); hasFrame {
					if frame.Kind == engine.TextureFrameExternal {
						res := c.Resources()
						if res != nil {
							if !texState.handle.Valid() {
								if h, err := res.RegisterTexture(frame.Desc); err == nil {
									texState.handle = h
								}
							} else if h, err := res.UpdateTexture(texState.handle, frame.Desc); err == nil {
								texState.handle = h
							}
						} else {
							frame.Release()
						}
					} else {
						frame.Release()
					}
				}
				if texState.handle.Valid() {
					return ui.Texture(c, texState.handle).AlignSelf(ui.AlignStretch)
				}
			}
		}
	}

	box := ui.Box(c).AlignSelf(ui.AlignStretch)
	if o.Fallback != nil {
		return box.Body(func() { o.Fallback(c) })
	}
	return box
}
