//go:build linux && !android && (amd64 || arm64)

package engine

import (
	"sync"
	"time"
	"unicode/utf8"
	"unsafe"

	"ekesti.dev/etch/sys/input"
)

// Compile-time assertion that linuxWebView implements CompositionBackend.
var _ CompositionBackend = (*linuxWebView)(nil)

// Custom WebKitInputMethodContext subclass ("EtchWPEIMContext") bridging
// Etch's inline IME preedit/commit/cancel callbacks directly into WPE WebKit's
// native DOM composition pipeline (compositionstart/compositionupdate/compositionend).
var (
	wpeIMTypeOnce sync.Once
	wpeIMType     uintptr
	wpeIMSignals  struct {
		preeditStarted  uint32
		preeditChanged  uint32
		preeditFinished uint32
		committed       uint32
	}

	wpeIMContextsMu sync.RWMutex
	wpeIMContexts   = make(map[uintptr]*linuxWebView)
)

//c0:callback conv=c target=wpeIMClassInitCBImpl targets=linux/amd64,linux/arm64
type wpeIMClassInitCB func(klass, classData uintptr) //nolint:unused // consumed by c0 codegen

//c0:callback conv=c target=wpeIMGetPreeditCBImpl targets=linux/amd64,linux/arm64
type wpeIMGetPreeditCB func(ctx uintptr, textOut **byte, underlinesOut *uintptr, cursorOffsetOut *uint32) //nolint:unused // consumed by c0 codegen

//c0:callback conv=c target=wpeIMResetCBImpl targets=linux/amd64,linux/arm64
type wpeIMResetCB func(ctx uintptr) //nolint:unused // consumed by c0 codegen

func wpeIMClassInitCBImpl(klass, _ uintptr) {
	if klass == 0 {
		return
	}
	base := *(*unsafe.Pointer)(unsafe.Pointer(&klass))
	*(*uintptr)(unsafe.Add(base, webkitIMClassOffsetGetPreedit)) = wpeIMGetPreeditCBAddr()
	*(*uintptr)(unsafe.Add(base, webkitIMClassOffsetReset)) = wpeIMResetCBAddr()
}

func wpeIMGetPreeditCBImpl(ctx uintptr, textOut **byte, underlinesOut *uintptr, cursorOffsetOut *uint32) {
	wv, ok := lookupWPEIMContext(ctx)
	var (
		preedit  string
		caret    int
		selStart int
		selEnd   int
	)
	if ok {
		preedit = wv.imPreedit
		caret = wv.imCaret
		selStart = wv.imSelStart
		selEnd = wv.imSelEnd
	}
	if textOut != nil {
		cBytes := cStringBytes(preedit)
		*textOut = gStrdup(&cBytes[0])
	}
	runeLen := utf8.RuneCountInString(preedit)
	if underlinesOut != nil {
		var list uintptr
		if runeLen > 0 && symWebKitInputMethodUnderlineNew != 0 {
			uFull := webkitInputMethodUnderlineNew(0, uint32(runeLen))
			if uFull != 0 {
				list = gListAppend(list, uFull)
			}
			if selEnd > selStart && !(selStart == 0 && selEnd == runeLen) {
				uSel := webkitInputMethodUnderlineNew(uint32(selStart), uint32(selEnd))
				if uSel != 0 {
					if symWebKitInputMethodUnderlineSetColor != 0 {
						col := webkitColor{red: 0.12, green: 0.45, blue: 0.95, alpha: 1.0}
						webkitInputMethodUnderlineSetColor(uSel, &col)
					}
					list = gListAppend(list, uSel)
				}
			}
		}
		*underlinesOut = list
	}
	if cursorOffsetOut != nil {
		if caret < 0 {
			caret = 0
		} else if caret > runeLen {
			caret = runeLen
		}
		*cursorOffsetOut = uint32(caret)
	}
}

func wpeIMResetCBImpl(ctx uintptr) {
	if wv, ok := lookupWPEIMContext(ctx); ok {
		wv.imComposing = false
		wv.imPreedit = ""
		wv.imCaret = 0
		wv.imSelStart = 0
		wv.imSelEnd = 0
	}
}

func registerWPEIMContext(imCtx uintptr, wv *linuxWebView) {
	if imCtx == 0 || wv == nil {
		return
	}
	wpeIMContextsMu.Lock()
	wpeIMContexts[imCtx] = wv
	wpeIMContextsMu.Unlock()
}

func unregisterWPEIMContext(imCtx uintptr) {
	if imCtx == 0 {
		return
	}
	wpeIMContextsMu.Lock()
	delete(wpeIMContexts, imCtx)
	wpeIMContextsMu.Unlock()
}

func lookupWPEIMContext(imCtx uintptr) (*linuxWebView, bool) {
	wpeIMContextsMu.RLock()
	wv, ok := wpeIMContexts[imCtx]
	wpeIMContextsMu.RUnlock()
	return wv, ok
}

// ensureWPEIMContextType registers the process-global EtchWPEIMContext GType
// once on the GLib thread.
func ensureWPEIMContextType() uintptr {
	wpeIMTypeOnce.Do(func() {
		if symWebKitInputMethodContextGetType == 0 {
			return
		}
		parentType := webkitInputMethodContextGetType()
		if parentType == 0 {
			return
		}
		var q gTypeQuery
		gTypeQueryFn(parentType, &q)
		if q.classSize == 0 || q.instanceSize == 0 {
			return
		}
		nameB := cStringBytes("EtchWPEIMContext")
		t := gTypeRegisterStaticSimple(parentType, &nameB[0], q.classSize, wpeIMClassInitCBAddr(), q.instanceSize, 0, 0)
		if t == 0 {
			return
		}
		sStart := cStringBytes("preedit-started")
		sChange := cStringBytes("preedit-changed")
		sFinish := cStringBytes("preedit-finished")
		sCommit := cStringBytes("committed")
		wpeIMSignals.preeditStarted = gSignalLookup(&sStart[0], parentType)
		wpeIMSignals.preeditChanged = gSignalLookup(&sChange[0], parentType)
		wpeIMSignals.preeditFinished = gSignalLookup(&sFinish[0], parentType)
		wpeIMSignals.committed = gSignalLookup(&sCommit[0], parentType)
		wpeIMType = t
	})
	return wpeIMType
}

func emitIMSignal0(imCtx uintptr, sigID uint32) {
	if imCtx == 0 || sigID == 0 {
		return
	}
	var vals [1]gValue
	gValueInit(&vals[0], gTypeObject)
	gValueSetObject(&vals[0], imCtx)
	gSignalEmitv(&vals[0], sigID, 0, nil)
	gValueUnset(&vals[0])
}

func emitIMCommitted(imCtx uintptr, sigID uint32, text string) {
	if imCtx == 0 || sigID == 0 {
		return
	}
	cText := cStringBytes(text)
	var vals [2]gValue
	gValueInit(&vals[0], gTypeObject)
	gValueSetObject(&vals[0], imCtx)
	gValueInit(&vals[1], gTypeString)
	gValueSetString(&vals[1], &cText[0])
	gSignalEmitv(&vals[0], sigID, 0, nil)
	gValueUnset(&vals[1])
	gValueUnset(&vals[0])
}

func clampCompositionRanges(text string, caret, selStart, selEnd int) (runeLen, c, s0, s1 int) {
	runeLen = utf8.RuneCountInString(text)
	clamp := func(v int) int {
		if v < 0 {
			return 0
		}
		if v > runeLen {
			return runeLen
		}
		return v
	}
	c = clamp(caret)
	s0 = clamp(selStart)
	s1 = clamp(selEnd)
	if s1 < s0 {
		s0, s1 = s1, s0
	}
	return runeLen, c, s0, s1
}

// OnComposition starts or updates inline IME preedit text in the focused DOM
// editable element via WPE WebKit's WebKitInputMethodContext.
func (wv *linuxWebView) OnComposition(text string, caret, selStart, selEnd int) {
	if wv.closed.Load() {
		return
	}
	if text == "" {
		wv.ClearComposition()
		return
	}
	_, c, s0, s1 := clampCompositionRanges(text, caret, selStart, selEnd)
	wv.rt.postOnGLib(func() {
		if wv.closed.Load() || wv.imCtx == 0 {
			return
		}
		wv.imPreedit = text
		wv.imCaret = c
		wv.imSelStart = s0
		wv.imSelEnd = s1
		if !wv.imComposing {
			wv.imComposing = true
			emitIMSignal0(wv.imCtx, wpeIMSignals.preeditStarted)
		}
		emitIMSignal0(wv.imCtx, wpeIMSignals.preeditChanged)
	})
}

// ClearComposition cancels any active inline IME preedit composition without
// committing text.
func (wv *linuxWebView) ClearComposition() {
	if wv.closed.Load() {
		return
	}
	wv.rt.postOnGLib(func() {
		wv.clearCompositionOnGLib()
	})
}

func (wv *linuxWebView) clearCompositionOnGLib() {
	if wv.closed.Load() || wv.imCtx == 0 || !wv.imComposing {
		return
	}
	wv.imPreedit = ""
	wv.imCaret = 0
	wv.imSelStart = 0
	wv.imSelEnd = 0
	emitIMSignal0(wv.imCtx, wpeIMSignals.preeditChanged)
	wv.imComposing = false
	emitIMSignal0(wv.imCtx, wpeIMSignals.preeditFinished)
}

func wpeEventTimestamp() uint32 {
	return uint32(time.Now().UnixMilli())
}

func mapEtchModifiers(mods input.Modifiers, buttons uint8) uint32 {
	var out uint32
	if mods&input.ModCtrl != 0 {
		out |= wpeModControl
	}
	if mods&input.ModShift != 0 {
		out |= wpeModShift
	}
	if mods&input.ModAlt != 0 {
		out |= wpeModAlt
	}
	if mods&input.ModSuper != 0 {
		out |= wpeModMeta
	}
	if buttons&(1<<input.ButtonPrimary) != 0 {
		out |= wpeModButton1
	}
	if buttons&(1<<input.ButtonMiddle) != 0 {
		out |= wpeModButton2
	}
	if buttons&(1<<input.ButtonSecondary) != 0 {
		out |= wpeModButton3
	}
	return out
}

func mapEtchButton(button int) uint32 {
	switch button {
	case input.ButtonPrimary:
		return wpeButtonLeft
	case input.ButtonMiddle:
		return wpeButtonMid
	case input.ButtonSecondary:
		return wpeButtonRight
	default:
		return uint32(button + 1)
	}
}

// OnPointerMove forwards pointer motion to WPEView in logical DIPs.
func (wv *linuxWebView) OnPointerMove(x, y float64, buttons uint8, mods input.Modifiers) {
	if wv.closed.Load() {
		return
	}
	ts := wpeEventTimestamp()
	wMods := mapEtchModifiers(mods, buttons)
	wv.rt.postOnGLib(func() {
		if wv.closed.Load() || wv.wpeView == 0 {
			return
		}
		if !wv.pointerInside {
			wv.pointerInside = true
			enterEv := wpeEventPointerMoveNew(
				wpeEventPointerEnter, wv.wpeView, wpeInputSourceMouse, ts, wMods,
				x, y, 0, 0,
			)
			if enterEv != 0 {
				wpeViewEvent(wv.wpeView, enterEv)
				wpeEventUnref(enterEv)
			}
		}
		dx := x - wv.lastPtrX
		dy := y - wv.lastPtrY
		wv.lastPtrX, wv.lastPtrY = x, y
		ev := wpeEventPointerMoveNew(
			wpeEventPointerMove, wv.wpeView, wpeInputSourceMouse, ts, wMods,
			x, y, dx, dy,
		)
		if ev != 0 {
			wpeViewEvent(wv.wpeView, ev)
			wpeEventUnref(ev)
		}
	})
}

// OnPointerDown forwards a mouse button press to WPEView.
func (wv *linuxWebView) OnPointerDown(x, y float64, button, clicks int, mods input.Modifiers) {
	if wv.closed.Load() {
		return
	}
	if clicks <= 0 {
		clicks = 1
	}
	ts := wpeEventTimestamp()
	wBtn := mapEtchButton(button)
	wMods := mapEtchModifiers(mods, 0)
	wv.rt.postOnGLib(func() {
		if wv.closed.Load() || wv.wpeView == 0 {
			return
		}
		wv.lastPtrX, wv.lastPtrY = x, y
		ev := wpeEventPointerButtonNew(
			wpeEventPointerDown, wv.wpeView, wpeInputSourceMouse, ts, wMods,
			wBtn, x, y, uint32(clicks),
		)
		if ev != 0 {
			wpeViewEvent(wv.wpeView, ev)
			wpeEventUnref(ev)
		}
	})
}

// OnPointerUp forwards a mouse button release to WPEView.
func (wv *linuxWebView) OnPointerUp(x, y float64, button int, mods input.Modifiers) {
	if wv.closed.Load() {
		return
	}
	ts := wpeEventTimestamp()
	wBtn := mapEtchButton(button)
	wMods := mapEtchModifiers(mods, 0)
	wv.rt.postOnGLib(func() {
		if wv.closed.Load() || wv.wpeView == 0 {
			return
		}
		wv.lastPtrX, wv.lastPtrY = x, y
		ev := wpeEventPointerButtonNew(
			wpeEventPointerUp, wv.wpeView, wpeInputSourceMouse, ts, wMods,
			wBtn, x, y, 0,
		)
		if ev != 0 {
			wpeViewEvent(wv.wpeView, ev)
			wpeEventUnref(ev)
		}
	})
}

// OnPointerLeave notifies WPEView that the pointer left the content box.
func (wv *linuxWebView) OnPointerLeave() {
	if wv.closed.Load() {
		return
	}
	ts := wpeEventTimestamp()
	wv.rt.postOnGLib(func() {
		if wv.closed.Load() || wv.wpeView == 0 || !wv.pointerInside {
			return
		}
		wv.pointerInside = false
		ev := wpeEventPointerMoveNew(
			wpeEventPointerLeave, wv.wpeView, wpeInputSourceMouse, ts, 0,
			wv.lastPtrX, wv.lastPtrY, 0, 0,
		)
		if ev != 0 {
			wpeViewEvent(wv.wpeView, ev)
			wpeEventUnref(ev)
		}
	})
}

// OnScroll forwards wheel/trackpad scrolling to WPEView. When ScrollToContainer
// is enabled in Options, OnScroll returns false without forwarding so Etch's
// enclosing scroll container handles scrolling instead.
func (wv *linuxWebView) OnScroll(x, y, dx, dy float64, precise bool, phase input.ScrollPhase, mods input.Modifiers) bool {
	if wv.closed.Load() || wv.opts.ScrollToContainer {
		return false
	}
	ts := wpeEventTimestamp()
	wMods := mapEtchModifiers(mods, 0)
	src := wpeInputSourceMouse
	var preciseInt int32
	if precise {
		src = wpeInputSourceTouchpad
		preciseInt = 1
	}
	var isStop int32
	if phase == input.ScrollPhaseEnded || phase == input.ScrollPhaseCancelled {
		isStop = 1
	}
	wv.rt.postOnGLib(func() {
		if wv.closed.Load() || wv.wpeView == 0 {
			return
		}
		ev := wpeEventScrollNew(
			wv.wpeView, src, ts, wMods, dx, dy, preciseInt, isStop, x, y,
		)
		if ev != 0 {
			wpeViewEvent(wv.wpeView, ev)
			wpeEventUnref(ev)
		}
	})
	return true
}

// OnKeyDown forwards a key press to WPEView.
func (wv *linuxWebView) OnKeyDown(key, physical input.Key, code input.KeyCode, mods input.Modifiers, _ bool) {
	if wv.closed.Load() {
		return
	}
	k := key
	if k == input.KeyUnknown {
		k = physical
	}
	keyval := mapEtchKeyToXKBKeysym(k, code, mods&input.ModShift != 0)
	keycode := mapEtchKeyCodeToXKBKeycode(code, k)
	if keyval == 0 && keycode == 0 {
		return
	}
	ts := wpeEventTimestamp()
	wMods := mapEtchModifiers(mods, 0)
	wv.rt.postOnGLib(func() {
		if wv.closed.Load() || wv.wpeView == 0 {
			return
		}
		ev := wpeEventKeyboardNew(
			wpeEventKeyboardKeyDown, wv.wpeView, wpeInputSourceKeyboard, ts, wMods,
			keycode, keyval,
		)
		if ev != 0 {
			wpeViewEvent(wv.wpeView, ev)
			wpeEventUnref(ev)
		}
	})
}

// OnKeyUp forwards a key release to WPEView.
func (wv *linuxWebView) OnKeyUp(key, physical input.Key, code input.KeyCode, mods input.Modifiers) {
	if wv.closed.Load() {
		return
	}
	k := key
	if k == input.KeyUnknown {
		k = physical
	}
	keyval := mapEtchKeyToXKBKeysym(k, code, mods&input.ModShift != 0)
	keycode := mapEtchKeyCodeToXKBKeycode(code, k)
	if keyval == 0 && keycode == 0 {
		return
	}
	ts := wpeEventTimestamp()
	wMods := mapEtchModifiers(mods, 0)
	wv.rt.postOnGLib(func() {
		if wv.closed.Load() || wv.wpeView == 0 {
			return
		}
		ev := wpeEventKeyboardNew(
			wpeEventKeyboardKeyUp, wv.wpeView, wpeInputSourceKeyboard, ts, wMods,
			keycode, keyval,
		)
		if ev != 0 {
			wpeViewEvent(wv.wpeView, ev)
			wpeEventUnref(ev)
		}
	})
}

// OnTextInput forwards committed text characters into the focused editable
// element. When an inline IME composition is active, it commits via
// WebKitInputMethodContext so DOM compositionend/input events fire natively;
// otherwise it uses WebKit's InsertText editing command (supporting full UTF-8)
// or Unicode XKB keyboard events as a fallback.
func (wv *linuxWebView) OnTextInput(text string) {
	if wv.closed.Load() || text == "" {
		return
	}
	ts := wpeEventTimestamp()
	wv.rt.postOnGLib(func() {
		if wv.closed.Load() {
			return
		}
		if wv.imCtx != 0 && wv.imComposing {
			wv.imPreedit = ""
			wv.imCaret = 0
			wv.imSelStart = 0
			wv.imSelEnd = 0
			wv.imComposing = false
			emitIMCommitted(wv.imCtx, wpeIMSignals.committed, text)
			emitIMSignal0(wv.imCtx, wpeIMSignals.preeditFinished)
			return
		}
		if wv.webView != 0 && symWebKitWebViewExecEditingCmdWithArg != 0 {
			cmdB := cStringBytes("InsertText")
			argB := cStringBytes(text)
			webkitWebViewExecEditingCmdWithArg(wv.webView, &cmdB[0], &argB[0])
			return
		}
		if wv.wpeView == 0 {
			return
		}
		for _, r := range text {
			keyval := unicodeToXKBKeysym(r)
			if keyval == 0 {
				continue
			}
			down := wpeEventKeyboardNew(
				wpeEventKeyboardKeyDown, wv.wpeView, wpeInputSourceKeyboard, ts, 0,
				0, keyval,
			)
			if down != 0 {
				wpeViewEvent(wv.wpeView, down)
				wpeEventUnref(down)
			}
			up := wpeEventKeyboardNew(
				wpeEventKeyboardKeyUp, wv.wpeView, wpeInputSourceKeyboard, ts, 0,
				0, keyval,
			)
			if up != 0 {
				wpeViewEvent(wv.wpeView, up)
				wpeEventUnref(up)
			}
		}
	})
}

// OnFocus updates WPEView keyboard focus state.
func (wv *linuxWebView) OnFocus(focused bool) {
	if wv.closed.Load() {
		return
	}
	wv.rt.postOnGLib(func() {
		if wv.closed.Load() || wv.wpeView == 0 {
			return
		}
		if focused {
			wpeViewFocusIn(wv.wpeView)
		} else {
			wv.clearCompositionOnGLib()
			wpeViewFocusOut(wv.wpeView)
		}
	})
}

// Cursor returns the latest CSS cursor shape requested by the page.
func (wv *linuxWebView) Cursor() input.Cursor {
	return input.Cursor(wv.cursor.Load())
}

func unicodeToXKBKeysym(r rune) uint32 {
	switch {
	case r == '\n' || r == '\r':
		return 0xFF0D // Return
	case r == '\t':
		return 0xFF09 // Tab
	case r >= 0x20 && r <= 0x7E:
		return uint32(r)
	case r >= 0xA0 && r <= 0xFF:
		return uint32(r)
	case r > 0xFF && r <= 0x10FFFF:
		return 0x01000000 | uint32(r)
	default:
		return 0
	}
}

func mapEtchKeyToXKBKeysym(k input.Key, code input.KeyCode, shift bool) uint32 {
	if k >= input.KeyA && k <= input.KeyZ {
		base := uint32('a' + (k - input.KeyA))
		if shift {
			base = uint32('A' + (k - input.KeyA))
		}
		return base
	}
	if k >= input.Key0 && k <= input.Key9 {
		if shift {
			shifted := ")!@#$%^&*("
			return uint32(shifted[k-input.Key0])
		}
		return uint32('0' + (k - input.Key0))
	}
	if k >= input.KeyF1 && k <= input.KeyF12 {
		return 0xFFBE + uint32(k-input.KeyF1)
	}
	switch k {
	case input.KeyEnter:
		return 0xFF0D
	case input.KeyEscape:
		return 0xFF1B
	case input.KeyBackspace:
		return 0xFF08
	case input.KeyTab:
		if shift {
			return 0xFE20 // ISO_Left_Tab
		}
		return 0xFF09
	case input.KeySpace:
		return 0x0020
	case input.KeyDelete:
		return 0xFFFF
	case input.KeyInsert:
		return 0xFF63
	case input.KeyHome:
		return 0xFF50
	case input.KeyEnd:
		return 0xFF57
	case input.KeyPageUp:
		return 0xFF55
	case input.KeyPageDown:
		return 0xFF56
	case input.KeyLeft:
		return 0xFF51
	case input.KeyUp:
		return 0xFF52
	case input.KeyRight:
		return 0xFF53
	case input.KeyDown:
		return 0xFF54
	case input.KeyContextMenu:
		return 0xFF67
	case input.KeyBack:
		return 0x1008FF26 // XF86Back
	case input.KeyForward:
		return 0x1008FF27 // XF86Forward
	case input.KeyMinus:
		if shift {
			return '_'
		}
		return '-'
	case input.KeyEqual:
		if shift {
			return '+'
		}
		return '='
	case input.KeyComma:
		if shift {
			return '<'
		}
		return ','
	case input.KeyPeriod:
		if shift {
			return '>'
		}
		return '.'
	case input.KeySlash:
		if shift {
			return '?'
		}
		return '/'
	case input.KeySemicolon:
		if shift {
			return ':'
		}
		return ';'
	case input.KeyQuote:
		if shift {
			return '"'
		}
		return '\''
	case input.KeyBracketLeft:
		if shift {
			return '{'
		}
		return '['
	case input.KeyBracketRight:
		if shift {
			return '}'
		}
		return ']'
	case input.KeyBackslash:
		if shift {
			return '|'
		}
		return '\\'
	case input.KeyBackquote:
		if shift {
			return '~'
		}
		return '`'
	}
	// Modifier-only keys via KeyCode.
	switch code {
	case input.CodeShiftLeft:
		return 0xFFE1
	case input.CodeShiftRight:
		return 0xFFE2
	case input.CodeControlLeft:
		return 0xFFE3
	case input.CodeControlRight:
		return 0xFFE4
	case input.CodeCapsLock:
		return 0xFFE5
	case input.CodeAltLeft:
		return 0xFFE9
	case input.CodeAltRight:
		return 0xFFEA
	case input.CodeSuperLeft:
		return 0xFFEB
	case input.CodeSuperRight:
		return 0xFFEC
	}
	return 0
}

// mapEtchKeyCodeToXKBKeycode maps USB HID Usage Page 0x07 KeyCode (or fallback Key)
// to XKB evdev keycode (Linux evdev code + 8).
func mapEtchKeyCodeToXKBKeycode(code input.KeyCode, fallbackKey input.Key) uint32 {
	evdev := hidCodeToEvdev(code)
	if evdev == 0 && fallbackKey != input.KeyUnknown {
		evdev = keyToEvdev(fallbackKey)
	}
	if evdev == 0 {
		return 0
	}
	return evdev + 8
}

func hidCodeToEvdev(c input.KeyCode) uint32 {
	switch c {
	case input.CodeKeyA:
		return 30
	case input.CodeKeyB:
		return 48
	case input.CodeKeyC:
		return 46
	case input.CodeKeyD:
		return 32
	case input.CodeKeyE:
		return 18
	case input.CodeKeyF:
		return 33
	case input.CodeKeyG:
		return 34
	case input.CodeKeyH:
		return 35
	case input.CodeKeyI:
		return 23
	case input.CodeKeyJ:
		return 36
	case input.CodeKeyK:
		return 37
	case input.CodeKeyL:
		return 38
	case input.CodeKeyM:
		return 50
	case input.CodeKeyN:
		return 49
	case input.CodeKeyO:
		return 24
	case input.CodeKeyP:
		return 25
	case input.CodeKeyQ:
		return 16
	case input.CodeKeyR:
		return 19
	case input.CodeKeyS:
		return 31
	case input.CodeKeyT:
		return 20
	case input.CodeKeyU:
		return 22
	case input.CodeKeyV:
		return 47
	case input.CodeKeyW:
		return 17
	case input.CodeKeyX:
		return 45
	case input.CodeKeyY:
		return 21
	case input.CodeKeyZ:
		return 44
	case input.CodeDigit1:
		return 2
	case input.CodeDigit2:
		return 3
	case input.CodeDigit3:
		return 4
	case input.CodeDigit4:
		return 5
	case input.CodeDigit5:
		return 6
	case input.CodeDigit6:
		return 7
	case input.CodeDigit7:
		return 8
	case input.CodeDigit8:
		return 9
	case input.CodeDigit9:
		return 10
	case input.CodeDigit0:
		return 11
	case input.CodeEnter:
		return 28
	case input.CodeEscape:
		return 1
	case input.CodeBackspace:
		return 14
	case input.CodeTab:
		return 15
	case input.CodeSpace:
		return 57
	case input.CodeMinus:
		return 12
	case input.CodeEqual:
		return 13
	case input.CodeBracketLeft:
		return 26
	case input.CodeBracketRight:
		return 27
	case input.CodeBackslash:
		return 43
	case input.CodeSemicolon:
		return 39
	case input.CodeQuote:
		return 40
	case input.CodeBackquote:
		return 41
	case input.CodeComma:
		return 51
	case input.CodePeriod:
		return 52
	case input.CodeSlash:
		return 53
	case input.CodeCapsLock:
		return 58
	case input.CodeF1:
		return 59
	case input.CodeF2:
		return 60
	case input.CodeF3:
		return 61
	case input.CodeF4:
		return 62
	case input.CodeF5:
		return 63
	case input.CodeF6:
		return 64
	case input.CodeF7:
		return 65
	case input.CodeF8:
		return 66
	case input.CodeF9:
		return 67
	case input.CodeF10:
		return 68
	case input.CodeF11:
		return 87
	case input.CodeF12:
		return 88
	case input.CodeInsert:
		return 110
	case input.CodeHome:
		return 102
	case input.CodePageUp:
		return 104
	case input.CodeDelete:
		return 111
	case input.CodeEnd:
		return 107
	case input.CodePageDown:
		return 109
	case input.CodeArrowRight:
		return 106
	case input.CodeArrowLeft:
		return 105
	case input.CodeArrowDown:
		return 108
	case input.CodeArrowUp:
		return 103
	case input.CodeControlLeft:
		return 29
	case input.CodeShiftLeft:
		return 42
	case input.CodeAltLeft:
		return 56
	case input.CodeSuperLeft:
		return 125
	case input.CodeControlRight:
		return 97
	case input.CodeShiftRight:
		return 54
	case input.CodeAltRight:
		return 100
	case input.CodeSuperRight:
		return 126
	default:
		return 0
	}
}

func keyToEvdev(k input.Key) uint32 {
	if k >= input.KeyA && k <= input.KeyZ {
		return hidCodeToEvdev(input.CodeKeyA + input.KeyCode(k-input.KeyA))
	}
	if k == input.Key0 {
		return 11
	}
	if k >= input.Key1 && k <= input.Key9 {
		return uint32(2 + (k - input.Key1))
	}
	switch k {
	case input.KeyEnter:
		return 28
	case input.KeyEscape:
		return 1
	case input.KeyBackspace:
		return 14
	case input.KeyTab:
		return 15
	case input.KeySpace:
		return 57
	case input.KeyDelete:
		return 111
	case input.KeyInsert:
		return 110
	case input.KeyHome:
		return 102
	case input.KeyEnd:
		return 107
	case input.KeyPageUp:
		return 104
	case input.KeyPageDown:
		return 109
	case input.KeyLeft:
		return 105
	case input.KeyRight:
		return 106
	case input.KeyUp:
		return 103
	case input.KeyDown:
		return 108
	default:
		return 0
	}
}
