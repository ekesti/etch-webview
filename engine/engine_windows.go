//go:build windows && (amd64 || arm64)

package engine

import (
	"ekesti.dev/etch"

	"ekesti.dev/etch-webview/protocol"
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

func newPlatform(win *etch.Window, opts protocol.Options, cb protocol.Callbacks) (Backend, error) {
	return newWindowsBackend(win, opts, cb)
}
