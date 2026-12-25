//go:build windows && (amd64 || arm64)

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"ekesti.dev/etch"
	etchwin "ekesti.dev/etch/native/windows"

	"ekesti.dev/etch-webview/protocol"
)

var (
	_ Backend = (*windowsBackend)(nil)

	wv2EphemeralSeq atomic.Uint64
)

const (
	wv2CreateMaxAttempts = 3
	wv2MediaClampBytes   = 4 << 20
	wv2MutePutTimeout    = time.Second
)

type wv2PendingOp struct {
	run  func()
	fail func(error)
}

type wv2AsyncResult struct {
	str   string
	bytes []byte
	err   error
}

// windowsBackend implements Backend and protocol.Page using Microsoft Edge
// WebView2 visual hosting (ICoreWebView2CompositionController) embedded under
// Etch's DirectComposition surface.
type windowsBackend struct {
	win  *etch.Window
	nv   *etch.NativeView
	host etchwin.EmbeddedViewHost
	opts protocol.Options
	cb   protocol.Callbacks

	// Validated scheme names (sorted, lowercase) and environment cache config.
	schemeNames []string
	dataDir     string
	browserArgs string
	profileName string

	// Windows UI main thread ID (captured during creation).
	mainThreadID uint32

	// DirectComposition handles and layout state (main thread only).
	surfaceHWND uintptr
	dcompDevice uintptr
	visual      uintptr
	bounds      winRect
	dpi         int
	appliedDPI  int
	manualScale bool
	visible     bool
	hasBounds   bool
	wantFocus   bool

	// WebView2 COM interface pointers (main thread only).
	env         uintptr // AddRef'd ICoreWebView2Environment* (released on Close)
	comp        uintptr // ICoreWebView2CompositionController*
	comp3       uintptr // ICoreWebView2CompositionController3*
	controller  uintptr // ICoreWebView2Controller*
	controller3 uintptr // ICoreWebView2Controller3*
	webview     uintptr // ICoreWebView2*
	settings    uintptr // ICoreWebView2Settings*

	// Initialization & readiness state (main thread only except atomic flags).
	ready         bool
	initErr       error
	createAttempt int
	pending       []wv2PendingOp

	// User scripts and LoadHTML inline document map (main thread only).
	userScripts []protocol.UserScript
	scriptIDs   []string
	scriptGen   uint64
	htmlDocs    map[string]string
	htmlPending bool
	htmlFilters map[string]struct{}

	// Mute coalescing state (main thread only).
	muteInFlight time.Time

	// Background color state (protected by stateMu).
	transparent bool
	hasBG       bool
	bg          protocol.Background

	// Atomic and mutex-protected getters (safe from any goroutine).
	closed        atomic.Bool
	closedOnce    sync.Once
	browserExited atomic.Bool
	focused       atomic.Bool
	loading       atomic.Bool
	canGoBack     atomic.Bool
	canGoForward  atomic.Bool
	muted         atomic.Bool
	devToolsOpen  atomic.Bool
	zoomBits      atomic.Uint64
	cursor        atomic.Uintptr

	stateMu  sync.RWMutex
	urlStr   string
	titleStr string

	// In-flight async operations (EvalResult, CapturePNG, ClearBrowsingData)
	// and active scheme requests so Close() cancels everything cleanly.
	asyncMu       sync.Mutex
	nextAsyncID   uint64
	asyncWaiters  map[uint64]chan wv2AsyncResult
	schemeCancels map[uint64]context.CancelFunc

	// Window lifecycle listener unsubscribe handles.
	unsubClose func()
	unsubMove  func()
}

func newWindowsBackend(win *etch.Window, opts protocol.Options, cb protocol.Callbacks) (*windowsBackend, error) {
	if win == nil || win.IsDestroyed() {
		return nil, protocol.ErrClosed
	}
	if !win.SupportsEmbeddedViews() {
		return nil, protocol.ErrUnsupported
	}
	if _, err := locateWebView2Runtime(); err != nil {
		return nil, fmt.Errorf("%w: %v", protocol.ErrRuntimeUnavailable, err)
	}
	schemeNames, err := canonicalWV2Schemes(opts.Schemes)
	if err != nil {
		return nil, err
	}

	var (
		hasBG bool
		bg    protocol.Background
	)
	if opts.BackgroundColor != "" {
		parsed, err := protocol.ParseBackground(opts.BackgroundColor)
		if err != nil {
			return nil, err
		}
		if !opts.Transparent {
			if err := validateWV2BackgroundAlpha(parsed, opts.BackgroundColor); err != nil {
				return nil, err
			}
			hasBG = true
			bg = parsed
		}
	}

	zoom := opts.Zoom
	if zoom <= 0 || math.IsNaN(zoom) || math.IsInf(zoom, 0) {
		zoom = 1.0
	}

	nv, err := win.EmbedView(0)
	if err != nil {
		return nil, err
	}
	handles, ok := etchwin.EmbeddedViewHandles(nv)
	if !ok || handles.SurfaceHWND == 0 || handles.Visual == 0 {
		nv.Destroy()
		return nil, fmt.Errorf("%w: missing Windows DirectComposition embedded view handles", protocol.ErrUnsupported)
	}

	browserArgs := buildWV2BrowserArgs(opts)
	schemesKey := strings.Join(schemeNames, ",")
	dataDir := resolveWV2DataDir(opts.DataDir, browserArgs, schemesKey)
	var profileName string
	if opts.Ephemeral {
		profileName = fmt.Sprintf("etch-ephemeral-%d", wv2EphemeralSeq.Add(1))
	}

	b := &windowsBackend{
		win:           win,
		nv:            nv,
		opts:          opts,
		cb:            cb,
		schemeNames:   schemeNames,
		dataDir:       dataDir,
		browserArgs:   browserArgs,
		profileName:   profileName,
		surfaceHWND:   handles.SurfaceHWND,
		dcompDevice:   handles.DCompDevice,
		visual:        handles.Visual,
		userScripts:   slices.Clone(opts.UserScripts),
		htmlDocs:      make(map[string]string),
		htmlFilters:   make(map[string]struct{}),
		transparent:   opts.Transparent,
		hasBG:         hasBG,
		bg:            bg,
		asyncWaiters:  make(map[uint64]chan wv2AsyncResult),
		schemeCancels: make(map[uint64]context.CancelFunc),
	}
	b.zoomBits.Store(math.Float64bits(zoom))

	host, err := etchwin.SetEmbeddedViewDelegate(nv, &windowsEmbedDelegate{b: b})
	if err != nil {
		nv.Destroy()
		return nil, err
	}
	b.host = host

	b.unsubClose = win.OnClosed(func() {
		_ = b.Close()
	})
	b.unsubMove = win.OnMove(func() {
		if b.closed.Load() {
			return
		}
		b.onMainAsync(func() {
			if !b.closed.Load() && b.controller != 0 {
				wv2CtlNotifyParentWindowPositionChanged(b.controller)
			}
		})
	})

	// Capture Windows UI main thread ID, queue any initial HTML/URL navigation
	// strictly before subsequent callers, and start async WebView2 creation.
	etch.RunOnMain(func() {
		b.mainThreadID = windows.GetCurrentThreadId()
		if b.closed.Load() {
			return
		}
		if opts.HTML != "" {
			b.whenReadyMain(func() {
				b.loadHTMLMain(opts.HTML, opts.BaseURL)
			}, nil)
		} else if opts.URL != "" {
			b.whenReadyMain(func() {
				wv2Navigate(b.webview, utf16Ptr(opts.URL))
			}, nil)
		}
		acquireWV2Environment(b.dataDir, b.browserArgs, b.schemeNames, func(env uintptr, envErr error) {
			if b.closed.Load() {
				return
			}
			if envErr != nil || env == 0 {
				if envErr == nil {
					envErr = fmt.Errorf("%w: empty WebView2 environment", protocol.ErrRuntimeUnavailable)
				}
				b.failInitMain(envErr)
				return
			}
			comAddRef(env)
			b.env = env
			b.createControllerMain()
		})
	})

	return b, nil
}

func (b *windowsBackend) NativeView() *etch.NativeView { return b.nv }

func (b *windowsBackend) isMainThread() bool {
	return b.mainThreadID != 0 && windows.GetCurrentThreadId() == b.mainThreadID
}

func (b *windowsBackend) onMainAsync(fn func()) bool {
	if b.isMainThread() {
		fn()
		return true
	}
	return etch.PostOnMain(fn)
}

func (b *windowsBackend) whenReadyMain(run func(), fail func(error)) {
	switch {
	case b.closed.Load():
		if fail != nil {
			fail(protocol.ErrClosed)
		}
	case b.browserExited.Load():
		if fail != nil {
			fail(errors.New("etch-webview: browser-process-exited"))
		}
	case b.initErr != nil:
		if fail != nil {
			fail(b.initErr)
		}
	case b.ready && b.webview != 0:
		run()
	default:
		b.pending = append(b.pending, wv2PendingOp{run: run, fail: fail})
	}
}

func (b *windowsBackend) enqueue(run func()) error {
	if b.closed.Load() {
		return protocol.ErrClosed
	}
	if !b.onMainAsync(func() {
		b.whenReadyMain(run, nil)
	}) {
		return protocol.ErrClosed
	}
	return nil
}

func (b *windowsBackend) failInitMain(err error) {
	if b.initErr != nil {
		return
	}
	b.initErr = err
	pending := b.pending
	b.pending = nil
	for _, op := range pending {
		if op.fail != nil {
			op.fail(err)
		}
	}
	b.failAllAsync(err)
}

func (b *windowsBackend) createControllerMain() {
	if b.closed.Load() || b.env == 0 {
		return
	}
	hr := withCOMHandler(func(hr, comp uintptr) {
		if b.closed.Load() {
			if comp != 0 {
				if ctl := comQueryInterface(comp, &iidICoreWebView2Controller); ctl != 0 {
					wv2CtlClose(ctl)
					comRelease(ctl)
				}
			}
			return
		}
		if hrFailed(hr) || comp == 0 {
			b.handleCreateFailureMain(hr)
			return
		}
		comAddRef(comp)
		b.setupControllerMain(comp)
	}, func(h uintptr) uintptr {
		return b.invokeCreateCompositionController(h)
	})
	if hrFailed(hr) {
		b.handleCreateFailureMain(hr)
	}
}

func (b *windowsBackend) invokeCreateCompositionController(handler uintptr) uintptr {
	if b.opts.Ephemeral {
		env10 := comQueryInterface(b.env, &iidICoreWebView2Environment10)
		if env10 == 0 {
			return hrNoInterface
		}
		defer comRelease(env10)
		var ctlOpts uintptr
		if hr := wv2Env10CreateControllerOptions(env10, &ctlOpts); hrFailed(hr) || ctlOpts == 0 {
			return hr
		}
		defer comRelease(ctlOpts)
		if hr := wv2CtlOptsPutProfileName(ctlOpts, utf16Ptr(b.profileName)); hrFailed(hr) {
			return hr
		}
		if hr := wv2CtlOptsPutIsInPrivateModeEnabled(ctlOpts, 1); hrFailed(hr) {
			return hr
		}
		return wv2Env10CreateCompositionControllerWithOptions(env10, b.surfaceHWND, ctlOpts, handler)
	}

	env3 := comQueryInterface(b.env, &iidICoreWebView2Environment3)
	if env3 == 0 {
		return hrNoInterface
	}
	defer comRelease(env3)
	return wv2Env3CreateCompositionController(env3, b.surfaceHWND, handler)
}

func (b *windowsBackend) handleCreateFailureMain(hr uintptr) {
	err := hrError("CreateCoreWebView2CompositionController", hr)
	b.createAttempt++
	if hr == hrInvalidStat || b.createAttempt >= wv2CreateMaxAttempts {
		b.failInitMain(err)
		return
	}
	delay := time.Duration(b.createAttempt) * 250 * time.Millisecond
	time.AfterFunc(delay, func() {
		if b.closed.Load() {
			return
		}
		etch.PostOnMain(func() {
			if !b.closed.Load() && b.controller == 0 && b.initErr == nil {
				b.createControllerMain()
			}
		})
	})
}

func (b *windowsBackend) setupControllerMain(comp uintptr) {
	b.comp = comp
	b.comp3 = comQueryInterface(comp, &iidICoreWebView2CompositionController3)
	controller := comQueryInterface(comp, &iidICoreWebView2Controller)
	if controller == 0 {
		b.failInitMain(errors.New("etch-webview: composition controller does not expose ICoreWebView2Controller"))
		return
	}
	b.controller = controller
	b.controller3 = comQueryInterface(controller, &iidICoreWebView2Controller3)
	if b.visual != 0 {
		wv2CompPutRootVisualTarget(comp, b.visual)
	}
	wv2CtlGetCoreWebView2(controller, &b.webview)
	if b.webview == 0 {
		b.failInitMain(errors.New("etch-webview: failed to obtain ICoreWebView2"))
		return
	}
	wv2GetSettings(b.webview, &b.settings)

	// Configure core settings.
	if b.settings != 0 {
		wv2SetPutIsScriptEnabled(b.settings, 1)
		wv2SetPutIsWebMessageEnabled(b.settings, 1)
		wv2SetPutAreDefaultScriptDialogsEnabled(b.settings, 1)
		wv2SetPutIsStatusBarEnabled(b.settings, 0)
		wv2SetPutAreDevToolsEnabled(b.settings, boolArg(b.opts.DevTools))
		wv2SetPutAreDefaultContextMenusEnabled(b.settings, 1)
		if s3 := comQueryInterface(b.settings, &iidICoreWebView2Settings3); s3 != 0 {
			wv2Set3PutAreBrowserAcceleratorKeysEnabled(s3, boolArg(b.opts.DevTools))
			comRelease(s3)
		}
		if b.opts.UserAgent != "" {
			if s2 := comQueryInterface(b.settings, &iidICoreWebView2Settings2); s2 != 0 {
				wv2Set2PutUserAgent(s2, utf16Ptr(b.opts.UserAgent))
				comRelease(s2)
			}
		}
	}

	b.applyBackgroundMain()
	b.installUserScriptsMain()

	// Seed initial cursor and subscribe to composition/controller events.
	var initCursor uintptr
	if !hrFailed(wv2CompGetCursor(comp, &initCursor)) && initCursor != 0 {
		b.cursor.Store(initCursor)
	}

	var tok int64
	withCOMHandler(func(_, _ uintptr) {
		if b.closed.Load() || b.comp == 0 {
			return
		}
		var cur uintptr
		if !hrFailed(wv2CompGetCursor(b.comp, &cur)) {
			b.cursor.Store(cur)
			if b.host != nil {
				b.host.NotifyCursorChanged()
			}
		}
	}, func(h uintptr) uintptr {
		return wv2CompAddCursorChanged(comp, h, &tok)
	})

	withCOMHandler(func(_, _ uintptr) {
		b.focused.Store(true)
	}, func(h uintptr) uintptr {
		return wv2CtlAddGotFocus(controller, h, &tok)
	})

	withCOMHandler(func(_, _ uintptr) {
		b.focused.Store(false)
	}, func(h uintptr) uintptr {
		return wv2CtlAddLostFocus(controller, h, &tok)
	})

	withCOMHandler(func(_, args uintptr) {
		if b.closed.Load() || args == 0 {
			return
		}
		var reason int32
		wv2MoveFocusGetReason(args, &reason)
		wv2MoveFocusPutHandled(args, 1)
		if b.host != nil {
			b.host.TabOut(reason == moveFocusPrevious)
		}
	}, func(h uintptr) uintptr {
		return wv2CtlAddMoveFocusRequested(controller, h, &tok)
	})

	withCOMHandler(b.handleAcceleratorKey, func(h uintptr) uintptr {
		return wv2CtlAddAcceleratorKeyPressed(controller, h, &tok)
	})

	withCOMHandler(func(_, _ uintptr) {
		if b.closed.Load() || b.controller == 0 {
			return
		}
		var f float64
		if !hrFailed(wv2CtlGetZoomFactor(b.controller, &f)) && f > 0 {
			b.zoomBits.Store(math.Float64bits(f))
		}
	}, func(h uintptr) uintptr {
		return wv2CtlAddZoomFactorChanged(controller, h, &tok)
	})

	// Subscribe to ICoreWebView2 lifecycle, navigation, message, scheme, and
	// audio events.
	addWV := func(add func(self, handler uintptr, token *int64) uintptr, fn func(sender, args uintptr)) {
		withCOMHandler(fn, func(h uintptr) uintptr {
			return add(b.webview, h, &tok)
		})
	}
	addWV(wv2AddNavigationStarting, func(s, a uintptr) { b.onNavigationStartingMain(a, true) })
	addWV(wv2AddFrameNavigationStarting, func(s, a uintptr) { b.onNavigationStartingMain(a, false) })
	addWV(wv2AddContentLoading, b.onContentLoadingMain)
	addWV(wv2AddSourceChanged, b.onSourceChangedMain)
	addWV(wv2AddHistoryChanged, b.onHistoryChangedMain)
	addWV(wv2AddNavigationCompleted, b.onNavigationCompletedMain)
	addWV(wv2AddDocumentTitleChanged, b.onTitleChangedMain)
	addWV(wv2AddWebMessageReceived, b.onWebMessageReceivedMain)
	addWV(wv2AddNewWindowRequested, b.onNewWindowRequestedMain)
	addWV(wv2AddProcessFailed, b.onProcessFailedMain)
	addWV(wv2AddWebResourceRequested, b.onWebResourceRequestedMain)

	for _, scheme := range b.schemeNames {
		b.addResourceFilterMain(scheme + "://*")
	}

	if wv8 := comQueryInterface(b.webview, &iidICoreWebView2_8); wv8 != 0 {
		withCOMHandler(func(_, _ uintptr) {
			b.onMutedChangedMain()
		}, func(h uintptr) uintptr {
			return wv2_8AddIsMutedChanged(wv8, h, &tok)
		})
		comRelease(wv8)
		if b.muted.Load() {
			b.applyMutedMain()
		}
	}

	// Apply queued bounds/DPI/visibility, zoom, and focus.
	b.applyBoundsLockedMain(true, true, true)
	if z := math.Float64frombits(b.zoomBits.Load()); z > 0 && z != 1.0 {
		wv2CtlPutZoomFactor(controller, z)
	}
	if b.wantFocus {
		wv2CtlMoveFocus(controller, moveFocusProgrammatic)
	}

	// Mark ready and flush all pre-ready queued calls in order.
	b.ready = true
	pending := b.pending
	b.pending = nil
	for i, op := range pending {
		if b.closed.Load() {
			for _, rem := range pending[i:] {
				if rem.fail != nil {
					rem.fail(protocol.ErrClosed)
				}
			}
			return
		}
		if op.run != nil {
			op.run()
		}
	}
}

func (b *windowsBackend) applyBoundsLockedMain(syncBounds, syncDPI, syncVis bool) {
	if b.controller == 0 || !b.hasBounds {
		return
	}
	if syncDPI && b.controller3 != 0 && b.dpi > 0 {
		if !b.manualScale {
			wv2Ctl3PutBoundsMode(b.controller3, wv2BoundsModeUseRawPixels)
			wv2Ctl3PutShouldDetectMonitorScaleChanges(b.controller3, 0)
			b.manualScale = true
		}
		if b.appliedDPI != b.dpi {
			wv2Ctl3PutRasterizationScale(b.controller3, wv2ScaleForDPI(b.dpi))
			b.appliedDPI = b.dpi
		}
	}
	if syncBounds {
		if b.bounds.Right > b.bounds.Left && b.bounds.Bottom > b.bounds.Top {
			wv2CtlPutBounds(b.controller, b.bounds)
		}
		wv2CtlNotifyParentWindowPositionChanged(b.controller)
	}
	if syncVis {
		wv2CtlPutIsVisible(b.controller, boolArg(b.visible))
	}
}

// validateWV2BackgroundAlpha enforces WebView2's ICoreWebView2Controller2
// DefaultBackgroundColor invariant: only fully transparent (A == 0) or fully
// opaque (A == 255) alpha channels are supported by Edge WebView2.
func validateWV2BackgroundAlpha(bg protocol.Background, raw string) error {
	check := func(c protocol.Color) error {
		if c.A != 0 && c.A != 255 {
			return fmt.Errorf("%w: WebView2 DefaultBackgroundColor requires alpha 0 (transparent) or 255 (opaque), got alpha=%d in %q", protocol.ErrUnsupported, c.A, raw)
		}
		return nil
	}
	if err := check(bg.Light); err != nil {
		return err
	}
	if bg.Adaptive {
		if err := check(bg.Dark); err != nil {
			return err
		}
	}
	return nil
}

func (b *windowsBackend) applyBackgroundMain() {
	if b.controller == 0 {
		return
	}
	ctl2 := comQueryInterface(b.controller, &iidICoreWebView2Controller2)
	if ctl2 == 0 {
		return
	}
	defer comRelease(ctl2)

	b.stateMu.RLock()
	transparent, hasBG, bg := b.transparent, b.hasBG, b.bg
	b.stateMu.RUnlock()

	// COREWEBVIEW2_COLOR is struct { BYTE A, R, G, B }. WebView2 only permits
	// A == 0 (transparent) or A == 255 (opaque).
	color := wv2Color{A: 0xFF, R: 0xFF, G: 0xFF, B: 0xFF}
	switch {
	case hasBG:
		c := bg.Resolve(isWindowsDarkTheme())
		if c.A == 0 {
			color = wv2Color{}
		} else {
			color = wv2Color{A: 0xFF, R: c.R, G: c.G, B: c.B}
		}
	case transparent:
		color = wv2Color{}
	}
	wv2Ctl2PutDefaultBackgroundColor(ctl2, color)
}

func isWindowsDarkTheme() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, `SOFTWARE\Microsoft\Windows\CurrentVersion\Themes\Personalize`, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	val, _, err := k.GetIntegerValue("AppsUseLightTheme")
	if err != nil {
		return false
	}
	return val == 0
}

func (b *windowsBackend) addResourceFilterMain(pattern string) {
	if b.webview == 0 || pattern == "" {
		return
	}
	uriW := utf16Ptr(pattern)
	if wv22 := comQueryInterface(b.webview, &iidICoreWebView2_22); wv22 != 0 {
		hr := wv2_22AddWebResourceRequestedFilterWithRequestSourceKinds(wv22, uriW, webResourceContextAll, webResourceSourceDocument)
		comRelease(wv22)
		if !hrFailed(hr) {
			return
		}
	}
	wv2AddWebResourceRequestedFilter(b.webview, uriW, webResourceContextAll)
}

func (b *windowsBackend) installUserScriptsMain() {
	if b.webview == 0 {
		return
	}
	gen := b.scriptGen
	for _, us := range b.userScripts {
		src := formatWV2UserScript(us)
		withCOMHandler(func(hr, idPtr uintptr) {
			if hrFailed(hr) || idPtr == 0 || b.closed.Load() || b.webview == 0 {
				return
			}
			id := wstrFromPtr(idPtr)
			if b.scriptGen == gen {
				b.scriptIDs = append(b.scriptIDs, id)
			} else {
				wv2RemoveScriptToExecuteOnDocumentCreated(b.webview, utf16Ptr(id))
			}
		}, func(h uintptr) uintptr {
			return wv2AddScriptToExecuteOnDocumentCreated(b.webview, utf16Ptr(src), h)
		})
	}
}

func formatWV2UserScript(us protocol.UserScript) string {
	src := us.Source
	if us.InjectionTime == protocol.InjectDocumentEnd {
		src = "if(document.readyState===\"loading\"){document.addEventListener(\"DOMContentLoaded\",function(){\n" +
			src + "\n},{once:true});}else{(function(){\n" + src + "\n})();}"
	}
	if !us.AllFrames {
		src = "if(window===window.top){\n" + src + "\n}"
	}
	return src
}

// WebView2 event callbacks (Windows UI main thread).

func (b *windowsBackend) readSourceMain() string {
	if b.webview == 0 {
		return ""
	}
	var p uintptr
	if hrFailed(wv2GetSource(b.webview, &p)) {
		return ""
	}
	u := takeCoTaskWstr(p)
	b.stateMu.Lock()
	b.urlStr = u
	b.stateMu.Unlock()
	return u
}

func (b *windowsBackend) readTitleMain() string {
	if b.webview == 0 {
		return ""
	}
	var p uintptr
	if hrFailed(wv2GetDocumentTitle(b.webview, &p)) {
		return ""
	}
	t := takeCoTaskWstr(p)
	b.stateMu.Lock()
	b.titleStr = t
	b.stateMu.Unlock()
	return t
}

func (b *windowsBackend) refreshHistoryMain() {
	if b.webview == 0 {
		return
	}
	var back, fwd int32
	if !hrFailed(wv2GetCanGoBack(b.webview, &back)) {
		b.canGoBack.Store(back != 0)
	}
	if !hrFailed(wv2GetCanGoForward(b.webview, &fwd)) {
		b.canGoForward.Store(fwd != 0)
	}
}

func (b *windowsBackend) onNavigationStartingMain(args uintptr, isMainFrame bool) {
	if b.closed.Load() || args == 0 {
		return
	}
	var uriPtr uintptr
	wv2NavStartingGetURI(args, &uriPtr)
	uri := takeCoTaskWstr(uriPtr)
	var user int32
	wv2NavStartingGetIsUserInitiated(args, &user)

	if b.cb.OnNavigation != nil {
		decision := b.cb.OnNavigation(protocol.NavigationEvent{
			URL:           uri,
			IsMainFrame:   isMainFrame,
			UserInitiated: user != 0,
		})
		if decision == protocol.NavigationCancel {
			wv2NavStartingPutCancel(args, 1)
			return
		}
	}
	if !isMainFrame {
		return
	}
	if b.htmlPending {
		b.htmlPending = false
	} else if len(b.htmlDocs) > 0 {
		clear(b.htmlDocs)
	}
	b.loading.Store(true)
	if b.cb.OnLoadChanged != nil {
		b.cb.OnLoadChanged(protocol.LoadEvent{
			State: protocol.LoadStarted,
			URL:   uri,
		})
	}
}

func (b *windowsBackend) onContentLoadingMain(_, _ uintptr) {
	if b.closed.Load() {
		return
	}
	u := b.readSourceMain()
	if b.cb.OnLoadChanged != nil {
		b.cb.OnLoadChanged(protocol.LoadEvent{
			State: protocol.LoadCommitted,
			URL:   u,
		})
	}
}

func (b *windowsBackend) onSourceChangedMain(_, _ uintptr) {
	if b.closed.Load() {
		return
	}
	u := b.readSourceMain()
	if b.cb.OnURLChanged != nil {
		b.cb.OnURLChanged(u)
	}
}

func (b *windowsBackend) onHistoryChangedMain(_, _ uintptr) {
	if b.closed.Load() {
		return
	}
	b.refreshHistoryMain()
}

func (b *windowsBackend) onNavigationCompletedMain(_, args uintptr) {
	if b.closed.Load() || args == 0 {
		return
	}
	b.loading.Store(false)
	u := b.readSourceMain()
	b.readTitleMain()
	b.refreshHistoryMain()

	var ok int32
	wv2NavCompletedGetIsSuccess(args, &ok)
	if ok != 0 {
		if b.cb.OnLoadChanged != nil {
			b.cb.OnLoadChanged(protocol.LoadEvent{
				State: protocol.LoadFinished,
				URL:   u,
			})
		}
		return
	}
	var status int32
	wv2NavCompletedGetWebErrorStatus(args, &status)
	if status == webErrorStatusCanceled {
		return
	}
	if b.cb.OnLoadChanged != nil {
		b.cb.OnLoadChanged(protocol.LoadEvent{
			State: protocol.LoadFailed,
			URL:   u,
			Err:   fmt.Errorf("etch-webview: navigation failed (COREWEBVIEW2_WEB_ERROR_STATUS %d)", status),
		})
	}
}

func (b *windowsBackend) onTitleChangedMain(_, _ uintptr) {
	if b.closed.Load() {
		return
	}
	t := b.readTitleMain()
	if b.cb.OnTitleChanged != nil {
		b.cb.OnTitleChanged(t)
	}
}

func (b *windowsBackend) onWebMessageReceivedMain(_, args uintptr) {
	if b.closed.Load() || args == 0 {
		return
	}
	var srcPtr uintptr
	wv2MsgGetSource(args, &srcPtr)
	origin := protocol.OriginOf(takeCoTaskWstr(srcPtr))

	var bodyPtr uintptr
	if hrFailed(wv2MsgTryGetWebMessageAsString(args, &bodyPtr)) {
		if hrFailed(wv2MsgGetWebMessageAsJson(args, &bodyPtr)) {
			return
		}
	}
	body := takeCoTaskWstr(bodyPtr)
	if b.cb.OnMessage != nil {
		b.cb.OnMessage(protocol.MessageEvent{
			Origin: origin,
			Body:   body,
		})
	}
}

func (b *windowsBackend) onNewWindowRequestedMain(_, args uintptr) {
	if b.closed.Load() || args == 0 {
		return
	}
	wv2NewWinPutHandled(args, 1)
	var uriPtr uintptr
	wv2NewWinGetURI(args, &uriPtr)
	uri := takeCoTaskWstr(uriPtr)
	var user int32
	wv2NewWinGetIsUserInitiated(args, &user)
	if b.cb.OnNewWindow != nil {
		b.cb.OnNewWindow(protocol.NewWindowEvent{
			URL:           uri,
			UserInitiated: user != 0,
		})
	}
}

func classifyWV2ProcessFailure(kind int32) protocol.ProcessFailedEvent {
	ev := protocol.ProcessFailedEvent{
		Kind:        protocol.ProcessFailureUnknown,
		Reason:      fmt.Sprintf("process-failed-%d", kind),
		Recoverable: true,
	}
	switch kind {
	case processFailedBrowserExited:
		ev.Kind = protocol.ProcessFailureKilled
		ev.Reason = "browser-process-exited"
		ev.Recoverable = false
	case processFailedRenderExited:
		ev.Kind = protocol.ProcessFailureCrashed
		ev.Reason = "render-process-exited"
	case processFailedRenderUnresp:
		ev.Kind = protocol.ProcessFailureUnresponsive
		ev.Reason = "render-process-unresponsive"
	case processFailedFrameRenderExt:
		ev.Kind = protocol.ProcessFailureCrashed
		ev.Reason = "frame-render-process-exited"
	case processFailedGPUExited:
		ev.Kind = protocol.ProcessFailureCrashed
		ev.Reason = "gpu-process-exited"
	}
	return ev
}

func (b *windowsBackend) onProcessFailedMain(_, args uintptr) {
	if b.closed.Load() || args == 0 {
		return
	}
	var kind int32
	wv2ProcFailedGetKind(args, &kind)
	b.handleProcessFailedMain(kind)
}

func (b *windowsBackend) handleProcessFailedMain(kind int32) {
	if b.closed.Load() {
		return
	}
	ev := classifyWV2ProcessFailure(kind)
	failErr := fmt.Errorf("etch-webview: %s", ev.Reason)

	switch kind {
	case processFailedBrowserExited:
		b.browserExited.Store(true)
		b.loading.Store(false)
		// Evict the dead browser environment from the shared cache so future
		// WebViews spawn a fresh browser process cleanly.
		evictWV2EnvironmentMain(b.env)
		pending := b.pending
		b.pending = nil
		for _, op := range pending {
			if op.fail != nil {
				op.fail(failErr)
			}
		}
		b.failAllAsync(failErr)
	case processFailedRenderExited:
		b.loading.Store(false)
		// Fail in-flight EvalResult/CapturePNG calls immediately so callers
		// never hang waiting on a dead renderer, while preserving the
		// controller/webview so Reload or LoadURL/LoadHTML recovers cleanly.
		b.failAsyncWaiters(failErr)
	}

	if cb := b.cb.OnProcessFailed; cb != nil {
		cb(ev)
	}
}

// Custom URI schemes & LoadHTML baseURL handling.

func (b *windowsBackend) onWebResourceRequestedMain(_, args uintptr) {
	if b.closed.Load() || args == 0 || b.env == 0 {
		return
	}
	var req uintptr
	if hrFailed(wv2ResReqGetRequest(args, &req)) || req == 0 {
		return
	}
	defer comRelease(req)

	var uriPtr uintptr
	wv2ReqGetURI(req, &uriPtr)
	uri := takeCoTaskWstr(uriPtr)

	var resCtx int32
	wv2ResReqGetResourceContext(args, &resCtx)

	if resCtx == webResourceContextDocument {
		if html, ok := b.htmlDocs[uri]; ok {
			b.respondWebResourceMain(args, http.StatusOK, "OK", http.Header{
				"Content-Type":   {"text/html; charset=utf-8"},
				"Content-Length": {strconv.Itoa(len(html))},
			}, []byte(html))
			return
		}
	}

	handler, ok := protocol.FindSchemeHandler(b.opts.Schemes, uri)
	if !ok {
		return
	}

	var methodPtr uintptr
	wv2ReqGetMethod(req, &methodPtr)
	method := takeCoTaskWstr(methodPtr)
	hdr := readWV2RequestHeaders(req)
	if resCtx == webResourceContextMedia {
		if rng := hdr.Get("Range"); rng != "" {
			hdr.Set("Range", protocol.ClampOpenRange(rng, wv2MediaClampBytes))
		}
	}
	var body []byte
	var content uintptr
	if !hrFailed(wv2ReqGetContent(req, &content)) && content != 0 {
		body = readAllStream(content)
		comRelease(content)
	}

	var deferral uintptr
	if hrFailed(wv2ResReqGetDeferral(args, &deferral)) || deferral == 0 {
		return
	}
	comAddRef(args)

	reqCtx, cancel := context.WithCancel(context.Background())
	b.asyncMu.Lock()
	b.nextAsyncID++
	reqID := b.nextAsyncID
	b.schemeCancels[reqID] = cancel
	b.asyncMu.Unlock()

	sreq := protocol.SchemeRequest{
		Method: method,
		URL:    uri,
		Header: hdr,
		Body:   body,
	}

	go func() {
		resp, err := protocol.ServeSchemeRequest(reqCtx, handler, sreq)
		posted := etch.PostOnMain(func() {
			b.completeSchemeRequestMain(reqID, args, deferral, resp, err)
		})
		if !posted {
			b.asyncMu.Lock()
			delete(b.schemeCancels, reqID)
			b.asyncMu.Unlock()
			cancel()
		}
	}()
}

func (b *windowsBackend) completeSchemeRequestMain(reqID uint64, args, deferral uintptr, resp *protocol.SchemeResponse, err error) {
	b.asyncMu.Lock()
	cancel := b.schemeCancels[reqID]
	delete(b.schemeCancels, reqID)
	b.asyncMu.Unlock()
	if cancel != nil {
		cancel()
	}

	defer comRelease(args)
	defer comRelease(deferral)

	if !b.closed.Load() && b.env != 0 {
		if resp != nil {
			b.respondWebResourceMain(args, resp.StatusCode, resp.StatusText, resp.Header, resp.Body)
		} else if err != nil && !errors.Is(err, context.Canceled) {
			msg := []byte(err.Error())
			b.respondWebResourceMain(args, http.StatusBadGateway, http.StatusText(http.StatusBadGateway), http.Header{
				"Content-Type":   {"text/plain; charset=utf-8"},
				"Content-Length": {strconv.Itoa(len(msg))},
			}, msg)
		}
	}
	wv2DeferralComplete(deferral)
}

func (b *windowsBackend) respondWebResourceMain(args uintptr, status int, reason string, header http.Header, body []byte) {
	if b.env == 0 {
		return
	}
	if status == 0 {
		status = http.StatusOK
	}
	if reason == "" {
		reason = http.StatusText(status)
		if reason == "" {
			reason = "OK"
		}
	}
	stream := newMemStream(body)
	var resp uintptr
	hr := wv2EnvCreateWebResourceResponse(b.env, stream, int32(status), utf16Ptr(reason), utf16Ptr(""), &resp)
	comRelease(stream)
	if hrFailed(hr) || resp == 0 {
		return
	}
	defer comRelease(resp)

	if len(header) > 0 {
		var respHdrs uintptr
		if !hrFailed(wv2RespGetHeaders(resp, &respHdrs)) && respHdrs != 0 {
			for k, vals := range header {
				kw := utf16Ptr(k)
				for _, v := range vals {
					wv2RespHdrAppendHeader(respHdrs, kw, utf16Ptr(v))
				}
			}
			comRelease(respHdrs)
		}
	}
	wv2ResReqPutResponse(args, resp)
}

func readWV2RequestHeaders(req uintptr) http.Header {
	h := make(http.Header)
	var headers, iter uintptr
	if hrFailed(wv2ReqGetHeaders(req, &headers)) || headers == 0 {
		return h
	}
	defer comRelease(headers)
	if hrFailed(wv2HeadersGetIterator(headers, &iter)) || iter == 0 {
		return h
	}
	defer comRelease(iter)
	for {
		var has int32
		if hrFailed(wv2IterGetHasCurrentHeader(iter, &has)) || has == 0 {
			return h
		}
		var namePtr, valPtr uintptr
		if !hrFailed(wv2IterGetCurrentHeader(iter, &namePtr, &valPtr)) {
			h.Add(takeCoTaskWstr(namePtr), takeCoTaskWstr(valPtr))
		}
		var more int32
		if hrFailed(wv2IterMoveNext(iter, &more)) || more == 0 {
			return h
		}
	}
}

// DevTools protocol helper (main thread only).

func (b *windowsBackend) callDevToolsMain(method, params string, done func(result string, err error)) {
	if b.closed.Load() || b.webview == 0 {
		if done != nil {
			done("", protocol.ErrClosed)
		}
		return
	}
	var called atomic.Bool
	finish := func(res string, err error) {
		if done != nil && called.CompareAndSwap(false, true) {
			done(res, err)
		}
	}
	hr := withCOMHandler(func(hr, resPtr uintptr) {
		res := wstrFromPtr(resPtr)
		if hrFailed(hr) {
			finish(res, hrError(method, hr))
			return
		}
		finish(res, nil)
	}, func(h uintptr) uintptr {
		return wv2CallDevToolsProtocolMethod(b.webview, utf16Ptr(method), utf16Ptr(params), h)
	})
	if hrFailed(hr) {
		finish("", hrError(method, hr))
	}
}

// Async request registration & waiting (safe from any goroutine, including the
// Windows UI main thread via nested message pump!).

func (b *windowsBackend) registerAsync() (uint64, chan wv2AsyncResult, bool) {
	b.asyncMu.Lock()
	defer b.asyncMu.Unlock()
	if b.closed.Load() {
		return 0, nil, false
	}
	b.nextAsyncID++
	id := b.nextAsyncID
	ch := make(chan wv2AsyncResult, 1)
	b.asyncWaiters[id] = ch
	return id, ch, true
}

func (b *windowsBackend) completeAsync(id uint64, res wv2AsyncResult) {
	b.asyncMu.Lock()
	ch := b.asyncWaiters[id]
	delete(b.asyncWaiters, id)
	b.asyncMu.Unlock()
	if ch != nil {
		ch <- res
		if b.mainThreadID != 0 {
			winPostThreadMessageW(b.mainThreadID, wmNull, 0, 0)
		}
	}
}

func (b *windowsBackend) cancelAsync(id uint64) {
	b.asyncMu.Lock()
	delete(b.asyncWaiters, id)
	b.asyncMu.Unlock()
}

func (b *windowsBackend) failAsyncWaiters(err error) {
	b.asyncMu.Lock()
	waiters := b.asyncWaiters
	b.asyncWaiters = make(map[uint64]chan wv2AsyncResult)
	b.asyncMu.Unlock()

	for _, ch := range waiters {
		ch <- wv2AsyncResult{err: err}
	}
	if len(waiters) > 0 && b.mainThreadID != 0 {
		winPostThreadMessageW(b.mainThreadID, wmNull, 0, 0)
	}
}

func (b *windowsBackend) failAllAsync(err error) {
	b.asyncMu.Lock()
	waiters := b.asyncWaiters
	b.asyncWaiters = make(map[uint64]chan wv2AsyncResult)
	cancels := b.schemeCancels
	b.schemeCancels = make(map[uint64]context.CancelFunc)
	b.asyncMu.Unlock()

	for _, ch := range waiters {
		ch <- wv2AsyncResult{err: err}
	}
	for _, c := range cancels {
		c()
	}
	if b.mainThreadID != 0 {
		winPostThreadMessageW(b.mainThreadID, wmNull, 0, 0)
	}
}

func (b *windowsBackend) waitAsync(ctx context.Context, id uint64, ch <-chan wv2AsyncResult) (wv2AsyncResult, error) {
	if b.isMainThread() {
		return b.pumpWin32Until(ctx, id, ch)
	}
	select {
	case res := <-ch:
		return res, res.err
	case <-ctx.Done():
		b.cancelAsync(id)
		return wv2AsyncResult{}, ctx.Err()
	}
}

const (
	pmRemove           = 0x0001
	qsAllInput         = 0x04FF
	mwmoInputAvailable = 0x0004
)

func (b *windowsBackend) pumpWin32Until(ctx context.Context, id uint64, ch <-chan wv2AsyncResult) (wv2AsyncResult, error) {
	done := make(chan struct{})
	defer close(done)
	if ctx.Done() != nil {
		go func() {
			select {
			case <-ctx.Done():
				winPostThreadMessageW(b.mainThreadID, wmNull, 0, 0)
			case <-done:
			}
		}()
	}

	var msg winMSG
	for {
		select {
		case res := <-ch:
			return res, res.err
		default:
		}
		if err := ctx.Err(); err != nil {
			b.cancelAsync(id)
			return wv2AsyncResult{}, err
		}
		pumped := false
		for {
			if winPeekMessageW(&msg, 0, 0, 0, pmRemove) == 0 {
				break
			}
			pumped = true
			if msg.Message == 0x0012 { // WM_QUIT
				winPostThreadMessageW(b.mainThreadID, 0x0012, msg.WParam, msg.LParam)
				b.cancelAsync(id)
				return wv2AsyncResult{}, protocol.ErrClosed
			}
			winTranslateMessage(&msg)
			winDispatchMessageW(&msg)
			select {
			case res := <-ch:
				return res, res.err
			default:
			}
		}
		if !pumped {
			winMsgWaitForMultipleObjectsEx(0, 0, 10, qsAllInput, mwmoInputAvailable)
		}
	}
}

// protocol.Page implementation (all methods safe from any goroutine).

func (b *windowsBackend) LoadURL(rawURL string) error {
	return b.enqueue(func() {
		wv2Navigate(b.webview, utf16Ptr(rawURL))
	})
}

func (b *windowsBackend) LoadHTML(html, baseURL string) error {
	return b.enqueue(func() {
		b.loadHTMLMain(html, baseURL)
	})
}

func (b *windowsBackend) loadHTMLMain(html, baseURL string) {
	if !shouldServeHTMLAtBase(baseURL) {
		wv2NavigateToString(b.webview, utf16Ptr(html))
		return
	}
	target := canonicalHTMLBaseURL(baseURL)
	b.htmlDocs[target] = html
	if target != baseURL {
		b.htmlDocs[baseURL] = html
	}
	b.htmlPending = true
	if _, hasScheme := protocol.FindSchemeHandler(b.opts.Schemes, target); !hasScheme {
		if _, seen := b.htmlFilters[target]; !seen {
			b.htmlFilters[target] = struct{}{}
			b.addResourceFilterMain(target)
		}
	}
	wv2Navigate(b.webview, utf16Ptr(target))
}

func shouldServeHTMLAtBase(baseURL string) bool {
	trimmed := strings.TrimSpace(baseURL)
	if trimmed == "" {
		return false
	}
	scheme, _, ok := strings.Cut(trimmed, ":")
	return ok && !strings.EqualFold(scheme, "about")
}

func canonicalHTMLBaseURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return raw
	}
	if u.Host != "" && u.Path == "" {
		u.Path = "/"
	}
	return u.String()
}

func (b *windowsBackend) Reload(ignoreCache bool) error {
	return b.enqueue(func() {
		if ignoreCache {
			b.callDevToolsMain("Page.reload", `{"ignoreCache":true}`, func(_ string, err error) {
				if err != nil && !b.closed.Load() && b.webview != 0 {
					wv2Reload(b.webview)
				}
			})
			return
		}
		wv2Reload(b.webview)
	})
}

func (b *windowsBackend) StopLoading() error {
	return b.enqueue(func() { wv2Stop(b.webview) })
}

func (b *windowsBackend) GoBack() error {
	return b.enqueue(func() { wv2GoBack(b.webview) })
}

func (b *windowsBackend) GoForward() error {
	return b.enqueue(func() { wv2GoForward(b.webview) })
}

func (b *windowsBackend) CanGoBack() bool    { return b.canGoBack.Load() }
func (b *windowsBackend) CanGoForward() bool { return b.canGoForward.Load() }
func (b *windowsBackend) IsLoading() bool    { return b.loading.Load() }

func (b *windowsBackend) URL() string {
	b.stateMu.RLock()
	defer b.stateMu.RUnlock()
	return b.urlStr
}

func (b *windowsBackend) Title() string {
	b.stateMu.RLock()
	defer b.stateMu.RUnlock()
	return b.titleStr
}

func (b *windowsBackend) Eval(js string) error {
	return b.enqueue(func() {
		withCOMHandler(func(_, _ uintptr) {}, func(h uintptr) uintptr {
			return wv2ExecuteScript(b.webview, utf16Ptr(js), h)
		})
	})
}

func (b *windowsBackend) EvalResult(ctx context.Context, js string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	id, ch, ok := b.registerAsync()
	if !ok {
		return "", protocol.ErrClosed
	}

	paramsBytes, err := json.Marshal(struct {
		Expression    string `json:"expression"`
		AwaitPromise  bool   `json:"awaitPromise"`
		ReturnByValue bool   `json:"returnByValue"`
	}{
		Expression:    js,
		AwaitPromise:  true,
		ReturnByValue: true,
	})
	if err != nil {
		b.cancelAsync(id)
		return "", err
	}

	posted := b.onMainAsync(func() {
		b.whenReadyMain(func() {
			if ctx.Err() != nil {
				b.completeAsync(id, wv2AsyncResult{err: ctx.Err()})
				return
			}
			b.callDevToolsMain("Runtime.evaluate", string(paramsBytes), func(raw string, callErr error) {
				if callErr != nil {
					b.completeAsync(id, wv2AsyncResult{err: decodeCDPProtoError(raw, callErr)})
					return
				}
				val, evalErr := decodeCDPEvalResult(raw)
				b.completeAsync(id, wv2AsyncResult{str: val, err: evalErr})
			})
		}, func(err error) {
			b.completeAsync(id, wv2AsyncResult{err: err})
		})
	})
	if !posted {
		b.cancelAsync(id)
		return "", protocol.ErrClosed
	}

	res, err := b.waitAsync(ctx, id, ch)
	if err != nil {
		return "", err
	}
	return res.str, nil
}

func decodeCDPProtoError(raw string, err error) error {
	var payload struct {
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(raw), &payload) == nil && payload.Error != nil {
		if payload.Error.Code == -32000 && strings.Contains(payload.Error.Message, "navigated or closed") {
			return protocol.ErrNavigated
		}
		if payload.Error.Message != "" {
			return &protocol.EvalError{Message: payload.Error.Message}
		}
	}
	return &protocol.EvalError{Message: err.Error()}
}

func decodeCDPEvalResult(raw string) (string, error) {
	var out struct {
		Result struct {
			Type                string          `json:"type"`
			Subtype             string          `json:"subtype"`
			Value               json.RawMessage `json:"value"`
			UnserializableValue string          `json:"unserializableValue"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception *struct {
				Description string `json:"description"`
				Value       any    `json:"value"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return "", fmt.Errorf("%w: decode CDP result: %v", protocol.ErrEvalFailed, err)
	}
	if d := out.ExceptionDetails; d != nil {
		msg := d.Text
		if d.Exception != nil {
			if d.Exception.Description != "" {
				msg = d.Exception.Description
			} else if d.Exception.Value != nil {
				msg = fmt.Sprint(d.Exception.Value)
			}
		}
		return "", &protocol.EvalError{Message: msg}
	}
	if out.Result.Type == "undefined" || out.Result.Subtype == "null" || len(out.Result.Value) == 0 {
		return "null", nil
	}
	return string(out.Result.Value), nil
}

func (b *windowsBackend) SetUserScripts(scripts []protocol.UserScript) error {
	if b.closed.Load() {
		return protocol.ErrClosed
	}
	cloned := slices.Clone(scripts)
	if !b.onMainAsync(func() {
		if b.closed.Load() {
			return
		}
		b.userScripts = protocol.MergeUserScripts(b.userScripts, cloned)
		if b.webview == 0 {
			return
		}
		b.scriptGen++
		for _, id := range b.scriptIDs {
			wv2RemoveScriptToExecuteOnDocumentCreated(b.webview, utf16Ptr(id))
		}
		b.scriptIDs = nil
		b.installUserScriptsMain()
	}) {
		return protocol.ErrClosed
	}
	return nil
}

func (b *windowsBackend) SetBackgroundColor(color string) error {
	if b.closed.Load() {
		return protocol.ErrClosed
	}
	var (
		hasBG       bool
		bg          protocol.Background
		transparent = b.opts.Transparent
	)
	if color != "" {
		parsed, err := protocol.ParseBackground(color)
		if err != nil {
			return err
		}
		if err := validateWV2BackgroundAlpha(parsed, color); err != nil {
			return err
		}
		hasBG = true
		bg = parsed
		transparent = !parsed.Adaptive && parsed.Light.IsTransparent()
	}
	b.stateMu.Lock()
	b.transparent = transparent
	b.hasBG = hasBG
	b.bg = bg
	b.stateMu.Unlock()

	return b.enqueue(func() {
		b.applyBackgroundMain()
	})
}

func (b *windowsBackend) SetZoom(factor float64) error {
	if b.closed.Load() {
		return protocol.ErrClosed
	}
	if factor <= 0 || math.IsNaN(factor) || math.IsInf(factor, 0) {
		return fmt.Errorf("etch-webview: invalid zoom factor %v", factor)
	}
	b.zoomBits.Store(math.Float64bits(factor))
	return b.enqueue(func() {
		if b.controller != 0 {
			wv2CtlPutZoomFactor(b.controller, factor)
		}
	})
}

func (b *windowsBackend) Zoom() float64 {
	return math.Float64frombits(b.zoomBits.Load())
}

func (b *windowsBackend) SetMuted(muted bool) error {
	if b.closed.Load() {
		return protocol.ErrClosed
	}
	b.muted.Store(muted)
	return b.enqueue(func() {
		if b.muteInFlight.IsZero() || time.Since(b.muteInFlight) >= wv2MutePutTimeout {
			b.applyMutedMain()
		}
	})
}

func (b *windowsBackend) applyMutedMain() {
	b.muteInFlight = time.Time{}
	if b.webview == 0 {
		return
	}
	wv8 := comQueryInterface(b.webview, &iidICoreWebView2_8)
	if wv8 == 0 {
		return
	}
	defer comRelease(wv8)
	want := b.muted.Load()
	var cur int32
	if hrFailed(wv2_8GetIsMuted(wv8, &cur)) || (cur != 0) != want {
		b.muteInFlight = time.Now()
	}
	wv2_8PutIsMuted(wv8, boolArg(want))
}

func (b *windowsBackend) onMutedChangedMain() {
	b.muteInFlight = time.Time{}
	if b.closed.Load() || b.webview == 0 {
		return
	}
	wv8 := comQueryInterface(b.webview, &iidICoreWebView2_8)
	if wv8 == 0 {
		return
	}
	var cur int32
	bad := hrFailed(wv2_8GetIsMuted(wv8, &cur))
	comRelease(wv8)
	want := b.muted.Load()
	if bad || (cur != 0) != want {
		b.applyMutedMain()
	}
}

func (b *windowsBackend) IsMuted() bool { return b.muted.Load() }

func (b *windowsBackend) OpenDevTools() error {
	if b.closed.Load() {
		return protocol.ErrClosed
	}
	if !b.opts.DevTools {
		return protocol.ErrUnsupported
	}
	return b.enqueue(func() {
		if !hrFailed(wv2OpenDevToolsWindow(b.webview)) {
			b.devToolsOpen.Store(true)
		}
	})
}

func (b *windowsBackend) CloseDevTools() error {
	if b.closed.Load() {
		return protocol.ErrClosed
	}
	return protocol.ErrUnsupported
}

func (b *windowsBackend) IsDevToolsOpen() bool { return b.devToolsOpen.Load() }

func (b *windowsBackend) CapturePNG(ctx context.Context) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id, ch, ok := b.registerAsync()
	if !ok {
		return nil, protocol.ErrClosed
	}

	posted := b.onMainAsync(func() {
		b.whenReadyMain(func() {
			if ctx.Err() != nil {
				b.completeAsync(id, wv2AsyncResult{err: ctx.Err()})
				return
			}
			stream := newMemStream(nil)
			if stream == 0 {
				b.completeAsync(id, wv2AsyncResult{err: errors.New("etch-webview: SHCreateMemStream failed")})
				return
			}
			var releaseOnce sync.Once
			releaseStream := func() {
				releaseOnce.Do(func() { comRelease(stream) })
			}
			hr := withCOMHandlerCleanup(func(hr, _ uintptr) {
				defer releaseStream()
				if hrFailed(hr) {
					b.completeAsync(id, wv2AsyncResult{err: hrError("CapturePreview", hr)})
					return
				}
				if err := seekStreamStart(stream); err != nil {
					b.completeAsync(id, wv2AsyncResult{err: err})
					return
				}
				data := readAllStream(stream)
				b.completeAsync(id, wv2AsyncResult{bytes: data})
			}, releaseStream, func(h uintptr) uintptr {
				return wv2CapturePreview(b.webview, capturePreviewFormatPNG, stream, h)
			})
			if hrFailed(hr) {
				releaseStream()
				b.completeAsync(id, wv2AsyncResult{err: hrError("CapturePreview", hr)})
			}
		}, func(err error) {
			b.completeAsync(id, wv2AsyncResult{err: err})
		})
	})
	if !posted {
		b.cancelAsync(id)
		return nil, protocol.ErrClosed
	}

	res, err := b.waitAsync(ctx, id, ch)
	if err != nil {
		return nil, err
	}
	return res.bytes, nil
}

func (b *windowsBackend) ClearBrowsingData(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	id, ch, ok := b.registerAsync()
	if !ok {
		return protocol.ErrClosed
	}

	posted := b.onMainAsync(func() {
		b.whenReadyMain(func() {
			if ctx.Err() != nil {
				b.completeAsync(id, wv2AsyncResult{err: ctx.Err()})
				return
			}
			wv13 := comQueryInterface(b.webview, &iidICoreWebView2_13)
			if wv13 == 0 {
				b.completeAsync(id, wv2AsyncResult{err: fmt.Errorf("%w: WebView2 runtime lacks ICoreWebView2_13", protocol.ErrUnsupported)})
				return
			}
			var profile uintptr
			hr := wv2_13GetProfile(wv13, &profile)
			comRelease(wv13)
			if hrFailed(hr) || profile == 0 {
				b.completeAsync(id, wv2AsyncResult{err: hrError("get_Profile", hr)})
				return
			}
			p2 := comQueryInterface(profile, &iidICoreWebView2Profile2)
			comRelease(profile)
			if p2 == 0 {
				b.completeAsync(id, wv2AsyncResult{err: fmt.Errorf("%w: WebView2 runtime lacks ICoreWebView2Profile2", protocol.ErrUnsupported)})
				return
			}
			defer comRelease(p2)
			callHR := withCOMHandler(func(resHR, _ uintptr) {
				if hrFailed(resHR) {
					b.completeAsync(id, wv2AsyncResult{err: hrError("ClearBrowsingDataAll", resHR)})
					return
				}
				b.completeAsync(id, wv2AsyncResult{})
			}, func(h uintptr) uintptr {
				return wv2Profile2ClearBrowsingDataAll(p2, h)
			})
			if hrFailed(callHR) {
				b.completeAsync(id, wv2AsyncResult{err: hrError("ClearBrowsingDataAll", callHR)})
			}
		}, func(err error) {
			b.completeAsync(id, wv2AsyncResult{err: err})
		})
	})
	if !posted {
		b.cancelAsync(id)
		return protocol.ErrClosed
	}

	_, err := b.waitAsync(ctx, id, ch)
	return err
}

func (b *windowsBackend) Focus() {
	if b.closed.Load() {
		return
	}
	b.onMainAsync(func() {
		if b.closed.Load() {
			return
		}
		b.wantFocus = true
		if b.controller != 0 {
			wv2CtlMoveFocus(b.controller, moveFocusProgrammatic)
		}
	})
}

func (b *windowsBackend) Blur() {
	if b.closed.Load() || b.nv == nil {
		return
	}
	b.nv.Blur()
}

func (b *windowsBackend) IsClosed() bool { return b.closed.Load() }

func (b *windowsBackend) Close() error {
	if !b.closed.CompareAndSwap(false, true) {
		return nil
	}
	if b.unsubClose != nil {
		b.unsubClose()
		b.unsubClose = nil
	}
	if b.unsubMove != nil {
		b.unsubMove()
		b.unsubMove = nil
	}
	b.failAllAsync(protocol.ErrClosed)

	teardown := func() {
		pending := b.pending
		b.pending = nil
		for _, op := range pending {
			if op.fail != nil {
				op.fail(protocol.ErrClosed)
			}
		}

		if b.nv != nil && !b.nv.IsDestroyed() {
			_, _ = etchwin.SetEmbeddedViewDelegate(b.nv, nil)
		}
		b.host = nil

		if b.comp != 0 {
			wv2CompPutRootVisualTarget(b.comp, 0)
		}
		if b.controller != 0 {
			wv2CtlClose(b.controller)
		}
		comRelease(b.settings)
		comRelease(b.webview)
		comRelease(b.controller3)
		comRelease(b.controller)
		comRelease(b.comp3)
		comRelease(b.comp)
		comRelease(b.env)
		b.settings = 0
		b.webview = 0
		b.controller3 = 0
		b.controller = 0
		b.comp3 = 0
		b.comp = 0
		b.env = 0
		b.ready = false
		clear(b.htmlDocs)
		clear(b.htmlFilters)

		if b.nv != nil {
			b.nv.Destroy()
		}
	}

	if b.isMainThread() {
		teardown()
	} else {
		etch.RunOnMain(teardown)
	}

	b.closedOnce.Do(func() {
		if b.cb.OnClosed != nil {
			b.cb.OnClosed()
		}
	})
	return nil
}
