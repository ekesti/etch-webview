//go:build linux && !android && (amd64 || arm64)

package engine

import (
	"fmt"

	"ekesti.dev/etch"
	"ekesti.dev/etch/native/linux"

	"ekesti.dev/etch-webview/protocol"
)

// Compile-time anchors ensuring the Linux Wayland and Vulkan DMA-BUF bridges
// stay reachable from the WPE WebKit backend.
var (
	_ = linux.WaylandHandles
	_ = linux.SupportsDMABuf
)

func probePlatform() protocol.RuntimeInfo {
	return protocol.RuntimeInfo{
		Engine:      "WPEWebKit",
		Available:   false,
		InlineMode:  "external-texture",
		InstallHint: "Install WPE WebKit (libWPEWebKit-2.0) for inline Wayland DMA-BUF rendering",
	}
}

func newPlatform(_ *etch.Window, _ protocol.Options, _ protocol.Callbacks) (Backend, error) {
	return nil, fmt.Errorf("%w: linux WPE WebKit backend not yet implemented", protocol.ErrRuntimeUnavailable)
}
