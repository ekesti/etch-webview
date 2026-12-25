package main

import (
	"fmt"
	"log"

	"ekesti.dev/etch"
	"ekesti.dev/etch/ui"

	"ekesti.dev/etch-webview/engine"
	"ekesti.dev/etch-webview/protocol"
	"ekesti.dev/etch-webview/view"
)

func main() {
	etch.App.SetName("Etch WebView Basic")

	wvState := ui.NewState[*view.WebView](nil)
	info := engine.Probe()

	root := ui.New(func(c *ui.Ctx) {
		wv := wvState.Get(c)
		ui.Col(c).Fill().Bg(ui.Hex(0x0f172a)).Body(func() {
			view.Render(c, wv, view.RenderOptions{
				Fallback: func(c *ui.Ctx) {
					ui.Col(c).Fill().Align(ui.AlignCenter, ui.AlignCenter).Gap(8).Body(func() {
						ui.Text(c, fmt.Sprintf("System WebView (%s · %s)", info.Engine, info.InlineMode)).
							Fg(ui.Hex(0xf8fafc))
						if info.InstallHint != "" {
							ui.Text(c, info.InstallHint).Fg(ui.Hex(0x94a3b8))
						}
					})
				},
			}).Fill()
		})
	})

	etch.App.WhenReady(func() {
		win, err := etch.NewWindow(etch.WindowOptions{
			Title:           "Etch WebView",
			Width:           960,
			Height:          640,
			BackgroundColor: "#0f172a",
			Content:         root.Content(),
		})
		if err != nil {
			log.Fatal(err)
		}
		v, err := view.New(win, view.Options{
			Options: protocol.Options{
				URL: "https://ekesti.dev",
			},
		})
		if err != nil {
			log.Printf("webview init: %v", err)
			return
		}
		wvState.Set(v)
	})

	if err := etch.App.Run(); err != nil {
		log.Fatal(err)
	}
}
