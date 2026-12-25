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
	info := protocol.RuntimeInfo{
		Engine:      "WebView2",
		InlineMode:  "native-view",
		InstallHint: "Install the Microsoft Edge WebView2 Runtime (" + webView2DownloadURL + ")",
	}
	if rt, err := locateWebView2Runtime(); err == nil {
		info.Available = true
		info.Version = rt.Version
	}
	return info
}

func newPlatform(win *etch.Window, _ protocol.Options, _ protocol.Callbacks) (Backend, error) {
	if !win.SupportsEmbeddedViews() {
		return nil, protocol.ErrUnsupported
	}
	return nil, fmt.Errorf("%w: windows WebView2 backend not yet implemented", protocol.ErrUnsupported)
}
