//go:build linux && !android && (amd64 || arm64)

package engine

import (
	"runtime"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// glibRuntime owns a single dedicated OS thread pumping GLib's default
// GMainContext + GMainLoop for all Linux WPE WebKit instances. All GLib/GObject
// and WPE WebKit calls marshal onto this thread via invokeOnGLib or postOnGLib
// so Etch's Wayland wlx epoll loop is never blocked or conflicted with.
type glibRuntime struct {
	lib     *wpeLib
	ctx     uintptr
	loop    uintptr
	glibTID atomic.Int32
	started atomic.Bool

	// Go FIFO queue woken via a single compile-time c0 GSourceFunc callback.
	mu      sync.Mutex
	queue   []func()
	pending bool

	// Shared headless WPEDisplay connected once on the GLib thread.
	display     uintptr
	eglDisplay  uintptr
	displayOnce bool
	displayErr  error
	eglReadback eglReadbackState
}

var (
	glibRTOnce   sync.Once
	glibRTInst   *glibRuntime
	glibRTErr    error
	glibRTActive atomic.Pointer[glibRuntime]
)

// Compile-time GSourceFunc C->Go trampoline for g_main_context_invoke_full.
//
//c0:callback conv=c target=wpeGLibInvokeCBImpl targets=linux/amd64,linux/arm64
type wpeGLibInvokeCB func(userData uintptr) int32 //nolint:unused // consumed by c0 codegen

func wpeGLibInvokeCBImpl(_ uintptr) int32 {
	if rt := glibRTActive.Load(); rt != nil {
		rt.drainQueue()
	}
	return 0 // G_SOURCE_REMOVE
}

func getGLibRuntime() (*glibRuntime, error) {
	glibRTOnce.Do(func() {
		lib, err := loadWPE()
		if err != nil {
			glibRTErr = err
			return
		}
		rt := &glibRuntime{lib: lib}
		rt.start()
		glibRTInst = rt
	})
	return glibRTInst, glibRTErr
}

func (rt *glibRuntime) start() {
	glibRTActive.Store(rt)
	ready := make(chan struct{})

	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		rt.glibTID.Store(int32(unix.Gettid()))

		ctx := gMainContextDefault()
		gMainContextAcquire(ctx)
		loop := gMainLoopNew(ctx, 0)

		rt.ctx = ctx
		rt.loop = loop
		rt.started.Store(true)
		close(ready)

		gMainLoopRun(loop)
		gMainLoopUnref(loop)
		gMainContextRelease(ctx)
	}()

	<-ready
}

func (rt *glibRuntime) isOnGLibThread() bool {
	tid := rt.glibTID.Load()
	return tid != 0 && int32(unix.Gettid()) == tid
}

func (rt *glibRuntime) drainQueue() {
	for {
		rt.mu.Lock()
		if len(rt.queue) == 0 {
			rt.pending = false
			rt.mu.Unlock()
			return
		}
		batch := rt.queue
		rt.queue = nil
		rt.mu.Unlock()

		for _, fn := range batch {
			if fn != nil {
				fn()
			}
		}
	}
}

// postOnGLib enqueues fn to run asynchronously on the dedicated GLib thread.
func (rt *glibRuntime) postOnGLib(fn func()) {
	if rt == nil || fn == nil || !rt.started.Load() {
		return
	}
	rt.mu.Lock()
	rt.queue = append(rt.queue, fn)
	needWake := !rt.pending
	rt.pending = true
	rt.mu.Unlock()

	if needWake {
		// G_PRIORITY_DEFAULT = 0
		gMainContextInvokeFull(rt.ctx, 0, wpeGLibInvokeCBAddr(), 0, 0)
	}
}

// invokeOnGLib runs fn synchronously on the dedicated GLib thread.
// If already executing on the GLib OS thread, fn runs inline to avoid deadlock.
func (rt *glibRuntime) invokeOnGLib(fn func()) {
	if rt == nil || fn == nil || !rt.started.Load() {
		return
	}
	if rt.isOnGLibThread() {
		fn()
		return
	}
	done := make(chan struct{})
	rt.postOnGLib(func() {
		defer close(done)
		fn()
	})
	<-done
}

// ensureDisplay connects the shared headless WPEDisplay on the GLib thread.
// Must be called on the GLib thread.
func (rt *glibRuntime) ensureDisplay() (uintptr, error) {
	if rt.displayOnce {
		return rt.display, rt.displayErr
	}
	rt.displayOnce = true

	disp := wpeDisplayHeadlessNew()
	if disp == 0 {
		rt.displayErr = errWPEHeadless("wpe_display_headless_new returned NULL")
		return 0, rt.displayErr
	}
	var gerr *gError
	if wpeDisplayConnect(disp, &gerr) == 0 {
		err := consumeGError(gerr)
		gObjectUnref(disp)
		if err == nil {
			err = errWPEHeadless("wpe_display_connect failed")
		}
		rt.displayErr = err
		return 0, err
	}
	wpeDisplaySetPrimary(disp)
	var eglErr *gError
	edpy := wpeDisplayGetEGLDisplay(disp, &eglErr)
	if eglErr != nil {
		_ = consumeGError(eglErr)
	}
	rt.display = disp
	rt.eglDisplay = edpy
	return disp, nil
}

type wpeErrString string

func (e wpeErrString) Error() string { return "etch-webview: wpe: " + string(e) }

func errWPEHeadless(msg string) error { return wpeErrString(msg) }

// handleRegistry maps opaque uintptr tokens passed through C user_data pointers
// back to Go values without leaking Go pointers across the FFI boundary.
type handleRegistry[T any] struct {
	mu   sync.RWMutex
	next uintptr
	m    map[uintptr]T
}

func newHandleRegistry[T any]() *handleRegistry[T] {
	return &handleRegistry[T]{
		m: make(map[uintptr]T),
	}
}

func (r *handleRegistry[T]) Add(v T) uintptr {
	r.mu.Lock()
	r.next++
	if r.next == 0 {
		r.next = 1
	}
	id := r.next
	r.m[id] = v
	r.mu.Unlock()
	return id
}

func (r *handleRegistry[T]) Get(id uintptr) (T, bool) {
	r.mu.RLock()
	v, ok := r.m[id]
	r.mu.RUnlock()
	return v, ok
}

func (r *handleRegistry[T]) Take(id uintptr) (T, bool) {
	r.mu.Lock()
	v, ok := r.m[id]
	if ok {
		delete(r.m, id)
	}
	r.mu.Unlock()
	return v, ok
}

func (r *handleRegistry[T]) Delete(id uintptr) {
	r.mu.Lock()
	delete(r.m, id)
	r.mu.Unlock()
}
