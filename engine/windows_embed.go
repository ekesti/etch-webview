//go:build windows && (amd64 || arm64)

package engine

import (
	etchwin "ekesti.dev/etch/native/windows"
	"ekesti.dev/etch/sys/input"
)

// Compile-time check that windowsEmbedDelegate implements all 11 methods of
// ekesti.dev/etch/native/windows.EmbeddedViewDelegate.
var _ etchwin.EmbeddedViewDelegate = (*windowsEmbedDelegate)(nil)

// Win32 mouse and keyboard constants matching COREWEBVIEW2_MOUSE_EVENT_KIND.
const (
	wmNull          = 0x0000
	wmMouseMove     = 0x0200
	wmLButtonDown   = 0x0201
	wmLButtonUp     = 0x0202
	wmLButtonDblClk = 0x0203
	wmRButtonDown   = 0x0204
	wmRButtonUp     = 0x0205
	wmRButtonDblClk = 0x0206
	wmMButtonDown   = 0x0207
	wmMButtonUp     = 0x0208
	wmMButtonDblClk = 0x0209
	wmMouseWheel    = 0x020A
	wmXButtonDown   = 0x020B
	wmXButtonUp     = 0x020C
	wmXButtonDblClk = 0x020D
	wmMouseHWheel   = 0x020E
	wmMouseLeave    = 0x02A3

	mkControl = 0x0008

	vkShift    = 0x10
	vkControl  = 0x11
	vkMenu     = 0x12
	vkLWin     = 0x5B
	vkRWin     = 0x5C
	vkLShift   = 0xA0
	vkRShift   = 0xA1
	vkLControl = 0xA2
	vkRControl = 0xA3
	vkLMenu    = 0xA4
	vkRMenu    = 0xA5

	mapvkVKToChar = 2
)

// windowsEmbedDelegate bridges Etch's DirectComposition EmbeddedViewDelegate
// callbacks to a WebView2 ICoreWebView2CompositionController. All methods run
// on the Windows UI main thread.
type windowsEmbedDelegate struct {
	b *windowsBackend
}

func (d *windowsEmbedDelegate) SetBounds(left, top, right, bottom int32, dpi int, visible bool) {
	b := d.b
	if b == nil || b.closed.Load() {
		return
	}
	if dpi <= 0 {
		dpi = 96
	}
	nextBounds := winRect{Left: left, Top: top, Right: right, Bottom: bottom}
	first := !b.hasBounds
	boundsChanged := first || nextBounds != b.bounds
	dpiChanged := first || dpi != b.dpi
	visChanged := first || visible != b.visible
	if !boundsChanged && !dpiChanged && !visChanged {
		return
	}
	b.bounds = nextBounds
	b.dpi = dpi
	b.visible = visible
	b.hasBounds = true
	b.applyBoundsLockedMain(boundsChanged || dpiChanged, dpiChanged, visChanged)
}

func (d *windowsEmbedDelegate) OnVisualChanged(device, visual uintptr) {
	b := d.b
	if b == nil || b.closed.Load() {
		return
	}
	b.dcompDevice = device
	b.visual = visual
	if b.comp != 0 {
		wv2CompPutRootVisualTarget(b.comp, visual)
	}
}

func (d *windowsEmbedDelegate) OnMouse(msg uint32, keys uint16, data uint32, localX, localY int32) bool {
	b := d.b
	if b == nil || b.closed.Load() || b.comp == 0 {
		return false
	}
	if !isWV2MouseMessage(msg) {
		return false
	}
	if (msg == wmMouseWheel || msg == wmMouseHWheel) && b.opts.ScrollToContainer && !isPinchWheel(msg, keys, data) {
		// Forward wheel scroll to enclosing Etch scroll container while keeping
		// touchpad pinch-to-zoom routed to the page.
		return false
	}
	if msg == wmMouseLeave {
		wv2CompSendMouseInput(b.comp, wmMouseLeave, 0, 0, winPoint{})
		return true
	}
	pt := b.scaleMousePointMain(localX, localY)
	wv2CompSendMouseInput(b.comp, msg, uint32(keys), data, pt)
	return true
}

// scaleMousePointMain translates local physical pixel coordinates supplied by
// Etch into the coordinate space expected by ICoreWebView2CompositionController.
// With COREWEBVIEW2_BOUNDS_MODE_USE_RAW_PIXELS, WebView2 consumes raw physical
// pixels directly so coordinates stay 1:1 across monitor DPI changes.
func (b *windowsBackend) scaleMousePointMain(localX, localY int32) winPoint {
	return winPoint{X: localX, Y: localY}
}

func wv2ScaleForDPI(dpi int) float64 {
	if dpi <= 0 {
		return 1.0
	}
	return float64(dpi) / 96.0
}

func (d *windowsEmbedDelegate) Cursor() (uintptr, bool) {
	b := d.b
	if b == nil || b.closed.Load() {
		return 0, false
	}
	c := b.cursor.Load()
	return c, c != 0
}

func (d *windowsEmbedDelegate) Focus() {
	b := d.b
	if b == nil || b.closed.Load() {
		return
	}
	b.wantFocus = true
	if b.controller != 0 {
		wv2CtlMoveFocus(b.controller, moveFocusProgrammatic)
	}
}

func (d *windowsEmbedDelegate) TabInto(back bool) {
	b := d.b
	if b == nil || b.closed.Load() || b.controller == 0 {
		return
	}
	reason := int32(moveFocusNext)
	if back {
		reason = moveFocusPrevious
	}
	wv2CtlMoveFocus(b.controller, reason)
}

func (d *windowsEmbedDelegate) IsFocused() bool {
	b := d.b
	if b == nil || b.closed.Load() {
		return false
	}
	return b.focused.Load()
}

func (d *windowsEmbedDelegate) DragEnter(dataObj uintptr, keys uint32, localX, localY int32, effect *uint32) bool {
	b := d.b
	if b == nil || b.closed.Load() || b.comp3 == 0 || effect == nil {
		return false
	}
	hr := wv2Comp3DragEnter(b.comp3, dataObj, keys, winPoint{X: localX, Y: localY}, effect)
	return !hrFailed(hr)
}

func (d *windowsEmbedDelegate) DragOver(keys uint32, localX, localY int32, effect *uint32) bool {
	b := d.b
	if b == nil || b.closed.Load() || b.comp3 == 0 || effect == nil {
		return false
	}
	hr := wv2Comp3DragOver(b.comp3, keys, winPoint{X: localX, Y: localY}, effect)
	return !hrFailed(hr)
}

func (d *windowsEmbedDelegate) DragLeave() {
	b := d.b
	if b == nil || b.closed.Load() || b.comp3 == 0 {
		return
	}
	wv2Comp3DragLeave(b.comp3)
}

func (d *windowsEmbedDelegate) Drop(dataObj uintptr, keys uint32, localX, localY int32, effect *uint32) bool {
	b := d.b
	if b == nil || b.closed.Load() || b.comp3 == 0 || effect == nil {
		return false
	}
	hr := wv2Comp3Drop(b.comp3, dataObj, keys, winPoint{X: localX, Y: localY}, effect)
	return !hrFailed(hr)
}

func isWV2MouseMessage(msg uint32) bool {
	switch msg {
	case wmMouseMove,
		wmLButtonDown, wmLButtonUp, wmLButtonDblClk,
		wmRButtonDown, wmRButtonUp, wmRButtonDblClk,
		wmMButtonDown, wmMButtonUp, wmMButtonDblClk,
		wmXButtonDown, wmXButtonUp, wmXButtonDblClk,
		wmMouseWheel, wmMouseHWheel, wmMouseLeave:
		return true
	}
	return false
}

// isPinchWheel detects Windows Precision Touchpad pinch-zoom gestures, which
// arrive as fractional-notch WM_MOUSEWHEEL events with MK_CONTROL set.
func isPinchWheel(msg uint32, keys uint16, data uint32) bool {
	return msg == wmMouseWheel && keys&mkControl != 0 && int16(data)%120 != 0
}

// handleAcceleratorKey forwards unhandled application/window shortcuts from
// WebView2's AcceleratorKeyPressed callback to Etch's EmbeddedViewHost.
func (b *windowsBackend) handleAcceleratorKey(_, args uintptr) {
	if b.closed.Load() || args == 0 {
		return
	}
	var kind int32
	if hrFailed(wv2AccelGetKeyEventKind(args, &kind)) {
		return
	}
	if kind != keyEventKindKeyDown && kind != keyEventKindSystemKeyDown {
		return
	}
	var vk uint32
	if hrFailed(wv2AccelGetVirtualKey(args, &vk)) {
		return
	}
	if isModifierVK(uintptr(vk)) || vk == 0x09 { // Tab handled via MoveFocusRequested
		return
	}
	key := winVKToKey(uintptr(vk))
	if key == input.KeyUnknown {
		return
	}
	mods := currentWinModifiers()
	if !shouldForwardAccelerator(key, mods) {
		return
	}
	var status wv2PhysicalKeyStatus
	wv2AccelGetPhysicalKeyStatus(args, &status)
	code := winScanToKeyCode(status.ScanCode, status.IsExtendedKey != 0)
	repeat := status.WasKeyDown != 0

	if host := b.host; host != nil {
		host.UnhandledKey(key, key, code, mods, repeat)
	}
}

func shouldForwardAccelerator(key input.Key, mods input.Modifiers) bool {
	if mods&(input.ModCtrl|input.ModAlt|input.ModSuper) == 0 {
		// Allow Escape and Function keys (F1-F12) as shortcuts; leave regular
		// typing, arrows, Enter, Backspace, Delete to the page.
		return key == input.KeyEscape || (key >= input.KeyF1 && key <= input.KeyF12)
	}
	// Keep standard browser text-editing shortcuts inside the page.
	if mods == input.ModCtrl {
		switch key {
		case input.KeyA, input.KeyC, input.KeyV, input.KeyX, input.KeyY, input.KeyZ:
			return false
		}
	}
	if mods == (input.ModCtrl | input.ModShift) {
		switch key {
		case input.KeyV, input.KeyZ:
			return false
		}
	}
	return true
}

func isModifierVK(vk uintptr) bool {
	switch vk {
	case vkShift, vkControl, vkMenu, vkLWin, vkRWin,
		vkLShift, vkRShift, vkLControl, vkRControl, vkLMenu, vkRMenu:
		return true
	}
	return false
}

func winKeyDown(vk uintptr) bool {
	return winGetKeyState(int32(vk)) < 0
}

func currentWinModifiers() input.Modifiers {
	var m input.Modifiers
	if winKeyDown(vkShift) {
		m |= input.ModShift
	}
	ctrl := winKeyDown(vkControl)
	alt := winKeyDown(vkMenu)
	// Suppress Ctrl+Alt on AltGr (right Alt + left Ctrl synthesized by Windows).
	if !(winKeyDown(vkRMenu) && winKeyDown(vkLControl) && !winKeyDown(vkRControl) && !winKeyDown(vkLMenu)) {
		if ctrl {
			m |= input.ModCtrl
		}
		if alt {
			m |= input.ModAlt
		}
	}
	if winKeyDown(vkLWin) || winKeyDown(vkRWin) {
		m |= input.ModSuper
	}
	return m
}

func winVKToKey(vk uintptr) input.Key {
	switch {
	case vk >= 'A' && vk <= 'Z':
		return input.KeyA + input.Key(vk-'A')
	case vk >= '0' && vk <= '9':
		return input.Key0 + input.Key(vk-'0')
	case vk >= 0x60 && vk <= 0x69:
		return input.Key0 + input.Key(vk-0x60)
	case vk >= 0x70 && vk <= 0x7B:
		return input.KeyF1 + input.Key(vk-0x70)
	}
	switch vk {
	case 0x0D:
		return input.KeyEnter
	case 0x1B:
		return input.KeyEscape
	case 0x08:
		return input.KeyBackspace
	case 0x09:
		return input.KeyTab
	case 0x20:
		return input.KeySpace
	case 0x2E:
		return input.KeyDelete
	case 0x2D:
		return input.KeyInsert
	case 0x24:
		return input.KeyHome
	case 0x23:
		return input.KeyEnd
	case 0x21:
		return input.KeyPageUp
	case 0x22:
		return input.KeyPageDown
	case 0x25:
		return input.KeyLeft
	case 0x26:
		return input.KeyUp
	case 0x27:
		return input.KeyRight
	case 0x28:
		return input.KeyDown
	case 0x6D:
		return input.KeyMinus
	case 0x6E:
		return input.KeyPeriod
	case 0x6F:
		return input.KeySlash
	case 0x5D:
		return input.KeyContextMenu
	case 0xA6:
		return input.KeyBack
	case 0xA7:
		return input.KeyForward
	case 0xBA, 0xBB, 0xBC, 0xBD, 0xBE, 0xBF, 0xC0, 0xDB, 0xDC, 0xDD, 0xDE, 0xDF, 0xE2:
		if ch := winMapVirtualKeyW(uint32(vk), mapvkVKToChar); ch != 0 && ch&0x80000000 == 0 {
			if k := input.KeyForRune(rune(ch & 0xFFFF)); k != input.KeyUnknown {
				return k
			}
		}
	}
	return input.KeyUnknown
}

func winScanToKeyCode(scan uint32, extended bool) input.KeyCode {
	if extended {
		switch scan {
		case 0x1C:
			return input.CodeNumpadEnter
		case 0x1D:
			return input.CodeControlRight
		case 0x35:
			return input.CodeNumpadDivide
		case 0x38:
			return input.CodeAltRight
		case 0x47:
			return input.CodeHome
		case 0x48:
			return input.CodeArrowUp
		case 0x49:
			return input.CodePageUp
		case 0x4B:
			return input.CodeArrowLeft
		case 0x4D:
			return input.CodeArrowRight
		case 0x4F:
			return input.CodeEnd
		case 0x50:
			return input.CodeArrowDown
		case 0x51:
			return input.CodePageDown
		case 0x52:
			return input.CodeInsert
		case 0x53:
			return input.CodeDelete
		case 0x5B:
			return input.CodeSuperLeft
		case 0x5C:
			return input.CodeSuperRight
		case 0x5D:
			return input.CodeContextMenu
		}
		return input.CodeUnknown
	}
	switch scan {
	case 0x01:
		return input.CodeEscape
	case 0x02:
		return input.CodeDigit1
	case 0x03:
		return input.CodeDigit2
	case 0x04:
		return input.CodeDigit3
	case 0x05:
		return input.CodeDigit4
	case 0x06:
		return input.CodeDigit5
	case 0x07:
		return input.CodeDigit6
	case 0x08:
		return input.CodeDigit7
	case 0x09:
		return input.CodeDigit8
	case 0x0A:
		return input.CodeDigit9
	case 0x0B:
		return input.CodeDigit0
	case 0x0C:
		return input.CodeMinus
	case 0x0D:
		return input.CodeEqual
	case 0x0E:
		return input.CodeBackspace
	case 0x0F:
		return input.CodeTab
	case 0x10:
		return input.CodeKeyQ
	case 0x11:
		return input.CodeKeyW
	case 0x12:
		return input.CodeKeyE
	case 0x13:
		return input.CodeKeyR
	case 0x14:
		return input.CodeKeyT
	case 0x15:
		return input.CodeKeyY
	case 0x16:
		return input.CodeKeyU
	case 0x17:
		return input.CodeKeyI
	case 0x18:
		return input.CodeKeyO
	case 0x19:
		return input.CodeKeyP
	case 0x1A:
		return input.CodeBracketLeft
	case 0x1B:
		return input.CodeBracketRight
	case 0x1C:
		return input.CodeEnter
	case 0x1D:
		return input.CodeControlLeft
	case 0x1E:
		return input.CodeKeyA
	case 0x1F:
		return input.CodeKeyS
	case 0x20:
		return input.CodeKeyD
	case 0x21:
		return input.CodeKeyF
	case 0x22:
		return input.CodeKeyG
	case 0x23:
		return input.CodeKeyH
	case 0x24:
		return input.CodeKeyJ
	case 0x25:
		return input.CodeKeyK
	case 0x26:
		return input.CodeKeyL
	case 0x27:
		return input.CodeSemicolon
	case 0x28:
		return input.CodeQuote
	case 0x29:
		return input.CodeBackquote
	case 0x2A:
		return input.CodeShiftLeft
	case 0x2B:
		return input.CodeBackslash
	case 0x2C:
		return input.CodeKeyZ
	case 0x2D:
		return input.CodeKeyX
	case 0x2E:
		return input.CodeKeyC
	case 0x2F:
		return input.CodeKeyV
	case 0x30:
		return input.CodeKeyB
	case 0x31:
		return input.CodeKeyN
	case 0x32:
		return input.CodeKeyM
	case 0x33:
		return input.CodeComma
	case 0x34:
		return input.CodePeriod
	case 0x35:
		return input.CodeSlash
	case 0x36:
		return input.CodeShiftRight
	case 0x38:
		return input.CodeAltLeft
	case 0x39:
		return input.CodeSpace
	case 0x3B:
		return input.CodeF1
	case 0x3C:
		return input.CodeF2
	case 0x3D:
		return input.CodeF3
	case 0x3E:
		return input.CodeF4
	case 0x3F:
		return input.CodeF5
	case 0x40:
		return input.CodeF6
	case 0x41:
		return input.CodeF7
	case 0x42:
		return input.CodeF8
	case 0x43:
		return input.CodeF9
	case 0x44:
		return input.CodeF10
	case 0x57:
		return input.CodeF11
	case 0x58:
		return input.CodeF12
	}
	return input.CodeUnknown
}
