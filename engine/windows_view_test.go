//go:build windows && (amd64 || arm64)

package engine_test

import (
	"context"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"ekesti.dev/etch"
	"ekesti.dev/etch/ui"

	"ekesti.dev/etch-webview/bridge"
	"ekesti.dev/etch-webview/engine"
	"ekesti.dev/etch-webview/protocol"
	"ekesti.dev/etch-webview/view"
)

// TestWindowsFileServerRedirectAndInitBridge verifies end-to-end on live
// Windows WebView2 that:
//  1. http.FileServer(http.FS(...)) serving app://localhost/index.html follows
//     the in-process 301 redirect (/index.html -> /) seamlessly to 200 OK.
//  2. protocol.WithCSP(protocol.DefaultAppCSP, ...) attaches CSP cleanly.
//  3. view.Options.InitBridge registers RPC handlers BEFORE initial navigation
//     so an immediate top-level startup JS -> Go RPC completes with zero race.
func TestWindowsFileServerRedirectAndInitBridge(t *testing.T) {
	if !engine.Probe().Available {
		t.Skip("WebView2 runtime unavailable")
	}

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
		Title:         "EtchWebView2RedirectInitBridge",
		Width:         320,
		Height:        240,
		Position:      &etch.Point{X: 32, Y: 32},
		Hidden:        true,
		Frameless:     true,
		DisableShadow: true,
		SkipTaskbar:   true,
		Content:       root.Content(),
	})
	if err != nil {
		t.Fatalf("etch.NewWindow: %v", err)
	}
	win.ShowInactive()
	t.Cleanup(func() {
		nvState.Set(nil)
		win.Destroy()
	})

	dataDir, err := os.MkdirTemp("", "etch-wv2-initbridge-*")
	if err != nil {
		t.Fatalf("os.MkdirTemp: %v", err)
	}
	t.Cleanup(func() {
		deadline := time.Now().Add(3 * time.Second)
		for {
			if err := os.RemoveAll(dataDir); err == nil || time.Now().After(deadline) {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	})

	fsys := fstest.MapFS{
		"index.html": {
			Data: []byte(`<!doctype html>
<html>
<head><title>RedirectBoot</title></head>
<body>
<div id="status">booting</div>
<script src="/app.js"></script>
</body>
</html>`),
		},
		"app.js": {
			Data: []byte(`window.__handshakePromise = window.__etchWebView.invoke("handshake", {client: "win-fileserver"})
	.then(function(res) {
		window.__handshakeReply = res;
		document.getElementById("status").textContent = res.banner;
		document.title = res.banner;
		return res;
	});`),
		},
	}

	type hsReq struct {
		Client string `json:"client"`
	}
	type hsResp struct {
		Banner string `json:"banner"`
	}

	var rpcCalls atomic.Int32
	rpcDone := make(chan string, 1)
	loadDone := make(chan string, 4)

	wv, err := view.New(win, view.Options{
		Options: protocol.Options{
			DataDir: dataDir,
			URL:     "app://localhost/index.html",
			Schemes: []protocol.SchemeHandler{
				{
					Scheme:  "app",
					Handler: protocol.WithCSP(protocol.DefaultAppCSP, http.FileServer(http.FS(fsys))),
				},
			},
		},
		InitBridge: func(br *bridge.Bridge) {
			bridge.BindFunc(br, "handshake", func(_ context.Context, req hsReq) (hsResp, error) {
				rpcCalls.Add(1)
				reply := "WIN-OK:" + req.Client
				select {
				case rpcDone <- reply:
				default:
				}
				return hsResp{Banner: reply}, nil
			})
		},
		Callbacks: protocol.Callbacks{
			OnLoadChanged: func(ev protocol.LoadEvent) {
				if ev.State == protocol.LoadFinished {
					select {
					case loadDone <- ev.URL:
					default:
					}
				}
			},
		},
	})
	if err != nil {
		t.Fatalf("view.New: %v", err)
	}
	defer wv.Close()
	nvState.Set(wv.NativeView())
	defer nvState.Set(nil)

	select {
	case <-loadDone:
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for app://localhost/index.html (301->200) load")
	}

	select {
	case got := <-rpcDone:
		if got != "WIN-OK:win-fileserver" {
			t.Fatalf("startup handshake RPC = %q, want WIN-OK:win-fileserver", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for zero-race InitBridge startup RPC")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	statusText, err := wv.EvalResult(ctx, `window.__handshakePromise.then(() => ({
		status: document.getElementById("status").textContent,
		secure: window.isSecureContext,
		origin: location.origin
	}))`)
	if err != nil {
		t.Fatalf("EvalResult(handshake status): %v", err)
	}
	if !strings.Contains(statusText, `"status":"WIN-OK:win-fileserver"`) ||
		!strings.Contains(statusText, `"secure":true`) ||
		!strings.Contains(statusText, `"origin":"app://localhost"`) {
		t.Fatalf("unexpected handshake status JSON: %s", statusText)
	}
	if rpcCalls.Load() != 1 {
		t.Fatalf("rpcCalls = %d, want 1", rpcCalls.Load())
	}
	t.Logf("Windows http.FileServer 301->200 + DefaultAppCSP + zero-race InitBridge verified: %s", statusText)
}
