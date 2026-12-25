//go:build darwin && !ios

package engine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego/objc"

	"ekesti.dev/etch"
	"ekesti.dev/etch-webview/protocol"
)

var (
	darwinClassesOnce         sync.Once
	darwinClassesErr          error
	darwinSharedSchemeHandler darwinID

	darwinRegistryMu      sync.RWMutex
	darwinViewsByWeb      = map[darwinID]*darwinBackend{}
	darwinViewsByDelegate = map[darwinID]*darwinBackend{}
	darwinSchemeTasks     = map[darwinID]*darwinSchemeTask{}
)

func darwinRegisterBackend(web, delegate darwinID, b *darwinBackend) {
	darwinRegistryMu.Lock()
	darwinViewsByWeb[web] = b
	darwinViewsByDelegate[delegate] = b
	darwinRegistryMu.Unlock()
}

func darwinUnregisterBackend(web, delegate darwinID) {
	darwinRegistryMu.Lock()
	delete(darwinViewsByWeb, web)
	delete(darwinViewsByDelegate, delegate)
	darwinRegistryMu.Unlock()
}

func darwinLookupByWeb(web darwinID) *darwinBackend {
	darwinRegistryMu.RLock()
	b := darwinViewsByWeb[web]
	darwinRegistryMu.RUnlock()
	if b == nil || b.IsClosed() {
		return nil
	}
	return b
}

func darwinLookupByDelegate(delegate darwinID) *darwinBackend {
	darwinRegistryMu.RLock()
	b := darwinViewsByDelegate[delegate]
	darwinRegistryMu.RUnlock()
	if b == nil || b.IsClosed() {
		return nil
	}
	return b
}

// ensureDarwinClasses idempotently registers EtchWKWebView, EtchWKDelegate,
// and EtchWKSchemeHandler with the Objective-C runtime.
func ensureDarwinClasses() error {
	if err := ensureDarwinLoaded(); err != nil {
		return err
	}
	darwinClassesOnce.Do(func() {
		if _, err := darwinRegisterClass("EtchWKWebView", "WKWebView", nil, []objc.MethodDef{
			darwinMethod("acceptsFirstMouse:", func(self darwinID, _ objc.SEL, ev darwinID) bool {
				return true
			}),
			darwinMethod("scrollWheel:", func(self darwinID, cmd objc.SEL, ev darwinID) {
				if b := darwinLookupByWeb(self); b != nil && b.scrollToContainer {
					if surf := darwinFindEnclosingSurface(self); surf != 0 {
						darwinSend(surf, "scrollWheel:", uintptr(ev))
						return
					}
					if next := darwinSend(self, "nextResponder"); next != 0 {
						darwinSend(next, "scrollWheel:", uintptr(ev))
						return
					}
					return
				}
				darwinSendSuper(self, "EtchWKWebView", cmd, uintptr(ev))
			}),
			// Etch resizes embedded views frame-by-frame during window resize;
			// suppressing WKWebView's live-resize notification prevents WebKit
			// from flashing stale scrollers at the pre-resize width.
			darwinMethod("viewWillStartLiveResize", func(self darwinID, cmd objc.SEL) {
				if darwinLookupByWeb(self) == nil {
					darwinSendSuper(self, "EtchWKWebView", cmd)
				}
			}),
			darwinMethod("viewDidEndLiveResize", func(self darwinID, cmd objc.SEL) {
				if darwinLookupByWeb(self) == nil {
					darwinSendSuper(self, "EtchWKWebView", cmd)
				}
			}),
			// Etch's leaveEmbeddedView sends a synthetic NSEventTypeMouseExited
			// (trackingArea == nil, location far outside the view) directly to
			// WKWebView when an Etch Cover/popover intercepts the pointer or
			// appears over a stationary cursor. On modern macOS WebKit, WKWebView
			// inherits NSResponder's no-op mouseExited: and routes tracking-area
			// events through an internal WKMouseTrackingObserver that drops exits
			// once a sibling overlay owns hitTest:. Forwarding synthetic exits to
			// _simulateMouseExit: invokes WebViewImpl::mouseExited directly so
			// WebKit clears CSS :hover and fires JS mouseleave/pointerout cleanly.
			darwinMethod("mouseExited:", func(self darwinID, cmd objc.SEL, ev darwinID) {
				const nsEventTypeMouseExited = 9
				if ev != 0 && darwinSendInt(ev, "type") == nsEventTypeMouseExited && darwinSend(ev, "trackingArea") == 0 && darwinRespondsTo(self, "_simulateMouseExit:") {
					darwinSend(self, "_simulateMouseExit:", uintptr(ev))
					return
				}
				darwinSendSuper(self, "EtchWKWebView", cmd, uintptr(ev))
			}),
		}); err != nil {
			darwinClassesErr = err
			return
		}

		if _, err := darwinRegisterClass("EtchWKDelegate", "NSObject",
			[]string{"WKNavigationDelegate", "WKUIDelegate", "WKScriptMessageHandler"},
			[]objc.MethodDef{
				// KVO: title, URL, loading, canGoBack, canGoForward, effectiveAppearance.
				darwinMethod("observeValueForKeyPath:ofObject:change:context:", func(self darwinID, _ objc.SEL, keyPath, object, change darwinID, ctx uintptr) {
					b := darwinLookupByDelegate(self)
					if b == nil {
						return
					}
					darwinWithPool(func() {
						switch darwinGoString(keyPath) {
						case "title":
							title := darwinGoString(darwinSend(b.web, "title"))
							if b.setTitle(title) && b.cb.OnTitleChanged != nil {
								b.cb.OnTitleChanged(title)
							}
						case "URL":
							u := darwinGoString(darwinSend(darwinSend(b.web, "URL"), "absoluteString"))
							if b.setURL(u) && b.cb.OnURLChanged != nil {
								b.cb.OnURLChanged(u)
							}
						case "loading":
							b.loading.Store(darwinSendBool(b.web, "isLoading"))
						case "canGoBack":
							b.canGoBack.Store(darwinSendBool(b.web, "canGoBack"))
						case "canGoForward":
							b.canGoForward.Store(darwinSendBool(b.web, "canGoForward"))
						case "effectiveAppearance":
							if b.hasAdaptiveBackground() {
								b.applyBackgroundOnMain()
							}
						}
					})
				}),

				// WKScriptMessageHandler: JS -> Go bridge messages on window.webkit.messageHandlers.etch.
				darwinMethod("userContentController:didReceiveScriptMessage:", func(self darwinID, _ objc.SEL, ucc, msg darwinID) {
					b := darwinLookupByDelegate(self)
					if b == nil || b.cb.OnMessage == nil {
						return
					}
					var ev protocol.MessageEvent
					var ok bool
					darwinWithPool(func() {
						frame := darwinSend(msg, "frameInfo")
						if frame == 0 || !darwinSendBool(frame, "isMainFrame") {
							return
						}
						origin := darwinSecurityOrigin(darwinSend(frame, "securityOrigin"))
						bodyObj := darwinSend(msg, "body")
						var body string
						if bodyObj != 0 {
							if darwinSendBool(bodyObj, "isKindOfClass:", uintptr(darwinClass("NSString"))) {
								body = darwinGoString(bodyObj)
							} else {
								body = darwinGoString(darwinSend(bodyObj, "description"))
							}
						}
						ev = protocol.MessageEvent{
							Origin: origin,
							Body:   body,
						}
						ok = true
					})
					if !ok {
						return
					}
					onMsg := b.cb.OnMessage
					// Dispatch off the AppKit main thread so Go RPC handlers that
					// call EvalResult, bridge.Invoke, or blocking I/O never deadlock.
					go func() {
						if b.IsClosed() {
							return
						}
						onMsg(ev)
					}()
				}),

				// WKNavigationDelegate
				darwinMethod("webView:decidePolicyForNavigationAction:decisionHandler:", func(self darwinID, _ objc.SEL, web, action darwinID, handler uintptr) {
					const (
						policyCancel uintptr = 0
						policyAllow  uintptr = 1
					)
					policy := policyCancel
					called := false
					defer func() {
						if !called {
							darwinCallBlock(handler, policy)
						}
					}()

					b := darwinLookupByDelegate(self)
					if b == nil {
						return
					}
					var (
						isNewWindow bool
						navEv       protocol.NavigationEvent
					)
					darwinWithPool(func() {
						frame := darwinSend(action, "targetFrame")
						if frame == 0 {
							isNewWindow = true
							return
						}
						rawURL := darwinGoString(darwinSend(darwinSend(darwinSend(action, "request"), "URL"), "absoluteString"))
						navEv = protocol.NavigationEvent{
							URL:           rawURL,
							IsMainFrame:   darwinSendBool(frame, "isMainFrame"),
							UserInitiated: darwinActionUserInitiated(action),
						}
					})
					if isNewWindow {
						// Allow so WebKit routes target="_blank"/window.open to
						// WKUIDelegate createWebViewWithConfiguration: (OnNewWindow).
						policy = policyAllow
						called = true
						darwinCallBlock(handler, policy)
						return
					}
					policy = policyAllow
					if b.cb.OnNavigation != nil {
						if b.cb.OnNavigation(navEv) == protocol.NavigationCancel {
							policy = policyCancel
						}
					}
					called = true
					darwinCallBlock(handler, policy)
				}),

				darwinMethod("webView:didStartProvisionalNavigation:", func(self darwinID, _ objc.SEL, web, nav darwinID) {
					b := darwinLookupByDelegate(self)
					if b == nil {
						return
					}
					var u string
					darwinWithPool(func() {
						u = b.syncNavStateOnMain()
						b.provisionalURL = u
					})
					if b.cb.OnLoadChanged != nil {
						b.cb.OnLoadChanged(protocol.LoadEvent{
							State: protocol.LoadStarted,
							URL:   u,
						})
					}
				}),

				darwinMethod("webView:didCommitNavigation:", func(self darwinID, _ objc.SEL, web, nav darwinID) {
					b := darwinLookupByDelegate(self)
					if b == nil {
						return
					}
					var u string
					darwinWithPool(func() {
						u = b.syncNavStateOnMain()
					})
					if b.cb.OnLoadChanged != nil {
						b.cb.OnLoadChanged(protocol.LoadEvent{
							State: protocol.LoadCommitted,
							URL:   u,
						})
					}
				}),

				darwinMethod("webView:didFinishNavigation:", func(self darwinID, _ objc.SEL, web, nav darwinID) {
					b := darwinLookupByDelegate(self)
					if b == nil {
						return
					}
					var u string
					darwinWithPool(func() {
						u = b.syncNavStateOnMain()
					})
					if b.cb.OnLoadChanged != nil {
						b.cb.OnLoadChanged(protocol.LoadEvent{
							State: protocol.LoadFinished,
							URL:   u,
						})
					}
				}),

				darwinMethod("webView:didFailProvisionalNavigation:withError:", func(self darwinID, _ objc.SEL, web, nav, nserr darwinID) {
					b := darwinLookupByDelegate(self)
					if b == nil {
						return
					}
					b.handleLoadFailureOnMain(nserr, b.provisionalURL)
				}),

				darwinMethod("webView:didFailNavigation:withError:", func(self darwinID, _ objc.SEL, web, nav, nserr darwinID) {
					b := darwinLookupByDelegate(self)
					if b == nil {
						return
					}
					b.handleLoadFailureOnMain(nserr, b.URL())
				}),

				darwinMethod("webViewWebContentProcessDidTerminate:", func(self darwinID, _ objc.SEL, web darwinID) {
					b := darwinLookupByDelegate(self)
					if b == nil {
						return
					}
					b.loading.Store(false)
					if b.cb.OnProcessFailed != nil {
						b.cb.OnProcessFailed(protocol.ProcessFailedEvent{
							Kind:        protocol.ProcessFailureCrashed,
							Reason:      "WKWebView web content process terminated",
							Recoverable: true,
						})
					}
				}),

				// WKUIDelegate
				darwinMethod("webView:createWebViewWithConfiguration:forNavigationAction:windowFeatures:", func(self darwinID, _ objc.SEL, web, cfg, action, features darwinID) darwinID {
					b := darwinLookupByDelegate(self)
					if b == nil {
						return 0
					}
					var ev protocol.NewWindowEvent
					darwinWithPool(func() {
						ev = protocol.NewWindowEvent{
							URL:           darwinGoString(darwinSend(darwinSend(darwinSend(action, "request"), "URL"), "absoluteString")),
							UserInitiated: darwinActionUserInitiated(action),
						}
					})
					if b.cb.OnNewWindow != nil {
						b.cb.OnNewWindow(ev)
					}
					return 0
				}),

				darwinMethod("webViewDidClose:", func(self darwinID, _ objc.SEL, web darwinID) {
					b := darwinLookupByDelegate(self)
					if b == nil {
						return
					}
					etch.PostOnMain(func() { _ = b.Close() })
				}),
			},
		); err != nil {
			darwinClassesErr = err
			return
		}

		if _, err := darwinRegisterClass("EtchWKSchemeHandler", "NSObject", []string{"WKURLSchemeHandler"}, []objc.MethodDef{
			darwinMethod("webView:startURLSchemeTask:", func(self darwinID, _ objc.SEL, web, task darwinID) {
				b := darwinLookupByWeb(web)
				if b == nil {
					darwinFailOrRejectTask(task, http.StatusServiceUnavailable)
					return
				}
				req := darwinReadSchemeRequest(task)
				handler, _ := protocol.FindSchemeHandler(b.schemes, req.URL)
				st := newDarwinSchemeTask(b, task)
				go st.serve(handler, req)
			}),
			darwinMethod("webView:stopURLSchemeTask:", func(self darwinID, _ objc.SEL, web, task darwinID) {
				darwinRegistryMu.RLock()
				st := darwinSchemeTasks[task]
				darwinRegistryMu.RUnlock()
				if st != nil {
					st.stopOnMain()
				}
			}),
		}); err != nil {
			darwinClassesErr = err
			return
		}

		darwinWithPool(func() {
			darwinSharedSchemeHandler = darwinAlloc("EtchWKSchemeHandler")
		})
	})
	return darwinClassesErr
}

// darwinFindEnclosingSurface locates the sibling EtchSurfaceView inside the
// host window's view hierarchy so ScrollToContainer can forward scrollWheel:
// without importing ekesti.dev/etch/internal/*.
func darwinFindEnclosingSurface(view darwinID) darwinID {
	surfaceCls := objc.GetClass("EtchSurfaceView")
	if surfaceCls == 0 {
		return 0
	}
	for parent := darwinSend(view, "superview"); parent != 0; parent = darwinSend(parent, "superview") {
		subs := darwinSend(parent, "subviews")
		n := darwinSendInt(subs, "count")
		for i := n - 1; i >= 0; i-- {
			sub := darwinSend(subs, "objectAtIndex:", uintptr(i))
			if sub == 0 || sub == view {
				continue
			}
			if darwinSendBool(sub, "isKindOfClass:", uintptr(surfaceCls)) {
				return sub
			}
		}
	}
	return 0
}

func darwinActionUserInitiated(action darwinID) bool {
	if darwinRespondsTo(action, "_isUserInitiated") {
		return darwinSendBool(action, "_isUserInitiated")
	}
	navType := darwinSendInt(action, "navigationType")
	return navType == 0 || navType == 1 // WKNavigationTypeLinkActivated, FormSubmitted
}

func darwinFailOrRejectTask(task darwinID, status int) {
	darwinWithPool(func() {
		u := darwinSend(darwinSend(task, "request"), "URL")
		fields := darwinSend(darwinClass("NSDictionary"), "dictionary")
		resp := darwinSend(darwinSend(darwinClass("NSHTTPURLResponse"), "alloc"),
			"initWithURL:statusCode:HTTPVersion:headerFields:",
			uintptr(u), uintptr(status), uintptr(darwinNSString("HTTP/1.1")), uintptr(fields))
		darwinSend(task, "didReceiveResponse:", uintptr(resp))
		darwinRelease(resp)
		darwinSend(task, "didFinish")
	})
}

func darwinReadSchemeRequest(task darwinID) protocol.SchemeRequest {
	hdr := make(http.Header)
	req := protocol.SchemeRequest{Header: hdr}
	darwinWithPool(func() {
		r := darwinSend(task, "request")
		req.URL = darwinGoString(darwinSend(darwinSend(r, "URL"), "absoluteString"))
		req.Method = darwinGoString(darwinSend(r, "HTTPMethod"))
		if req.Method == "" {
			req.Method = http.MethodGet
		}
		fields := darwinSend(r, "allHTTPHeaderFields")
		for _, k := range darwinArrayItems(darwinSend(fields, "allKeys")) {
			hdr.Add(darwinGoString(k), darwinGoString(darwinSend(fields, "objectForKey:", uintptr(k))))
		}
		if body := darwinSend(r, "HTTPBody"); body != 0 {
			req.Body = darwinGoBytes(body)
		} else if stream := darwinSend(r, "HTTPBodyStream"); stream != 0 {
			req.Body = darwinReadInputStream(stream)
		}
	})
	return req
}

func darwinReadInputStream(stream darwinID) []byte {
	darwinSend(stream, "open")
	defer darwinSend(stream, "close")
	var out []byte
	buf := make([]byte, 64<<10)
	for {
		n := darwinSendInt(stream, "read:maxLength:", uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		if n <= 0 {
			return out
		}
		out = append(out, buf[:n]...)
	}
}

// darwinSchemeTask safely bridges an off-main-thread Go http.Handler execution
// to a main-thread WKURLSchemeTask. All Objective-C calls on task run strictly
// on the macOS main thread and are guarded against stopURLSchemeTask: and Close.
type darwinSchemeTask struct {
	owner  *darwinBackend
	task   darwinID
	ctx    context.Context
	cancel context.CancelFunc

	mu        sync.Mutex
	stopped   bool
	responded bool
	finished  bool
}

func newDarwinSchemeTask(owner *darwinBackend, task darwinID) *darwinSchemeTask {
	ctx, cancel := context.WithCancel(owner.ctx)
	st := &darwinSchemeTask{
		owner:  owner,
		task:   darwinRetain(task),
		ctx:    ctx,
		cancel: cancel,
	}
	darwinRegistryMu.Lock()
	darwinSchemeTasks[task] = st
	darwinRegistryMu.Unlock()

	owner.taskMu.Lock()
	if owner.activeTasks == nil {
		owner.activeTasks = map[darwinID]*darwinSchemeTask{}
	}
	owner.activeTasks[task] = st
	owner.taskMu.Unlock()
	return st
}

func (st *darwinSchemeTask) isDead() bool {
	st.mu.Lock()
	dead := st.stopped || st.finished
	st.mu.Unlock()
	return dead
}

// stopOnMain marks the task stopped, cancels its Go context, unregisters it,
// and releases the retained WKURLSchemeTask. Must run on the macOS main thread.
func (st *darwinSchemeTask) stopOnMain() {
	st.mu.Lock()
	if st.stopped || st.finished {
		st.mu.Unlock()
		return
	}
	st.stopped = true
	task := st.task
	st.task = 0
	st.mu.Unlock()

	st.cancel()
	st.unregister(task)
	darwinRelease(task)
}

func (st *darwinSchemeTask) finishReleaseOnMain() {
	st.mu.Lock()
	if st.finished {
		st.mu.Unlock()
		return
	}
	st.finished = true
	task := st.task
	st.task = 0
	st.mu.Unlock()

	st.cancel()
	st.unregister(task)
	darwinRelease(task)
}

func (st *darwinSchemeTask) unregister(task darwinID) {
	if task == 0 {
		return
	}
	darwinRegistryMu.Lock()
	delete(darwinSchemeTasks, task)
	darwinRegistryMu.Unlock()

	if st.owner != nil {
		st.owner.taskMu.Lock()
		delete(st.owner.activeTasks, task)
		st.owner.taskMu.Unlock()
	}
}

func (st *darwinSchemeTask) serve(handler http.Handler, req protocol.SchemeRequest) {
	defer st.cancel()

	// If a Range request arrives, use ServeSchemeRequest so simple handlers
	// automatically get RFC 9110 single byte-range 206 slicing; otherwise stream
	// directly through ServeSchemeStream to avoid buffering large payloads.
	if req.Header.Get("Range") != "" {
		resp, err := protocol.ServeSchemeRequest(st.ctx, handler, req)
		if st.isDead() {
			return
		}
		if err != nil && resp == nil {
			st.Fail(err)
			return
		}
		if resp == nil {
			st.Fail(errors.New("etch-webview/darwin: nil scheme response"))
			return
		}
		if werr := st.WriteHeader(resp.StatusCode, resp.Header); werr != nil {
			return
		}
		if len(resp.Body) > 0 {
			if werr := st.WriteChunk(resp.Body); werr != nil {
				return
			}
		}
		_ = st.Finish()
		return
	}

	_ = protocol.ServeSchemeStream(st.ctx, handler, req, st)
}

func (st *darwinSchemeTask) WriteHeader(statusCode int, header http.Header) error {
	if st.isDead() {
		return context.Canceled
	}
	hdrClone := header.Clone()
	var err error
	ran := false
	etch.RunOnMain(func() {
		ran = true
		st.mu.Lock()
		if st.stopped || st.finished || st.task == 0 {
			st.mu.Unlock()
			err = context.Canceled
			return
		}
		if st.responded {
			st.mu.Unlock()
			return
		}
		st.responded = true
		task := st.task
		st.mu.Unlock()

		darwinWithPool(func() {
			fields := darwinSend(darwinClass("NSMutableDictionary"), "dictionary")
			for k, vs := range hdrClone {
				darwinSend(fields, "setObject:forKey:",
					uintptr(darwinNSString(strings.Join(vs, ", "))),
					uintptr(darwinNSString(k)))
			}
			u := darwinSend(darwinSend(task, "request"), "URL")
			resp := darwinSend(darwinSend(darwinClass("NSHTTPURLResponse"), "alloc"),
				"initWithURL:statusCode:HTTPVersion:headerFields:",
				uintptr(u), uintptr(statusCode), uintptr(darwinNSString("HTTP/1.1")), uintptr(fields))
			darwinSend(task, "didReceiveResponse:", uintptr(resp))
			darwinRelease(resp)
		})
	})
	if !ran {
		return context.Canceled
	}
	return err
}

func (st *darwinSchemeTask) WriteChunk(p []byte) error {
	if len(p) == 0 {
		return nil
	}
	if st.isDead() {
		return context.Canceled
	}
	var err error
	ran := false
	etch.RunOnMain(func() {
		ran = true
		st.mu.Lock()
		if st.stopped || st.finished || st.task == 0 {
			st.mu.Unlock()
			err = context.Canceled
			return
		}
		task := st.task
		st.mu.Unlock()

		darwinWithPool(func() {
			darwinSend(task, "didReceiveData:", uintptr(darwinNSData(p)))
		})
	})
	if !ran {
		return context.Canceled
	}
	return err
}

func (st *darwinSchemeTask) Finish() error {
	if st.isDead() {
		return context.Canceled
	}
	var err error
	ran := false
	etch.RunOnMain(func() {
		ran = true
		st.mu.Lock()
		if st.stopped || st.finished || st.task == 0 {
			st.mu.Unlock()
			err = context.Canceled
			return
		}
		task := st.task
		responded := st.responded
		st.responded = true
		st.mu.Unlock()

		darwinWithPool(func() {
			if !responded {
				u := darwinSend(darwinSend(task, "request"), "URL")
				fields := darwinSend(darwinClass("NSDictionary"), "dictionary")
				resp := darwinSend(darwinSend(darwinClass("NSHTTPURLResponse"), "alloc"),
					"initWithURL:statusCode:HTTPVersion:headerFields:",
					uintptr(u), uintptr(http.StatusOK), uintptr(darwinNSString("HTTP/1.1")), uintptr(fields))
				darwinSend(task, "didReceiveResponse:", uintptr(resp))
				darwinRelease(resp)
			}
			darwinSend(task, "didFinish")
		})
		st.finishReleaseOnMain()
	})
	if !ran {
		return context.Canceled
	}
	return err
}

func (st *darwinSchemeTask) Fail(failErr error) {
	if st.isDead() {
		return
	}
	if failErr == nil {
		failErr = fmt.Errorf("etch-webview/darwin: scheme request failed")
	}
	etch.RunOnMain(func() {
		st.mu.Lock()
		if st.stopped || st.finished || st.task == 0 {
			st.mu.Unlock()
			return
		}
		task := st.task
		st.mu.Unlock()

		darwinWithPool(func() {
			info := darwinSend(darwinClass("NSMutableDictionary"), "dictionary")
			darwinSend(info, "setObject:forKey:",
				uintptr(darwinNSString(failErr.Error())),
				uintptr(darwinNSString("NSLocalizedDescription")))
			nserr := darwinSend(darwinClass("NSError"), "errorWithDomain:code:userInfo:",
				uintptr(darwinNSString("etch-webview")), ^uintptr(0), uintptr(info))
			darwinSend(task, "didFailWithError:", uintptr(nserr))
		})
		st.finishReleaseOnMain()
	})
}
