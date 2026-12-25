// Package etchwebview is the root module documentation package for
// ekesti.dev/etch-webview, a strictly layered, pure-Go (CGO_ENABLED=0) system
// WebView library for Etch.
//
// Packages:
//   - protocol: platform-agnostic WebView options, callbacks, CSS color parsing,
//     RFC 6454 origin matching, custom URI scheme serving, and the Page contract.
//   - bridge: secret-authenticated bidirectional JS <-> Go RPC and event bridge.
//   - engine: OS-specific system WebView engines (WKWebView, WebView2, WPE WebKit).
//   - view: Etch UI WebView component mounting native views or external textures
//     with input forwarding and fallback slots.
package etchwebview
