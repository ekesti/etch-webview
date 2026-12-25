//go:build linux && !android && (amd64 || arm64)

package engine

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
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"ekesti.dev/etch/gfx/gpu"
	"ekesti.dev/etch/sys/input"

	"ekesti.dev/etch-webview/bridge"
	"ekesti.dev/etch-webview/protocol"
)

func requireWPE(t *testing.T) {
	t.Helper()
	info := Probe()
	if !info.Available {
		t.Skipf("WPE WebKit unavailable on this host (%s): %s", info.Engine, info.InstallHint)
	}
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, desc)
}

func TestLinuxMappingUnits(t *testing.T) {
	t.Parallel()

	if got := mapCSSCursorName("pointer"); got != input.CursorPointer {
		t.Fatalf("cursor pointer = %v, want CursorPointer", got)
	}
	if got := mapCSSCursorName("ew-resize"); got != input.CursorResizeEW {
		t.Fatalf("cursor ew-resize = %v, want CursorResizeEW", got)
	}
	if got := mapCSSCursorName("unknown-xyz"); got != input.CursorDefault {
		t.Fatalf("cursor unknown = %v, want CursorDefault", got)
	}

	if sym := mapEtchKeyToXKBKeysym(input.KeyA, input.CodeKeyA, false); sym != 'a' {
		t.Fatalf("KeyA unshifted = %#x, want 'a'", sym)
	}
	if sym := mapEtchKeyToXKBKeysym(input.KeyA, input.CodeKeyA, true); sym != 'A' {
		t.Fatalf("KeyA shifted = %#x, want 'A'", sym)
	}
	if sym := mapEtchKeyToXKBKeysym(input.KeyEnter, input.CodeEnter, false); sym != 0xFF0D {
		t.Fatalf("KeyEnter = %#x, want 0xFF0D", sym)
	}
	if kc := mapEtchKeyCodeToXKBKeycode(input.CodeKeyA, input.KeyA); kc != 38 {
		t.Fatalf("CodeKeyA XKB keycode = %d, want 38 (evdev 30 + 8)", kc)
	}

	if fmtOut, ok := drmFourCCToTextureFormat(drmFormatARGB8888); !ok || fmtOut != gpu.TexFormatBGRA8Premul {
		t.Fatalf("AR24 = (%v, %v), want BGRA8Premul", fmtOut, ok)
	}
	if fmtOut, ok := drmFourCCToTextureFormat(drmFormatABGR8888); !ok || fmtOut != gpu.TexFormatRGBA8Premul {
		t.Fatalf("AB24 = (%v, %v), want RGBA8Premul", fmtOut, ok)
	}

	// Verify BGRA -> PNG encoding round-trip.
	bgra := []byte{
		0x34, 0xAB, 0x12, 0xFF, 0x34, 0xAB, 0x12, 0xFF,
		0x34, 0xAB, 0x12, 0xFF, 0x34, 0xAB, 0x12, 0xFF,
	}
	rawPNG, err := encodePixelsToPNG(2, 2, 8, bgra, true)
	if err != nil {
		t.Fatalf("encodePixelsToPNG: %v", err)
	}
	img, err := png.Decode(bytes.NewReader(rawPNG))
	if err != nil {
		t.Fatalf("png.Decode: %v", err)
	}
	r, g, b, a := img.At(0, 0).RGBA()
	if r>>8 != 0x12 || g>>8 != 0xAB || b>>8 != 0x34 || a>>8 != 0xFF {
		t.Fatalf("decoded pixel = (%#x,%#x,%#x,%#x), want (0x12,0xab,0x34,0xff)", r>>8, g>>8, b>>8, a>>8)
	}
}

func TestLinuxWPEProbe(t *testing.T) {
	requireWPE(t)
	info := Probe()
	t.Logf("Linux WPE Probe: %+v", info)
	if info.Engine != "WPEWebKit" {
		t.Fatalf("Engine = %q, want WPEWebKit", info.Engine)
	}
	if info.Version == "" {
		t.Fatal("Version is empty")
	}
	if !strings.HasPrefix(info.InlineMode, "external-texture") {
		t.Fatalf("InlineMode = %q, want prefix external-texture", info.InlineMode)
	}
}

func TestLinuxWPERenderFrameAndCapturePNG(t *testing.T) {
	requireWPE(t)

	var loadDone atomic.Bool
	var gotTitle atomic.Value
	var frameNotify atomic.Int64

	html := `<!doctype html><html><head><title>RenderTest</title></head>
<body style="margin:0;padding:0;width:100vw;height:100vh;overflow:hidden;">
  <div style="width:100%;height:50%;background:#ff2040;"></div>
  <div style="width:100%;height:50%;background:#1060ff;"></div>
</body></html>`

	be, err := NewHeadless(protocol.Options{
		HTML:      html,
		BaseURL:   "https://render.local/",
		Ephemeral: true,
	}, protocol.Callbacks{
		OnLoadChanged: func(ev protocol.LoadEvent) {
			if ev.State == protocol.LoadFinished {
				loadDone.Store(true)
			}
		},
		OnTitleChanged: func(title string) {
			gotTitle.Store(title)
		},
	})
	if err != nil {
		t.Fatalf("NewHeadless: %v", err)
	}
	defer be.Close()

	if be.NativeView() != nil {
		t.Fatal("expected NativeView() == nil on Linux WPE texture backend")
	}
	tb, ok := be.(TextureBackend)
	if !ok {
		t.Fatal("Linux backend does not implement TextureBackend")
	}
	tb.SetOnFrame(func() { frameNotify.Add(1) })
	tb.Resize(200, 120, 1.0)

	waitUntil(t, 10*time.Second, "load finished", loadDone.Load)
	waitUntil(t, 5*time.Second, "title RenderTest", func() bool {
		return be.Title() == "RenderTest"
	})

	// Wait for at least one rendered frame at the resized dimensions (200x120) with painted content.
	var lastFrame TextureFrame
	waitUntil(t, 10*time.Second, "200x120 painted frame", func() bool {
		f, ok := tb.ConsumeFrame()
		if !ok {
			return false
		}
		if f.Kind == TextureFramePixels && f.Width == 200 && f.Height == 120 && len(f.Pixels) >= 200*120*4 {
			topR, topG, _ := sampleFrameRGB(f, 100, 15)
			botR, _, botB := sampleFrameRGB(f, 100, 105)
			if topR > 200 && topG < 80 && botB > 200 && botR < 80 {
				lastFrame.Release()
				lastFrame = f
				return true
			}
		}
		f.Release()
		return false
	})
	defer lastFrame.Release()

	if frameNotify.Load() == 0 {
		t.Fatal("SetOnFrame callback was never invoked")
	}
	topR, topG, topB := sampleFrameRGB(lastFrame, 100, 15)
	botR, botG, botB := sampleFrameRGB(lastFrame, 100, 105)
	t.Logf("ConsumeFrame 200x120 (%v): top=(%d,%d,%d) bottom=(%d,%d,%d)", lastFrame.Format, topR, topG, topB, botR, botG, botB)

	// Verify CapturePNG matches top=red / bottom=blue.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pngBytes, err := be.CapturePNG(ctx)
	if err != nil {
		t.Fatalf("CapturePNG: %v", err)
	}
	img, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		t.Fatalf("png.Decode: %v", err)
	}
	b := img.Bounds()
	if b.Dx() != 200 || b.Dy() != 120 {
		t.Fatalf("CapturePNG bounds = %dx%d, want 200x120", b.Dx(), b.Dy())
	}
	tr, tg, tbVal, ta := img.At(100, 15).RGBA()
	br, bg, bb, ba := img.At(100, 105).RGBA()
	t.Logf("CapturePNG 200x120: top=(%d,%d,%d,%d) bottom=(%d,%d,%d,%d)", tr>>8, tg>>8, tbVal>>8, ta>>8, br>>8, bg>>8, bb>>8, ba>>8)
	if tr>>8 < 200 || tg>>8 > 80 || bb>>8 < 200 || br>>8 > 80 {
		t.Fatalf("unexpected CapturePNG pixel colors: top=(%d,%d,%d) bottom=(%d,%d,%d)", tr>>8, tg>>8, tbVal>>8, br>>8, bg>>8, bb>>8)
	}

	// Verify SetBackgroundColor validation.
	if err := be.SetBackgroundColor("not-a-color"); !errors.Is(err, protocol.ErrInvalidColor) {
		t.Fatalf("SetBackgroundColor(invalid) = %v, want ErrInvalidColor", err)
	}
	if err := be.SetBackgroundColor("#00ff00"); err != nil {
		t.Fatalf("SetBackgroundColor(#00ff00): %v", err)
	}
}

func sampleFrameRGB(f TextureFrame, x, y int) (r, g, b uint8) {
	off := y*f.Stride + x*4
	if f.Format == gpu.TexFormatBGRA8Premul {
		return f.Pixels[off+2], f.Pixels[off+1], f.Pixels[off+0]
	}
	return f.Pixels[off+0], f.Pixels[off+1], f.Pixels[off+2]
}

func TestLinuxWPESecureSchemeBridgeAndEval(t *testing.T) {
	requireWPE(t)

	mux := http.NewServeMux()
	mux.HandleFunc("/index.html", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("X-Custom-Resp", "etch-ok")
		_, _ = io.WriteString(w, `<!doctype html><html><head><title>AppBridge</title></head><body>
<script>
window.__events = [];
window.__etchWebView.on("pong", function(p) { window.__events.push(p); });
window.__etchWebView.handle("greet", function(name) { return "Hello, " + name + "!"; });
</script>
</body></html>`)
	})
	mux.HandleFunc("/api/echo", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Method", r.Method)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"method": r.Method,
			"header": r.Header.Get("X-Test"),
			"body":   string(body),
		})
	})

	var be Backend
	br, err := bridge.New(bridge.Config{
		TrustedOrigins: []string{"app://localhost"},
		SendJS: func(js string) error {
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
	bridge.BindFunc(br, "add", func(_ context.Context, req addReq) (int, error) {
		return req.A + req.B, nil
	})

	var pingGot atomic.Int64
	bridge.OnEvent(br, "ping", func(_ context.Context, p struct {
		N int `json:"n"`
	}) {
		pingGot.Store(int64(p.N))
	})

	var loadDone atomic.Bool
	be, err = NewHeadless(protocol.Options{
		URL:       "app://localhost/index.html",
		Ephemeral: true,
		Schemes: []protocol.SchemeHandler{
			{Scheme: "app", Handler: mux},
		},
		UserScripts: []protocol.UserScript{
			{Source: br.InitScript(), InjectionTime: protocol.InjectDocumentStart, Internal: true},
			{Source: "window.__userTag = 'v1';", InjectionTime: protocol.InjectDocumentStart},
		},
	}, protocol.Callbacks{
		OnLoadChanged: func(ev protocol.LoadEvent) {
			if ev.State == protocol.LoadFinished {
				loadDone.Store(true)
			}
		},
		OnMessage: func(ev protocol.MessageEvent) {
			go func() {
				_ = br.HandleRawMessage(context.Background(), ev)
			}()
		},
	})
	if err != nil {
		t.Fatalf("NewHeadless: %v", err)
	}
	defer be.Close()

	waitUntil(t, 10*time.Second, "app://localhost/index.html loaded", loadDone.Load)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Secure context check for custom app:// scheme.
	sec, err := be.EvalResult(ctx, "window.isSecureContext")
	if err != nil || sec != "true" {
		t.Fatalf("window.isSecureContext = (%q, %v), want (\"true\", nil)", sec, err)
	}

	// 2. EvalResult JSON types + Promise awaiting + JS exception propagation.
	if got, err := be.EvalResult(ctx, "19 + 23"); err != nil || got != "42" {
		t.Fatalf("EvalResult(19+23) = (%q, %v), want (\"42\", nil)", got, err)
	}
	if got, err := be.EvalResult(ctx, "Promise.resolve({k: 7})"); err != nil || got != `{"k":7}` {
		t.Fatalf("EvalResult(Promise) = (%q, %v), want ({\"k\":7}, nil)", got, err)
	}
	if got, err := be.EvalResult(ctx, "undefined"); err != nil || got != "null" {
		t.Fatalf("EvalResult(undefined) = (%q, %v), want (\"null\", nil)", got, err)
	}
	if _, err := be.EvalResult(ctx, "(() => { throw new Error('boom'); })()"); !errors.Is(err, protocol.ErrEvalFailed) {
		t.Fatalf("EvalResult(throw) err = %v, want ErrEvalFailed", err)
	}

	// 3. In-process custom scheme POST + headers + body via fetch().
	echoJSON, err := be.EvalResult(ctx, `fetch("app://localhost/api/echo", {
		method: "POST",
		headers: {"X-Test": "hello-hdr"},
		body: "payload-123"
	}).then(r => r.json())`)
	if err != nil {
		t.Fatalf("fetch app://localhost/api/echo failed: %v", err)
	}
	var echoMap map[string]string
	if err := json.Unmarshal([]byte(echoJSON), &echoMap); err != nil {
		t.Fatalf("unmarshal echoJSON %q: %v", echoJSON, err)
	}
	if echoMap["method"] != "POST" || echoMap["header"] != "hello-hdr" || echoMap["body"] != "payload-123" {
		t.Fatalf("unexpected echo response: %+v", echoMap)
	}

	// 4. Bidirectional JS -> Go RPC invoke.
	sumRes, err := be.EvalResult(ctx, `window.__etchWebView.invoke("add", {a: 19, b: 23})`)
	if err != nil || sumRes != "42" {
		t.Fatalf("JS->Go invoke(add) = (%q, %v), want (\"42\", nil)", sumRes, err)
	}

	// 5. Bidirectional Go -> JS RPC invoke.
	greetRes, err := bridge.Invoke[string](ctx, br, "greet", "Etch")
	if err != nil || greetRes != "Hello, Etch!" {
		t.Fatalf("Go->JS Invoke(greet) = (%q, %v), want (\"Hello, Etch!\", nil)", greetRes, err)
	}

	// 6. JS -> Go emit & Go -> JS Emit.
	if err := be.Eval(`window.__etchWebView.emit("ping", {n: 99})`); err != nil {
		t.Fatalf("Eval emit: %v", err)
	}
	waitUntil(t, 5*time.Second, "ping event 99", func() bool { return pingGot.Load() == 99 })

	if err := br.Emit("pong", "ok-from-go"); err != nil {
		t.Fatalf("br.Emit: %v", err)
	}
	waitUntil(t, 5*time.Second, "pong delivered to JS", func() bool {
		v, err := be.EvalResult(ctx, "window.__events[0]")
		return err == nil && v == `"ok-from-go"`
	})

	// 7. SetUserScripts replaces user script while preserving internal bridge script.
	loadDone.Store(false)
	if err := be.SetUserScripts([]protocol.UserScript{
		{Source: "window.__userTag = 'v2';", InjectionTime: protocol.InjectDocumentStart},
	}); err != nil {
		t.Fatalf("SetUserScripts: %v", err)
	}
	if err := be.Reload(true); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	waitUntil(t, 10*time.Second, "reloaded after SetUserScripts", loadDone.Load)
	tag, err := be.EvalResult(ctx, "window.__userTag")
	if err != nil || tag != `"v2"` {
		t.Fatalf("after SetUserScripts+Reload __userTag = (%q, %v), want \"v2\"", tag, err)
	}
	hasBridge, err := be.EvalResult(ctx, "typeof window.__etchWebView === 'object'")
	if err != nil || hasBridge != "true" {
		t.Fatalf("internal bridge script lost after SetUserScripts: (%q, %v)", hasBridge, err)
	}
}

func TestLinuxWPENavigationPolicyAndHistory(t *testing.T) {
	requireWPE(t)

	mux := http.NewServeMux()
	mux.HandleFunc("/p1", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<!doctype html><title>P1</title><h1>Page 1</h1>")
	})
	mux.HandleFunc("/p2", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<!doctype html><title>P2</title><h1>Page 2</h1>")
	})
	mux.HandleFunc("/blocked", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<!doctype html><title>Blocked</title>")
	})

	var loads atomic.Int32
	var blockedSeen atomic.Bool

	be, err := NewHeadless(protocol.Options{
		URL:       "app://nav/p1",
		Ephemeral: true,
		Schemes:   []protocol.SchemeHandler{{Scheme: "app", Handler: mux}},
	}, protocol.Callbacks{
		OnNavigation: func(ev protocol.NavigationEvent) protocol.NavigationDecision {
			if strings.Contains(ev.URL, "/blocked") {
				blockedSeen.Store(true)
				return protocol.NavigationCancel
			}
			return protocol.NavigationAllow
		},
		OnLoadChanged: func(ev protocol.LoadEvent) {
			if ev.State == protocol.LoadFinished {
				loads.Add(1)
			}
		},
	})
	if err != nil {
		t.Fatalf("NewHeadless: %v", err)
	}
	defer be.Close()

	waitUntil(t, 10*time.Second, "p1 loaded", func() bool { return loads.Load() >= 1 && be.Title() == "P1" })

	if err := be.LoadURL("app://nav/p2"); err != nil {
		t.Fatalf("LoadURL p2: %v", err)
	}
	waitUntil(t, 10*time.Second, "p2 loaded", func() bool { return loads.Load() >= 2 && be.Title() == "P2" })
	if !be.CanGoBack() {
		t.Fatal("CanGoBack() = false after navigating p1 -> p2")
	}

	// Blocked navigation should be cancelled and keep URL/Title on P2.
	if err := be.LoadURL("app://nav/blocked"); err != nil {
		t.Fatalf("LoadURL blocked: %v", err)
	}
	waitUntil(t, 5*time.Second, "blocked decision seen", blockedSeen.Load)
	time.Sleep(150 * time.Millisecond)
	if be.Title() != "P2" {
		t.Fatalf("Title after cancelled navigation = %q, want P2", be.Title())
	}

	// Back -> P1, Forward -> P2.
	if err := be.GoBack(); err != nil {
		t.Fatalf("GoBack: %v", err)
	}
	waitUntil(t, 10*time.Second, "GoBack to P1", func() bool { return be.Title() == "P1" })
	if !be.CanGoForward() {
		t.Fatal("CanGoForward() = false after GoBack")
	}
	if err := be.GoForward(); err != nil {
		t.Fatalf("GoForward: %v", err)
	}
	waitUntil(t, 10*time.Second, "GoForward to P2", func() bool { return be.Title() == "P2" })
}

func TestLinuxWPEInputScrollCursorAndControls(t *testing.T) {
	requireWPE(t)

	var loadDone atomic.Bool
	html := `<!doctype html><html><body style="margin:0;padding:0;height:2000px;">
<button id="btn" style="position:fixed;left:0;top:0;width:150px;height:60px;cursor:pointer;"
  onclick="window.__clicks = (window.__clicks || 0) + 1">Click</button>
<input id="inp" style="position:fixed;left:0;top:70px;width:180px;height:36px;" />
<script>
window.__clicks = 0;
window.__keys = [];
window.addEventListener("keydown", function(e) { window.__keys.push(e.key); });
</script>
</body></html>`

	be, err := NewHeadless(protocol.Options{
		HTML:      html,
		BaseURL:   "https://input.local/",
		Ephemeral: true,
		Zoom:      1.0,
	}, protocol.Callbacks{
		OnLoadChanged: func(ev protocol.LoadEvent) {
			if ev.State == protocol.LoadFinished {
				loadDone.Store(true)
			}
		},
	})
	if err != nil {
		t.Fatalf("NewHeadless: %v", err)
	}
	defer be.Close()

	tb := be.(TextureBackend)
	tb.Resize(300, 200, 1.0)
	waitUntil(t, 10*time.Second, "input page loaded", loadDone.Load)

	// Wait for first frame so layout & hit testing are live.
	waitUntil(t, 10*time.Second, "first frame rendered", func() bool {
		if f, ok := tb.ConsumeFrame(); ok {
			f.Release()
			return true
		}
		return false
	})

	tb.OnFocus(true)
	tb.OnPointerMove(40, 20, 0, 0)
	tb.OnPointerDown(40, 20, input.ButtonPrimary, 1, 0)
	tb.OnPointerUp(40, 20, input.ButtonPrimary, 0)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	waitUntil(t, 5*time.Second, "button click count == 1", func() bool {
		v, err := be.EvalResult(ctx, "window.__clicks")
		return err == nil && v == "1"
	})

	// Check dynamic CSS cursor over pointer button.
	tb.OnPointerMove(45, 25, 0, 0)
	waitUntil(t, 3*time.Second, "CursorPointer over button", func() bool {
		return tb.Cursor() == input.CursorPointer
	})

	// Click input, wait for focus to settle in WPEWebProcess, then send keyboard + text input.
	tb.OnPointerMove(40, 85, 0, 0)
	tb.OnPointerDown(40, 85, input.ButtonPrimary, 1, 0)
	tb.OnPointerUp(40, 85, input.ButtonPrimary, 0)
	waitUntil(t, 5*time.Second, "input focused", func() bool {
		v, err := be.EvalResult(ctx, "document.activeElement && document.activeElement.id")
		return err == nil && v == `"inp"`
	})
	tb.OnKeyDown(input.KeyA, input.KeyA, input.CodeKeyA, 0, false)
	tb.OnKeyUp(input.KeyA, input.KeyA, input.CodeKeyA, 0)
	tb.OnTextInput("bc")

	waitUntil(t, 5*time.Second, "keydown recorded", func() bool {
		v, err := be.EvalResult(ctx, "window.__keys.includes('a')")
		return err == nil && v == "true"
	})
	waitUntil(t, 5*time.Second, "input received typed text", func() bool {
		v, err := be.EvalResult(ctx, "document.getElementById('inp').value")
		return err == nil && strings.Contains(v, "bc")
	})

	// Scroll should be consumed when ScrollToContainer == false.
	if !tb.OnScroll(100, 100, 0, -50, true, input.ScrollPhaseChanged, 0) {
		t.Fatal("OnScroll returned false when ScrollToContainer is false")
	}

	// Zoom, mute, and ClearBrowsingData.
	if err := be.SetZoom(1.5); err != nil {
		t.Fatalf("SetZoom(1.5): %v", err)
	}
	if be.Zoom() != 1.5 {
		t.Fatalf("Zoom() = %v, want 1.5", be.Zoom())
	}
	if err := be.SetZoom(0); err == nil {
		t.Fatal("SetZoom(0) succeeded, want error")
	}
	if err := be.SetMuted(true); err != nil {
		t.Fatalf("SetMuted(true): %v", err)
	}
	if !be.IsMuted() {
		t.Fatal("IsMuted() = false, want true")
	}
	if err := be.ClearBrowsingData(ctx); err != nil {
		t.Fatalf("ClearBrowsingData: %v", err)
	}

	// ScrollToContainer == true must return false from OnScroll, and Transparent
	// CapturePNG must produce transparent alpha until SetBackgroundColor overrides it.
	var transLoaded atomic.Bool
	be2, err := NewHeadless(protocol.Options{
		HTML:              `<!doctype html><body style="margin:0;background:transparent;"></body>`,
		BaseURL:           "https://trans.local/",
		ScrollToContainer: true,
		Transparent:       true,
		Ephemeral:         true,
	}, protocol.Callbacks{
		OnLoadChanged: func(ev protocol.LoadEvent) {
			if ev.State == protocol.LoadFinished {
				transLoaded.Store(true)
			}
		},
	})
	if err != nil {
		t.Fatalf("NewHeadless(ScrollToContainer): %v", err)
	}
	defer be2.Close()
	tb2 := be2.(TextureBackend)
	tb2.Resize(64, 64, 1.0)
	if tb2.OnScroll(10, 10, 0, -20, false, input.ScrollPhaseNone, 0) {
		t.Fatal("OnScroll returned true when ScrollToContainer is true")
	}
	waitUntil(t, 10*time.Second, "transparent page loaded", transLoaded.Load)
	tPNG, err := be2.CapturePNG(ctx)
	if err != nil {
		t.Fatalf("Transparent CapturePNG: %v", err)
	}
	tImg, err := png.Decode(bytes.NewReader(tPNG))
	if err != nil {
		t.Fatalf("decode transparent PNG: %v", err)
	}
	_, _, _, ta := tImg.At(32, 32).RGBA()
	if ta != 0 {
		t.Fatalf("transparent CapturePNG alpha = %d, want 0", ta>>8)
	}
	if err := be2.SetBackgroundColor("#ff0000"); err != nil {
		t.Fatalf("SetBackgroundColor(#ff0000) on transparent view: %v", err)
	}
	waitUntil(t, 5*time.Second, "opaque red after SetBackgroundColor", func() bool {
		b, err := be2.CapturePNG(ctx)
		if err != nil {
			return false
		}
		im, err := png.Decode(bytes.NewReader(b))
		if err != nil {
			return false
		}
		r, g, bl, a := im.At(32, 32).RGBA()
		return r>>8 > 200 && g>>8 < 40 && bl>>8 < 40 && a>>8 > 240
	})
}

func countOpenFDs(t *testing.T) int {
	t.Helper()
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatalf("ReadDir(/proc/self/fd): %v", err)
	}
	return len(ents)
}

func TestLinuxWPECreateCloseStressNoLeaks(t *testing.T) {
	requireWPE(t)

	// Warm up shared GLib runtime + headless display before measuring baseline FDs.
	warm, err := NewHeadless(protocol.Options{HTML: "<body>warm</body>", Ephemeral: true}, protocol.Callbacks{})
	if err != nil {
		t.Fatalf("warmup NewHeadless: %v", err)
	}
	_ = warm.Close()
	time.Sleep(150 * time.Millisecond)

	baseFDs := countOpenFDs(t)
	var closedCount atomic.Int32

	for i := range 6 {
		var loadDone atomic.Bool
		var closeMu sync.Mutex
		be, err := NewHeadless(protocol.Options{
			HTML:      fmt.Sprintf("<!doctype html><title>S%d</title><body style='background:#224466'>%d</body>", i, i),
			BaseURL:   "https://stress.local/",
			Ephemeral: true,
		}, protocol.Callbacks{
			OnLoadChanged: func(ev protocol.LoadEvent) {
				if ev.State == protocol.LoadFinished {
					loadDone.Store(true)
				}
			},
			OnClosed: func() {
				closeMu.Lock()
				closedCount.Add(1)
				closeMu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("iter %d NewHeadless: %v", i, err)
		}
		tb := be.(TextureBackend)
		tb.Resize(128, 96, 1.0)
		waitUntil(t, 10*time.Second, fmt.Sprintf("iter %d load", i), loadDone.Load)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		got, err := be.EvalResult(ctx, fmt.Sprintf("%d * 2", i))
		cancel()
		if err != nil || got != fmt.Sprintf("%d", i*2) {
			_ = be.Close()
			t.Fatalf("iter %d EvalResult = (%q, %v)", i, got, err)
		}

		if f, ok := tb.ConsumeFrame(); ok {
			f.Release()
		}
		if err := be.Close(); err != nil {
			t.Fatalf("iter %d Close: %v", i, err)
		}
		if !be.IsClosed() {
			t.Fatalf("iter %d IsClosed() = false after Close()", i)
		}
		if err := be.Eval("1"); !errors.Is(err, protocol.ErrClosed) {
			t.Fatalf("iter %d Eval after Close = %v, want ErrClosed", i, err)
		}
	}

	waitUntil(t, 3*time.Second, "all OnClosed fired", func() bool { return closedCount.Load() == 6 })
	time.Sleep(300 * time.Millisecond)
	afterFDs := countOpenFDs(t)
	t.Logf("Open FDs: baseline=%d after 6 create/close cycles=%d (delta=%d)", baseFDs, afterFDs, afterFDs-baseFDs)
	if afterFDs-baseFDs > 16 {
		t.Fatalf("suspected FD leak: baseline=%d after=%d (delta=%d)", baseFDs, afterFDs, afterFDs-baseFDs)
	}
}

func TestLinuxWPEPathDiscoveryAndIMEHelpers(t *testing.T) {
	t.Parallel()

	paths := candidateWPEPathsFor("/custom/wpe", "/opt/myapp/bin/myapp", "/home/alice", "aarch64-linux-gnu")
	wantPrefix := []string{
		"/custom/wpe/libWPEWebKit-2.0.so.1",
		"/custom/wpe/libWPEWebKit-2.0.so",
		"/opt/myapp/bin/wpe/libWPEWebKit-2.0.so.1",
		"/opt/myapp/bin/wpe/libWPEWebKit-2.0.so",
		"/opt/myapp/bin/wpe/lib/libWPEWebKit-2.0.so.1",
		"/opt/myapp/bin/wpe/lib/libWPEWebKit-2.0.so",
		"/opt/myapp/bin/lib/wpe/libWPEWebKit-2.0.so.1",
		"/opt/myapp/bin/lib/wpe/libWPEWebKit-2.0.so",
		"/home/alice/.local/wpe/lib/libWPEWebKit-2.0.so.1",
		"/home/alice/.local/wpe/lib/libWPEWebKit-2.0.so",
		"/home/alice/.local/wpe/root/usr/lib/aarch64-linux-gnu/libWPEWebKit-2.0.so.1",
		"/home/alice/.local/wpe/root/usr/lib/aarch64-linux-gnu/libWPEWebKit-2.0.so",
		"libWPEWebKit-2.0.so.1",
		"libWPEWebKit-2.0.so",
		"/usr/lib/aarch64-linux-gnu/libWPEWebKit-2.0.so.1",
		"/usr/lib/aarch64-linux-gnu/libWPEWebKit-2.0.so",
	}
	if len(paths) < len(wantPrefix) {
		t.Fatalf("candidateWPEPathsFor len = %d, want >= %d (%v)", len(paths), len(wantPrefix), paths)
	}
	for i, want := range wantPrefix {
		if paths[i] != want {
			t.Fatalf("candidateWPEPathsFor[%d] = %q, want %q (all=%v)", i, paths[i], want, paths)
		}
	}

	// Verify deduplication when ETCH_WPE_LIB_DIR matches <exeDir>/wpe.
	dedup := candidateWPEPathsFor("/opt/app/wpe", "/opt/app/mybin", "", "x86_64-linux-gnu")
	seen := make(map[string]bool, len(dedup))
	for _, p := range dedup {
		if seen[p] {
			t.Fatalf("duplicate path %q in %v", p, dedup)
		}
		seen[p] = true
	}

	// Verify detectPrefixDir handles both bundle flat (<exeDir>/wpe) and lib (<exeDir>/wpe/lib).
	if got := detectPrefixDir(filepath.Join("/opt/app", "wpe")); got != "/opt/app/wpe" {
		t.Fatalf("detectPrefixDir(/opt/app/wpe) = %q, want /opt/app/wpe", got)
	}
	if got := detectPrefixDir(filepath.Join("/opt/app", "wpe", "lib")); got != "/opt/app/wpe" {
		t.Fatalf("detectPrefixDir(/opt/app/wpe/lib) = %q, want /opt/app/wpe", got)
	}

	// Verify IME rune offset clamping & inverted selection normalization.
	runeLen, c, s0, s1 := clampCompositionRanges("にほんご", 99, 3, 1)
	if runeLen != 4 || c != 4 || s0 != 1 || s1 != 3 {
		t.Fatalf("clampCompositionRanges = (%d,%d,%d,%d), want (4,4,1,3)", runeLen, c, s0, s1)
	}
	runeLen, c, s0, s1 = clampCompositionRanges("ab", -5, -2, -1)
	if runeLen != 2 || c != 0 || s0 != 0 || s1 != 0 {
		t.Fatalf("clampCompositionRanges(neg) = (%d,%d,%d,%d), want (2,0,0,0)", runeLen, c, s0, s1)
	}
}

func TestLinuxWPEIMEComposition(t *testing.T) {
	requireWPE(t)

	var loadDone atomic.Bool
	html := `<!doctype html><html><body style="margin:0;padding:0;">
<input id="ime" type="text" style="position:fixed;left:0;top:0;width:240px;height:40px;" />
<script>
window.__imeEvents = [];
const inp = document.getElementById("ime");
["compositionstart", "compositionupdate", "compositionend", "input"].forEach(function(t) {
	inp.addEventListener(t, function(e) {
		window.__imeEvents.push({type: t, data: e.data || "", value: inp.value});
	});
});
</script>
</body></html>`

	be, err := NewHeadless(protocol.Options{
		HTML:      html,
		BaseURL:   "https://ime.local/",
		Ephemeral: true,
	}, protocol.Callbacks{
		OnLoadChanged: func(ev protocol.LoadEvent) {
			if ev.State == protocol.LoadFinished {
				loadDone.Store(true)
			}
		},
	})
	if err != nil {
		t.Fatalf("NewHeadless: %v", err)
	}
	defer be.Close()

	tb := be.(TextureBackend)
	cb, ok := be.(CompositionBackend)
	if !ok {
		t.Fatal("Linux WPE backend does not implement CompositionBackend")
	}
	tb.Resize(300, 120, 1.0)
	waitUntil(t, 10*time.Second, "IME page loaded", loadDone.Load)
	waitUntil(t, 10*time.Second, "IME first frame", func() bool {
		if f, ok := tb.ConsumeFrame(); ok {
			f.Release()
			return true
		}
		return false
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Focus the input element via real pointer click + focus.
	tb.OnFocus(true)
	tb.OnPointerMove(40, 20, 0, 0)
	tb.OnPointerDown(40, 20, input.ButtonPrimary, 1, 0)
	tb.OnPointerUp(40, 20, input.ButtonPrimary, 0)
	waitUntil(t, 5*time.Second, "IME input focused", func() bool {
		v, err := be.EvalResult(ctx, `document.activeElement && document.activeElement.id`)
		return err == nil && v == `"ime"`
	})

	// 1. Preedit start + update -> verify compositionstart & compositionupdate fire.
	cb.OnComposition("ni", 2, 0, 2)
	cb.OnComposition("nihao", 5, 0, 5)
	waitUntil(t, 5*time.Second, "preedit update nihao in DOM", func() bool {
		v, err := be.EvalResult(ctx, `({
			val: document.getElementById("ime").value,
			started: window.__imeEvents.some(e => e.type === "compositionstart"),
			updated: window.__imeEvents.some(e => e.type === "compositionupdate" && e.data === "nihao")
		})`)
		return err == nil && strings.Contains(v, `"val":"nihao"`) &&
			strings.Contains(v, `"started":true`) && strings.Contains(v, `"updated":true`)
	})

	// 2. Commit via OnTextInput -> verify compositionend fires and final CJK text commits.
	tb.OnTextInput("你好")
	waitUntil(t, 5*time.Second, "committed 你好 in DOM", func() bool {
		v, err := be.EvalResult(ctx, `({
			val: document.getElementById("ime").value,
			ended: window.__imeEvents.some(e => e.type === "compositionend")
		})`)
		return err == nil && strings.Contains(v, `"val":"你好"`) && strings.Contains(v, `"ended":true`)
	})

	// 3. Multi-byte preedit + ClearComposition cancel -> preedit must NOT remain committed.
	cb.OnComposition("にほん", 2, 0, 2)
	waitUntil(t, 5*time.Second, "second preedit にほん visible", func() bool {
		v, err := be.EvalResult(ctx, `document.getElementById("ime").value`)
		return err == nil && strings.Contains(v, "にほん")
	})
	cb.ClearComposition()
	waitUntil(t, 5*time.Second, "ClearComposition reverted value to 你好", func() bool {
		v, err := be.EvalResult(ctx, `document.getElementById("ime").value`)
		return err == nil && v == `"你好"`
	})

	// 4. Empty OnComposition("") also cancels cleanly.
	cb.OnComposition("cancelme", 8, 0, 8)
	waitUntil(t, 5*time.Second, "third preedit visible", func() bool {
		v, err := be.EvalResult(ctx, `document.getElementById("ime").value`)
		return err == nil && strings.Contains(v, "cancelme")
	})
	cb.OnComposition("", 0, 0, 0)
	waitUntil(t, 5*time.Second, "OnComposition('') reverted value to 你好", func() bool {
		v, err := be.EvalResult(ctx, `document.getElementById("ime").value`)
		return err == nil && v == `"你好"`
	})
	t.Log("Linux WPE inline IME preedit + commit + ClearComposition verified headlessly")
}

func TestLinuxWPEDMABufZeroCopyAndFallback(t *testing.T) {
	requireWPE(t)

	// Warm up shared GLib runtime before measuring FD baseline.
	warm, err := NewHeadless(protocol.Options{HTML: "<body>warm</body>", Ephemeral: true}, protocol.Callbacks{})
	if err != nil {
		t.Fatalf("warmup NewHeadless: %v", err)
	}
	_ = warm.Close()
	time.Sleep(150 * time.Millisecond)
	baseFDs := countOpenFDs(t)

	var loadDone atomic.Bool
	be, err := NewHeadless(protocol.Options{
		HTML:      `<!doctype html><html><body style="margin:0;padding:0;width:100vw;height:100vh;background:#20aa40;"></body></html>`,
		BaseURL:   "https://dmabuf.local/",
		Ephemeral: true,
	}, protocol.Callbacks{
		OnLoadChanged: func(ev protocol.LoadEvent) {
			if ev.State == protocol.LoadFinished {
				loadDone.Store(true)
			}
		},
	})
	if err != nil {
		t.Fatalf("NewHeadless: %v", err)
	}
	defer be.Close()

	wv := be.(*linuxWebView)
	tb := be.(TextureBackend)

	// Enable zero-copy DMA-BUF export explicitly in headless mode to verify
	// WPEBufferDMABuf -> gpu.ExternalTextureDesc{Kind: ExternalHandleDMABuf} + OnRelease fencing.
	wv.setAllowDMABuf(true)
	tb.Resize(192, 128, 1.0)
	waitUntil(t, 10*time.Second, "DMA-BUF test page loaded", loadDone.Load)

	var dmabufFrame TextureFrame
	var sawDMABuf bool
	waitUntil(t, 10*time.Second, "192x128 DMA-BUF external texture frame", func() bool {
		f, ok := tb.ConsumeFrame()
		if !ok {
			return false
		}
		if f.Kind == TextureFrameExternal && f.Desc.Kind == gpu.ExternalHandleDMABuf && f.Desc.Width == 192 && f.Desc.Height == 128 {
			dmabufFrame = f
			sawDMABuf = true
			return true
		}
		f.Release()
		return false
	})
	if !sawDMABuf {
		t.Fatal("expected zero-copy TextureFrameExternal (ExternalHandleDMABuf) frame")
	}

	desc := dmabufFrame.Desc
	if desc.PlaneCount != 1 {
		dmabufFrame.Release()
		t.Fatalf("DMA-BUF PlaneCount = %d, want 1", desc.PlaneCount)
	}
	if desc.Strides[0] < uint32(desc.Width*4) {
		dmabufFrame.Release()
		t.Fatalf("DMA-BUF stride[0] = %d, want >= %d", desc.Strides[0], desc.Width*4)
	}
	if desc.Format != gpu.TexFormatBGRA8Premul && desc.Format != gpu.TexFormatRGBA8Premul {
		dmabufFrame.Release()
		t.Fatalf("DMA-BUF Format = %v, want BGRA8Premul or RGBA8Premul", desc.Format)
	}
	if desc.BackendHint != gpu.BackendVulkan {
		dmabufFrame.Release()
		t.Fatalf("DMA-BUF BackendHint = %v, want BackendVulkan", desc.BackendHint)
	}
	if desc.FD < 0 {
		dmabufFrame.Release()
		t.Fatalf("DMA-BUF FD = %d, want >= 0", desc.FD)
	}
	fdFlags, err := unix.FcntlInt(uintptr(desc.FD), unix.F_GETFD, 0)
	if err != nil {
		dmabufFrame.Release()
		t.Fatalf("DMA-BUF FD %d is not a valid open descriptor: %v", desc.FD, err)
	}
	if fdFlags&unix.FD_CLOEXEC == 0 {
		dmabufFrame.Release()
		t.Fatalf("DMA-BUF FD %d missing FD_CLOEXEC flag", desc.FD)
	}
	fourcc := wv.lastDMABufFourCC.Load()
	if fourcc == 0 {
		dmabufFrame.Release()
		t.Fatal("lastDMABufFourCC == 0, want valid DRM fourcc")
	}
	t.Logf("Zero-copy DMA-BUF frame verified: %dx%d fd=%d stride=%d offset=%d fourcc=0x%08x hasMod=%v mod=0x%x fmt=%v",
		desc.Width, desc.Height, desc.FD, desc.Strides[0], desc.Offsets[0], fourcc, desc.HasDRMModifier, desc.DRMModifier, desc.Format)

	// Releasing the frame must close the dup'd DMA-BUF FD synchronously and be idempotent.
	exportedFD := desc.FD
	dmabufFrame.Release()
	dmabufFrame.Release()
	if _, err := unix.FcntlInt(uintptr(exportedFD), unix.F_GETFD, 0); !errors.Is(err, unix.EBADF) {
		t.Fatalf("DMA-BUF FD %d still open after Release() (err=%v, want EBADF)", exportedFD, err)
	}

	// Switch back to CPU pixel fallback and verify automatic CPU readback still works seamlessly.
	wv.setAllowDMABuf(false)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := be.EvalResult(ctx, `document.body.style.background = "#ee1020"; true`); err != nil {
		t.Fatalf("EvalResult repaint: %v", err)
	}
	waitUntil(t, 10*time.Second, "CPU pixel fallback red frame", func() bool {
		f, ok := tb.ConsumeFrame()
		if !ok {
			return false
		}
		defer f.Release()
		if f.Kind != TextureFramePixels || f.Width != 192 || f.Height != 128 {
			return false
		}
		r, g, b := sampleFrameRGB(f, 96, 64)
		return r > 200 && g < 60 && b < 60
	})

	if err := be.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	time.Sleep(250 * time.Millisecond)
	afterFDs := countOpenFDs(t)
	t.Logf("DMA-BUF + fallback FD delta: baseline=%d after=%d (delta=%d)", baseFDs, afterFDs, afterFDs-baseFDs)
	if afterFDs-baseFDs > 12 {
		t.Fatalf("suspected FD leak after DMA-BUF zero-copy test: baseline=%d after=%d", baseFDs, afterFDs)
	}
}

func TestLinuxWPEProcessFailedResilienceAndRecovery(t *testing.T) {
	requireWPE(t)

	loadCh := make(chan string, 8)
	failCh := make(chan protocol.ProcessFailedEvent, 4)

	be, err := NewHeadless(protocol.Options{
		HTML:      `<!doctype html><html><head><title>PreKill</title></head><body>ok</body></html>`,
		BaseURL:   "https://proc.local/",
		Ephemeral: true,
	}, protocol.Callbacks{
		OnLoadChanged: func(ev protocol.LoadEvent) {
			if ev.State == protocol.LoadFinished {
				select {
				case loadCh <- ev.URL:
				default:
				}
			}
		},
		OnProcessFailed: func(ev protocol.ProcessFailedEvent) {
			select {
			case failCh <- ev:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("NewHeadless: %v", err)
	}
	defer be.Close()

	select {
	case <-loadCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for initial page load")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if v, err := be.EvalResult(ctx, "2 + 3"); err != nil || v != "5" {
		t.Fatalf("pre-kill EvalResult = (%q, %v), want (\"5\", nil)", v, err)
	}

	// Start an in-flight never-resolving EvalResult, then terminate WPEWebProcess.
	wv := be.(*linuxWebView)
	evalErrCh := make(chan error, 1)
	go func() {
		_, err := be.EvalResult(ctx, `new Promise(() => {})`)
		evalErrCh <- err
	}()
	waitUntil(t, 3*time.Second, "in-flight EvalResult registered", func() bool {
		wv.pendingMu.Lock()
		defer wv.pendingMu.Unlock()
		return len(wv.pendingEvals) > 0
	})
	time.Sleep(50 * time.Millisecond)

	if !wv.terminateWebProcessForTest() {
		t.Skip("webkit_web_view_terminate_web_process unavailable in this WPE WebKit build")
	}

	select {
	case ev := <-failCh:
		if ev.Kind != protocol.ProcessFailureKilled || !ev.Recoverable {
			t.Fatalf("OnProcessFailed = %+v, want Kind=killed Recoverable=true", ev)
		}
		t.Logf("Linux WPE OnProcessFailed fired cleanly: %+v", ev)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for OnProcessFailed after web process termination")
	}

	select {
	case err := <-evalErrCh:
		if err == nil {
			t.Fatal("in-flight EvalResult succeeded across web process termination, want error")
		}
		t.Logf("In-flight EvalResult failed cleanly on termination: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight EvalResult hung after web process termination")
	}

	// Recover via LoadHTML and verify JS execution works again.
	for len(loadCh) > 0 {
		<-loadCh
	}
	if err := be.LoadHTML(`<!doctype html><html><head><title>RecoveredWPE</title></head><body>ok</body></html>`, "https://proc.local/recovered"); err != nil {
		t.Fatalf("LoadHTML recovery: %v", err)
	}
	select {
	case <-loadCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for recovery page load")
	}
	if v, err := be.EvalResult(ctx, "6 * 7"); err != nil || v != "42" {
		t.Fatalf("post-recovery EvalResult = (%q, %v), want (\"42\", nil)", v, err)
	}
}
