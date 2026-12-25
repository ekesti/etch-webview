//go:build windows && arm64

package engine

import (
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// On Windows ARM64, structs of up to 16 bytes (RECT = four int32s) are packed
// in two 64-bit integer registers.
func putControllerBounds(controller uintptr, r winRect) {
	comCall(
		controller,
		ctlPutBounds,
		uintptr(uint32(r.Left))|uintptr(uint32(r.Top))<<32,
		uintptr(uint32(r.Right))|uintptr(uint32(r.Bottom))<<32,
	)
}

var arm64FloatMethods sync.Map // vtable method addr -> func(uintptr, float64) uintptr

// On Windows ARM64, floating-point parameters must be passed in SIMD/FP
// registers (D0), which purego handles cleanly without CGo.
func putControllerZoom(controller uintptr, factor float64) {
	if controller == 0 {
		return
	}
	vtbl := *(*uintptr)(nativePtr(controller))
	fn := *(*uintptr)(unsafe.Add(nativePtr(vtbl), ctlPutZoomFactor*int(unsafe.Sizeof(uintptr(0)))))
	m, ok := arm64FloatMethods.Load(fn)
	if !ok {
		var call func(uintptr, float64) uintptr
		purego.RegisterFunc(&call, fn)
		m, _ = arm64FloatMethods.LoadOrStore(fn, call)
	}
	m.(func(uintptr, float64) uintptr)(controller, factor)
}
