//go:build linux && !android && (amd64 || arm64)

//go:generate go run ekesti.dev/c0/cmd/c0 -prefix c0_linux -targets linux/amd64,linux/arm64

package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"structs"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"

	"ekesti.dev/etch-webview/protocol"
)

// gValue matches GLib's 64-bit GValue struct layout (24 bytes on LP64 Linux).
type gValue struct {
	_     structs.HostLayout
	gType uintptr
	data  [2]uint64
}

// gError matches GLib's 64-bit GError struct layout (16 bytes on LP64 Linux).
type gError struct {
	_       structs.HostLayout
	domain  uint32
	code    int32
	message *byte
}

// gTypeQuery matches GLib's 64-bit GTypeQuery struct layout (24 bytes on LP64 Linux).
type gTypeQuery struct {
	_            structs.HostLayout
	gType        uintptr
	typeName     *byte
	classSize    uint32
	instanceSize uint32
}

// webkitColor matches WPE WebKit's WebKitColor struct layout (4 float64s).
type webkitColor struct {
	_     structs.HostLayout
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

	// Verified LP64 struct offsets in WebKitInputMethodContextClass (sizeof(GObjectClass)==136).
	webkitIMClassOffsetGetPreedit uintptr = 184
	webkitIMClassOffsetReset      uintptr = 232

	// DRM fourcc values and invalid modifier sentinel for DMA-BUF export.
	drmFormatARGB8888   uint32 = 0x34325241 // 'AR24' -> little-endian BGRA8
	drmFormatXRGB8888   uint32 = 0x34325258 // 'XR24' -> little-endian BGRX8
	drmFormatABGR8888   uint32 = 0x34324241 // 'AB24' -> little-endian RGBA8
	drmFormatXBGR8888   uint32 = 0x34324258 // 'XB24' -> little-endian RGBX8
	drmFormatModInvalid uint64 = 0x00ffffffffffffff
)

// Resolved C symbol addresses populated once via purego.Dlsym inside wpeOnce.Do.
var (
	// GLib
	symGMainContextDefault    uintptr
	symGMainContextAcquire    uintptr
	symGMainContextRelease    uintptr
	symGMainContextInvokeFull uintptr
	symGMainLoopNew           uintptr
	symGMainLoopRun           uintptr
	symGMainLoopUnref         uintptr
	symGBytesGetData          uintptr
	symGBytesUnref            uintptr
	symGErrorFree             uintptr
	symGErrorNewLiteral       uintptr
	symGQuarkFromString       uintptr
	symGMalloc                uintptr
	symGFree                  uintptr
	symGStrdup                uintptr
	symGListAppend            uintptr

	// GObject
	symGObjectNewWithProperties  uintptr
	symGObjectRef                uintptr
	symGObjectUnref              uintptr
	symGValueInit                uintptr
	symGValueSetObject           uintptr
	symGValueSetEnum             uintptr
	symGValueSetString           uintptr
	symGValueUnset               uintptr
	symGSignalConnectData        uintptr
	symGSignalHandlerDisconnect  uintptr
	symGSignalLookup             uintptr
	symGSignalEmitv              uintptr
	symGTypeCheckInstanceIsA     uintptr
	symGTypeClassRef             uintptr
	symGTypeQuery                uintptr
	symGTypeRegisterStaticSimple uintptr

	// GIO
	symGCancellableNew               uintptr
	symGCancellableCancel            uintptr
	symGMemoryInputStreamNewFromData uintptr
	symGInputStreamReadAll           uintptr

	// libsoup-3.0 (optional)
	symSoupMessageHeadersNew     uintptr
	symSoupMessageHeadersAppend  uintptr
	symSoupMessageHeadersForeach uintptr

	// WPEPlatform (WPE >= 2.50)
	symWPEDisplayHeadlessNew     uintptr
	symWPEDisplayConnect         uintptr
	symWPEDisplaySetPrimary      uintptr
	symWPEDisplayGetEGLDisplay   uintptr
	symWPEViewHeadlessGetType    uintptr
	symWPEViewGetToplevel        uintptr
	symWPEViewResized            uintptr
	symWPEViewSetVisible         uintptr
	symWPEViewMap                uintptr
	symWPEViewUnmap              uintptr
	symWPEViewClosed             uintptr
	symWPEViewFocusIn            uintptr
	symWPEViewFocusOut           uintptr
	symWPEViewBufferRendered     uintptr
	symWPEViewBufferReleased     uintptr
	symWPEViewEvent              uintptr
	symWPEToplevelResize         uintptr
	symWPEToplevelScaleChanged   uintptr
	symWPEBufferGetWidth         uintptr
	symWPEBufferGetHeight        uintptr
	symWPEBufferImportToPixels   uintptr
	symWPEBufferImportToEGLImage uintptr
	symWPEBufferDMABufGetType    uintptr
	symWPEBufferDMABufGetFormat  uintptr
	symWPEBufferDMABufGetNPlanes uintptr
	symWPEBufferDMABufGetFD      uintptr
	symWPEBufferDMABufGetOffset  uintptr
	symWPEBufferDMABufGetStride  uintptr
	symWPEBufferDMABufGetMod     uintptr
	symWPEBufferSHMGetType       uintptr
	symWPEBufferSHMGetData       uintptr
	symWPEBufferSHMGetStride     uintptr
	symWPEEventUnref             uintptr
	symWPEEventPointerMoveNew    uintptr
	symWPEEventPointerButtonNew  uintptr
	symWPEEventScrollNew         uintptr
	symWPEEventKeyboardNew       uintptr

	// WebKit & JSC (libWPEWebKit-2.0)
	symWebKitGetMajorVersion                      uintptr
	symWebKitGetMinorVersion                      uintptr
	symWebKitGetMicroVersion                      uintptr
	symWebKitWebViewGetType                       uintptr
	symWebKitWebViewGetWPEView                    uintptr
	symWebKitWebViewLoadURI                       uintptr
	symWebKitWebViewLoadHTML                      uintptr
	symWebKitWebViewReload                        uintptr
	symWebKitWebViewReloadBypassCache             uintptr
	symWebKitWebViewStopLoading                   uintptr
	symWebKitWebViewGoBack                        uintptr
	symWebKitWebViewGoForward                     uintptr
	symWebKitWebViewCanGoBack                     uintptr
	symWebKitWebViewCanGoForward                  uintptr
	symWebKitWebViewGetURI                        uintptr
	symWebKitWebViewGetTitle                      uintptr
	symWebKitWebViewIsLoading                     uintptr
	symWebKitWebViewSetBackgroundColor            uintptr
	symWebKitWebViewSetZoomLevel                  uintptr
	symWebKitWebViewSetIsMuted                    uintptr
	symWebKitWebViewToggleInspector               uintptr
	symWebKitWebViewExecEditingCmdWithArg         uintptr
	symWebKitWebViewTerminateWebProcess           uintptr
	symWebKitWebViewSetInputMethodContext         uintptr
	symWebKitInputMethodContextGetType            uintptr
	symWebKitInputMethodUnderlineNew              uintptr
	symWebKitInputMethodUnderlineSetColor         uintptr
	symWebKitWebViewEvaluateJS                    uintptr
	symWebKitWebViewCallAsyncJSFunc               uintptr
	symWebKitWebViewCallAsyncJSFuncFinish         uintptr
	symWebKitWebViewGetSnapshot                   uintptr
	symWebKitWebViewGetSnapshotFinish             uintptr
	symWebKitImageGetWidth                        uintptr
	symWebKitImageGetHeight                       uintptr
	symWebKitImageGetStride                       uintptr
	symWebKitImageAsBytes                         uintptr
	symWebKitWebContextNew                        uintptr
	symWebKitWebContextAddPathToSandbox           uintptr
	symWebKitWebContextGetSecurityManager         uintptr
	symWebKitWebContextRegisterURIScheme          uintptr
	symWebKitSecurityManagerRegisterSecure        uintptr
	symWebKitSecurityManagerRegisterCORS          uintptr
	symWebKitNetworkSessionGetDefault             uintptr
	symWebKitNetworkSessionNew                    uintptr
	symWebKitNetworkSessionNewEphemeral           uintptr
	symWebKitNetworkSessionGetWebsiteDataManager  uintptr
	symWebKitWebsiteDataManagerClear              uintptr
	symWebKitWebsiteDataManagerClearFinish        uintptr
	symWebKitUserContentManagerNew                uintptr
	symWebKitUserContentManagerRegisterMsgHandler uintptr
	symWebKitUserContentManagerUnregisterMsg      uintptr
	symWebKitUserContentManagerAddScript          uintptr
	symWebKitUserContentManagerRemoveAllScripts   uintptr
	symWebKitUserScriptNew                        uintptr
	symWebKitUserScriptUnref                      uintptr
	symWebKitSettingsNew                          uintptr
	symWebKitSettingsSetEnableDeveloperExtras     uintptr
	symWebKitSettingsSetUserAgent                 uintptr
	symWebKitSettingsSetMediaPlaybackRequiresGest uintptr
	symWebKitSettingsSetJSCanOpenWindowsAuto      uintptr
	symWebKitWebsitePoliciesGetType               uintptr
	symWebKitAutoplayPolicyGetType                uintptr
	symWebKitURISchemeRequestGetURI               uintptr
	symWebKitURISchemeRequestGetHTTPMethod        uintptr
	symWebKitURISchemeRequestGetHTTPHeaders       uintptr
	symWebKitURISchemeRequestGetHTTPBody          uintptr
	symWebKitURISchemeRequestFinishWithResponse   uintptr
	symWebKitURISchemeRequestFinishError          uintptr
	symWebKitURISchemeResponseNew                 uintptr
	symWebKitURISchemeResponseSetStatus           uintptr
	symWebKitURISchemeResponseSetContentType      uintptr
	symWebKitURISchemeResponseSetHTTPHeaders      uintptr
	symWebKitPolicyDecisionUse                    uintptr
	symWebKitPolicyDecisionIgnore                 uintptr
	symWebKitNavigationPolicyDecisionGetNavAction uintptr
	symWebKitNavigationActionGetRequest           uintptr
	symWebKitNavigationActionIsUserGesture        uintptr
	symWebKitNavigationActionGetFrameName         uintptr
	symWebKitURIRequestGetURI                     uintptr
	symJSCValueToString                           uintptr
	symJSCValueToJSON                             uintptr
	symJSCValueIsString                           uintptr

	// Optional EGL + GLES2 readback path (for DMA-BUF -> CPU fallback on drivers
	// where gbm_bo_map fails, such as NVIDIA tiled buffers).
	symEGLGetProcAddress           uintptr
	symEGLBindAPI                  uintptr
	symEGLChooseConfig             uintptr
	symEGLCreateContext            uintptr
	symEGLMakeCurrent              uintptr
	symGLGenTextures               uintptr
	symGLBindTexture               uintptr
	symGLGenFramebuffers           uintptr
	symGLBindFramebuffer           uintptr
	symGLFramebufferTexture2D      uintptr
	symGLCheckFramebufferStatus    uintptr
	symGLReadPixels                uintptr
	symGLEGLImageTargetTexture2DOE uintptr
)

// Guaranteed-leaf C functions that cannot synchronously invoke Go callbacks.
//
//c0:c noreenter targets=linux/amd64,linux/arm64
var (
	// GLib leaf calls

	//c0:fn symGMainContextDefault
	gMainContextDefault func() uintptr
	//c0:fn symGMainContextAcquire
	gMainContextAcquire func(ctx uintptr) int32
	//c0:fn symGMainContextRelease
	gMainContextRelease func(ctx uintptr)
	//c0:fn symGMainLoopNew
	gMainLoopNew func(ctx uintptr, isRunning int32) uintptr
	//c0:fn symGBytesGetData
	gBytesGetData func(bytes uintptr, size *uintptr) *byte
	//c0:fn symGErrorFree
	gErrorFree func(err *gError)
	//c0:fn symGErrorNewLiteral
	gErrorNewLiteral func(domain uint32, code int32, msg *byte) *gError
	//c0:fn symGQuarkFromString
	gQuarkFromString func(s *byte) uint32
	//c0:fn symGMalloc
	gMalloc func(n uintptr) *byte
	//c0:fn symGFree
	gFree func(ptr unsafe.Pointer)
	//c0:fn symGStrdup
	gStrdup func(s *byte) *byte
	//c0:fn symGListAppend
	gListAppend func(list, data uintptr) uintptr

	// GObject leaf calls

	//c0:fn symGObjectRef
	gObjectRef func(obj uintptr) uintptr
	//c0:fn symGValueInit
	gValueInit func(v *gValue, gtype uintptr) uintptr
	//c0:fn symGValueSetEnum
	gValueSetEnum func(v *gValue, val int32)
	//c0:fn symGValueSetString
	gValueSetString func(v *gValue, s *byte)
	//c0:fn symGSignalLookup
	gSignalLookup func(name *byte, itype uintptr) uint32
	//c0:fn symGTypeCheckInstanceIsA
	gTypeCheckInstanceIsA func(inst, ifaceType uintptr) int32
	//c0:fn symGTypeQuery
	gTypeQueryFn func(gtype uintptr, query *gTypeQuery)

	// libsoup-3.0 leaf calls

	//c0:fn symSoupMessageHeadersNew
	soupMessageHeadersNew func(typ int32) uintptr
	//c0:fn symSoupMessageHeadersAppend
	soupMessageHeadersAppend func(hdrs uintptr, name, value *byte)

	// WPEPlatform leaf getters and event constructors

	//c0:fn symWPEViewHeadlessGetType
	wpeViewHeadlessGetType func() uintptr
	//c0:fn symWPEViewGetToplevel
	wpeViewGetToplevel func(view uintptr) uintptr
	//c0:fn symWPEBufferGetWidth
	wpeBufferGetWidth func(buf uintptr) int32
	//c0:fn symWPEBufferGetHeight
	wpeBufferGetHeight func(buf uintptr) int32
	//c0:fn symWPEBufferDMABufGetType
	wpeBufferDMABufGetType func() uintptr
	//c0:fn symWPEBufferDMABufGetFormat
	wpeBufferDMABufGetFormat func(buf uintptr) uint32
	//c0:fn symWPEBufferDMABufGetNPlanes
	wpeBufferDMABufGetNPlanes func(buf uintptr) uint32
	//c0:fn symWPEBufferDMABufGetFD
	wpeBufferDMABufGetFD func(buf uintptr, plane uint32) int32
	//c0:fn symWPEBufferDMABufGetOffset
	wpeBufferDMABufGetOffset func(buf uintptr, plane uint32) uint32
	//c0:fn symWPEBufferDMABufGetStride
	wpeBufferDMABufGetStride func(buf uintptr, plane uint32) uint32
	//c0:fn symWPEBufferDMABufGetMod
	wpeBufferDMABufGetMod func(buf uintptr) uint64
	//c0:fn symWPEBufferSHMGetType
	wpeBufferSHMGetType func() uintptr
	//c0:fn symWPEBufferSHMGetData
	wpeBufferSHMGetData func(buf uintptr) uintptr
	//c0:fn symWPEBufferSHMGetStride
	wpeBufferSHMGetStride func(buf uintptr) uint32
	//c0:fn symWPEEventPointerMoveNew
	wpeEventPointerMoveNew func(typ uint32, view uintptr, src, ts, mods uint32, x, y, dx, dy float64) uintptr
	//c0:fn symWPEEventPointerButtonNew
	wpeEventPointerButtonNew func(typ uint32, view uintptr, src, ts, mods, button uint32, x, y float64, pressCount uint32) uintptr
	//c0:fn symWPEEventScrollNew
	wpeEventScrollNew func(view uintptr, src, ts, mods uint32, dx, dy float64, precise, isStop int32, x, y float64) uintptr
	//c0:fn symWPEEventKeyboardNew
	wpeEventKeyboardNew func(typ uint32, view uintptr, src, ts, mods, keycode, keyval uint32) uintptr

	// WebKit & JSC leaf getters and GType queries

	//c0:fn symWebKitGetMajorVersion
	webkitGetMajorVersion func() uint32
	//c0:fn symWebKitGetMinorVersion
	webkitGetMinorVersion func() uint32
	//c0:fn symWebKitGetMicroVersion
	webkitGetMicroVersion func() uint32
	//c0:fn symWebKitWebViewGetType
	webkitWebViewGetType func() uintptr
	//c0:fn symWebKitInputMethodContextGetType
	webkitInputMethodContextGetType func() uintptr
	//c0:fn symWebKitInputMethodUnderlineNew
	webkitInputMethodUnderlineNew func(startOffset, endOffset uint32) uintptr
	//c0:fn symWebKitInputMethodUnderlineSetColor
	webkitInputMethodUnderlineSetColor func(underline uintptr, color *webkitColor)
	//c0:fn symWebKitWebViewGetWPEView
	webkitWebViewGetWPEView func(wv uintptr) uintptr
	//c0:fn symWebKitWebViewCanGoBack
	webkitWebViewCanGoBack func(wv uintptr) int32
	//c0:fn symWebKitWebViewCanGoForward
	webkitWebViewCanGoForward func(wv uintptr) int32
	//c0:fn symWebKitWebViewGetURI
	webkitWebViewGetURI func(wv uintptr) *byte
	//c0:fn symWebKitWebViewGetTitle
	webkitWebViewGetTitle func(wv uintptr) *byte
	//c0:fn symWebKitWebViewIsLoading
	webkitWebViewIsLoading func(wv uintptr) int32
	//c0:fn symWebKitImageGetWidth
	webkitImageGetWidth func(img uintptr) int32
	//c0:fn symWebKitImageGetHeight
	webkitImageGetHeight func(img uintptr) int32
	//c0:fn symWebKitImageGetStride
	webkitImageGetStride func(img uintptr) uint32
	//c0:fn symWebKitImageAsBytes
	webkitImageAsBytes func(img uintptr) uintptr
	//c0:fn symWebKitWebContextGetSecurityManager
	webkitWebContextGetSecurityManager func(ctx uintptr) uintptr
	//c0:fn symWebKitNetworkSessionGetWebsiteDataManager
	webkitNetworkSessionGetWebsiteDataManager func(sess uintptr) uintptr
	//c0:fn symWebKitWebsitePoliciesGetType
	webkitWebsitePoliciesGetType func() uintptr
	//c0:fn symWebKitAutoplayPolicyGetType
	webkitAutoplayPolicyGetType func() uintptr
	//c0:fn symWebKitURISchemeRequestGetURI
	webkitURISchemeRequestGetURI func(req uintptr) *byte
	//c0:fn symWebKitURISchemeRequestGetHTTPMethod
	webkitURISchemeRequestGetHTTPMethod func(req uintptr) *byte
	//c0:fn symWebKitURISchemeRequestGetHTTPHeaders
	webkitURISchemeRequestGetHTTPHeaders func(req uintptr) uintptr
	//c0:fn symWebKitURISchemeRequestGetHTTPBody
	webkitURISchemeRequestGetHTTPBody func(req uintptr) uintptr
	//c0:fn symWebKitNavigationPolicyDecisionGetNavAction
	webkitNavigationPolicyDecisionGetNavAction func(dec uintptr) uintptr
	//c0:fn symWebKitNavigationActionGetRequest
	webkitNavigationActionGetRequest func(act uintptr) uintptr
	//c0:fn symWebKitNavigationActionIsUserGesture
	webkitNavigationActionIsUserGesture func(act uintptr) int32
	//c0:fn symWebKitNavigationActionGetFrameName
	webkitNavigationActionGetFrameName func(act uintptr) *byte
	//c0:fn symWebKitURIRequestGetURI
	webkitURIRequestGetURI func(req uintptr) *byte
	//c0:fn symJSCValueIsString
	jscValueIsString func(val uintptr) int32

	// EGL & GLESv2 leaf calls

	//c0:fn symEGLGetProcAddress
	eglGetProcAddress func(name *byte) uintptr
	//c0:fn symEGLBindAPI
	eglBindAPI func(api uint32) uint32
	//c0:fn symEGLChooseConfig
	eglChooseConfig func(dpy uintptr, attribList *int32, configs *uintptr, configSize int32, numConfig *int32) uint32
	//c0:fn symEGLCreateContext
	eglCreateContext func(dpy, config, shareCtx uintptr, attribList *int32) uintptr
	//c0:fn symEGLMakeCurrent
	eglMakeCurrent func(dpy, draw, read, ctx uintptr) uint32
	//c0:fn symGLGenTextures
	glGenTextures func(n int32, tex *uint32)
	//c0:fn symGLBindTexture
	glBindTexture func(target, tex uint32)
	//c0:fn symGLGenFramebuffers
	glGenFramebuffers func(n int32, fbo *uint32)
	//c0:fn symGLBindFramebuffer
	glBindFramebuffer func(target, fbo uint32)
	//c0:fn symGLFramebufferTexture2D
	glFramebufferTexture2D func(target, attachment, texTarget, tex uint32, level int32)
	//c0:fn symGLCheckFramebufferStatus
	glCheckFramebufferStatus func(target uint32) uint32
	//c0:fn symGLReadPixels
	glReadPixels func(x, y, w, h int32, format, typ uint32, data *byte)
	//c0:fn symGLEGLImageTargetTexture2DOE
	glEGLImageTargetTexture2DOE func(target uint32, image uintptr)
)

// Re-entrant C calls that may synchronously invoke Go callbacks (GLib main
// loop / source dispatch, GObject construction/dispose/signals, soup foreach,
// WPE view/toplevel/event dispatch, WebKit mutators and async entrypoints).
//
//c0:c reenter targets=linux/amd64,linux/arm64
var (
	// GLib reentrant calls

	//c0:fn symGMainContextInvokeFull
	gMainContextInvokeFull func(ctx uintptr, priority int32, fn, data, notify uintptr)
	//c0:fn symGMainLoopRun
	gMainLoopRun func(loop uintptr)
	//c0:fn symGMainLoopUnref
	gMainLoopUnref func(loop uintptr)
	//c0:fn symGBytesUnref
	gBytesUnref func(bytes uintptr)

	// GObject reentrant calls

	//c0:fn symGObjectNewWithProperties
	gObjectNewWithProperties func(objectType uintptr, nProps uint32, names **byte, values *gValue) uintptr
	//c0:fn symGObjectUnref
	gObjectUnref func(obj uintptr)
	//c0:fn symGValueSetObject
	gValueSetObject func(v *gValue, obj uintptr)
	//c0:fn symGValueUnset
	gValueUnset func(v *gValue)
	//c0:fn symGSignalConnectData
	gSignalConnectData func(inst uintptr, sig *byte, handler, data, destroy uintptr, flags int32) uintptr
	//c0:fn symGSignalHandlerDisconnect
	gSignalHandlerDisconnect func(inst, handlerID uintptr)
	//c0:fn symGSignalEmitv
	gSignalEmitv func(instanceAndParams *gValue, signalID, detail uint32, returnValue *gValue)
	//c0:fn symGTypeClassRef
	gTypeClassRef func(gtype uintptr) unsafe.Pointer
	//c0:fn symGTypeRegisterStaticSimple
	gTypeRegisterStaticSimple func(parentType uintptr, typeName *byte, classSize uint32, classInit uintptr, instSize uint32, instInit uintptr, flags int32) uintptr

	// GIO reentrant calls

	//c0:fn symGCancellableNew
	gCancellableNew func() uintptr
	//c0:fn symGCancellableCancel
	gCancellableCancel func(c uintptr)
	//c0:fn symGMemoryInputStreamNewFromData
	gMemoryInputStreamNewFromData func(data *byte, length int64, destroy uintptr) uintptr
	//c0:fn symGInputStreamReadAll
	gInputStreamReadAll func(stream uintptr, buf *byte, count uintptr, bytesRead *uintptr, cancellable uintptr, errOut **gError) int32

	// libsoup-3.0 reentrant calls

	//c0:fn symSoupMessageHeadersForeach
	soupMessageHeadersForeach func(hdrs, fn, userData uintptr)

	// WPEPlatform reentrant calls

	//c0:fn symWPEDisplayHeadlessNew
	wpeDisplayHeadlessNew func() uintptr
	//c0:fn symWPEDisplayConnect
	wpeDisplayConnect func(disp uintptr, errOut **gError) int32
	//c0:fn symWPEDisplaySetPrimary
	wpeDisplaySetPrimary func(disp uintptr)
	//c0:fn symWPEDisplayGetEGLDisplay
	wpeDisplayGetEGLDisplay func(disp uintptr, errOut **gError) uintptr
	//c0:fn symWPEViewResized
	wpeViewResized func(view uintptr, w, h int32)
	//c0:fn symWPEViewSetVisible
	wpeViewSetVisible func(view uintptr, visible int32)
	//c0:fn symWPEViewMap
	wpeViewMap func(view uintptr)
	//c0:fn symWPEViewUnmap
	wpeViewUnmap func(view uintptr)
	//c0:fn symWPEViewClosed
	wpeViewClosed func(view uintptr)
	//c0:fn symWPEViewFocusIn
	wpeViewFocusIn func(view uintptr)
	//c0:fn symWPEViewFocusOut
	wpeViewFocusOut func(view uintptr)
	//c0:fn symWPEViewBufferRendered
	wpeViewBufferRendered func(view, buf uintptr)
	//c0:fn symWPEViewBufferReleased
	wpeViewBufferReleased func(view, buf uintptr)
	//c0:fn symWPEViewEvent
	wpeViewEvent func(view, ev uintptr)
	//c0:fn symWPEToplevelResize
	wpeToplevelResize func(tl uintptr, w, h int32) int32
	//c0:fn symWPEToplevelScaleChanged
	wpeToplevelScaleChanged func(tl uintptr, scale float64)
	//c0:fn symWPEBufferImportToPixels
	wpeBufferImportToPixels func(buf uintptr, errOut **gError) uintptr
	//c0:fn symWPEBufferImportToEGLImage
	wpeBufferImportToEGLImage func(buf uintptr, errOut **gError) uintptr
	//c0:fn symWPEEventUnref
	wpeEventUnref func(ev uintptr)

	// WebKit & JSC reentrant calls

	//c0:fn symWebKitWebViewLoadURI
	webkitWebViewLoadURI func(wv uintptr, uri *byte)
	//c0:fn symWebKitWebViewLoadHTML
	webkitWebViewLoadHTML func(wv uintptr, content, baseURI *byte)
	//c0:fn symWebKitWebViewReload
	webkitWebViewReload func(wv uintptr)
	//c0:fn symWebKitWebViewReloadBypassCache
	webkitWebViewReloadBypassCache func(wv uintptr)
	//c0:fn symWebKitWebViewStopLoading
	webkitWebViewStopLoading func(wv uintptr)
	//c0:fn symWebKitWebViewGoBack
	webkitWebViewGoBack func(wv uintptr)
	//c0:fn symWebKitWebViewGoForward
	webkitWebViewGoForward func(wv uintptr)
	//c0:fn symWebKitWebViewSetBackgroundColor
	webkitWebViewSetBackgroundColor func(wv uintptr, color *webkitColor)
	//c0:fn symWebKitWebViewSetZoomLevel
	webkitWebViewSetZoomLevel func(wv uintptr, zoom float64)
	//c0:fn symWebKitWebViewSetIsMuted
	webkitWebViewSetIsMuted func(wv uintptr, muted int32)
	//c0:fn symWebKitWebViewToggleInspector
	webkitWebViewToggleInspector func(wv uintptr)
	//c0:fn symWebKitWebViewExecEditingCmdWithArg
	webkitWebViewExecEditingCmdWithArg func(wv uintptr, cmd, arg *byte)
	//c0:fn symWebKitWebViewTerminateWebProcess
	webkitWebViewTerminateWebProcess func(wv uintptr)
	//c0:fn symWebKitWebViewSetInputMethodContext
	webkitWebViewSetInputMethodContext func(wv, imCtx uintptr)
	//c0:fn symWebKitWebViewEvaluateJS
	webkitWebViewEvaluateJS func(wv uintptr, script *byte, length int64, worldName, sourceURI *byte, cancellable, cb, userData uintptr)
	//c0:fn symWebKitWebViewCallAsyncJSFunc
	webkitWebViewCallAsyncJSFunc func(wv uintptr, body *byte, length int64, args uintptr, worldName, sourceURI *byte, cancellable, cb, userData uintptr)
	//c0:fn symWebKitWebViewCallAsyncJSFuncFinish
	webkitWebViewCallAsyncJSFuncFinish func(wv, res uintptr, errOut **gError) uintptr
	//c0:fn symWebKitWebViewGetSnapshot
	webkitWebViewGetSnapshot func(wv uintptr, region int32, opts uint32, cancellable, cb, userData uintptr)
	//c0:fn symWebKitWebViewGetSnapshotFinish
	webkitWebViewGetSnapshotFinish func(wv, res uintptr, errOut **gError) uintptr
	//c0:fn symWebKitWebContextNew
	webkitWebContextNew func() uintptr
	//c0:fn symWebKitWebContextAddPathToSandbox
	webkitWebContextAddPathToSandbox func(ctx uintptr, path *byte, readOnly int32)
	//c0:fn symWebKitWebContextRegisterURIScheme
	webkitWebContextRegisterURIScheme func(ctx uintptr, scheme *byte, cb, userData, destroy uintptr)
	//c0:fn symWebKitSecurityManagerRegisterSecure
	webkitSecurityManagerRegisterSecure func(mgr uintptr, scheme *byte)
	//c0:fn symWebKitSecurityManagerRegisterCORS
	webkitSecurityManagerRegisterCORS func(mgr uintptr, scheme *byte)
	//c0:fn symWebKitNetworkSessionGetDefault
	webkitNetworkSessionGetDefault func() uintptr
	//c0:fn symWebKitNetworkSessionNew
	webkitNetworkSessionNew func(dataDir, cacheDir *byte) uintptr
	//c0:fn symWebKitNetworkSessionNewEphemeral
	webkitNetworkSessionNewEphemeral func() uintptr
	//c0:fn symWebKitWebsiteDataManagerClear
	webkitWebsiteDataManagerClear func(dm uintptr, types uint32, timespan int64, cancellable, cb, userData uintptr)
	//c0:fn symWebKitWebsiteDataManagerClearFinish
	webkitWebsiteDataManagerClearFinish func(dm, res uintptr, errOut **gError) int32
	//c0:fn symWebKitUserContentManagerNew
	webkitUserContentManagerNew func() uintptr
	//c0:fn symWebKitUserContentManagerRegisterMsgHandler
	webkitUserContentManagerRegisterMsgHandler func(ucm uintptr, name, worldName *byte) int32
	//c0:fn symWebKitUserContentManagerUnregisterMsg
	webkitUserContentManagerUnregisterMsg func(ucm uintptr, name, worldName *byte)
	//c0:fn symWebKitUserContentManagerAddScript
	webkitUserContentManagerAddScript func(ucm, script uintptr)
	//c0:fn symWebKitUserContentManagerRemoveAllScripts
	webkitUserContentManagerRemoveAllScripts func(ucm uintptr)
	//c0:fn symWebKitUserScriptNew
	webkitUserScriptNew func(src *byte, injectedFrames, injectionTime int32, allowList, blockList uintptr) uintptr
	//c0:fn symWebKitUserScriptUnref
	webkitUserScriptUnref func(script uintptr)
	//c0:fn symWebKitSettingsNew
	webkitSettingsNew func() uintptr
	//c0:fn symWebKitSettingsSetEnableDeveloperExtras
	webkitSettingsSetEnableDeveloperExtras func(s uintptr, enabled int32)
	//c0:fn symWebKitSettingsSetUserAgent
	webkitSettingsSetUserAgent func(s uintptr, ua *byte)
	//c0:fn symWebKitSettingsSetMediaPlaybackRequiresGest
	webkitSettingsSetMediaPlaybackRequiresGest func(s uintptr, required int32)
	//c0:fn symWebKitSettingsSetJSCanOpenWindowsAuto
	webkitSettingsSetJSCanOpenWindowsAuto func(s uintptr, enabled int32)
	//c0:fn symWebKitURISchemeRequestFinishWithResponse
	webkitURISchemeRequestFinishWithResponse func(req, resp uintptr)
	//c0:fn symWebKitURISchemeRequestFinishError
	webkitURISchemeRequestFinishError func(req uintptr, err *gError)
	//c0:fn symWebKitURISchemeResponseNew
	webkitURISchemeResponseNew func(stream uintptr, length int64) uintptr
	//c0:fn symWebKitURISchemeResponseSetStatus
	webkitURISchemeResponseSetStatus func(resp uintptr, code uint32, reason *byte)
	//c0:fn symWebKitURISchemeResponseSetContentType
	webkitURISchemeResponseSetContentType func(resp uintptr, ct *byte)
	//c0:fn symWebKitURISchemeResponseSetHTTPHeaders
	webkitURISchemeResponseSetHTTPHeaders func(resp, hdrs uintptr)
	//c0:fn symWebKitPolicyDecisionUse
	webkitPolicyDecisionUse func(dec uintptr)
	//c0:fn symWebKitPolicyDecisionIgnore
	webkitPolicyDecisionIgnore func(dec uintptr)
	//c0:fn symJSCValueToString
	jscValueToString func(val uintptr) *byte
	//c0:fn symJSCValueToJSON
	jscValueToJSON func(val uintptr, indent uint32) *byte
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
	hasIMContext bool
	hasFDO       bool
	hasEGLRead   bool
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
	exePath, _ := os.Executable()
	if exePath != "" {
		if resolved, err := filepath.EvalSymlinks(exePath); err == nil {
			exePath = resolved
		}
	}
	home, _ := os.UserHomeDir()
	return candidateWPEPathsFor(os.Getenv("ETCH_WPE_LIB_DIR"), exePath, home, multiarchDir())
}

// candidateWPEPathsFor builds the ordered WPE WebKit shared library search list:
//  1. ETCH_WPE_LIB_DIR (explicit user/CI override)
//  2. $ORIGIN/wpe, $ORIGIN/wpe/lib, and $ORIGIN/lib/wpe (standalone bundles / AppImages)
//  3. $HOME/.local/wpe/lib and user-prefix root multiarch dir
//  4. Standard dynamic linker search paths (LD_LIBRARY_PATH / ld.so.cache) and system dirs
func candidateWPEPathsFor(envDir, exePath, homeDir, archDir string) []string {
	var out []string
	seen := make(map[string]struct{}, 24)
	add := func(p string) {
		if p == "" {
			return
		}
		if _, dup := seen[p]; dup {
			return
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	addDir := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return
		}
		clean := filepath.Clean(dir)
		add(filepath.Join(clean, "libWPEWebKit-2.0.so.1"))
		add(filepath.Join(clean, "libWPEWebKit-2.0.so"))
	}

	// 1. Explicit override via ETCH_WPE_LIB_DIR.
	if envDir != "" {
		addDir(envDir)
	}

	// 2. Bundle-relative ($ORIGIN/wpe & $ORIGIN/lib/wpe) for zero-config AppImages/bundles.
	if exePath = strings.TrimSpace(exePath); exePath != "" {
		exeDir := filepath.Dir(filepath.Clean(exePath))
		if exeDir != "" && exeDir != "." {
			addDir(filepath.Join(exeDir, "wpe"))
			addDir(filepath.Join(exeDir, "wpe", "lib"))
			addDir(filepath.Join(exeDir, "lib", "wpe"))
		}
	}

	// 3. Per-user prefix (~/.local/wpe/lib).
	if homeDir = strings.TrimSpace(homeDir); homeDir != "" {
		addDir(filepath.Join(homeDir, ".local", "wpe", "lib"))
		if archDir != "" {
			addDir(filepath.Join(homeDir, ".local", "wpe", "root", "usr", "lib", archDir))
		}
	}

	// 4. Standard dynamic linker search paths (LD_LIBRARY_PATH + ld.so.cache) and system dirs.
	add("libWPEWebKit-2.0.so.1")
	add("libWPEWebKit-2.0.so")
	if archDir != "" {
		addDir(filepath.Join("/usr/lib", archDir))
	}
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
				for _, execDir := range []string{
					filepath.Join(libDir, "wpe-webkit-2.0"),
					filepath.Join(l.wpePrefixDir, "libexec", "wpe-webkit-2.0"),
				} {
					if st, stErr := os.Stat(execDir); stErr == nil && st.IsDir() {
						_ = os.Setenv("WEBKIT_EXEC_PATH", execDir)
						break
					}
				}
			}
			if os.Getenv("WEBKIT_INJECTED_BUNDLE_PATH") == "" {
				for _, bundleDir := range []string{
					filepath.Join(libDir, "wpe-webkit-2.0", "injected-bundle"),
					filepath.Join(l.wpePrefixDir, "lib", "wpe-webkit-2.0", "injected-bundle"),
				} {
					if st, stErr := os.Stat(bundleDir); stErr == nil && st.IsDir() {
						_ = os.Setenv("WEBKIT_INJECTED_BUNDLE_PATH", bundleDir)
						break
					}
				}
			}
		}
	}

	// Optional companion libs for Soup headers, FDO probe, and EGL/GLES2 readback.
	if hSoup, _, err := dlopenFirst(companionPaths(wpePath, "libsoup-3.0.so.0", "libsoup-3.0.so"), purego.RTLD_NOW|purego.RTLD_GLOBAL); err == nil {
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

	if err := l.resolveSymbols(); err != nil {
		return nil, fmt.Errorf("%w: resolve WPE symbols: %v", protocol.ErrRuntimeUnavailable, err)
	}

	l.major = webkitGetMajorVersion()
	l.minor = webkitGetMinorVersion()
	l.micro = webkitGetMicroVersion()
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

func resolveRequired(dst *uintptr, handle uintptr, name string) error {
	sym, err := purego.Dlsym(handle, name)
	if err != nil || sym == 0 {
		return fmt.Errorf("missing symbol %s", name)
	}
	*dst = sym
	return nil
}

func resolveOptional(dst *uintptr, handle uintptr, name string) bool {
	if handle == 0 {
		return false
	}
	sym, err := purego.Dlsym(handle, name)
	if err != nil || sym == 0 {
		return false
	}
	*dst = sym
	return true
}

func (l *wpeLib) resolveSymbols() error {
	var firstErr error
	req := func(dst *uintptr, h uintptr, name string) {
		if firstErr != nil {
			return
		}
		if err := resolveRequired(dst, h, name); err != nil {
			firstErr = err
		}
	}

	// GLib
	req(&symGMainContextDefault, l.handleGLib, "g_main_context_default")
	req(&symGMainContextAcquire, l.handleGLib, "g_main_context_acquire")
	req(&symGMainContextRelease, l.handleGLib, "g_main_context_release")
	req(&symGMainContextInvokeFull, l.handleGLib, "g_main_context_invoke_full")
	req(&symGMainLoopNew, l.handleGLib, "g_main_loop_new")
	req(&symGMainLoopRun, l.handleGLib, "g_main_loop_run")
	req(&symGMainLoopUnref, l.handleGLib, "g_main_loop_unref")
	req(&symGBytesGetData, l.handleGLib, "g_bytes_get_data")
	req(&symGBytesUnref, l.handleGLib, "g_bytes_unref")
	req(&symGErrorFree, l.handleGLib, "g_error_free")
	req(&symGErrorNewLiteral, l.handleGLib, "g_error_new_literal")
	req(&symGQuarkFromString, l.handleGLib, "g_quark_from_string")
	req(&symGMalloc, l.handleGLib, "g_malloc")
	req(&symGFree, l.handleGLib, "g_free")
	req(&symGStrdup, l.handleGLib, "g_strdup")
	req(&symGListAppend, l.handleGLib, "g_list_append")

	// GObject
	req(&symGObjectNewWithProperties, l.handleGObj, "g_object_new_with_properties")
	req(&symGObjectRef, l.handleGObj, "g_object_ref")
	req(&symGObjectUnref, l.handleGObj, "g_object_unref")
	req(&symGValueInit, l.handleGObj, "g_value_init")
	req(&symGValueSetObject, l.handleGObj, "g_value_set_object")
	req(&symGValueSetEnum, l.handleGObj, "g_value_set_enum")
	req(&symGValueSetString, l.handleGObj, "g_value_set_string")
	req(&symGValueUnset, l.handleGObj, "g_value_unset")
	req(&symGSignalConnectData, l.handleGObj, "g_signal_connect_data")
	req(&symGSignalHandlerDisconnect, l.handleGObj, "g_signal_handler_disconnect")
	req(&symGSignalLookup, l.handleGObj, "g_signal_lookup")
	req(&symGSignalEmitv, l.handleGObj, "g_signal_emitv")
	req(&symGTypeCheckInstanceIsA, l.handleGObj, "g_type_check_instance_is_a")
	req(&symGTypeClassRef, l.handleGObj, "g_type_class_ref")
	req(&symGTypeQuery, l.handleGObj, "g_type_query")
	req(&symGTypeRegisterStaticSimple, l.handleGObj, "g_type_register_static_simple")

	// GIO
	req(&symGCancellableNew, l.handleGIO, "g_cancellable_new")
	req(&symGCancellableCancel, l.handleGIO, "g_cancellable_cancel")
	req(&symGMemoryInputStreamNewFromData, l.handleGIO, "g_memory_input_stream_new_from_data")
	req(&symGInputStreamReadAll, l.handleGIO, "g_input_stream_read_all")

	// libsoup-3.0 (optional if symbol is in WPE/global namespace)
	soupH := l.handleSoup
	if soupH == 0 {
		soupH = l.handleWPE
	}
	resolveOptional(&symSoupMessageHeadersNew, soupH, "soup_message_headers_new")
	resolveOptional(&symSoupMessageHeadersAppend, soupH, "soup_message_headers_append")
	resolveOptional(&symSoupMessageHeadersForeach, soupH, "soup_message_headers_foreach")

	// WebKit version & core API
	req(&symWebKitGetMajorVersion, l.handleWPE, "webkit_get_major_version")
	req(&symWebKitGetMinorVersion, l.handleWPE, "webkit_get_minor_version")
	req(&symWebKitGetMicroVersion, l.handleWPE, "webkit_get_micro_version")
	req(&symWebKitWebViewGetType, l.handleWPE, "webkit_web_view_get_type")
	req(&symWebKitWebViewLoadURI, l.handleWPE, "webkit_web_view_load_uri")
	req(&symWebKitWebViewLoadHTML, l.handleWPE, "webkit_web_view_load_html")
	req(&symWebKitWebViewReload, l.handleWPE, "webkit_web_view_reload")
	req(&symWebKitWebViewReloadBypassCache, l.handleWPE, "webkit_web_view_reload_bypass_cache")
	req(&symWebKitWebViewStopLoading, l.handleWPE, "webkit_web_view_stop_loading")
	req(&symWebKitWebViewGoBack, l.handleWPE, "webkit_web_view_go_back")
	req(&symWebKitWebViewGoForward, l.handleWPE, "webkit_web_view_go_forward")
	req(&symWebKitWebViewCanGoBack, l.handleWPE, "webkit_web_view_can_go_back")
	req(&symWebKitWebViewCanGoForward, l.handleWPE, "webkit_web_view_can_go_forward")
	req(&symWebKitWebViewGetURI, l.handleWPE, "webkit_web_view_get_uri")
	req(&symWebKitWebViewGetTitle, l.handleWPE, "webkit_web_view_get_title")
	req(&symWebKitWebViewIsLoading, l.handleWPE, "webkit_web_view_is_loading")
	req(&symWebKitWebViewSetBackgroundColor, l.handleWPE, "webkit_web_view_set_background_color")
	req(&symWebKitWebViewSetZoomLevel, l.handleWPE, "webkit_web_view_set_zoom_level")
	req(&symWebKitWebViewSetIsMuted, l.handleWPE, "webkit_web_view_set_is_muted")
	resolveOptional(&symWebKitWebViewToggleInspector, l.handleWPE, "webkit_web_view_toggle_inspector")
	resolveOptional(&symWebKitWebViewExecEditingCmdWithArg, l.handleWPE, "webkit_web_view_execute_editing_command_with_argument")
	resolveOptional(&symWebKitWebViewTerminateWebProcess, l.handleWPE, "webkit_web_view_terminate_web_process")
	resolveOptional(&symWebKitWebViewSetInputMethodContext, l.handleWPE, "webkit_web_view_set_input_method_context")
	resolveOptional(&symWebKitInputMethodContextGetType, l.handleWPE, "webkit_input_method_context_get_type")
	resolveOptional(&symWebKitInputMethodUnderlineNew, l.handleWPE, "webkit_input_method_underline_new")
	resolveOptional(&symWebKitInputMethodUnderlineSetColor, l.handleWPE, "webkit_input_method_underline_set_color")
	l.hasIMContext = symWebKitWebViewSetInputMethodContext != 0 && symWebKitInputMethodContextGetType != 0
	req(&symWebKitWebViewEvaluateJS, l.handleWPE, "webkit_web_view_evaluate_javascript")
	req(&symWebKitWebViewCallAsyncJSFunc, l.handleWPE, "webkit_web_view_call_async_javascript_function")
	req(&symWebKitWebViewCallAsyncJSFuncFinish, l.handleWPE, "webkit_web_view_call_async_javascript_function_finish")
	req(&symWebKitWebViewGetSnapshot, l.handleWPE, "webkit_web_view_get_snapshot")
	req(&symWebKitWebViewGetSnapshotFinish, l.handleWPE, "webkit_web_view_get_snapshot_finish")
	req(&symWebKitImageGetWidth, l.handleWPE, "webkit_image_get_width")
	req(&symWebKitImageGetHeight, l.handleWPE, "webkit_image_get_height")
	req(&symWebKitImageGetStride, l.handleWPE, "webkit_image_get_stride")
	req(&symWebKitImageAsBytes, l.handleWPE, "webkit_image_as_bytes")
	req(&symWebKitWebContextNew, l.handleWPE, "webkit_web_context_new")
	resolveOptional(&symWebKitWebContextAddPathToSandbox, l.handleWPE, "webkit_web_context_add_path_to_sandbox")
	req(&symWebKitWebContextGetSecurityManager, l.handleWPE, "webkit_web_context_get_security_manager")
	req(&symWebKitWebContextRegisterURIScheme, l.handleWPE, "webkit_web_context_register_uri_scheme")
	req(&symWebKitSecurityManagerRegisterSecure, l.handleWPE, "webkit_security_manager_register_uri_scheme_as_secure")
	req(&symWebKitSecurityManagerRegisterCORS, l.handleWPE, "webkit_security_manager_register_uri_scheme_as_cors_enabled")
	req(&symWebKitNetworkSessionGetDefault, l.handleWPE, "webkit_network_session_get_default")
	req(&symWebKitNetworkSessionNew, l.handleWPE, "webkit_network_session_new")
	req(&symWebKitNetworkSessionNewEphemeral, l.handleWPE, "webkit_network_session_new_ephemeral")
	req(&symWebKitNetworkSessionGetWebsiteDataManager, l.handleWPE, "webkit_network_session_get_website_data_manager")
	req(&symWebKitWebsiteDataManagerClear, l.handleWPE, "webkit_website_data_manager_clear")
	req(&symWebKitWebsiteDataManagerClearFinish, l.handleWPE, "webkit_website_data_manager_clear_finish")
	req(&symWebKitUserContentManagerNew, l.handleWPE, "webkit_user_content_manager_new")
	req(&symWebKitUserContentManagerRegisterMsgHandler, l.handleWPE, "webkit_user_content_manager_register_script_message_handler")
	req(&symWebKitUserContentManagerUnregisterMsg, l.handleWPE, "webkit_user_content_manager_unregister_script_message_handler")
	req(&symWebKitUserContentManagerAddScript, l.handleWPE, "webkit_user_content_manager_add_script")
	req(&symWebKitUserContentManagerRemoveAllScripts, l.handleWPE, "webkit_user_content_manager_remove_all_scripts")
	req(&symWebKitUserScriptNew, l.handleWPE, "webkit_user_script_new")
	req(&symWebKitUserScriptUnref, l.handleWPE, "webkit_user_script_unref")
	req(&symWebKitSettingsNew, l.handleWPE, "webkit_settings_new")
	req(&symWebKitSettingsSetEnableDeveloperExtras, l.handleWPE, "webkit_settings_set_enable_developer_extras")
	req(&symWebKitSettingsSetUserAgent, l.handleWPE, "webkit_settings_set_user_agent")
	req(&symWebKitSettingsSetMediaPlaybackRequiresGest, l.handleWPE, "webkit_settings_set_media_playback_requires_user_gesture")
	req(&symWebKitSettingsSetJSCanOpenWindowsAuto, l.handleWPE, "webkit_settings_set_javascript_can_open_windows_automatically")
	resolveOptional(&symWebKitWebsitePoliciesGetType, l.handleWPE, "webkit_website_policies_get_type")
	resolveOptional(&symWebKitAutoplayPolicyGetType, l.handleWPE, "webkit_autoplay_policy_get_type")
	req(&symWebKitURISchemeRequestGetURI, l.handleWPE, "webkit_uri_scheme_request_get_uri")
	req(&symWebKitURISchemeRequestGetHTTPMethod, l.handleWPE, "webkit_uri_scheme_request_get_http_method")
	req(&symWebKitURISchemeRequestGetHTTPHeaders, l.handleWPE, "webkit_uri_scheme_request_get_http_headers")
	resolveOptional(&symWebKitURISchemeRequestGetHTTPBody, l.handleWPE, "webkit_uri_scheme_request_get_http_body")
	req(&symWebKitURISchemeRequestFinishWithResponse, l.handleWPE, "webkit_uri_scheme_request_finish_with_response")
	req(&symWebKitURISchemeRequestFinishError, l.handleWPE, "webkit_uri_scheme_request_finish_error")
	req(&symWebKitURISchemeResponseNew, l.handleWPE, "webkit_uri_scheme_response_new")
	req(&symWebKitURISchemeResponseSetStatus, l.handleWPE, "webkit_uri_scheme_response_set_status")
	req(&symWebKitURISchemeResponseSetContentType, l.handleWPE, "webkit_uri_scheme_response_set_content_type")
	req(&symWebKitURISchemeResponseSetHTTPHeaders, l.handleWPE, "webkit_uri_scheme_response_set_http_headers")
	req(&symWebKitPolicyDecisionUse, l.handleWPE, "webkit_policy_decision_use")
	req(&symWebKitPolicyDecisionIgnore, l.handleWPE, "webkit_policy_decision_ignore")
	req(&symWebKitNavigationPolicyDecisionGetNavAction, l.handleWPE, "webkit_navigation_policy_decision_get_navigation_action")
	req(&symWebKitNavigationActionGetRequest, l.handleWPE, "webkit_navigation_action_get_request")
	req(&symWebKitNavigationActionIsUserGesture, l.handleWPE, "webkit_navigation_action_is_user_gesture")
	resolveOptional(&symWebKitNavigationActionGetFrameName, l.handleWPE, "webkit_navigation_action_get_frame_name")
	req(&symWebKitURIRequestGetURI, l.handleWPE, "webkit_uri_request_get_uri")
	req(&symJSCValueToString, l.handleWPE, "jsc_value_to_string")
	resolveOptional(&symJSCValueToJSON, l.handleWPE, "jsc_value_to_json")
	req(&symJSCValueIsString, l.handleWPE, "jsc_value_is_string")

	if firstErr != nil {
		return firstErr
	}

	// WPEPlatform API (present in WPE WebKit >= 2.50)
	if resolveOptional(&symWPEDisplayHeadlessNew, l.handleWPE, "wpe_display_headless_new") &&
		resolveOptional(&symWebKitWebViewGetWPEView, l.handleWPE, "webkit_web_view_get_wpe_view") {
		req(&symWPEDisplayConnect, l.handleWPE, "wpe_display_connect")
		req(&symWPEDisplaySetPrimary, l.handleWPE, "wpe_display_set_primary")
		req(&symWPEDisplayGetEGLDisplay, l.handleWPE, "wpe_display_get_egl_display")
		req(&symWPEViewHeadlessGetType, l.handleWPE, "wpe_view_headless_get_type")
		req(&symWPEViewGetToplevel, l.handleWPE, "wpe_view_get_toplevel")
		req(&symWPEViewResized, l.handleWPE, "wpe_view_resized")
		req(&symWPEViewSetVisible, l.handleWPE, "wpe_view_set_visible")
		req(&symWPEViewMap, l.handleWPE, "wpe_view_map")
		req(&symWPEViewUnmap, l.handleWPE, "wpe_view_unmap")
		req(&symWPEViewClosed, l.handleWPE, "wpe_view_closed")
		req(&symWPEViewFocusIn, l.handleWPE, "wpe_view_focus_in")
		req(&symWPEViewFocusOut, l.handleWPE, "wpe_view_focus_out")
		req(&symWPEViewBufferRendered, l.handleWPE, "wpe_view_buffer_rendered")
		req(&symWPEViewBufferReleased, l.handleWPE, "wpe_view_buffer_released")
		req(&symWPEViewEvent, l.handleWPE, "wpe_view_event")
		req(&symWPEToplevelResize, l.handleWPE, "wpe_toplevel_resize")
		req(&symWPEToplevelScaleChanged, l.handleWPE, "wpe_toplevel_scale_changed")
		req(&symWPEBufferGetWidth, l.handleWPE, "wpe_buffer_get_width")
		req(&symWPEBufferGetHeight, l.handleWPE, "wpe_buffer_get_height")
		req(&symWPEBufferImportToPixels, l.handleWPE, "wpe_buffer_import_to_pixels")
		req(&symWPEBufferImportToEGLImage, l.handleWPE, "wpe_buffer_import_to_egl_image")
		req(&symWPEBufferDMABufGetType, l.handleWPE, "wpe_buffer_dma_buf_get_type")
		req(&symWPEBufferDMABufGetFormat, l.handleWPE, "wpe_buffer_dma_buf_get_format")
		req(&symWPEBufferDMABufGetNPlanes, l.handleWPE, "wpe_buffer_dma_buf_get_n_planes")
		req(&symWPEBufferDMABufGetFD, l.handleWPE, "wpe_buffer_dma_buf_get_fd")
		req(&symWPEBufferDMABufGetOffset, l.handleWPE, "wpe_buffer_dma_buf_get_offset")
		req(&symWPEBufferDMABufGetStride, l.handleWPE, "wpe_buffer_dma_buf_get_stride")
		req(&symWPEBufferDMABufGetMod, l.handleWPE, "wpe_buffer_dma_buf_get_modifier")
		req(&symWPEBufferSHMGetType, l.handleWPE, "wpe_buffer_shm_get_type")
		req(&symWPEBufferSHMGetData, l.handleWPE, "wpe_buffer_shm_get_data")
		req(&symWPEBufferSHMGetStride, l.handleWPE, "wpe_buffer_shm_get_stride")
		req(&symWPEEventUnref, l.handleWPE, "wpe_event_unref")
		req(&symWPEEventPointerMoveNew, l.handleWPE, "wpe_event_pointer_move_new")
		req(&symWPEEventPointerButtonNew, l.handleWPE, "wpe_event_pointer_button_new")
		req(&symWPEEventScrollNew, l.handleWPE, "wpe_event_scroll_new")
		req(&symWPEEventKeyboardNew, l.handleWPE, "wpe_event_keyboard_new")
		if firstErr != nil {
			return firstErr
		}
		l.hasPlatform = true
	}

	// Optional EGL + GLES2 readback functions for GPU->CPU fallback.
	if l.handleEGL != 0 && l.handleGLES != 0 {
		ok := resolveOptional(&symEGLGetProcAddress, l.handleEGL, "eglGetProcAddress") &&
			resolveOptional(&symEGLBindAPI, l.handleEGL, "eglBindAPI") &&
			resolveOptional(&symEGLChooseConfig, l.handleEGL, "eglChooseConfig") &&
			resolveOptional(&symEGLCreateContext, l.handleEGL, "eglCreateContext") &&
			resolveOptional(&symEGLMakeCurrent, l.handleEGL, "eglMakeCurrent") &&
			resolveOptional(&symGLGenTextures, l.handleGLES, "glGenTextures") &&
			resolveOptional(&symGLBindTexture, l.handleGLES, "glBindTexture") &&
			resolveOptional(&symGLGenFramebuffers, l.handleGLES, "glGenFramebuffers") &&
			resolveOptional(&symGLBindFramebuffer, l.handleGLES, "glBindFramebuffer") &&
			resolveOptional(&symGLFramebufferTexture2D, l.handleGLES, "glFramebufferTexture2D") &&
			resolveOptional(&symGLCheckFramebufferStatus, l.handleGLES, "glCheckFramebufferStatus") &&
			resolveOptional(&symGLReadPixels, l.handleGLES, "glReadPixels")
		if ok {
			symName := cStringBytes("glEGLImageTargetTexture2DOES")
			if fn := eglGetProcAddress(&symName[0]); fn != 0 {
				symGLEGLImageTargetTexture2DOE = fn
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
func consumeGError(ge *gError) error {
	if ge == nil {
		return nil
	}
	msg := goStringFromC(ge.message)
	code := ge.code
	gErrorFree(ge)
	if msg == "" {
		return fmt.Errorf("glib error code %d", code)
	}
	return errors.New(msg)
}
