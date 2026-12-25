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
	lib, err := loadWPE()
	if err != nil {
		return protocol.RuntimeInfo{
			Engine:      "WPEWebKit",
			Available:   false,
			InlineMode:  "external-texture",
			InstallHint: "Install WPE WebKit 2.50+ (libWPEWebKit-2.0.so.1) or set ETCH_WPE_LIB_DIR to a user prefix containing libWPEWebKit-2.0.so.1",
		}
	}
	mode := "external-texture"
	if !linux.SupportsDMABuf() {
		mode = "external-texture (cpu-fallback)"
	}
	return protocol.RuntimeInfo{
		Engine:     "WPEWebKit",
		Version:    lib.version,
		Available:  true,
		InlineMode: mode,
	}
}

func newPlatform(_ *etch.Window, _ protocol.Options, _ protocol.Callbacks) (Backend, error) {
	return nil, fmt.Errorf("%w: linux WPE WebKit backend construction in progress", protocol.ErrRuntimeUnavailable)
}
