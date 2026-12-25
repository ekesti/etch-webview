//go:build darwin && !ios

package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ebitengine/purego/objc"

	"ekesti.dev/etch"
	"ekesti.dev/etch/native/macos"

	"ekesti.dev/etch-webview/protocol"
)

// Compile-time assertions.
var (
	_ Backend = (*darwinBackend)(nil)
	_         = macos.EmbeddedViewHandles
)

const darwinWKMediaAudioMuted uintptr = 1 << 0

var darwinKVOKeys = [...]string{
	"title",
	"URL",
	"loading",
	"canGoBack",
	"canGoForward",
	"effectiveAppearance",
}

func probePlatform() protocol.RuntimeInfo {
	if err := ensureDarwinLoaded(); err != nil {
		return protocol.RuntimeInfo{
			Engine:      "WKWebView",
			Available:   false,
			InlineMode:  "native-view",
			InstallHint: err.Error(),
		}
	}
	return protocol.RuntimeInfo{
		Engine:     "WKWebView",
		Version:    darwinWebKitVersion(),
		Available:  true,
		InlineMode: "native-view",
	}
}

type darwinBackend struct {
	win *etch.Window
	nv  *etch.NativeView
	cb  protocol.Callbacks

	// Context cancelled on Close() to abort in-flight scheme handlers and async calls.
	ctx      context.Context
	cancel   context.CancelFunc
	closedCh chan struct{}
	closed   atomic.Bool

	// Main-thread-owned Objective-C handles.
	web            darwinID
	ucc            darwinID
	delegate       darwinID
	dataStore      darwinID
	observing      bool
	provisionalURL string
	offWinClosed   func()

	// Immutable / mutex-protected configuration.
	devTools          bool
	scrollToContainer bool
	schemes           []protocol.SchemeHandler

	stateMu     sync.RWMutex
	url         string
	title       string
	scripts     []protocol.UserScript
	transparent bool
	hasBg       bool
	bg          protocol.Background

	// Lock-free atomic state mirrors for zero-blocking cross-goroutine reads.
	loading      atomic.Bool
	canGoBack    atomic.Bool
	canGoForward atomic.Bool
	zoomBits     atomic.Uint64
	muted        atomic.Bool
	devToolsOpen atomic.Bool

	// Active scheme tasks owned by this WebView, cleaned up on Close().
	taskMu      sync.Mutex
	activeTasks map[darwinID]*darwinSchemeTask
}

func newPlatform(win *etch.Window, opts protocol.Options, cb protocol.Callbacks) (Backend, error) {
	if !win.SupportsEmbeddedViews() {
		return nil, protocol.ErrUnsupported
	}
	if err := ensureDarwinClasses(); err != nil {
		return nil, err
	}

	// Validate custom schemes before touching WebKit so built-in/invalid
	// schemes never trigger an uncaught NSInvalidArgumentException.
	validatedSchemes := make([]protocol.SchemeHandler, 0, len(opts.Schemes))
	seenSchemes := make(map[string]bool, len(opts.Schemes))
	for _, sh := range opts.Schemes {
		canon, err := protocol.ValidateScheme(sh.Scheme)
		if err != nil {
			return nil, err
		}
		if seenSchemes[canon] {
			continue
		}
		seenSchemes[canon] = true
		validatedSchemes = append(validatedSchemes, protocol.SchemeHandler{
			Scheme:  canon,
			Handler: sh.Handler,
		})
	}

	// Validate BackgroundColor up front so callers get immediate ErrInvalidColor.
	var (
		parsedBg protocol.Background
		hasBg    bool
	)
	if !opts.Transparent && strings.TrimSpace(opts.BackgroundColor) != "" {
		bg, err := protocol.ParseBackground(opts.BackgroundColor)
		if err != nil {
			return nil, err
		}
		parsedBg = bg
		hasBg = true
	}

	zoom := opts.Zoom
	if math.IsNaN(zoom) || math.IsInf(zoom, 0) || zoom <= 0 {
		zoom = 1.0
	}

	ctx, cancel := context.WithCancel(context.Background())
	b := &darwinBackend{
		win:               win,
		cb:                cb,
		ctx:               ctx,
		cancel:            cancel,
		closedCh:          make(chan struct{}),
		devTools:          opts.DevTools,
		scrollToContainer: opts.ScrollToContainer,
		schemes:           validatedSchemes,
		scripts:           slices.Clone(opts.UserScripts),
		transparent:       opts.Transparent,
		hasBg:             hasBg,
		bg:                parsedBg,
		activeTasks:       map[darwinID]*darwinSchemeTask{},
	}
	b.zoomBits.Store(math.Float64bits(zoom))

	var createErr error
	ran := false
	etch.RunOnMain(func() {
		ran = true
		darwinWithPool(func() {
			createErr = b.createWebViewOnMain(opts, zoom)
		})
	})
	if !ran {
		cancel()
		return nil, protocol.ErrClosed
	}
	if createErr != nil {
		cancel()
		return nil, createErr
	}

	nv, err := win.EmbedView(uintptr(b.web))
	if err != nil {
		b.teardownAfterFailedEmbed()
		return nil, err
	}
	b.nv = nv

	// Verify host handles via public native/macos API and apply pane backing color.
	if handles, ok := macos.EmbeddedViewHandles(nv); ok && handles.NSView != 0 {
		etch.RunOnMain(func() {
			if !b.closed.Load() && b.web != 0 {
				darwinWithPool(b.applyBackgroundOnMain)
			}
		})
	}

	// Automatically tear down WKWebView resources if the host Etch window closes first.
	offClosed := win.OnClosed(func() {
		_ = b.Close()
	})
	b.stateMu.Lock()
	if b.closed.Load() {
		b.stateMu.Unlock()
		offClosed()
	} else {
		b.offWinClosed = offClosed
		b.stateMu.Unlock()
	}

	// Trigger initial load if configured.
	if opts.HTML != "" {
		_ = b.LoadHTML(opts.HTML, opts.BaseURL)
	} else if opts.URL != "" {
		_ = b.LoadURL(opts.URL)
	}

	return b, nil
}

func (b *darwinBackend) createWebViewOnMain(opts protocol.Options, zoom float64) error {
	wkCls := darwinClass("WKWebView")
	if darwinRespondsTo(wkCls, "handlesURLScheme:") {
		for _, sh := range b.schemes {
			if darwinSendBool(wkCls, "handlesURLScheme:", uintptr(darwinNSString(sh.Scheme))) {
				return fmt.Errorf("%w: WebKit already handles scheme %q", protocol.ErrInvalidScheme, sh.Scheme)
			}
		}
	}

	cfg := darwinAlloc("WKWebViewConfiguration")
	defer darwinRelease(cfg)

	// Configure WKWebsiteDataStore (ephemeral vs per-DataDir persistent vs default).
	storeCls := darwinClass("WKWebsiteDataStore")
	var store darwinID
	switch {
	case opts.Ephemeral:
		store = darwinSend(storeCls, "nonPersistentDataStore")
	case strings.TrimSpace(opts.DataDir) != "" && darwinRespondsTo(storeCls, "dataStoreForIdentifier:"):
		uuidStr := darwinDataDirUUID(opts.DataDir)
		nsUUID := darwinSend(darwinSend(darwinClass("NSUUID"), "alloc"), "initWithUUIDString:", uintptr(darwinNSString(uuidStr)))
		if nsUUID != 0 {
			store = darwinSend(storeCls, "dataStoreForIdentifier:", uintptr(nsUUID))
			darwinRelease(nsUUID)
		}
		if store == 0 {
			store = darwinSend(storeCls, "defaultDataStore")
		}
	default:
		store = darwinSend(storeCls, "defaultDataStore")
	}
	b.dataStore = darwinRetain(store)
	darwinSend(cfg, "setWebsiteDataStore:", uintptr(b.dataStore))

	// Register custom URI schemes.
	for _, sh := range b.schemes {
		darwinSend(cfg, "setURLSchemeHandler:forURLScheme:",
			uintptr(darwinSharedSchemeHandler), uintptr(darwinNSString(sh.Scheme)))
	}

	// Preferences.
	prefs := darwinSend(cfg, "preferences")
	darwinSend(prefs, "setValue:forKey:", uintptr(darwinNSBool(opts.DevTools)), uintptr(darwinNSString("developerExtrasEnabled")))
	darwinSend(prefs, "setValue:forKey:", uintptr(darwinNSBool(true)), uintptr(darwinNSString("allowFileAccessFromFileURLs")))
	if darwinRespondsTo(prefs, "setElementFullscreenEnabled:") {
		darwinSend(prefs, "setElementFullscreenEnabled:", 1)
	}
	if darwinRespondsTo(prefs, "setTabFocusesLinks:") {
		darwinSend(prefs, "setTabFocusesLinks:", 1)
	}
	if opts.BackgroundThrottling == protocol.ThrottlingDisabled {
		darwinDisableBackgroundThrottling(prefs)
	}

	// Autoplay policy.
	if darwinRespondsTo(cfg, "setMediaTypesRequiringUserActionForPlayback:") {
		switch opts.Autoplay {
		case protocol.AutoplayAllow:
			darwinSend(cfg, "setMediaTypesRequiringUserActionForPlayback:", 0) // WKAudiovisualMediaTypeNone
		case protocol.AutoplayDeny:
			darwinSend(cfg, "setMediaTypesRequiringUserActionForPlayback:", ^uintptr(0)) // WKAudiovisualMediaTypeAll
		}
	}

	// User content controller + bridge message handler + user scripts.
	b.delegate = darwinAlloc("EtchWKDelegate")
	b.ucc = darwinAlloc("WKUserContentController")
	darwinSend(b.ucc, "addScriptMessageHandler:name:", uintptr(b.delegate), uintptr(darwinNSString("etch")))
	b.installUserScriptsOnMain(b.scripts)
	darwinSend(cfg, "setUserContentController:", uintptr(b.ucc))

	// Allocate EtchWKWebView.
	b.web = darwinMsgInitRectID(
		darwinSend(darwinClass("EtchWKWebView"), "alloc"),
		darwinSel("initWithFrame:configuration:"),
		darwinRect{},
		cfg,
	)
	if b.web == 0 {
		darwinSend(b.ucc, "removeScriptMessageHandlerForName:", uintptr(darwinNSString("etch")))
		darwinRelease(b.ucc)
		darwinRelease(b.delegate)
		darwinRelease(b.dataStore)
		b.ucc, b.delegate, b.dataStore = 0, 0, 0
		return errors.New("etch-webview/darwin: WKWebView initialization failed")
	}

	darwinRegisterBackend(b.web, b.delegate, b)

	darwinSend(b.web, "setNavigationDelegate:", uintptr(b.delegate))
	darwinSend(b.web, "setUIDelegate:", uintptr(b.delegate))

	if darwinRespondsTo(b.web, "setInspectable:") {
		darwinSend(b.web, "setInspectable:", darwinBoolArg(opts.DevTools))
	}
	if opts.BackgroundThrottling == protocol.ThrottlingDisabled && darwinRespondsTo(b.web, "_setWindowOcclusionDetectionEnabled:") {
		darwinSend(b.web, "_setWindowOcclusionDetectionEnabled:", 0)
	}
	if opts.UserAgent != "" {
		darwinSend(b.web, "setCustomUserAgent:", uintptr(darwinNSString(opts.UserAgent)))
	}
	if zoom != 1.0 && darwinRespondsTo(b.web, "setPageZoom:") {
		darwinMsgSetFloat(b.web, darwinSel("setPageZoom:"), zoom)
	}

	b.applyBackgroundOnMain()

	// Observe live KVO state so URL/Title/IsLoading/CanGoBack/CanGoForward
	// stay accurate across SPA navigations and lock-free from any goroutine.
	for _, key := range darwinKVOKeys {
		darwinSend(b.web, "addObserver:forKeyPath:options:context:",
			uintptr(b.delegate), uintptr(darwinNSString(key)), 0, 0)
	}
	b.observing = true
	return nil
}

func darwinDisableBackgroundThrottling(prefs darwinID) {
	if darwinRespondsTo(prefs, "setInactiveSchedulingPolicy:") {
		darwinSend(prefs, "setInactiveSchedulingPolicy:", 2) // WKInactiveSchedulingPolicyNone
	}
	for _, selName := range []string{
		"_setHiddenPageDOMTimerThrottlingEnabled:",
		"_setHiddenPageCSSAnimationSuspensionEnabled:",
		"_setPageVisibilityBasedProcessSuppressionEnabled:",
	} {
		if darwinRespondsTo(prefs, selName) {
			darwinSend(prefs, selName, 0)
		}
	}
}

func (b *darwinBackend) teardownAfterFailedEmbed() {
	b.closed.Store(true)
	close(b.closedCh)
	b.cancel()
	etch.RunOnMain(func() {
		darwinWithPool(b.releaseObjCOnMain)
	})
}

func (b *darwinBackend) releaseObjCOnMain() {
	b.taskMu.Lock()
	tasks := make([]*darwinSchemeTask, 0, len(b.activeTasks))
	for _, st := range b.activeTasks {
		tasks = append(tasks, st)
	}
	b.taskMu.Unlock()
	for _, st := range tasks {
		st.stopOnMain()
	}

	if b.observing && b.web != 0 && b.delegate != 0 {
		b.observing = false
		for _, key := range darwinKVOKeys {
			darwinSend(b.web, "removeObserver:forKeyPath:", uintptr(b.delegate), uintptr(darwinNSString(key)))
		}
	}
	if b.ucc != 0 {
		darwinSend(b.ucc, "removeScriptMessageHandlerForName:", uintptr(darwinNSString("etch")))
		darwinSend(b.ucc, "removeAllUserScripts")
	}
	if b.web != 0 {
		darwinSend(b.web, "stopLoading")
		darwinSend(b.web, "setNavigationDelegate:", 0)
		darwinSend(b.web, "setUIDelegate:", 0)
	}
	darwinUnregisterBackend(b.web, b.delegate)

	if b.nv != nil {
		b.nv.Destroy()
	}

	darwinRelease(b.ucc)
	darwinRelease(b.web)
	darwinRelease(b.dataStore)
	// Autorelease delegate so any in-flight WebKit unwind on this run-loop turn
	// finishes before deallocation.
	darwinAutorelease(b.delegate)
	b.ucc, b.web, b.dataStore, b.delegate = 0, 0, 0, 0
}

func (b *darwinBackend) installUserScriptsOnMain(scripts []protocol.UserScript) {
	if b.ucc == 0 {
		return
	}
	scriptCls := darwinClass("WKUserScript")
	for _, s := range scripts {
		var inj uintptr // 0 = WKUserScriptInjectionTimeAtDocumentStart
		if s.InjectionTime == protocol.InjectDocumentEnd {
			inj = 1 // WKUserScriptInjectionTimeAtDocumentEnd
		}
		us := darwinSend(darwinSend(scriptCls, "alloc"),
			"initWithSource:injectionTime:forMainFrameOnly:",
			uintptr(darwinNSString(s.Source)), inj, darwinBoolArg(!s.AllFrames))
		if us != 0 {
			darwinSend(b.ucc, "addUserScript:", uintptr(us))
			darwinRelease(us)
		}
	}
}

func (b *darwinBackend) applyBackgroundOnMain() {
	if b.web == 0 {
		return
	}
	b.stateMu.RLock()
	transparent := b.transparent
	hasBg := b.hasBg
	bg := b.bg
	b.stateMu.RUnlock()

	pane := darwinSend(b.web, "superview")
	var paneLayer darwinID
	if pane != 0 {
		paneLayer = darwinSend(pane, "layer")
	}

	if transparent {
		darwinSend(b.web, "setValue:forKey:", uintptr(darwinNSBool(false)), uintptr(darwinNSString("drawsBackground")))
		if darwinRespondsTo(b.web, "setUnderPageBackgroundColor:") {
			darwinSend(b.web, "setUnderPageBackgroundColor:", uintptr(darwinSend(darwinClass("NSColor"), "clearColor")))
		}
		if paneLayer != 0 {
			darwinSend(paneLayer, "setBackgroundColor:", 0)
		}
		return
	}

	if hasBg {
		c := bg.Resolve(darwinIsDarkAppearance(b.web))
		darwinSend(b.web, "setValue:forKey:", uintptr(darwinNSBool(false)), uintptr(darwinNSString("drawsBackground")))
		col := darwinNSColor(c)
		if darwinRespondsTo(b.web, "setUnderPageBackgroundColor:") {
			darwinSend(b.web, "setUnderPageBackgroundColor:", uintptr(col))
		}
		if paneLayer != 0 {
			if c.IsTransparent() {
				darwinSend(paneLayer, "setBackgroundColor:", 0)
			} else {
				darwinSend(paneLayer, "setBackgroundColor:", uintptr(darwinSend(col, "CGColor")))
			}
		}
		return
	}

	// Default opaque WebKit background when neither Transparent nor BackgroundColor is set.
	darwinSend(b.web, "setValue:forKey:", uintptr(darwinNSBool(true)), uintptr(darwinNSString("drawsBackground")))
	if darwinRespondsTo(b.web, "setUnderPageBackgroundColor:") {
		darwinSend(b.web, "setUnderPageBackgroundColor:", 0)
	}
	if paneLayer != 0 {
		darwinSend(paneLayer, "setBackgroundColor:", 0)
	}
}

func (b *darwinBackend) hasAdaptiveBackground() bool {
	b.stateMu.RLock()
	adaptive := !b.transparent && b.hasBg && b.bg.Adaptive
	b.stateMu.RUnlock()
	return adaptive
}

func (b *darwinBackend) setURL(u string) bool {
	b.stateMu.Lock()
	changed := b.url != u
	b.url = u
	b.stateMu.Unlock()
	return changed
}

func (b *darwinBackend) setTitle(t string) bool {
	b.stateMu.Lock()
	changed := b.title != t
	b.title = t
	b.stateMu.Unlock()
	return changed
}

func (b *darwinBackend) syncNavStateOnMain() string {
	if b.web == 0 {
		return ""
	}
	u := darwinGoString(darwinSend(darwinSend(b.web, "URL"), "absoluteString"))
	t := darwinGoString(darwinSend(b.web, "title"))
	b.setURL(u)
	b.setTitle(t)
	b.loading.Store(darwinSendBool(b.web, "isLoading"))
	b.canGoBack.Store(darwinSendBool(b.web, "canGoBack"))
	b.canGoForward.Store(darwinSendBool(b.web, "canGoForward"))
	return u
}

func (b *darwinBackend) handleLoadFailureOnMain(nserr darwinID, fallbackURL string) {
	var (
		code    int
		failURL string
		goErr   error
	)
	darwinWithPool(func() {
		b.syncNavStateOnMain()
		code = darwinSendInt(nserr, "code")
		if code == -999 || code == 102 {
			return
		}
		info := darwinSend(nserr, "userInfo")
		if info != 0 {
			failURL = darwinGoString(darwinSend(info, "objectForKey:", uintptr(darwinNSString("NSErrorFailingURLStringKey"))))
			if failURL == "" {
				if u := darwinSend(info, "objectForKey:", uintptr(darwinNSString("NSErrorFailingURLKey"))); u != 0 &&
					darwinSendBool(u, "isKindOfClass:", uintptr(darwinClass("NSURL"))) {
					failURL = darwinGoString(darwinSend(u, "absoluteString"))
				}
			}
		}
		if failURL == "" {
			failURL = fallbackURL
		}
		goErr = darwinNSErrorToGo(nserr)
	})
	if code == -999 || code == 102 {
		return
	}
	if b.cb.OnLoadChanged != nil {
		b.cb.OnLoadChanged(protocol.LoadEvent{
			State: protocol.LoadFailed,
			URL:   failURL,
			Err:   goErr,
		})
	}
}

func (b *darwinBackend) runMain(fn func() error) error {
	if b.IsClosed() {
		return protocol.ErrClosed
	}
	var opErr error
	ran := false
	etch.RunOnMain(func() {
		ran = true
		if b.closed.Load() || b.web == 0 {
			opErr = protocol.ErrClosed
			return
		}
		darwinWithPool(func() {
			opErr = fn()
		})
	})
	if !ran {
		return protocol.ErrClosed
	}
	return opErr
}

// awaitAsync waits for a completion channel, context cancellation, or WebView
// close. When invoked on the macOS main thread, it briefly pumps NSRunLoop so
// WebKit completion blocks can still execute without deadlocking.
func darwinAwaitAsync[T any](ctx context.Context, closedCh <-chan struct{}, ch <-chan T) (T, error) {
	var zero T
	if ctx == nil {
		ctx = context.Background()
	}
	if !darwinIsMainThread() {
		select {
		case v := <-ch:
			return v, nil
		case <-ctx.Done():
			return zero, ctx.Err()
		case <-closedCh:
			return zero, protocol.ErrClosed
		}
	}
	for {
		select {
		case v := <-ch:
			return v, nil
		case <-ctx.Done():
			return zero, ctx.Err()
		case <-closedCh:
			return zero, protocol.ErrClosed
		default:
		}
		darwinRunMainLoopSlice(5 * time.Millisecond)
	}
}

// Backend & protocol.Page implementation.

func (b *darwinBackend) NativeView() *etch.NativeView {
	if b.IsClosed() {
		return nil
	}
	return b.nv
}

func (b *darwinBackend) LoadURL(rawURL string) error {
	return b.runMain(func() error {
		u := darwinNSURL(rawURL)
		if u == 0 {
			return fmt.Errorf("etch-webview/darwin: invalid URL %q", rawURL)
		}
		req := darwinSend(darwinClass("NSURLRequest"), "requestWithURL:", uintptr(u))
		darwinSend(b.web, "loadRequest:", uintptr(req))
		return nil
	})
}

func (b *darwinBackend) LoadHTML(html, baseURL string) error {
	return b.runMain(func() error {
		var base darwinID
		if baseURL != "" {
			base = darwinNSURL(baseURL)
		}
		darwinSend(b.web, "loadHTMLString:baseURL:", uintptr(darwinNSString(html)), uintptr(base))
		return nil
	})
}

func (b *darwinBackend) Reload(ignoreCache bool) error {
	return b.runMain(func() error {
		if ignoreCache {
			darwinSend(b.web, "reloadFromOrigin")
		} else {
			darwinSend(b.web, "reload")
		}
		return nil
	})
}

func (b *darwinBackend) StopLoading() error {
	return b.runMain(func() error {
		darwinSend(b.web, "stopLoading")
		return nil
	})
}

func (b *darwinBackend) GoBack() error {
	return b.runMain(func() error {
		darwinSend(b.web, "goBack")
		return nil
	})
}

func (b *darwinBackend) GoForward() error {
	return b.runMain(func() error {
		darwinSend(b.web, "goForward")
		return nil
	})
}

func (b *darwinBackend) CanGoBack() bool {
	if b.IsClosed() {
		return false
	}
	return b.canGoBack.Load()
}

func (b *darwinBackend) CanGoForward() bool {
	if b.IsClosed() {
		return false
	}
	return b.canGoForward.Load()
}

func (b *darwinBackend) URL() string {
	b.stateMu.RLock()
	u := b.url
	b.stateMu.RUnlock()
	return u
}

func (b *darwinBackend) Title() string {
	b.stateMu.RLock()
	t := b.title
	b.stateMu.RUnlock()
	return t
}

func (b *darwinBackend) IsLoading() bool {
	if b.IsClosed() {
		return false
	}
	return b.loading.Load()
}

func (b *darwinBackend) Eval(js string) error {
	return b.runMain(func() error {
		darwinSend(b.web, "evaluateJavaScript:completionHandler:", uintptr(darwinNSString(js)), 0)
		return nil
	})
}

type darwinEvalReply struct {
	jsonStr string
	err     error
}

func (b *darwinBackend) EvalResult(ctx context.Context, js string) (string, error) {
	if b.IsClosed() {
		return "", protocol.ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	// Fast path: callAsyncJavaScript with WrapAsyncEvalExpression bypasses CSP,
	// awaits returned Promises, and serializes values + JS errors uniformly.
	// If js is a statement list (parse-time SyntaxError before any side effects),
	// seamlessly fall back to evaluateJavaScript + direct ObjC->JSON conversion.
	resCh := make(chan darwinEvalReply, 1)
	startErr := b.runMain(func() error {
		if darwinRespondsTo(b.web, "callAsyncJavaScript:arguments:inFrame:inContentWorld:completionHandler:") {
			wrapped := protocol.WrapAsyncEvalExpression(js)
			blk := darwinNewBlock(func(_ objc.Block, result, nserr darwinID) {
				if nserr != 0 {
					var syntaxErr bool
					var goErr error
					darwinWithPool(func() {
						syntaxErr = darwinIsJSSyntaxError(nserr)
						if !syntaxErr {
							goErr = darwinNSErrorToGo(nserr)
						}
					})
					if syntaxErr && !b.closed.Load() && b.web != 0 {
						darwinWithPool(func() {
							b.evalStatementFallbackOnMain(js, resCh)
						})
						return
					}
					resCh <- darwinEvalReply{err: goErr}
					return
				}
				var raw string
				darwinWithPool(func() {
					raw = darwinGoString(result)
				})
				unwrapped, err := protocol.UnwrapEvalResult(raw)
				resCh <- darwinEvalReply{jsonStr: unwrapped, err: err}
			})
			defer blk.Release()
			world := darwinSend(darwinClass("WKContentWorld"), "pageWorld")
			darwinSend(b.web, "callAsyncJavaScript:arguments:inFrame:inContentWorld:completionHandler:",
				uintptr(darwinNSString(wrapped)), 0, 0, uintptr(world), uintptr(blk))
			return nil
		}
		b.evalStatementFallbackOnMain(js, resCh)
		return nil
	})
	if startErr != nil {
		return "", startErr
	}

	rep, err := darwinAwaitAsync(ctx, b.closedCh, resCh)
	if err != nil {
		return "", err
	}
	return rep.jsonStr, rep.err
}

func (b *darwinBackend) evalStatementFallbackOnMain(js string, resCh chan<- darwinEvalReply) {
	blk := darwinNewBlock(func(_ objc.Block, result, nserr darwinID) {
		var rep darwinEvalReply
		darwinWithPool(func() {
			if nserr != 0 {
				if darwinIsWKUnsupportedResultError(nserr) {
					rep.jsonStr = "null"
					return
				}
				rep.err = darwinNSErrorToGo(nserr)
				return
			}
			rep.jsonStr, rep.err = darwinObjCToJSON(result)
		})
		resCh <- rep
	})
	defer blk.Release()
	darwinSend(b.web, "evaluateJavaScript:completionHandler:", uintptr(darwinNSString(js)), uintptr(blk))
}

func (b *darwinBackend) SetUserScripts(scripts []protocol.UserScript) error {
	if b.IsClosed() {
		return protocol.ErrClosed
	}
	b.stateMu.Lock()
	merged := protocol.MergeUserScripts(b.scripts, scripts)
	b.scripts = merged
	b.stateMu.Unlock()

	return b.runMain(func() error {
		darwinSend(b.ucc, "removeAllUserScripts")
		b.installUserScriptsOnMain(merged)
		return nil
	})
}

func (b *darwinBackend) SetBackgroundColor(color string) error {
	if b.IsClosed() {
		return protocol.ErrClosed
	}
	if strings.TrimSpace(color) == "" {
		b.stateMu.Lock()
		b.transparent = false
		b.hasBg = false
		b.bg = protocol.Background{}
		b.stateMu.Unlock()
		return b.runMain(func() error {
			b.applyBackgroundOnMain()
			return nil
		})
	}
	bg, err := protocol.ParseBackground(color)
	if err != nil {
		return err
	}
	b.stateMu.Lock()
	b.transparent = !bg.Adaptive && bg.Light.IsTransparent()
	b.hasBg = true
	b.bg = bg
	b.stateMu.Unlock()

	return b.runMain(func() error {
		b.applyBackgroundOnMain()
		return nil
	})
}

func (b *darwinBackend) SetZoom(factor float64) error {
	if b.IsClosed() {
		return protocol.ErrClosed
	}
	if math.IsNaN(factor) || math.IsInf(factor, 0) || factor <= 0 {
		return fmt.Errorf("etch-webview/darwin: invalid zoom factor %v", factor)
	}
	return b.runMain(func() error {
		if !darwinRespondsTo(b.web, "setPageZoom:") {
			return protocol.ErrUnsupported
		}
		darwinMsgSetFloat(b.web, darwinSel("setPageZoom:"), factor)
		b.zoomBits.Store(math.Float64bits(factor))
		return nil
	})
}

func (b *darwinBackend) Zoom() float64 {
	return math.Float64frombits(b.zoomBits.Load())
}

func (b *darwinBackend) SetMuted(muted bool) error {
	if b.IsClosed() {
		return protocol.ErrClosed
	}
	return b.runMain(func() error {
		switch {
		case darwinRespondsTo(b.web, "_mediaMutedState") && darwinRespondsTo(b.web, "_setPageMuted:"):
			state := uintptr(darwinSend(b.web, "_mediaMutedState"))
			if muted {
				state |= darwinWKMediaAudioMuted
			} else {
				state &^= darwinWKMediaAudioMuted
			}
			darwinSend(b.web, "_setPageMuted:", state)
		case darwinRespondsTo(b.web, "setAllMediaPlaybackSuspended:completionHandler:"):
			darwinSend(b.web, "setAllMediaPlaybackSuspended:completionHandler:", darwinBoolArg(muted), 0)
		default:
			return protocol.ErrUnsupported
		}
		b.muted.Store(muted)
		return nil
	})
}

func (b *darwinBackend) IsMuted() bool {
	if b.IsClosed() {
		return false
	}
	return b.muted.Load()
}

func (b *darwinBackend) OpenDevTools() error {
	if b.IsClosed() {
		return protocol.ErrClosed
	}
	if !b.devTools {
		return fmt.Errorf("%w: DevTools disabled in Options", protocol.ErrUnsupported)
	}
	return b.runMain(func() error {
		if !darwinRespondsTo(b.web, "_inspector") {
			return protocol.ErrUnsupported
		}
		insp := darwinSend(b.web, "_inspector")
		if insp == 0 || !darwinRespondsTo(insp, "show") {
			return protocol.ErrUnsupported
		}
		darwinSend(insp, "show")
		b.devToolsOpen.Store(true)
		return nil
	})
}

func (b *darwinBackend) CloseDevTools() error {
	if b.IsClosed() {
		return protocol.ErrClosed
	}
	if !b.devTools {
		return fmt.Errorf("%w: DevTools disabled in Options", protocol.ErrUnsupported)
	}
	return b.runMain(func() error {
		if !darwinRespondsTo(b.web, "_inspector") {
			return protocol.ErrUnsupported
		}
		insp := darwinSend(b.web, "_inspector")
		if insp == 0 || !darwinRespondsTo(insp, "close") {
			return protocol.ErrUnsupported
		}
		darwinSend(insp, "close")
		b.devToolsOpen.Store(false)
		return nil
	})
}

func (b *darwinBackend) IsDevToolsOpen() bool {
	if b.IsClosed() || !b.devTools {
		return false
	}
	var open bool
	err := b.runMain(func() error {
		if !darwinRespondsTo(b.web, "_inspector") {
			open = b.devToolsOpen.Load()
			return nil
		}
		insp := darwinSend(b.web, "_inspector")
		if insp != 0 && darwinRespondsTo(insp, "isVisible") {
			open = darwinSendBool(insp, "isVisible")
			b.devToolsOpen.Store(open)
		} else {
			open = b.devToolsOpen.Load()
		}
		return nil
	})
	if err != nil {
		return false
	}
	return open
}

type darwinSnapshotReply struct {
	png []byte
	err error
}

func (b *darwinBackend) CapturePNG(ctx context.Context) ([]byte, error) {
	if b.IsClosed() {
		return nil, protocol.ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	resCh := make(chan darwinSnapshotReply, 1)
	startErr := b.runMain(func() error {
		bounds := darwinMsgRect(b.web, darwinSel("bounds"))
		if bounds.Size.Width <= 0 || bounds.Size.Height <= 0 {
			return errors.New("etch-webview/darwin: cannot capture snapshot of empty view")
		}
		blk := darwinNewBlock(func(_ objc.Block, img, nserr darwinID) {
			var rep darwinSnapshotReply
			darwinWithPool(func() {
				if nserr != 0 {
					rep.err = darwinNSErrorToGo(nserr)
					return
				}
				rep.png, rep.err = darwinPNGFromNSImage(img)
			})
			resCh <- rep
		})
		defer blk.Release()
		darwinSend(b.web, "takeSnapshotWithConfiguration:completionHandler:", 0, uintptr(blk))
		return nil
	})
	if startErr != nil {
		return nil, startErr
	}

	rep, err := darwinAwaitAsync(ctx, b.closedCh, resCh)
	if err != nil {
		return nil, err
	}
	return rep.png, rep.err
}

func (b *darwinBackend) ClearBrowsingData(ctx context.Context) error {
	if b.IsClosed() {
		return protocol.ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	doneCh := make(chan struct{}, 1)
	startErr := b.runMain(func() error {
		store := b.dataStore
		if store == 0 {
			store = darwinSend(darwinClass("WKWebsiteDataStore"), "defaultDataStore")
		}
		types := darwinSend(darwinClass("WKWebsiteDataStore"), "allWebsiteDataTypes")
		since := darwinSend(darwinClass("NSDate"), "distantPast")
		blk := darwinNewBlock(func(_ objc.Block) {
			doneCh <- struct{}{}
		})
		defer blk.Release()
		darwinSend(store, "removeDataOfTypes:modifiedSince:completionHandler:",
			uintptr(types), uintptr(since), uintptr(blk))
		return nil
	})
	if startErr != nil {
		return startErr
	}

	_, err := darwinAwaitAsync(ctx, b.closedCh, doneCh)
	return err
}

func (b *darwinBackend) Focus() {
	if b.IsClosed() || b.nv == nil {
		return
	}
	b.nv.Focus()
}

func (b *darwinBackend) Blur() {
	if b.IsClosed() || b.nv == nil {
		return
	}
	b.nv.Blur()
}

func (b *darwinBackend) IsClosed() bool {
	return b == nil || b.closed.Load()
}

func (b *darwinBackend) Close() error {
	if b == nil || !b.closed.CompareAndSwap(false, true) {
		return nil
	}
	close(b.closedCh)
	b.cancel()

	b.stateMu.Lock()
	off := b.offWinClosed
	b.offWinClosed = nil
	b.stateMu.Unlock()
	if off != nil {
		off()
	}

	etch.RunOnMain(func() {
		darwinWithPool(b.releaseObjCOnMain)
	})

	if b.cb.OnClosed != nil {
		b.cb.OnClosed()
	}
	return nil
}
