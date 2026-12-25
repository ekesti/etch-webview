package main

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"sync/atomic"
	"time"

	"ekesti.dev/etch"
	"ekesti.dev/etch/sys/input"
	"ekesti.dev/etch/ui"

	"ekesti.dev/etch-webview/bridge"
	"ekesti.dev/etch-webview/engine"
	"ekesti.dev/etch-webview/protocol"
	"ekesti.dev/etch-webview/view"
)

//go:embed web/*
var webAssets embed.FS

type greetReq struct {
	Name string `json:"name"`
}

type greetResp struct {
	Message string `json:"message"`
	Engine  string `json:"engine"`
}

type incReq struct {
	Delta int64 `json:"delta"`
}

type incResp struct {
	Value int64 `json:"value"`
}

type pingResp struct {
	OK    bool   `json:"ok"`
	Count int    `json:"count"`
	Title string `json:"title"`
}

type telemetryEvent struct {
	Action string `json:"action"`
	At     int64  `json:"at"`
}

func main() {
	etch.App.SetName("Etch WebView App Bridge")

	subFS, err := fs.Sub(webAssets, "web")
	if err != nil {
		log.Fatal(err)
	}
	info := engine.Probe()

	var counter atomic.Int64
	wvState := ui.NewState[*view.WebView](nil)
	statusState := ui.NewState("Starting app://localhost…")
	popoverOpen := ui.NewState(false)
	accentIndex := ui.NewState(0)
	accents := []string{"#38bdf8", "#a78bfa", "#34d399", "#fb7185"}

	var popoverBtnRef ui.Ref

	toolbarBtn := func(c *ui.Ctx, label string, primary bool, onClick func()) ui.Node {
		bg := ui.Hex(0x1e293b)
		fg := ui.Hex(0xe2e8f0)
		if primary {
			bg = ui.Hex(0x0284c7)
			fg = ui.Hex(0xf8fafc)
		}
		return ui.Box(c).
			PadXY(10, 6).
			Radius(6).
			Bg(bg).
			Cursor(input.CursorPointer).
			OnClick(func(*ui.InputEvent) { onClick() }).
			Body(func() {
				ui.Text(c, label).Fg(fg).FontSize(13)
			})
	}

	root := ui.New(func(c *ui.Ctx) {
		wv := wvState.Get(c)
		status := statusState.Get(c)
		showPopover := popoverOpen.Get(c)

		// Vivid Etch backdrop shows directly through transparent regions of the WebView!
		ui.Col(c).Fill().Bg(ui.Hex(0x0b1120)).Body(func() {
			ui.Row(c).
				W(ui.Fill).
				PadXY(14, 10).
				Gap(8).
				Align(ui.AlignStart, ui.AlignCenter).
				Bg(ui.Hex(0x0f172a)).
				Border(ui.Border{Width: 1, Color: ui.Hex(0x1e293b)}).
				Body(func() {
					toolbarBtn(c, "Reload", false, func() {
						if wv != nil {
							_ = wv.Reload(true)
						}
					})
					toolbarBtn(c, "Ping JS", true, func() {
						if wv == nil || wv.Bridge() == nil {
							return
						}
						go func() {
							ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
							defer cancel()
							resp, err := bridge.Invoke[pingResp](ctx, wv.Bridge(), "ping", map[string]string{
								"note": "hello from Etch toolbar",
							})
							if err != nil {
								statusState.Set("Ping JS error: " + err.Error())
								return
							}
							statusState.Set(fmt.Sprintf("JS ping #%d (%s)", resp.Count, resp.Title))
						}()
					})
					toolbarBtn(c, "Cycle Accent", false, func() {
						if wv == nil || wv.Bridge() == nil {
							return
						}
						next := (accentIndex.Peek() + 1) % len(accents)
						accentIndex.Set(next)
						color := accents[next]
						if err := wv.Bridge().Emit("accent", map[string]string{"color": color}); err != nil {
							statusState.Set("Emit error: " + err.Error())
							return
						}
						statusState.Set("Emitted accent " + color)
					})
					toolbarBtn(c, "Snapshot", false, func() {
						if wv == nil {
							return
						}
						go func() {
							ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
							defer cancel()
							pngBytes, err := wv.CapturePNG(ctx)
							if err != nil {
								statusState.Set("CapturePNG: " + err.Error())
								return
							}
							statusState.Set(fmt.Sprintf("Captured %d-byte PNG", len(pngBytes)))
						}()
					})
					toolbarBtn(c, "Overlay Popover", false, func() {
						popoverOpen.Set(!popoverOpen.Peek())
					}).Ref(&popoverBtnRef)

					ui.Box(c).W(ui.Fill)
					ui.Text(c, status).Fg(ui.Hex(0x94a3b8)).FontSize(12)
				})

			// Layered Etch surface behind a transparent WebView.
			ui.Box(c).Fill().Bg(ui.Hex(0x13203a)).PadAll(12).Body(func() {
				view.Render(c, wv, view.RenderOptions{
					Fallback: func(c *ui.Ctx) {
						ui.Col(c).Fill().Align(ui.AlignCenter, ui.AlignCenter).Gap(8).Body(func() {
							ui.Text(c, fmt.Sprintf("App Bridge Demo (%s · %s)", info.Engine, info.InlineMode)).
								Fg(ui.Hex(0xf8fafc)).FontSize(16)
							if info.InstallHint != "" {
								ui.Text(c, info.InstallHint).Fg(ui.Hex(0x94a3b8)).FontSize(13)
							}
						})
					},
				}).Fill().Radius(14).Clip(ui.ClipRounded).Border(ui.Border{Width: 1, Color: ui.Hex(0x334155)})
			})

			// Etch Portal popover compositing directly OVER the live WebView!
			if showPopover {
				ui.Col(c).
					Pos(240, 56).
					W(ui.Px(280)).
					PadAll(16).
					Gap(10).
					Radius(12).
					Bg(ui.Hex(0x1e293b)).
					Border(ui.Border{Width: 1, Color: ui.Hex(0x38bdf8)}).
					Portal(ui.PortalOpts{
						DismissOnOutside: true,
						DismissOnEscape:  true,
						OnDismiss:        func(ui.DismissReason) { popoverOpen.Set(false) },
					}).
					Body(func() {
						ui.Text(c, "Etch Overlay Popover").Fg(ui.Hex(0xf8fafc)).FontSize(15)
						ui.Text(c, "This native Etch Portal renders seamlessly above the live system WebView and captures clicks cleanly.").
							Fg(ui.Hex(0xcbd5e1)).FontSize(13)
						ui.Row(c).Gap(8).Body(func() {
							toolbarBtn(c, "DevTools", false, func() {
								if wv != nil {
									_ = wv.OpenDevTools()
								}
								popoverOpen.Set(false)
							})
							toolbarBtn(c, "Close", true, func() {
								popoverOpen.Set(false)
							})
						})
					})
			}
		})
	})

	etch.App.WhenReady(func() {
		win, err := etch.NewWindow(etch.WindowOptions{
			Title:           "Etch WebView App Bridge",
			Width:           1040,
			Height:          720,
			BackgroundColor: "#0b1120",
			Content:         root.Content(),
		})
		if err != nil {
			log.Fatal(err)
		}

		v, err := view.New(win, view.Options{
			Options: protocol.Options{
				URL:            "app://localhost/index.html",
				Transparent:    true,
				DevTools:       true,
				TrustedOrigins: []string{"app://localhost"},
				Schemes: []protocol.SchemeHandler{
					{
						Scheme:  "app",
						Handler: protocol.WithCSP(protocol.DefaultAppCSP, http.FileServer(http.FS(subFS))),
					},
				},
			},
			Callbacks: protocol.Callbacks{
				OnLoadChanged: func(ev protocol.LoadEvent) {
					if ev.State == protocol.LoadFinished {
						statusState.Set("Loaded " + ev.URL)
					} else if ev.State == protocol.LoadFailed && ev.Err != nil {
						statusState.Set("Load failed: " + ev.Err.Error())
					}
				},
			},
			InitBridge: func(br *bridge.Bridge) {
				bridge.BindFunc(br, "greet", func(_ context.Context, req greetReq) (greetResp, error) {
					name := req.Name
					if name == "" {
						name = "World"
					}
					statusState.Set("Handled greet(" + name + ")")
					return greetResp{
						Message: "Hello, " + name + " from Go!",
						Engine:  info.Engine,
					}, nil
				})
				bridge.BindFunc(br, "increment", func(_ context.Context, req incReq) (incResp, error) {
					delta := req.Delta
					if delta == 0 {
						delta = 1
					}
					next := counter.Add(delta)
					statusState.Set(fmt.Sprintf("Counter updated to %d", next))
					return incResp{Value: next}, nil
				})
				bridge.OnEvent(br, "telemetry", func(_ context.Context, ev telemetryEvent) {
					statusState.Set(fmt.Sprintf("JS event: %s", ev.Action))
				})
			},
		})
		if err != nil {
			statusState.Set("WebView unavailable: " + err.Error())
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
