package engine_test

import (
	"errors"
	"testing"

	"ekesti.dev/etch-webview/engine"
	"ekesti.dev/etch-webview/protocol"
)

func TestProbeAndNilWindow(t *testing.T) {
	t.Parallel()

	info := engine.Probe()
	if info.Engine == "" {
		t.Fatal("Probe().Engine must not be empty")
	}
	if _, err := engine.New(nil, protocol.Options{}, protocol.Callbacks{}); !errors.Is(err, protocol.ErrClosed) {
		t.Fatalf("New(nil) err = %v, want ErrClosed", err)
	}
}
