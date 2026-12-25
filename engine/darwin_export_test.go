//go:build darwin && !ios

package engine

import (
	"fmt"
	"os"
	"sync"
	"sync/atomic"

	c0rt "ekesti.dev/c0/rt"
	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"

	"ekesti.dev/etch"
)

var (
	darwinTestCGOnce sync.Once
	darwinTestCGErr  error
)

func ensureDarwinTestCGLoaded() error {
	if err := ensureDarwinLoaded(); err != nil {
		return err
	}
	darwinTestCGOnce.Do(func() {
		libCG, err := purego.Dlopen("/System/Library/Frameworks/CoreGraphics.framework/CoreGraphics", purego.RTLD_GLOBAL|purego.RTLD_NOW)
		if err != nil {
			darwinTestCGErr = fmt.Errorf("dlopen CoreGraphics: %w", err)
			return
		}
		if darwinSymCGEventCreateScrollWheelEvent2, err = purego.Dlsym(libCG, "CGEventCreateScrollWheelEvent2"); err != nil {
			darwinTestCGErr = fmt.Errorf("dlsym CGEventCreateScrollWheelEvent2: %w", err)
			return
		}
		if darwinSymCGEventSetIntegerValueField, err = purego.Dlsym(libCG, "CGEventSetIntegerValueField"); err != nil {
			darwinTestCGErr = fmt.Errorf("dlsym CGEventSetIntegerValueField: %w", err)
			return
		}
		if darwinSymCGEventSetLocation, err = purego.Dlsym(libCG, "CGEventSetLocation"); err != nil {
			darwinTestCGErr = fmt.Errorf("dlsym CGEventSetLocation: %w", err)
			return
		}
	})
	return darwinTestCGErr
}

// DarwinSendSyntheticScrollEventForTest synthesizes a CoreGraphics scroll wheel
// event at the center of wkView and delivers scrollWheel: to wkView on the main thread.
func DarwinSendSyntheticScrollEventForTest(wkView uintptr, deltaY int32) error {
	if err := ensureDarwinTestCGLoaded(); err != nil {
		return err
	}
	etch.RunOnMain(func() {
		darwinWithPool(func() {
			// kCGScrollEventUnitPixel = 0
			cg := darwinCGEventCreateScrollWheelEvent2(0, 0, 1, deltaY, 0, 0)
			if cg == 0 {
				return
			}
			defer darwinCFRelease(cg)

			// Compute the center of wkView in window coordinates so the windowless
			// NSEvent's locationInWindow lands directly over the WebView regardless
			// of screen size, titlebar height, or window placement.
			view := darwinID(wkView)
			bounds := darwinMsgRect(view, darwinSel("bounds"))
			inWin := darwinMsgConvertRect(view, darwinSel("convertRect:toView:"), bounds, 0)
			midX := inWin.Origin.X + inWin.Size.Width/2
			midY := inWin.Origin.Y + inWin.Size.Height/2

			screens := darwinSend(darwinClass("NSScreen"), "screens")
			screenH := 900.0
			if screens != 0 && darwinSendInt(screens, "count") > 0 {
				if primary := darwinSend(screens, "objectAtIndex:", 0); primary != 0 {
					screenH = darwinMsgRect(primary, darwinSel("frame")).Size.Height
				}
			}
			darwinCGEventSetLocation(cg, darwinPoint{X: midX, Y: screenH - midY})
			darwinCGEventSetIntegerValueField(cg, 96, int64(deltaY)) // kCGScrollWheelEventPointDeltaAxis1
			darwinCGEventSetIntegerValueField(cg, 99, 2)             // kCGScrollPhaseChanged -> NSEventPhaseChanged
			ev := darwinSend(darwinClass("NSEvent"), "eventWithCGEvent:", cg)
			if ev != 0 {
				darwinSend(view, "scrollWheel:", uintptr(ev))
			}
		})
	})
	return nil
}

// DarwinTerminateWebContentForTest terminates the WKWebView's child WebContent
// XPC process (via _webProcessIdentifier + os.Process.Kill, simulating a real
// renderer crash so WebKit fires webViewWebContentProcessDidTerminate: and fails
// in-flight JS evaluations), falling back to direct delegate notification if
// the PID cannot be queried.
func DarwinTerminateWebContentForTest(be Backend) (killedRealProcess bool, err error) {
	b, ok := be.(*darwinBackend)
	if !ok || b == nil {
		return false, fmt.Errorf("expected *darwinBackend")
	}
	var pid int
	err = b.runMain(func() error {
		if darwinRespondsTo(b.web, "_webProcessIdentifier") {
			pid = int(int32(darwinSend(b.web, "_webProcessIdentifier")))
		}
		if pid <= 0 || pid == os.Getpid() {
			darwinSend(b.delegate, "webViewWebContentProcessDidTerminate:", uintptr(b.web))
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	if pid > 0 && pid != os.Getpid() {
		proc, findErr := os.FindProcess(pid)
		if findErr != nil {
			return false, findErr
		}
		if killErr := proc.Kill(); killErr != nil {
			return false, killErr
		}
		return true, nil
	}
	return false, nil
}

var (
	darwinTestHoverEvNum  atomic.Int64
	darwinTestSetClassSym uintptr
	darwinTestKeyWinOnce  sync.Once
	darwinTestKeyWinCls   darwinID
	darwinTestKeyWinErr   error
)

// DarwinPrepareOffscreenHoverWindowForTest configures nsWin as an invisible,
// click-through, active key window for offscreen hover tests without activating
// NSApp, flashing a visible window, or stealing desktop focus. The returned
// cleanup restores nsWin's original Objective-C class and MUST be called before
// destroying the window.
func DarwinPrepareOffscreenHoverWindowForTest(nsWin, wkView uintptr) (func(), error) {
	if nsWin == 0 {
		return func() {}, fmt.Errorf("nil NSWindow")
	}
	if err := ensureDarwinLoaded(); err != nil {
		return func() {}, err
	}
	var (
		origCls darwinID
		retErr  error
	)
	etch.RunOnMain(func() {
		darwinWithPool(func() {
			win := darwinID(nsWin)
			origCls = darwinSend(win, "class")
			if origCls == 0 {
				retErr = fmt.Errorf("NSWindow class is nil")
				return
			}
			darwinTestKeyWinOnce.Do(func() {
				sym, err := purego.Dlsym(darwinLibObjC, "object_setClass")
				if err != nil {
					darwinTestKeyWinErr = fmt.Errorf("dlsym object_setClass: %w", err)
					return
				}
				darwinTestSetClassSym = sym
				superName := darwinGoString(darwinSend(origCls, "className"))
				cls, err := darwinRegisterClass("EtchTestActiveKeyWindow", superName, nil, []objc.MethodDef{
					darwinMethod("isKeyWindow", func(_ darwinID, _ objc.SEL) bool {
						return true
					}),
				})
				if err != nil {
					darwinTestKeyWinErr = err
					return
				}
				darwinTestKeyWinCls = cls
			})
			if darwinTestKeyWinErr != nil {
				retErr = darwinTestKeyWinErr
				return
			}

			// Invisible & click-through on the primary screen so WebKit's
			// DisplayRefreshMonitor ticks while never showing or stealing focus.
			darwinMsgSetFloat(win, darwinSel("setAlphaValue:"), 0)
			darwinSend(win, "setIgnoresMouseEvents:", 1)
			darwinMsgSetPoint(win, darwinSel("setFrameOrigin:"), darwinPoint{X: 0, Y: 0})
			darwinSend(win, "orderBack:", 0)
			darwinSend(win, "setAcceptsMouseMovedEvents:", 1)

			// Mark this single offscreen test window as key so WebKit's
			// PageClientImpl::isViewWindowActive() returns true under
			// ActivationPolicyProhibited (WebFrame::handleMouseEvent requires
			// focusController().isActive() for hover hit-testing).
			c0rt.GP2(darwinTestSetClassSym, uintptr(win), uintptr(darwinTestKeyWinCls))
			nc := darwinSend(darwinClass("NSNotificationCenter"), "defaultCenter")
			darwinSend(nc, "postNotificationName:object:", uintptr(darwinNSString("NSWindowDidBecomeKeyNotification")), uintptr(win))
			if wkView != 0 {
				wk := darwinID(wkView)
				if darwinRespondsTo(wk, "_setWindowOcclusionDetectionEnabled:") {
					darwinSend(wk, "_setWindowOcclusionDetectionEnabled:", 0)
				}
			}
		})
	})
	if retErr != nil {
		return func() {}, retErr
	}
	var restoreOnce sync.Once
	return func() {
		restoreOnce.Do(func() {
			etch.RunOnMain(func() {
				darwinWithPool(func() {
					if darwinTestSetClassSym != 0 && origCls != 0 {
						c0rt.GP2(darwinTestSetClassSym, nsWin, uintptr(origCls))
					}
				})
			})
		})
	}, nil
}

// DarwinSendMouseMovedForTest synthesizes an NSEventTypeMouseMoved event at
// top-down Etch content coordinates (dipX, dipY) and dispatches it through
// [nsWin sendEvent:] on the macOS main thread. When the point hit-tests to
// wkView (uncovered), it also forwards the move via _simulateMouseMove: because
// AppKit NSTrackingAreas do not fire automatically for invisible Prohibited
// test windows; when covered by an Etch overlay, ONLY [nsWin sendEvent:] runs,
// exercising Etch's real Covers -> leaveEmbeddedView -> EtchWKWebView.mouseExited: path.
func DarwinSendMouseMovedForTest(nsWin, wkView uintptr, dipX, dipY float64) error {
	if nsWin == 0 {
		return fmt.Errorf("nil NSWindow")
	}
	if err := ensureDarwinLoaded(); err != nil {
		return err
	}
	etch.RunOnMain(func() {
		darwinWithPool(func() {
			win := darwinID(nsWin)
			contentView := darwinSend(win, "contentView")
			contentH := darwinMsgRect(contentView, darwinSel("bounds")).Size.Height
			loc := darwinPoint{X: dipX, Y: contentH - dipY}
			winNum := int64(darwinSendInt(win, "windowNumber"))
			const nsEventTypeMouseMoved uint64 = 5
			pi := darwinSend(darwinClass("NSProcessInfo"), "processInfo")
			uptime := darwinMsgFloat(pi, darwinSel("systemUptime"))
			evNum := darwinTestHoverEvNum.Add(1)
			ev := darwinMsgMouseEvent(
				darwinClass("NSEvent"),
				darwinSel("mouseEventWithType:location:modifierFlags:timestamp:windowNumber:context:eventNumber:clickCount:pressure:"),
				nsEventTypeMouseMoved,
				loc,
				0,
				uptime,
				winNum,
				0,
				evNum,
				0,
				0,
			)
			if ev == 0 {
				return
			}
			// Always deliver through [nsWin sendEvent:] so Etch's real
			// handleEmbedWindowEvent runs (setting pointerIn on uncovered moves
			// and synthesizing mouseExited: when entering Covers).
			darwinSend(win, "sendEvent:", uintptr(ev))

			if wkView != 0 {
				wk := darwinID(wkView)
				hit := darwinMsgPointToID(contentView, darwinSel("hitTest:"), loc)
				if hit != 0 && (hit == wk || darwinSendBool(hit, "isDescendantOf:", uintptr(wk))) {
					darwinSend(wk, "_simulateMouseMove:", uintptr(ev))
				}
			}
		})
	})
	return nil
}
