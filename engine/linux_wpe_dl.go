//go:build linux && !android && (amd64 || arm64)

package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"

	"ekesti.dev/etch-webview/protocol"
)

// GValue matches GLib's 64-bit GValue struct layout (24 bytes on LP64 Linux).
type gValue struct {
	gType uintptr
	data  [2]uint64
}

// gError matches GLib's 64-bit GError struct layout (16 bytes on LP64 Linux).
type gError struct {
	domain  uint32
	code    int32
	message *byte
}

// webkitColor matches WPE WebKit's WebKitColor struct layout (4 float64s).
type webkitColor struct {
	red   float64
	green float64
	blue  float64
	alpha float64
}

// GLib / GObject fundamental GTypes verified against glib-2.0 LP64 headers.
const (
	gTypeBoolean uintptr = 20
	gTypeInt     uintptr = 24
	gTypeUint    uintptr = 28
	gTypeDouble  uintptr = 60
	gTypeString  uintptr = 64
	gTypeObject  uintptr = 80
)

// WPE WebKit and WPEPlatform enum constants verified against 2.54 headers.
const (
	webkitLoadStarted    int32 = 0
	webkitLoadRedirected int32 = 1
	webkitLoadCommitted  int32 = 2
	webkitLoadFinished   int32 = 3

	webkitPolicyDecisionNavAction    int32 = 0
	webkitPolicyDecisionNewWinAction int32 = 1
	webkitPolicyDecisionResponse     int32 = 2

	webkitInjectAllFrames int32 = 0
	webkitInjectTopFrame  int32 = 1

	webkitInjectAtDocStart int32 = 0
	webkitInjectAtDocEnd   int32 = 1

	webkitSnapshotRegionVisible            int32  = 0
	webkitSnapshotOptNone                  uint32 = 0
	webkitSnapshotOptTransparentBackground uint32 = 1 << 1

	webkitWebsiteDataAll uint32 = (1 << 12) - 1

	webkitAutoplayAllow             int32 = 0
	webkitAutoplayAllowWithoutSound int32 = 1
	webkitAutoplayDeny              int32 = 2

	webkitWebProcessCrashed             int32 = 0
	webkitWebProcessExceededMemoryLimit int32 = 1
	webkitWebProcessTerminatedByAPI     int32 = 2

	soupMessageHeadersRequest  int32 = 0
	soupMessageHeadersResponse int32 = 1

	wpeEventPointerDown     uint32 = 1
	wpeEventPointerUp       uint32 = 2
	wpeEventPointerMove     uint32 = 3
	wpeEventPointerEnter    uint32 = 4
	wpeEventPointerLeave    uint32 = 5
	wpeEventScroll          uint32 = 6
	wpeEventKeyboardKeyDown uint32 = 7
	wpeEventKeyboardKeyUp   uint32 = 8

	wpeInputSourceMouse    uint32 = 0
	wpeInputSourceKeyboard uint32 = 2
	wpeInputSourceTouchpad uint32 = 4

	wpeModControl  uint32 = 1 << 0
	wpeModShift    uint32 = 1 << 1
	wpeModAlt      uint32 = 1 << 2
	wpeModMeta     uint32 = 1 << 3
	wpeModButton1  uint32 = 1 << 8
	wpeModButton2  uint32 = 1 << 9
	wpeModButton3  uint32 = 1 << 10
	wpeButtonLeft  uint32 = 1
	wpeButtonMid   uint32 = 2
	wpeButtonRight uint32 = 3

	// Verified LP64 struct offsets in WPEViewClass (sizeof(GObjectClass)==136).
	wpeViewClassOffsetRenderBuffer      uintptr = 144
	wpeViewClassOffsetSetCursorFromName uintptr = 168

	// DRM fourcc values for RGBA/BGRA DMA-BUF export.
	drmFormatARGB8888 uint32 = 0x34325241 // 'AR24' -> little-endian BGRA8
	drmFormatXRGB8888 uint32 = 0x34325258 // 'XR24' -> little-endian BGRX8
	drmFormatABGR8888 uint32 = 0x34324241 // 'AB24' -> little-endian RGBA8
	drmFormatXBGR8888 uint32 = 0x34324258 // 'XB24' -> little-endian RGBX8
)

type wpeLib struct {
	handleWPE    uintptr
	handleGLib   uintptr
	handleGObj   uintptr
	handleGIO    uintptr
	handleSoup   uintptr
	handleEGL    uintptr
	handleGLES   uintptr
	handleFDO    uintptr
	handleLibWPE uintptr

	wpePath      string
	wpePrefixDir string
	version      string
	major        uint32
	minor        uint32
	micro        uint32
	hasPlatform  bool
	hasFDO       bool
	hasEGLRead   bool

	// Raw C symbol addresses passed as GDestroyNotify.
	symGFree uintptr

	// GLib
	gMainContextDefault    func() uintptr
	gMainContextAcquire    func(uintptr) int32
	gMainContextRelease    func(uintptr)
	gMainContextInvokeFull func(ctx uintptr, priority int32, fn, data, notify uintptr)
	gMainLoopNew           func(ctx uintptr, isRunning int32) uintptr
	gMainLoopRun           func(loop uintptr)
	gMainLoopQuit          func(loop uintptr)
	gMainLoopUnref         func(loop uintptr)
	gBytesGetData          func(bytes uintptr, size *uintptr) *byte
	gBytesUnref            func(bytes uintptr)
	gErrorFree             func(err *gError)
	gErrorNewLiteral       func(domain uint32, code int32, msg *byte) *gError
	gQuarkFromString       func(s *byte) uint32
	gMalloc                func(n uintptr) *byte
	gFree                  func(ptr unsafe.Pointer)
	gSourceRemove          func(tag uint32) int32

	// GObject
	gObjectNewWithProperties func(objectType uintptr, nProps uint32, names **byte, values *gValue) uintptr
	gObjectRef               func(obj uintptr) uintptr
	gObjectRefSink           func(obj uintptr) uintptr
	gObjectUnref             func(obj uintptr)
	gValueInit               func(v *gValue, gtype uintptr) uintptr
	gValueSetObject          func(v *gValue, obj uintptr)
	gValueSetEnum            func(v *gValue, val int32)
	gValueSetInt             func(v *gValue, val int32)
	gValueSetBoolean         func(v *gValue, val int32)
	gValueUnset              func(v *gValue)
	gSignalConnectData       func(inst uintptr, sig *byte, handler, data, destroy uintptr, flags int32) uintptr
	gSignalHandlerDisconnect func(inst, handlerID uintptr)
	gTypeCheckInstanceIsA    func(inst, ifaceType uintptr) int32
	gTypeClassRef            func(gtype uintptr) unsafe.Pointer
	gTypeClassUnref          func(cls unsafe.Pointer)

	// GIO
	gCancellableNew               func() uintptr
	gCancellableCancel            func(c uintptr)
	gMemoryInputStreamNewFromData func(data *byte, length int64, destroy uintptr) uintptr
	gInputStreamReadAll           func(stream uintptr, buf *byte, count uintptr, bytesRead *uintptr, cancellable uintptr, errOut **gError) int32

	// libsoup-3.0
	soupMessageHeadersNew     func(typ int32) uintptr
	soupMessageHeadersUnref   func(hdrs uintptr)
	soupMessageHeadersAppend  func(hdrs uintptr, name, value *byte)
	soupMessageHeadersForeach func(hdrs, fn, userData uintptr)

	// WPEPlatform (WPE >= 2.50)
	wpeDisplayHeadlessNew     func() uintptr
	wpeDisplayConnect         func(disp uintptr, errOut **gError) int32
	wpeDisplaySetPrimary      func(disp uintptr)
	wpeDisplayGetEGLDisplay   func(disp uintptr, errOut **gError) uintptr
	wpeDisplayGetDRMDevice    func(disp uintptr) uintptr
	wpeViewHeadlessGetType    func() uintptr
	wpeViewGetToplevel        func(view uintptr) uintptr
	wpeViewGetWidth           func(view uintptr) int32
	wpeViewGetHeight          func(view uintptr) int32
	wpeViewResized            func(view uintptr, w, h int32)
	wpeViewSetVisible         func(view uintptr, visible int32)
	wpeViewMap                func(view uintptr)
	wpeViewUnmap              func(view uintptr)
	wpeViewClosed             func(view uintptr)
	wpeViewFocusIn            func(view uintptr)
	wpeViewFocusOut           func(view uintptr)
	wpeViewBufferRendered     func(view, buf uintptr)
	wpeViewBufferReleased     func(view, buf uintptr)
	wpeViewEvent              func(view, ev uintptr)
	wpeToplevelResize         func(tl uintptr, w, h int32) int32
	wpeToplevelScaleChanged   func(tl uintptr, scale float64)
	wpeBufferGetWidth         func(buf uintptr) int32
	wpeBufferGetHeight        func(buf uintptr) int32
	wpeBufferImportToPixels   func(buf uintptr, errOut **gError) uintptr
	wpeBufferImportToEGLImage func(buf uintptr, errOut **gError) uintptr
	wpeBufferDMABufGetType    func() uintptr
	wpeBufferDMABufGetFormat  func(buf uintptr) uint32
	wpeBufferDMABufGetNPlanes func(buf uintptr) uint32
	wpeBufferDMABufGetFD      func(buf uintptr, plane uint32) int32
	wpeBufferDMABufGetOffset  func(buf uintptr, plane uint32) uint32
	wpeBufferDMABufGetStride  func(buf uintptr, plane uint32) uint32
	wpeBufferDMABufGetMod     func(buf uintptr) uint64
	wpeBufferSHMGetType       func() uintptr
	wpeBufferSHMGetData       func(buf uintptr) uintptr
	wpeBufferSHMGetStride     func(buf uintptr) uint32
	wpeEventUnref             func(ev uintptr)
	wpeEventPointerMoveNew    func(typ uint32, view uintptr, src, ts, mods uint32, x, y, dx, dy float64) uintptr
	wpeEventPointerButtonNew  func(typ uint32, view uintptr, src, ts, mods, button uint32, x, y float64, pressCount uint32) uintptr
	wpeEventScrollNew         func(view uintptr, src, ts, mods uint32, dx, dy float64, precise, isStop int32, x, y float64) uintptr
	wpeEventKeyboardNew       func(typ uint32, view uintptr, src, ts, mods, keycode, keyval uint32) uintptr

	// WebKit (libWPEWebKit-2.0)
	webkitGetMajorVersion                      func() uint32
	webkitGetMinorVersion                      func() uint32
	webkitGetMicroVersion                      func() uint32
	webkitWebViewGetType                       func() uintptr
	webkitWebViewGetWPEView                    func(wv uintptr) uintptr
	webkitWebViewLoadURI                       func(wv uintptr, uri *byte)
	webkitWebViewLoadHTML                      func(wv uintptr, content, baseURI *byte)
	webkitWebViewReload                        func(wv uintptr)
	webkitWebViewReloadBypassCache             func(wv uintptr)
	webkitWebViewStopLoading                   func(wv uintptr)
	webkitWebViewGoBack                        func(wv uintptr)
	webkitWebViewGoForward                     func(wv uintptr)
	webkitWebViewCanGoBack                     func(wv uintptr) int32
	webkitWebViewCanGoForward                  func(wv uintptr) int32
	webkitWebViewGetURI                        func(wv uintptr) *byte
	webkitWebViewGetTitle                      func(wv uintptr) *byte
	webkitWebViewIsLoading                     func(wv uintptr) int32
	webkitWebViewSetBackgroundColor            func(wv uintptr, color *webkitColor)
	webkitWebViewSetZoomLevel                  func(wv uintptr, zoom float64)
	webkitWebViewGetZoomLevel                  func(wv uintptr) float64
	webkitWebViewSetIsMuted                    func(wv uintptr, muted int32)
	webkitWebViewGetIsMuted                    func(wv uintptr) int32
	webkitWebViewToggleInspector               func(wv uintptr)
	webkitWebViewExecEditingCmdWithArg         func(wv uintptr, cmd, arg *byte)
	webkitWebViewEvaluateJS                    func(wv uintptr, script *byte, length int64, worldName, sourceURI *byte, cancellable, cb, userData uintptr)
	webkitWebViewEvaluateJSFinish              func(wv, res uintptr, errOut **gError) uintptr
	webkitWebViewCallAsyncJSFunc               func(wv uintptr, body *byte, length int64, args uintptr, worldName, sourceURI *byte, cancellable, cb, userData uintptr)
	webkitWebViewCallAsyncJSFuncFinish         func(wv, res uintptr, errOut **gError) uintptr
	webkitWebViewGetSnapshot                   func(wv uintptr, region int32, opts uint32, cancellable, cb, userData uintptr)
	webkitWebViewGetSnapshotFinish             func(wv, res uintptr, errOut **gError) uintptr
	webkitImageGetWidth                        func(img uintptr) int32
	webkitImageGetHeight                       func(img uintptr) int32
	webkitImageGetStride                       func(img uintptr) uint32
	webkitImageAsBytes                         func(img uintptr) uintptr
	webkitWebContextNew                        func() uintptr
	webkitWebContextAddPathToSandbox           func(ctx uintptr, path *byte, readOnly int32)
	webkitWebContextGetSecurityManager         func(ctx uintptr) uintptr
	webkitWebContextRegisterURIScheme          func(ctx uintptr, scheme *byte, cb, userData, destroy uintptr)
	webkitSecurityManagerRegisterSecure        func(mgr uintptr, scheme *byte)
	webkitSecurityManagerRegisterCORS          func(mgr uintptr, scheme *byte)
	webkitNetworkSessionGetDefault             func() uintptr
	webkitNetworkSessionNew                    func(dataDir, cacheDir *byte) uintptr
	webkitNetworkSessionNewEphemeral           func() uintptr
	webkitNetworkSessionGetWebsiteDataManager  func(sess uintptr) uintptr
	webkitWebsiteDataManagerClear              func(dm uintptr, types uint32, timespan int64, cancellable, cb, userData uintptr)
	webkitWebsiteDataManagerClearFinish        func(dm, res uintptr, errOut **gError) int32
	webkitUserContentManagerNew                func() uintptr
	webkitUserContentManagerRegisterMsgHandler func(ucm uintptr, name, worldName *byte) int32
	webkitUserContentManagerUnregisterMsg      func(ucm uintptr, name, worldName *byte)
	webkitUserContentManagerAddScript          func(ucm, script uintptr)
	webkitUserContentManagerRemoveAllScripts   func(ucm uintptr)
	webkitUserScriptNew                        func(src *byte, injectedFrames, injectionTime int32, allowList, blockList uintptr) uintptr
	webkitUserScriptUnref                      func(script uintptr)
	webkitSettingsNew                          func() uintptr
	webkitSettingsSetEnableDeveloperExtras     func(s uintptr, enabled int32)
	webkitSettingsSetUserAgent                 func(s uintptr, ua *byte)
	webkitSettingsSetMediaPlaybackRequiresGest func(s uintptr, required int32)
	webkitSettingsSetJSCanOpenWindowsAuto      func(s uintptr, enabled int32)
	webkitWebsitePoliciesGetType               func() uintptr
	webkitAutoplayPolicyGetType                func() uintptr
	webkitURISchemeRequestGetURI               func(req uintptr) *byte
	webkitURISchemeRequestGetHTTPMethod        func(req uintptr) *byte
	webkitURISchemeRequestGetHTTPHeaders       func(req uintptr) uintptr
	webkitURISchemeRequestGetHTTPBody          func(req uintptr) uintptr
	webkitURISchemeRequestFinishWithResponse   func(req, resp uintptr)
	webkitURISchemeRequestFinishError          func(req uintptr, err *gError)
	webkitURISchemeResponseNew                 func(stream uintptr, length int64) uintptr
	webkitURISchemeResponseSetStatus           func(resp uintptr, code uint32, reason *byte)
	webkitURISchemeResponseSetContentType      func(resp uintptr, ct *byte)
	webkitURISchemeResponseSetHTTPHeaders      func(resp, hdrs uintptr)
	webkitPolicyDecisionUse                    func(dec uintptr)
	webkitPolicyDecisionIgnore                 func(dec uintptr)
	webkitNavigationPolicyDecisionGetNavAction func(dec uintptr) uintptr
	webkitNavigationActionGetRequest           func(act uintptr) uintptr
	webkitNavigationActionIsUserGesture        func(act uintptr) int32
	webkitNavigationActionGetFrameName         func(act uintptr) *byte
	webkitURIRequestGetURI                     func(req uintptr) *byte
	jscValueToString                           func(val uintptr) *byte
	jscValueToJSON                             func(val uintptr, indent uint32) *byte
	jscValueIsString                           func(val uintptr) int32
	jscValueIsNull                             func(val uintptr) int32
	jscValueIsUndefined                        func(val uintptr) int32

	// Optional EGL + GLES2 readback path (for DMA-BUF -> CPU fallback on drivers
	// where gbm_bo_map fails, such as NVIDIA tiled buffers).
	eglGetProcAddress           func(name *byte) uintptr
	eglBindAPI                  func(api uint32) uint32
	eglChooseConfig             func(dpy uintptr, attribList *int32, configs *uintptr, configSize int32, numConfig *int32) uint32
	eglCreateContext            func(dpy, config, shareCtx uintptr, attribList *int32) uintptr
	eglDestroyContext           func(dpy, ctx uintptr) uint32
	eglMakeCurrent              func(dpy, draw, read, ctx uintptr) uint32
	glGenTextures               func(n int32, tex *uint32)
	glDeleteTextures            func(n int32, tex *uint32)
	glBindTexture               func(target, tex uint32)
	glGenFramebuffers           func(n int32, fbo *uint32)
	glDeleteFramebuffers        func(n int32, fbo *uint32)
	glBindFramebuffer           func(target, fbo uint32)
	glFramebufferTexture2D      func(target, attachment, texTarget, tex uint32, level int32)
	glCheckFramebufferStatus    func(target uint32) uint32
	glReadPixels                func(x, y, w, h int32, format, typ uint32, data *byte)
	glEGLImageTargetTexture2DOE func(target uint32, image uintptr)
}

var (
	wpeOnce sync.Once
	wpeInst *wpeLib
	wpeErr  error
)

func multiarchDir() string {
	switch runtime.GOARCH {
	case "arm64":
		return "aarch64-linux-gnu"
	case "amd64":
		return "x86_64-linux-gnu"
	default:
		return runtime.GOARCH + "-linux-gnu"
	}
}

func candidateWPEPaths() []string {
	var out []string
	addDir := func(dir string) {
		if dir == "" {
			return
		}
		out = append(out,
			filepath.Join(dir, "libWPEWebKit-2.0.so.1"),
			filepath.Join(dir, "libWPEWebKit-2.0.so"),
		)
	}
	if envDir := os.Getenv("ETCH_WPE_LIB_DIR"); envDir != "" {
		addDir(envDir)
	}
	// Standard dynamic linker search paths (respects LD_LIBRARY_PATH and ld.so.cache).
	out = append(out, "libWPEWebKit-2.0.so.1", "libWPEWebKit-2.0.so")
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		addDir(filepath.Join(home, ".local", "wpe", "lib"))
		addDir(filepath.Join(home, ".local", "wpe", "root", "usr", "lib", multiarchDir()))
	}
	archDir := multiarchDir()
	addDir(filepath.Join("/usr/lib", archDir))
	addDir("/usr/local/lib")
	addDir("/usr/lib64")
	addDir("/usr/lib")
	return out
}

func dlopenFirst(names []string, flags int) (uintptr, string, error) {
	var lastErr error
	for _, name := range names {
		if filepath.IsAbs(name) {
			if _, err := os.Stat(name); err != nil {
				continue
			}
		}
		h, err := purego.Dlopen(name, flags)
		if err == nil && h != 0 {
			return h, name, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("library not found")
	}
	return 0, "", lastErr
}

func loadWPE() (*wpeLib, error) {
	wpeOnce.Do(func() {
		wpeInst, wpeErr = initWPELib()
	})
	return wpeInst, wpeErr
}

func initWPELib() (*wpeLib, error) {
	hGLib, _, err := dlopenFirst([]string{"libglib-2.0.so.0", "libglib-2.0.so"}, purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return nil, fmt.Errorf("%w: load libglib-2.0: %v", protocol.ErrRuntimeUnavailable, err)
	}
	hGObj, _, err := dlopenFirst([]string{"libgobject-2.0.so.0", "libgobject-2.0.so"}, purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return nil, fmt.Errorf("%w: load libgobject-2.0: %v", protocol.ErrRuntimeUnavailable, err)
	}
	hGIO, _, err := dlopenFirst([]string{"libgio-2.0.so.0", "libgio-2.0.so"}, purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return nil, fmt.Errorf("%w: load libgio-2.0: %v", protocol.ErrRuntimeUnavailable, err)
	}

	hWPE, wpePath, err := dlopenFirst(candidateWPEPaths(), purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return nil, fmt.Errorf("%w: load libWPEWebKit-2.0: %v", protocol.ErrRuntimeUnavailable, err)
	}

	l := &wpeLib{
		handleWPE:  hWPE,
		handleGLib: hGLib,
		handleGObj: hGObj,
		handleGIO:  hGIO,
		wpePath:    wpePath,
	}

	// Derive non-system prefix dir (e.g. ~/.local/wpe or ETCH_WPE_LIB_DIR parent)
	// so WebKit's bwrap sandbox grants read-only access to custom-prefix libs/execs.
	if filepath.IsAbs(wpePath) {
		libDir := filepath.Dir(wpePath)
		if !isSystemLibDir(libDir) {
			l.wpePrefixDir = detectPrefixDir(libDir)
			if os.Getenv("WEBKIT_EXEC_PATH") == "" {
				execDir := filepath.Join(libDir, "wpe-webkit-2.0")
				if st, stErr := os.Stat(execDir); stErr == nil && st.IsDir() {
					_ = os.Setenv("WEBKIT_EXEC_PATH", execDir)
				}
			}
			if os.Getenv("WEBKIT_INJECTED_BUNDLE_PATH") == "" {
				bundleDir := filepath.Join(libDir, "wpe-webkit-2.0", "injected-bundle")
				if st, stErr := os.Stat(bundleDir); stErr == nil && st.IsDir() {
					_ = os.Setenv("WEBKIT_INJECTED_BUNDLE_PATH", bundleDir)
				}
			}
		}
	}

	// Optional companion libs for Soup headers, FDO probe, and EGL/GLES2 readback.
	if hSoup, _, err := dlopenFirst([]string{"libsoup-3.0.so.0", "libsoup-3.0.so"}, purego.RTLD_NOW|purego.RTLD_GLOBAL); err == nil {
		l.handleSoup = hSoup
	}
	if hFDO, _, err := dlopenFirst(companionPaths(wpePath, "libWPEBackend-fdo-1.0.so.1", "libWPEBackend-fdo-1.0.so"), purego.RTLD_LAZY|purego.RTLD_LOCAL); err == nil {
		l.handleFDO = hFDO
		l.hasFDO = true
	}
	if hLibWPE, _, err := dlopenFirst(companionPaths(wpePath, "libwpe-1.0.so.1", "libwpe-1.0.so"), purego.RTLD_LAZY|purego.RTLD_LOCAL); err == nil {
		l.handleLibWPE = hLibWPE
	}
	if hEGL, _, err := dlopenFirst([]string{"libEGL.so.1", "libEGL.so"}, purego.RTLD_LAZY|purego.RTLD_LOCAL); err == nil {
		l.handleEGL = hEGL
	}
	if hGLES, _, err := dlopenFirst([]string{"libGLESv2.so.2", "libGLESv2.so"}, purego.RTLD_LAZY|purego.RTLD_LOCAL); err == nil {
		l.handleGLES = hGLES
	}

	if err := l.bindSymbols(); err != nil {
		return nil, fmt.Errorf("%w: bind WPE symbols: %v", protocol.ErrRuntimeUnavailable, err)
	}

	l.major = l.webkitGetMajorVersion()
	l.minor = l.webkitGetMinorVersion()
	l.micro = l.webkitGetMicroVersion()
	l.version = fmt.Sprintf("%d.%d.%d", l.major, l.minor, l.micro)

	if !l.hasPlatform {
		return nil, fmt.Errorf("%w: WPE WebKit %s lacks WPEPlatform headless API (requires WPE WebKit >= 2.50)", protocol.ErrRuntimeUnavailable, l.version)
	}
	return l, nil
}

func isSystemLibDir(dir string) bool {
	clean := filepath.Clean(dir)
	return clean == "/usr/lib" || clean == "/usr/lib64" || clean == "/lib" || clean == "/lib64" ||
		clean == filepath.Join("/usr/lib", multiarchDir()) ||
		clean == filepath.Join("/lib", multiarchDir())
}

func detectPrefixDir(libDir string) string {
	clean := filepath.Clean(libDir)
	// Walk up past lib / aarch64-linux-gnu / usr / root if inside a user prefix.
	if base := filepath.Base(clean); base == "lib" || base == "lib64" {
		return filepath.Dir(clean)
	}
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		cur := resolved
		for range 4 {
			if filepath.Base(cur) == "root" {
				return filepath.Dir(cur)
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
	}
	return clean
}

func companionPaths(wpePath string, names ...string) []string {
	var out []string
	if filepath.IsAbs(wpePath) {
		dir := filepath.Dir(wpePath)
		for _, n := range names {
			out = append(out, filepath.Join(dir, n))
		}
	}
	out = append(out, names...)
	return out
}

func registerRequired(fptr any, handle uintptr, name string) error {
	sym, err := purego.Dlsym(handle, name)
	if err != nil || sym == 0 {
		return fmt.Errorf("missing symbol %s", name)
	}
	purego.RegisterFunc(fptr, sym)
	return nil
}

func registerOptional(fptr any, handle uintptr, name string) bool {
	if handle == 0 {
		return false
	}
	sym, err := purego.Dlsym(handle, name)
	if err != nil || sym == 0 {
		return false
	}
	purego.RegisterFunc(fptr, sym)
	return true
}

func (l *wpeLib) bindSymbols() error {
	var firstErr error
	req := func(fptr any, h uintptr, name string) {
		if firstErr != nil {
			return
		}
		if err := registerRequired(fptr, h, name); err != nil {
			firstErr = err
		}
	}

	// GLib
	req(&l.gMainContextDefault, l.handleGLib, "g_main_context_default")
	req(&l.gMainContextAcquire, l.handleGLib, "g_main_context_acquire")
	req(&l.gMainContextRelease, l.handleGLib, "g_main_context_release")
	req(&l.gMainContextInvokeFull, l.handleGLib, "g_main_context_invoke_full")
	req(&l.gMainLoopNew, l.handleGLib, "g_main_loop_new")
	req(&l.gMainLoopRun, l.handleGLib, "g_main_loop_run")
	req(&l.gMainLoopQuit, l.handleGLib, "g_main_loop_quit")
	req(&l.gMainLoopUnref, l.handleGLib, "g_main_loop_unref")
	req(&l.gBytesGetData, l.handleGLib, "g_bytes_get_data")
	req(&l.gBytesUnref, l.handleGLib, "g_bytes_unref")
	req(&l.gErrorFree, l.handleGLib, "g_error_free")
	req(&l.gErrorNewLiteral, l.handleGLib, "g_error_new_literal")
	req(&l.gQuarkFromString, l.handleGLib, "g_quark_from_string")
	req(&l.gMalloc, l.handleGLib, "g_malloc")
	req(&l.gFree, l.handleGLib, "g_free")
	req(&l.gSourceRemove, l.handleGLib, "g_source_remove")
	if sym, err := purego.Dlsym(l.handleGLib, "g_free"); err == nil {
		l.symGFree = sym
	}

	// GObject
	req(&l.gObjectNewWithProperties, l.handleGObj, "g_object_new_with_properties")
	req(&l.gObjectRef, l.handleGObj, "g_object_ref")
	req(&l.gObjectRefSink, l.handleGObj, "g_object_ref_sink")
	req(&l.gObjectUnref, l.handleGObj, "g_object_unref")
	req(&l.gValueInit, l.handleGObj, "g_value_init")
	req(&l.gValueSetObject, l.handleGObj, "g_value_set_object")
	req(&l.gValueSetEnum, l.handleGObj, "g_value_set_enum")
	req(&l.gValueSetInt, l.handleGObj, "g_value_set_int")
	req(&l.gValueSetBoolean, l.handleGObj, "g_value_set_boolean")
	req(&l.gValueUnset, l.handleGObj, "g_value_unset")
	req(&l.gSignalConnectData, l.handleGObj, "g_signal_connect_data")
	req(&l.gSignalHandlerDisconnect, l.handleGObj, "g_signal_handler_disconnect")
	req(&l.gTypeCheckInstanceIsA, l.handleGObj, "g_type_check_instance_is_a")
	req(&l.gTypeClassRef, l.handleGObj, "g_type_class_ref")
	req(&l.gTypeClassUnref, l.handleGObj, "g_type_class_unref")

	// GIO
	req(&l.gCancellableNew, l.handleGIO, "g_cancellable_new")
	req(&l.gCancellableCancel, l.handleGIO, "g_cancellable_cancel")
	req(&l.gMemoryInputStreamNewFromData, l.handleGIO, "g_memory_input_stream_new_from_data")
	req(&l.gInputStreamReadAll, l.handleGIO, "g_input_stream_read_all")

	// libsoup-3.0 (optional if symbol is in WPE/global namespace)
	soupH := l.handleSoup
	if soupH == 0 {
		soupH = l.handleWPE
	}
	registerOptional(&l.soupMessageHeadersNew, soupH, "soup_message_headers_new")
	registerOptional(&l.soupMessageHeadersUnref, soupH, "soup_message_headers_unref")
	registerOptional(&l.soupMessageHeadersAppend, soupH, "soup_message_headers_append")
	registerOptional(&l.soupMessageHeadersForeach, soupH, "soup_message_headers_foreach")

	// WebKit version & core API
	req(&l.webkitGetMajorVersion, l.handleWPE, "webkit_get_major_version")
	req(&l.webkitGetMinorVersion, l.handleWPE, "webkit_get_minor_version")
	req(&l.webkitGetMicroVersion, l.handleWPE, "webkit_get_micro_version")
	req(&l.webkitWebViewGetType, l.handleWPE, "webkit_web_view_get_type")
	req(&l.webkitWebViewLoadURI, l.handleWPE, "webkit_web_view_load_uri")
	req(&l.webkitWebViewLoadHTML, l.handleWPE, "webkit_web_view_load_html")
	req(&l.webkitWebViewReload, l.handleWPE, "webkit_web_view_reload")
	req(&l.webkitWebViewReloadBypassCache, l.handleWPE, "webkit_web_view_reload_bypass_cache")
	req(&l.webkitWebViewStopLoading, l.handleWPE, "webkit_web_view_stop_loading")
	req(&l.webkitWebViewGoBack, l.handleWPE, "webkit_web_view_go_back")
	req(&l.webkitWebViewGoForward, l.handleWPE, "webkit_web_view_go_forward")
	req(&l.webkitWebViewCanGoBack, l.handleWPE, "webkit_web_view_can_go_back")
	req(&l.webkitWebViewCanGoForward, l.handleWPE, "webkit_web_view_can_go_forward")
	req(&l.webkitWebViewGetURI, l.handleWPE, "webkit_web_view_get_uri")
	req(&l.webkitWebViewGetTitle, l.handleWPE, "webkit_web_view_get_title")
	req(&l.webkitWebViewIsLoading, l.handleWPE, "webkit_web_view_is_loading")
	req(&l.webkitWebViewSetBackgroundColor, l.handleWPE, "webkit_web_view_set_background_color")
	req(&l.webkitWebViewSetZoomLevel, l.handleWPE, "webkit_web_view_set_zoom_level")
	req(&l.webkitWebViewGetZoomLevel, l.handleWPE, "webkit_web_view_get_zoom_level")
	req(&l.webkitWebViewSetIsMuted, l.handleWPE, "webkit_web_view_set_is_muted")
	req(&l.webkitWebViewGetIsMuted, l.handleWPE, "webkit_web_view_get_is_muted")
	registerOptional(&l.webkitWebViewToggleInspector, l.handleWPE, "webkit_web_view_toggle_inspector")
	registerOptional(&l.webkitWebViewExecEditingCmdWithArg, l.handleWPE, "webkit_web_view_execute_editing_command_with_argument")
	req(&l.webkitWebViewEvaluateJS, l.handleWPE, "webkit_web_view_evaluate_javascript")
	req(&l.webkitWebViewEvaluateJSFinish, l.handleWPE, "webkit_web_view_evaluate_javascript_finish")
	req(&l.webkitWebViewCallAsyncJSFunc, l.handleWPE, "webkit_web_view_call_async_javascript_function")
	req(&l.webkitWebViewCallAsyncJSFuncFinish, l.handleWPE, "webkit_web_view_call_async_javascript_function_finish")
	req(&l.webkitWebViewGetSnapshot, l.handleWPE, "webkit_web_view_get_snapshot")
	req(&l.webkitWebViewGetSnapshotFinish, l.handleWPE, "webkit_web_view_get_snapshot_finish")
	req(&l.webkitImageGetWidth, l.handleWPE, "webkit_image_get_width")
	req(&l.webkitImageGetHeight, l.handleWPE, "webkit_image_get_height")
	req(&l.webkitImageGetStride, l.handleWPE, "webkit_image_get_stride")
	req(&l.webkitImageAsBytes, l.handleWPE, "webkit_image_as_bytes")
	req(&l.webkitWebContextNew, l.handleWPE, "webkit_web_context_new")
	registerOptional(&l.webkitWebContextAddPathToSandbox, l.handleWPE, "webkit_web_context_add_path_to_sandbox")
	req(&l.webkitWebContextGetSecurityManager, l.handleWPE, "webkit_web_context_get_security_manager")
	req(&l.webkitWebContextRegisterURIScheme, l.handleWPE, "webkit_web_context_register_uri_scheme")
	req(&l.webkitSecurityManagerRegisterSecure, l.handleWPE, "webkit_security_manager_register_uri_scheme_as_secure")
	req(&l.webkitSecurityManagerRegisterCORS, l.handleWPE, "webkit_security_manager_register_uri_scheme_as_cors_enabled")
	req(&l.webkitNetworkSessionGetDefault, l.handleWPE, "webkit_network_session_get_default")
	req(&l.webkitNetworkSessionNew, l.handleWPE, "webkit_network_session_new")
	req(&l.webkitNetworkSessionNewEphemeral, l.handleWPE, "webkit_network_session_new_ephemeral")
	req(&l.webkitNetworkSessionGetWebsiteDataManager, l.handleWPE, "webkit_network_session_get_website_data_manager")
	req(&l.webkitWebsiteDataManagerClear, l.handleWPE, "webkit_website_data_manager_clear")
	req(&l.webkitWebsiteDataManagerClearFinish, l.handleWPE, "webkit_website_data_manager_clear_finish")
	req(&l.webkitUserContentManagerNew, l.handleWPE, "webkit_user_content_manager_new")
	req(&l.webkitUserContentManagerRegisterMsgHandler, l.handleWPE, "webkit_user_content_manager_register_script_message_handler")
	req(&l.webkitUserContentManagerUnregisterMsg, l.handleWPE, "webkit_user_content_manager_unregister_script_message_handler")
	req(&l.webkitUserContentManagerAddScript, l.handleWPE, "webkit_user_content_manager_add_script")
	req(&l.webkitUserContentManagerRemoveAllScripts, l.handleWPE, "webkit_user_content_manager_remove_all_scripts")
	req(&l.webkitUserScriptNew, l.handleWPE, "webkit_user_script_new")
	req(&l.webkitUserScriptUnref, l.handleWPE, "webkit_user_script_unref")
	req(&l.webkitSettingsNew, l.handleWPE, "webkit_settings_new")
	req(&l.webkitSettingsSetEnableDeveloperExtras, l.handleWPE, "webkit_settings_set_enable_developer_extras")
	req(&l.webkitSettingsSetUserAgent, l.handleWPE, "webkit_settings_set_user_agent")
	req(&l.webkitSettingsSetMediaPlaybackRequiresGest, l.handleWPE, "webkit_settings_set_media_playback_requires_user_gesture")
	req(&l.webkitSettingsSetJSCanOpenWindowsAuto, l.handleWPE, "webkit_settings_set_javascript_can_open_windows_automatically")
	registerOptional(&l.webkitWebsitePoliciesGetType, l.handleWPE, "webkit_website_policies_get_type")
	registerOptional(&l.webkitAutoplayPolicyGetType, l.handleWPE, "webkit_autoplay_policy_get_type")
	req(&l.webkitURISchemeRequestGetURI, l.handleWPE, "webkit_uri_scheme_request_get_uri")
	req(&l.webkitURISchemeRequestGetHTTPMethod, l.handleWPE, "webkit_uri_scheme_request_get_http_method")
	req(&l.webkitURISchemeRequestGetHTTPHeaders, l.handleWPE, "webkit_uri_scheme_request_get_http_headers")
	registerOptional(&l.webkitURISchemeRequestGetHTTPBody, l.handleWPE, "webkit_uri_scheme_request_get_http_body")
	req(&l.webkitURISchemeRequestFinishWithResponse, l.handleWPE, "webkit_uri_scheme_request_finish_with_response")
	req(&l.webkitURISchemeRequestFinishError, l.handleWPE, "webkit_uri_scheme_request_finish_error")
	req(&l.webkitURISchemeResponseNew, l.handleWPE, "webkit_uri_scheme_response_new")
	req(&l.webkitURISchemeResponseSetStatus, l.handleWPE, "webkit_uri_scheme_response_set_status")
	req(&l.webkitURISchemeResponseSetContentType, l.handleWPE, "webkit_uri_scheme_response_set_content_type")
	req(&l.webkitURISchemeResponseSetHTTPHeaders, l.handleWPE, "webkit_uri_scheme_response_set_http_headers")
	req(&l.webkitPolicyDecisionUse, l.handleWPE, "webkit_policy_decision_use")
	req(&l.webkitPolicyDecisionIgnore, l.handleWPE, "webkit_policy_decision_ignore")
	req(&l.webkitNavigationPolicyDecisionGetNavAction, l.handleWPE, "webkit_navigation_policy_decision_get_navigation_action")
	req(&l.webkitNavigationActionGetRequest, l.handleWPE, "webkit_navigation_action_get_request")
	req(&l.webkitNavigationActionIsUserGesture, l.handleWPE, "webkit_navigation_action_is_user_gesture")
	registerOptional(&l.webkitNavigationActionGetFrameName, l.handleWPE, "webkit_navigation_action_get_frame_name")
	req(&l.webkitURIRequestGetURI, l.handleWPE, "webkit_uri_request_get_uri")
	req(&l.jscValueToString, l.handleWPE, "jsc_value_to_string")
	registerOptional(&l.jscValueToJSON, l.handleWPE, "jsc_value_to_json")
	req(&l.jscValueIsString, l.handleWPE, "jsc_value_is_string")
	req(&l.jscValueIsNull, l.handleWPE, "jsc_value_is_null")
	req(&l.jscValueIsUndefined, l.handleWPE, "jsc_value_is_undefined")

	if firstErr != nil {
		return firstErr
	}

	// WPEPlatform API (present in WPE WebKit >= 2.50)
	if registerOptional(&l.wpeDisplayHeadlessNew, l.handleWPE, "wpe_display_headless_new") &&
		registerOptional(&l.webkitWebViewGetWPEView, l.handleWPE, "webkit_web_view_get_wpe_view") {
		req(&l.wpeDisplayConnect, l.handleWPE, "wpe_display_connect")
		req(&l.wpeDisplaySetPrimary, l.handleWPE, "wpe_display_set_primary")
		req(&l.wpeDisplayGetEGLDisplay, l.handleWPE, "wpe_display_get_egl_display")
		req(&l.wpeDisplayGetDRMDevice, l.handleWPE, "wpe_display_get_drm_device")
		req(&l.wpeViewHeadlessGetType, l.handleWPE, "wpe_view_headless_get_type")
		req(&l.wpeViewGetToplevel, l.handleWPE, "wpe_view_get_toplevel")
		req(&l.wpeViewGetWidth, l.handleWPE, "wpe_view_get_width")
		req(&l.wpeViewGetHeight, l.handleWPE, "wpe_view_get_height")
		req(&l.wpeViewResized, l.handleWPE, "wpe_view_resized")
		req(&l.wpeViewSetVisible, l.handleWPE, "wpe_view_set_visible")
		req(&l.wpeViewMap, l.handleWPE, "wpe_view_map")
		req(&l.wpeViewUnmap, l.handleWPE, "wpe_view_unmap")
		req(&l.wpeViewClosed, l.handleWPE, "wpe_view_closed")
		req(&l.wpeViewFocusIn, l.handleWPE, "wpe_view_focus_in")
		req(&l.wpeViewFocusOut, l.handleWPE, "wpe_view_focus_out")
		req(&l.wpeViewBufferRendered, l.handleWPE, "wpe_view_buffer_rendered")
		req(&l.wpeViewBufferReleased, l.handleWPE, "wpe_view_buffer_released")
		req(&l.wpeViewEvent, l.handleWPE, "wpe_view_event")
		req(&l.wpeToplevelResize, l.handleWPE, "wpe_toplevel_resize")
		req(&l.wpeToplevelScaleChanged, l.handleWPE, "wpe_toplevel_scale_changed")
		req(&l.wpeBufferGetWidth, l.handleWPE, "wpe_buffer_get_width")
		req(&l.wpeBufferGetHeight, l.handleWPE, "wpe_buffer_get_height")
		req(&l.wpeBufferImportToPixels, l.handleWPE, "wpe_buffer_import_to_pixels")
		req(&l.wpeBufferImportToEGLImage, l.handleWPE, "wpe_buffer_import_to_egl_image")
		req(&l.wpeBufferDMABufGetType, l.handleWPE, "wpe_buffer_dma_buf_get_type")
		req(&l.wpeBufferDMABufGetFormat, l.handleWPE, "wpe_buffer_dma_buf_get_format")
		req(&l.wpeBufferDMABufGetNPlanes, l.handleWPE, "wpe_buffer_dma_buf_get_n_planes")
		req(&l.wpeBufferDMABufGetFD, l.handleWPE, "wpe_buffer_dma_buf_get_fd")
		req(&l.wpeBufferDMABufGetOffset, l.handleWPE, "wpe_buffer_dma_buf_get_offset")
		req(&l.wpeBufferDMABufGetStride, l.handleWPE, "wpe_buffer_dma_buf_get_stride")
		req(&l.wpeBufferDMABufGetMod, l.handleWPE, "wpe_buffer_dma_buf_get_modifier")
		req(&l.wpeBufferSHMGetType, l.handleWPE, "wpe_buffer_shm_get_type")
		req(&l.wpeBufferSHMGetData, l.handleWPE, "wpe_buffer_shm_get_data")
		req(&l.wpeBufferSHMGetStride, l.handleWPE, "wpe_buffer_shm_get_stride")
		req(&l.wpeEventUnref, l.handleWPE, "wpe_event_unref")
		req(&l.wpeEventPointerMoveNew, l.handleWPE, "wpe_event_pointer_move_new")
		req(&l.wpeEventPointerButtonNew, l.handleWPE, "wpe_event_pointer_button_new")
		req(&l.wpeEventScrollNew, l.handleWPE, "wpe_event_scroll_new")
		req(&l.wpeEventKeyboardNew, l.handleWPE, "wpe_event_keyboard_new")
		if firstErr != nil {
			return firstErr
		}
		l.hasPlatform = true
	}

	// Optional EGL + GLES2 readback functions for GPU->CPU fallback.
	if l.handleEGL != 0 && l.handleGLES != 0 {
		ok := registerOptional(&l.eglGetProcAddress, l.handleEGL, "eglGetProcAddress") &&
			registerOptional(&l.eglBindAPI, l.handleEGL, "eglBindAPI") &&
			registerOptional(&l.eglChooseConfig, l.handleEGL, "eglChooseConfig") &&
			registerOptional(&l.eglCreateContext, l.handleEGL, "eglCreateContext") &&
			registerOptional(&l.eglDestroyContext, l.handleEGL, "eglDestroyContext") &&
			registerOptional(&l.eglMakeCurrent, l.handleEGL, "eglMakeCurrent") &&
			registerOptional(&l.glGenTextures, l.handleGLES, "glGenTextures") &&
			registerOptional(&l.glDeleteTextures, l.handleGLES, "glDeleteTextures") &&
			registerOptional(&l.glBindTexture, l.handleGLES, "glBindTexture") &&
			registerOptional(&l.glGenFramebuffers, l.handleGLES, "glGenFramebuffers") &&
			registerOptional(&l.glDeleteFramebuffers, l.handleGLES, "glDeleteFramebuffers") &&
			registerOptional(&l.glBindFramebuffer, l.handleGLES, "glBindFramebuffer") &&
			registerOptional(&l.glFramebufferTexture2D, l.handleGLES, "glFramebufferTexture2D") &&
			registerOptional(&l.glCheckFramebufferStatus, l.handleGLES, "glCheckFramebufferStatus") &&
			registerOptional(&l.glReadPixels, l.handleGLES, "glReadPixels")
		if ok {
			symName := cStringBytes("glEGLImageTargetTexture2DOES")
			if fn := l.eglGetProcAddress(&symName[0]); fn != 0 {
				purego.RegisterFunc(&l.glEGLImageTargetTexture2DOE, fn)
				l.hasEGLRead = true
			}
		}
	}

	return firstErr
}

// cStringBytes allocates a NUL-terminated byte slice for passing to C APIs.
func cStringBytes(s string) []byte {
	b := make([]byte, len(s)+1)
	copy(b, s)
	return b
}

// goStringFromC copies a NUL-terminated C string at ptr into a Go string.
func goStringFromC(ptr *byte) string {
	if ptr == nil {
		return ""
	}
	const maxLen = 1 << 24
	p := unsafe.Pointer(ptr)
	n := 0
	for n < maxLen {
		if *(*byte)(unsafe.Add(p, n)) == 0 {
			break
		}
		n++
	}
	if n == 0 {
		return ""
	}
	return string(unsafe.Slice(ptr, n))
}

// consumeGError extracts a Go error from a GLib GError** out-parameter and frees it.
func (l *wpeLib) consumeGError(ge *gError) error {
	if ge == nil {
		return nil
	}
	msg := goStringFromC(ge.message)
	code := ge.code
	l.gErrorFree(ge)
	if msg == "" {
		return fmt.Errorf("glib error code %d", code)
	}
	return errors.New(msg)
}
