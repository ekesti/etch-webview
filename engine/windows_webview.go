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
	"unsafe"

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
	visible     bool
	hasBounds   bool
	wantFocus   bool

	// WebView2 COM interface pointers (main thread only).
	env        uintptr // borrowed from wv2EnvCache (do not release on Close)
	comp       uintptr // ICoreWebView2CompositionController*
	comp3      uintptr // ICoreWebView2CompositionController3*
	controller uintptr // ICoreWebView2Controller*
	webview    uintptr // ICoreWebView2*
	settings   uintptr // ICoreWebView2Settings*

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
	closed       atomic.Bool
	closedOnce   sync.Once
	focused      atomic.Bool
	loading      atomic.Bool
	canGoBack    atomic.Bool
	canGoForward atomic.Bool
	muted        atomic.Bool
	devToolsOpen atomic.Bool
	zoomBits     atomic.Uint64
	cursor       atomic.Uintptr

	stateMu  sync.RWMutex
	urlStr   string
	titleStr string

	// In-flight async operations (EvalResult, CapturePNG, ClearBrowsingData)
	// and active scheme requests so Close() cancels everything cleanly.
	asyncMu       sync.Mutex
	nextAsyncID   uint64
	asyncWaiters  map[uint64]chan wv2AsyncResult
	schemeCancels map[uint64]context.CancelFunc

	// Window close listener unsubscribe handle.
	unsubClose func()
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
				comCall(b.webview, wvNavigate, uintptr(unsafe.Pointer(utf16Ptr(opts.URL))))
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
					comCall(ctl, ctlClose)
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
		if hr := comCall(env10, env10CreateControllerOptions, uintptr(unsafe.Pointer(&ctlOpts))); hrFailed(hr) || ctlOpts == 0 {
			return hr
		}
		defer comRelease(ctlOpts)
		if hr := comCall(ctlOpts, ctlOptsPutProfileName, uintptr(unsafe.Pointer(utf16Ptr(b.profileName)))); hrFailed(hr) {
			return hr
		}
		if hr := comCall(ctlOpts, ctlOptsPutIsInPrivateModeEnabled, 1); hrFailed(hr) {
			return hr
		}
		return comCall(env10, env10CreateCompositionControllerWithOptions, b.surfaceHWND, ctlOpts, handler)
	}

	env3 := comQueryInterface(b.env, &iidICoreWebView2Environment3)
	if env3 == 0 {
		return hrNoInterface
	}
	defer comRelease(env3)
	return comCall(env3, env3CreateCompositionController, b.surfaceHWND, handler)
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
	if b.visual != 0 {
		comCall(comp, compPutRootVisualTarget, b.visual)
	}
	comCall(controller, ctlGetCoreWebView2, uintptr(unsafe.Pointer(&b.webview)))
	if b.webview == 0 {
		b.failInitMain(errors.New("etch-webview: failed to obtain ICoreWebView2"))
		return
	}
	comCall(b.webview, wvGetSettings, uintptr(unsafe.Pointer(&b.settings)))

	// Configure core settings.
	if b.settings != 0 {
		comCall(b.settings, setPutIsScriptEnabled, 1)
		comCall(b.settings, setPutIsWebMessageEnabled, 1)
		comCall(b.settings, setPutAreDefaultScriptDialogsEnabled, 1)
		comCall(b.settings, setPutIsStatusBarEnabled, 0)
		comCall(b.settings, setPutAreDevToolsEnabled, boolArg(b.opts.DevTools))
		comCall(b.settings, setPutAreDefaultContextMenusEnabled, 1)
		if s3 := comQueryInterface(b.settings, &iidICoreWebView2Settings3); s3 != 0 {
			comCall(s3, set3PutAreBrowserAcceleratorKeysEnabled, boolArg(b.opts.DevTools))
			comRelease(s3)
		}
		if b.opts.UserAgent != "" {
			if s2 := comQueryInterface(b.settings, &iidICoreWebView2Settings2); s2 != 0 {
				comCall(s2, set2PutUserAgent, uintptr(unsafe.Pointer(utf16Ptr(b.opts.UserAgent))))
				comRelease(s2)
			}
		}
	}

	b.applyBackgroundMain()
	b.installUserScriptsMain()

	// Seed initial cursor and subscribe to composition/controller events.
	var initCursor uintptr
	if !hrFailed(comCall(comp, compGetCursor, uintptr(unsafe.Pointer(&initCursor)))) && initCursor != 0 {
		b.cursor.Store(initCursor)
	}

	var tok int64
	withCOMHandler(func(_, _ uintptr) {
		if b.closed.Load() || b.comp == 0 {
			return
		}
		var cur uintptr
		if !hrFailed(comCall(b.comp, compGetCursor, uintptr(unsafe.Pointer(&cur)))) {
			b.cursor.Store(cur)
			if b.host != nil {
				b.host.NotifyCursorChanged()
			}
		}
	}, func(h uintptr) uintptr {
		return comCall(comp, compAddCursorChanged, h, uintptr(unsafe.Pointer(&tok)))
	})

	withCOMHandler(func(_, _ uintptr) {
		b.focused.Store(true)
	}, func(h uintptr) uintptr {
		return comCall(controller, ctlAddGotFocus, h, uintptr(unsafe.Pointer(&tok)))
	})

	withCOMHandler(func(_, _ uintptr) {
		b.focused.Store(false)
	}, func(h uintptr) uintptr {
		return comCall(controller, ctlAddLostFocus, h, uintptr(unsafe.Pointer(&tok)))
	})

	withCOMHandler(func(_, args uintptr) {
		if b.closed.Load() || args == 0 {
			return
		}
		var reason int32
		comCall(args, moveFocusGetReason, uintptr(unsafe.Pointer(&reason)))
		comCall(args, moveFocusPutHandled, 1)
		if b.host != nil {
			b.host.TabOut(reason == moveFocusPrevious)
		}
	}, func(h uintptr) uintptr {
		return comCall(controller, ctlAddMoveFocusRequested, h, uintptr(unsafe.Pointer(&tok)))
	})

	withCOMHandler(b.handleAcceleratorKey, func(h uintptr) uintptr {
		return comCall(controller, ctlAddAcceleratorKeyPressed, h, uintptr(unsafe.Pointer(&tok)))
	})

	withCOMHandler(func(_, _ uintptr) {
		if b.closed.Load() || b.controller == 0 {
			return
		}
		var f float64
		if !hrFailed(comCall(b.controller, ctlGetZoomFactor, uintptr(unsafe.Pointer(&f)))) && f > 0 {
			b.zoomBits.Store(math.Float64bits(f))
		}
	}, func(h uintptr) uintptr {
		return comCall(controller, ctlAddZoomFactorChanged, h, uintptr(unsafe.Pointer(&tok)))
	})

	// Subscribe to ICoreWebView2 lifecycle, navigation, message, scheme, and
	// audio events.
	addWV := func(slot int, fn func(sender, args uintptr)) {
		withCOMHandler(fn, func(h uintptr) uintptr {
			return comCall(b.webview, slot, h, uintptr(unsafe.Pointer(&tok)))
		})
	}
	addWV(wvAddNavigationStarting, func(s, a uintptr) { b.onNavigationStartingMain(a, true) })
	addWV(wvAddFrameNavigationStarting, func(s, a uintptr) { b.onNavigationStartingMain(a, false) })
	addWV(wvAddContentLoading, b.onContentLoadingMain)
	addWV(wvAddSourceChanged, b.onSourceChangedMain)
	addWV(wvAddHistoryChanged, b.onHistoryChangedMain)
	addWV(wvAddNavigationCompleted, b.onNavigationCompletedMain)
	addWV(wvAddDocumentTitleChanged, b.onTitleChangedMain)
	addWV(wvAddWebMessageReceived, b.onWebMessageReceivedMain)
	addWV(wvAddNewWindowRequested, b.onNewWindowRequestedMain)
	addWV(wvAddProcessFailed, b.onProcessFailedMain)
	addWV(wvAddWebResourceRequested, b.onWebResourceRequestedMain)

	for _, scheme := range b.schemeNames {
		b.addResourceFilterMain(scheme + "://*")
	}

	if wv8 := comQueryInterface(b.webview, &iidICoreWebView2_8); wv8 != 0 {
		withCOMHandler(func(_, _ uintptr) {
			b.onMutedChangedMain()
		}, func(h uintptr) uintptr {
			return comCall(wv8, wv8AddIsMutedChanged, h, uintptr(unsafe.Pointer(&tok)))
		})
		comRelease(wv8)
		if b.muted.Load() {
			b.applyMutedMain()
		}
	}

	// Apply queued bounds/visibility, zoom, and focus.
	b.applyBoundsLockedMain()
	if z := math.Float64frombits(b.zoomBits.Load()); z > 0 && z != 1.0 {
		putControllerZoom(controller, z)
	}
	if b.wantFocus {
		comCall(controller, ctlMoveFocus, moveFocusProgrammatic)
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

func (b *windowsBackend) applyBoundsLockedMain() {
	if b.controller == 0 || !b.hasBounds {
		return
	}
	if b.bounds.Right > b.bounds.Left && b.bounds.Bottom > b.bounds.Top {
		putControllerBounds(b.controller, b.bounds)
	}
	comCall(b.controller, ctlPutIsVisible, boolArg(b.visible))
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
	var packed uint32 = 0xFFFFFFFF
	switch {
	case hasBG:
		c := bg.Resolve(isWindowsDarkTheme())
		if c.A == 0 {
			packed = 0
		} else {
			packed = 0xFF | uint32(c.R)<<8 | uint32(c.G)<<16 | uint32(c.B)<<24
		}
	case transparent:
		packed = 0
	}
	comCall(ctl2, ctl2PutDefaultBackgroundColor, uintptr(packed))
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
		hr := comCall(wv22, wv22AddWebResourceRequestedFilterWithRequestSourceKinds,
			uintptr(unsafe.Pointer(uriW)), webResourceContextAll, webResourceSourceDocument)
		comRelease(wv22)
		if !hrFailed(hr) {
			return
		}
	}
	comCall(b.webview, wvAddWebResourceRequestedFilter, uintptr(unsafe.Pointer(uriW)), webResourceContextAll)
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
				comCall(b.webview, wvRemoveScriptToExecuteOnDocumentCreated, uintptr(unsafe.Pointer(utf16Ptr(id))))
			}
		}, func(h uintptr) uintptr {
			return comCall(b.webview, wvAddScriptToExecuteOnDocumentCreated, uintptr(unsafe.Pointer(utf16Ptr(src))), h)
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
	if hrFailed(comCall(b.webview, wvGetSource, uintptr(unsafe.Pointer(&p)))) {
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
	if hrFailed(comCall(b.webview, wvGetDocumentTitle, uintptr(unsafe.Pointer(&p)))) {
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
	if !hrFailed(comCall(b.webview, wvGetCanGoBack, uintptr(unsafe.Pointer(&back)))) {
		b.canGoBack.Store(back != 0)
	}
	if !hrFailed(comCall(b.webview, wvGetCanGoForward, uintptr(unsafe.Pointer(&fwd)))) {
		b.canGoForward.Store(fwd != 0)
	}
}

func (b *windowsBackend) onNavigationStartingMain(args uintptr, isMainFrame bool) {
	if b.closed.Load() || args == 0 {
		return
	}
	var uriPtr uintptr
	comCall(args, navStartingGetURI, uintptr(unsafe.Pointer(&uriPtr)))
	uri := takeCoTaskWstr(uriPtr)
	var user int32
	comCall(args, navStartingGetIsUserInitiated, uintptr(unsafe.Pointer(&user)))

	if b.cb.OnNavigation != nil {
		decision := b.cb.OnNavigation(protocol.NavigationEvent{
			URL:           uri,
			IsMainFrame:   isMainFrame,
			UserInitiated: user != 0,
		})
		if decision == protocol.NavigationCancel {
			comCall(args, navStartingPutCancel, 1)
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
	comCall(args, navCompletedGetIsSuccess, uintptr(unsafe.Pointer(&ok)))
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
	comCall(args, navCompletedGetWebErrorStatus, uintptr(unsafe.Pointer(&status)))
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
	comCall(args, msgGetSource, uintptr(unsafe.Pointer(&srcPtr)))
	origin := protocol.OriginOf(takeCoTaskWstr(srcPtr))

	var bodyPtr uintptr
	if hrFailed(comCall(args, msgTryGetWebMessageAsString, uintptr(unsafe.Pointer(&bodyPtr)))) {
		if hrFailed(comCall(args, msgGetWebMessageAsJson, uintptr(unsafe.Pointer(&bodyPtr)))) {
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
	comCall(args, newWinPutHandled, 1)
	var uriPtr uintptr
	comCall(args, newWinGetURI, uintptr(unsafe.Pointer(&uriPtr)))
	uri := takeCoTaskWstr(uriPtr)
	var user int32
	comCall(args, newWinGetIsUserInitiated, uintptr(unsafe.Pointer(&user)))
	if b.cb.OnNewWindow != nil {
		b.cb.OnNewWindow(protocol.NewWindowEvent{
			URL:           uri,
			UserInitiated: user != 0,
		})
	}
}

func (b *windowsBackend) onProcessFailedMain(_, args uintptr) {
	if b.closed.Load() || args == 0 || b.cb.OnProcessFailed == nil {
		return
	}
	var kind int32
	comCall(args, procFailedGetKind, uintptr(unsafe.Pointer(&kind)))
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
	b.cb.OnProcessFailed(ev)
}

// Custom URI schemes & LoadHTML baseURL handling.

func (b *windowsBackend) onWebResourceRequestedMain(_, args uintptr) {
	if b.closed.Load() || args == 0 || b.env == 0 {
		return
	}
	var req uintptr
	if hrFailed(comCall(args, resReqGetRequest, uintptr(unsafe.Pointer(&req)))) || req == 0 {
		return
	}
	defer comRelease(req)

	var uriPtr uintptr
	comCall(req, reqGetURI, uintptr(unsafe.Pointer(&uriPtr)))
	uri := takeCoTaskWstr(uriPtr)

	var resCtx int32
	comCall(args, resReqGetResourceContext, uintptr(unsafe.Pointer(&resCtx)))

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
	comCall(req, reqGetMethod, uintptr(unsafe.Pointer(&methodPtr)))
	method := takeCoTaskWstr(methodPtr)
	hdr := readWV2RequestHeaders(req)
	if resCtx == webResourceContextMedia {
		if rng := hdr.Get("Range"); rng != "" {
			hdr.Set("Range", protocol.ClampOpenRange(rng, wv2MediaClampBytes))
		}
	}
	var body []byte
	var content uintptr
	if !hrFailed(comCall(req, reqGetContent, uintptr(unsafe.Pointer(&content)))) && content != 0 {
		body = readAllStream(content)
		comRelease(content)
	}

	var deferral uintptr
	if hrFailed(comCall(args, resReqGetDeferral, uintptr(unsafe.Pointer(&deferral)))) || deferral == 0 {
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
	comCall(deferral, deferralComplete)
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
	hr := comCall(
		b.env,
		envCreateWebResourceResponse,
		stream,
		uintptr(status),
		uintptr(unsafe.Pointer(utf16Ptr(reason))),
		uintptr(unsafe.Pointer(utf16Ptr(""))),
		uintptr(unsafe.Pointer(&resp)),
	)
	comRelease(stream)
	if hrFailed(hr) || resp == 0 {
		return
	}
	defer comRelease(resp)

	if len(header) > 0 {
		var respHdrs uintptr
		if !hrFailed(comCall(resp, respGetHeaders, uintptr(unsafe.Pointer(&respHdrs)))) && respHdrs != 0 {
			for k, vals := range header {
				kw := utf16Ptr(k)
				for _, v := range vals {
					comCall(respHdrs, respHdrAppendHeader, uintptr(unsafe.Pointer(kw)), uintptr(unsafe.Pointer(utf16Ptr(v))))
				}
			}
			comRelease(respHdrs)
		}
	}
	comCall(args, resReqPutResponse, resp)
}

func readWV2RequestHeaders(req uintptr) http.Header {
	h := make(http.Header)
	var headers, iter uintptr
	if hrFailed(comCall(req, reqGetHeaders, uintptr(unsafe.Pointer(&headers)))) || headers == 0 {
		return h
	}
	defer comRelease(headers)
	if hrFailed(comCall(headers, headersGetIterator, uintptr(unsafe.Pointer(&iter)))) || iter == 0 {
		return h
	}
	defer comRelease(iter)
	for {
		var has int32
		if hrFailed(comCall(iter, iterGetHasCurrentHeader, uintptr(unsafe.Pointer(&has)))) || has == 0 {
			return h
		}
		var namePtr, valPtr uintptr
		if !hrFailed(comCall(iter, iterGetCurrentHeader, uintptr(unsafe.Pointer(&namePtr)), uintptr(unsafe.Pointer(&valPtr)))) {
			h.Add(takeCoTaskWstr(namePtr), takeCoTaskWstr(valPtr))
		}
		var more int32
		if hrFailed(comCall(iter, iterMoveNext, uintptr(unsafe.Pointer(&more)))) || more == 0 {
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
		return comCall(b.webview, wvCallDevToolsProtocolMethod,
			uintptr(unsafe.Pointer(utf16Ptr(method))),
			uintptr(unsafe.Pointer(utf16Ptr(params))),
			h,
		)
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
			procPostThreadMessageW.Call(uintptr(b.mainThreadID), wmNull, 0, 0)
		}
	}
}

func (b *windowsBackend) cancelAsync(id uint64) {
	b.asyncMu.Lock()
	delete(b.asyncWaiters, id)
	b.asyncMu.Unlock()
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
		procPostThreadMessageW.Call(uintptr(b.mainThreadID), wmNull, 0, 0)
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

type winMSG struct {
	HWND    uintptr
	Message uint32
	_       uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	PtX     int32
	PtY     int32
	_       uint32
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
				procPostThreadMessageW.Call(uintptr(b.mainThreadID), wmNull, 0, 0)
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
			r, _, _ := procPeekMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0, pmRemove)
			if r == 0 {
				break
			}
			pumped = true
			if msg.Message == 0x0012 { // WM_QUIT
				procPostThreadMessageW.Call(uintptr(b.mainThreadID), 0x0012, msg.WParam, msg.LParam)
				b.cancelAsync(id)
				return wv2AsyncResult{}, protocol.ErrClosed
			}
			procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
			procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
			select {
			case res := <-ch:
				return res, res.err
			default:
			}
		}
		if !pumped {
			procMsgWaitForMultipleObjectsEx.Call(0, 0, 10, qsAllInput, mwmoInputAvailable)
		}
	}
}

// protocol.Page implementation (all methods safe from any goroutine).

func (b *windowsBackend) LoadURL(rawURL string) error {
	return b.enqueue(func() {
		comCall(b.webview, wvNavigate, uintptr(unsafe.Pointer(utf16Ptr(rawURL))))
	})
}

func (b *windowsBackend) LoadHTML(html, baseURL string) error {
	return b.enqueue(func() {
		b.loadHTMLMain(html, baseURL)
	})
}

func (b *windowsBackend) loadHTMLMain(html, baseURL string) {
	if !shouldServeHTMLAtBase(baseURL) {
		comCall(b.webview, wvNavigateToString, uintptr(unsafe.Pointer(utf16Ptr(html))))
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
	comCall(b.webview, wvNavigate, uintptr(unsafe.Pointer(utf16Ptr(target))))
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
					comCall(b.webview, wvReload)
				}
			})
			return
		}
		comCall(b.webview, wvReload)
	})
}

func (b *windowsBackend) StopLoading() error {
	return b.enqueue(func() { comCall(b.webview, wvStop) })
}

func (b *windowsBackend) GoBack() error {
	return b.enqueue(func() { comCall(b.webview, wvGoBack) })
}

func (b *windowsBackend) GoForward() error {
	return b.enqueue(func() { comCall(b.webview, wvGoForward) })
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
			return comCall(b.webview, wvExecuteScript, uintptr(unsafe.Pointer(utf16Ptr(js))), h)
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
			comCall(b.webview, wvRemoveScriptToExecuteOnDocumentCreated, uintptr(unsafe.Pointer(utf16Ptr(id))))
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
			putControllerZoom(b.controller, factor)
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
	if hrFailed(comCall(wv8, wv8GetIsMuted, uintptr(unsafe.Pointer(&cur)))) || (cur != 0) != want {
		b.muteInFlight = time.Now()
	}
	comCall(wv8, wv8PutIsMuted, boolArg(want))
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
	bad := hrFailed(comCall(wv8, wv8GetIsMuted, uintptr(unsafe.Pointer(&cur))))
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
		if !hrFailed(comCall(b.webview, wvOpenDevToolsWindow)) {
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
			hr := withCOMHandler(func(hr, _ uintptr) {
				defer comRelease(stream)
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
			}, func(h uintptr) uintptr {
				return comCall(b.webview, wvCapturePreview, capturePreviewFormatPNG, stream, h)
			})
			if hrFailed(hr) {
				comRelease(stream)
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
			hr := comCall(wv13, wv13GetProfile, uintptr(unsafe.Pointer(&profile)))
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
				return comCall(p2, profile2ClearBrowsingDataAll, h)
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
			comCall(b.controller, ctlMoveFocus, moveFocusProgrammatic)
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
			comCall(b.comp, compPutRootVisualTarget, 0)
		}
		if b.controller != 0 {
			comCall(b.controller, ctlClose)
		}
		comRelease(b.settings)
		comRelease(b.webview)
		comRelease(b.controller)
		comRelease(b.comp3)
		comRelease(b.comp)
		b.settings = 0
		b.webview = 0
		b.controller = 0
		b.comp3 = 0
		b.comp = 0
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
