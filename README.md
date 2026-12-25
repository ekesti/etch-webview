## ekesti.dev/etch-webview

A pure-Go (`CGO_ENABLED=0`), headless-first system WebView package for [Etch](https://ekesti.dev/etch).

### Packages

- `protocol` — Platform-agnostic WebView options, lifecycle/navigation callbacks, custom URI scheme (`http.Handler`) types, runtime probes, and backend interfaces.
- `bridge` — Secret-authenticated bidirectional JS ↔ Go RPC and event bridge with origin trust enforcement and context-aware async calls.
- `engine` — Platform backend registry and zero-CGo system engine adapters (`WKWebView` on macOS, Edge `WebView2` via DirectComposition on Windows, and `WPE WebKit` via DMA-BUF external textures on Linux Wayland).
- `view` — Etch `WebView` component mounting native views (`ui.NativeView`) or zero-copy textures (`ui.Texture`) with customizable fallback UI and `ui/uitest` support.

### Install

```bash
go get ekesti.dev/etch-webview
```

### Verification

```bash
CGO_ENABLED=0 go build ./...
CGO_ENABLED=0 go vet ./...
CGO_ENABLED=0 go test -count=1 ./...
CGO_ENABLED=1 go test -race -count=1 ./...
```

### Examples

- `go run ./examples/basic`
