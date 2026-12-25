//go:build windows && (amd64 || arm64)

package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ekesti.dev/etch"
	etchwin "ekesti.dev/etch/native/windows"
	"ekesti.dev/etch/ui"

	"ekesti.dev/etch-webview/bridge"
	"ekesti.dev/etch-webview/protocol"
)

func TestMain(m *testing.M) {
	etch.App.SetName("EtchWebViewWinTest")
	etch.App.OnWindowAllClosed(func() {})

	var exitCode int
	etch.App.WhenReady(func() {
		go func() {
			exitCode = m.Run()
			etch.RunOnMain(releaseWV2EnvCacheMain)
			etch.App.Quit()
		}()
	})

	if err := etch.App.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "etch.App.Run: %v\n", err)
		os.Exit(1)
	}
	os.Exit(exitCode)
}

func TestWindowsProbe(t *testing.T) {
	info := Probe()
	if info.Engine != "WebView2" {
		t.Fatalf("Probe().Engine = %q, want %q", info.Engine, "WebView2")
	}
	if info.InlineMode != "native-view" {
		t.Fatalf("Probe().InlineMode = %q, want %q", info.InlineMode, "native-view")
	}
	if !info.Available {
		t.Fatalf("Probe().Available = false (hint: %s); expected installed WebView2 Runtime", info.InstallHint)
	}
	if info.Version == "" {
		t.Fatalf("Probe().Version is empty; expected detected runtime version")
	}
	t.Logf("Detected WebView2 Runtime version %s", info.Version)
}

func newTestWindow(t *testing.T, show bool) (*etch.Window, *ui.State[*etch.NativeView]) {
	t.Helper()
	nvState := ui.NewState[*etch.NativeView](nil)
	root := ui.New(func(c *ui.Ctx) {
		nv := nvState.Get(c)
		ui.Box(c).Fill().Body(func() {
			if nv != nil && !nv.IsDestroyed() {
				ui.NativeView(c, nv).Fill()
			}
		})
	})

	win, err := etch.NewWindow(etch.WindowOptions{
		Title:         "EtchWebView2Test",
		Width:         320,
		Height:        240,
		Position:      &etch.Point{X: 16, Y: 16},
		Hidden:        true,
		Frameless:     true,
		DisableShadow: true,
		SkipTaskbar:   true,
		Content:       root.Content(),
	})
	if err != nil {
		t.Fatalf("etch.NewWindow: %v", err)
	}
	if show {
		win.ShowInactive()
	}
	t.Cleanup(func() {
		nvState.Set(nil)
		win.Destroy()
	})
	return win, nvState
}

// wv2TestDataDir creates an isolated WebView2 user-data directory and releases
// cached environments + retries removal on cleanup so msedgewebview2.exe's
// async file-handle close on Windows does not fail the test.
func wv2TestDataDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "etch-wv2-test-*")
	if err != nil {
		t.Fatalf("os.MkdirTemp: %v", err)
	}
	t.Cleanup(func() {
		etch.RunOnMain(releaseWV2EnvCacheMain)
		deadline := time.Now().Add(3 * time.Second)
		for {
			if err := os.RemoveAll(dir); err == nil || time.Now().After(deadline) {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	})
	return dir
}

func waitSignal(t *testing.T, ch <-chan string, timeout time.Duration, desc string) string {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(timeout):
		t.Fatalf("timed out after %v waiting for %s", timeout, desc)
		return ""
	}
}

func waitCond(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, desc)
}

func TestWindowsWebView2LiveSuite(t *testing.T) {
	if !Probe().Available {
		t.Skip("WebView2 runtime unavailable")
	}

	win, nvState := newTestWindow(t, true)
	if !win.SupportsEmbeddedViews() {
		t.Fatal("expected SupportsEmbeddedViews() == true on Windows DirectComposition")
	}

	t.Run("HTML_EvalResult_CapturePNG_Background", func(t *testing.T) {
		loadFinished := make(chan string, 8)
		titleChanged := make(chan string, 8)
		var sawStarted, sawCommitted atomic.Bool

		be, err := New(win, protocol.Options{
			DataDir:         wv2TestDataDir(t),
			BackgroundColor: "#102030",
			HTML:            `<!doctype html><html><head><title>Hello Etch</title><style>html,body{margin:0;padding:0;width:100%;height:100%;background:#00ff00;}</style></head><body></body></html>`,
		}, protocol.Callbacks{
			OnLoadChanged: func(ev protocol.LoadEvent) {
				switch ev.State {
				case protocol.LoadStarted:
					sawStarted.Store(true)
				case protocol.LoadCommitted:
					sawCommitted.Store(true)
				case protocol.LoadFinished:
					select {
					case loadFinished <- ev.URL:
					default:
					}
				}
			},
			OnTitleChanged: func(title string) {
				select {
				case titleChanged <- title:
				default:
				}
			},
		})
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer be.Close()
		nvState.Set(be.NativeView())
		defer nvState.Set(nil)

		waitSignal(t, loadFinished, 15*time.Second, "initial HTML LoadFinished")
		waitCond(t, 5*time.Second, "Title() == Hello Etch", func() bool {
			return be.Title() == "Hello Etch"
		})
		if !sawStarted.Load() || !sawCommitted.Load() {
			t.Fatalf("expected LoadStarted and LoadCommitted events (started=%v committed=%v)", sawStarted.Load(), sawCommitted.Load())
		}
		if be.IsLoading() {
			t.Fatal("expected IsLoading() == false after LoadFinished")
		}

		// Sync + async EvalResult + exception + syntax error + main-thread EvalResult.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		for _, tc := range []struct {
			js   string
			want string
		}{
			{"1 + 2", "3"},
			{`"hello"`, `"hello"`},
			{"({a: 1, b: true})", `{"a":1,"b":true}`},
			{"undefined", "null"},
			{"null", "null"},
			{"Promise.resolve(42)", "42"},
			{"document.title", `"Hello Etch"`},
		} {
			got, err := be.EvalResult(ctx, tc.js)
			if err != nil {
				t.Fatalf("EvalResult(%q) error: %v", tc.js, err)
			}
			if got != tc.want {
				t.Fatalf("EvalResult(%q) = %q, want %q", tc.js, got, tc.want)
			}
		}

		if _, err := be.EvalResult(ctx, `throw new Error("boom-test")`); !errors.Is(err, protocol.ErrEvalFailed) || !strings.Contains(err.Error(), "boom-test") {
			t.Fatalf("EvalResult(throw) = %v, want ErrEvalFailed containing boom-test", err)
		}
		if _, err := be.EvalResult(ctx, `(((`); !errors.Is(err, protocol.ErrEvalFailed) {
			t.Fatalf("EvalResult(syntax error) = %v, want ErrEvalFailed", err)
		}

		// Main-thread EvalResult must not deadlock (exercises nested Win32 pump).
		var mainRes string
		var mainErr error
		etch.RunOnMain(func() {
			mainRes, mainErr = be.EvalResult(ctx, "20 + 22")
		})
		if mainErr != nil || mainRes != "42" {
			t.Fatalf("main-thread EvalResult = (%q, %v), want (\"42\", nil)", mainRes, mainErr)
		}

		// Cancelled context returns immediately.
		canceledCtx, cancelNow := context.WithCancel(context.Background())
		cancelNow()
		if _, err := be.EvalResult(canceledCtx, "1"); !errors.Is(err, context.Canceled) {
			t.Fatalf("EvalResult(canceled) = %v, want context.Canceled", err)
		}

		// BackgroundColor validation + live update (including Transparent -> opaque transition).
		if err := be.SetBackgroundColor("not-a-color"); !errors.Is(err, protocol.ErrInvalidColor) {
			t.Fatalf("SetBackgroundColor(invalid) = %v, want ErrInvalidColor", err)
		}
		if err := be.SetBackgroundColor("#223344"); err != nil {
			t.Fatalf("SetBackgroundColor(#223344): %v", err)
		}
		if err := be.SetBackgroundColor("transparent"); err != nil {
			t.Fatalf("SetBackgroundColor(transparent): %v", err)
		}
		if err := be.SetBackgroundColor("#102030"); err != nil {
			t.Fatalf("SetBackgroundColor(#102030): %v", err)
		}

		// Wait two animation frames so WebView2 presents the green page, then verify CapturePNG pixels!
		if _, err := be.EvalResult(ctx, `new Promise(r => requestAnimationFrame(() => requestAnimationFrame(() => r(true))))`); err != nil {
			t.Fatalf("wait RAF: %v", err)
		}
		pngBytes, err := be.CapturePNG(ctx)
		if err != nil {
			t.Fatalf("CapturePNG: %v", err)
		}
		img, err := png.Decode(bytes.NewReader(pngBytes))
		if err != nil {
			t.Fatalf("png.Decode(%d bytes): %v", len(pngBytes), err)
		}
		b := img.Bounds()
		if b.Dx() < 100 || b.Dy() < 100 {
			t.Fatalf("CapturePNG size = %dx%d, want >= 100x100", b.Dx(), b.Dy())
		}
		r, g, bl, a := img.At(b.Min.X+b.Dx()/2, b.Min.Y+b.Dy()/2).RGBA()
		r8, g8, b8, a8 := uint8(r>>8), uint8(g>>8), uint8(bl>>8), uint8(a>>8)
		// Account for wide-gamut/ICC display color management (e.g. sRGB #00ff00 -> Display-P3 ~rgba(108,250,61,255)).
		if g8 < 200 || int(g8)-int(r8) < 100 || int(g8)-int(b8) < 100 || a8 < 200 {
			t.Fatalf("CapturePNG center pixel = rgba(%d,%d,%d,%d), want dominant green (#00ff00)", r8, g8, b8, a8)
		}
		t.Logf("CapturePNG verified %dx%d PNG (green), center pixel rgba(%d,%d,%d,%d)", b.Dx(), b.Dy(), r8, g8, b8, a8)

		// Dynamically flip DOM background to blue and confirm CapturePNG reflects the new frame.
		if _, err := be.EvalResult(ctx, `new Promise(r => { document.documentElement.style.background = document.body.style.background = "#0000ff"; requestAnimationFrame(() => requestAnimationFrame(() => r(true))); })`); err != nil {
			t.Fatalf("flip background to blue: %v", err)
		}
		pngBlue, err := be.CapturePNG(ctx)
		if err != nil {
			t.Fatalf("CapturePNG(blue): %v", err)
		}
		imgBlue, err := png.Decode(bytes.NewReader(pngBlue))
		if err != nil {
			t.Fatalf("png.Decode(blue): %v", err)
		}
		bb := imgBlue.Bounds()
		br, bg, bbl, ba := imgBlue.At(bb.Min.X+bb.Dx()/2, bb.Min.Y+bb.Dy()/2).RGBA()
		br8, bg8, bb8, ba8 := uint8(br>>8), uint8(bg>>8), uint8(bbl>>8), uint8(ba>>8)
		if bb8 < 200 || int(bb8)-int(br8) < 100 || int(bb8)-int(bg8) < 100 || ba8 < 200 {
			t.Fatalf("CapturePNG blue center pixel = rgba(%d,%d,%d,%d), want dominant blue (#0000ff)", br8, bg8, bb8, ba8)
		}
		t.Logf("CapturePNG verified %dx%d PNG (blue), center pixel rgba(%d,%d,%d,%d)", bb.Dx(), bb.Dy(), br8, bg8, bb8, ba8)

		// Verify OnVisualChanged DWM device-loss rebind works cleanly without breaking rendering.
		wb := be.(*windowsBackend)
		handles, ok := etchwin.EmbeddedViewHandles(be.NativeView())
		if !ok || handles.Visual == 0 {
			t.Fatalf("EmbeddedViewHandles = (%+v, %v), want non-zero Visual", handles, ok)
		}
		del := &windowsEmbedDelegate{b: wb}
		etch.RunOnMain(func() {
			del.OnVisualChanged(handles.DCompDevice, handles.Visual)
			if !del.OnMouse(wmMouseMove, 0, 0, 10, 10) {
				t.Errorf("OnMouse(WM_MOUSEMOVE) = false, want true")
			}
			if !del.OnMouse(wmMouseLeave, 0, 0, 0, 0) {
				t.Errorf("OnMouse(WM_MOUSELEAVE) = false, want true")
			}
			del.Focus()
			del.TabInto(false)
			del.TabInto(true)
			del.DragLeave()
			_, _ = del.Cursor()
		})
	})

	t.Run("CustomScheme_BridgeRPC_Navigation_Zoom_Mute_ClearData", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/index.html", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<!doctype html>
<html>
<head><title>Scheme Page 1</title></head>
<body>
<script>
window.__etchWebView.handle("multiply", function(p) {
	return { product: p.a * p.b };
});
window.__etchEvents = [];
window.__etchWebView.on("ping", function(payload) {
	window.__etchEvents.push(payload);
	window.__etchWebView.emit("pong", { seen: payload.msg });
});
</script>
</body>
</html>`))
		})
		mux.HandleFunc("/page2.html", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<!doctype html><html><head><title>Scheme Page 2</title></head><body>page2</body></html>`))
		})
		mux.HandleFunc("/api/data", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Etch-Custom", "verified")
			_, _ = w.Write([]byte(`{"ok":true,"path":"` + r.URL.Path + `"}`))
		})

		var be Backend
		br, err := bridge.New(bridge.Config{
			TrustedOrigins: []string{"app://localhost"},
			SendJS: func(js string) error {
				if be == nil {
					return protocol.ErrClosed
				}
				return be.Eval(js)
			},
		})
		if err != nil {
			t.Fatalf("bridge.New: %v", err)
		}
		defer br.Close()

		type addReq struct {
			A int `json:"a"`
			B int `json:"b"`
		}
		type addResp struct {
			Sum int `json:"sum"`
		}
		bridge.BindFunc(br, "add", func(_ context.Context, req addReq) (addResp, error) {
			return addResp{Sum: req.A + req.B}, nil
		})

		pongCh := make(chan string, 4)
		unsubPong := bridge.OnEvent(br, "pong", func(_ context.Context, p struct {
			Seen string `json:"seen"`
		}) {
			pongCh <- p.Seen
		})
		defer unsubPong()

		loadCh := make(chan string, 16)
		urlCh := make(chan string, 16)
		newWinCh := make(chan string, 4)
		var navMu sync.Mutex
		var blockedSeen bool

		be, err = New(win, protocol.Options{
			DataDir:           wv2TestDataDir(t),
			URL:               "app://localhost/index.html",
			ScrollToContainer: true,
			UserScripts: []protocol.UserScript{
				{
					Source:        br.InitScript(),
					InjectionTime: protocol.InjectDocumentStart,
					Internal:      true,
				},
			},
			Schemes: []protocol.SchemeHandler{
				{Scheme: "app", Handler: mux},
			},
		}, protocol.Callbacks{
			OnNavigation: func(ev protocol.NavigationEvent) protocol.NavigationDecision {
				if strings.Contains(ev.URL, "/blocked") {
					navMu.Lock()
					blockedSeen = true
					navMu.Unlock()
					return protocol.NavigationCancel
				}
				return protocol.NavigationAllow
			},
			OnNewWindow: func(ev protocol.NewWindowEvent) {
				select {
				case newWinCh <- ev.URL:
				default:
				}
			},
			OnURLChanged: func(u string) {
				select {
				case urlCh <- u:
				default:
				}
			},
			OnLoadChanged: func(ev protocol.LoadEvent) {
				if ev.State == protocol.LoadFinished {
					select {
					case loadCh <- ev.URL:
					default:
					}
				}
			},
			OnMessage: func(ev protocol.MessageEvent) {
				go func() {
					_ = br.HandleRawMessage(context.Background(), ev)
				}()
			},
		})
		if err != nil {
			t.Fatalf("engine.New(custom scheme): %v", err)
		}
		defer be.Close()
		nvState.Set(be.NativeView())
		defer nvState.Set(nil)

		gotURL := waitSignal(t, loadCh, 15*time.Second, "app://localhost/index.html load")
		if gotURL != "app://localhost/index.html" {
			t.Fatalf("loaded URL = %q, want app://localhost/index.html", gotURL)
		}
		if be.URL() != "app://localhost/index.html" {
			t.Fatalf("be.URL() = %q, want app://localhost/index.html", be.URL())
		}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		// Verify secure custom scheme origin & fetch() from page.
		sec, err := be.EvalResult(ctx, `({secure: window.isSecureContext, origin: location.origin})`)
		if err != nil {
			t.Fatalf("EvalResult(secure/origin): %v", err)
		}
		var secInfo struct {
			Secure bool   `json:"secure"`
			Origin string `json:"origin"`
		}
		if err := json.Unmarshal([]byte(sec), &secInfo); err != nil {
			t.Fatalf("unmarshal secInfo %q: %v", sec, err)
		}
		if !secInfo.Secure || secInfo.Origin != "app://localhost" {
			t.Fatalf("custom scheme context = %+v, want {Secure:true Origin:app://localhost}", secInfo)
		}

		fetchRes, err := be.EvalResult(ctx, `(async () => {
			const r = await fetch("app://localhost/api/data");
			return { status: r.status, hdr: r.headers.get("X-Etch-Custom"), data: await r.json() };
		})()`)
		if err != nil {
			t.Fatalf("EvalResult(fetch app://): %v", err)
		}
		if !strings.Contains(fetchRes, `"status":200`) || !strings.Contains(fetchRes, `"hdr":"verified"`) || !strings.Contains(fetchRes, `"ok":true`) {
			t.Fatalf("fetch app://api/data = %s", fetchRes)
		}

		// Verify JS -> Go RPC (bridge.BindFunc).
		rpcRes, err := be.EvalResult(ctx, `window.__etchWebView.invoke("add", {a: 17, b: 25})`)
		if err != nil {
			t.Fatalf("JS->Go invoke(add): %v", err)
		}
		if rpcRes != `{"sum":42}` {
			t.Fatalf("JS->Go invoke(add) = %q, want {\"sum\":42}", rpcRes)
		}

		// Verify Go -> JS RPC (bridge.Invoke).
		type multResp struct {
			Product int `json:"product"`
		}
		mRes, err := bridge.Invoke[multResp](ctx, br, "multiply", map[string]int{"a": 6, "b": 7})
		if err != nil {
			t.Fatalf("Go->JS Invoke(multiply): %v", err)
		}
		if mRes.Product != 42 {
			t.Fatalf("Go->JS Invoke(multiply) = %+v, want {Product:42}", mRes)
		}

		// Verify Go -> JS Emit + JS -> Go OnEvent round-trip.
		if err := br.Emit("ping", map[string]string{"msg": "hello-win"}); err != nil {
			t.Fatalf("bridge.Emit: %v", err)
		}
		if seen := waitSignal(t, pongCh, 5*time.Second, "pong event"); seen != "hello-win" {
			t.Fatalf("pong seen = %q, want hello-win", seen)
		}

		// Verify ScrollToContainer wheel delegation: normal wheel returns false,
		// touchpad pinch (MK_CONTROL + fractional delta) returns true.
		wb := be.(*windowsBackend)
		del := &windowsEmbedDelegate{b: wb}
		etch.RunOnMain(func() {
			if del.OnMouse(wmMouseWheel, 0, uint32(120), 20, 20) {
				t.Errorf("OnMouse(WM_MOUSEWHEEL) with ScrollToContainer=true returned true, want false")
			}
			if !del.OnMouse(wmMouseWheel, mkControl, uint32(20), 20, 20) {
				t.Errorf("OnMouse(pinch WM_MOUSEWHEEL) returned false, want true")
			}
		})

		// Verify SetUserScripts preserves Internal bridge script and injects new script.
		if err := be.SetUserScripts([]protocol.UserScript{{
			Source:        `window.__customUserScriptRan = 123;`,
			InjectionTime: protocol.InjectDocumentStart,
		}}); err != nil {
			t.Fatalf("SetUserScripts: %v", err)
		}

		// Navigate to page2, verify navigation allow + user script + bridge preservation + history!
		if err := be.LoadURL("app://localhost/page2.html"); err != nil {
			t.Fatalf("LoadURL(page2): %v", err)
		}
		if u := waitSignal(t, loadCh, 10*time.Second, "page2 load"); u != "app://localhost/page2.html" {
			t.Fatalf("page2 URL = %q", u)
		}
		usVal, err := be.EvalResult(ctx, `({us: window.__customUserScriptRan, hasBridge: !!window.__etchWebView})`)
		if err != nil {
			t.Fatalf("EvalResult(userScript/bridge): %v", err)
		}
		var usOut struct {
			US        int  `json:"us"`
			HasBridge bool `json:"hasBridge"`
		}
		if err := json.Unmarshal([]byte(usVal), &usOut); err != nil || usOut.US != 123 || !usOut.HasBridge {
			t.Fatalf("user script + preserved bridge = %s (parsed=%+v, err=%v)", usVal, usOut, err)
		}

		// Verify NavigationCancel keeps us on page2.
		if err := be.LoadURL("app://localhost/blocked"); err != nil {
			t.Fatalf("LoadURL(blocked): %v", err)
		}
		waitCond(t, 5*time.Second, "OnNavigation cancel invoked", func() bool {
			navMu.Lock()
			defer navMu.Unlock()
			return blockedSeen
		})
		time.Sleep(150 * time.Millisecond)
		if be.URL() != "app://localhost/page2.html" {
			t.Fatalf("URL after cancelled navigation = %q, want page2.html", be.URL())
		}

		// Verify GoBack / GoForward history.
		waitCond(t, 5*time.Second, "CanGoBack() == true", be.CanGoBack)
		if err := be.GoBack(); err != nil {
			t.Fatalf("GoBack: %v", err)
		}
		if u := waitSignal(t, loadCh, 10*time.Second, "GoBack to index.html"); u != "app://localhost/index.html" {
			t.Fatalf("GoBack URL = %q", u)
		}
		waitCond(t, 5*time.Second, "CanGoForward() == true", be.CanGoForward)
		if err := be.GoForward(); err != nil {
			t.Fatalf("GoForward: %v", err)
		}
		if u := waitSignal(t, loadCh, 10*time.Second, "GoForward to page2.html"); u != "app://localhost/page2.html" {
			t.Fatalf("GoForward URL = %q", u)
		}

		// Verify OnNewWindow intercepts window.open.
		if err := be.Eval(`window.open("app://localhost/popup", "_blank")`); err != nil {
			t.Fatalf("Eval(window.open): %v", err)
		}
		if pop := waitSignal(t, newWinCh, 5*time.Second, "OnNewWindow"); pop != "app://localhost/popup" {
			t.Fatalf("OnNewWindow URL = %q, want app://localhost/popup", pop)
		}

		// Verify Zoom, Mute, DevTools, and ClearBrowsingData.
		if err := be.SetZoom(1.5); err != nil {
			t.Fatalf("SetZoom(1.5): %v", err)
		}
		if z := be.Zoom(); z != 1.5 {
			t.Fatalf("Zoom() = %v, want 1.5", z)
		}
		if err := be.SetZoom(1.0); err != nil {
			t.Fatalf("SetZoom(1.0): %v", err)
		}

		if err := be.SetMuted(true); err != nil {
			t.Fatalf("SetMuted(true): %v", err)
		}
		if !be.IsMuted() {
			t.Fatal("IsMuted() = false, want true")
		}
		if err := be.SetMuted(false); err != nil {
			t.Fatalf("SetMuted(false): %v", err)
		}
		if be.IsMuted() {
			t.Fatal("IsMuted() = true, want false")
		}

		if err := be.OpenDevTools(); !errors.Is(err, protocol.ErrUnsupported) {
			t.Fatalf("OpenDevTools(DevTools=false) = %v, want ErrUnsupported", err)
		}
		if err := be.CloseDevTools(); !errors.Is(err, protocol.ErrUnsupported) {
			t.Fatalf("CloseDevTools() = %v, want ErrUnsupported", err)
		}
		if err := be.ClearBrowsingData(ctx); err != nil {
			t.Fatalf("ClearBrowsingData: %v", err)
		}
	})

	t.Run("TranslucentAlphaGuard_And_DPI_MultiMonitor", func(t *testing.T) {
		// Initial Options.BackgroundColor must reject intermediate translucent alpha (0 < A < 255).
		if _, err := New(win, protocol.Options{
			DataDir:         wv2TestDataDir(t),
			BackgroundColor: "#10203080",
		}, protocol.Callbacks{}); !errors.Is(err, protocol.ErrUnsupported) {
			t.Fatalf("New(BackgroundColor=#10203080) = %v, want ErrUnsupported", err)
		}

		loaded := make(chan string, 8)
		be, err := New(win, protocol.Options{
			DataDir: wv2TestDataDir(t),
			HTML: `<!doctype html><html><head><style>
html,body{margin:0;padding:0;width:100%;height:100%;overflow:hidden;}
</style></head><body>
<script>
window.__clicks = [];
document.addEventListener("mousedown", function(e) {
	window.__clicks.push({x: e.clientX, y: e.clientY, dpr: window.devicePixelRatio, w: window.innerWidth, h: window.innerHeight});
});
</script>
</body></html>`,
		}, protocol.Callbacks{
			OnLoadChanged: func(ev protocol.LoadEvent) {
				if ev.State == protocol.LoadFinished {
					select {
					case loaded <- ev.URL:
					default:
					}
				}
			},
		})
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer be.Close()
		nvState.Set(be.NativeView())
		defer nvState.Set(nil)

		waitSignal(t, loaded, 15*time.Second, "DPI test page load")

		// Translucent intermediate alpha values must be rejected with ErrUnsupported;
		// transparent (#00000000 / "transparent") and opaque colors must succeed.
		for _, bad := range []string{"#10203080", "rgba(16, 32, 48, 0.5)", "light-dark(#ffffff, #10203080)"} {
			if err := be.SetBackgroundColor(bad); !errors.Is(err, protocol.ErrUnsupported) {
				t.Fatalf("SetBackgroundColor(%q) = %v, want ErrUnsupported", bad, err)
			}
		}
		for _, okColor := range []string{"#00000000", "transparent", "#102030", "light-dark(transparent, #102030)"} {
			if err := be.SetBackgroundColor(okColor); err != nil {
				t.Fatalf("SetBackgroundColor(%q) unexpected error: %v", okColor, err)
			}
		}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		wb := be.(*windowsBackend)
		del := &windowsEmbedDelegate{b: wb}

		// Verify 96 DPI (1.0x) bounds + rasterization scale + mouse hit mapping.
		etch.RunOnMain(func() {
			del.SetBounds(0, 0, 320, 240, 96, true)
		})
		waitCond(t, 5*time.Second, "DPR == 1.0 at 96 DPI", func() bool {
			v, err := be.EvalResult(ctx, `({dpr: window.devicePixelRatio, w: window.innerWidth, h: window.innerHeight})`)
			if err != nil {
				return false
			}
			var info struct {
				DPR float64 `json:"dpr"`
				W   int     `json:"w"`
				H   int     `json:"h"`
			}
			return json.Unmarshal([]byte(v), &info) == nil && info.DPR == 1.0 && info.W == 320 && info.H == 240
		})
		etch.RunOnMain(func() {
			del.OnMouse(wmMouseMove, 0, 0, 100, 60)
			del.OnMouse(wmLButtonDown, 0x0001, 0, 100, 60)
			del.OnMouse(wmLButtonUp, 0, 0, 100, 60)
		})
		waitCond(t, 5*time.Second, "96 DPI mousedown recorded", func() bool {
			v, err := be.EvalResult(ctx, `window.__clicks.length`)
			return err == nil && v == "1"
		})
		c1Raw, err := be.EvalResult(ctx, `window.__clicks[0]`)
		if err != nil {
			t.Fatalf("read click[0]: %v", err)
		}
		var c1 struct {
			X   float64 `json:"x"`
			Y   float64 `json:"y"`
			DPR float64 `json:"dpr"`
		}
		if err := json.Unmarshal([]byte(c1Raw), &c1); err != nil {
			t.Fatalf("unmarshal click[0] %q: %v", c1Raw, err)
		}
		if c1.X < 98 || c1.X > 102 || c1.Y < 58 || c1.Y > 62 {
			t.Fatalf("96 DPI click landed at (%.1f, %.1f), want ~(100, 60)", c1.X, c1.Y)
		}

		// Simulate WM_DPICHANGED / moving to a 150% (144 DPI) monitor:
		// physical bounds 480x360 at 144 DPI -> logical CSS viewport 320x240, DPR 1.5,
		// and physical click (150, 90) maps cleanly to CSS (100, 60).
		etch.RunOnMain(func() {
			del.SetBounds(0, 0, 480, 360, 144, true)
		})
		var appliedScale float64
		etch.RunOnMain(func() {
			if wb.controller3 != 0 {
				wv2Ctl3GetRasterizationScale(wb.controller3, &appliedScale)
			}
		})
		if wb.controller3 != 0 && (appliedScale < 1.49 || appliedScale > 1.51) {
			t.Fatalf("RasterizationScale after 144 DPI SetBounds = %v, want 1.5", appliedScale)
		}
		waitCond(t, 5*time.Second, "DPR == 1.5 at 144 DPI", func() bool {
			v, err := be.EvalResult(ctx, `({dpr: window.devicePixelRatio, w: window.innerWidth, h: window.innerHeight})`)
			if err != nil {
				return false
			}
			var info struct {
				DPR float64 `json:"dpr"`
				W   int     `json:"w"`
				H   int     `json:"h"`
			}
			return json.Unmarshal([]byte(v), &info) == nil && info.DPR == 1.5 && info.W == 320 && info.H == 240
		})
		etch.RunOnMain(func() {
			del.OnMouse(wmMouseMove, 0, 0, 150, 90)
			del.OnMouse(wmLButtonDown, 0x0001, 0, 150, 90)
			del.OnMouse(wmLButtonUp, 0, 0, 150, 90)
		})
		waitCond(t, 5*time.Second, "144 DPI mousedown recorded", func() bool {
			v, err := be.EvalResult(ctx, `window.__clicks.length`)
			return err == nil && v == "2"
		})
		c2Raw, err := be.EvalResult(ctx, `window.__clicks[1]`)
		if err != nil {
			t.Fatalf("read click[1]: %v", err)
		}
		var c2 struct {
			X   float64 `json:"x"`
			Y   float64 `json:"y"`
			DPR float64 `json:"dpr"`
		}
		if err := json.Unmarshal([]byte(c2Raw), &c2); err != nil {
			t.Fatalf("unmarshal click[1] %q: %v", c2Raw, err)
		}
		if c2.X < 98 || c2.X > 102 || c2.Y < 58 || c2.Y > 62 {
			t.Fatalf("144 DPI click (phys 150,90) landed at CSS (%.1f, %.1f), want ~(100, 60)", c2.X, c2.Y)
		}
		t.Logf("DPI multi-monitor verified: 96 DPI click=(%.1f,%.1f) dpr=%.1f; 144 DPI click=(%.1f,%.1f) dpr=%.1f scale=%.2f",
			c1.X, c1.Y, c1.DPR, c2.X, c2.Y, c2.DPR, appliedScale)

		// Restore 96 DPI cleanly.
		etch.RunOnMain(func() {
			del.SetBounds(0, 0, 320, 240, 96, true)
		})
	})

	t.Run("ProcessFailed_Resilience_And_Recovery", func(t *testing.T) {
		baseline := activeCOMHandlerCount()
		loaded := make(chan string, 16)
		procFailed := make(chan protocol.ProcessFailedEvent, 8)

		be, err := New(win, protocol.Options{
			DataDir: wv2TestDataDir(t),
			HTML:    `<!doctype html><html><head><title>BeforeCrash</title></head><body>alive</body></html>`,
		}, protocol.Callbacks{
			OnLoadChanged: func(ev protocol.LoadEvent) {
				if ev.State == protocol.LoadFinished {
					select {
					case loaded <- ev.URL:
					default:
					}
				}
			},
			OnProcessFailed: func(ev protocol.ProcessFailedEvent) {
				select {
				case procFailed <- ev:
				default:
				}
			},
		})
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer be.Close()
		nvState.Set(be.NativeView())
		defer nvState.Set(nil)

		waitSignal(t, loaded, 15*time.Second, "initial page before crash")

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if v, err := be.EvalResult(ctx, "1 + 1"); err != nil || v != "2" {
			t.Fatalf("pre-crash EvalResult = (%q, %v), want (\"2\", nil)", v, err)
		}

		// Launch an in-flight EvalResult (never-resolving Promise) and then crash the
		// renderer via CDP Page.crash; verify OnProcessFailed fires, the in-flight
		// EvalResult fails promptly without hanging, and Reload/LoadHTML recovers!
		wb := be.(*windowsBackend)
		inflightErr := make(chan error, 1)
		go func() {
			_, err := be.EvalResult(ctx, `new Promise(() => {})`)
			inflightErr <- err
		}()
		waitCond(t, 3*time.Second, "in-flight EvalResult registered", func() bool {
			wb.asyncMu.Lock()
			defer wb.asyncMu.Unlock()
			return len(wb.asyncWaiters) > 0
		})
		time.Sleep(40 * time.Millisecond)

		etch.RunOnMain(func() {
			wb.callDevToolsMain("Page.crash", "{}", nil)
		})

		select {
		case ev := <-procFailed:
			if ev.Kind != protocol.ProcessFailureCrashed || !ev.Recoverable {
				t.Fatalf("OnProcessFailed = %+v, want Kind=crashed Recoverable=true", ev)
			}
			t.Logf("Live renderer crash fired OnProcessFailed: %+v", ev)
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for OnProcessFailed after Page.crash")
		}

		select {
		case err := <-inflightErr:
			if err == nil {
				t.Fatal("in-flight EvalResult succeeded across renderer crash, want error")
			}
			t.Logf("In-flight EvalResult failed cleanly on crash: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("in-flight EvalResult hung after renderer crash")
		}

		// Drain stale load notifications, then recover by loading fresh HTML.
		for len(loaded) > 0 {
			<-loaded
		}
		if err := be.LoadHTML(`<!doctype html><html><head><title>AfterRecovery</title></head><body>recovered</body></html>`, ""); err != nil {
			t.Fatalf("LoadHTML recovery: %v", err)
		}
		waitSignal(t, loaded, 15*time.Second, "recovered page load")
		if v, err := be.EvalResult(ctx, "21 * 2"); err != nil || v != "42" {
			t.Fatalf("post-recovery EvalResult = (%q, %v), want (\"42\", nil)", v, err)
		}

		// Also verify browser-process-exited path fails waiters and allows clean Close().
		browserWaitErr := make(chan error, 1)
		go func() {
			_, err := be.EvalResult(ctx, `new Promise(() => {})`)
			browserWaitErr <- err
		}()
		waitCond(t, 3*time.Second, "second in-flight EvalResult registered", func() bool {
			wb.asyncMu.Lock()
			defer wb.asyncMu.Unlock()
			return len(wb.asyncWaiters) > 0
		})
		etch.RunOnMain(func() {
			wb.handleProcessFailedMain(processFailedBrowserExited)
		})
		select {
		case ev := <-procFailed:
			if ev.Kind != protocol.ProcessFailureKilled || ev.Recoverable {
				t.Fatalf("browser-exited OnProcessFailed = %+v, want Kind=killed Recoverable=false", ev)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("missing browser-exited OnProcessFailed event")
		}
		select {
		case err := <-browserWaitErr:
			if err == nil || !strings.Contains(err.Error(), "browser-process-exited") {
				t.Fatalf("browser-exited waiter err = %v, want browser-process-exited", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("browser-exited in-flight EvalResult hung")
		}

		if err := be.Close(); err != nil {
			t.Fatalf("Close after process failure: %v", err)
		}
		waitCond(t, 5*time.Second, "COM handlers returned to baseline after crash+close", func() bool {
			return activeCOMHandlerCount() <= baseline
		})
	})

	t.Run("Ephemeral_EarlyClose_And_ZeroLeak", func(t *testing.T) {
		// Early close cancels queued pre-ready EvalResult with ErrClosed.
		closedCh := make(chan struct{}, 1)
		early, err := New(win, protocol.Options{
			Ephemeral:   true,
			Transparent: true,
			DataDir:     wv2TestDataDir(t),
		}, protocol.Callbacks{
			OnClosed: func() {
				select {
				case closedCh <- struct{}{}:
				default:
				}
			},
		})
		if err != nil {
			t.Fatalf("New(ephemeral): %v", err)
		}
		evalErrCh := make(chan error, 1)
		go func() {
			_, err := early.EvalResult(context.Background(), "1+1")
			evalErrCh <- err
		}()
		time.Sleep(15 * time.Millisecond)
		if err := early.Close(); err != nil {
			t.Fatalf("early.Close: %v", err)
		}
		select {
		case err := <-evalErrCh:
			if !errors.Is(err, protocol.ErrClosed) {
				t.Fatalf("pre-ready EvalResult after Close = %v, want ErrClosed", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("pre-ready EvalResult hung after Close()")
		}
		select {
		case <-closedCh:
		case <-time.After(2 * time.Second):
			t.Fatal("OnClosed callback did not fire")
		}
		if !early.IsClosed() {
			t.Fatal("IsClosed() = false after Close()")
		}

		// Create/close lifecycle loop proving zero leaked COM handlers.
		sharedDir := wv2TestDataDir(t)
		baseline := activeCOMHandlerCount()
		for i := range 3 {
			loaded := make(chan string, 4)
			be, err := New(win, protocol.Options{
				DataDir:   sharedDir,
				Ephemeral: true,
				HTML:      fmt.Sprintf(`<!doctype html><html><title>Iter %d</title><body>%d</body></html>`, i, i),
			}, protocol.Callbacks{
				OnLoadChanged: func(ev protocol.LoadEvent) {
					if ev.State == protocol.LoadFinished {
						select {
						case loaded <- ev.URL:
						default:
						}
					}
				},
			})
			if err != nil {
				t.Fatalf("iter %d New: %v", i, err)
			}
			waitSignal(t, loaded, 15*time.Second, fmt.Sprintf("iter %d load", i))
			if err := be.Close(); err != nil {
				t.Fatalf("iter %d Close: %v", i, err)
			}
		}
		waitCond(t, 5*time.Second, "COM handlers released back to baseline", func() bool {
			return activeCOMHandlerCount() <= baseline
		})
		t.Logf("COM handler leak check passed (baseline=%d, after=%d)", baseline, activeCOMHandlerCount())
	})
}

func TestWindowsBackgroundAlphaGuardAndDPIHelpers(t *testing.T) {
	t.Parallel()

	for _, okStr := range []string{"transparent", "#00000000", "rgba(0,0,0,0)", "#102030", "#102030ff", "light-dark(#fff, #102030)", "light-dark(transparent, #102030)"} {
		bg, err := protocol.ParseBackground(okStr)
		if err != nil {
			t.Fatalf("ParseBackground(%q): %v", okStr, err)
		}
		if err := validateWV2BackgroundAlpha(bg, okStr); err != nil {
			t.Fatalf("validateWV2BackgroundAlpha(%q) unexpected err: %v", okStr, err)
		}
	}
	for _, badStr := range []string{"#10203080", "#1234", "rgba(16, 32, 48, 0.5)", "light-dark(#ffffff, rgba(0, 0, 0, 0.25))"} {
		bg, err := protocol.ParseBackground(badStr)
		if err != nil {
			t.Fatalf("ParseBackground(%q): %v", badStr, err)
		}
		if err := validateWV2BackgroundAlpha(bg, badStr); !errors.Is(err, protocol.ErrUnsupported) {
			t.Fatalf("validateWV2BackgroundAlpha(%q) = %v, want ErrUnsupported", badStr, err)
		}
	}

	if got := wv2ScaleForDPI(0); got != 1.0 {
		t.Fatalf("wv2ScaleForDPI(0) = %v, want 1.0", got)
	}
	if got := wv2ScaleForDPI(96); got != 1.0 {
		t.Fatalf("wv2ScaleForDPI(96) = %v, want 1.0", got)
	}
	if got := wv2ScaleForDPI(144); got != 1.5 {
		t.Fatalf("wv2ScaleForDPI(144) = %v, want 1.5", got)
	}
	if got := wv2ScaleForDPI(192); got != 2.0 {
		t.Fatalf("wv2ScaleForDPI(192) = %v, want 2.0", got)
	}

	evBrowser := classifyWV2ProcessFailure(processFailedBrowserExited)
	if evBrowser.Kind != protocol.ProcessFailureKilled || evBrowser.Recoverable {
		t.Fatalf("classify(browserExited) = %+v", evBrowser)
	}
	evRender := classifyWV2ProcessFailure(processFailedRenderExited)
	if evRender.Kind != protocol.ProcessFailureCrashed || !evRender.Recoverable {
		t.Fatalf("classify(renderExited) = %+v", evRender)
	}
	evUnresp := classifyWV2ProcessFailure(processFailedRenderUnresp)
	if evUnresp.Kind != protocol.ProcessFailureUnresponsive || !evUnresp.Recoverable {
		t.Fatalf("classify(renderUnresp) = %+v", evUnresp)
	}
}
