// Package protocol defines platform-agnostic WebView options, lifecycle
// callbacks, custom URI scheme contracts, runtime probes, and backend
// interfaces. It depends only on the Go standard library.
package protocol

import (
	"context"
	"errors"
	"net/http"
)

var (
	// ErrRuntimeUnavailable indicates the system WebView runtime (e.g.
	// Microsoft Edge WebView2 on Windows or WPE WebKit on Linux) is not
	// installed or could not be loaded.
	ErrRuntimeUnavailable = errors.New("etch-webview: system webview runtime unavailable")

	// ErrUnsupported indicates the current platform or backend does not
	// support this WebView operation.
	ErrUnsupported = errors.New("etch-webview: operation unsupported on this platform")

	// ErrClosed indicates the WebView or its host window has been closed.
	ErrClosed = errors.New("etch-webview: webview closed")

	// ErrUntrustedOrigin indicates a script message originated from an origin
	// not permitted by Options.TrustedOrigins.
	ErrUntrustedOrigin = errors.New("etch-webview: untrusted origin")
)

// InjectionTime controls when a UserScript executes in a document's lifecycle.
type InjectionTime uint8

const (
	// InjectDocumentStart runs before the document parses or executes scripts.
	InjectDocumentStart InjectionTime = iota
	// InjectDocumentEnd runs after the DOM finishes loading.
	InjectDocumentEnd
)

// UserScript is a JavaScript snippet injected into every matching document.
type UserScript struct {
	Source        string
	InjectionTime InjectionTime
	AllFrames     bool
}

// SchemeHandler maps a custom URI scheme (e.g. "app") to an in-process
// http.Handler without opening a local network socket.
type SchemeHandler struct {
	Scheme  string
	Handler http.Handler
}

// Options configures a WebView instance.
type Options struct {
	// URL is loaded immediately after creation unless HTML is set.
	URL string
	// HTML loads inline markup directly with optional BaseURL.
	HTML    string
	BaseURL string

	// Transparent lets Etch content painted under the WebView show through
	// transparent areas of the page.
	Transparent bool
	// BackgroundColor fills the WebView before the page paints (CSS hex/rgba).
	BackgroundColor string
	// DevTools enables browser developer tools when supported.
	DevTools bool
	// UserAgent overrides the default engine User-Agent string when non-empty.
	UserAgent string
	// ScrollToContainer forwards wheel/trackpad scrolling to the enclosing
	// Etch scroll container rather than scrolling the page.
	ScrollToContainer bool

	// TrustedOrigins restricts bidirectional bridge RPC messages to matching
	// origins (e.g. "app://localhost", "https://example.com"). Empty allows
	// only the initial custom scheme / same-origin document.
	TrustedOrigins []string
	// UserScripts are injected into documents loaded in this WebView.
	UserScripts []UserScript
	// Schemes registers custom URI schemes served in-process via http.Handler.
	Schemes []SchemeHandler

	// DataDir configures persistent storage (cookies, localStorage, cache).
	// Ignored when Ephemeral is true.
	DataDir string
	// Ephemeral uses an in-memory, non-persistent storage session.
	Ephemeral bool
}

// LoadState reports page navigation progress.
type LoadState uint8

const (
	LoadStarted LoadState = iota
	LoadCommitted
	LoadFinished
	LoadFailed
)

// NavigationDecision determines whether a pending navigation proceeds.
type NavigationDecision uint8

const (
	NavigationAllow NavigationDecision = iota
	NavigationCancel
)

// NavigationEvent describes a top-level or subframe navigation request.
type NavigationEvent struct {
	URL           string
	IsMainFrame   bool
	UserInitiated bool
}

// NewWindowEvent describes a target="_blank" or window.open request.
type NewWindowEvent struct {
	URL           string
	UserInitiated bool
}

// LoadEvent reports a navigation lifecycle transition.
type LoadEvent struct {
	State LoadState
	URL   string
	Err   error
}

// MessageEvent carries a raw string message posted from page JavaScript.
type MessageEvent struct {
	Origin string
	Body   string
}

// Callbacks receives asynchronous notifications from a WebView backend.
type Callbacks struct {
	OnNavigation   func(NavigationEvent) NavigationDecision
	OnNewWindow    func(NewWindowEvent)
	OnTitleChanged func(title string)
	OnLoadChanged  func(LoadEvent)
	OnMessage      func(MessageEvent)
	OnClosed       func()
}

// RuntimeInfo describes the system WebView engine available on the current OS.
type RuntimeInfo struct {
	Engine      string // e.g. "WKWebView", "WebView2", "WPEWebKit"
	Version     string
	Available   bool
	InlineMode  string // "native-view" or "external-texture"
	InstallHint string
}

// Page is the platform-agnostic control surface implemented by every OS
// WebView engine. All methods must be safe to call from any goroutine.
type Page interface {
	LoadURL(url string) error
	LoadHTML(html, baseURL string) error
	Reload(ignoreCache bool) error
	StopLoading() error

	GoBack() error
	GoForward() error
	CanGoBack() bool
	CanGoForward() bool

	URL() string
	Title() string
	IsLoading() bool

	Eval(js string) error
	EvalResult(ctx context.Context, js string) (string, error)
	SetUserScripts(scripts []UserScript) error

	SetZoom(factor float64) error
	Zoom() float64
	SetMuted(muted bool) error
	IsMuted() bool

	OpenDevTools() error
	CloseDevTools() error
	CapturePNG(ctx context.Context) ([]byte, error)

	Focus()
	Blur()
	Close() error
	IsClosed() bool
}
