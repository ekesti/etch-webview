// Package protocol defines platform-agnostic WebView options, lifecycle
// callbacks, CSS color parsing, RFC 6454 origin matching, in-process custom
// URI scheme HTTP serving, JavaScript evaluation framing, runtime probes, and
// the core Page interface. It depends only on the Go standard library.
package protocol

import (
	"context"
	"errors"
	"net/http"
	"slices"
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
	// not permitted by Options.TrustedOrigins or failed secret verification.
	ErrUntrustedOrigin = errors.New("etch-webview: untrusted origin")

	// ErrInvalidColor indicates a CSS color string could not be parsed.
	ErrInvalidColor = errors.New("etch-webview: invalid color")

	// ErrInvalidScheme indicates a custom URI scheme name is malformed or reserved.
	ErrInvalidScheme = errors.New("etch-webview: invalid custom scheme")

	// ErrEvalFailed indicates JavaScript evaluation threw an exception or failed.
	ErrEvalFailed = errors.New("etch-webview: script evaluation failed")

	// ErrNavigated indicates the page navigated away before an async evaluation
	// or snapshot completed.
	ErrNavigated = errors.New("etch-webview: page navigated before operation completed")

	// ErrTooManyRedirects indicates an in-process custom-scheme handler exceeded
	// the maximum redirect hop limit or entered a redirect loop.
	ErrTooManyRedirects = errors.New("etch-webview: too many scheme redirects")
)

// EvalError represents a JavaScript exception or syntax error thrown during
// Page.EvalResult. It unwraps to ErrEvalFailed via errors.Is.
type EvalError struct {
	Message string
}

func (e *EvalError) Error() string {
	if e == nil || e.Message == "" {
		return ErrEvalFailed.Error()
	}
	return ErrEvalFailed.Error() + ": " + e.Message
}

func (e *EvalError) Unwrap() error { return ErrEvalFailed }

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
	// Internal marks framework-managed scripts (such as the bridge bootstrap)
	// that backends preserve ahead of caller-provided scripts when
	// Page.SetUserScripts is called.
	Internal bool
}

// MergeUserScripts preserves any Internal scripts from existing ahead of next,
// unless next already contains Internal scripts of its own.
func MergeUserScripts(existing, next []UserScript) []UserScript {
	hasInternalNext := false
	for _, s := range next {
		if s.Internal {
			hasInternalNext = true
			break
		}
	}
	if hasInternalNext {
		return slices.Clone(next)
	}
	var merged []UserScript
	for _, s := range existing {
		if s.Internal {
			merged = append(merged, s)
		}
	}
	merged = append(merged, next...)
	return merged
}

// SchemeHandler maps a custom URI scheme (e.g. "app") to an in-process
// http.Handler without opening a local network socket.
//
// Custom schemes are registered at WebView creation time (in Options.Schemes)
// and treated as secure origins across macOS WKWebView, Windows WebView2, and
// Linux WPE WebKit.
type SchemeHandler struct {
	Scheme  string
	Handler http.Handler
}

// AutoplayPolicy controls media autoplay permissions inside the WebView.
type AutoplayPolicy uint8

const (
	// AutoplayDefault uses the platform WebView engine's default policy.
	AutoplayDefault AutoplayPolicy = iota
	// AutoplayAllow permits audio and video playback without a user gesture.
	AutoplayAllow
	// AutoplayDeny requires a user gesture before playing media.
	AutoplayDeny
)

// BackgroundThrottling controls timer and animation throttling when the
// WebView is occluded or its window is backgrounded. Zero value uses the
// platform default so Options{} does not accidentally disable throttling.
type BackgroundThrottling uint8

const (
	// ThrottlingDefault uses the platform engine's default background throttling.
	ThrottlingDefault BackgroundThrottling = iota
	// ThrottlingDisabled keeps timers, animations, and RAF active in background.
	ThrottlingDisabled
)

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
	// BackgroundColor fills the WebView before the page paints. Supports CSS
	// #rgb, #rgba, #rrggbb, #rrggbbaa, rgb(), rgba(), "transparent", and
	// light-dark(<light>, <dark>). Ignored when Transparent is true.
	BackgroundColor string
	// DevTools enables browser developer tools / Web Inspector when supported.
	DevTools bool
	// UserAgent overrides the default engine User-Agent string when non-empty.
	UserAgent string
	// ScrollToContainer forwards wheel/trackpad scrolling to the enclosing
	// Etch scroll container rather than scrolling the page (while preserving
	// pinch-to-zoom gestures where supported).
	ScrollToContainer bool

	// TrustedOrigins restricts bidirectional bridge RPC messages to matching
	// origins (e.g. "app://localhost", "app://*", "https://example.com").
	// When empty in view.New, defaults are derived from URL, BaseURL, and
	// Schemes; inline HTML with no BaseURL/URL/Schemes allows opaque ("null")
	// origins while still enforcing the per-view cryptographic bridge secret.
	TrustedOrigins []string
	// UserScripts are injected into documents loaded in this WebView.
	UserScripts []UserScript
	// Schemes registers custom URI schemes served in-process via http.Handler.
	// Schemes are fixed at creation time.
	Schemes []SchemeHandler

	// DataDir configures persistent storage (cookies, localStorage, cache).
	// Ignored when Ephemeral is true.
	DataDir string
	// Ephemeral uses an in-memory, non-persistent storage session.
	Ephemeral bool

	// Autoplay configures media autoplay permissions.
	Autoplay AutoplayPolicy
	// BackgroundThrottling configures background timer/animation throttling.
	BackgroundThrottling BackgroundThrottling
	// Zoom sets the initial page zoom factor when > 0 (e.g. 1.0 = 100%).
	// Zero uses 1.0.
	Zoom float64
}

// LoadState reports page navigation progress.
type LoadState uint8

const (
	LoadStarted LoadState = iota
	LoadCommitted
	LoadFinished
	LoadFailed
)

func (s LoadState) String() string {
	switch s {
	case LoadStarted:
		return "started"
	case LoadCommitted:
		return "committed"
	case LoadFinished:
		return "finished"
	case LoadFailed:
		return "failed"
	default:
		return "unknown"
	}
}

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
// Origin is normalized via OriginOf/NormalizeOrigin ("null" for opaque origins).
type MessageEvent struct {
	Origin string
	Body   string
}

// ProcessFailureKind classifies a WebView renderer/content process failure.
type ProcessFailureKind uint8

const (
	ProcessFailureUnknown ProcessFailureKind = iota
	ProcessFailureCrashed
	ProcessFailureKilled
	ProcessFailureUnresponsive
)

func (k ProcessFailureKind) String() string {
	switch k {
	case ProcessFailureCrashed:
		return "crashed"
	case ProcessFailureKilled:
		return "killed"
	case ProcessFailureUnresponsive:
		return "unresponsive"
	default:
		return "unknown"
	}
}

// ProcessFailedEvent reports that the WebView's web content or browser process
// crashed, was killed, or became unresponsive.
type ProcessFailedEvent struct {
	Kind        ProcessFailureKind
	Reason      string
	Recoverable bool
}

// Callbacks receives asynchronous notifications from a WebView backend.
type Callbacks struct {
	OnNavigation    func(NavigationEvent) NavigationDecision
	OnNewWindow     func(NewWindowEvent)
	OnTitleChanged  func(title string)
	OnURLChanged    func(url string)
	OnLoadChanged   func(LoadEvent)
	OnMessage       func(MessageEvent)
	OnClosed        func()
	OnProcessFailed func(ProcessFailedEvent)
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
// WebView engine. All methods MUST be safe to call from any goroutine.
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

	// Eval evaluates js asynchronously without waiting for a return value.
	Eval(js string) error
	// EvalResult evaluates js in the main frame and returns the JSON-encoded
	// result string ("null" for null/undefined, "true", "42", "\"hi\"",
	// "{\"a\":1}"). JavaScript exceptions return a *EvalError (wrapping
	// ErrEvalFailed). Honors ctx cancellation and returns ErrClosed if the
	// WebView closes before completion.
	EvalResult(ctx context.Context, js string) (string, error)
	// SetUserScripts replaces caller-provided user scripts while preserving
	// any Internal scripts (such as the bridge bootstrap).
	SetUserScripts(scripts []UserScript) error

	// SetBackgroundColor updates the WebView fill color using the CSS syntax
	// accepted by Options.BackgroundColor.
	SetBackgroundColor(color string) error
	SetZoom(factor float64) error
	Zoom() float64
	SetMuted(muted bool) error
	IsMuted() bool

	OpenDevTools() error
	// CloseDevTools closes the developer tools window when supported by the
	// platform engine (may return ErrUnsupported, e.g. on Windows WebView2).
	CloseDevTools() error
	// IsDevToolsOpen reports whether developer tools are currently open
	// (best-effort on engines without an inspection visibility query).
	IsDevToolsOpen() bool

	// CapturePNG captures the visible WebView viewport as PNG-encoded bytes.
	CapturePNG(ctx context.Context) ([]byte, error)
	// ClearBrowsingData removes cookies, caches, and site storage for this
	// WebView's data store.
	ClearBrowsingData(ctx context.Context) error

	Focus()
	Blur()
	Close() error
	IsClosed() bool
}
