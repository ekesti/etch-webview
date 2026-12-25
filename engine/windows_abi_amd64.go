//go:build windows && amd64

package engine

import (
	"math"
	"unsafe"
)

// On Windows x64, structs larger than 8 bytes (RECT = 16 bytes) are passed by
// pointer.
func putControllerBounds(controller uintptr, r winRect) {
	comCall(controller, ctlPutBounds, uintptr(unsafe.Pointer(&r)))
}

// On Windows x64, Go's syscall.SyscallN mirrors the first four integer slots
// into XMM0..XMM3 so float64 arguments can be passed via math.Float64bits.
func putControllerZoom(controller uintptr, factor float64) {
	comCall(controller, ctlPutZoomFactor, uintptr(math.Float64bits(factor)))
}
