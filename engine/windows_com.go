//go:build windows && (amd64 || arm64)

package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"

	"ekesti.dev/etch-webview/protocol"
)

// System DLLs loaded strictly from System32 via windows.NewLazySystemDLL.
var (
	modOle32   = windows.NewLazySystemDLL("ole32.dll")
	modShlwapi = windows.NewLazySystemDLL("shlwapi.dll")
	modUser32  = windows.NewLazySystemDLL("user32.dll")

	procCoTaskMemAlloc  = modOle32.NewProc("CoTaskMemAlloc")
	procCoTaskMemFree   = modOle32.NewProc("CoTaskMemFree")
	procSHCreateMemStrm = modShlwapi.NewProc("SHCreateMemStream")

	procGetKeyState                 = modUser32.NewProc("GetKeyState")
	procMapVirtualKeyW              = modUser32.NewProc("MapVirtualKeyW")
	procPeekMessageW                = modUser32.NewProc("PeekMessageW")
	procTranslateMessage            = modUser32.NewProc("TranslateMessage")
	procDispatchMessageW            = modUser32.NewProc("DispatchMessageW")
	procMsgWaitForMultipleObjectsEx = modUser32.NewProc("MsgWaitForMultipleObjectsEx")
	procPostThreadMessageW          = modUser32.NewProc("PostThreadMessageW")
)

const (
	hrOK          = 0x00000000
	hrFalse       = 0x00000001
	hrNoInterface = 0x80004002 // E_NOINTERFACE
	hrPointer     = 0x80004003 // E_POINTER
	hrFail        = 0x80004005 // E_FAIL
	hrOutOfMemory = 0x8007000E // E_OUTOFMEMORY
	hrInvalidStat = 0x8007139F // HRESULT_FROM_WIN32(ERROR_INVALID_STATE)
)

// WebView2 COM interface vtable indices verified against Microsoft WebView2.h
// (SDK 1.0.2903.40).
const (
	// IUnknown
	unkQueryInterface = 0
	unkAddRef         = 1
	unkRelease        = 2

	// ISequentialStream / IStream
	streamRead = 3
	streamSeek = 5

	// ICoreWebView2Environment / Environment3 / Environment10
	envCreateController                         = 3
	envCreateWebResourceResponse                = 4
	env3CreateCompositionController             = 9
	env10CreateControllerOptions                = 20
	env10CreateControllerWithOptions            = 21
	env10CreateCompositionControllerWithOptions = 22

	// ICoreWebView2ControllerOptions
	ctlOptsPutProfileName            = 4
	ctlOptsPutIsInPrivateModeEnabled = 6

	// ICoreWebView2Controller / Controller2
	ctlPutIsVisible               = 4
	ctlPutBounds                  = 6
	ctlGetZoomFactor              = 7
	ctlPutZoomFactor              = 8
	ctlAddZoomFactorChanged       = 9
	ctlMoveFocus                  = 12
	ctlAddMoveFocusRequested      = 13
	ctlAddGotFocus                = 15
	ctlAddLostFocus               = 17
	ctlAddAcceleratorKeyPressed   = 19
	ctlClose                      = 24
	ctlGetCoreWebView2            = 25
	ctl2PutDefaultBackgroundColor = 27

	// ICoreWebView2CompositionController / CompositionController3
	compPutRootVisualTarget = 4
	compSendMouseInput      = 5
	compGetCursor           = 7
	compAddCursorChanged    = 9
	comp3DragEnter          = 12
	comp3DragLeave          = 13
	comp3DragOver           = 14
	comp3Drop               = 15

	// ICoreWebView2
	wvGetSettings                            = 3
	wvGetSource                              = 4
	wvNavigate                               = 5
	wvNavigateToString                       = 6
	wvAddNavigationStarting                  = 7
	wvAddContentLoading                      = 9
	wvAddSourceChanged                       = 11
	wvAddHistoryChanged                      = 13
	wvAddNavigationCompleted                 = 15
	wvAddFrameNavigationStarting             = 17
	wvAddProcessFailed                       = 25
	wvAddScriptToExecuteOnDocumentCreated    = 27
	wvRemoveScriptToExecuteOnDocumentCreated = 28
	wvExecuteScript                          = 29
	wvCapturePreview                         = 30
	wvReload                                 = 31
	wvAddWebMessageReceived                  = 34
	wvCallDevToolsProtocolMethod             = 36
	wvGetCanGoBack                           = 38
	wvGetCanGoForward                        = 39
	wvGoBack                                 = 40
	wvGoForward                              = 41
	wvStop                                   = 43
	wvAddNewWindowRequested                  = 44
	wvAddDocumentTitleChanged                = 46
	wvGetDocumentTitle                       = 48
	wvOpenDevToolsWindow                     = 51
	wvAddWebResourceRequested                = 55
	wvAddWebResourceRequestedFilter          = 57

	// ICoreWebView2_8
	wv8AddIsMutedChanged = 81
	wv8GetIsMuted        = 83
	wv8PutIsMuted        = 84

	// ICoreWebView2_13
	wv13GetProfile = 105

	// ICoreWebView2_22
	wv22AddWebResourceRequestedFilterWithRequestSourceKinds = 123

	// ICoreWebView2Profile2
	profile2ClearBrowsingDataAll = 12

	// ICoreWebView2Settings / Settings2 / Settings3
	setPutIsScriptEnabled                   = 4
	setPutIsWebMessageEnabled               = 6
	setPutAreDefaultScriptDialogsEnabled    = 8
	setPutIsStatusBarEnabled                = 10
	setPutAreDevToolsEnabled                = 12
	setPutAreDefaultContextMenusEnabled     = 14
	set2PutUserAgent                        = 22
	set3PutAreBrowserAcceleratorKeysEnabled = 24

	// Event args and helper interfaces
	navStartingGetURI             = 3
	navStartingGetIsUserInitiated = 4
	navStartingPutCancel          = 8

	navCompletedGetIsSuccess      = 3
	navCompletedGetWebErrorStatus = 4

	msgGetSource                = 3
	msgGetWebMessageAsJson      = 4
	msgTryGetWebMessageAsString = 5

	newWinGetURI             = 3
	newWinPutHandled         = 6
	newWinGetIsUserInitiated = 8

	procFailedGetKind = 3

	resReqGetRequest         = 3
	resReqPutResponse        = 5
	resReqGetDeferral        = 6
	resReqGetResourceContext = 7

	reqGetURI     = 3
	reqGetMethod  = 5
	reqGetContent = 7
	reqGetHeaders = 9

	headersGetIterator      = 8
	iterGetCurrentHeader    = 3
	iterGetHasCurrentHeader = 4
	iterMoveNext            = 5

	respGetHeaders      = 5
	respHdrAppendHeader = 3

	deferralComplete = 3

	moveFocusGetReason  = 3
	moveFocusPutHandled = 5

	accelGetKeyEventKind      = 3
	accelGetVirtualKey        = 4
	accelGetPhysicalKeyStatus = 6
	accelPutHandled           = 8

	// WebView2 enum constants
	moveFocusProgrammatic = 0
	moveFocusNext         = 1
	moveFocusPrevious     = 2

	webResourceContextAll       = 0
	webResourceContextDocument  = 1
	webResourceContextMedia     = 4
	webResourceSourceDocument   = 1
	capturePreviewFormatPNG     = 0
	webErrorStatusCanceled      = 14
	keyEventKindKeyDown         = 0
	keyEventKindSystemKeyDown   = 2
	processFailedBrowserExited  = 0
	processFailedRenderExited   = 1
	processFailedRenderUnresp   = 2
	processFailedFrameRenderExt = 3
	processFailedGPUExited      = 6
)

// comGUIDType is the standard Win32 GUID layout.
type comGUIDType struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

func parseCOMGUID(s string) comGUIDType {
	hexStr := strings.ReplaceAll(s, "-", "")
	if len(hexStr) != 32 {
		panic("etch-webview: invalid GUID: " + s)
	}
	u32 := func(a, b int) uint32 {
		v, err := strconv.ParseUint(hexStr[a:b], 16, 32)
		if err != nil {
			panic("etch-webview: invalid GUID: " + s)
		}
		return uint32(v)
	}
	u16 := func(a, b int) uint16 {
		v, err := strconv.ParseUint(hexStr[a:b], 16, 16)
		if err != nil {
			panic("etch-webview: invalid GUID: " + s)
		}
		return uint16(v)
	}
	var g comGUIDType
	g.Data1 = u32(0, 8)
	g.Data2 = u16(8, 12)
	g.Data3 = u16(12, 16)
	for i := range 8 {
		v, err := strconv.ParseUint(hexStr[16+i*2:18+i*2], 16, 8)
		if err != nil {
			panic("etch-webview: invalid GUID: " + s)
		}
		g.Data4[i] = byte(v)
	}
	return g
}

var (
	iidIUnknown                              = parseCOMGUID("00000000-0000-0000-c000-000000000046")
	iidIMarshal                              = parseCOMGUID("00000003-0000-0000-c000-000000000046")
	iidIAgileObject                          = parseCOMGUID("94ea2b94-e9cc-49e0-c0ff-ee64ca8f5b90")
	iidINoMarshal                            = parseCOMGUID("ecc8691b-c1db-4dc0-855e-65f6c551af49")
	iidICoreWebView2Environment3             = parseCOMGUID("80a22ae3-be7c-4ce2-afe1-5a50056cdeeb")
	iidICoreWebView2Environment10            = parseCOMGUID("ee0eb9df-6f12-46ce-b53f-3f47b9c928e0")
	iidICoreWebView2EnvironmentOptions       = parseCOMGUID("2fde08a8-1e9a-4766-8c05-95a9ceb9d1c5")
	iidICoreWebView2EnvironmentOptions4      = parseCOMGUID("ac52d13f-0d38-475a-9dca-876580d6793e")
	iidICoreWebView2CustomSchemeRegistration = parseCOMGUID("d60ac92c-37a6-4b26-a39e-95cfe59047bb")
	iidICoreWebView2Controller               = parseCOMGUID("4d00c0d1-9434-4eb6-8078-8697a560334f")
	iidICoreWebView2Controller2              = parseCOMGUID("c979903e-d4ca-4228-92eb-47ee3fa96eab")
	iidICoreWebView2CompositionController3   = parseCOMGUID("9570570e-4d76-4361-9ee1-f04d0dbdfb1e")
	iidICoreWebView2Settings2                = parseCOMGUID("ee9a0f68-f46c-4e32-ac23-ef8cac224d2a")
	iidICoreWebView2Settings3                = parseCOMGUID("fdb5ab74-af33-4854-84f0-0a631deb5eba")
	iidICoreWebView2_8                       = parseCOMGUID("e9632730-6e1e-43ab-b7b8-7b2c9e62e094")
	iidICoreWebView2_13                      = parseCOMGUID("f75f09a8-667e-4983-88d6-c8773f315e84")
	iidICoreWebView2_22                      = parseCOMGUID("db75dfc7-a857-4632-a398-6969dde26c0a")
	iidICoreWebView2Profile2                 = parseCOMGUID("fa740d4b-5eae-4344-a8ad-74be31925397")
)

type winRect struct {
	Left, Top, Right, Bottom int32
}

// nativePtr converts a native COM/Win32 address stored in a uintptr back into
// an unsafe.Pointer.
func nativePtr(p uintptr) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&p))
}

// comCall invokes method index i on COM interface obj.
//
//go:uintptrescapes
func comCall(obj uintptr, i int, args ...uintptr) uintptr {
	if obj == 0 {
		return hrPointer
	}
	vtbl := *(*uintptr)(nativePtr(obj))
	fn := *(*uintptr)(unsafe.Add(nativePtr(vtbl), i*int(unsafe.Sizeof(uintptr(0)))))
	var a [16]uintptr
	a[0] = obj
	n := copy(a[1:], args)
	r, _, _ := syscall.SyscallN(fn, a[:n+1]...)
	return r
}

func hrFailed(hr uintptr) bool { return int32(uint32(hr)) < 0 }

func hrError(op string, hr uintptr) error {
	return fmt.Errorf("etch-webview: %s failed (HRESULT %#08x)", op, uint32(hr))
}

func boolArg(b bool) uintptr {
	if b {
		return 1
	}
	return 0
}

func comAddRef(obj uintptr) {
	if obj != 0 {
		comCall(obj, unkAddRef)
	}
}

func comRelease(obj uintptr) {
	if obj != 0 {
		comCall(obj, unkRelease)
	}
}

func comQueryInterface(obj uintptr, iid *comGUIDType) uintptr {
	if obj == 0 {
		return 0
	}
	var out uintptr
	if hrFailed(comCall(obj, unkQueryInterface, uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(&out)))) {
		return 0
	}
	return out
}

// UTF-16 & CoTaskMem string helpers.

func utf16z(s string) []uint16 {
	return utf16.Encode(append([]rune(s), 0))
}

func utf16Ptr(s string) *uint16 {
	u := utf16z(s)
	return &u[0]
}

func wstrFromPtr(p uintptr) string {
	if p == 0 {
		return ""
	}
	return windows.UTF16PtrToString((*uint16)(nativePtr(p)))
}

// takeCoTaskWstr copies a COM-allocated LPWSTR and frees it with CoTaskMemFree.
func takeCoTaskWstr(p uintptr) string {
	if p == 0 {
		return ""
	}
	s := wstrFromPtr(p)
	procCoTaskMemFree.Call(p)
	return s
}

// coTaskAllocWstr allocates a NUL-terminated UTF-16 copy owned by the COM caller.
func coTaskAllocWstr(s []uint16) uintptr {
	if len(s) == 0 {
		return 0
	}
	p, _, _ := procCoTaskMemAlloc.Call(uintptr(len(s) * 2))
	if p == 0 {
		return 0
	}
	copy(unsafe.Slice((*uint16)(nativePtr(p)), len(s)), s)
	return p
}

// IStream helpers (SHCreateMemStream + ISequentialStream::Read + IStream::Seek).

func newMemStream(data []byte) uintptr {
	var p *byte
	if len(data) > 0 {
		p = &data[0]
	}
	s, _, _ := procSHCreateMemStrm.Call(uintptr(unsafe.Pointer(p)), uintptr(len(data)))
	return s
}

func readAllStream(stream uintptr) []byte {
	if stream == 0 {
		return nil
	}
	var out []byte
	buf := make([]byte, 64<<10)
	for {
		var n uint32
		hr := comCall(stream, streamRead, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(unsafe.Pointer(&n)))
		if n > 0 {
			out = append(out, buf[:n]...)
		}
		if hrFailed(hr) || n == 0 || hr == hrFalse {
			return out
		}
	}
}

func seekStreamStart(stream uintptr) error {
	if stream == 0 {
		return errors.New("etch-webview: nil IStream")
	}
	// HRESULT Seek(LARGE_INTEGER dlibMove, DWORD dwOrigin=STREAM_SEEK_SET(0), ULARGE_INTEGER *plibNewPosition)
	if hr := comCall(stream, streamSeek, 0, 0, 0); hrFailed(hr) {
		return hrError("IStream::Seek", hr)
	}
	return nil
}

// Refcounted COM callback handler objects.
// Every WebView2 event handler and async completion handler is an IUnknown
// object with a single Invoke(a, b) method at vtable slot 3. All handlers share
// one static vtable and are pinned with runtime.Pinner and retained in
// comHandlers until COM releases its final reference.

type comHandler struct {
	vtbl   *[4]uintptr
	refs   int32
	pinner runtime.Pinner
	fn     func(a, b uintptr)
}

var (
	comHandlerOnce sync.Once
	comHandlerVtbl [4]uintptr
	comHandlersMu  sync.Mutex
	comHandlers    = map[uintptr]*comHandler{}
)

func initCOMHandlerVtbl() {
	comHandlerOnce.Do(func() {
		comHandlerVtbl = [4]uintptr{
			syscall.NewCallback(func(this, riid, out uintptr) uintptr {
				if out == 0 {
					return hrPointer
				}
				iid := *(*comGUIDType)(nativePtr(riid))
				if iid == iidIMarshal || iid == iidIAgileObject || iid == iidINoMarshal {
					*(*uintptr)(nativePtr(out)) = 0
					return hrNoInterface
				}
				*(*uintptr)(nativePtr(out)) = this
				comHandlerRef(this, 1)
				return hrOK
			}),
			syscall.NewCallback(func(this uintptr) uintptr {
				return uintptr(comHandlerRef(this, 1))
			}),
			syscall.NewCallback(func(this uintptr) uintptr {
				return uintptr(comHandlerRef(this, -1))
			}),
			syscall.NewCallback(func(this, a, b uintptr) uintptr {
				comHandlersMu.Lock()
				h := comHandlers[this]
				comHandlersMu.Unlock()
				if h != nil && h.fn != nil {
					h.fn(a, b)
				}
				return hrOK
			}),
		}
	})
}

func comHandlerRef(this uintptr, delta int32) int32 {
	comHandlersMu.Lock()
	h := comHandlers[this]
	if h == nil {
		comHandlersMu.Unlock()
		return 0
	}
	h.refs += delta
	refs := h.refs
	if refs <= 0 {
		delete(comHandlers, this)
		comHandlersMu.Unlock()
		h.pinner.Unpin()
		return 0
	}
	comHandlersMu.Unlock()
	return refs
}

func newCOMHandler(fn func(a, b uintptr)) uintptr {
	initCOMHandlerVtbl()
	h := &comHandler{
		vtbl: &comHandlerVtbl,
		refs: 1,
		fn:   fn,
	}
	h.pinner.Pin(h)
	p := uintptr(unsafe.Pointer(h))
	comHandlersMu.Lock()
	comHandlers[p] = h
	comHandlersMu.Unlock()
	return p
}

// withCOMHandler creates a pinned COM handler with refcount 1, invokes call(h),
// and drops our initial reference so COM retains it only if call AddRef'd it.
func withCOMHandler(fn func(a, b uintptr), call func(h uintptr) uintptr) uintptr {
	h := newCOMHandler(fn)
	defer comRelease(h)
	return call(h)
}

// activeCOMHandlerCount reports live COM handler objects (used in leak tests).
func activeCOMHandlerCount() int {
	comHandlersMu.Lock()
	defer comHandlersMu.Unlock()
	return len(comHandlers)
}

// ICoreWebView2CustomSchemeRegistration COM implementation.
// Vtable verified against WebView2.h:
//   [0] QueryInterface
//   [1] AddRef
//   [2] Release
//   [3] get_SchemeName
//   [4] get_TreatAsSecure
//   [5] put_TreatAsSecure
//   [6] GetAllowedOrigins
//   [7] SetAllowedOrigins
//   [8] get_HasAuthorityComponent
//   [9] put_HasAuthorityComponent

type wv2CustomSchemeReg struct {
	vtbl          *[10]uintptr
	refs          int32
	pinner        runtime.Pinner
	scheme        []uint16
	treatAsSecure bool
	hasAuthority  bool
	allowed       [][]uint16
}

var (
	schemeRegOnce sync.Once
	schemeRegVtbl [10]uintptr
	schemeRegMu   sync.Mutex
	schemeRegLive = map[uintptr]*wv2CustomSchemeReg{}
)

func initSchemeRegVtbl() {
	schemeRegOnce.Do(func() {
		schemeRegVtbl = [10]uintptr{
			// [0] QueryInterface
			syscall.NewCallback(func(this, riid, out uintptr) uintptr {
				if out == 0 {
					return hrPointer
				}
				iid := *(*comGUIDType)(nativePtr(riid))
				if iid != iidIUnknown && iid != iidICoreWebView2CustomSchemeRegistration {
					*(*uintptr)(nativePtr(out)) = 0
					return hrNoInterface
				}
				*(*uintptr)(nativePtr(out)) = this
				schemeRegRef(this, 1)
				return hrOK
			}),
			// [1] AddRef
			syscall.NewCallback(func(this uintptr) uintptr {
				return uintptr(schemeRegRef(this, 1))
			}),
			// [2] Release
			syscall.NewCallback(func(this uintptr) uintptr {
				return uintptr(schemeRegRef(this, -1))
			}),
			// [3] get_SchemeName(LPWSTR *schemeName)
			syscall.NewCallback(func(this, out uintptr) uintptr {
				if out == 0 {
					return hrPointer
				}
				r := schemeRegOf(this)
				if r == nil {
					*(*uintptr)(nativePtr(out)) = 0
					return hrFail
				}
				*(*uintptr)(nativePtr(out)) = coTaskAllocWstr(r.scheme)
				return hrOK
			}),
			// [4] get_TreatAsSecure(BOOL *treatAsSecure)
			syscall.NewCallback(func(this, out uintptr) uintptr {
				if out == 0 {
					return hrPointer
				}
				r := schemeRegOf(this)
				var v int32
				if r != nil && r.treatAsSecure {
					v = 1
				}
				*(*int32)(nativePtr(out)) = v
				return hrOK
			}),
			// [5] put_TreatAsSecure(BOOL value)
			syscall.NewCallback(func(this, val uintptr) uintptr {
				schemeRegMu.Lock()
				if r := schemeRegLive[this]; r != nil {
					r.treatAsSecure = val != 0
				}
				schemeRegMu.Unlock()
				return hrOK
			}),
			// [6] GetAllowedOrigins(UINT32 *count, LPWSTR **origins)
			syscall.NewCallback(func(this, countOut, originsOut uintptr) uintptr {
				if countOut == 0 || originsOut == 0 {
					return hrPointer
				}
				r := schemeRegOf(this)
				if r == nil || len(r.allowed) == 0 {
					*(*uint32)(nativePtr(countOut)) = 0
					*(*uintptr)(nativePtr(originsOut)) = 0
					return hrOK
				}
				n := len(r.allowed)
				arrBytes := uintptr(n) * unsafe.Sizeof(uintptr(0))
				arrPtr, _, _ := procCoTaskMemAlloc.Call(arrBytes)
				if arrPtr == 0 {
					return hrOutOfMemory
				}
				arr := unsafe.Slice((*uintptr)(nativePtr(arrPtr)), n)
				for i, orig := range r.allowed {
					s := coTaskAllocWstr(orig)
					if s == 0 {
						for j := 0; j < i; j++ {
							procCoTaskMemFree.Call(arr[j])
						}
						procCoTaskMemFree.Call(arrPtr)
						return hrOutOfMemory
					}
					arr[i] = s
				}
				*(*uint32)(nativePtr(countOut)) = uint32(n)
				*(*uintptr)(nativePtr(originsOut)) = arrPtr
				return hrOK
			}),
			// [7] SetAllowedOrigins(UINT32 count, LPCWSTR *origins)
			syscall.NewCallback(func(this, count, origins uintptr) uintptr {
				return hrOK
			}),
			// [8] get_HasAuthorityComponent(BOOL *hasAuthorityComponent)
			syscall.NewCallback(func(this, out uintptr) uintptr {
				if out == 0 {
					return hrPointer
				}
				r := schemeRegOf(this)
				var v int32
				if r != nil && r.hasAuthority {
					v = 1
				}
				*(*int32)(nativePtr(out)) = v
				return hrOK
			}),
			// [9] put_HasAuthorityComponent(BOOL hasAuthorityComponent)
			syscall.NewCallback(func(this, val uintptr) uintptr {
				schemeRegMu.Lock()
				if r := schemeRegLive[this]; r != nil {
					r.hasAuthority = val != 0
				}
				schemeRegMu.Unlock()
				return hrOK
			}),
		}
	})
}

func schemeRegOf(this uintptr) *wv2CustomSchemeReg {
	schemeRegMu.Lock()
	defer schemeRegMu.Unlock()
	return schemeRegLive[this]
}

func schemeRegRef(this uintptr, delta int32) int32 {
	schemeRegMu.Lock()
	r := schemeRegLive[this]
	if r == nil {
		schemeRegMu.Unlock()
		return 0
	}
	r.refs += delta
	refs := r.refs
	if refs <= 0 {
		delete(schemeRegLive, this)
		schemeRegMu.Unlock()
		r.pinner.Unpin()
		return 0
	}
	schemeRegMu.Unlock()
	return refs
}

func newCustomSchemeRegistration(scheme string) uintptr {
	initSchemeRegVtbl()
	r := &wv2CustomSchemeReg{
		vtbl:          &schemeRegVtbl,
		refs:          1,
		scheme:        utf16z(strings.ToLower(scheme)),
		treatAsSecure: true,
		hasAuthority:  true,
		allowed:       [][]uint16{utf16z("*")},
	}
	r.pinner.Pin(r)
	p := uintptr(unsafe.Pointer(r))
	schemeRegMu.Lock()
	schemeRegLive[p] = r
	schemeRegMu.Unlock()
	return p
}

// ICoreWebView2EnvironmentOptions + ICoreWebView2EnvironmentOptions4 dual-vtable
// COM implementation. Both interfaces inherit directly from IUnknown, so
// QueryInterface for ICoreWebView2EnvironmentOptions4 returns the embedded
// opts4 sub-object while IUnknown always resolves to the primary object pointer.

type wv2EnvOptionsSub4 struct {
	vtbl   *[5]uintptr
	parent *wv2EnvOptions
}

type wv2EnvOptions struct {
	vtbl    *[11]uintptr
	opts4   wv2EnvOptionsSub4
	refs    int32
	pinner  runtime.Pinner
	args    []uint16
	schemes []uintptr // AddRef'd ICoreWebView2CustomSchemeRegistration*
}

var (
	wv2TargetVersion = utf16z("86.0.616.0")

	envOptsOnce   sync.Once
	envOptsVtbl   [11]uintptr
	envOpts4Vtbl  [5]uintptr
	envOptsMu     sync.Mutex
	envOptsLive   = map[uintptr]*wv2EnvOptions{}
	envOpts4Index = map[uintptr]*wv2EnvOptions{}
)

func initEnvOptsVtbls() {
	envOptsOnce.Do(func() {
		qi := func(o *wv2EnvOptions, riid, out uintptr) uintptr {
			if out == 0 {
				return hrPointer
			}
			if o == nil {
				*(*uintptr)(nativePtr(out)) = 0
				return hrFail
			}
			iid := *(*comGUIDType)(nativePtr(riid))
			switch iid {
			case iidIUnknown, iidICoreWebView2EnvironmentOptions:
				*(*uintptr)(nativePtr(out)) = uintptr(unsafe.Pointer(o))
				envOptsRef(o, 1)
				return hrOK
			case iidICoreWebView2EnvironmentOptions4:
				if len(o.schemes) == 0 {
					*(*uintptr)(nativePtr(out)) = 0
					return hrNoInterface
				}
				*(*uintptr)(nativePtr(out)) = uintptr(unsafe.Pointer(&o.opts4))
				envOptsRef(o, 1)
				return hrOK
			default:
				*(*uintptr)(nativePtr(out)) = 0
				return hrNoInterface
			}
		}

		ignoreSetter := syscall.NewCallback(func(this, val uintptr) uintptr { return hrOK })

		envOptsVtbl = [11]uintptr{
			// [0] QueryInterface
			syscall.NewCallback(func(this, riid, out uintptr) uintptr {
				return qi(envOptsOf(this), riid, out)
			}),
			// [1] AddRef
			syscall.NewCallback(func(this uintptr) uintptr {
				return uintptr(envOptsRef(envOptsOf(this), 1))
			}),
			// [2] Release
			syscall.NewCallback(func(this uintptr) uintptr {
				return uintptr(envOptsRef(envOptsOf(this), -1))
			}),
			// [3] get_AdditionalBrowserArguments
			syscall.NewCallback(func(this, out uintptr) uintptr {
				if out == 0 {
					return hrPointer
				}
				o := envOptsOf(this)
				if o == nil || len(o.args) == 0 {
					*(*uintptr)(nativePtr(out)) = 0
					return hrOK
				}
				*(*uintptr)(nativePtr(out)) = coTaskAllocWstr(o.args)
				return hrOK
			}),
			// [4] put_AdditionalBrowserArguments
			ignoreSetter,
			// [5] get_Language
			syscall.NewCallback(func(this, out uintptr) uintptr {
				if out == 0 {
					return hrPointer
				}
				*(*uintptr)(nativePtr(out)) = 0
				return hrOK
			}),
			// [6] put_Language
			ignoreSetter,
			// [7] get_TargetCompatibleBrowserVersion
			syscall.NewCallback(func(this, out uintptr) uintptr {
				if out == 0 {
					return hrPointer
				}
				*(*uintptr)(nativePtr(out)) = coTaskAllocWstr(wv2TargetVersion)
				return hrOK
			}),
			// [8] put_TargetCompatibleBrowserVersion
			ignoreSetter,
			// [9] get_AllowSingleSignOnUsingOSPrimaryAccount
			syscall.NewCallback(func(this, out uintptr) uintptr {
				if out == 0 {
					return hrPointer
				}
				*(*int32)(nativePtr(out)) = 0
				return hrOK
			}),
			// [10] put_AllowSingleSignOnUsingOSPrimaryAccount
			ignoreSetter,
		}

		envOpts4Vtbl = [5]uintptr{
			// [0] QueryInterface
			syscall.NewCallback(func(this, riid, out uintptr) uintptr {
				return qi(envOpts4Of(this), riid, out)
			}),
			// [1] AddRef
			syscall.NewCallback(func(this uintptr) uintptr {
				return uintptr(envOptsRef(envOpts4Of(this), 1))
			}),
			// [2] Release
			syscall.NewCallback(func(this uintptr) uintptr {
				return uintptr(envOptsRef(envOpts4Of(this), -1))
			}),
			// [3] GetCustomSchemeRegistrations(UINT32 *count, ICoreWebView2CustomSchemeRegistration ***regs)
			syscall.NewCallback(func(this, countOut, regsOut uintptr) uintptr {
				if countOut == 0 || regsOut == 0 {
					return hrPointer
				}
				o := envOpts4Of(this)
				if o == nil || len(o.schemes) == 0 {
					*(*uint32)(nativePtr(countOut)) = 0
					*(*uintptr)(nativePtr(regsOut)) = 0
					return hrOK
				}
				n := len(o.schemes)
				arrBytes := uintptr(n) * unsafe.Sizeof(uintptr(0))
				arrPtr, _, _ := procCoTaskMemAlloc.Call(arrBytes)
				if arrPtr == 0 {
					return hrOutOfMemory
				}
				arr := unsafe.Slice((*uintptr)(nativePtr(arrPtr)), n)
				for i, reg := range o.schemes {
					comAddRef(reg)
					arr[i] = reg
				}
				*(*uint32)(nativePtr(countOut)) = uint32(n)
				*(*uintptr)(nativePtr(regsOut)) = arrPtr
				return hrOK
			}),
			// [4] SetCustomSchemeRegistrations
			syscall.NewCallback(func(this, count, regs uintptr) uintptr {
				return hrOK
			}),
		}
	})
}

func envOptsOf(this uintptr) *wv2EnvOptions {
	envOptsMu.Lock()
	defer envOptsMu.Unlock()
	return envOptsLive[this]
}

func envOpts4Of(this uintptr) *wv2EnvOptions {
	envOptsMu.Lock()
	defer envOptsMu.Unlock()
	return envOpts4Index[this]
}

func envOptsRef(o *wv2EnvOptions, delta int32) int32 {
	if o == nil {
		return 0
	}
	envOptsMu.Lock()
	p := uintptr(unsafe.Pointer(o))
	if envOptsLive[p] == nil {
		envOptsMu.Unlock()
		return 0
	}
	o.refs += delta
	refs := o.refs
	if refs <= 0 {
		p4 := uintptr(unsafe.Pointer(&o.opts4))
		delete(envOptsLive, p)
		delete(envOpts4Index, p4)
		schemes := o.schemes
		o.schemes = nil
		envOptsMu.Unlock()
		for _, reg := range schemes {
			comRelease(reg)
		}
		o.pinner.Unpin()
		return 0
	}
	envOptsMu.Unlock()
	return refs
}

func newWV2EnvOptions(args string, schemes []string) uintptr {
	initEnvOptsVtbls()
	o := &wv2EnvOptions{
		vtbl: &envOptsVtbl,
		refs: 1,
	}
	o.opts4 = wv2EnvOptionsSub4{
		vtbl:   &envOpts4Vtbl,
		parent: o,
	}
	if args != "" {
		o.args = utf16z(args)
	}
	if len(schemes) > 0 {
		o.schemes = make([]uintptr, 0, len(schemes))
		for _, s := range schemes {
			o.schemes = append(o.schemes, newCustomSchemeRegistration(s))
		}
	}
	o.pinner.Pin(o)
	p := uintptr(unsafe.Pointer(o))
	p4 := uintptr(unsafe.Pointer(&o.opts4))
	envOptsMu.Lock()
	envOptsLive[p] = o
	envOpts4Index[p4] = o
	envOptsMu.Unlock()
	return p
}

// Per-environment cache keyed by (DataDir, AdditionalBrowserArgs, CustomSchemes).
// All environment creation calls and callbacks execute on the Windows UI (STA)
// main thread.

type wv2EnvKey struct {
	dataDir    string
	args       string
	schemesKey string
}

type wv2EnvEntry struct {
	ready   bool
	env     uintptr
	waiters []func(env uintptr, err error)
}

var (
	wv2EnvCacheMu sync.Mutex
	wv2EnvCache   = map[wv2EnvKey]*wv2EnvEntry{}

	wv2ClientMu   sync.Mutex
	wv2ClientDLLs = map[string]*windows.LazyDLL{}
)

const (
	wv2UnthrottledArgs  = "--disable-background-timer-throttling --disable-renderer-backgrounding --disable-backgrounding-occluded-windows"
	wv2AutoplayAllowArg = "--autoplay-policy=no-user-gesture-required"
	wv2AutoplayDenyArg  = "--autoplay-policy=document-user-activation-required"
)

func buildWV2BrowserArgs(opts protocol.Options) string {
	var parts []string
	if opts.BackgroundThrottling == protocol.ThrottlingDisabled {
		parts = append(parts, wv2UnthrottledArgs)
	}
	switch opts.Autoplay {
	case protocol.AutoplayAllow:
		parts = append(parts, wv2AutoplayAllowArg)
	case protocol.AutoplayDeny:
		parts = append(parts, wv2AutoplayDenyArg)
	}
	if extra := strings.TrimSpace(os.Getenv("WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS")); extra != "" {
		parts = append(parts, extra)
	}
	return strings.Join(parts, " ")
}

func canonicalWV2Schemes(handlers []protocol.SchemeHandler) ([]string, error) {
	if len(handlers) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(handlers))
	out := make([]string, 0, len(handlers))
	for _, h := range handlers {
		name, err := protocol.ValidateScheme(h.Scheme)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	slices.Sort(out)
	return out, nil
}

func resolveWV2DataDir(requested, args, schemesKey string) string {
	if dir := strings.TrimSpace(requested); dir != "" {
		return filepath.Clean(dir)
	}
	if envDir := strings.TrimSpace(os.Getenv("WEBVIEW2_USER_DATA_FOLDER")); envDir != "" {
		if !filepath.IsAbs(envDir) {
			if exe, err := os.Executable(); err == nil {
				envDir = filepath.Join(filepath.Dir(exe), envDir)
			}
		}
		return filepath.Clean(envDir)
	}
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		base = os.TempDir()
	}
	appName := "etch-webview"
	if exe, err := os.Executable(); err == nil {
		if n := sanitizeWinFolder(strings.TrimSuffix(filepath.Base(exe), filepath.Ext(exe))); n != "" {
			appName = n
		}
	}
	sub := "default"
	if args != "" || schemesKey != "" {
		sum := sha256.Sum256([]byte(args + "\x00" + schemesKey))
		sub = "env-" + hex.EncodeToString(sum[:6])
	}
	return filepath.Join(base, "etch-webview", appName, "WebView2", sub)
}

func sanitizeWinFolder(name string) string {
	var b strings.Builder
	for _, r := range name {
		if r < ' ' || strings.ContainsRune(`<>:"/\|?*`, r) {
			b.WriteByte('_')
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

func loadWV2ClientProc(dllPath string) (*windows.LazyProc, error) {
	wv2ClientMu.Lock()
	dll := wv2ClientDLLs[dllPath]
	if dll == nil {
		dll = windows.NewLazyDLL(dllPath)
		wv2ClientDLLs[dllPath] = dll
	}
	wv2ClientMu.Unlock()
	proc := dll.NewProc("CreateWebViewEnvironmentWithOptionsInternal")
	if err := proc.Find(); err != nil {
		return nil, fmt.Errorf("%w: %s missing CreateWebViewEnvironmentWithOptionsInternal: %v", protocol.ErrRuntimeUnavailable, dllPath, err)
	}
	return proc, nil
}

// acquireWV2Environment obtains a cached ICoreWebView2Environment* for the
// given (dataDir, args, schemes) tuple, invoking done on the Windows UI thread.
// Must be called on the Windows UI (STA) main thread.
func acquireWV2Environment(dataDir, args string, schemes []string, done func(env uintptr, err error)) {
	schemesKey := strings.Join(schemes, ",")
	key := wv2EnvKey{
		dataDir:    dataDir,
		args:       args,
		schemesKey: schemesKey,
	}

	wv2EnvCacheMu.Lock()
	if ent := wv2EnvCache[key]; ent != nil {
		if ent.ready {
			env := ent.env
			wv2EnvCacheMu.Unlock()
			done(env, nil)
			return
		}
		ent.waiters = append(ent.waiters, done)
		wv2EnvCacheMu.Unlock()
		return
	}
	ent := &wv2EnvEntry{waiters: []func(uintptr, error){done}}
	wv2EnvCache[key] = ent
	wv2EnvCacheMu.Unlock()

	finish := func(env uintptr, err error) {
		wv2EnvCacheMu.Lock()
		waiters := ent.waiters
		ent.waiters = nil
		if err == nil && env != 0 {
			ent.env = env
			ent.ready = true
		} else {
			delete(wv2EnvCache, key)
		}
		wv2EnvCacheMu.Unlock()
		for _, fn := range waiters {
			fn(env, err)
		}
	}

	rt, err := locateWebView2Runtime()
	if err != nil {
		finish(0, fmt.Errorf("%w: %v", protocol.ErrRuntimeUnavailable, err))
		return
	}
	proc, err := loadWV2ClientProc(rt.ClientDLL)
	if err != nil {
		finish(0, err)
		return
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		finish(0, fmt.Errorf("etch-webview: create user data dir %q: %w", dataDir, err))
		return
	}

	runtimeType := uintptr(0)
	if rt.Fixed {
		runtimeType = 1
	}

	startCreate := func(withOptions bool, onDone func(uintptr, error)) {
		var options uintptr
		if withOptions && (args != "" || len(schemes) > 0) {
			options = newWV2EnvOptions(args, schemes)
			defer comRelease(options)
		}
		dataDirW := utf16Ptr(dataDir)
		hr := withCOMHandler(func(hr, env uintptr) {
			if hrFailed(hr) || env == 0 {
				onDone(0, hrError("CreateWebViewEnvironmentWithOptionsInternal", hr))
				return
			}
			comAddRef(env)
			onDone(env, nil)
		}, func(h uintptr) uintptr {
			r, _, _ := proc.Call(1, runtimeType, uintptr(unsafe.Pointer(dataDirW)), options, h)
			return r
		})
		if hrFailed(hr) {
			onDone(0, hrError("CreateWebViewEnvironmentWithOptionsInternal", hr))
		}
	}

	startCreate(true, func(env uintptr, err error) {
		if err != nil && len(schemes) == 0 && args != "" {
			// Fallback without custom options on runtimes rejecting options.
			startCreate(false, finish)
			return
		}
		finish(env, err)
	})
}
