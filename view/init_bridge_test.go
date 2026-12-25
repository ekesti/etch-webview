package view

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"ekesti.dev/etch"

	"ekesti.dev/etch-webview/bridge"
	"ekesti.dev/etch-webview/engine"
	"ekesti.dev/etch-webview/protocol"
)

type initBridgeMockBackend struct {
	mu      sync.Mutex
	evals   []string
	evalCh  chan string
	closed  bool
	onClose func()
}

func (m *initBridgeMockBackend) NativeView() *etch.NativeView  { return nil }
func (m *initBridgeMockBackend) LoadURL(string) error          { return nil }
func (m *initBridgeMockBackend) LoadHTML(string, string) error { return nil }
func (m *initBridgeMockBackend) Reload(bool) error             { return nil }
func (m *initBridgeMockBackend) StopLoading() error            { return nil }
func (m *initBridgeMockBackend) GoBack() error                 { return nil }
func (m *initBridgeMockBackend) GoForward() error              { return nil }
func (m *initBridgeMockBackend) CanGoBack() bool               { return false }
func (m *initBridgeMockBackend) CanGoForward() bool            { return false }
func (m *initBridgeMockBackend) URL() string                   { return "app://localhost/" }
func (m *initBridgeMockBackend) Title() string                 { return "" }
func (m *initBridgeMockBackend) IsLoading() bool               { return false }
func (m *initBridgeMockBackend) EvalResult(context.Context, string) (string, error) {
	return "null", nil
}
func (m *initBridgeMockBackend) SetUserScripts([]protocol.UserScript) error { return nil }
func (m *initBridgeMockBackend) SetBackgroundColor(string) error            { return nil }
func (m *initBridgeMockBackend) SetZoom(float64) error                      { return nil }
func (m *initBridgeMockBackend) Zoom() float64                              { return 1 }
func (m *initBridgeMockBackend) SetMuted(bool) error                        { return nil }
func (m *initBridgeMockBackend) IsMuted() bool                              { return false }
func (m *initBridgeMockBackend) OpenDevTools() error                        { return nil }
func (m *initBridgeMockBackend) CloseDevTools() error                       { return nil }
func (m *initBridgeMockBackend) IsDevToolsOpen() bool                       { return false }
func (m *initBridgeMockBackend) CapturePNG(context.Context) ([]byte, error) { return nil, nil }
func (m *initBridgeMockBackend) ClearBrowsingData(context.Context) error    { return nil }
func (m *initBridgeMockBackend) Focus()                                     {}
func (m *initBridgeMockBackend) Blur()                                      {}
func (m *initBridgeMockBackend) Eval(js string) error {
	m.mu.Lock()
	m.evals = append(m.evals, js)
	ch := m.evalCh
	m.mu.Unlock()
	if ch != nil {
		select {
		case ch <- js:
		default:
		}
	}
	return nil
}
func (m *initBridgeMockBackend) Close() error {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	return nil
}
func (m *initBridgeMockBackend) IsClosed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closed
}

func TestInitBridgeRunsBeforeCreateAndEliminatesStartupRPCRace(t *testing.T) {
	t.Parallel()

	var order []string
	var orderMu sync.Mutex
	record := func(step string) {
		orderMu.Lock()
		order = append(order, step)
		orderMu.Unlock()
	}

	be := &initBridgeMockBackend{evalCh: make(chan string, 4)}
	var bridgeRef *bridge.Bridge

	wv, err := newWebView(Options{
		Options: protocol.Options{
			URL:            "app://localhost/index.html",
			TrustedOrigins: []string{"app://localhost"},
		},
		InitBridge: func(br *bridge.Bridge) {
			bridgeRef = br
			record("init_bridge")
			bridge.BindFunc(br, "handshake", func(_ context.Context, req struct {
				From string `json:"from"`
			}) (map[string]string, error) {
				record("rpc_handled")
				return map[string]string{"reply": "hi-" + req.From}, nil
			})
		},
	}, func(_ protocol.Options, cb protocol.Callbacks) (engine.Backend, error) {
		record("engine_create")
		// Simulate an ultra-fast embed.FS page firing a JS -> Go RPC BEFORE
		// engine.New even returns to newWebView!
		if bridgeRef == nil {
			t.Fatal("InitBridge did not run before engine create")
		}
		cb.OnMessage(protocol.MessageEvent{
			Origin: "app://localhost",
			Body:   bridgeRef.Secret() + `:{"t":"call","id":1,"m":"handshake","p":{"from":"startup"}}`,
		})
		// Give the OnMessage goroutine a brief chance to hit readyCh before we return.
		time.Sleep(15 * time.Millisecond)
		return be, nil
	})
	if err != nil {
		t.Fatalf("newWebView: %v", err)
	}
	defer wv.Close()

	// The RPC reply must be delivered via be.Eval (NOT dropped with ErrClosed!).
	select {
	case js := <-be.evalCh:
		if !strings.Contains(js, "hi-startup") {
			t.Fatalf("unexpected RPC reply JS: %s", js)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for startup RPC reply via Eval")
	}

	orderMu.Lock()
	gotOrder := append([]string(nil), order...)
	orderMu.Unlock()
	if len(gotOrder) != 3 || gotOrder[0] != "init_bridge" || gotOrder[1] != "engine_create" || gotOrder[2] != "rpc_handled" {
		t.Fatalf("unexpected execution order: %v, want [init_bridge engine_create rpc_handled]", gotOrder)
	}
}
