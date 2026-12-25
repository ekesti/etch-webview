package main

import (
	"fmt"
	"log"

	"ekesti.dev/etch"
	"ekesti.dev/etch/sys/input"
	"ekesti.dev/etch/ui"

	"ekesti.dev/etch-webview/engine"
	"ekesti.dev/etch-webview/protocol"
	"ekesti.dev/etch-webview/view"
)

func main() {
	etch.App.SetName("Etch WebView Basic")

	info := engine.Probe()
	wvState := ui.NewState[*view.WebView](nil)
	urlState := ui.NewState("https://ekesti.dev")
	titleState := ui.NewState("Etch WebView")
	loadingState := ui.NewState(false)
	zoomState := ui.NewState(1.0)
	errState := ui.NewState("")

	navButton := func(c *ui.Ctx, label string, enabled bool, onClick func()) {
		bg := ui.Hex(0x1e293b)
		fg := ui.Hex(0xe2e8f0)
		if !enabled {
			bg = ui.Hex(0x0f172a)
			fg = ui.Hex(0x475569)
		}
		node := ui.Box(c).
			PadXY(10, 6).
			Radius(6).
			Bg(bg).
			Cursor(input.CursorPointer).
			Body(func() {
				ui.Text(c, label).Fg(fg).FontSize(13)
			})
		if enabled {
			node.OnClick(func(*ui.InputEvent) { onClick() })
		}
	}

	root := ui.New(func(c *ui.Ctx) {
		wv := wvState.Get(c)
		curURL := urlState.Get(c)
		curTitle := titleState.Get(c)
		loading := loadingState.Get(c)
		zoom := zoomState.Get(c)
		errMsg := errState.Get(c)

		ui.Col(c).Fill().Bg(ui.Hex(0x0f172a)).Body(func() {
			// Native Etch navigation toolbar above the embedded WebView.
			ui.Row(c).
				W(ui.Fill).
				PadXY(12, 8).
				Gap(8).
				Align(ui.AlignStart, ui.AlignCenter).
				Bg(ui.Hex(0x111827)).
				Border(ui.Border{Width: 1, Color: ui.Hex(0x1f2937)}).
				Body(func() {
					navButton(c, "Back", wv != nil && wv.CanGoBack(), func() { _ = wv.GoBack() })
					navButton(c, "Forward", wv != nil && wv.CanGoForward(), func() { _ = wv.GoForward() })
					if loading {
						navButton(c, "Stop", wv != nil, func() { _ = wv.StopLoading() })
					} else {
						navButton(c, "Reload", wv != nil, func() { _ = wv.Reload(false) })
					}

					ui.Row(c).
						W(ui.Fill).
						PadXY(10, 6).
						Radius(6).
						Bg(ui.Hex(0x0b1220)).
						Border(ui.Border{Width: 1, Color: ui.Hex(0x1e293b)}).
						Gap(8).
						Align(ui.AlignStart, ui.AlignCenter).
						Body(func() {
							ui.Text(c, curTitle).Fg(ui.Hex(0xf8fafc)).FontSize(13)
							ui.Text(c, curURL).Fg(ui.Hex(0x94a3b8)).FontSize(12)
						})

					navButton(c, "-", wv != nil, func() {
						next := max(zoom-0.1, 0.5)
						if err := wv.SetZoom(next); err == nil {
							zoomState.Set(next)
						}
					})
					ui.Text(c, fmt.Sprintf("%.0f%%", zoom*100)).Fg(ui.Hex(0xcbd5e1)).FontSize(12)
					navButton(c, "+", wv != nil, func() {
						next := min(zoom+0.1, 2.5)
						if err := wv.SetZoom(next); err == nil {
							zoomState.Set(next)
						}
					})
					navButton(c, "DevTools", wv != nil, func() { _ = wv.OpenDevTools() })
				})

			// Embedded system WebView (with rounded frame + graceful fallback).
			ui.Box(c).Fill().PadAll(8).Body(func() {
				view.Render(c, wv, view.RenderOptions{
					Fallback: func(c *ui.Ctx) {
						ui.Col(c).Fill().Align(ui.AlignCenter, ui.AlignCenter).Gap(8).Body(func() {
							ui.Text(c, fmt.Sprintf("System WebView (%s · %s)", info.Engine, info.InlineMode)).
								Fg(ui.Hex(0xf8fafc)).FontSize(16)
							if errMsg != "" {
								ui.Text(c, errMsg).Fg(ui.Hex(0xfca5a5)).FontSize(13)
							}
							if info.InstallHint != "" {
								ui.Text(c, info.InstallHint).Fg(ui.Hex(0x94a3b8)).FontSize(13)
							}
						})
					},
				}).Fill().Radius(10).Clip(ui.ClipRounded).Border(ui.Border{Width: 1, Color: ui.Hex(0x1e293b)})
			})
		})
	})

	etch.App.WhenReady(func() {
		win, err := etch.NewWindow(etch.WindowOptions{
			Title:           "Etch WebView Basic",
			Width:           1040,
			Height:          700,
			BackgroundColor: "#0f172a",
			Content:         root.Content(),
		})
		if err != nil {
			log.Fatal(err)
		}

		v, err := view.New(win, view.Options{
			Options: protocol.Options{
				URL:             "https://ekesti.dev",
				BackgroundColor: "#0f172a",
				DevTools:        true,
			},
			Callbacks: protocol.Callbacks{
				OnTitleChanged: func(title string) {
					if title != "" {
						titleState.Set(title)
					}
				},
				OnURLChanged: func(u string) {
					if u != "" {
						urlState.Set(u)
					}
				},
				OnLoadChanged: func(ev protocol.LoadEvent) {
					loadingState.Set(ev.State == protocol.LoadStarted || ev.State == protocol.LoadCommitted)
					if ev.URL != "" {
						urlState.Set(ev.URL)
					}
				},
			},
		})
		if err != nil {
			errState.Set(err.Error())
			log.Printf("webview init: %v", err)
			return
		}
		win.OnClosed(func() { _ = v.Close() })
		wvState.Set(v)
	})

	if err := etch.App.Run(); err != nil {
		log.Fatal(err)
	}
}
