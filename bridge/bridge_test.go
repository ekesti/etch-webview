package bridge_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"ekesti.dev/etch-webview/bridge"
	"ekesti.dev/etch-webview/protocol"
)

func TestBridgeRPCAndOriginGuard(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var sent []string
	b, err := bridge.New(bridge.Config{
		TrustedOrigins: []string{"app://localhost"},
		SendJS: func(js string) error {
			mu.Lock()
			sent = append(sent, js)
			mu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer b.Close()

	script := b.InitScript()
	if !strings.Contains(script, b.Secret()) {
		t.Fatal("InitScript does not include bridge secret")
	}
	if !strings.Contains(script, "window.__etchWebView") {
		t.Fatal("InitScript missing window.__etchWebView install")
	}

	type echoReq struct {
		Text string `json:"text"`
	}
	type echoResp struct {
		Reply string `json:"reply"`
	}
	bridge.BindFunc(b, "echo", func(_ context.Context, req echoReq) (echoResp, error) {
		return echoResp{Reply: "hi:" + req.Text}, nil
	})

	// Constant-time secret prefix helper.
	if !b.HasSecretPrefix(b.Secret() + `:{"t":"event"}`) {
		t.Fatal("HasSecretPrefix returned false for matching secret")
	}
	if b.HasSecretPrefix(`deadbeef:{"t":"event"}`) {
		t.Fatal("HasSecretPrefix returned true for mismatched secret")
	}

	// Untrusted origin rejected.
	err = b.HandleRawMessage(context.Background(), protocol.MessageEvent{
		Origin: "https://evil.example",
		Body:   b.Secret() + `:{"t":"call","id":1,"m":"echo","p":{"text":"x"}}`,
	})
	if !errors.Is(err, protocol.ErrUntrustedOrigin) {
		t.Fatalf("untrusted origin err = %v, want ErrUntrustedOrigin", err)
	}

	// Wrong secret rejected.
	err = b.HandleRawMessage(context.Background(), protocol.MessageEvent{
		Origin: "app://localhost",
		Body:   `deadbeef:{"t":"call","id":1,"m":"echo","p":{"text":"x"}}`,
	})
	if !errors.Is(err, protocol.ErrUntrustedOrigin) {
		t.Fatalf("wrong secret err = %v, want ErrUntrustedOrigin", err)
	}

	// Valid typed call dispatches and emits reply JS.
	err = b.HandleRawMessage(context.Background(), protocol.MessageEvent{
		Origin: "app://LOCALHOST/",
		Body:   b.Secret() + `:{"t":"call","id":7,"m":"echo","p":{"text":"etch"}}`,
	})
	if err != nil {
		t.Fatalf("valid call failed: %v", err)
	}
	if len(sent) != 1 || !strings.Contains(sent[0], `"id":7`) || !strings.Contains(sent[0], `"hi:etch"`) {
		t.Fatalf("unexpected reply JS: %v", sent)
	}

	// Unknown method returns error reply cleanly.
	err = b.HandleRawMessage(context.Background(), protocol.MessageEvent{
		Origin: "app://localhost",
		Body:   b.Secret() + `:{"t":"call","id":8,"m":"missing","p":null}`,
	})
	if err != nil {
		t.Fatalf("unknown method call err = %v", err)
	}
	if len(sent) != 2 || !strings.Contains(sent[1], `"ok":false`) || !strings.Contains(sent[1], `unknown method`) {
		t.Fatalf("unexpected unknown-method reply JS: %v", sent[1])
	}

	// Panicking handler recovers and replies with error instead of crashing.
	b.Bind("panic", func(_ context.Context, _ json.RawMessage) (any, error) {
		panic("kaboom")
	})
	if err := b.HandleRawMessage(context.Background(), protocol.MessageEvent{
		Origin: "app://localhost",
		Body:   b.Secret() + `:{"t":"call","id":9,"m":"panic"}`,
	}); err != nil {
		t.Fatalf("panic handler err = %v", err)
	}
	if len(sent) != 3 || !strings.Contains(sent[2], `kaboom`) {
		t.Fatalf("unexpected panic reply JS: %v", sent[2])
	}

	// Go -> JS Emit.
	if err := b.Emit("theme", map[string]bool{"dark": true}); err != nil {
		t.Fatalf("Emit: %v", err)
	}
	if len(sent) != 4 || !strings.Contains(sent[3], `"n":"theme"`) {
		t.Fatalf("unexpected event JS: %v", sent[3])
	}
}

func TestBridgeEventsInvokeCancellationAndClose(t *testing.T) {
	t.Parallel()

	var b *bridge.Bridge
	var err error
	var mu sync.Mutex
	var calls []string

	b, err = bridge.New(bridge.Config{
		TrustedOrigins: []string{"app://*"},
		SendJS: func(js string) error {
			mu.Lock()
			calls = append(calls, js)
			mu.Unlock()
			// Simulate JS responding to Go -> JS Call asynchronously.
			start := strings.Index(js, `receive(`)
			end := strings.LastIndex(js, `);`)
			if start >= 0 && end > start {
				var env struct {
					Type   string          `json:"t"`
					ID     uint64          `json:"id"`
					Method string          `json:"m"`
					Params json.RawMessage `json:"p"`
				}
				if json.Unmarshal([]byte(js[start+len(`receive(`):end]), &env) == nil && env.Type == "call" {
					switch env.Method {
					case "double":
						go func(id uint64, p json.RawMessage) {
							var n int
							_ = json.Unmarshal(p, &n)
							reply, _ := json.Marshal(map[string]any{
								"t":  "reply",
								"id": id,
								"ok": true,
								"r":  n * 2,
							})
							_ = b.HandleRawMessage(context.Background(), protocol.MessageEvent{
								Origin: "app://viewer",
								Body:   b.Secret() + ":" + string(reply),
							})
						}(env.ID, env.Params)
					case "fail":
						go func(id uint64) {
							reply, _ := json.Marshal(map[string]any{
								"t":  "reply",
								"id": id,
								"ok": false,
								"e":  "js rejected",
							})
							_ = b.HandleRawMessage(context.Background(), protocol.MessageEvent{
								Origin: "app://viewer",
								Body:   b.Secret() + ":" + string(reply),
							})
						}(env.ID)
					}
				}
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// JS -> Go event subscription and unsubscribe.
	var gotEvents []string
	off := bridge.OnEvent(b, "log", func(_ context.Context, msg string) {
		gotEvents = append(gotEvents, msg)
	})
	if err := b.HandleRawMessage(context.Background(), protocol.MessageEvent{
		Origin: "app://viewer",
		Body:   b.Secret() + `:{"t":"event","n":"log","p":"first"}`,
	}); err != nil {
		t.Fatalf("event dispatch: %v", err)
	}
	off()
	if err := b.HandleRawMessage(context.Background(), protocol.MessageEvent{
		Origin: "app://viewer",
		Body:   b.Secret() + `:{"t":"event","n":"log","p":"second"}`,
	}); err != nil {
		t.Fatalf("event dispatch after off: %v", err)
	}
	if len(gotEvents) != 1 || gotEvents[0] != "first" {
		t.Fatalf("gotEvents = %v, want [first]", gotEvents)
	}

	// Go -> JS Invoke success.
	val, err := bridge.Invoke[int](context.Background(), b, "double", 21)
	if err != nil || val != 42 {
		t.Fatalf("Invoke(double, 21) = (%d, %v), want (42, nil)", val, err)
	}

	// Go -> JS Invoke JS error propagation.
	if _, err := bridge.Invoke[int](context.Background(), b, "fail", nil); err == nil || !strings.Contains(err.Error(), "js rejected") {
		t.Fatalf("Invoke(fail) err = %v, want 'js rejected'", err)
	}

	// Go -> JS Invoke context cancellation (never replies).
	cancelCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := bridge.Invoke[int](cancelCtx, b, "hang", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Invoke(hang) err = %v, want DeadlineExceeded", err)
	}

	// Concurrent pending calls unblocked immediately on Close() with zero leaks.
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, errs[idx] = b.Call(context.Background(), "hang", idx)
		}(i)
	}
	time.Sleep(15 * time.Millisecond)
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	wg.Wait()
	for i, e := range errs {
		if !errors.Is(e, protocol.ErrClosed) {
			t.Fatalf("waiter %d err = %v, want ErrClosed", i, e)
		}
	}
	if !b.IsClosed() {
		t.Fatal("IsClosed() = false after Close")
	}
	if err := b.Emit("after-close", nil); !errors.Is(err, protocol.ErrClosed) {
		t.Fatalf("Emit after Close err = %v, want ErrClosed", err)
	}
}
