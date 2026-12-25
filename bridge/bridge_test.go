package bridge_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"ekesti.dev/etch-webview/bridge"
	"ekesti.dev/etch-webview/protocol"
)

func TestBridgeRPCAndOriginGuard(t *testing.T) {
	t.Parallel()

	var sent []string
	b, err := bridge.New(bridge.Config{
		TrustedOrigins: []string{"app://localhost"},
		SendJS: func(js string) error {
			sent = append(sent, js)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer b.Close()

	if !strings.Contains(b.InitScript(), b.Secret()) {
		t.Fatal("InitScript does not include bridge secret")
	}

	b.Bind("echo", func(_ context.Context, params json.RawMessage) (any, error) {
		var s string
		if err := json.Unmarshal(params, &s); err != nil {
			return nil, err
		}
		return "hi:" + s, nil
	})

	// Untrusted origin rejected.
	err = b.HandleRawMessage(context.Background(), protocol.MessageEvent{
		Origin: "https://evil.example",
		Body:   b.Secret() + `:{"t":"call","id":1,"m":"echo","p":"x"}`,
	})
	if !errors.Is(err, protocol.ErrUntrustedOrigin) {
		t.Fatalf("untrusted origin err = %v, want ErrUntrustedOrigin", err)
	}

	// Wrong secret rejected.
	err = b.HandleRawMessage(context.Background(), protocol.MessageEvent{
		Origin: "app://localhost",
		Body:   `deadbeef:{"t":"call","id":1,"m":"echo","p":"x"}`,
	})
	if !errors.Is(err, protocol.ErrUntrustedOrigin) {
		t.Fatalf("wrong secret err = %v, want ErrUntrustedOrigin", err)
	}

	// Valid call dispatches and emits reply JS.
	err = b.HandleRawMessage(context.Background(), protocol.MessageEvent{
		Origin: "app://localhost",
		Body:   b.Secret() + `:{"t":"call","id":7,"m":"echo","p":"etch"}`,
	})
	if err != nil {
		t.Fatalf("valid call failed: %v", err)
	}
	if len(sent) != 1 || !strings.Contains(sent[0], `"id":7`) || !strings.Contains(sent[0], `"hi:etch"`) {
		t.Fatalf("unexpected reply JS: %v", sent)
	}

	if err := b.Emit("theme", map[string]bool{"dark": true}); err != nil {
		t.Fatalf("Emit: %v", err)
	}
	if len(sent) != 2 || !strings.Contains(sent[1], `"n":"theme"`) {
		t.Fatalf("unexpected event JS: %v", sent)
	}
}
