package view_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ekesti.dev/etch"
	"ekesti.dev/etch/gfx/gpu"
	"ekesti.dev/etch/sys/input"
	"ekesti.dev/etch/ui"
	"ekesti.dev/etch/ui/uitest"

	"ekesti.dev/etch-webview/bridge"
	"ekesti.dev/etch-webview/engine"
	"ekesti.dev/etch-webview/protocol"
	"ekesti.dev/etch-webview/view"
)

type mockTextureBackend struct {
	mu sync.Mutex

	url, title string
	zoom       float64
	muted      bool
	loading    bool
	devTools   bool
	closed     bool
	bg         string
	scripts    []protocol.UserScript

	onFrame func()
	pending *engine.TextureFrame

	scrollToContainer bool
	cursor            input.Cursor

	resizes      [][3]float64
	pointerMoves int
	pointerDowns int
	pointerUps   int
	pointerLeave int
	scrollCalls  int
	keyDowns     []input.Key
	keyUps       []input.Key
	textInputs   []string
	focusEvents  []bool
}

func newMockTextureBackend() *mockTextureBackend {
	return &mockTextureBackend{zoom: 1.0, cursor: input.CursorDefault}
}

func (m *mockTextureBackend) NativeView() *etch.NativeView { return nil }

func (m *mockTextureBackend) LoadURL(u string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return protocol.ErrClosed
	}
	m.url = u
	return nil
}
func (m *mockTextureBackend) LoadHTML(_, base string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return protocol.ErrClosed
	}
	m.url = base
	return nil
}
func (m *mockTextureBackend) Reload(bool) error  { return nil }
func (m *mockTextureBackend) StopLoading() error { return nil }
func (m *mockTextureBackend) GoBack() error      { return nil }
func (m *mockTextureBackend) GoForward() error   { return nil }
func (m *mockTextureBackend) CanGoBack() bool    { return false }
func (m *mockTextureBackend) CanGoForward() bool { return false }
func (m *mockTextureBackend) URL() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.url
}
func (m *mockTextureBackend) Title() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.title
}
func (m *mockTextureBackend) IsLoading() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.loading
}
func (m *mockTextureBackend) Eval(string) error { return nil }
func (m *mockTextureBackend) EvalResult(context.Context, string) (string, error) {
	return `"ok"`, nil
}
func (m *mockTextureBackend) SetUserScripts(s []protocol.UserScript) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.scripts = protocol.MergeUserScripts(m.scripts, s)
	return nil
}
func (m *mockTextureBackend) SetBackgroundColor(c string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.bg = c
	return nil
}
func (m *mockTextureBackend) SetZoom(f float64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.zoom = f
	return nil
}
func (m *mockTextureBackend) Zoom() float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.zoom
}
func (m *mockTextureBackend) SetMuted(v bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.muted = v
	return nil
}
func (m *mockTextureBackend) IsMuted() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.muted
}
func (m *mockTextureBackend) OpenDevTools() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.devTools = true
	return nil
}
func (m *mockTextureBackend) CloseDevTools() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.devTools = false
	return nil
}
func (m *mockTextureBackend) IsDevToolsOpen() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.devTools
}
func (m *mockTextureBackend) CapturePNG(context.Context) ([]byte, error) {
	return []byte{0x89, 'P', 'N', 'G'}, nil
}
func (m *mockTextureBackend) ClearBrowsingData(context.Context) error { return nil }
func (m *mockTextureBackend) Focus()                                  {}
func (m *mockTextureBackend) Blur()                                   {}
func (m *mockTextureBackend) Close() error {
	m.mu.Lock()
	m.closed = true
	p := m.pending
	m.pending = nil
	m.onFrame = nil
	m.mu.Unlock()
	if p != nil {
		p.Release()
	}
	return nil
}
func (m *mockTextureBackend) IsClosed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closed
}

func (m *mockTextureBackend) pushFrame(f engine.TextureFrame) {
	m.mu.Lock()
	prev := m.pending
	cp := f
	m.pending = &cp
	cb := m.onFrame
	m.mu.Unlock()
	if prev != nil {
		prev.Release()
	}
	if cb != nil {
		cb()
	}
}

func (m *mockTextureBackend) Resize(w, h, scale float64) {
	m.mu.Lock()
	m.resizes = append(m.resizes, [3]float64{w, h, scale})
	m.mu.Unlock()
}

func (m *mockTextureBackend) SetOnFrame(fn func()) {
	m.mu.Lock()
	m.onFrame = fn
	m.mu.Unlock()
}

func (m *mockTextureBackend) ConsumeFrame() (engine.TextureFrame, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pending == nil {
		return engine.TextureFrame{}, false
	}
	f := *m.pending
	m.pending = nil
	return f, true
}

func (m *mockTextureBackend) OnPointerMove(x, y float64, buttons uint8, mods input.Modifiers) {
	m.mu.Lock()
	m.pointerMoves++
	m.mu.Unlock()
}
func (m *mockTextureBackend) OnPointerDown(x, y float64, button, clicks int, mods input.Modifiers) {
	m.mu.Lock()
	m.pointerDowns++
	m.mu.Unlock()
}
func (m *mockTextureBackend) OnPointerUp(x, y float64, button int, mods input.Modifiers) {
	m.mu.Lock()
	m.pointerUps++
	m.mu.Unlock()
}
func (m *mockTextureBackend) OnPointerLeave() {
	m.mu.Lock()
	m.pointerLeave++
	m.mu.Unlock()
}
func (m *mockTextureBackend) OnScroll(x, y, dx, dy float64, precise bool, phase input.ScrollPhase, mods input.Modifiers) bool {
	m.mu.Lock()
	m.scrollCalls++
	stc := m.scrollToContainer
	m.mu.Unlock()
	return !stc
}
func (m *mockTextureBackend) OnKeyDown(key, physical input.Key, code input.KeyCode, mods input.Modifiers, repeat bool) {
	m.mu.Lock()
	m.keyDowns = append(m.keyDowns, key)
	m.mu.Unlock()
}
func (m *mockTextureBackend) OnKeyUp(key, physical input.Key, code input.KeyCode, mods input.Modifiers) {
	m.mu.Lock()
	m.keyUps = append(m.keyUps, key)
	m.mu.Unlock()
}
func (m *mockTextureBackend) OnTextInput(text string) {
	m.mu.Lock()
	m.textInputs = append(m.textInputs, text)
	m.mu.Unlock()
}
func (m *mockTextureBackend) OnFocus(focused bool) {
	m.mu.Lock()
	m.focusEvents = append(m.focusEvents, focused)
	m.mu.Unlock()
}
func (m *mockTextureBackend) Cursor() input.Cursor {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cursor
}

func solidRGBA(w, h int, r, g, b, a byte) []byte {
	buf := make([]byte, w*h*4)
	for i := 0; i < len(buf); i += 4 {
		buf[i], buf[i+1], buf[i+2], buf[i+3] = r, g, b, a
	}
	return buf
}

func TestRenderFallbackAndMockNativeView(t *testing.T) {
	t.Parallel()

	t.Run("fallback", func(t *testing.T) {
		t.Parallel()
		tv, err := uitest.NewTestRoot(func(c *ui.Ctx) {
			view.Render(c, nil, view.RenderOptions{
				Fallback: func(c *ui.Ctx) {
					ui.Text(c, "WebView unavailable")
				},
			}).Fill()
		}, uitest.TestRootOpts{Width: 320, Height: 200, Scale: 1, Backend: uitest.BackendSoftware})
		if err != nil {
			t.Fatalf("NewTestRoot: %v", err)
		}
		defer tv.Close()
		tv.StepFrame(0)
		tv.AssertNoDevWarnings(t)
	})

	t.Run("mock_native_view", func(t *testing.T) {
		t.Parallel()
		var nv *uitest.MockNativeView
		tv, err := uitest.NewTestRoot(func(c *ui.Ctx) {
			ui.Box(c).Fill().Bg(ui.Hex(0x111111)).Body(func() {
				view.Render(c, nil, view.RenderOptions{
					NativeHandle: nv,
				}).Fill()
			})
		}, uitest.TestRootOpts{Width: 320, Height: 200, Scale: 1, Backend: uitest.BackendSoftware})
		if err != nil {
			t.Fatalf("NewTestRoot: %v", err)
		}
		defer tv.Close()

		host := tv.EnableNativeViews()
		nv = host.NewView()
		tv.StepFrame(0)

		if len(host.Placed()) != 1 {
			t.Fatalf("placed native views = %d, want 1", len(host.Placed()))
		}
		if host.Opaque() {
			t.Fatal("host remained opaque while native view was visible")
		}
		tv.AssertNoDevWarnings(t)
	})
}

func TestRenderTextureBackendExternalAndPixelsZeroParentRebuilds(t *testing.T) {
	t.Parallel()

	be := newMockTextureBackend()
	br, err := bridge.New(bridge.Config{})
	if err != nil {
		t.Fatalf("bridge.New: %v", err)
	}
	wv := view.NewWithBackend(be, br)
	defer wv.Close()

	var parentBuilds atomic.Int32
	var mounted ui.State[bool]
	mounted.Set(true)

	tv, err := uitest.NewTestRoot(func(c *ui.Ctx) {
		parentBuilds.Add(1)
		ui.Box(c).Fill().Bg(ui.Hex(0x101010)).Body(func() {
			if mounted.Get(c) {
				view.Render(c, wv).Fill()
			}
		})
	}, uitest.TestRootOpts{Width: 160, Height: 120, Scale: 2, Backend: uitest.BackendSoftware})
	if err != nil {
		t.Fatalf("NewTestRoot: %v", err)
	}
	defer tv.Close()

	// Push initial ExternalTextureFrame (software-buffer ExternalTextureDesc, testing
	// the exact same RegisterTexture/UpdateTexture/OnRelease path as DMA-BUF).
	var ext1Released atomic.Int32
	be.pushFrame(engine.ExternalTextureFrame(gpu.ExternalTextureDesc{
		Kind:      gpu.ExternalHandleSoftwareBuffer,
		Width:     16,
		Height:    16,
		Format:    gpu.TexFormatRGBA8Premul,
		CPUPixels: solidRGBA(16, 16, 255, 0, 0, 255),
		CPUStride: 16 * 4,
		OnRelease: func() { ext1Released.Add(1) },
	}, 2))

	tv.StepFrame(0)
	tv.AssertNoDevWarnings(t)

	// Verify OnLayout notified TextureBackend.Resize with DIP size and scale=2.
	be.mu.Lock()
	resizes := append([][3]float64(nil), be.resizes...)
	be.mu.Unlock()
	if len(resizes) != 1 || resizes[0] != [3]float64{160, 120, 2} {
		t.Fatalf("resizes = %v, want [[160 120 2]]", resizes)
	}

	// Verify red external texture rendered at center pixel.
	w, h, rgba := tv.Harness().Readback()
	center := ((h/2)*w + (w / 2)) * 4
	if rgba[center+0] < 240 || rgba[center+1] > 15 || rgba[center+2] > 15 || rgba[center+3] < 240 {
		t.Fatalf("frame 1 pixel = %v, want red", rgba[center:center+4])
	}

	// Push 10 external texture frames in rapid churn -> ZERO parent rebuilds & prior frames released!
	buildsBefore := parentBuilds.Load()
	var extLastReleased atomic.Int32
	for i := range 10 {
		var rel func()
		if i == 9 {
			rel = func() { extLastReleased.Add(1) }
		}
		be.pushFrame(engine.ExternalTextureFrame(gpu.ExternalTextureDesc{
			Kind:      gpu.ExternalHandleSoftwareBuffer,
			Width:     16,
			Height:    16,
			Format:    gpu.TexFormatRGBA8Premul,
			CPUPixels: solidRGBA(16, 16, 0, 255, 0, 255),
			CPUStride: 16 * 4,
			OnRelease: rel,
		}, 2))
		tv.StepFrame(16 * time.Millisecond)
	}
	if parentBuilds.Load() != buildsBefore {
		t.Fatalf("external frame churn rebuilt parent: %d -> %d", buildsBefore, parentBuilds.Load())
	}
	if ext1Released.Load() != 1 {
		t.Fatalf("first external frame OnRelease count = %d, want 1", ext1Released.Load())
	}
	_, _, rgba = tv.Harness().Readback()
	if rgba[center+0] > 15 || rgba[center+1] < 240 || rgba[center+2] > 15 {
		t.Fatalf("external updated pixel = %v, want green", rgba[center:center+4])
	}

	// Switch to TextureFramePixels (with padded stride > width*4!) -> blue pixels + immediate release.
	var pix1Released, pix2Released atomic.Int32
	paddedStride := 16*4 + 16
	paddedBlue := make([]byte, 16*paddedStride)
	for y := range 16 {
		row := solidRGBA(16, 1, 0, 0, 255, 255)
		copy(paddedBlue[y*paddedStride:y*paddedStride+16*4], row)
	}
	be.pushFrame(engine.PixelTextureFrame(16, 16, paddedStride, gpu.TexFormatRGBA8Premul, paddedBlue, 2, func() {
		pix1Released.Add(1)
	}))
	tv.StepFrame(16 * time.Millisecond)
	if pix1Released.Load() != 1 {
		t.Fatalf("pix1Released = %d, want 1", pix1Released.Load())
	}
	if parentBuilds.Load() != buildsBefore {
		t.Fatalf("pixel mode switch rebuilt parent: %d -> %d", buildsBefore, parentBuilds.Load())
	}
	_, _, rgba = tv.Harness().Readback()
	if rgba[center+0] > 15 || rgba[center+1] > 15 || rgba[center+2] < 240 {
		t.Fatalf("pixel frame 1 = %v, want blue", rgba[center:center+4])
	}

	// Same-size TextureFramePixels fast path (UpdateImageBytes in place) -> yellow pixels, 0 rebuilds!
	be.pushFrame(engine.PixelTextureFrame(16, 16, 0, gpu.TexFormatRGBA8Premul, solidRGBA(16, 16, 255, 255, 0, 255), 2, func() {
		pix2Released.Add(1)
	}))
	tv.StepFrame(16 * time.Millisecond)
	if pix2Released.Load() != 1 {
		t.Fatalf("pix2Released = %d, want 1", pix2Released.Load())
	}
	if parentBuilds.Load() != buildsBefore {
		t.Fatalf("in-place pixel update rebuilt parent: %d -> %d", buildsBefore, parentBuilds.Load())
	}
	_, _, rgba = tv.Harness().Readback()
	if rgba[center+0] < 240 || rgba[center+1] < 240 || rgba[center+2] > 15 {
		t.Fatalf("in-place updated pixel = %v, want yellow", rgba[center:center+4])
	}

	// Unmount WebView -> Dispose cleans up handles & detaches OnFrame.
	mounted.Set(false)
	tv.StepFrame(16 * time.Millisecond)
	if extLastReleased.Load() != 1 {
		t.Fatalf("extLastReleased after unmount = %d, want 1", extLastReleased.Load())
	}
	tv.AssertNoDevWarnings(t)
}

func TestRenderTextureBackendInputScrollFocusAndCursor(t *testing.T) {
	t.Parallel()

	be := newMockTextureBackend()
	be.cursor = input.CursorPointer
	wv := view.NewWithBackend(be, nil)
	defer wv.Close()

	var scrollState ui.ScrollState
	var wvRef ui.Ref

	tv, err := uitest.NewTestRoot(func(c *ui.Ctx) {
		ui.Col(c).Size(ui.Px(200), ui.Px(120)).Scroll(ui.ScrollOpts{State: &scrollState}).Body(func() {
			view.Render(c, wv).Ref(&wvRef).Size(ui.Px(200), ui.Px(100))
			ui.Box(c).Size(ui.Px(200), ui.Px(300))
		})
	}, uitest.TestRootOpts{Width: 200, Height: 120, Scale: 1, Backend: uitest.BackendNoop})
	if err != nil {
		t.Fatalf("NewTestRoot: %v", err)
	}
	defer tv.Close()

	tv.StepFrame(0)
	tv.AssertNoDevWarnings(t)

	// Pointer move, press, release, leave.
	tv.ClickAt(50, 40)
	tv.SendEvent(uitest.Event{Kind: uitest.PointerLeave})
	tv.StepFrame(16 * time.Millisecond)

	// Keyboard + text input while focused.
	wvRef.Focus()
	tv.SendEvent(uitest.Event{Kind: uitest.KeyPressed, Key: input.KeyA, PhysicalKey: input.KeyA, Code: input.CodeKeyA})
	tv.SendEvent(uitest.Event{Kind: uitest.KeyReleased, Key: input.KeyA, PhysicalKey: input.KeyA, Code: input.CodeKeyA})
	tv.SendEvent(uitest.Event{Kind: uitest.TextInput, Text: "hello"})
	tv.Root().Blur()
	tv.StepFrame(16 * time.Millisecond)

	// Scroll when ScrollToContainer == false: WebView consumes scroll, outer ScrollState stays 0.
	tv.SendEvent(uitest.Event{Kind: uitest.PointerScroll, X: 50, Y: 40, DY: 40, Precise: true, ScrollPhase: input.ScrollPhaseChanged})
	tv.StepFrame(16 * time.Millisecond)
	if _, sy := scrollState.Offset(); sy != 0 {
		t.Fatalf("outer scroll moved to %v while WebView consumed scroll", sy)
	}

	// Scroll when ScrollToContainer == true: WebView returns false -> outer ScrollState scrolls!
	be.mu.Lock()
	be.scrollToContainer = true
	be.mu.Unlock()
	tv.SendEvent(uitest.Event{Kind: uitest.PointerScroll, X: 50, Y: 40, DY: 40, Precise: true, ScrollPhase: input.ScrollPhaseChanged})
	tv.StepFrame(16 * time.Millisecond)
	if _, sy := scrollState.Offset(); sy == 0 {
		t.Fatal("outer scroll did not scroll when ScrollToContainer=true")
	}

	be.mu.Lock()
	defer be.mu.Unlock()
	if be.pointerMoves == 0 || be.pointerDowns != 1 || be.pointerUps != 1 || be.pointerLeave == 0 {
		t.Fatalf("pointer counts: moves=%d downs=%d ups=%d leaves=%d", be.pointerMoves, be.pointerDowns, be.pointerUps, be.pointerLeave)
	}
	if be.scrollCalls != 2 {
		t.Fatalf("scrollCalls = %d, want 2", be.scrollCalls)
	}
	if len(be.keyDowns) != 1 || be.keyDowns[0] != input.KeyA || len(be.keyUps) != 1 {
		t.Fatalf("keys: downs=%v ups=%v", be.keyDowns, be.keyUps)
	}
	if len(be.textInputs) != 1 || be.textInputs[0] != "hello" {
		t.Fatalf("textInputs = %v", be.textInputs)
	}
	if len(be.focusEvents) < 2 || !be.focusEvents[0] || be.focusEvents[len(be.focusEvents)-1] {
		t.Fatalf("focusEvents = %v", be.focusEvents)
	}
	tv.AssertNoDevWarnings(t)
}

func TestWebViewPageForwardingAndUseCloser(t *testing.T) {
	t.Parallel()

	be := newMockTextureBackend()
	br, err := bridge.New(bridge.Config{})
	if err != nil {
		t.Fatalf("bridge.New: %v", err)
	}
	wv := view.NewWithBackend(be, br)

	if err := wv.LoadURL("app://localhost/"); err != nil || wv.URL() != "app://localhost/" {
		t.Fatalf("LoadURL failed: err=%v url=%q", err, wv.URL())
	}
	if err := wv.SetZoom(1.5); err != nil || wv.Zoom() != 1.5 {
		t.Fatalf("Zoom failed: err=%v zoom=%v", err, wv.Zoom())
	}
	if err := wv.SetMuted(true); err != nil || !wv.IsMuted() {
		t.Fatalf("Mute failed: err=%v muted=%v", err, wv.IsMuted())
	}
	if err := wv.SetBackgroundColor("not-a-color"); !errors.Is(err, protocol.ErrInvalidColor) {
		t.Fatalf("invalid SetBackgroundColor err = %v, want ErrInvalidColor", err)
	}
	if err := wv.SetBackgroundColor("#0f172a"); err != nil {
		t.Fatalf("valid SetBackgroundColor err = %v", err)
	}
	if err := wv.OpenDevTools(); err != nil || !wv.IsDevToolsOpen() {
		t.Fatalf("OpenDevTools failed: err=%v open=%v", err, wv.IsDevToolsOpen())
	}
	if err := wv.CloseDevTools(); err != nil || wv.IsDevToolsOpen() {
		t.Fatalf("CloseDevTools failed: err=%v open=%v", err, wv.IsDevToolsOpen())
	}
	if png, err := wv.CapturePNG(context.Background()); err != nil || len(png) == 0 {
		t.Fatalf("CapturePNG failed: len=%d err=%v", len(png), err)
	}

	// Verify io.Closer works automatically when retained inside ui.Use!
	type holder struct{ w *view.WebView }
	var mounted ui.State[bool]
	mounted.Set(true)
	tv, err := uitest.NewTestRoot(func(c *ui.Ctx) {
		if mounted.Get(c) {
			ui.Scope(c, func(c *ui.Ctx) {
				h := ui.Use[holder](c, func(h *holder) { h.w = wv })
				_ = h
				// Also verify direct *WebView Close via io.Closer wrapper.
				ui.Use[closeHook](c, func(ch *closeHook) { ch.c = wv })
				ui.Box(c).Fill()
			})
		}
	}, uitest.TestRootOpts{Width: 100, Height: 100, Scale: 1, Backend: uitest.BackendNoop})
	if err != nil {
		t.Fatalf("NewTestRoot: %v", err)
	}
	defer tv.Close()
	tv.StepFrame(0)
	if wv.IsClosed() {
		t.Fatal("WebView closed before unmount")
	}
	mounted.Set(false)
	tv.StepFrame(16 * time.Millisecond)
	if !wv.IsClosed() || !br.IsClosed() {
		t.Fatalf("WebView/Bridge not closed on unmount: wv=%v br=%v", wv.IsClosed(), br.IsClosed())
	}
	if err := wv.LoadURL("https://example.com"); !errors.Is(err, protocol.ErrClosed) {
		t.Fatalf("LoadURL after Close err = %v, want ErrClosed", err)
	}
	tv.AssertNoDevWarnings(t)
}

type closeHook struct{ c interface{ Close() error } }

func (h *closeHook) Close() error {
	if h.c != nil {
		return h.c.Close()
	}
	return nil
}

func TestRenderTextureBackendReentrantReleaseAndErrorCleanup(t *testing.T) {
	t.Parallel()

	be := newMockTextureBackend()
	wv := view.NewWithBackend(be, nil)
	defer wv.Close()

	var tick ui.State[int]
	tv, err := uitest.NewTestRoot(func(c *ui.Ctx) {
		_ = tick.Get(c)
		view.Render(c, wv).Fill()
	}, uitest.TestRootOpts{Width: 64, Height: 64, Scale: 1, Backend: uitest.BackendSoftware})
	if err != nil {
		t.Fatalf("NewTestRoot: %v", err)
	}
	defer tv.Close()

	// 1. Register valid red frame 1.
	var frame1Released, frame2Released, frame3Released atomic.Int32
	be.pushFrame(engine.ExternalTextureFrame(gpu.ExternalTextureDesc{
		Kind:      gpu.ExternalHandleSoftwareBuffer,
		Width:     8,
		Height:    8,
		Format:    gpu.TexFormatRGBA8Premul,
		CPUPixels: solidRGBA(8, 8, 255, 0, 0, 255),
		CPUStride: 8 * 4,
		OnRelease: func() { frame1Released.Add(1) },
	}, 1))
	tv.StepFrame(0)

	// 2. Push an invalid UpdateTexture descriptor (0x0 dimensions):
	//    - UpdateTexture fails and synchronously calls frame2.OnRelease().
	//    - Inside frame2.OnRelease(), re-entrantly push valid blue frame 3!
	//      This verifies zero deadlock and ordered draining via ingestAgain.
	//    - Meanwhile, failed UpdateTexture deletes prevTex (frame 1) so Etch's
	//      3-frame retire ring releases frame 1 without leaking until Close().
	be.pushFrame(engine.ExternalTextureFrame(gpu.ExternalTextureDesc{
		Kind:   gpu.ExternalHandleSoftwareBuffer,
		Width:  0,
		Height: 0,
		Format: gpu.TexFormatRGBA8Premul,
		OnRelease: func() {
			if frame2Released.Add(1) == 1 {
				be.pushFrame(engine.ExternalTextureFrame(gpu.ExternalTextureDesc{
					Kind:      gpu.ExternalHandleSoftwareBuffer,
					Width:     8,
					Height:    8,
					Format:    gpu.TexFormatRGBA8Premul,
					CPUPixels: solidRGBA(8, 8, 0, 0, 255, 255),
					CPUStride: 8 * 4,
					OnRelease: func() { frame3Released.Add(1) },
				}, 1))
			}
		},
	}, 1))

	// Advance 4 rendered frames to flush Etch's 3-frame GPU retire ring.
	for i := range 4 {
		tick.Set(i + 1)
		tv.StepFrame(16 * time.Millisecond)
	}

	if frame2Released.Load() != 1 {
		t.Fatalf("frame2Released = %d, want 1", frame2Released.Load())
	}
	if frame1Released.Load() != 1 {
		t.Fatalf("frame1Released = %d, want 1 (prev handle leaked on UpdateTexture error)", frame1Released.Load())
	}

	// Verify re-entrant frame 3 (blue) was drained and rendered!
	w, h, rgba := tv.Harness().Readback()
	off := ((h/2)*w + (w / 2)) * 4
	if rgba[off+0] > 15 || rgba[off+1] > 15 || rgba[off+2] < 240 {
		t.Fatalf("expected re-entrant blue frame 3, got rgba=%v", rgba[off:off+4])
	}

	tv.AssertNoDevWarnings(t)
}

func BenchmarkTextureFrameInPlacePixels(b *testing.B) {
	be := newMockTextureBackend()
	wv := view.NewWithBackend(be, nil)
	defer wv.Close()

	tv, err := uitest.NewTestRoot(func(c *ui.Ctx) {
		view.Render(c, wv).Fill()
	}, uitest.TestRootOpts{Width: 128, Height: 128, Scale: 1, Backend: uitest.BackendSoftware})
	if err != nil {
		b.Fatalf("NewTestRoot: %v", err)
	}
	defer tv.Close()

	pixels := solidRGBA(64, 64, 30, 144, 255, 255)
	be.pushFrame(engine.PixelTextureFrame(64, 64, 0, gpu.TexFormatRGBA8Premul, pixels, 1, nil))
	tv.StepFrame(0)

	b.ResetTimer()
	for b.Loop() {
		be.pushFrame(engine.PixelTextureFrame(64, 64, 0, gpu.TexFormatRGBA8Premul, pixels, 1, nil))
	}
}

type compositionCall struct {
	text     string
	caret    int
	selStart int
	selEnd   int
}

type mockCompositionBackend struct {
	*mockTextureBackend
	compMu       sync.Mutex
	compositions []compositionCall
	clearCount   int
}

func newMockCompositionBackend() *mockCompositionBackend {
	return &mockCompositionBackend{mockTextureBackend: newMockTextureBackend()}
}

func (m *mockCompositionBackend) OnComposition(text string, caret, selStart, selEnd int) {
	m.compMu.Lock()
	m.compositions = append(m.compositions, compositionCall{
		text:     text,
		caret:    caret,
		selStart: selStart,
		selEnd:   selEnd,
	})
	m.compMu.Unlock()
}

func (m *mockCompositionBackend) ClearComposition() {
	m.compMu.Lock()
	m.clearCount++
	m.compMu.Unlock()
}

var _ engine.CompositionBackend = (*mockCompositionBackend)(nil)

func TestRenderCompositionBackendIME(t *testing.T) {
	t.Parallel()

	be := newMockCompositionBackend()
	wv := view.NewWithBackend(be, nil)
	defer wv.Close()

	var wvRef ui.Ref
	var mounted ui.State[bool]
	mounted.Set(true)

	tv, err := uitest.NewTestRoot(func(c *ui.Ctx) {
		ui.Box(c).Fill().Body(func() {
			if mounted.Get(c) {
				view.Render(c, wv).Ref(&wvRef).Fill()
			}
		})
	}, uitest.TestRootOpts{Width: 240, Height: 160, Scale: 1, Backend: uitest.BackendNoop})
	if err != nil {
		t.Fatalf("NewTestRoot: %v", err)
	}
	defer tv.Close()

	tv.StepFrame(0)
	wvRef.Focus()
	tv.StepFrame(16 * time.Millisecond)

	// 1. Preedit with multi-byte + surrogate-pair runes: UTF-16 <-> rune offsets stay exact.
	tv.SendEvent(uitest.Event{
		Kind:                uitest.TextComposition,
		Text:                "😀にほん",
		CompositionSelStart: 1,
		CompositionSelEnd:   3,
		Caret:               3,
	})
	tv.StepFrame(16 * time.Millisecond)

	// 2. Commit while composing -> OnTextInput receives committed string cleanly once.
	tv.SendEvent(uitest.Event{
		Kind: uitest.TextInput,
		Text: "😀日本",
	})
	tv.StepFrame(16 * time.Millisecond)

	// 3. Plain text input without active composition -> delivered once (no double delivery!).
	tv.SendEvent(uitest.Event{
		Kind: uitest.TextInput,
		Text: "ok",
	})
	tv.StepFrame(16 * time.Millisecond)

	// 4. Preedit followed by Cancel -> ClearComposition called once, no commit.
	tv.SendEvent(uitest.Event{
		Kind:  uitest.TextComposition,
		Text:  "nihao",
		Caret: 5,
	})
	tv.SendEvent(uitest.Event{
		Kind:     uitest.TextComposition,
		Canceled: true,
	})
	tv.StepFrame(16 * time.Millisecond)

	// 5. Preedit followed by Blur -> stranded marked text clears via ClearComposition.
	tv.SendEvent(uitest.Event{
		Kind:  uitest.TextComposition,
		Text:  "blurme",
		Caret: 6,
	})
	tv.Root().Blur()
	tv.StepFrame(16 * time.Millisecond)

	// 6. Re-focus, start composition, then unmount -> Dispose clears active composition.
	wvRef.Focus()
	tv.StepFrame(16 * time.Millisecond)
	tv.SendEvent(uitest.Event{
		Kind:  uitest.TextComposition,
		Text:  "unmount",
		Caret: 7,
	})
	mounted.Set(false)
	tv.StepFrame(16 * time.Millisecond)

	be.compMu.Lock()
	comps := append([]compositionCall(nil), be.compositions...)
	clears := be.clearCount
	be.compMu.Unlock()

	be.mu.Lock()
	texts := append([]string(nil), be.textInputs...)
	be.mu.Unlock()

	if len(comps) != 4 {
		t.Fatalf("OnComposition calls = %+v (len %d), want 4", comps, len(comps))
	}
	if comps[0] != (compositionCall{text: "😀にほん", caret: 3, selStart: 1, selEnd: 3}) {
		t.Fatalf("comp[0] = %+v, want {text:😀にほん caret:3 selStart:1 selEnd:3}", comps[0])
	}
	if comps[1] != (compositionCall{text: "nihao", caret: 5, selStart: 5, selEnd: 5}) {
		t.Fatalf("comp[1] = %+v, want {text:nihao caret:5 selStart:5 selEnd:5}", comps[1])
	}
	if len(texts) != 2 || texts[0] != "😀日本" || texts[1] != "ok" {
		t.Fatalf("textInputs = %v, want [😀日本 ok]", texts)
	}
	if clears < 3 {
		t.Fatalf("ClearComposition count = %d, want >= 3 (cancel + blur + unmount)", clears)
	}
	tv.AssertNoDevWarnings(t)
}
