//go:build darwin && !ios

package engine

import (
	"crypto/sha1"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"structs"
	"sync"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"

	"ekesti.dev/etch-webview/protocol"
)

type darwinID = objc.ID

// CoreGraphics geometry mirrors for 64-bit macOS (arm64 and amd64).
type darwinPoint struct {
	_ structs.HostLayout
	X float64
	Y float64
}

type darwinSize struct {
	_      structs.HostLayout
	Width  float64
	Height float64
}

type darwinRect struct {
	_      structs.HostLayout
	Origin darwinPoint
	Size   darwinSize
}

type darwinObjCSuper struct {
	_          structs.HostLayout
	receiver   darwinID
	superClass darwinID
}

var (
	darwinLoadOnce sync.Once
	darwinLoadErr  error

	darwinLibObjC       uintptr
	darwinLibFoundation uintptr
	darwinLibCF         uintptr
	darwinLibAppKit     uintptr
	darwinLibWebKit     uintptr

	darwinMsgSendAddr      uintptr
	darwinMsgSendStretAddr uintptr
	darwinMsgSendSuperAddr uintptr
	darwinPoolPushAddr     uintptr
	darwinPoolPopAddr      uintptr
	darwinPthreadMainAddr  uintptr

	// Typed objc_msgSend wrappers for floating-point and struct signatures.
	darwinMsgRect       func(obj darwinID, sel objc.SEL) darwinRect
	darwinMsgSetRect    func(obj darwinID, sel objc.SEL, r darwinRect)
	darwinMsgFloat      func(obj darwinID, sel objc.SEL) float64
	darwinMsgSetFloat   func(obj darwinID, sel objc.SEL, v float64)
	darwinMsgColor      func(cls darwinID, sel objc.SEL, r, g, b, a float64) darwinID
	darwinMsgInitRectID func(obj darwinID, sel objc.SEL, r darwinRect, a darwinID) darwinID
	darwinMsgDateSince  func(cls darwinID, sel objc.SEL, seconds float64) darwinID

	// CoreFoundation helpers for exact Objective-C -> JSON type discrimination.
	darwinCFGetTypeID        func(cf uintptr) uintptr
	darwinCFBooleanGetTypeID func() uintptr
	darwinCFBooleanGetValue  func(cf uintptr) bool
	darwinCFNumberIsFloat    func(cf uintptr) bool
	darwinCFBoolTypeID       uintptr
)

// ensureDarwinLoaded dynamically loads libobjc, Foundation, CoreFoundation,
// AppKit, and WebKit via purego (zero CGo) and resolves all runtime symbols.
func ensureDarwinLoaded() error {
	darwinLoadOnce.Do(func() {
		var err error
		if darwinLibObjC, err = purego.Dlopen("/usr/lib/libobjc.A.dylib", purego.RTLD_GLOBAL|purego.RTLD_NOW); err != nil {
			darwinLoadErr = fmt.Errorf("%w: load libobjc: %v", protocol.ErrRuntimeUnavailable, err)
			return
		}
		if darwinLibFoundation, err = purego.Dlopen("/System/Library/Frameworks/Foundation.framework/Foundation", purego.RTLD_GLOBAL|purego.RTLD_NOW); err != nil {
			darwinLoadErr = fmt.Errorf("%w: load Foundation: %v", protocol.ErrRuntimeUnavailable, err)
			return
		}
		if darwinLibCF, err = purego.Dlopen("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation", purego.RTLD_GLOBAL|purego.RTLD_NOW); err != nil {
			darwinLoadErr = fmt.Errorf("%w: load CoreFoundation: %v", protocol.ErrRuntimeUnavailable, err)
			return
		}
		if darwinLibAppKit, err = purego.Dlopen("/System/Library/Frameworks/AppKit.framework/AppKit", purego.RTLD_GLOBAL|purego.RTLD_NOW); err != nil {
			darwinLoadErr = fmt.Errorf("%w: load AppKit: %v", protocol.ErrRuntimeUnavailable, err)
			return
		}
		if darwinLibWebKit, err = purego.Dlopen("/System/Library/Frameworks/WebKit.framework/WebKit", purego.RTLD_GLOBAL|purego.RTLD_NOW); err != nil {
			darwinLoadErr = fmt.Errorf("%w: load WebKit: %v", protocol.ErrRuntimeUnavailable, err)
			return
		}
		if objc.GetClass("WKWebView") == 0 {
			darwinLoadErr = fmt.Errorf("%w: WKWebView class unavailable", protocol.ErrRuntimeUnavailable)
			return
		}

		if darwinMsgSendAddr, err = purego.Dlsym(darwinLibObjC, "objc_msgSend"); err != nil {
			darwinLoadErr = fmt.Errorf("%w: dlsym objc_msgSend: %v", protocol.ErrRuntimeUnavailable, err)
			return
		}
		darwinMsgSendStretAddr = darwinMsgSendAddr
		if runtime.GOARCH == "amd64" {
			if darwinMsgSendStretAddr, err = purego.Dlsym(darwinLibObjC, "objc_msgSend_stret"); err != nil {
				darwinLoadErr = fmt.Errorf("%w: dlsym objc_msgSend_stret: %v", protocol.ErrRuntimeUnavailable, err)
				return
			}
		}
		if darwinMsgSendSuperAddr, err = purego.Dlsym(darwinLibObjC, "objc_msgSendSuper"); err != nil {
			darwinLoadErr = fmt.Errorf("%w: dlsym objc_msgSendSuper: %v", protocol.ErrRuntimeUnavailable, err)
			return
		}
		if darwinPoolPushAddr, err = purego.Dlsym(darwinLibObjC, "objc_autoreleasePoolPush"); err != nil {
			darwinLoadErr = fmt.Errorf("%w: dlsym objc_autoreleasePoolPush: %v", protocol.ErrRuntimeUnavailable, err)
			return
		}
		if darwinPoolPopAddr, err = purego.Dlsym(darwinLibObjC, "objc_autoreleasePoolPop"); err != nil {
			darwinLoadErr = fmt.Errorf("%w: dlsym objc_autoreleasePoolPop: %v", protocol.ErrRuntimeUnavailable, err)
			return
		}
		if darwinPthreadMainAddr, err = purego.Dlsym(purego.RTLD_DEFAULT, "pthread_main_np"); err != nil {
			darwinLoadErr = fmt.Errorf("%w: dlsym pthread_main_np: %v", protocol.ErrRuntimeUnavailable, err)
			return
		}

		purego.RegisterFunc(&darwinMsgRect, darwinMsgSendStretAddr)
		purego.RegisterFunc(&darwinMsgSetRect, darwinMsgSendAddr)
		purego.RegisterFunc(&darwinMsgFloat, darwinMsgSendAddr)
		purego.RegisterFunc(&darwinMsgSetFloat, darwinMsgSendAddr)
		purego.RegisterFunc(&darwinMsgColor, darwinMsgSendAddr)
		purego.RegisterFunc(&darwinMsgInitRectID, darwinMsgSendAddr)
		purego.RegisterFunc(&darwinMsgDateSince, darwinMsgSendAddr)

		purego.RegisterLibFunc(&darwinCFGetTypeID, darwinLibCF, "CFGetTypeID")
		purego.RegisterLibFunc(&darwinCFBooleanGetTypeID, darwinLibCF, "CFBooleanGetTypeID")
		purego.RegisterLibFunc(&darwinCFBooleanGetValue, darwinLibCF, "CFBooleanGetValue")
		purego.RegisterLibFunc(&darwinCFNumberIsFloat, darwinLibCF, "CFNumberIsFloatType")
		darwinCFBoolTypeID = darwinCFBooleanGetTypeID()
	})
	return darwinLoadErr
}

var (
	darwinCacheMu    sync.RWMutex
	darwinSelCache   = map[string]objc.SEL{}
	darwinClsCache   = map[string]darwinID{}
	darwinSuperCache = map[string]darwinID{}
)

func darwinSel(name string) objc.SEL {
	darwinCacheMu.RLock()
	s, ok := darwinSelCache[name]
	darwinCacheMu.RUnlock()
	if ok {
		return s
	}
	s = objc.RegisterName(name)
	darwinCacheMu.Lock()
	darwinSelCache[name] = s
	darwinCacheMu.Unlock()
	return s
}

func darwinClass(name string) darwinID {
	darwinCacheMu.RLock()
	c, ok := darwinClsCache[name]
	darwinCacheMu.RUnlock()
	if ok {
		return c
	}
	c = darwinID(objc.GetClass(name))
	if c == 0 {
		panic("etch-webview/darwin: Objective-C class " + name + " not found")
	}
	darwinCacheMu.Lock()
	darwinClsCache[name] = c
	darwinCacheMu.Unlock()
	return c
}

func darwinSuperclass(name string) darwinID {
	darwinCacheMu.RLock()
	c, ok := darwinSuperCache[name]
	darwinCacheMu.RUnlock()
	if ok {
		return c
	}
	c = darwinID(objc.Class(darwinClass(name)).SuperClass())
	darwinCacheMu.Lock()
	darwinSuperCache[name] = c
	darwinCacheMu.Unlock()
	return c
}

func darwinRegisterClass(name, super string, protocols []string, methods []objc.MethodDef) (darwinID, error) {
	if existing := objc.GetClass(name); existing != 0 {
		darwinCacheMu.Lock()
		darwinClsCache[name] = darwinID(existing)
		darwinCacheMu.Unlock()
		return darwinID(existing), nil
	}
	superCls := objc.GetClass(super)
	if superCls == 0 {
		return 0, fmt.Errorf("etch-webview/darwin: superclass %q not found", super)
	}
	var ps []*objc.Protocol
	for _, p := range protocols {
		if proto := objc.GetProtocol(p); proto != nil {
			ps = append(ps, proto)
		}
	}
	c, err := objc.RegisterClass(name, superCls, ps, nil, methods)
	if err != nil {
		// Handle benign race if already registered.
		if existing := objc.GetClass(name); existing != 0 {
			darwinCacheMu.Lock()
			darwinClsCache[name] = darwinID(existing)
			darwinCacheMu.Unlock()
			return darwinID(existing), nil
		}
		return 0, fmt.Errorf("etch-webview/darwin: register class %q: %w", name, err)
	}
	darwinCacheMu.Lock()
	darwinClsCache[name] = darwinID(c)
	darwinCacheMu.Unlock()
	return darwinID(c), nil
}

func darwinMethod(selector string, fn any) objc.MethodDef {
	return objc.MethodDef{Cmd: darwinSel(selector), Fn: fn}
}

//go:uintptrescapes
func darwinSend(obj darwinID, selector string, args ...uintptr) darwinID {
	return darwinSendSel(obj, darwinSel(selector), args...)
}

//go:uintptrescapes
func darwinSendSel(obj darwinID, s objc.SEL, args ...uintptr) darwinID {
	if obj == 0 {
		return 0
	}
	var a [12]uintptr
	a[0], a[1] = uintptr(obj), uintptr(s)
	n := copy(a[2:], args)
	r, _, _ := purego.SyscallN(darwinMsgSendAddr, a[:n+2]...)
	return darwinID(r)
}

//go:uintptrescapes
func darwinSendBool(obj darwinID, selector string, args ...uintptr) bool {
	return byte(darwinSend(obj, selector, args...)) != 0
}

//go:uintptrescapes
func darwinSendInt(obj darwinID, selector string, args ...uintptr) int {
	return int(darwinSend(obj, selector, args...))
}

//go:uintptrescapes
func darwinSendSuper(self darwinID, className string, s objc.SEL, args ...uintptr) darwinID {
	var pin runtime.Pinner
	defer pin.Unpin()
	sup := &darwinObjCSuper{
		receiver:   self,
		superClass: darwinSuperclass(className),
	}
	pin.Pin(sup)
	var a [10]uintptr
	a[0], a[1] = uintptr(unsafe.Pointer(sup)), uintptr(s)
	n := copy(a[2:], args)
	r, _, _ := purego.SyscallN(darwinMsgSendSuperAddr, a[:n+2]...)
	return darwinID(r)
}

func darwinRespondsTo(obj darwinID, selector string) bool {
	return obj != 0 && darwinSendBool(obj, "respondsToSelector:", uintptr(darwinSel(selector)))
}

func darwinBoolArg(b bool) uintptr {
	if b {
		return 1
	}
	return 0
}

func darwinRetain(obj darwinID) darwinID {
	if obj == 0 {
		return 0
	}
	return darwinSend(obj, "retain")
}

func darwinRelease(obj darwinID) {
	if obj != 0 {
		darwinSend(obj, "release")
	}
}

func darwinAutorelease(obj darwinID) darwinID {
	if obj == 0 {
		return 0
	}
	return darwinSend(obj, "autorelease")
}

func darwinAlloc(className string) darwinID {
	return darwinSend(darwinSend(darwinClass(className), "alloc"), "init")
}

func darwinIsMainThread() bool {
	if darwinPthreadMainAddr == 0 {
		return false
	}
	r, _, _ := purego.SyscallN(darwinPthreadMainAddr)
	return int32(r) != 0
}

// darwinWithPool executes fn inside an Objective-C autorelease pool pinned to
// the current OS thread (pools must be popped on the thread that pushed them).
func darwinWithPool(fn func()) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool, _, _ := purego.SyscallN(darwinPoolPushAddr)
	defer purego.SyscallN(darwinPoolPopAddr, pool)
	fn()
}

// darwinRunMainLoopSlice briefly spins the current thread's NSRunLoop in
// NSDefaultRunLoopMode so WebKit completion handlers can fire when an async
// Page method (EvalResult, CapturePNG, ClearBrowsingData) is awaited on the
// macOS main thread.
func darwinRunMainLoopSlice(d time.Duration) {
	darwinWithPool(func() {
		rl := darwinSend(darwinClass("NSRunLoop"), "currentRunLoop")
		until := darwinMsgDateSince(darwinClass("NSDate"), darwinSel("dateWithTimeIntervalSinceNow:"), d.Seconds())
		darwinSend(rl, "runMode:beforeDate:", uintptr(darwinNSString("kCFRunLoopDefaultMode")), uintptr(until))
	})
}

const darwinUTF8Encoding = 4 // NSUTF8StringEncoding

func darwinNSString(s string) darwinID {
	var ptr unsafe.Pointer
	if len(s) > 0 {
		ptr = unsafe.Pointer(unsafe.StringData(s))
	}
	str := darwinSend(darwinSend(darwinClass("NSString"), "alloc"), "initWithBytes:length:encoding:",
		uintptr(ptr), uintptr(len(s)), darwinUTF8Encoding)
	runtime.KeepAlive(s)
	return darwinAutorelease(str)
}

func darwinGoString(str darwinID) string {
	if str == 0 {
		return ""
	}
	p := darwinSend(str, "UTF8String")
	if p == 0 {
		return ""
	}
	n := darwinSendInt(str, "lengthOfBytesUsingEncoding:", darwinUTF8Encoding)
	if n <= 0 {
		return ""
	}
	return string(unsafe.Slice(*(**byte)(unsafe.Pointer(&p)), n))
}

func darwinNSData(b []byte) darwinID {
	var p unsafe.Pointer
	if len(b) > 0 {
		p = unsafe.Pointer(&b[0])
	}
	d := darwinSend(darwinClass("NSData"), "dataWithBytes:length:", uintptr(p), uintptr(len(b)))
	runtime.KeepAlive(b)
	return d
}

func darwinGoBytes(data darwinID) []byte {
	if data == 0 {
		return nil
	}
	n := darwinSendInt(data, "length")
	if n <= 0 {
		return []byte{}
	}
	p := darwinSend(data, "bytes")
	if p == 0 {
		return []byte{}
	}
	return append([]byte(nil), unsafe.Slice(*(**byte)(unsafe.Pointer(&p)), n)...)
}

func darwinNSURL(s string) darwinID {
	if s == "" {
		return 0
	}
	return darwinSend(darwinClass("NSURL"), "URLWithString:", uintptr(darwinNSString(s)))
}

func darwinNSBool(v bool) darwinID {
	return darwinSend(darwinClass("NSNumber"), "numberWithBool:", darwinBoolArg(v))
}

func darwinNSColor(c protocol.Color) darwinID {
	if c.A == 0 {
		return darwinSend(darwinClass("NSColor"), "clearColor")
	}
	r, g, b, a := c.RGBA64()
	return darwinMsgColor(darwinClass("NSColor"), darwinSel("colorWithSRGBRed:green:blue:alpha:"), r, g, b, a)
}

func darwinArrayItems(arr darwinID) []darwinID {
	if arr == 0 {
		return nil
	}
	n := darwinSendInt(arr, "count")
	if n <= 0 {
		return nil
	}
	out := make([]darwinID, n)
	for i := range n {
		out[i] = darwinSend(arr, "objectAtIndex:", uintptr(i))
	}
	return out
}

// darwinCallBlock invokes an Objective-C completion/decision block received
// from WebKit (arm64 and amd64 Apple Block ABI: lit[2] is the invoke pointer).
//
//go:uintptrescapes
func darwinCallBlock(block uintptr, args ...uintptr) {
	if block == 0 {
		return
	}
	lit := *(**[3]uintptr)(unsafe.Pointer(&block))
	var a [8]uintptr
	a[0] = block
	n := copy(a[1:], args)
	purego.SyscallN(lit[2], a[:n+1]...)
}

func darwinNewBlock(fn any) objc.Block {
	return objc.NewBlock(fn)
}

// darwinNSErrorToGo converts an NSError into a Go error, preserving WebKit's
// WKJavaScriptExceptionMessage as *protocol.EvalError when present.
func darwinNSErrorToGo(err darwinID) error {
	if err == 0 {
		return nil
	}
	info := darwinSend(err, "userInfo")
	if info != 0 {
		if msg := darwinSend(info, "objectForKey:", uintptr(darwinNSString("WKJavaScriptExceptionMessage"))); msg != 0 {
			return &protocol.EvalError{Message: darwinGoString(msg)}
		}
	}
	desc := darwinGoString(darwinSend(err, "localizedDescription"))
	if desc == "" {
		desc = "unknown WebKit error"
	}
	return errors.New(desc)
}

// darwinIsWKUnsupportedResultError reports whether err is
// WKErrorDomain / WKErrorJavaScriptResultTypeIsUnsupported (code 5).
func darwinIsWKUnsupportedResultError(err darwinID) bool {
	if err == 0 {
		return false
	}
	return darwinGoString(darwinSend(err, "domain")) == "WKErrorDomain" && darwinSendInt(err, "code") == 5
}

// darwinIsJSSyntaxError reports whether err is a JavaScript SyntaxError from
// WebKit (WKErrorDomain / WKErrorJavaScriptExceptionOccurred code 4).
func darwinIsJSSyntaxError(err darwinID) bool {
	if err == 0 {
		return false
	}
	if darwinGoString(darwinSend(err, "domain")) != "WKErrorDomain" || darwinSendInt(err, "code") != 4 {
		return false
	}
	info := darwinSend(err, "userInfo")
	if info == 0 {
		return false
	}
	msg := darwinGoString(darwinSend(info, "objectForKey:", uintptr(darwinNSString("WKJavaScriptExceptionMessage"))))
	return strings.Contains(msg, "SyntaxError")
}

// darwinSecurityOrigin converts a WKSecurityOrigin into a normalized RFC 6454
// origin string ("null" for opaque origins such as inline LoadHTML with empty BaseURL).
func darwinSecurityOrigin(origin darwinID) string {
	if origin == 0 {
		return protocol.OpaqueOrigin
	}
	proto := strings.TrimSpace(darwinGoString(darwinSend(origin, "protocol")))
	host := strings.TrimSpace(darwinGoString(darwinSend(origin, "host")))
	if proto == "" || host == "" {
		return protocol.OpaqueOrigin
	}
	raw := proto + "://" + host
	if port := darwinSendInt(origin, "port"); port > 0 {
		raw += ":" + strconv.Itoa(port)
	}
	return protocol.NormalizeOrigin(raw)
}

// darwinObjCToJSON converts a Foundation object returned by WKWebView's
// evaluateJavaScript:completionHandler: into a JSON-encoded string without
// risking NSJSONSerialization exceptions on NaN/Infinity/NSDate values.
func darwinObjCToJSON(obj darwinID) (string, error) {
	v := darwinObjCToGo(obj, 0)
	raw, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("%w: encode js result: %v", protocol.ErrEvalFailed, err)
	}
	return string(raw), nil
}

func darwinObjCToGo(obj darwinID, depth int) any {
	if obj == 0 || depth > 64 {
		return nil
	}
	if darwinSendBool(obj, "isKindOfClass:", uintptr(darwinClass("NSNull"))) {
		return nil
	}
	if darwinCFGetTypeID(uintptr(obj)) == darwinCFBoolTypeID {
		return darwinCFBooleanGetValue(uintptr(obj))
	}
	if darwinSendBool(obj, "isKindOfClass:", uintptr(darwinClass("NSNumber"))) {
		if darwinCFNumberIsFloat(uintptr(obj)) {
			f := darwinMsgFloat(obj, darwinSel("doubleValue"))
			if math.IsNaN(f) || math.IsInf(f, 0) {
				return nil
			}
			return f
		}
		return int64(darwinSend(obj, "longLongValue"))
	}
	if darwinSendBool(obj, "isKindOfClass:", uintptr(darwinClass("NSString"))) {
		return darwinGoString(obj)
	}
	if darwinSendBool(obj, "isKindOfClass:", uintptr(darwinClass("NSDate"))) {
		sec := darwinMsgFloat(obj, darwinSel("timeIntervalSince1970"))
		if math.IsNaN(sec) || math.IsInf(sec, 0) {
			return nil
		}
		whole, frac := math.Modf(sec)
		return time.Unix(int64(whole), int64(frac*1e9)).UTC().Format(time.RFC3339Nano)
	}
	if darwinSendBool(obj, "isKindOfClass:", uintptr(darwinClass("NSArray"))) {
		items := darwinArrayItems(obj)
		out := make([]any, len(items))
		for i, item := range items {
			out[i] = darwinObjCToGo(item, depth+1)
		}
		return out
	}
	if darwinSendBool(obj, "isKindOfClass:", uintptr(darwinClass("NSDictionary"))) {
		keys := darwinArrayItems(darwinSend(obj, "allKeys"))
		out := make(map[string]any, len(keys))
		for _, k := range keys {
			var ks string
			if darwinSendBool(k, "isKindOfClass:", uintptr(darwinClass("NSString"))) {
				ks = darwinGoString(k)
			} else {
				ks = darwinGoString(darwinSend(k, "description"))
			}
			out[ks] = darwinObjCToGo(darwinSend(obj, "objectForKey:", uintptr(k)), depth+1)
		}
		return out
	}
	return darwinGoString(darwinSend(obj, "description"))
}

// darwinPNGFromNSImage encodes an NSImage (from WKWebView takeSnapshotWithConfiguration:)
// into PNG bytes via NSBitmapImageRep (preserving alpha transparency).
func darwinPNGFromNSImage(img darwinID) ([]byte, error) {
	if img == 0 {
		return nil, errors.New("etch-webview/darwin: snapshot returned nil image")
	}
	tiff := darwinSend(img, "TIFFRepresentation")
	if tiff == 0 {
		return nil, errors.New("etch-webview/darwin: snapshot TIFFRepresentation failed")
	}
	rep := darwinSend(darwinClass("NSBitmapImageRep"), "imageRepWithData:", uintptr(tiff))
	if rep == 0 {
		return nil, errors.New("etch-webview/darwin: snapshot NSBitmapImageRep creation failed")
	}
	const nsBitmapImageFileTypePNG = 4
	props := darwinSend(darwinClass("NSDictionary"), "dictionary")
	data := darwinSend(rep, "representationUsingType:properties:", nsBitmapImageFileTypePNG, uintptr(props))
	if data == 0 {
		return nil, errors.New("etch-webview/darwin: PNG encoding failed")
	}
	out := darwinGoBytes(data)
	if len(out) == 0 {
		return nil, errors.New("etch-webview/darwin: PNG encoding produced empty output")
	}
	return out, nil
}

// darwinWebKitVersion queries WebKit.framework's bundle version string.
func darwinWebKitVersion() string {
	var ver string
	darwinWithPool(func() {
		bundle := darwinSend(darwinClass("NSBundle"), "bundleForClass:", uintptr(darwinClass("WKWebView")))
		if bundle == 0 {
			return
		}
		ver = darwinGoString(darwinSend(bundle, "objectForInfoDictionaryKey:", uintptr(darwinNSString("CFBundleShortVersionString"))))
		if ver == "" {
			ver = darwinGoString(darwinSend(bundle, "objectForInfoDictionaryKey:", uintptr(darwinNSString("CFBundleVersion"))))
		}
	})
	return ver
}

// darwinIsDarkAppearance reports whether view (or NSApp) currently resolves to
// a dark macOS appearance (NSAppearanceNameDarkAqua / VibrantDark / AccessibilityDark*).
func darwinIsDarkAppearance(view darwinID) bool {
	var appearance darwinID
	if view != 0 && darwinRespondsTo(view, "effectiveAppearance") {
		appearance = darwinSend(view, "effectiveAppearance")
	}
	if appearance == 0 {
		app := darwinSend(darwinClass("NSApplication"), "sharedApplication")
		if app != 0 && darwinRespondsTo(app, "effectiveAppearance") {
			appearance = darwinSend(app, "effectiveAppearance")
		}
	}
	if appearance == 0 {
		return false
	}
	name := darwinGoString(darwinSend(appearance, "name"))
	return strings.Contains(name, "Dark")
}

// darwinDataDirNamespace is a fixed RFC 4122 UUID namespace for mapping
// Options.DataDir paths to deterministic WKWebsiteDataStore identifiers on macOS 14+.
var darwinDataDirNamespace = [16]byte{
	0x6b, 0xa7, 0xb8, 0x10, 0x9d, 0xad, 0x11, 0xd1,
	0x80, 0xb4, 0x00, 0xc0, 0x4f, 0xd4, 0x30, 0xc8,
}

func darwinDataDirUUID(dir string) string {
	cleaned := strings.TrimSpace(dir)
	if abs, err := filepath.Abs(cleaned); err == nil {
		cleaned = abs
	}
	cleaned = filepath.Clean(cleaned)
	h := sha1.New()
	_, _ = h.Write(darwinDataDirNamespace[:])
	_, _ = h.Write([]byte("etch-webview:" + cleaned))
	sum := h.Sum(nil)
	sum[6] = (sum[6] & 0x0f) | 0x50 // version 5
	sum[8] = (sum[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}
