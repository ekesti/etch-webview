package main

import "context"

//go:generate go run ekesti.dev/etch-webview/cmd/etch-webview-gen -dir . -go contract_webview_gen.go -ts web/bridge.generated.ts

// AccentColor enumerates the preset theme accent colors pushed from the Go host.
type AccentColor string

const (
	AccentColorSky     AccentColor = "#38bdf8"
	AccentColorViolet  AccentColor = "#a78bfa"
	AccentColorEmerald AccentColor = "#34d399"
	AccentColorRose    AccentColor = "#fb7185"
)

// GreetReq requests a greeting message from the Go host.
type GreetReq struct {
	Name string `json:"name"`
}

// GreetResp returns the host greeting and active WebView engine name.
type GreetResp struct {
	Message string `json:"message"`
	Engine  string `json:"engine"`
}

// IncReq requests incrementing the host counter by Delta.
type IncReq struct {
	Delta int64 `json:"delta"`
}

// IncResp returns the updated host counter value.
type IncResp struct {
	Value int64 `json:"value"`
}

// PingReq is sent from Go when invoking the page's ping handler.
type PingReq struct {
	Note string `json:"note"`
}

// PingResp is returned by the page's ping handler.
type PingResp struct {
	OK    bool   `json:"ok"`
	Count int    `json:"count"`
	Title string `json:"title"`
}

// AccentEvent carries a theme accent color update from Go to the page.
type AccentEvent struct {
	Color AccentColor `json:"color"`
}

// TelemetryEvent reports a frontend interaction event to the Go host.
type TelemetryEvent struct {
	Action string `json:"action"`
	At     int64  `json:"at"`
}

// AppHost defines JS -> Go RPC methods exposed by the Etch host.
//
//webview:host name=AppBridge
type AppHost interface {
	// Greet returns a personalized greeting along with the active engine name.
	Greet(ctx context.Context, req GreetReq) (GreetResp, error)
	// Increment adds req.Delta to the host counter and returns the new total.
	Increment(ctx context.Context, req IncReq) (IncResp, error)
}

// AppClient defines Go -> JS RPC methods handled by the web frontend.
//
//webview:client
type AppClient interface {
	// Ping checks page responsiveness and returns the page title and ping count.
	Ping(ctx context.Context, req PingReq) (PingResp, error)
}

// AppEvents defines Go -> JS events pushed from the Etch host.
//
//webview:events
type AppEvents interface {
	// Accent updates the active frontend CSS accent color.
	Accent(ev AccentEvent) error
}

// AppClientEvents defines JS -> Go events emitted by the web frontend.
//
//webview:client-events
type AppClientEvents interface {
	// Telemetry records a frontend interaction event in the Go host.
	Telemetry(ctx context.Context, ev TelemetryEvent)
}
