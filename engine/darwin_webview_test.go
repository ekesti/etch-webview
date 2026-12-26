//go:build darwin && !ios

package engine_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"ekesti.dev/etch"
	"ekesti.dev/etch/native/macos"
	"ekesti.dev/etch/ui"

	"ekesti.dev/etch-webview/bridge"
	"ekesti.dev/etch-webview/engine"
	"ekesti.dev/etch-webview/protocol"
	"ekesti.dev/etch-webview/view"
)

func init() {
	runtime.LockOSThread()
}

func TestMain(m *testing.M) {
	macos.SetActivationPolicy(macos.Prohibited)
	etch.App.SetName("EtchWebViewDarwinTest")
	etch.App.OnWindowAllClosed(func() {})

	var exitCode int
	etch.App.WhenReady(func() {
		go func() {
			exitCode = m.Run()
			etch.App.Quit()
		}()
	})
	if err := etch.App.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "etch.App.Run: %v\n", err)
		os.Exit(1)
	}
	os.Exit(exitCode)
}

type darwinTestHost struct {
	win   *etch.Window
	nv    *ui.State[*etch.NativeView]
	ready chan struct{}
}

func newDarwinTestHost(t *testing.T, width, height int, hidden bool) *darwinTestHost {
	t.Helper()
	nvState := ui.NewState[*etch.NativeView](nil)
	ready := make(chan struct{}, 1)

	root := ui.New(func(c *ui.Ctx) {
		nv := nvState.Get(c)
		ui.Box(c).Fill().Bg(ui.Hex(0x111827)).Body(func() {
			if nv != nil && !nv.IsDestroyed() {
				ui.NativeView(c, nv).Fill()
			}
		})
	})

	win, err := etch.NewWindow(etch.WindowOptions{
		Title:   "DarwinWKTest",
		Width:   width,
		Height:  height,
		Hidden:  hidden,
		Content: root.Content(),
	})
	if err != nil {
		t.Fatalf("etch.NewWindow: %v", err)
	}
	win.OnReadyToShow(func() {
		select {
		case ready <- struct{}{}:
		default:
		}
	})
	t.Cleanup(func() {
		if !win.IsDestroyed() {
			win.Destroy()
		}
	})
	return &darwinTestHost{win: win, nv: nvState, ready: ready}
}

func (h *darwinTestHost) mount(nv *etch.NativeView) {
	h.nv.Set(nv)
}

func (h *darwinTestHost) waitReady(t *testing.T) {
	t.Helper()
	select {
	case <-h.ready:
	case <-time.After(5 * time.Second):
		// Hidden windows may still deliver frames promptly; continue if already laid out.
	}
}

func waitForLoadFinished(t *testing.T, ch <-chan protocol.LoadEvent) protocol.LoadEvent {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case ev := <-ch:
			if ev.State == protocol.LoadFinished {
				return ev
			}
			if ev.State == protocol.LoadFailed {
				t.Fatalf("unexpected LoadFailed for %q: %v", ev.URL, ev.Err)
			}
		case <-deadline:
			t.Fatal("timed out waiting for LoadFinished")
		}
	}
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func waitUntilDiag(t *testing.T, timeout time.Duration, desc string, cond func() (bool, string)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		ok, diag := cond()
		if ok {
			return
		}
		last = diag
		time.Sleep(15 * time.Millisecond)
	}
	if last != "" {
		t.Fatalf("timed out waiting for %s (last: %s)", desc, last)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestDarwinProbe(t *testing.T) {
	info := engine.Probe()
	if info.Engine != "WKWebView" {
		t.Fatalf("Probe().Engine = %q, want WKWebView", info.Engine)
	}
	if !info.Available {
		t.Fatalf("Probe().Available = false (hint: %q), want true", info.InstallHint)
	}
	if info.InlineMode != "native-view" {
		t.Fatalf("Probe().InlineMode = %q, want native-view", info.InlineMode)
	}
	if info.Version == "" {
		t.Fatal("Probe().Version is empty, want live WebKit bundle version")
	}
}

func TestDarwinHTMLAndEvalResult(t *testing.T) {
	host := newDarwinTestHost(t, 320, 240, true)

	loadCh := make(chan protocol.LoadEvent, 16)
	titleCh := make(chan string, 16)

	be, err := engine.New(host.win, protocol.Options{
		HTML:      `<!doctype html><html><head><title>Hello Darwin</title></head><body><h1 id="h">Etch</h1></body></html>`,
		Ephemeral: true,
	}, protocol.Callbacks{
		OnLoadChanged:  func(ev protocol.LoadEvent) { loadCh <- ev },
		OnTitleChanged: func(title string) { titleCh <- title },
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer be.Close()

	nv := be.NativeView()
	if nv == nil {
		t.Fatal("NativeView() is nil on darwin")
	}
	handles, ok := macos.EmbeddedViewHandles(nv)
	if !ok || handles.NSView == 0 || handles.NSWindow == 0 {
		t.Fatalf("EmbeddedViewHandles = (%+v, %v), want non-zero NSView and NSWindow", handles, ok)
	}
	host.mount(nv)

	waitForLoadFinished(t, loadCh)
	waitUntil(t, 3*time.Second, "title == Hello Darwin", func() bool {
		return be.Title() == "Hello Darwin"
	})
	if be.IsLoading() {
		t.Fatal("IsLoading() = true after LoadFinished")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Synchronous expression types.
	cases := []struct {
		js   string
		want string
	}{
		{`1 + 2`, `3`},
		{`document.title`, `"Hello Darwin"`},
		{`true`, `true`},
		{`false`, `false`},
		{`null`, `null`},
		{`undefined`, `null`},
		{`let a = 6; a * 7`, `42`},
		{`var onlyDecl = 1;`, `null`},
		{`Promise.resolve(123)`, `123`},
		{`Promise.resolve("async-ok")`, `"async-ok"`},
	}
	for _, tc := range cases {
		got, err := be.EvalResult(ctx, tc.js)
		if err != nil {
			t.Fatalf("EvalResult(%q) error: %v", tc.js, err)
		}
		if got != tc.want {
			t.Errorf("EvalResult(%q) = %s, want %s", tc.js, got, tc.want)
		}
	}

	// Structured JSON object result.
	objRaw, err := be.EvalResult(ctx, `({num: 7, flag: true, items: ["a", null]})`)
	if err != nil {
		t.Fatalf("EvalResult(object): %v", err)
	}
	var decoded struct {
		Num   int   `json:"num"`
		Flag  bool  `json:"flag"`
		Items []any `json:"items"`
	}
	if err := json.Unmarshal([]byte(objRaw), &decoded); err != nil {
		t.Fatalf("unmarshal object result %q: %v", objRaw, err)
	}
	if decoded.Num != 7 || !decoded.Flag || len(decoded.Items) != 2 || decoded.Items[0] != "a" || decoded.Items[1] != nil {
		t.Fatalf("unexpected decoded object: %+v", decoded)
	}

	// JS exception returns *protocol.EvalError wrapping ErrEvalFailed.
	_, err = be.EvalResult(ctx, `(() => { throw new Error("darwin-boom"); })()`)
	var evalErr *protocol.EvalError
	if !errors.Is(err, protocol.ErrEvalFailed) || !errors.As(err, &evalErr) || !strings.Contains(evalErr.Message, "darwin-boom") {
		t.Fatalf("EvalResult(throw) err = %v, want *EvalError containing darwin-boom", err)
	}

	// Statement-level throw also returns *protocol.EvalError.
	_, err = be.EvalResult(ctx, `throw new Error("stmt-boom")`)
	if !errors.Is(err, protocol.ErrEvalFailed) || !strings.Contains(err.Error(), "stmt-boom") {
		t.Fatalf("EvalResult(stmt throw) err = %v, want ErrEvalFailed containing stmt-boom", err)
	}

	// Context cancellation.
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if _, err := be.EvalResult(canceledCtx, `1 + 1`); !errors.Is(err, context.Canceled) {
		t.Fatalf("EvalResult(canceled) err = %v, want context.Canceled", err)
	}

	// Eval mutating document.title fires KVO OnTitleChanged.
	if err := be.Eval(`document.title = "Updated Darwin Title"`); err != nil {
		t.Fatalf("Eval: %v", err)
	}
	waitUntil(t, 3*time.Second, "title update via Eval", func() bool {
		return be.Title() == "Updated Darwin Title"
	})

	// Also verify EvalResult works safely when called from the macOS main thread!
	var mainRes string
	var mainErr error
	etch.RunOnMain(func() {
		mainRes, mainErr = be.EvalResult(ctx, `20 + 22`)
	})
	if mainErr != nil || mainRes != "42" {
		t.Fatalf("main-thread EvalResult = (%q, %v), want (\"42\", nil)", mainRes, mainErr)
	}
}

func TestDarwinCustomSchemeAndRPCBridge(t *testing.T) {
	host := newDarwinTestHost(t, 400, 300, true)

	mux := http.NewServeMux()
	mux.HandleFunc("/index.html", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html>
<html>
<head><title>App Scheme</title></head>
<body>
<script>
window.__etchWebView.handle("multiply", function(p) {
	return { product: p.x * p.y };
});
window.__etchWebView.on("ping-go-to-js", function(p) {
	window.__etchWebView.emit("pong-js-to-go", { echo: p.msg });
});
</script>
</body>
</html>`)
	})
	mux.HandleFunc("/api/echo", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"method":%q,"body":%q}`, r.Method, string(body))
	})
	mux.HandleFunc("/range.txt", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "0123456789")
	})
	mux.HandleFunc("/stream.txt", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		flusher, _ := w.(http.Flusher)
		for _, part := range []string{"chunk1-", "chunk2-", "chunk3"} {
			_, _ = io.WriteString(w, part)
			if flusher != nil {
				flusher.Flush()
			}
		}
	})
	slowStarted := make(chan struct{}, 1)
	slowCanceled := make(chan struct{}, 1)
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "<html><body>loading...")
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case slowStarted <- struct{}{}:
		default:
		}
		<-r.Context().Done()
		select {
		case slowCanceled <- struct{}{}:
		default:
		}
	})

	loadCh := make(chan protocol.LoadEvent, 16)
	wv, err := view.New(host.win, view.Options{
		Options: protocol.Options{
			URL:            "app://localhost/index.html",
			Ephemeral:      true,
			TrustedOrigins: []string{"app://localhost"},
			Schemes: []protocol.SchemeHandler{
				{Scheme: "app", Handler: mux},
			},
		},
		Callbacks: protocol.Callbacks{
			OnLoadChanged: func(ev protocol.LoadEvent) { loadCh <- ev },
		},
	})
	if err != nil {
		t.Fatalf("view.New: %v", err)
	}
	defer wv.Close()
	host.mount(wv.NativeView())

	waitForLoadFinished(t, loadCh)
	if got := wv.URL(); got != "app://localhost/index.html" {
		t.Fatalf("URL() = %q, want app://localhost/index.html", got)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Verify POST fetch with request body via WKURLSchemeHandler.
	echoRaw, err := wv.EvalResult(ctx, `fetch("app://localhost/api/echo", {method:"POST", body:"hello-scheme"}).then(r => r.json())`)
	if err != nil {
		t.Fatalf("scheme POST fetch: %v", err)
	}
	var echoResp struct {
		Method string `json:"method"`
		Body   string `json:"body"`
	}
	if err := json.Unmarshal([]byte(echoRaw), &echoResp); err != nil {
		t.Fatalf("unmarshal echoResp %q: %v", echoRaw, err)
	}
	if echoResp.Method != "POST" || echoResp.Body != "hello-scheme" {
		t.Fatalf("echoResp = %+v, want POST/hello-scheme", echoResp)
	}

	// Verify Range request (206 Partial Content) via ServeSchemeRequest slicing.
	rangeRaw, err := wv.EvalResult(ctx, `fetch("app://localhost/range.txt", {headers:{Range:"bytes=2-5"}}).then(async r => ({status: r.status, text: await r.text()}))`)
	if err != nil {
		t.Fatalf("scheme Range fetch: %v", err)
	}
	var rangeResp struct {
		Status int    `json:"status"`
		Text   string `json:"text"`
	}
	if err := json.Unmarshal([]byte(rangeRaw), &rangeResp); err != nil {
		t.Fatalf("unmarshal rangeResp %q: %v", rangeRaw, err)
	}
	if rangeResp.Status != 206 || rangeResp.Text != "2345" {
		t.Fatalf("rangeResp = %+v, want status=206 text=2345", rangeResp)
	}

	// Verify streamed chunked response.
	streamRaw, err := wv.EvalResult(ctx, `fetch("app://localhost/stream.txt").then(r => r.text())`)
	if err != nil {
		t.Fatalf("scheme stream fetch: %v", err)
	}
	if streamRaw != `"chunk1-chunk2-chunk3"` {
		t.Fatalf("streamRaw = %s, want %q", streamRaw, "chunk1-chunk2-chunk3")
	}

	// Bidirectional RPC: JS -> Go BindFunc.
	type addReq struct {
		A int `json:"a"`
		B int `json:"b"`
	}
	type addResp struct {
		Sum int `json:"sum"`
	}
	bridge.BindFunc(wv.Bridge(), "add", func(ctx context.Context, req addReq) (addResp, error) {
		// Also verify re-entrant EvalResult inside a Go RPC handler never deadlocks!
		titleJSON, err := wv.EvalResult(ctx, `document.title`)
		if err != nil {
			return addResp{}, err
		}
		if titleJSON != `"App Scheme"` {
			return addResp{}, fmt.Errorf("unexpected re-entrant title %s", titleJSON)
		}
		return addResp{Sum: req.A + req.B}, nil
	})
	sumRaw, err := wv.EvalResult(ctx, `window.__etchWebView.invoke("add", {a: 19, b: 23})`)
	if err != nil {
		t.Fatalf("JS->Go invoke(add): %v", err)
	}
	if sumRaw != `{"sum":42}` {
		t.Fatalf("JS->Go invoke(add) = %s, want {\"sum\":42}", sumRaw)
	}

	// Bidirectional RPC: Go -> JS bridge.Invoke.
	type mulResp struct {
		Product int `json:"product"`
	}
	mul, err := bridge.Invoke[mulResp](ctx, wv.Bridge(), "multiply", map[string]int{"x": 6, "y": 7})
	if err != nil {
		t.Fatalf("Go->JS Invoke(multiply): %v", err)
	}
	if mul.Product != 42 {
		t.Fatalf("multiply product = %d, want 42", mul.Product)
	}

	// Bidirectional Events: Go Emit -> JS on -> JS emit -> Go OnEvent.
	type pongPayload struct {
		Echo string `json:"echo"`
	}
	pongCh := make(chan string, 1)
	off := bridge.OnEvent(wv.Bridge(), "pong-js-to-go", func(_ context.Context, p pongPayload) {
		pongCh <- p.Echo
	})
	defer off()
	if err := wv.Bridge().Emit("ping-go-to-js", map[string]string{"msg": "darwin-event-ok"}); err != nil {
		t.Fatalf("Bridge.Emit: %v", err)
	}
	select {
	case got := <-pongCh:
		if got != "darwin-event-ok" {
			t.Fatalf("pong echo = %q, want darwin-event-ok", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for pong-js-to-go event")
	}

	// SetUserScripts must preserve internal bridge script across reload!
	if err := wv.SetUserScripts([]protocol.UserScript{{
		Source:        `window.__etchCustomInjected = 777;`,
		InjectionTime: protocol.InjectDocumentStart,
	}}); err != nil {
		t.Fatalf("SetUserScripts: %v", err)
	}
	if err := wv.Reload(true); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	waitForLoadFinished(t, loadCh)

	markerRaw, err := wv.EvalResult(ctx, `window.__etchCustomInjected`)
	if err != nil || markerRaw != "777" {
		t.Fatalf("custom user script after SetUserScripts = (%q, %v), want (\"777\", nil)", markerRaw, err)
	}
	sumAfter, err := wv.EvalResult(ctx, `window.__etchWebView.invoke("add", {a: 10, b: 5})`)
	if err != nil || sumAfter != `{"sum":15}` {
		t.Fatalf("bridge after SetUserScripts = (%q, %v), want ({\"sum\":15}, nil)", sumAfter, err)
	}

	// Verify StopLoading() cancels an in-flight slow custom scheme handler cleanly via stopURLSchemeTask:.
	if err := wv.LoadURL("app://localhost/slow"); err != nil {
		t.Fatalf("LoadURL(slow): %v", err)
	}
	select {
	case <-slowStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for slow scheme handler to start")
	}
	if err := wv.StopLoading(); err != nil {
		t.Fatalf("StopLoading: %v", err)
	}
	select {
	case <-slowCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for StopLoading to cancel slow scheme handler context")
	}
}

func TestDarwinNavigationAllowCancelBackForwardAndNewWindow(t *testing.T) {
	host := newDarwinTestHost(t, 360, 240, true)

	mux := http.NewServeMux()
	mux.HandleFunc("/page1", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<!doctype html><html><head><title>Page 1</title></head><body><a id="blank" href="app://localhost/popup" target="_blank">Popup</a></body></html>`)
	})
	mux.HandleFunc("/page2", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<!doctype html><html><head><title>Page 2</title></head><body>Page 2</body></html>`)
	})
	mux.HandleFunc("/blocked", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<!doctype html><html><head><title>Blocked</title></head><body>Should not load</body></html>`)
	})

	loadCh := make(chan protocol.LoadEvent, 32)
	urlCh := make(chan string, 32)
	newWinCh := make(chan protocol.NewWindowEvent, 4)
	var blockedSeen atomic.Bool

	be, err := engine.New(host.win, protocol.Options{
		URL:       "app://localhost/page1",
		Ephemeral: true,
		Schemes:   []protocol.SchemeHandler{{Scheme: "app", Handler: mux}},
	}, protocol.Callbacks{
		OnNavigation: func(ev protocol.NavigationEvent) protocol.NavigationDecision {
			if strings.HasSuffix(ev.URL, "/blocked") {
				blockedSeen.Store(true)
				return protocol.NavigationCancel
			}
			return protocol.NavigationAllow
		},
		OnNewWindow: func(ev protocol.NewWindowEvent) {
			newWinCh <- ev
		},
		OnLoadChanged: func(ev protocol.LoadEvent) { loadCh <- ev },
		OnURLChanged:  func(u string) { urlCh <- u },
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer be.Close()
	host.mount(be.NativeView())

	waitForLoadFinished(t, loadCh)
	if be.URL() != "app://localhost/page1" {
		t.Fatalf("URL = %q, want page1", be.URL())
	}

	// Navigate to page2.
	if err := be.LoadURL("app://localhost/page2"); err != nil {
		t.Fatalf("LoadURL(page2): %v", err)
	}
	waitForLoadFinished(t, loadCh)
	waitUntil(t, 3*time.Second, "CanGoBack on page2", func() bool {
		return be.URL() == "app://localhost/page2" && be.CanGoBack() && !be.CanGoForward()
	})

	// Attempt blocked navigation — must be cancelled by OnNavigation.
	if err := be.LoadURL("app://localhost/blocked"); err != nil {
		t.Fatalf("LoadURL(blocked): %v", err)
	}
	waitUntil(t, 3*time.Second, "OnNavigation blocked callback", func() bool {
		return blockedSeen.Load()
	})
	time.Sleep(150 * time.Millisecond)
	if be.URL() != "app://localhost/page2" {
		t.Fatalf("URL changed to %q despite NavigationCancel", be.URL())
	}

	// GoBack -> page1.
	if err := be.GoBack(); err != nil {
		t.Fatalf("GoBack: %v", err)
	}
	waitForLoadFinished(t, loadCh)
	waitUntil(t, 3*time.Second, "back to page1", func() bool {
		return be.URL() == "app://localhost/page1" && be.CanGoForward()
	})

	// Trigger target="_blank" popup -> OnNewWindow.
	if err := be.Eval(`document.getElementById("blank").click()`); err != nil {
		t.Fatalf("Eval click blank: %v", err)
	}
	select {
	case nw := <-newWinCh:
		if nw.URL != "app://localhost/popup" {
			t.Fatalf("OnNewWindow URL = %q, want app://localhost/popup", nw.URL)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for OnNewWindow")
	}

	// GoForward -> page2.
	if err := be.GoForward(); err != nil {
		t.Fatalf("GoForward: %v", err)
	}
	waitForLoadFinished(t, loadCh)
	waitUntil(t, 3*time.Second, "forward to page2", func() bool {
		return be.URL() == "app://localhost/page2"
	})
}

func TestDarwinZoomMuteDevToolsUserAgentAndClearData(t *testing.T) {
	host := newDarwinTestHost(t, 360, 240, true)

	// Validation checks: reserved scheme & invalid color fail fast.
	if _, err := engine.New(host.win, protocol.Options{
		Schemes: []protocol.SchemeHandler{{Scheme: "https", Handler: http.NotFoundHandler()}},
	}, protocol.Callbacks{}); !errors.Is(err, protocol.ErrInvalidScheme) {
		t.Fatalf("reserved scheme err = %v, want ErrInvalidScheme", err)
	}
	if _, err := engine.New(host.win, protocol.Options{
		BackgroundColor: "definitely-not-a-color",
	}, protocol.Callbacks{}); !errors.Is(err, protocol.ErrInvalidColor) {
		t.Fatalf("invalid BackgroundColor err = %v, want ErrInvalidColor", err)
	}

	// DevTools disabled -> ErrUnsupported.
	beNoDT, err := engine.New(host.win, protocol.Options{Ephemeral: true}, protocol.Callbacks{})
	if err != nil {
		t.Fatalf("engine.New(no DevTools): %v", err)
	}
	if err := beNoDT.OpenDevTools(); !errors.Is(err, protocol.ErrUnsupported) {
		t.Fatalf("OpenDevTools(disabled) = %v, want ErrUnsupported", err)
	}
	_ = beNoDT.Close()

	// Persistent DataDir + DevTools + UserAgent + Zoom + Mute + ClearBrowsingData.
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<!doctype html><html><body>storage test</body></html>`)
	})

	loadCh := make(chan protocol.LoadEvent, 16)
	dataDir := t.TempDir()
	be, err := engine.New(host.win, protocol.Options{
		URL:                  "app://localhost/",
		UserAgent:            "EtchWebViewTestAgent/1.0",
		DevTools:             true,
		Zoom:                 1.25,
		DataDir:              dataDir,
		Autoplay:             protocol.AutoplayAllow,
		BackgroundThrottling: protocol.ThrottlingDisabled,
		Schemes:              []protocol.SchemeHandler{{Scheme: "app", Handler: mux}},
	}, protocol.Callbacks{
		OnLoadChanged: func(ev protocol.LoadEvent) { loadCh <- ev },
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer be.Close()
	host.mount(be.NativeView())
	waitForLoadFinished(t, loadCh)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// UserAgent
	ua, err := be.EvalResult(ctx, `navigator.userAgent`)
	if err != nil || ua != `"EtchWebViewTestAgent/1.0"` {
		t.Fatalf("navigator.userAgent = (%q, %v), want EtchWebViewTestAgent/1.0", ua, err)
	}

	// Zoom
	if be.Zoom() != 1.25 {
		t.Fatalf("initial Zoom() = %v, want 1.25", be.Zoom())
	}
	if err := be.SetZoom(1.75); err != nil {
		t.Fatalf("SetZoom(1.75): %v", err)
	}
	if be.Zoom() != 1.75 {
		t.Fatalf("Zoom() after SetZoom = %v, want 1.75", be.Zoom())
	}
	if err := be.SetZoom(0); err == nil {
		t.Fatal("SetZoom(0) succeeded, want error")
	}

	// Mute
	if be.IsMuted() {
		t.Fatal("initial IsMuted() = true, want false")
	}
	if err := be.SetMuted(true); err != nil || !be.IsMuted() {
		t.Fatalf("SetMuted(true): err=%v isMuted=%v", err, be.IsMuted())
	}
	if err := be.SetMuted(false); err != nil || be.IsMuted() {
		t.Fatalf("SetMuted(false): err=%v isMuted=%v", err, be.IsMuted())
	}

	// DevTools open / close (does not crash on macOS 27).
	if err := be.OpenDevTools(); err != nil {
		t.Fatalf("OpenDevTools: %v", err)
	}
	_ = be.IsDevToolsOpen()
	if err := be.CloseDevTools(); err != nil {
		t.Fatalf("CloseDevTools: %v", err)
	}

	// ClearBrowsingData clears localStorage cleanly on this DataDir store.
	if got, err := be.EvalResult(ctx, `(localStorage.setItem("k", "v"), localStorage.getItem("k"))`); err != nil || got != `"v"` {
		t.Fatalf("set localStorage = (%q, %v), want \"v\"", got, err)
	}
	if err := be.ClearBrowsingData(ctx); err != nil {
		t.Fatalf("ClearBrowsingData: %v", err)
	}
	if err := be.Reload(true); err != nil {
		t.Fatalf("Reload after ClearBrowsingData: %v", err)
	}
	waitForLoadFinished(t, loadCh)
	if got, err := be.EvalResult(ctx, `localStorage.getItem("k")`); err != nil || got != "null" {
		t.Fatalf("localStorage after ClearBrowsingData = (%q, %v), want null", got, err)
	}
}

func TestDarwinCapturePNGTransparentAndBackgroundColor(t *testing.T) {
	// Hidden: true keeps the test completely off-screen while still driving
	// Etch's immediate frame path (never paused by macOS window occlusion).
	host := newDarwinTestHost(t, 240, 180, true)

	loadCh := make(chan protocol.LoadEvent, 16)
	be, err := engine.New(host.win, protocol.Options{
		HTML:        `<!doctype html><html style="background:transparent"><body style="margin:0;width:100vw;height:100vh;background:#ff2244"></body></html>`,
		Transparent: false,
		Ephemeral:   true,
	}, protocol.Callbacks{
		OnLoadChanged: func(ev protocol.LoadEvent) { loadCh <- ev },
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer be.Close()
	host.mount(be.NativeView())
	host.waitReady(t)
	waitForLoadFinished(t, loadCh)

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	// Wait until the WKWebView has been laid out with non-zero viewport dimensions.
	waitUntil(t, 3*time.Second, "non-zero innerWidth/innerHeight", func() bool {
		w, err := be.EvalResult(ctx, `window.innerWidth > 0 && window.innerHeight > 0`)
		return err == nil && w == "true"
	})

	// Capture solid crimson page and verify actual rendered pixel color!
	var pngBytes []byte
	waitUntil(t, 5*time.Second, "CapturePNG red pixel", func() bool {
		b, err := be.CapturePNG(ctx)
		if err != nil || len(b) == 0 {
			return false
		}
		img, err := png.Decode(bytes.NewReader(b))
		if err != nil {
			return false
		}
		bounds := img.Bounds()
		if bounds.Dx() <= 0 || bounds.Dy() <= 0 {
			return false
		}
		r, g, bl, a := img.At(bounds.Min.X+bounds.Dx()/2, bounds.Min.Y+bounds.Dy()/2).RGBA()
		r8, g8, b8, a8 := uint8(r>>8), uint8(g>>8), uint8(bl>>8), uint8(a>>8)
		if r8 > 220 && g8 < 70 && b8 < 100 && a8 > 240 {
			pngBytes = b
			return true
		}
		return false
	})
	if len(pngBytes) < 100 {
		t.Fatalf("unexpectedly small PNG (%d bytes)", len(pngBytes))
	}

	// Update background color live + validate error path.
	if err := be.SetBackgroundColor("#1144dd"); err != nil {
		t.Fatalf("SetBackgroundColor(#1144dd): %v", err)
	}
	if err := be.SetBackgroundColor("light-dark(#ffffff, #111827)"); err != nil {
		t.Fatalf("SetBackgroundColor(light-dark): %v", err)
	}
	if err := be.SetBackgroundColor("bad-color"); !errors.Is(err, protocol.ErrInvalidColor) {
		t.Fatalf("SetBackgroundColor(bad-color) = %v, want ErrInvalidColor", err)
	}
	if err := be.SetBackgroundColor(""); err != nil {
		t.Fatalf("SetBackgroundColor reset: %v", err)
	}

	// Verify Transparent: true renders alpha == 0 pixels on a transparent document.
	loadCh2 := make(chan protocol.LoadEvent, 16)
	beTrans, err := engine.New(host.win, protocol.Options{
		HTML:        `<!doctype html><html style="background:transparent"><body style="margin:0;width:100vw;height:100vh;background:transparent"></body></html>`,
		Transparent: true,
		Ephemeral:   true,
	}, protocol.Callbacks{
		OnLoadChanged: func(ev protocol.LoadEvent) { loadCh2 <- ev },
	})
	if err != nil {
		t.Fatalf("engine.New(transparent): %v", err)
	}
	defer beTrans.Close()
	host.mount(beTrans.NativeView())
	waitForLoadFinished(t, loadCh2)

	waitUntil(t, 3*time.Second, "transparent view layout", func() bool {
		w, err := beTrans.EvalResult(ctx, `window.innerWidth > 0 && window.innerHeight > 0`)
		return err == nil && w == "true"
	})

	var gotTransparent bool
	waitUntil(t, 5*time.Second, "CapturePNG transparent alpha == 0", func() bool {
		b, err := beTrans.CapturePNG(ctx)
		if err != nil || len(b) == 0 {
			return false
		}
		img, err := png.Decode(bytes.NewReader(b))
		if err != nil {
			return false
		}
		bounds := img.Bounds()
		_, _, _, a := img.At(bounds.Min.X+bounds.Dx()/2, bounds.Min.Y+bounds.Dy()/2).RGBA()
		if a == 0 {
			gotTransparent = true
			return true
		}
		return false
	})
	if !gotTransparent {
		t.Fatal("expected alpha==0 pixel for Transparent WKWebView")
	}
}

func TestDarwinScrollToContainer(t *testing.T) {
	var scrollState ui.ScrollState
	nvState := ui.NewState[*etch.NativeView](nil)

	root := ui.New(func(c *ui.Ctx) {
		nv := nvState.Get(c)
		ui.Col(c).Fill().Scroll(ui.ScrollOpts{State: &scrollState}).Body(func() {
			if nv != nil && !nv.IsDestroyed() {
				ui.NativeView(c, nv).Size(ui.Px(300), ui.Px(200)).Shrink(0)
			}
			ui.Box(c).Size(ui.Px(300), ui.Px(800)).Shrink(0).Bg(ui.Hex(0x1f2937))
		})
	})

	win, err := etch.NewWindow(etch.WindowOptions{
		Title:   "ScrollToContainerTest",
		Width:   300,
		Height:  200,
		Hidden:  true,
		Content: root.Content(),
	})
	if err != nil {
		t.Fatalf("etch.NewWindow: %v", err)
	}
	defer win.Destroy()

	loadCh := make(chan protocol.LoadEvent, 16)
	be, err := engine.New(win, protocol.Options{
		HTML:              `<!doctype html><html><body style="margin:0;height:2000px;background:#222">tall</body></html>`,
		ScrollToContainer: true,
		Ephemeral:         true,
	}, protocol.Callbacks{
		OnLoadChanged: func(ev protocol.LoadEvent) { loadCh <- ev },
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer be.Close()

	nvState.Set(be.NativeView())
	win.Update(func() {})
	waitForLoadFinished(t, loadCh)

	handles, ok := macos.EmbeddedViewHandles(be.NativeView())
	if !ok || handles.NSView == 0 {
		t.Fatal("missing macOS NSView handle")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	waitUntil(t, 3*time.Second, "webview laid out for scroll test", func() bool {
		win.Update(func() {})
		w, err := be.EvalResult(ctx, `window.innerWidth > 0 && window.innerHeight > 0`)
		return err == nil && w == "true"
	})

	// Synthesize a CGEvent scroll wheel event and deliver scrollWheel: to EtchWKWebView.
	sendSyntheticScrollEvent(t, handles.NSView, -60)

	waitUntil(t, 3*time.Second, "outer Etch container scrolled", func() bool {
		_, sy := scrollState.Offset()
		return sy > 0
	})

	// Ensure the inner page stayed at scrollY == 0.
	innerY, err := be.EvalResult(ctx, `window.scrollY`)
	if err != nil {
		t.Fatalf("EvalResult(window.scrollY): %v", err)
	}
	if innerY != "0" {
		t.Fatalf("inner page scrollY = %s, want 0 when ScrollToContainer=true", innerY)
	}
}

func sendSyntheticScrollEvent(t *testing.T, wkView uintptr, deltaY int32) {
	t.Helper()
	if err := engine.DarwinSendSyntheticScrollEventForTest(wkView, deltaY); err != nil {
		t.Fatalf("DarwinSendSyntheticScrollEventForTest: %v", err)
	}
}

func TestDarwinCreateCloseStressAndWindowClose(t *testing.T) {
	host := newDarwinTestHost(t, 280, 200, true)

	// Rapid create/load/eval/close stress loop (also exercises concurrent EvalResult vs Close).
	const iterations = 12
	for i := range iterations {
		var closedCount atomic.Int32
		loadCh := make(chan protocol.LoadEvent, 8)
		be, err := engine.New(host.win, protocol.Options{
			HTML:                 fmt.Sprintf(`<!doctype html><html><head><title>Stress %d</title></head><body>#%d</body></html>`, i, i),
			Ephemeral:            true,
			BackgroundThrottling: protocol.ThrottlingDisabled,
		}, protocol.Callbacks{
			OnLoadChanged: func(ev protocol.LoadEvent) { loadCh <- ev },
			OnClosed:      func() { closedCount.Add(1) },
		})
		if err != nil {
			t.Fatalf("iteration %d engine.New: %v", i, err)
		}
		host.mount(be.NativeView())
		if i%3 == 0 {
			waitForLoadFinished(t, loadCh)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			got, err := be.EvalResult(ctx, `10 + 5`)
			cancel()
			if err != nil || got != "15" {
				t.Fatalf("iteration %d EvalResult = (%q, %v), want 15", i, got, err)
			}
		} else {
			// Race an in-flight EvalResult against concurrent Close().
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_, _ = be.EvalResult(ctx, `new Promise(r => setTimeout(() => r(1), 500))`)
			}()
		}

		// Close twice to verify strict idempotency.
		if err := be.Close(); err != nil {
			t.Fatalf("iteration %d Close: %v", i, err)
		}
		if err := be.Close(); err != nil {
			t.Fatalf("iteration %d second Close: %v", i, err)
		}
		if !be.IsClosed() {
			t.Fatalf("iteration %d IsClosed() = false", i)
		}
		if closedCount.Load() != 1 {
			t.Fatalf("iteration %d OnClosed count = %d, want 1", i, closedCount.Load())
		}
		if err := be.LoadURL("about:blank"); !errors.Is(err, protocol.ErrClosed) {
			t.Fatalf("iteration %d LoadURL after Close = %v, want ErrClosed", i, err)
		}
	}

	// Verify destroying the host *etch.Window automatically closes the WebView and fires OnClosed.
	winHost := newDarwinTestHost(t, 200, 150, true)
	var winClosedCount atomic.Int32
	beWin, err := engine.New(winHost.win, protocol.Options{
		HTML:      `<!doctype html><html><body>host close</body></html>`,
		Ephemeral: true,
	}, protocol.Callbacks{
		OnClosed: func() { winClosedCount.Add(1) },
	})
	if err != nil {
		t.Fatalf("engine.New(host close): %v", err)
	}
	winHost.mount(beWin.NativeView())
	winHost.win.Destroy()

	waitUntil(t, 3*time.Second, "WebView closed on host window destroy", func() bool {
		return beWin.IsClosed() && winClosedCount.Load() == 1
	})
}

func TestDarwinFileServerRedirectAndCSP(t *testing.T) {
	host := newDarwinTestHost(t, 360, 240, true)

	// http.FileServer(http.FS(...)) issues a 301 Moved Permanently ("./") for
	// /index.html. Verify WKURLSchemeHandler follows it in-process to 200 OK
	// and preserves protocol.WithCSP headers without breaking same-origin JS.
	memFS := fstest.MapFS{
		"index.html": {Data: []byte(`<!doctype html>
<html>
<head><title>FileServer Redirect OK</title></head>
<body>
  <div id="status">init</div>
  <script src="app://localhost/app.js"></script>
</body>
</html>`)},
		"app.js": {Data: []byte(`document.getElementById("status").textContent = "loaded-via-csp";`)},
	}

	loadCh := make(chan protocol.LoadEvent, 16)
	wv, err := view.New(host.win, view.Options{
		Options: protocol.Options{
			URL:            "app://localhost/index.html",
			Ephemeral:      true,
			TrustedOrigins: []string{"app://localhost"},
			Schemes: []protocol.SchemeHandler{
				{
					Scheme:  "app",
					Handler: protocol.WithCSP(protocol.DefaultAppCSP, http.FileServer(http.FS(memFS))),
				},
			},
		},
		Callbacks: protocol.Callbacks{
			OnLoadChanged: func(ev protocol.LoadEvent) { loadCh <- ev },
		},
	})
	if err != nil {
		t.Fatalf("view.New: %v", err)
	}
	defer wv.Close()
	host.mount(wv.NativeView())

	waitForLoadFinished(t, loadCh)
	waitUntil(t, 3*time.Second, "FileServer index.html title", func() bool {
		return wv.Title() == "FileServer Redirect OK"
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Same-origin external script ran cleanly under DefaultAppCSP.
	statusJSON, err := wv.EvalResult(ctx, `document.getElementById("status").textContent`)
	if err != nil || statusJSON != `"loaded-via-csp"` {
		t.Fatalf("status = (%q, %v), want \"loaded-via-csp\"", statusJSON, err)
	}

	// Verify fetch("app://localhost/index.html") sees 200 OK and DefaultAppCSP header.
	fetchJSON, err := wv.EvalResult(ctx, `fetch("app://localhost/index.html").then(r => ({status: r.status, csp: r.headers.get("content-security-policy") || ""}))`)
	if err != nil {
		t.Fatalf("fetch index.html: %v", err)
	}
	var fetchResp struct {
		Status int    `json:"status"`
		CSP    string `json:"csp"`
	}
	if err := json.Unmarshal([]byte(fetchJSON), &fetchResp); err != nil {
		t.Fatalf("unmarshal fetchResp %q: %v", fetchJSON, err)
	}
	if fetchResp.Status != http.StatusOK {
		t.Fatalf("fetch /index.html status = %d, want 200", fetchResp.Status)
	}
	if !strings.Contains(fetchResp.CSP, "script-src 'self'") {
		t.Fatalf("fetch /index.html CSP = %q, want DefaultAppCSP", fetchResp.CSP)
	}
}

func TestDarwinInitBridgeZeroRace(t *testing.T) {
	host := newDarwinTestHost(t, 360, 240, true)

	// External script immediately invokes a Go RPC on document parse with ZERO
	// delay — InitBridge must register handlers before initial navigation starts.
	memFS := fstest.MapFS{
		"index.html": {Data: []byte(`<!doctype html>
<html>
<head><title>Zero Race</title></head>
<body>
  <div id="handshake">pending</div>
  <script src="app://localhost/boot.js"></script>
</body>
</html>`)},
		"boot.js": {Data: []byte(`
window.__etchWebView.invoke("boot", { seq: 7 }).then(function(res) {
  document.getElementById("handshake").textContent = res.token;
}).catch(function(err) {
  document.getElementById("handshake").textContent = "ERR:" + err.message;
});
`)},
	}

	for iter := range 3 {
		booted := make(chan int, 1)
		loadCh := make(chan protocol.LoadEvent, 16)

		wv, err := view.New(host.win, view.Options{
			Options: protocol.Options{
				URL:            "app://localhost/index.html",
				Ephemeral:      true,
				TrustedOrigins: []string{"app://localhost"},
				Schemes: []protocol.SchemeHandler{
					{
						Scheme:  "app",
						Handler: protocol.WithCSP(protocol.DefaultAppCSP, http.FileServer(http.FS(memFS))),
					},
				},
			},
			Callbacks: protocol.Callbacks{
				OnLoadChanged: func(ev protocol.LoadEvent) { loadCh <- ev },
			},
			InitBridge: func(br *bridge.Bridge) {
				bridge.BindFunc(br, "boot", func(_ context.Context, req struct {
					Seq int `json:"seq"`
				}) (map[string]string, error) {
					select {
					case booted <- req.Seq:
					default:
					}
					return map[string]string{"token": fmt.Sprintf("ready-%d-%d", iter, req.Seq)}, nil
				})
			},
		})
		if err != nil {
			t.Fatalf("iter %d view.New: %v", iter, err)
		}
		host.mount(wv.NativeView())
		waitForLoadFinished(t, loadCh)

		select {
		case seq := <-booted:
			if seq != 7 {
				_ = wv.Close()
				t.Fatalf("iter %d boot seq = %d, want 7", iter, seq)
			}
		case <-time.After(5 * time.Second):
			_ = wv.Close()
			t.Fatalf("iter %d timed out waiting for zero-race startup RPC", iter)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		want := fmt.Sprintf(`"ready-%d-7"`, iter)
		waitUntil(t, 3*time.Second, "JS received zero-race RPC response", func() bool {
			got, err := wv.EvalResult(ctx, `document.getElementById("handshake").textContent`)
			return err == nil && got == want
		})
		cancel()
		_ = wv.Close()
	}
}

func TestDarwinProcessFailedResilience(t *testing.T) {
	host := newDarwinTestHost(t, 320, 220, true)

	loadCh := make(chan protocol.LoadEvent, 16)
	failCh := make(chan protocol.ProcessFailedEvent, 4)

	be, err := engine.New(host.win, protocol.Options{
		HTML:      `<!doctype html><html><head><title>Crash Recovery</title></head><body>alive</body></html>`,
		Ephemeral: true,
	}, protocol.Callbacks{
		OnLoadChanged: func(ev protocol.LoadEvent) { loadCh <- ev },
		OnProcessFailed: func(ev protocol.ProcessFailedEvent) {
			failCh <- ev
		},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer be.Close()
	host.mount(be.NativeView())
	waitForLoadFinished(t, loadCh)

	// Start an in-flight never-resolving EvalResult before killing WebContent.
	evalDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := be.EvalResult(ctx, `new Promise(() => {})`)
		evalDone <- err
	}()
	time.Sleep(40 * time.Millisecond)

	killedReal, err := engine.DarwinTerminateWebContentForTest(be)
	if err != nil {
		t.Fatalf("DarwinTerminateWebContentForTest: %v", err)
	}

	select {
	case ev := <-failCh:
		if ev.Kind != protocol.ProcessFailureCrashed || !ev.Recoverable {
			t.Fatalf("OnProcessFailed = %+v, want Kind=crashed Recoverable=true", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for OnProcessFailed")
	}

	if killedReal {
		// In-flight EvalResult must fail promptly instead of hanging when WebContent terminates.
		select {
		case err := <-evalDone:
			if err == nil {
				t.Fatal("in-flight EvalResult unexpectedly succeeded after process termination")
			}
		case <-time.After(4 * time.Second):
			t.Fatal("in-flight EvalResult hung after WebContent termination")
		}
	}

	// Reload recovers cleanly into a working WebContent process!
	if err := be.LoadHTML(`<!doctype html><html><head><title>Recovered</title></head><body>ok</body></html>`, ""); err != nil {
		t.Fatalf("LoadHTML recovery: %v", err)
	}
	waitForLoadFinished(t, loadCh)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got, err := be.EvalResult(ctx, `document.title`)
	if err != nil || got != `"Recovered"` {
		t.Fatalf("EvalResult after recovery = (%q, %v), want \"Recovered\"", got, err)
	}
}

func TestDarwinBackgroundColorAndCapturePNGEdgeCases(t *testing.T) {
	host := newDarwinTestHost(t, 240, 180, true)

	loadCh := make(chan protocol.LoadEvent, 16)
	be, err := engine.New(host.win, protocol.Options{
		HTML:            `<!doctype html><body style="margin:0;width:100vw;height:100vh;background:#22aa66"></body>`,
		BackgroundColor: "rgba(16, 32, 64, 0.5)",
		Ephemeral:       true,
	}, protocol.Callbacks{
		OnLoadChanged: func(ev protocol.LoadEvent) { loadCh <- ev },
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer be.Close()

	// 1. Unmounted (0x0 bounds) CapturePNG returns an explicit error instead of hanging/panicking.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := be.CapturePNG(ctx); err == nil {
		t.Fatal("CapturePNG on unmounted 0x0 view succeeded, want error")
	}

	// 2. Canceled context fails immediately.
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if _, err := be.CapturePNG(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("CapturePNG(canceled) = %v, want context.Canceled", err)
	}

	// 3. Mount and verify SetBackgroundColor transitions (translucent, transparent, light-dark, reset).
	host.mount(be.NativeView())
	host.waitReady(t)
	waitForLoadFinished(t, loadCh)
	waitUntil(t, 3*time.Second, "non-zero bounds", func() bool {
		w, err := be.EvalResult(ctx, `window.innerWidth > 0 && window.innerHeight > 0`)
		return err == nil && w == "true"
	})

	for _, col := range []string{"transparent", "#00000000", "rgba(255, 0, 128, 0.4)", "light-dark(#f8fafc, #0f172a)", ""} {
		if err := be.SetBackgroundColor(col); err != nil {
			t.Fatalf("SetBackgroundColor(%q): %v", col, err)
		}
	}

	// 4. Main-thread CapturePNG must succeed without deadlocking NSRunLoop!
	var mainPNG []byte
	var mainErr error
	etch.RunOnMain(func() {
		mainPNG, mainErr = be.CapturePNG(ctx)
	})
	if mainErr != nil || len(mainPNG) == 0 {
		t.Fatalf("main-thread CapturePNG = (len=%d, err=%v)", len(mainPNG), mainErr)
	}
	if _, err := png.Decode(bytes.NewReader(mainPNG)); err != nil {
		t.Fatalf("main-thread CapturePNG invalid PNG: %v", err)
	}

	// 5. CapturePNG & SetBackgroundColor after Close return ErrClosed.
	if err := be.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := be.CapturePNG(ctx); !errors.Is(err, protocol.ErrClosed) {
		t.Fatalf("CapturePNG after Close = %v, want ErrClosed", err)
	}
	if err := be.SetBackgroundColor("#112233"); !errors.Is(err, protocol.ErrClosed) {
		t.Fatalf("SetBackgroundColor after Close = %v, want ErrClosed", err)
	}
}

func TestDarwinCompositedWindowCapture(t *testing.T) {
	const (
		winW = 360
		winH = 260
	)
	wvState := ui.NewState[*view.WebView](nil)

	root := ui.New(func(c *ui.Ctx) {
		wv := wvState.Get(c)
		ui.Box(c).Fill().Bg(ui.Hex(0x112233)).Body(func() {
			ui.Col(c).Fill().Body(func() {
				// Solid blue Etch header bar (Y: 0..50).
				ui.Box(c).W(ui.Fill).H(ui.Px(50)).Bg(ui.Hex(0x1144ee))
				// Live WKWebView filling remaining viewport (Y: 50..260).
				ui.Box(c).Fill().Body(func() {
					if wv != nil && !wv.IsClosed() {
						view.Render(c, wv).Fill()
					}
				})
			})
			// Solid green Etch overlay painted directly OVER the right half of WKWebView.
			ui.Box(c).
				Pos(200, 110).
				Size(ui.Px(100), ui.Px(80)).
				Bg(ui.Hex(0x22dd44)).
				Input(ui.Input{Opaque: true})
		})
	})

	win, err := etch.NewWindow(etch.WindowOptions{
		Title:          "CompositedCaptureTest",
		Width:          winW,
		Height:         winH,
		UseContentSize: true,
		Hidden:         true,
		Content:        root.Content(),
	})
	if err != nil {
		t.Fatalf("etch.NewWindow: %v", err)
	}
	defer win.Destroy()

	loadCh := make(chan protocol.LoadEvent, 16)
	wv, err := view.New(win, view.Options{
		Options: protocol.Options{
			HTML:                 `<!doctype html><html><body style="margin:0;width:100vw;height:100vh;background:#ee2233"></body></html>`,
			Ephemeral:            true,
			BackgroundThrottling: protocol.ThrottlingDisabled,
		},
		Callbacks: protocol.Callbacks{
			OnLoadChanged: func(ev protocol.LoadEvent) { loadCh <- ev },
		},
	})
	if err != nil {
		t.Fatalf("view.New: %v", err)
	}
	defer wv.Close()

	wvState.Set(wv)
	win.Update(func() {})
	waitForLoadFinished(t, loadCh)

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	// Wait until WKWebView has laid out and painted its crimson page.
	waitUntil(t, 5*time.Second, "WKWebView painted crimson", func() bool {
		win.Update(func() {})
		raw, err := wv.CapturePNG(ctx)
		if err != nil || len(raw) == 0 {
			return false
		}
		img, err := png.Decode(bytes.NewReader(raw))
		if err != nil {
			return false
		}
		b := img.Bounds()
		if b.Dx() <= 0 || b.Dy() <= 0 {
			return false
		}
		r, g, bl, a := img.At(b.Min.X+b.Dx()/2, b.Min.Y+b.Dy()/2).RGBA()
		return uint8(r>>8) > 190 && uint8(g>>8) < 80 && uint8(bl>>8) < 100 && uint8(a>>8) > 240
	})

	// Capture full window via Etch Window.Capture() — view.New automatically wired
	// nv.SetSnapshotter so live WKWebView pixels composite beneath Etch's overlay!
	waitUntilDiag(t, 5*time.Second, "composited win.Capture includes Etch header + WKWebView + Etch overlay", func() (bool, string) {
		win.Update(func() {})
		capPNG, err := win.Capture()
		if err != nil || len(capPNG) == 0 {
			return false, fmt.Sprintf("win.Capture err=%v len=%d", err, len(capPNG))
		}
		img, err := png.Decode(bytes.NewReader(capPNG))
		if err != nil {
			return false, fmt.Sprintf("png.Decode err=%v", err)
		}
		b := img.Bounds()
		if b.Dx() < winW || b.Dy() < winH {
			return false, fmt.Sprintf("bounds=%v want >= %dx%d", b, winW, winH)
		}
		sample := func(dipX, dipY float64) (uint8, uint8, uint8, uint8) {
			px := b.Min.X + int(dipX*float64(b.Dx())/float64(winW))
			py := b.Min.Y + int(dipY*float64(b.Dy())/float64(winH))
			r, g, bl, a := img.At(px, py).RGBA()
			return uint8(r >> 8), uint8(g >> 8), uint8(bl >> 8), uint8(a >> 8)
		}

		// 1. Etch blue header bar at (180, 25).
		hr, hg, hb, ha := sample(180, 25)
		headerOK := hr < 90 && hg < 110 && hb > 180 && ha > 240
		// 2. Uncovered live WKWebView crimson pixel at (80, 150).
		wr, wg, wb, wa := sample(80, 150)
		webOK := wr > 190 && wg < 80 && wb < 100 && wa > 240
		// 3. Etch green overlay painted ON TOP OF WKWebView at (250, 150).
		or, og, ob, oa := sample(250, 150)
		overlayOK := or < 100 && og > 180 && ob < 110 && oa > 240

		diag := fmt.Sprintf("bounds=%v header=(%d,%d,%d,%d) web=(%d,%d,%d,%d) overlay=(%d,%d,%d,%d)",
			b, hr, hg, hb, ha, wr, wg, wb, wa, or, og, ob, oa)
		return headerOK && webOK && overlayOK, diag
	})

	// Closing WebView clears snapshotter cleanly and subsequent Capture does not fail/panic.
	if err := wv.Close(); err != nil {
		t.Fatalf("wv.Close: %v", err)
	}
	win.Update(func() {})
	if _, err := win.Capture(); err != nil {
		t.Fatalf("win.Capture after wv.Close: %v", err)
	}
}

func TestDarwinCoversHoverIsolationInLiveWKWebView(t *testing.T) {
	const (
		winW = 360
		winH = 260
	)
	wvState := ui.NewState[*view.WebView](nil)
	showCover := ui.NewState(true)
	showFullCover := ui.NewState(false)
	var coverHovered atomic.Bool

	root := ui.New(func(c *ui.Ctx) {
		wv := wvState.Get(c)
		covered := showCover.Get(c)
		fullCovered := showFullCover.Get(c)
		ui.Box(c).Fill().Bg(ui.Hex(0x0f172a)).Body(func() {
			if wv != nil && !wv.IsClosed() {
				view.Render(c, wv).Fill()
			}
			if covered {
				// Native Etch popover/overlay covering DIP (160..320, 60..200).
				ui.Box(c).
					Pos(160, 60).
					Size(ui.Px(160), ui.Px(140)).
					Bg(ui.Hex(0x1e293b)).
					Input(ui.Input{
						Opaque: true,
						OnPointerHover: func(entered bool, _ *ui.InputEvent) {
							coverHovered.Store(entered)
						},
					})
			}
			if fullCovered {
				// Keyboard-opened popover appearing directly over the stationary cursor at (70, 125).
				ui.Box(c).
					Pos(20, 60).
					Size(ui.Px(120), ui.Px(140)).
					Bg(ui.Hex(0x334155)).
					Input(ui.Input{Opaque: true})
			}
		})
	})

	win, err := etch.NewWindow(etch.WindowOptions{
		Title:          "CoversHoverLiveWKTest",
		Width:          winW,
		Height:         winH,
		UseContentSize: true,
		Hidden:         true,
		Content:        root.Content(),
	})
	if err != nil {
		t.Fatalf("etch.NewWindow: %v", err)
	}
	defer win.Destroy()

	loadCh := make(chan protocol.LoadEvent, 16)
	wv, err := view.New(win, view.Options{
		Options: protocol.Options{
			HTML: `<!doctype html>
<html>
<head>
<style>
  html, body { margin: 0; padding: 0; width: 100vw; height: 100vh; }
  #zone { width: 100vw; height: 100vh; background: #1e293b; }
  #zone:hover { background: #22c55e; }
</style>
</head>
<body>
<div id="zone">full-bleed hover target</div>
<script>
window.__enters = 0;
window.__leaves = 0;
const z = document.getElementById("zone");
z.addEventListener("mouseenter", () => { window.__enters++; });
z.addEventListener("mouseleave", () => { window.__leaves++; });
</script>
</body>
</html>`,
			Ephemeral:            true,
			BackgroundThrottling: protocol.ThrottlingDisabled,
		},
		Callbacks: protocol.Callbacks{
			OnLoadChanged: func(ev protocol.LoadEvent) { loadCh <- ev },
		},
	})
	if err != nil {
		t.Fatalf("view.New: %v", err)
	}
	defer wv.Close()

	wvState.Set(wv)
	win.Update(func() {})
	waitForLoadFinished(t, loadCh)

	handles, ok := macos.EmbeddedViewHandles(wv.NativeView())
	if !ok || handles.NSWindow == 0 || handles.NSView == 0 {
		t.Fatalf("EmbeddedViewHandles = (%+v, %v), want non-zero NSWindow/NSView", handles, ok)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	waitUntil(t, 3*time.Second, "WKWebView laid out", func() bool {
		win.Update(func() {})
		okStr, err := wv.EvalResult(ctx, `window.innerWidth > 0 && window.innerHeight > 0`)
		return err == nil && okStr == "true"
	})

	// Configure invisible active key window so WebKit's FocusController is active
	// under ActivationPolicyProhibited without showing a window or stealing focus.
	restoreWin, err := engine.DarwinPrepareOffscreenHoverWindowForTest(handles.NSWindow, handles.NSView)
	if err != nil {
		t.Fatalf("DarwinPrepareOffscreenHoverWindowForTest: %v", err)
	}
	defer restoreWin()
	wv.Focus()
	win.Update(func() {})

	waitUntil(t, 3*time.Second, "WKWebView document active", func() bool {
		focused, err := wv.EvalResult(ctx, `document.hasFocus()`)
		return err == nil && focused == "true"
	})

	isHovered := func() (bool, error) {
		raw, err := wv.EvalResult(ctx, `document.getElementById("zone").matches(":hover")`)
		return raw == "true", err
	}

	// 1. Move pointer onto uncovered left side of full-bleed WKWebView (60, 120) -> CSS :hover activates!
	waitUntil(t, 4*time.Second, "WKWebView :hover true when uncovered", func() bool {
		_ = engine.DarwinSendMouseMovedForTest(handles.NSWindow, handles.NSView, 60, 120)
		h, err := isHovered()
		return err == nil && h
	})

	// 2. Move pointer onto the Etch overlay Cover (240, 120) -> ONLY [nsWin sendEvent:]
	//    runs; Etch intercepts mouseMoved:, emits synthetic mouseExited: to EtchWKWebView
	//    (which forwards to _simulateMouseExit:), so even a full-bleed 100vw x 100vh
	//    element clears CSS :hover immediately and fires JS mouseleave while Etch overlay
	//    receives hover!
	if err := engine.DarwinSendMouseMovedForTest(handles.NSWindow, handles.NSView, 240, 120); err != nil {
		t.Fatalf("send mouseMoved over cover: %v", err)
	}
	waitUntil(t, 4*time.Second, "WKWebView :hover false under Etch Cover", func() bool {
		h, err := isHovered()
		return err == nil && !h
	})
	waitUntil(t, 2*time.Second, "Etch overlay received hover", func() bool {
		return coverHovered.Load()
	})
	leavesJSON, err := wv.EvalResult(ctx, `window.__leaves`)
	if err != nil || leavesJSON == "0" {
		t.Fatalf("expected JS mouseleave event inside WKWebView under Cover, got leaves=%q err=%v", leavesJSON, err)
	}

	// 3. Move pointer back off the Cover onto uncovered WKWebView (70, 125) -> :hover resumes!
	waitUntil(t, 4*time.Second, "WKWebView :hover resumes when leaving Cover", func() bool {
		_ = engine.DarwinSendMouseMovedForTest(handles.NSWindow, handles.NSView, 70, 125)
		h, err := isHovered()
		return err == nil && h
	})

	// 4. Open a Cover directly over the stationary cursor at (70, 125) without moving
	//    the mouse -> Etch PlaceViews syncEmbeddedHoverAfterPlace emits synthetic
	//    mouseExited: so WKWebView :hover clears immediately!
	showFullCover.Set(true)
	win.Update(func() {})
	waitUntil(t, 4*time.Second, "WKWebView :hover clears when keyboard-opened Cover appears over stationary cursor", func() bool {
		h, err := isHovered()
		return err == nil && !h
	})
	leavesJSON2, err := wv.EvalResult(ctx, `window.__leaves`)
	if err != nil || leavesJSON2 != "2" {
		t.Fatalf("expected 2 JS mouseleave events (pointer move + keyboard cover), got leaves=%q err=%v", leavesJSON2, err)
	}
}
