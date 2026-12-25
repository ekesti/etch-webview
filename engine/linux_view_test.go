//go:build linux && !android && (amd64 || arm64)

package engine_test

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"ekesti.dev/etch-webview/bridge"
	"ekesti.dev/etch-webview/engine"
	"ekesti.dev/etch-webview/protocol"
	"ekesti.dev/etch-webview/view"
)

// TestLinuxFileServerRedirectAndInitBridge verifies headlessly on Linux WPE
// WebKit that:
//  1. http.FileServer(http.FS(...)) serving app://localhost/index.html follows
//     the in-process 301 redirect (/index.html -> /) seamlessly to 200 OK.
//  2. protocol.WithCSP(protocol.DefaultAppCSP, ...) applies CSP cleanly.
//  3. view.Options.InitBridge registers RPC handlers BEFORE initial navigation
//     so an immediate top-level startup JS -> Go RPC completes with zero race.
func TestLinuxFileServerRedirectAndInitBridge(t *testing.T) {
	info := engine.Probe()
	if !info.Available {
		t.Skipf("WPE WebKit unavailable: %s", info.InstallHint)
	}

	fsys := fstest.MapFS{
		"index.html": {
			Data: []byte(`<!doctype html>
<html>
<head><title>LinuxRedirectBoot</title></head>
<body>
<div id="status">booting</div>
<script src="/app.js"></script>
</body>
</html>`),
		},
		"app.js": {
			Data: []byte(`window.__handshakePromise = window.__etchWebView.invoke("handshake", {client: "linux-fileserver"})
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

	wv, err := view.NewHeadless(view.Options{
		Options: protocol.Options{
			URL:       "app://localhost/index.html",
			Ephemeral: true,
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
				reply := "LINUX-OK:" + req.Client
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
		t.Fatalf("view.NewHeadless: %v", err)
	}
	defer wv.Close()

	select {
	case <-loadDone:
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for app://localhost/index.html (301->200) load")
	}

	select {
	case got := <-rpcDone:
		if got != "LINUX-OK:linux-fileserver" {
			t.Fatalf("startup handshake RPC = %q, want LINUX-OK:linux-fileserver", got)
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
	if !strings.Contains(statusText, `"status":"LINUX-OK:linux-fileserver"`) ||
		!strings.Contains(statusText, `"secure":true`) ||
		!strings.Contains(statusText, `"origin":"app://localhost"`) {
		t.Fatalf("unexpected handshake status JSON: %s", statusText)
	}
	if rpcCalls.Load() != 1 {
		t.Fatalf("rpcCalls = %d, want 1", rpcCalls.Load())
	}
	t.Logf("Linux http.FileServer 301->200 + DefaultAppCSP + zero-race InitBridge verified headlessly: %s", statusText)
}
