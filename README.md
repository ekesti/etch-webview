## ekesti.dev/etch-webview

A pure-Go (`CGO_ENABLED=0`), strictly layered system WebView library for [Etch](https://ekesti.dev/etch).

### Features

- **Zero CGo across every desktop target** (`darwin/arm64`, `darwin/amd64`, `windows/amd64`, `windows/arm64`, `linux/amd64`, `linux/arm64`).
- **Native system engines with seamless Etch compositing:**
  - **macOS (`WKWebView`)** — Embedded under Etch's surface via `ui.NativeView` so Etch popovers, menus, dialogs, and rounded borders composite directly over live web content.
  - **Windows (`Edge WebView2`)** — DirectComposition visual hosting via `ui.NativeView` with zero bundled `WebView2Loader.dll` (direct EdgeUpdate runtime discovery).
  - **Linux (`WPE WebKit`)** — Offscreen DMA-BUF zero-copy `ui.Texture` rendering with automatic premultiplied CPU pixel fallback (`ui.Image`), narrow-scope updates, and full pointer/scroll/keyboard/cursor forwarding.
- **In-process custom URI schemes** (`app://`) served directly from any Go `http.Handler` (including `embed.FS`) off the OS main thread with MIME detection, byte-range support, and panic recovery — no local TCP port required.
- **Secret-authenticated bidirectional JS ↔ Go bridge** (`bridge.BindFunc`, `bridge.Invoke`, `bridge.Emit`, `bridge.OnEvent`) with per-view 128-bit cryptographic framing, constant-time validation, and RFC 6454 origin enforcement.
- **Headless testing first** — Full `ui/uitest` support for fallback slots, mock native views, and mock texture backends.

### Packages

- `protocol` — Platform-agnostic WebView options, callbacks, CSS color parser (`light-dark()`), RFC 6454 origin matching, off-main-thread custom URI scheme HTTP runner, JS evaluation helpers, and the `Page` interface (Go stdlib only).
- `bridge` — Embedded `bridge.js` bootstrap and concurrency-safe bidirectional JS ↔ Go RPC/event bridge (`protocol` + stdlib only).
- `engine` — Platform backend registry (`Probe`, `New`, `NewHeadless`), `Backend`, and optional `TextureBackend` / `TextureFrame` contracts (`WKWebView`, `WebView2`, `WPEWebKit`).
- `view` — Ergonomic `WebView` controller (`io.Closer` for `ui.Use`) and `view.Render` Etch component supporting `ui.NativeView`, zero-copy `ui.Texture`, in-place `ui.Image` updates, input forwarding, and `Fallback` UI.

### Install

```bash
go get ekesti.dev/etch-webview
```

### Quick Start

```go
v, err := view.New(win, view.Options{
	Options: protocol.Options{
		URL:             "app://localhost/index.html",
		Transparent:     true,
		DevTools:        true,
		TrustedOrigins:  []string{"app://localhost"},
		Schemes: []protocol.SchemeHandler{
			{Scheme: "app", Handler: http.FileServer(http.FS(assets))},
		},
	},
})
if err != nil {
	log.Fatal(err)
}
defer v.Close()

bridge.BindFunc(v.Bridge(), "greet", func(ctx context.Context, name string) (string, error) {
	return "Hello, " + name, nil
})
```

Mount inside any Etch UI tree:

```go
view.Render(c, wv, view.RenderOptions{
	Fallback: func(c *ui.Ctx) {
		ui.Text(c, "System WebView unavailable")
	},
}).Fill().Radius(12).Clip(ui.ClipRounded)
```

### Examples

- `go run ./examples/basic` — Navigation toolbar, zoom controls, DevTools toggle, rounded WebView frame, and runtime probe fallback.
- `go run ./examples/app-bridge` — Custom secure `app://` `embed.FS` scheme, transparent surface compositing, typed Go ↔ JS RPC (`BindFunc`, `Invoke`, `Emit`, `OnEvent`), PNG snapshots, and an Etch Portal popover overlaying the live WebView.

### Verification

```bash
CGO_ENABLED=0 go build ./...
CGO_ENABLED=0 go vet ./...
CGO_ENABLED=0 go test -count=1 ./...
CGO_ENABLED=1 go test -race -count=1 ./...
```
