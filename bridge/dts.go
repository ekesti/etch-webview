package bridge

import _ "embed"

// BridgeDTS contains the static TypeScript ambient declaration file matching
// bridge.js (EtchWebViewBridge and Window.__etchWebView). Frontends using raw
// bridge calls or generated bindings with OmitAmbient can write or copy this
// declaration directly into their TypeScript project.
//
//go:embed bridge.d.ts
var BridgeDTS string
