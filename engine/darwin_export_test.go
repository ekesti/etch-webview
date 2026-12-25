//go:build darwin && !ios

package engine

import (
	"fmt"
	"os"
	"sync"

	"github.com/ebitengine/purego"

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
