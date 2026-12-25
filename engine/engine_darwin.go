//go:build darwin && !ios

package engine

import (
	"fmt"

	"ekesti.dev/etch"
	"ekesti.dev/etch/native/macos"

	"ekesti.dev/etch-webview/protocol"
)

// Compile-time anchor ensuring the macOS native-view handle bridge stays
// reachable from the darwin WKWebView backend.
var _ = macos.EmbeddedViewHandles

func probePlatform() protocol.RuntimeInfo {
	return protocol.RuntimeInfo{
		Engine:     "WKWebView",
		Available:  true,
		InlineMode: "native-view",
	}
}

func newPlatform(win *etch.Window, _ protocol.Options, _ protocol.Callbacks) (Backend, error) {
	if !win.SupportsEmbeddedViews() {
		return nil, protocol.ErrUnsupported
	}
	return nil, fmt.Errorf("%w: darwin WKWebView backend not yet implemented", protocol.ErrUnsupported)
}
