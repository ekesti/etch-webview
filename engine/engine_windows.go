//go:build windows && (amd64 || arm64)

package engine

import (
	"fmt"

	"ekesti.dev/etch"
	"ekesti.dev/etch/native/windows"

	"ekesti.dev/etch-webview/protocol"
)

// Compile-time anchors ensuring the Windows DirectComposition visual and input
// delegate bridges stay reachable from the WebView2 backend.
var (
	_ = windows.EmbeddedViewHandles
	_ = windows.SetEmbeddedViewDelegate
)

func probePlatform() protocol.RuntimeInfo {
	return protocol.RuntimeInfo{
		Engine:      "WebView2",
		Available:   false,
		InlineMode:  "native-view",
		InstallHint: "Install the Microsoft Edge WebView2 Runtime (https://go.microsoft.com/fwlink/p/?LinkId=2124703)",
	}
}

func newPlatform(win *etch.Window, _ protocol.Options, _ protocol.Callbacks) (Backend, error) {
	if !win.SupportsEmbeddedViews() {
		return nil, protocol.ErrUnsupported
	}
	return nil, fmt.Errorf("%w: windows WebView2 backend not yet implemented", protocol.ErrUnsupported)
}
