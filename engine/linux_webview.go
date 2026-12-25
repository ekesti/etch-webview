//go:build linux && !android && (amd64 || arm64)

package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/ebitengine/purego"

	"ekesti.dev/etch"
	"ekesti.dev/etch/native/linux"

	"ekesti.dev/etch-webview/protocol"
)

// Compile-time interface assertions.
var (
	_ Backend        = (*linuxWebView)(nil)
	_ TextureBackend = (*linuxWebView)(nil)
)

// Static C->Go callback trampolines (allocated once to avoid purego callback table exhaustion).
var (
	wpeCallbacksOnce sync.Once
	cbLoadChanged    uintptr
	cbLoadFailed     uintptr
	cbNotifyTitle    uintptr
	cbNotifyURI      uintptr
	cbNotifyLoading  uintptr
	cbDecidePolicy   uintptr
	cbCreate         uintptr
	cbWebProcTerm    uintptr
	cbScriptMessage  uintptr
	cbURISchemeReq   uintptr
	cbSoupHeaderEach uintptr
	cbAsyncEvalDone  uintptr
	cbSnapshotDone   uintptr
	cbClearDataDone  uintptr

	wvRegistry         = newHandleRegistry[*linuxWebView]()
	schemeRegistry     = newHandleRegistry[*schemeRegEntry]()
	soupHeaderRegistry = newHandleRegistry[http.Header]()
	asyncEvalRegistry  = newHandleRegistry[*asyncEvalOp]()
	snapshotRegistry   = newHandleRegistry[*asyncSnapshotOp]()
	clearDataRegistry  = newHandleRegistry[*asyncClearOp]()
)

type schemeRegEntry struct {
	wv      *linuxWebView
	handler http.Handler
}

type asyncEvalOp struct {
	wv          *linuxWebView
	cancellable uintptr
	ch          chan evalResultMsg
	once        sync.Once
}

func (op *asyncEvalOp) resolve(val string, err error) {
	op.once.Do(func() {
		op.ch <- evalResultMsg{val: val, err: err}
	})
}

type evalResultMsg struct {
	val string
	err error
}

type asyncSnapshotOp struct {
	wv          *linuxWebView
	cancellable uintptr
	ch          chan snapshotMsg
	once        sync.Once
}

func (op *asyncSnapshotOp) resolve(pngBytes []byte, err error) {
	op.once.Do(func() {
		op.ch <- snapshotMsg{png: pngBytes, err: err}
	})
}

type snapshotMsg struct {
	png []byte
	err error
}

type asyncClearOp struct {
	wv          *linuxWebView
	cancellable uintptr
	ch          chan error
	once        sync.Once
}

func (op *asyncClearOp) resolve(err error) {
	op.once.Do(func() {
		op.ch <- err
	})
}

type signalBinding struct {
	obj uintptr
	id  uintptr
}

type linuxWebView struct {
	lib *wpeLib
	rt  *glibRuntime

	opts        protocol.Options
	cb          protocol.Callbacks
	allowDMABuf bool

	handleID uintptr

	// GObject handles owned/managed strictly on the GLib thread.
	webCtx      uintptr
	netSess     uintptr
	ownsNetSess bool
	ucm         uintptr
	settings    uintptr
	policies    uintptr
	webView     uintptr
	wpeView     uintptr
	toplevel    uintptr

	signals        []signalBinding
	schemeEntryIDs []uintptr
	winCloseOff    func()

	// Lifecycle and ordered off-GLib callback delivery.
	closed        atomic.Bool
	viewDestroyed atomic.Bool
	closeOnce     sync.Once
	lifeCtx       context.Context
	lifeCancel    context.CancelFunc
	cbMu          sync.Mutex
	cbClosed      bool
	cbCh          chan func()

	// Cached page state safe for lock-free concurrent reads.
	stateMu      sync.RWMutex
	url          string
	title        string
	scripts      []protocol.UserScript
	isLoading    atomic.Bool
	canGoBack    atomic.Bool
	canGoForward atomic.Bool
	muted        atomic.Bool
	transparent  atomic.Bool
	devToolsOpen atomic.Bool
	zoomBits     atomic.Uint64
	cursor       atomic.Uint32

	// Viewport geometry (guarded by sizeMu).
	sizeMu sync.Mutex
	width  int
	height int
	scale  float64

	// Pointer state accessed exclusively on the GLib thread.
	pointerInside bool
	lastPtrX      float64
	lastPtrY      float64

	// Frame delivery state.
	frameMu         sync.Mutex
	pendingFrame    TextureFrame
	hasPendingFrame bool
	onFrame         func()

	// Pending async operations tracked for clean Close() cancellation.
	pendingMu     sync.Mutex
	pendingEvals  map[uintptr]*asyncEvalOp
	pendingSnaps  map[uintptr]*asyncSnapshotOp
	pendingClears map[uintptr]*asyncClearOp
}

func initWPECallbacks(lib *wpeLib) {
	wpeCallbacksOnce.Do(func() {
		cbLoadChanged = purego.NewCallback(func(webView uintptr, loadEvent int32, userData uintptr) uintptr {
			if wv, ok := wvRegistry.Get(userData); ok {
				wv.onLoadChanged(loadEvent)
			}
			return 0
		})

		cbLoadFailed = purego.NewCallback(func(webView uintptr, _ int32, failingURI *byte, gerr *gError, userData uintptr) uintptr {
			if wv, ok := wvRegistry.Get(userData); ok {
				uri := goStringFromC(failingURI)
				var errMsg string
				if gerr != nil {
					errMsg = goStringFromC(gerr.message)
				}
				wv.onLoadFailed(uri, errMsg)
			}
			return 0
		})

		cbNotifyTitle = purego.NewCallback(func(webView, _ uintptr, userData uintptr) uintptr {
			if wv, ok := wvRegistry.Get(userData); ok {
				wv.onNotifyTitle()
			}
			return 0
		})

		cbNotifyURI = purego.NewCallback(func(webView, _ uintptr, userData uintptr) uintptr {
			if wv, ok := wvRegistry.Get(userData); ok {
				wv.onNotifyURI()
			}
			return 0
		})

		cbNotifyLoading = purego.NewCallback(func(webView, _ uintptr, userData uintptr) uintptr {
			if wv, ok := wvRegistry.Get(userData); ok {
				wv.onNotifyLoading()
			}
			return 0
		})

		cbDecidePolicy = purego.NewCallback(func(webView, decision uintptr, decisionType int32, userData uintptr) uintptr {
			if wv, ok := wvRegistry.Get(userData); ok {
				return wv.onDecidePolicy(decision, decisionType)
			}
			return 0
		})

		cbCreate = purego.NewCallback(func(webView, navAction, userData uintptr) uintptr {
			if wv, ok := wvRegistry.Get(userData); ok {
				wv.onCreateWindow(navAction)
			}
			return 0 // Return NULL to avoid opening unhandled popup windows.
		})

		cbWebProcTerm = purego.NewCallback(func(webView uintptr, reason int32, userData uintptr) uintptr {
			if wv, ok := wvRegistry.Get(userData); ok {
				wv.onWebProcessTerminated(reason)
			}
			return 0
		})

		cbScriptMessage = purego.NewCallback(func(ucm, jscVal, userData uintptr) uintptr {
			if wv, ok := wvRegistry.Get(userData); ok {
				wv.onScriptMessage(jscVal)
			}
			return 0
		})

		cbURISchemeReq = purego.NewCallback(func(req, userData uintptr) uintptr {
			if entry, ok := schemeRegistry.Get(userData); ok {
				entry.wv.onURISchemeRequest(req, entry.handler)
			}
			return 0
		})

		cbSoupHeaderEach = purego.NewCallback(func(name, val *byte, userData uintptr) uintptr {
			if hdr, ok := soupHeaderRegistry.Get(userData); ok {
				k := goStringFromC(name)
				v := goStringFromC(val)
				if k != "" {
					hdr.Add(k, v)
				}
			}
			return 0
		})

		cbAsyncEvalDone = purego.NewCallback(func(sourceObj, res, userData uintptr) uintptr {
			op, ok := asyncEvalRegistry.Take(userData)
			if !ok {
				return 0
			}
			op.wv.removePendingEval(userData)
			if c := op.cancellable; c != 0 {
				op.cancellable = 0
				lib.gObjectUnref(c)
			}
			var gerr *gError
			val := lib.webkitWebViewCallAsyncJSFuncFinish(sourceObj, res, &gerr)
			if gerr != nil {
				err := lib.consumeGError(gerr)
				op.resolve("", &protocol.EvalError{Message: err.Error()})
				return 0
			}
			if val == 0 {
				op.resolve("null", nil)
				return 0
			}
			rawPtr := lib.jscValueToString(val)
			raw := goStringFromC(rawPtr)
			if rawPtr != nil {
				lib.gFree(unsafe.Pointer(rawPtr))
			}
			lib.gObjectUnref(val)
			unwrapped, err := protocol.UnwrapEvalResult(raw)
			op.resolve(unwrapped, err)
			return 0
		})

		cbSnapshotDone = purego.NewCallback(func(sourceObj, res, userData uintptr) uintptr {
			op, ok := snapshotRegistry.Take(userData)
			if !ok {
				return 0
			}
			op.wv.removePendingSnap(userData)
			if c := op.cancellable; c != 0 {
				op.cancellable = 0
				lib.gObjectUnref(c)
			}
			var gerr *gError
			img := lib.webkitWebViewGetSnapshotFinish(sourceObj, res, &gerr)
			if gerr != nil {
				op.resolve(nil, lib.consumeGError(gerr))
				return 0
			}
			if img == 0 {
				op.resolve(nil, errors.New("etch-webview: empty snapshot image"))
				return 0
			}
			w := int(lib.webkitImageGetWidth(img))
			h := int(lib.webkitImageGetHeight(img))
			stride := int(lib.webkitImageGetStride(img))
			// webkit_image_as_bytes returns a transfer-none GBytes owned by img.
			gb := lib.webkitImageAsBytes(img)
			if gb == 0 {
				lib.gObjectUnref(img)
				op.resolve(nil, errors.New("etch-webview: webkit_image_as_bytes returned NULL"))
				return 0
			}
			var sz uintptr
			ptr := lib.gBytesGetData(gb, &sz)
			var pix []byte
			if ptr != nil && sz > 0 {
				pix = make([]byte, int(sz))
				copy(pix, unsafe.Slice(ptr, int(sz)))
			}
			lib.gObjectUnref(img)

			pngBytes, err := encodePixelsToPNG(w, h, stride, pix, true)
			op.resolve(pngBytes, err)
			return 0
		})

		cbClearDataDone = purego.NewCallback(func(sourceObj, res, userData uintptr) uintptr {
			op, ok := clearDataRegistry.Take(userData)
			if !ok {
				return 0
			}
			op.wv.removePendingClear(userData)
			if c := op.cancellable; c != 0 {
				op.cancellable = 0
				lib.gObjectUnref(c)
			}
			var gerr *gError
			okFlag := lib.webkitWebsiteDataManagerClearFinish(sourceObj, res, &gerr)
			if gerr != nil {
				op.resolve(lib.consumeGError(gerr))
				return 0
			}
			if okFlag == 0 {
				op.resolve(errors.New("etch-webview: clear browsing data failed"))
				return 0
			}
			op.resolve(nil)
			return 0
		})
	})
}

func newLinuxWebView(win *etch.Window, opts protocol.Options, cb protocol.Callbacks) (Backend, error) {
	// Validate schemes and background color upfront before allocating native resources.
	type validatedScheme struct {
		scheme  string
		handler http.Handler
	}
	var validSchemes []validatedScheme
	for _, sh := range opts.Schemes {
		if sh.Handler == nil {
			continue
		}
		canon, err := protocol.ValidateScheme(sh.Scheme)
		if err != nil {
			return nil, err
		}
		validSchemes = append(validSchemes, validatedScheme{scheme: canon, handler: sh.Handler})
	}

	var initBgColor *protocol.Color
	if !opts.Transparent && strings.TrimSpace(opts.BackgroundColor) != "" {
		c, err := protocol.ResolveColor(opts.BackgroundColor, false)
		if err != nil {
			return nil, err
		}
		initBgColor = &c
	}

	if opts.Zoom < 0 || math.IsNaN(opts.Zoom) || math.IsInf(opts.Zoom, 0) {
		return nil, fmt.Errorf("etch-webview: invalid zoom %v", opts.Zoom)
	}

	rt, err := getGLibRuntime()
	if err != nil {
		return nil, err
	}
	lib := rt.lib
	initWPECallbacks(lib)

	lifeCtx, lifeCancel := context.WithCancel(context.Background())
	wv := &linuxWebView{
		lib:           lib,
		rt:            rt,
		opts:          opts,
		cb:            cb,
		allowDMABuf:   win != nil && linux.SupportsDMABuf(),
		lifeCtx:       lifeCtx,
		lifeCancel:    lifeCancel,
		cbCh:          make(chan func(), 128),
		width:         800,
		height:        600,
		scale:         1.0,
		scripts:       slices.Clone(opts.UserScripts),
		pendingEvals:  make(map[uintptr]*asyncEvalOp),
		pendingSnaps:  make(map[uintptr]*asyncSnapshotOp),
		pendingClears: make(map[uintptr]*asyncClearOp),
	}
	initZoom := opts.Zoom
	if initZoom == 0 {
		initZoom = 1.0
	}
	wv.zoomBits.Store(math.Float64bits(initZoom))
	wv.transparent.Store(opts.Transparent || (initBgColor != nil && initBgColor.IsTransparent()))
	wv.handleID = wvRegistry.Add(wv)

	// Start ordered off-GLib callback dispatcher so user callbacks can safely
	// invoke Eval/EvalResult/LoadURL/Close without deadlocking the GLib thread.
	go wv.runCallbackLoop()

	var createErr error
	rt.invokeOnGLib(func() {
		installWPEViewClassHooks(lib)

		disp, derr := rt.ensureDisplay()
		if derr != nil {
			createErr = fmt.Errorf("%w: %v", protocol.ErrRuntimeUnavailable, derr)
			return
		}

		// 1. Dedicated WebKitWebContext per view (isolates custom URI schemes).
		webCtx := lib.webkitWebContextNew()
		if webCtx == 0 {
			createErr = errors.New("etch-webview: webkit_web_context_new returned NULL")
			return
		}
		if lib.wpePrefixDir != "" && lib.webkitWebContextAddPathToSandbox != nil {
			pBytes := cStringBytes(lib.wpePrefixDir)
			lib.webkitWebContextAddPathToSandbox(webCtx, &pBytes[0], 1)
		}

		// Register custom URI schemes as secure + CORS-enabled.
		secMgr := lib.webkitWebContextGetSecurityManager(webCtx)
		for _, vs := range validSchemes {
			sBytes := cStringBytes(vs.scheme)
			if secMgr != 0 {
				lib.webkitSecurityManagerRegisterSecure(secMgr, &sBytes[0])
				lib.webkitSecurityManagerRegisterCORS(secMgr, &sBytes[0])
			}
			entryID := schemeRegistry.Add(&schemeRegEntry{wv: wv, handler: vs.handler})
			wv.schemeEntryIDs = append(wv.schemeEntryIDs, entryID)
			lib.webkitWebContextRegisterURIScheme(webCtx, &sBytes[0], cbURISchemeReq, entryID, 0)
		}

		// 2. WebKitNetworkSession (ephemeral vs persistent DataDir vs default).
		var netSess uintptr
		var ownsNetSess bool
		switch {
		case opts.Ephemeral:
			netSess = lib.webkitNetworkSessionNewEphemeral()
			ownsNetSess = true
		case strings.TrimSpace(opts.DataDir) != "":
			dataDir := filepath.Join(opts.DataDir, "data")
			cacheDir := filepath.Join(opts.DataDir, "cache")
			_ = os.MkdirAll(dataDir, 0o700)
			_ = os.MkdirAll(cacheDir, 0o700)
			dBytes := cStringBytes(dataDir)
			cBytes := cStringBytes(cacheDir)
			netSess = lib.webkitNetworkSessionNew(&dBytes[0], &cBytes[0])
			ownsNetSess = true
		default:
			netSess = lib.webkitNetworkSessionGetDefault()
			ownsNetSess = false
		}

		// 3. WebKitUserContentManager + "etch" script message handler + initial UserScripts.
		ucm := lib.webkitUserContentManagerNew()
		etchName := cStringBytes("etch")
		lib.webkitUserContentManagerRegisterMsgHandler(ucm, &etchName[0], nil)
		wv.connectSignal(ucm, "script-message-received::etch", cbScriptMessage)
		wv.applyUserScriptsLocked(ucm, wv.scripts)

		// 4. WebKitSettings.
		settings := lib.webkitSettingsNew()
		if opts.DevTools {
			lib.webkitSettingsSetEnableDeveloperExtras(settings, 1)
		}
		if opts.UserAgent != "" {
			uaBytes := cStringBytes(opts.UserAgent)
			lib.webkitSettingsSetUserAgent(settings, &uaBytes[0])
		}
		lib.webkitSettingsSetJSCanOpenWindowsAuto(settings, 1)
		switch opts.Autoplay {
		case protocol.AutoplayAllow:
			lib.webkitSettingsSetMediaPlaybackRequiresGest(settings, 0)
		case protocol.AutoplayDeny:
			lib.webkitSettingsSetMediaPlaybackRequiresGest(settings, 1)
		}

		// 5. Optional WebKitWebsitePolicies (autoplay policy).
		var policies uintptr
		if opts.Autoplay != protocol.AutoplayDefault && lib.webkitWebsitePoliciesGetType != nil && lib.webkitAutoplayPolicyGetType != nil {
			apVal := webkitAutoplayAllowWithoutSound
			if opts.Autoplay == protocol.AutoplayAllow {
				apVal = webkitAutoplayAllow
			} else if opts.Autoplay == protocol.AutoplayDeny {
				apVal = webkitAutoplayDeny
			}
			apName := cStringBytes("autoplay")
			pNames := [1]*byte{&apName[0]}
			var pVals [1]gValue
			lib.gValueInit(&pVals[0], lib.webkitAutoplayPolicyGetType())
			lib.gValueSetEnum(&pVals[0], apVal)
			policies = lib.gObjectNewWithProperties(lib.webkitWebsitePoliciesGetType(), 1, &pNames[0], &pVals[0])
			lib.gValueUnset(&pVals[0])
		}

		// 6. Construct WebKitWebView via non-variadic g_object_new_with_properties.
		propNames := []string{"display", "web-context", "network-session", "user-content-manager", "settings"}
		propObjs := []uintptr{disp, webCtx, netSess, ucm, settings}
		if policies != 0 {
			propNames = append(propNames, "website-policies")
			propObjs = append(propObjs, policies)
		}
		cNameBufs := make([][]byte, len(propNames))
		cNamePtrs := make([]*byte, len(propNames))
		gVals := make([]gValue, len(propNames))
		for i, name := range propNames {
			cNameBufs[i] = cStringBytes(name)
			cNamePtrs[i] = &cNameBufs[i][0]
			lib.gValueInit(&gVals[i], gTypeObject)
			lib.gValueSetObject(&gVals[i], propObjs[i])
		}
		webView := lib.gObjectNewWithProperties(lib.webkitWebViewGetType(), uint32(len(propNames)), &cNamePtrs[0], &gVals[0])
		for i := range gVals {
			lib.gValueUnset(&gVals[i])
		}
		if webView == 0 {
			if policies != 0 {
				lib.gObjectUnref(policies)
			}
			lib.gObjectUnref(settings)
			lib.gObjectUnref(ucm)
			if ownsNetSess && netSess != 0 {
				lib.gObjectUnref(netSess)
			}
			lib.gObjectUnref(webCtx)
			createErr = errors.New("etch-webview: failed to construct WebKitWebView")
			return
		}

		wv.webCtx = webCtx
		wv.netSess = netSess
		wv.ownsNetSess = ownsNetSess
		wv.ucm = ucm
		wv.settings = settings
		wv.policies = policies
		wv.webView = webView

		// 7. Attach WPEView to class-vfunc dispatch table, configure size, and map it headlessly.
		wpeView := lib.webkitWebViewGetWPEView(webView)
		wv.wpeView = wpeView
		if wpeView != 0 {
			registerWPEView(wpeView, wv)
			tl := lib.wpeViewGetToplevel(wpeView)
			wv.toplevel = tl
			if tl != 0 {
				lib.wpeToplevelResize(tl, int32(wv.width), int32(wv.height))
			}
			lib.wpeViewResized(wpeView, int32(wv.width), int32(wv.height))
			lib.wpeViewSetVisible(wpeView, 1)
			lib.wpeViewMap(wpeView)
		}

		// 8. Background color & initial zoom.
		if opts.Transparent {
			bg := webkitColor{red: 0, green: 0, blue: 0, alpha: 0}
			lib.webkitWebViewSetBackgroundColor(webView, &bg)
		} else if initBgColor != nil {
			r, g, b, a := initBgColor.RGBA64()
			bg := webkitColor{red: r, green: g, blue: b, alpha: a}
			lib.webkitWebViewSetBackgroundColor(webView, &bg)
		}
		if initZoom != 1.0 {
			lib.webkitWebViewSetZoomLevel(webView, initZoom)
		}

		// 9. Connect WebKitWebView signals.
		wv.connectSignal(webView, "load-changed", cbLoadChanged)
		wv.connectSignal(webView, "load-failed", cbLoadFailed)
		wv.connectSignal(webView, "notify::title", cbNotifyTitle)
		wv.connectSignal(webView, "notify::uri", cbNotifyURI)
		wv.connectSignal(webView, "notify::is-loading", cbNotifyLoading)
		wv.connectSignal(webView, "decide-policy", cbDecidePolicy)
		wv.connectSignal(webView, "create", cbCreate)
		wv.connectSignal(webView, "web-process-terminated", cbWebProcTerm)

		// 10. Initial navigation (HTML takes precedence over URL per protocol.Options).
		if opts.HTML != "" {
			htmlB := cStringBytes(opts.HTML)
			var basePtr *byte
			var baseB []byte
			if opts.BaseURL != "" {
				baseB = cStringBytes(opts.BaseURL)
				basePtr = &baseB[0]
			}
			lib.webkitWebViewLoadHTML(webView, &htmlB[0], basePtr)
		} else if opts.URL != "" {
			urlB := cStringBytes(opts.URL)
			lib.webkitWebViewLoadURI(webView, &urlB[0])
		}
	})

	if createErr != nil {
		wv.closed.Store(true)
		wv.lifeCancel()
		close(wv.cbCh)
		for _, id := range wv.schemeEntryIDs {
			schemeRegistry.Delete(id)
		}
		wvRegistry.Delete(wv.handleID)
		return nil, createErr
	}
	if win != nil {
		wv.winCloseOff = win.OnClosed(func() {
			_ = wv.Close()
		})
	}
	return wv, nil
}

func (wv *linuxWebView) connectSignal(obj uintptr, sig string, cb uintptr) {
	if obj == 0 || cb == 0 {
		return
	}
	sigB := cStringBytes(sig)
	id := wv.lib.gSignalConnectData(obj, &sigB[0], cb, wv.handleID, 0, 0)
	if id != 0 {
		wv.signals = append(wv.signals, signalBinding{obj: obj, id: id})
	}
}

func (wv *linuxWebView) runCallbackLoop() {
	for fn := range wv.cbCh {
		if fn != nil {
			fn()
		}
	}
}

func (wv *linuxWebView) dispatchCallback(fn func()) {
	if fn == nil || wv.closed.Load() {
		return
	}
	wv.cbMu.Lock()
	if wv.cbClosed {
		wv.cbMu.Unlock()
		return
	}
	select {
	case wv.cbCh <- fn:
		wv.cbMu.Unlock()
	default:
		wv.cbMu.Unlock()
		// Never block the GLib thread even under extreme callback bursts.
		go fn()
	}
}

func (wv *linuxWebView) syncNavFlags() {
	if wv.webView == 0 {
		return
	}
	wv.canGoBack.Store(wv.lib.webkitWebViewCanGoBack(wv.webView) != 0)
	wv.canGoForward.Store(wv.lib.webkitWebViewCanGoForward(wv.webView) != 0)
	wv.isLoading.Store(wv.lib.webkitWebViewIsLoading(wv.webView) != 0)
	if uri := goStringFromC(wv.lib.webkitWebViewGetURI(wv.webView)); uri != "" {
		wv.stateMu.Lock()
		wv.url = uri
		wv.stateMu.Unlock()
	}
	if title := goStringFromC(wv.lib.webkitWebViewGetTitle(wv.webView)); title != "" {
		wv.stateMu.Lock()
		wv.title = title
		wv.stateMu.Unlock()
	}
}

func (wv *linuxWebView) onLoadChanged(loadEvent int32) {
	if wv.closed.Load() {
		return
	}
	wv.syncNavFlags()
	var state protocol.LoadState
	switch loadEvent {
	case webkitLoadStarted:
		state = protocol.LoadStarted
		wv.isLoading.Store(true)
	case webkitLoadCommitted:
		state = protocol.LoadCommitted
	case webkitLoadFinished:
		state = protocol.LoadFinished
		wv.isLoading.Store(false)
	default:
		return
	}
	url := wv.URL()
	if fn := wv.cb.OnLoadChanged; fn != nil {
		wv.dispatchCallback(func() {
			fn(protocol.LoadEvent{State: state, URL: url})
		})
	}
}

func (wv *linuxWebView) onLoadFailed(failingURI, errMsg string) {
	if wv.closed.Load() {
		return
	}
	wv.isLoading.Store(false)
	wv.syncNavFlags()
	if errMsg == "" {
		errMsg = "load failed"
	}
	err := errors.New(errMsg)
	if fn := wv.cb.OnLoadChanged; fn != nil {
		wv.dispatchCallback(func() {
			fn(protocol.LoadEvent{State: protocol.LoadFailed, URL: failingURI, Err: err})
		})
	}
}

func (wv *linuxWebView) onNotifyTitle() {
	if wv.closed.Load() || wv.webView == 0 {
		return
	}
	title := goStringFromC(wv.lib.webkitWebViewGetTitle(wv.webView))
	wv.stateMu.Lock()
	changed := wv.title != title
	wv.title = title
	wv.stateMu.Unlock()
	if changed && wv.cb.OnTitleChanged != nil {
		fn := wv.cb.OnTitleChanged
		wv.dispatchCallback(func() { fn(title) })
	}
}

func (wv *linuxWebView) onNotifyURI() {
	if wv.closed.Load() || wv.webView == 0 {
		return
	}
	uri := goStringFromC(wv.lib.webkitWebViewGetURI(wv.webView))
	wv.canGoBack.Store(wv.lib.webkitWebViewCanGoBack(wv.webView) != 0)
	wv.canGoForward.Store(wv.lib.webkitWebViewCanGoForward(wv.webView) != 0)
	wv.stateMu.Lock()
	changed := wv.url != uri
	wv.url = uri
	wv.stateMu.Unlock()
	if changed && wv.cb.OnURLChanged != nil {
		fn := wv.cb.OnURLChanged
		wv.dispatchCallback(func() { fn(uri) })
	}
}

func (wv *linuxWebView) onNotifyLoading() {
	if wv.closed.Load() || wv.webView == 0 {
		return
	}
	wv.isLoading.Store(wv.lib.webkitWebViewIsLoading(wv.webView) != 0)
	wv.canGoBack.Store(wv.lib.webkitWebViewCanGoBack(wv.webView) != 0)
	wv.canGoForward.Store(wv.lib.webkitWebViewCanGoForward(wv.webView) != 0)
}

func (wv *linuxWebView) onDecidePolicy(decision uintptr, decisionType int32) uintptr {
	if decision == 0 || wv.closed.Load() {
		return 0
	}
	switch decisionType {
	case webkitPolicyDecisionNavAction:
		if wv.cb.OnNavigation == nil {
			return 0
		}
		navAct := wv.lib.webkitNavigationPolicyDecisionGetNavAction(decision)
		if navAct == 0 {
			return 0
		}
		req := wv.lib.webkitNavigationActionGetRequest(navAct)
		var targetURL string
		if req != 0 {
			targetURL = goStringFromC(wv.lib.webkitURIRequestGetURI(req))
		}
		userInit := wv.lib.webkitNavigationActionIsUserGesture(navAct) != 0
		isMain := true
		if wv.lib.webkitNavigationActionGetFrameName != nil {
			fn := goStringFromC(wv.lib.webkitNavigationActionGetFrameName(navAct))
			if fn != "" && fn != "_top" && fn != "_self" {
				isMain = false
			}
		}
		ev := protocol.NavigationEvent{
			URL:           targetURL,
			IsMainFrame:   isMain,
			UserInitiated: userInit,
		}
		// Ref decision and run user callback off GLib thread so OnNavigation can
		// safely inspect Page state without deadlocking GLib.
		wv.lib.gObjectRef(decision)
		onNav := wv.cb.OnNavigation
		go func() {
			dec := protocol.NavigationAllow
			func() {
				defer func() { _ = recover() }()
				dec = onNav(ev)
			}()
			wv.rt.postOnGLib(func() {
				if !wv.closed.Load() {
					if dec == protocol.NavigationCancel {
						wv.lib.webkitPolicyDecisionIgnore(decision)
					} else {
						wv.lib.webkitPolicyDecisionUse(decision)
					}
				}
				wv.lib.gObjectUnref(decision)
			})
		}()
		return 1 // Handled

	case webkitPolicyDecisionNewWinAction:
		navAct := wv.lib.webkitNavigationPolicyDecisionGetNavAction(decision)
		wv.onCreateWindow(navAct)
		wv.lib.webkitPolicyDecisionIgnore(decision)
		return 1

	default:
		return 0
	}
}

func (wv *linuxWebView) onCreateWindow(navAct uintptr) {
	if wv.closed.Load() || wv.cb.OnNewWindow == nil {
		return
	}
	var targetURL string
	var userInit bool
	if navAct != 0 {
		if req := wv.lib.webkitNavigationActionGetRequest(navAct); req != 0 {
			targetURL = goStringFromC(wv.lib.webkitURIRequestGetURI(req))
		}
		userInit = wv.lib.webkitNavigationActionIsUserGesture(navAct) != 0
	}
	fn := wv.cb.OnNewWindow
	wv.dispatchCallback(func() {
		fn(protocol.NewWindowEvent{
			URL:           targetURL,
			UserInitiated: userInit,
		})
	})
}

func (wv *linuxWebView) onWebProcessTerminated(reason int32) {
	if wv.closed.Load() || wv.cb.OnProcessFailed == nil {
		return
	}
	var ev protocol.ProcessFailedEvent
	switch reason {
	case webkitWebProcessCrashed:
		ev = protocol.ProcessFailedEvent{Kind: protocol.ProcessFailureCrashed, Reason: "web process crashed", Recoverable: true}
	case webkitWebProcessExceededMemoryLimit:
		ev = protocol.ProcessFailedEvent{Kind: protocol.ProcessFailureKilled, Reason: "web process exceeded memory limit", Recoverable: true}
	case webkitWebProcessTerminatedByAPI:
		ev = protocol.ProcessFailedEvent{Kind: protocol.ProcessFailureKilled, Reason: "web process terminated by API", Recoverable: true}
	default:
		ev = protocol.ProcessFailedEvent{Kind: protocol.ProcessFailureUnknown, Reason: fmt.Sprintf("web process terminated (%d)", reason), Recoverable: true}
	}
	fn := wv.cb.OnProcessFailed
	wv.dispatchCallback(func() { fn(ev) })
}

func (wv *linuxWebView) onScriptMessage(jscVal uintptr) {
	if wv.closed.Load() || jscVal == 0 || wv.cb.OnMessage == nil {
		return
	}
	var body string
	if wv.lib.jscValueIsString(jscVal) != 0 {
		ptr := wv.lib.jscValueToString(jscVal)
		body = goStringFromC(ptr)
		if ptr != nil {
			wv.lib.gFree(unsafe.Pointer(ptr))
		}
	} else if wv.lib.jscValueToJSON != nil {
		ptr := wv.lib.jscValueToJSON(jscVal, 0)
		body = goStringFromC(ptr)
		if ptr != nil {
			wv.lib.gFree(unsafe.Pointer(ptr))
		}
	} else {
		ptr := wv.lib.jscValueToString(jscVal)
		body = goStringFromC(ptr)
		if ptr != nil {
			wv.lib.gFree(unsafe.Pointer(ptr))
		}
	}
	var rawURI string
	if wv.webView != 0 {
		rawURI = goStringFromC(wv.lib.webkitWebViewGetURI(wv.webView))
	}
	if rawURI == "" {
		rawURI = wv.URL()
	}
	origin := protocol.OriginOf(rawURI)
	fn := wv.cb.OnMessage
	wv.dispatchCallback(func() {
		fn(protocol.MessageEvent{Origin: origin, Body: body})
	})
}

func (wv *linuxWebView) onURISchemeRequest(req uintptr, handler http.Handler) {
	if req == 0 || wv.closed.Load() {
		return
	}
	wv.lib.gObjectRef(req)

	uri := goStringFromC(wv.lib.webkitURISchemeRequestGetURI(req))
	method := goStringFromC(wv.lib.webkitURISchemeRequestGetHTTPMethod(req))
	if method == "" {
		method = http.MethodGet
	}

	hdr := make(http.Header)
	if wv.lib.soupMessageHeadersForeach != nil {
		if soupHdrs := wv.lib.webkitURISchemeRequestGetHTTPHeaders(req); soupHdrs != 0 {
			hid := soupHeaderRegistry.Add(hdr)
			wv.lib.soupMessageHeadersForeach(soupHdrs, cbSoupHeaderEach, hid)
			soupHeaderRegistry.Delete(hid)
		}
	}

	var bodyStream uintptr
	if wv.lib.webkitURISchemeRequestGetHTTPBody != nil {
		bodyStream = wv.lib.webkitURISchemeRequestGetHTTPBody(req)
		if bodyStream != 0 {
			wv.lib.gObjectRef(bodyStream)
		}
	}

	// Execute Go http.Handler off the GLib thread so slow handlers never stall WPE.
	go func() {
		var reqBody []byte
		if bodyStream != 0 {
			reqBody = wv.readInputStream(bodyStream)
			wv.rt.postOnGLib(func() {
				wv.lib.gObjectUnref(bodyStream)
			})
		}

		resp, err := protocol.ServeSchemeRequest(wv.lifeCtx, handler, protocol.SchemeRequest{
			Method: method,
			URL:    uri,
			Header: hdr,
			Body:   reqBody,
		})

		wv.rt.postOnGLib(func() {
			defer wv.lib.gObjectUnref(req)
			if wv.closed.Load() {
				return
			}
			if err != nil && resp == nil {
				wv.finishSchemeRequestError(req, err)
				return
			}
			if resp == nil {
				wv.finishSchemeRequestError(req, errors.New("empty scheme response"))
				return
			}

			bodyLen := len(resp.Body)
			var cData *byte
			if bodyLen > 0 {
				cData = wv.lib.gMalloc(uintptr(bodyLen))
				if cData != nil {
					copy(unsafe.Slice(cData, bodyLen), resp.Body)
				}
			}
			var stream uintptr
			if cData != nil {
				stream = wv.lib.gMemoryInputStreamNewFromData(cData, int64(bodyLen), wv.lib.symGFree)
			} else {
				stream = wv.lib.gMemoryInputStreamNewFromData(nil, 0, 0)
			}
			wResp := wv.lib.webkitURISchemeResponseNew(stream, int64(bodyLen))
			wv.lib.gObjectUnref(stream)

			reason := resp.StatusText
			if reason == "" {
				reason = http.StatusText(resp.StatusCode)
			}
			reasonB := cStringBytes(reason)
			wv.lib.webkitURISchemeResponseSetStatus(wResp, uint32(resp.StatusCode), &reasonB[0])

			ct := resp.ContentType()
			ctB := cStringBytes(ct)
			wv.lib.webkitURISchemeResponseSetContentType(wResp, &ctB[0])

			if wv.lib.soupMessageHeadersNew != nil && wv.lib.soupMessageHeadersAppend != nil {
				sHdrs := wv.lib.soupMessageHeadersNew(soupMessageHeadersResponse)
				for k, vals := range resp.Header {
					kB := cStringBytes(k)
					for _, v := range vals {
						vB := cStringBytes(v)
						wv.lib.soupMessageHeadersAppend(sHdrs, &kB[0], &vB[0])
					}
				}
				// webkit_uri_scheme_response_set_http_headers takes ownership (transfer full).
				wv.lib.webkitURISchemeResponseSetHTTPHeaders(wResp, sHdrs)
			}

			wv.lib.webkitURISchemeRequestFinishWithResponse(req, wResp)
			wv.lib.gObjectUnref(wResp)
		})
	}()
}

func (wv *linuxWebView) readInputStream(stream uintptr) []byte {
	const chunk = 16384
	const maxBody = 32 << 20
	var out []byte
	buf := make([]byte, chunk)
	for len(out) < maxBody {
		var n uintptr
		var gerr *gError
		ok := wv.lib.gInputStreamReadAll(stream, &buf[0], uintptr(len(buf)), &n, 0, &gerr)
		if gerr != nil {
			_ = wv.lib.consumeGError(gerr)
			break
		}
		if n > 0 {
			out = append(out, buf[:int(n)]...)
		}
		if ok == 0 || int(n) < len(buf) {
			break
		}
	}
	return out
}

func (wv *linuxWebView) finishSchemeRequestError(req uintptr, err error) {
	domB := cStringBytes("etch-webview")
	quark := wv.lib.gQuarkFromString(&domB[0])
	msgB := cStringBytes(err.Error())
	ge := wv.lib.gErrorNewLiteral(quark, 1, &msgB[0])
	wv.lib.webkitURISchemeRequestFinishError(req, ge)
	wv.lib.gErrorFree(ge)
}

func (wv *linuxWebView) applyUserScriptsLocked(ucm uintptr, scripts []protocol.UserScript) {
	if ucm == 0 {
		return
	}
	wv.lib.webkitUserContentManagerRemoveAllScripts(ucm)
	for _, s := range scripts {
		if s.Source == "" {
			continue
		}
		frames := webkitInjectTopFrame
		if s.AllFrames {
			frames = webkitInjectAllFrames
		}
		injTime := webkitInjectAtDocStart
		if s.InjectionTime == protocol.InjectDocumentEnd {
			injTime = webkitInjectAtDocEnd
		}
		srcB := cStringBytes(s.Source)
		us := wv.lib.webkitUserScriptNew(&srcB[0], frames, injTime, 0, 0)
		if us != 0 {
			wv.lib.webkitUserContentManagerAddScript(ucm, us)
			wv.lib.webkitUserScriptUnref(us)
		}
	}
}

// --- engine.Backend & engine.TextureBackend ---

func (wv *linuxWebView) NativeView() *etch.NativeView { return nil }

func (wv *linuxWebView) currentScale() float64 {
	wv.sizeMu.Lock()
	s := wv.scale
	wv.sizeMu.Unlock()
	if s <= 0 {
		return 1.0
	}
	return s
}

func (wv *linuxWebView) Resize(w, h, scale float64) {
	if wv.closed.Load() {
		return
	}
	iw := int(math.Round(w))
	ih := int(math.Round(h))
	if iw < 1 {
		iw = 1
	}
	if ih < 1 {
		ih = 1
	}
	if scale <= 0 || math.IsNaN(scale) || math.IsInf(scale, 0) {
		scale = 1.0
	}

	wv.sizeMu.Lock()
	if wv.width == iw && wv.height == ih && wv.scale == scale {
		wv.sizeMu.Unlock()
		return
	}
	scaleChanged := wv.scale != scale
	wv.width = iw
	wv.height = ih
	wv.scale = scale
	wv.sizeMu.Unlock()

	wv.rt.postOnGLib(func() {
		if wv.closed.Load() || wv.wpeView == 0 {
			return
		}
		if wv.toplevel != 0 {
			if scaleChanged {
				wv.lib.wpeToplevelScaleChanged(wv.toplevel, scale)
			}
			wv.lib.wpeToplevelResize(wv.toplevel, int32(iw), int32(ih))
		}
		wv.lib.wpeViewResized(wv.wpeView, int32(iw), int32(ih))
	})
}

func (wv *linuxWebView) SetOnFrame(fn func()) {
	wv.frameMu.Lock()
	wv.onFrame = fn
	hasPending := wv.hasPendingFrame
	wv.frameMu.Unlock()
	if fn != nil && hasPending {
		fn()
	}
}

func (wv *linuxWebView) ConsumeFrame() (TextureFrame, bool) {
	wv.frameMu.Lock()
	if !wv.hasPendingFrame {
		wv.frameMu.Unlock()
		return TextureFrame{}, false
	}
	f := wv.pendingFrame
	wv.pendingFrame = TextureFrame{}
	wv.hasPendingFrame = false
	wv.frameMu.Unlock()
	return f, true
}

// --- protocol.Page implementation ---

func (wv *linuxWebView) LoadURL(rawURL string) error {
	if wv.closed.Load() {
		return protocol.ErrClosed
	}
	wv.rt.postOnGLib(func() {
		if wv.closed.Load() || wv.webView == 0 {
			return
		}
		b := cStringBytes(rawURL)
		wv.lib.webkitWebViewLoadURI(wv.webView, &b[0])
	})
	return nil
}

func (wv *linuxWebView) LoadHTML(html, baseURL string) error {
	if wv.closed.Load() {
		return protocol.ErrClosed
	}
	wv.rt.postOnGLib(func() {
		if wv.closed.Load() || wv.webView == 0 {
			return
		}
		htmlB := cStringBytes(html)
		var basePtr *byte
		var baseB []byte
		if baseURL != "" {
			baseB = cStringBytes(baseURL)
			basePtr = &baseB[0]
		}
		wv.lib.webkitWebViewLoadHTML(wv.webView, &htmlB[0], basePtr)
	})
	return nil
}

func (wv *linuxWebView) Reload(ignoreCache bool) error {
	if wv.closed.Load() {
		return protocol.ErrClosed
	}
	wv.rt.postOnGLib(func() {
		if wv.closed.Load() || wv.webView == 0 {
			return
		}
		if ignoreCache {
			wv.lib.webkitWebViewReloadBypassCache(wv.webView)
		} else {
			wv.lib.webkitWebViewReload(wv.webView)
		}
	})
	return nil
}

func (wv *linuxWebView) StopLoading() error {
	if wv.closed.Load() {
		return protocol.ErrClosed
	}
	wv.rt.postOnGLib(func() {
		if wv.closed.Load() || wv.webView == 0 {
			return
		}
		wv.lib.webkitWebViewStopLoading(wv.webView)
	})
	return nil
}

func (wv *linuxWebView) GoBack() error {
	if wv.closed.Load() {
		return protocol.ErrClosed
	}
	wv.rt.postOnGLib(func() {
		if wv.closed.Load() || wv.webView == 0 {
			return
		}
		wv.lib.webkitWebViewGoBack(wv.webView)
	})
	return nil
}

func (wv *linuxWebView) GoForward() error {
	if wv.closed.Load() {
		return protocol.ErrClosed
	}
	wv.rt.postOnGLib(func() {
		if wv.closed.Load() || wv.webView == 0 {
			return
		}
		wv.lib.webkitWebViewGoForward(wv.webView)
	})
	return nil
}

func (wv *linuxWebView) CanGoBack() bool    { return !wv.closed.Load() && wv.canGoBack.Load() }
func (wv *linuxWebView) CanGoForward() bool { return !wv.closed.Load() && wv.canGoForward.Load() }
func (wv *linuxWebView) IsLoading() bool    { return !wv.closed.Load() && wv.isLoading.Load() }

func (wv *linuxWebView) URL() string {
	wv.stateMu.RLock()
	u := wv.url
	wv.stateMu.RUnlock()
	return u
}

func (wv *linuxWebView) Title() string {
	wv.stateMu.RLock()
	t := wv.title
	wv.stateMu.RUnlock()
	return t
}

func (wv *linuxWebView) Eval(js string) error {
	if wv.closed.Load() {
		return protocol.ErrClosed
	}
	wv.rt.postOnGLib(func() {
		if wv.closed.Load() || wv.webView == 0 {
			return
		}
		b := cStringBytes(js)
		wv.lib.webkitWebViewEvaluateJS(wv.webView, &b[0], int64(len(js)), nil, nil, 0, 0, 0)
	})
	return nil
}

func (wv *linuxWebView) EvalResult(ctx context.Context, js string) (string, error) {
	if wv.closed.Load() {
		return "", protocol.ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	res, err := wv.evalAsyncWrapped(ctx, protocol.WrapAsyncEvalExpression(js))
	if err != nil && isJSSyntaxError(err) {
		// Allow statement lists / explicit return bodies as fallback while still
		// returning *protocol.EvalError on genuine syntax errors.
		if bodyRes, bodyErr := wv.evalAsyncWrapped(ctx, protocol.WrapAsyncEvalBody(js)); bodyErr == nil {
			return bodyRes, nil
		}
	}
	return res, err
}

func isJSSyntaxError(err error) bool {
	var evalErr *protocol.EvalError
	if !errors.As(err, &evalErr) {
		return false
	}
	return strings.Contains(evalErr.Message, "SyntaxError") || strings.Contains(evalErr.Message, "Unexpected")
}

func (wv *linuxWebView) evalAsyncWrapped(ctx context.Context, wrappedBody string) (string, error) {
	op := &asyncEvalOp{
		wv: wv,
		ch: make(chan evalResultMsg, 1),
	}
	id := asyncEvalRegistry.Add(op)

	wv.pendingMu.Lock()
	if wv.closed.Load() {
		wv.pendingMu.Unlock()
		asyncEvalRegistry.Delete(id)
		return "", protocol.ErrClosed
	}
	wv.pendingEvals[id] = op
	wv.pendingMu.Unlock()

	wv.rt.postOnGLib(func() {
		if wv.closed.Load() || wv.webView == 0 {
			if taken, ok := asyncEvalRegistry.Take(id); ok {
				wv.removePendingEval(id)
				taken.resolve("", protocol.ErrClosed)
			}
			return
		}
		canc := wv.lib.gCancellableNew()
		op.cancellable = canc
		b := cStringBytes(wrappedBody)
		wv.lib.webkitWebViewCallAsyncJSFunc(wv.webView, &b[0], int64(len(wrappedBody)), 0, nil, nil, canc, cbAsyncEvalDone, id)
	})

	select {
	case msg := <-op.ch:
		return msg.val, msg.err
	case <-ctx.Done():
		wv.cancelEvalOp(id)
		return "", ctx.Err()
	}
}

func (wv *linuxWebView) cancelEvalOp(id uintptr) {
	wv.rt.postOnGLib(func() {
		if op, ok := asyncEvalRegistry.Get(id); ok && op.cancellable != 0 {
			wv.lib.gCancellableCancel(op.cancellable)
		}
	})
}

func (wv *linuxWebView) removePendingEval(id uintptr) {
	wv.pendingMu.Lock()
	delete(wv.pendingEvals, id)
	wv.pendingMu.Unlock()
}

func (wv *linuxWebView) removePendingSnap(id uintptr) {
	wv.pendingMu.Lock()
	delete(wv.pendingSnaps, id)
	wv.pendingMu.Unlock()
}

func (wv *linuxWebView) removePendingClear(id uintptr) {
	wv.pendingMu.Lock()
	delete(wv.pendingClears, id)
	wv.pendingMu.Unlock()
}

func (wv *linuxWebView) SetUserScripts(scripts []protocol.UserScript) error {
	if wv.closed.Load() {
		return protocol.ErrClosed
	}
	wv.stateMu.Lock()
	merged := protocol.MergeUserScripts(wv.scripts, scripts)
	wv.scripts = merged
	wv.stateMu.Unlock()

	wv.rt.invokeOnGLib(func() {
		if wv.closed.Load() || wv.ucm == 0 {
			return
		}
		wv.applyUserScriptsLocked(wv.ucm, merged)
	})
	return nil
}

func (wv *linuxWebView) SetBackgroundColor(color string) error {
	if wv.closed.Load() {
		return protocol.ErrClosed
	}
	c, err := protocol.ResolveColor(color, false)
	if err != nil {
		return err
	}
	wv.transparent.Store(c.IsTransparent())
	r, g, b, a := c.RGBA64()
	wv.rt.postOnGLib(func() {
		if wv.closed.Load() || wv.webView == 0 {
			return
		}
		wc := webkitColor{red: r, green: g, blue: b, alpha: a}
		wv.lib.webkitWebViewSetBackgroundColor(wv.webView, &wc)
	})
	return nil
}

func (wv *linuxWebView) SetZoom(factor float64) error {
	if wv.closed.Load() {
		return protocol.ErrClosed
	}
	if factor <= 0 || math.IsNaN(factor) || math.IsInf(factor, 0) {
		return fmt.Errorf("etch-webview: invalid zoom factor %v", factor)
	}
	wv.zoomBits.Store(math.Float64bits(factor))
	wv.rt.postOnGLib(func() {
		if wv.closed.Load() || wv.webView == 0 {
			return
		}
		wv.lib.webkitWebViewSetZoomLevel(wv.webView, factor)
	})
	return nil
}

func (wv *linuxWebView) Zoom() float64 {
	return math.Float64frombits(wv.zoomBits.Load())
}

func (wv *linuxWebView) SetMuted(muted bool) error {
	if wv.closed.Load() {
		return protocol.ErrClosed
	}
	wv.muted.Store(muted)
	var m int32
	if muted {
		m = 1
	}
	wv.rt.postOnGLib(func() {
		if wv.closed.Load() || wv.webView == 0 {
			return
		}
		wv.lib.webkitWebViewSetIsMuted(wv.webView, m)
	})
	return nil
}

func (wv *linuxWebView) IsMuted() bool {
	return wv.muted.Load()
}

func (wv *linuxWebView) OpenDevTools() error {
	if wv.closed.Load() {
		return protocol.ErrClosed
	}
	if wv.lib.webkitWebViewToggleInspector == nil {
		return protocol.ErrUnsupported
	}
	wv.rt.invokeOnGLib(func() {
		if wv.closed.Load() || wv.webView == 0 {
			return
		}
		if wv.settings != 0 {
			wv.lib.webkitSettingsSetEnableDeveloperExtras(wv.settings, 1)
		}
		if !wv.devToolsOpen.Load() {
			wv.lib.webkitWebViewToggleInspector(wv.webView)
			wv.devToolsOpen.Store(true)
		}
	})
	return nil
}

func (wv *linuxWebView) CloseDevTools() error {
	if wv.closed.Load() {
		return protocol.ErrClosed
	}
	if wv.lib.webkitWebViewToggleInspector == nil {
		return protocol.ErrUnsupported
	}
	wv.rt.invokeOnGLib(func() {
		if wv.closed.Load() || wv.webView == 0 {
			return
		}
		if wv.devToolsOpen.Load() {
			wv.lib.webkitWebViewToggleInspector(wv.webView)
			wv.devToolsOpen.Store(false)
		}
	})
	return nil
}

func (wv *linuxWebView) IsDevToolsOpen() bool {
	return !wv.closed.Load() && wv.devToolsOpen.Load()
}

func (wv *linuxWebView) CapturePNG(ctx context.Context) ([]byte, error) {
	if wv.closed.Load() {
		return nil, protocol.ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	op := &asyncSnapshotOp{
		wv: wv,
		ch: make(chan snapshotMsg, 1),
	}
	id := snapshotRegistry.Add(op)

	wv.pendingMu.Lock()
	if wv.closed.Load() {
		wv.pendingMu.Unlock()
		snapshotRegistry.Delete(id)
		return nil, protocol.ErrClosed
	}
	wv.pendingSnaps[id] = op
	wv.pendingMu.Unlock()

	snapOpts := webkitSnapshotOptNone
	if wv.transparent.Load() {
		snapOpts |= webkitSnapshotOptTransparentBackground
	}

	wv.rt.postOnGLib(func() {
		if wv.closed.Load() || wv.webView == 0 {
			if taken, ok := snapshotRegistry.Take(id); ok {
				wv.removePendingSnap(id)
				taken.resolve(nil, protocol.ErrClosed)
			}
			return
		}
		canc := wv.lib.gCancellableNew()
		op.cancellable = canc
		wv.lib.webkitWebViewGetSnapshot(wv.webView, webkitSnapshotRegionVisible, snapOpts, canc, cbSnapshotDone, id)
	})

	select {
	case msg := <-op.ch:
		return msg.png, msg.err
	case <-ctx.Done():
		wv.rt.postOnGLib(func() {
			if p, ok := snapshotRegistry.Get(id); ok && p.cancellable != 0 {
				wv.lib.gCancellableCancel(p.cancellable)
			}
		})
		return nil, ctx.Err()
	}
}

func (wv *linuxWebView) ClearBrowsingData(ctx context.Context) error {
	if wv.closed.Load() {
		return protocol.ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	op := &asyncClearOp{
		wv: wv,
		ch: make(chan error, 1),
	}
	id := clearDataRegistry.Add(op)

	wv.pendingMu.Lock()
	if wv.closed.Load() {
		wv.pendingMu.Unlock()
		clearDataRegistry.Delete(id)
		return protocol.ErrClosed
	}
	wv.pendingClears[id] = op
	wv.pendingMu.Unlock()

	wv.rt.postOnGLib(func() {
		if wv.closed.Load() || wv.netSess == 0 {
			if taken, ok := clearDataRegistry.Take(id); ok {
				wv.removePendingClear(id)
				taken.resolve(protocol.ErrClosed)
			}
			return
		}
		dm := wv.lib.webkitNetworkSessionGetWebsiteDataManager(wv.netSess)
		if dm == 0 {
			if taken, ok := clearDataRegistry.Take(id); ok {
				wv.removePendingClear(id)
				taken.resolve(nil)
			}
			return
		}
		canc := wv.lib.gCancellableNew()
		op.cancellable = canc
		wv.lib.webkitWebsiteDataManagerClear(dm, webkitWebsiteDataAll, 0, canc, cbClearDataDone, id)
	})

	select {
	case err := <-op.ch:
		return err
	case <-ctx.Done():
		wv.rt.postOnGLib(func() {
			if p, ok := clearDataRegistry.Get(id); ok && p.cancellable != 0 {
				wv.lib.gCancellableCancel(p.cancellable)
			}
		})
		return ctx.Err()
	}
}

func (wv *linuxWebView) Focus() { wv.OnFocus(true) }
func (wv *linuxWebView) Blur()  { wv.OnFocus(false) }

func (wv *linuxWebView) IsClosed() bool {
	return wv.closed.Load()
}

func (wv *linuxWebView) Close() error {
	wv.closeOnce.Do(func() {
		wv.closed.Store(true)
		wv.lifeCancel()
		if off := wv.winCloseOff; off != nil {
			wv.winCloseOff = nil
			off()
		}

		// Release any unconsumed frame immediately so DMA-BUF FDs never leak.
		wv.frameMu.Lock()
		var leftover TextureFrame
		hasLeftover := wv.hasPendingFrame
		if hasLeftover {
			leftover = wv.pendingFrame
			wv.pendingFrame = TextureFrame{}
			wv.hasPendingFrame = false
		}
		wv.onFrame = nil
		wv.frameMu.Unlock()
		if hasLeftover {
			leftover.Release()
		}

		// Fail all in-flight async operations immediately with ErrClosed.
		wv.pendingMu.Lock()
		evals := wv.pendingEvals
		wv.pendingEvals = nil
		snaps := wv.pendingSnaps
		wv.pendingSnaps = nil
		clears := wv.pendingClears
		wv.pendingClears = nil
		wv.pendingMu.Unlock()

		for id, op := range evals {
			asyncEvalRegistry.Delete(id)
			op.resolve("", protocol.ErrClosed)
		}
		for id, op := range snaps {
			snapshotRegistry.Delete(id)
			op.resolve(nil, protocol.ErrClosed)
		}
		for id, op := range clears {
			clearDataRegistry.Delete(id)
			op.resolve(protocol.ErrClosed)
		}

		// Tear down all GObject handles and signal bindings on the GLib thread.
		wv.rt.invokeOnGLib(func() {
			wv.viewDestroyed.Store(true)
			for _, op := range evals {
				if c := op.cancellable; c != 0 {
					op.cancellable = 0
					wv.lib.gCancellableCancel(c)
					wv.lib.gObjectUnref(c)
				}
			}
			for _, op := range snaps {
				if c := op.cancellable; c != 0 {
					op.cancellable = 0
					wv.lib.gCancellableCancel(c)
					wv.lib.gObjectUnref(c)
				}
			}
			for _, op := range clears {
				if c := op.cancellable; c != 0 {
					op.cancellable = 0
					wv.lib.gCancellableCancel(c)
					wv.lib.gObjectUnref(c)
				}
			}
			for _, sb := range wv.signals {
				if sb.obj != 0 && sb.id != 0 {
					wv.lib.gSignalHandlerDisconnect(sb.obj, sb.id)
				}
			}
			wv.signals = nil

			if wv.ucm != 0 {
				etchName := cStringBytes("etch")
				wv.lib.webkitUserContentManagerUnregisterMsg(wv.ucm, &etchName[0], nil)
				wv.lib.webkitUserContentManagerRemoveAllScripts(wv.ucm)
			}

			if wv.wpeView != 0 {
				unregisterWPEView(wv.wpeView)
				wv.lib.wpeViewUnmap(wv.wpeView)
				wv.lib.wpeViewClosed(wv.wpeView)
				wv.wpeView = 0
				wv.toplevel = 0
			}

			if wv.webView != 0 {
				wv.lib.gObjectUnref(wv.webView)
				wv.webView = 0
			}
			if wv.policies != 0 {
				wv.lib.gObjectUnref(wv.policies)
				wv.policies = 0
			}
			if wv.settings != 0 {
				wv.lib.gObjectUnref(wv.settings)
				wv.settings = 0
			}
			if wv.ucm != 0 {
				wv.lib.gObjectUnref(wv.ucm)
				wv.ucm = 0
			}
			if wv.ownsNetSess && wv.netSess != 0 {
				wv.lib.gObjectUnref(wv.netSess)
			}
			wv.netSess = 0
			if wv.webCtx != 0 {
				wv.lib.gObjectUnref(wv.webCtx)
				wv.webCtx = 0
			}
		})

		for _, id := range wv.schemeEntryIDs {
			schemeRegistry.Delete(id)
		}
		wv.schemeEntryIDs = nil
		wvRegistry.Delete(wv.handleID)

		wv.cbMu.Lock()
		wv.cbClosed = true
		if wv.cb.OnClosed != nil {
			fn := wv.cb.OnClosed
			select {
			case wv.cbCh <- fn:
			default:
				go fn()
			}
		}
		close(wv.cbCh)
		wv.cbMu.Unlock()
	})
	return nil
}
