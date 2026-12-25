package view_test

import (
	"testing"

	"ekesti.dev/etch/ui"
	"ekesti.dev/etch/ui/uitest"

	"ekesti.dev/etch-webview/view"
)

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
