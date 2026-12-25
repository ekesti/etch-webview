// Package view provides the Etch UI WebView component, mounting either an
// under-surface native view (ui.NativeView on macOS/Windows) or a zero-copy
// external texture / CPU pixel buffer (ui.Texture / ui.Image on Linux Wayland
// WPE WebKit) with narrow-scope updates, full input forwarding, and fallback UI.
package view

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"slices"
	"sync"
	"time"

	"ekesti.dev/etch"

	"ekesti.dev/etch-webview/bridge"
	"ekesti.dev/etch-webview/engine"
	"ekesti.dev/etch-webview/protocol"
)

const defaultSnapshotTimeout = 3 * time.Second

// Options configures WebView creation.
type Options struct {
	protocol.Options
	protocol.Callbacks

	// InitBridge, if non-nil, is called with the WebView's newly created
	// *bridge.Bridge before the platform engine starts initial URL or HTML
	// navigation. Register bridge.BindFunc and bridge.OnEvent handlers here so
	// fast custom-scheme loads (e.g. embed.FS) never race startup JS -> Go RPCs.
	InitBridge func(*bridge.Bridge)
}

// WebView owns a live platform engine.Backend and its authenticated JS <-> Go
// bridge. All methods are safe to call from any goroutine. WebView implements
// io.Closer so ui.Use disposes it automatically when its owning scope unmounts.
type WebView struct {
	mu           sync.RWMutex
	backend      engine.Backend
	bridge       *bridge.Bridge
	ctx          context.Context
	cancel       context.CancelFunc
	offWinClosed func()
	closed       bool
}

// New creates a WebView bound to win using the current platform's system engine.
func New(win *etch.Window, opts Options) (*WebView, error) {
	wv, err := newWebView(opts, func(po protocol.Options, cb protocol.Callbacks) (engine.Backend, error) {
		return engine.New(win, po, cb)
	})
	if err != nil {
		return nil, err
	}
	if win != nil {
		off := win.OnClosed(func() { _ = wv.Close() })
		wv.mu.Lock()
		if wv.closed {
			wv.mu.Unlock()
			if off != nil {
				off()
			}
		} else {
			wv.offWinClosed = off
			wv.mu.Unlock()
		}
	}
	return wv, nil
}

// NewHeadless creates a windowless offscreen WebView on platforms that support
// headless texture rendering (such as Linux WPE WebKit).
func NewHeadless(opts Options) (*WebView, error) {
	return newWebView(opts, engine.NewHeadless)
}

func newWebView(opts Options, create func(protocol.Options, protocol.Callbacks) (engine.Backend, error)) (*WebView, error) {
	if opts.BackgroundColor != "" && !opts.Transparent {
		if _, err := protocol.ParseBackground(opts.BackgroundColor); err != nil {
			return nil, err
		}
	}
	for i := range opts.Schemes {
		if opts.Schemes[i].Scheme == "" {
			continue
		}
		if _, err := protocol.ValidateScheme(opts.Schemes[i].Scheme); err != nil {
			return nil, err
		}
	}

	trusted := deriveTrustedOrigins(opts.Options)
	ctx, cancel := context.WithCancel(context.Background())

	wv := &WebView{
		ctx:    ctx,
		cancel: cancel,
	}

	br, err := bridge.New(bridge.Config{
		TrustedOrigins: trusted,
		SendJS: func(js string) error {
			return wv.Eval(js)
		},
	})
	if err != nil {
		cancel()
		return nil, err
	}
	wv.bridge = br

	// Invoke InitBridge before engine creation starts loading URL/HTML so
	// handlers are registered ahead of the very first JS -> Go message.
	if opts.InitBridge != nil {
		initOK := false
		defer func() {
			if !initOK {
				cancel()
				_ = br.Close()
			}
		}()
		opts.InitBridge(br)
		initOK = true
	}

	// readyCh closes once wv.backend is assigned (or on creation failure via ctx)
	// so an ultra-fast embed.FS JS -> Go RPC arriving before create() returns
	// never observes a nil backend when sending its reply via wv.Eval.
	readyCh := make(chan struct{})

	userCB := opts.Callbacks
	engineOpts := opts.Options
	engineOpts.TrustedOrigins = trusted
	engineOpts.UserScripts = append([]protocol.UserScript{{
		Source:        br.InitScript(),
		InjectionTime: protocol.InjectDocumentStart,
		AllFrames:     false,
		Internal:      true,
	}}, opts.UserScripts...)

	engineCB := userCB
	engineCB.OnMessage = func(ev protocol.MessageEvent) {
		if br.HasSecretPrefix(ev.Body) {
			go func() {
				select {
				case <-readyCh:
				case <-ctx.Done():
					return
				}
				_ = br.HandleRawMessage(ctx, ev)
			}()
			return
		}
		if userCB.OnMessage != nil {
			userCB.OnMessage(ev)
		}
	}
	engineCB.OnClosed = func() {
		wv.markBackendClosed()
		if userCB.OnClosed != nil {
			userCB.OnClosed()
		}
	}

	be, err := create(engineOpts, engineCB)
	if err != nil {
		cancel()
		close(readyCh)
		_ = br.Close()
		return nil, err
	}

	wv.mu.Lock()
	if wv.closed {
		wv.mu.Unlock()
		close(readyCh)
		_ = be.Close()
		return nil, protocol.ErrClosed
	}
	wv.backend = be
	wv.mu.Unlock()
	close(readyCh)
	wv.attachSnapshotter()
	return wv, nil
}

// deriveTrustedOrigins returns opts.TrustedOrigins when explicitly configured;
// otherwise it derives defaults from opts.URL, opts.BaseURL, and opts.Schemes.
// Inline HTML with no URL/BaseURL/Schemes returns nil so opaque ("null") origins
// work while remaining protected by the per-view cryptographic bridge secret.
func deriveTrustedOrigins(opts protocol.Options) []string {
	if len(opts.TrustedOrigins) > 0 {
		return slices.Clone(opts.TrustedOrigins)
	}
	var out []string
	add := func(o string) {
		if o == "" || o == protocol.OpaqueOrigin {
			return
		}
		if !slices.Contains(out, o) {
			out = append(out, o)
		}
	}
	if opts.URL != "" {
		add(protocol.OriginOf(opts.URL))
	}
	if opts.BaseURL != "" {
		add(protocol.OriginOf(opts.BaseURL))
	}
	for _, sh := range opts.Schemes {
		if sc, err := protocol.ValidateScheme(sh.Scheme); err == nil {
			add(sc + "://*")
		}
	}
	return out
}

// NewWithBackend constructs a WebView around a custom or mock engine.Backend.
func NewWithBackend(be engine.Backend, br *bridge.Bridge) *WebView {
	ctx, cancel := context.WithCancel(context.Background())
	wv := &WebView{
		backend: be,
		bridge:  br,
		ctx:     ctx,
		cancel:  cancel,
	}
	wv.attachSnapshotter()
	return wv
}

// attachSnapshotter registers an automatic etch.NativeViewSnapshotter on the
// backend's *etch.NativeView (when present) so Window.Capture() and
// `etch ctl screenshot` seamlessly composite live WebView pixels under Etch UI.
func (w *WebView) attachSnapshotter() {
	nv := w.NativeView()
	if nv == nil || nv.IsDestroyed() {
		return
	}
	nv.SetSnapshotter(func(ctx context.Context) (image.Image, error) {
		if w.IsClosed() {
			return nil, protocol.ErrClosed
		}
		if ctx == nil {
			ctx = context.Background()
		}
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, defaultSnapshotTimeout)
			defer cancel()
		}
		raw, err := w.CapturePNG(ctx)
		if err != nil {
			return nil, err
		}
		if len(raw) == 0 {
			return nil, nil
		}
		return png.Decode(bytes.NewReader(raw))
	})
}

// Bridge returns the WebView's JS <-> Go RPC and event bridge.
func (w *WebView) Bridge() *bridge.Bridge {
	if w == nil {
		return nil
	}
	return w.bridge
}

// Page returns the underlying protocol.Page control surface, or nil if closed.
func (w *WebView) Page() protocol.Page {
	be := w.liveBackend()
	if be == nil {
		return nil
	}
	return be
}

// NativeView returns the underlying *etch.NativeView on native-view backends
// (macOS/Windows), or nil on texture-backed backends or when closed.
func (w *WebView) NativeView() *etch.NativeView {
	be := w.liveBackend()
	if be == nil {
		return nil
	}
	return be.NativeView()
}

func (w *WebView) liveBackend() engine.Backend {
	if w == nil {
		return nil
	}
	w.mu.RLock()
	if w.closed || w.backend == nil {
		w.mu.RUnlock()
		return nil
	}
	be := w.backend
	w.mu.RUnlock()
	if be.IsClosed() {
		return nil
	}
	return be
}

func (w *WebView) markBackendClosed() {
	if w == nil {
		return
	}
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	be := w.backend
	cancel := w.cancel
	br := w.bridge
	offWin := w.offWinClosed
	w.offWinClosed = nil
	w.backend = nil
	w.mu.Unlock()

	if be != nil {
		if nv := be.NativeView(); nv != nil && !nv.IsDestroyed() {
			nv.SetSnapshotter(nil)
		}
	}
	if offWin != nil {
		offWin()
	}
	if cancel != nil {
		cancel()
	}
	if br != nil {
		_ = br.Close()
	}
}

// LoadURL navigates the WebView to url.
func (w *WebView) LoadURL(url string) error {
	p := w.Page()
	if p == nil {
		return protocol.ErrClosed
	}
	return p.LoadURL(url)
}

// LoadHTML loads inline HTML markup with an optional baseURL.
func (w *WebView) LoadHTML(html, baseURL string) error {
	p := w.Page()
	if p == nil {
		return protocol.ErrClosed
	}
	return p.LoadHTML(html, baseURL)
}

// Reload reloads the current document.
func (w *WebView) Reload(ignoreCache bool) error {
	p := w.Page()
	if p == nil {
		return protocol.ErrClosed
	}
	return p.Reload(ignoreCache)
}

// StopLoading cancels any in-progress navigation.
func (w *WebView) StopLoading() error {
	p := w.Page()
	if p == nil {
		return protocol.ErrClosed
	}
	return p.StopLoading()
}

// GoBack navigates one entry backward in session history.
func (w *WebView) GoBack() error {
	p := w.Page()
	if p == nil {
		return protocol.ErrClosed
	}
	return p.GoBack()
}

// GoForward navigates one entry forward in session history.
func (w *WebView) GoForward() error {
	p := w.Page()
	if p == nil {
		return protocol.ErrClosed
	}
	return p.GoForward()
}

// CanGoBack reports whether backward navigation is available.
func (w *WebView) CanGoBack() bool {
	p := w.Page()
	return p != nil && p.CanGoBack()
}

// CanGoForward reports whether forward navigation is available.
func (w *WebView) CanGoForward() bool {
	p := w.Page()
	return p != nil && p.CanGoForward()
}

// URL returns the current committed URL, or empty string when closed.
func (w *WebView) URL() string {
	p := w.Page()
	if p == nil {
		return ""
	}
	return p.URL()
}

// Title returns the current document title, or empty string when closed.
func (w *WebView) Title() string {
	p := w.Page()
	if p == nil {
		return ""
	}
	return p.Title()
}

// IsLoading reports whether the WebView is currently loading a page.
func (w *WebView) IsLoading() bool {
	p := w.Page()
	return p != nil && p.IsLoading()
}

// Eval evaluates JavaScript inside the active page without waiting for a result.
func (w *WebView) Eval(js string) error {
	p := w.Page()
	if p == nil {
		return protocol.ErrClosed
	}
	return p.Eval(js)
}

// EvalResult evaluates JavaScript inside the active page and returns its
// JSON-encoded result string.
func (w *WebView) EvalResult(ctx context.Context, js string) (string, error) {
	p := w.Page()
	if p == nil {
		return "", protocol.ErrClosed
	}
	return p.EvalResult(ctx, js)
}

// SetUserScripts replaces caller-provided user scripts while preserving the
// internal bridge bootstrap script.
func (w *WebView) SetUserScripts(scripts []protocol.UserScript) error {
	p := w.Page()
	if p == nil {
		return protocol.ErrClosed
	}
	return p.SetUserScripts(scripts)
}

// SetBackgroundColor updates the WebView fill color.
func (w *WebView) SetBackgroundColor(color string) error {
	p := w.Page()
	if p == nil {
		return protocol.ErrClosed
	}
	if color != "" {
		if _, err := protocol.ParseBackground(color); err != nil {
			return err
		}
	}
	return p.SetBackgroundColor(color)
}

// SetZoom sets the page zoom factor (e.g. 1.0 for 100%).
func (w *WebView) SetZoom(factor float64) error {
	p := w.Page()
	if p == nil {
		return protocol.ErrClosed
	}
	return p.SetZoom(factor)
}

// Zoom returns the current page zoom factor (1.0 when closed).
func (w *WebView) Zoom() float64 {
	p := w.Page()
	if p == nil {
		return 1.0
	}
	return p.Zoom()
}

// SetMuted mutes or unmutes media playback in the WebView.
func (w *WebView) SetMuted(muted bool) error {
	p := w.Page()
	if p == nil {
		return protocol.ErrClosed
	}
	return p.SetMuted(muted)
}

// IsMuted reports whether WebView audio is muted.
func (w *WebView) IsMuted() bool {
	p := w.Page()
	return p != nil && p.IsMuted()
}

// OpenDevTools opens the engine's developer tools / Web Inspector.
func (w *WebView) OpenDevTools() error {
	p := w.Page()
	if p == nil {
		return protocol.ErrClosed
	}
	return p.OpenDevTools()
}

// CloseDevTools closes developer tools when supported by the platform engine.
func (w *WebView) CloseDevTools() error {
	p := w.Page()
	if p == nil {
		return protocol.ErrClosed
	}
	return p.CloseDevTools()
}

// IsDevToolsOpen reports whether developer tools are currently open.
func (w *WebView) IsDevToolsOpen() bool {
	p := w.Page()
	return p != nil && p.IsDevToolsOpen()
}

// CapturePNG captures the visible WebView viewport as PNG bytes.
func (w *WebView) CapturePNG(ctx context.Context) ([]byte, error) {
	p := w.Page()
	if p == nil {
		return nil, protocol.ErrClosed
	}
	return p.CapturePNG(ctx)
}

// ClearBrowsingData clears cookies, cache, and site storage for this WebView.
func (w *WebView) ClearBrowsingData(ctx context.Context) error {
	p := w.Page()
	if p == nil {
		return protocol.ErrClosed
	}
	return p.ClearBrowsingData(ctx)
}

// Focus gives keyboard focus to the WebView.
func (w *WebView) Focus() {
	if p := w.Page(); p != nil {
		p.Focus()
	}
}

// Blur removes keyboard focus from the WebView.
func (w *WebView) Blur() {
	if p := w.Page(); p != nil {
		p.Blur()
	}
}

// IsClosed reports whether the WebView has been closed.
func (w *WebView) IsClosed() bool {
	return w.liveBackend() == nil
}

// Close releases the bridge, cancels in-flight RPC handler contexts, and closes
// the platform WebView backend. Safe to call multiple times.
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
	be, br, cancel, offWin := w.backend, w.bridge, w.cancel, w.offWinClosed
	w.offWinClosed = nil
	w.backend = nil
	w.mu.Unlock()

	if offWin != nil {
		offWin()
	}
	if cancel != nil {
		cancel()
	}
	if be != nil {
		if nv := be.NativeView(); nv != nil && !nv.IsDestroyed() {
			nv.SetSnapshotter(nil)
		}
	}
	if tb, ok := be.(engine.TextureBackend); ok {
		tb.SetOnFrame(nil)
	}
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
