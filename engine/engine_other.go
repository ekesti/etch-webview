//go:build !darwin && !windows && !linux

package engine

import (
	"ekesti.dev/etch"

	"ekesti.dev/etch-webview/protocol"
)

func probePlatform() protocol.RuntimeInfo {
	return protocol.RuntimeInfo{
		Engine:    "unsupported",
		Available: false,
	}
}

func newPlatform(_ *etch.Window, _ protocol.Options, _ protocol.Callbacks) (Backend, error) {
	return nil, protocol.ErrUnsupported
}
