package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const fullFixtureContractGo = `package fixture

import (
	"context"
	"encoding/json"
	"time"
)

// UserID uniquely identifies a user.
type UserID string

// AliasUserID is a Go type alias unwrapped identically in AST and reflection.
type AliasUserID = UserID

// Theme selects the UI color palette.
type Theme string

const (
	// ThemeLight uses a bright surface palette.
	ThemeLight Theme = "light"
	// ThemeDark uses a low-glare dark palette.
	ThemeDark Theme = "dark"
)

// Priority ranks background jobs.
type Priority int

const (
	PriorityLow Priority = iota
	PriorityNormal
	PriorityHigh
)

// StandaloneCode is explicitly included via //webview:enum even when unreferenced.
//
//webview:enum
type StandaloneCode string

const (
	StandaloneCodeOK   StandaloneCode = "ok"
	StandaloneCodeFail StandaloneCode = "fail"
)

// AuditMeta provides embedded timestamp fields.
type AuditMeta struct {
	// CreatedAt is the RFC3339 creation time.
	CreatedAt time.Time ` + "`json:\"createdAt\"`" + `
	// Shadowed is overridden by User.Shadowed.
	Shadowed string ` + "`json:\"shadowed\"`" + `
}

// OptionalMeta is pointer-embedded so promoted fields become optional.
type OptionalMeta struct {
	TraceID string ` + "`json:\"traceId\"`" + `
}

// Node demonstrates recursive structs.
type Node struct {
	Label    string  ` + "`json:\"label\"`" + `
	Next     *Node   ` + "`json:\"next,omitempty\"`" + `
	Children []*Node ` + "`json:\"children,omitempty\"`" + `
}

// Page demonstrates generic struct instantiation.
type Page[T any] struct {
	Items []T ` + "`json:\"items\"`" + `
	Total int ` + "`json:\"total\"`" + `
}

// UserProfile exercises nested/embedded structs, tags, enums, maps, pointers, and stdlib types.
type UserProfile struct {
	AuditMeta
	*OptionalMeta
	// ID is the user's identifier.
	ID          AliasUserID       ` + "`json:\"id\"`" + `
	Shadowed    int               ` + "`json:\"shadowed\"`" + `
	Nickname    *string           ` + "`json:\"nickname,omitempty\"`" + `
	CountStr    int64             ` + "`json:\"countStr,string\"`" + `
	OptNumStr   *int              ` + "`json:\"optNumStr,string,omitempty\"`" + `
	Secret      string            ` + "`json:\"-\"`" + `
	DashKey     string            ` + "`json:\"-,\"" + "`" + `
	Avatar      []byte            ` + "`json:\"avatar,omitempty\"`" + `
	RawMeta     json.RawMessage   ` + "`json:\"rawMeta,omitempty\"`" + `
	Timeout     time.Duration     ` + "`json:\"timeout\"`" + `
	Theme       Theme             ` + "`json:\"theme\"`" + `
	Priority    Priority          ` + "`json:\"priority\"`" + `
	ThemeCounts map[Theme]int     ` + "`json:\"themeCounts\"`" + `
	Labels      map[string]string ` + "`json:\"labels\"`" + `
	Tree        *Node             ` + "`json:\"tree,omitempty\"`" + `
	Extra       any               ` + "`json:\"extra,omitempty\"`" + `
	unexported  string
}

type GetUserReq struct {
	ID UserID ` + "`json:\"id\"`" + `
}

type NotifyReq struct {
	Message string ` + "`json:\"message\"`" + `
}

type PingReq struct {
	Note string ` + "`json:\"note\"`" + `
}

type PingResp struct {
	OK    bool   ` + "`json:\"ok\"`" + `
	Count int    ` + "`json:\"count\"`" + `
}

type ThemeChangedEvent struct {
	Theme Theme ` + "`json:\"theme\"`" + `
}

type TelemetryEvent struct {
	Action string ` + "`json:\"action\"`" + `
}

// DemoHost exposes JS -> Go RPC methods with all 4 supported signatures.
//
//webview:host prefix=demo. name=FullDemoBridge
type DemoHost interface {
	// GetUserID fetches a single user profile.
	GetUserID(ctx context.Context, req GetUserReq) (UserProfile, error)
	// ListUsers returns a paginated list of users without request payload.
	ListUsers(ctx context.Context) (Page[UserProfile], error)
	// Notify delivers a one-way notification with no response payload.
	Notify(ctx context.Context, req NotifyReq) error
	// Reset clears state with neither request nor response payload.
	//webview:name resetAll
	Reset(ctx context.Context) error
}

// DemoClient exposes Go -> JS RPC methods with all 4 supported signatures.
//
//webview:client prefix=client.
type DemoClient interface {
	// Ping invokes JS with payload and receives a structured response.
	Ping(ctx context.Context, req PingReq) (PingResp, error)
	// GetTitle fetches the page title without request payload.
	GetTitle(ctx context.Context) (string, error)
	// ShowToast sends a toast message with error-only response.
	ShowToast(ctx context.Context, req NotifyReq) error
	// Focus requests page focus without request or response payload.
	Focus(ctx context.Context) error
}

// DemoEvents pushes Go -> JS events (both error-returning and void-returning methods).
//
//webview:events prefix=ev.
type DemoEvents interface {
	// ThemeChanged notifies JS of a theme switch.
	ThemeChanged(ev ThemeChangedEvent) error
	// Heartbeat emits an empty event returning error.
	Heartbeat() error
	// Banner emits a payload without returning error.
	Banner(req NotifyReq)
	// ReloadRequested emits an empty event without returning error.
	//webview:name reloadNow
	ReloadRequested()
}

// DemoClientEvents receives JS -> Go events (with and without payload).
//
//webview:client-events
type DemoClientEvents interface {
	// Telemetry records a structured client event.
	Telemetry(ctx context.Context, ev TelemetryEvent)
	// Ready fires when the frontend finishes bootstrapping.
	Ready(ctx context.Context)
}
`

const runtimeHarnessTestGo = `package fixture

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"ekesti.dev/etch-webview/bridge"
	"ekesti.dev/etch-webview/bridge/tsgen"
	"ekesti.dev/etch-webview/protocol"
)

type hostImpl struct {
	notified string
	resets   int
}

func (h *hostImpl) GetUserID(_ context.Context, req GetUserReq) (UserProfile, error) {
	return UserProfile{
		AuditMeta: AuditMeta{CreatedAt: time.Unix(0, 0).UTC(), Shadowed: "ignored"},
		ID:        req.ID,
		Shadowed:  42,
		CountStr:  99,
		Theme:     ThemeDark,
		Priority:  PriorityHigh,
	}, nil
}

func (h *hostImpl) ListUsers(_ context.Context) (Page[UserProfile], error) {
	return Page[UserProfile]{Items: []UserProfile{{ID: "u1"}}, Total: 1}, nil
}

func (h *hostImpl) Notify(_ context.Context, req NotifyReq) error {
	h.notified = req.Message
	return nil
}

func (h *hostImpl) Reset(_ context.Context) error {
	h.resets++
	return nil
}

type clientEventsImpl struct {
	actions []string
	ready   int
}

func (c *clientEventsImpl) Telemetry(_ context.Context, ev TelemetryEvent) {
	c.actions = append(c.actions, ev.Action)
}

func (c *clientEventsImpl) Ready(_ context.Context) {
	c.ready++
}

func TestGeneratedRuntimeAndParity(t *testing.T) {
	var mu sync.Mutex
	var sent []string
	var b *bridge.Bridge
	var err error

	b, err = bridge.New(bridge.Config{
		TrustedOrigins: []string{"app://localhost"},
		SendJS: func(js string) error {
			mu.Lock()
			sent = append(sent, js)
			mu.Unlock()
			start := strings.Index(js, "receive(")
			end := strings.LastIndex(js, ");")
			if start >= 0 && end > start {
				var env struct {
					Type   string          ` + "`json:\"t\"`" + `
					ID     uint64          ` + "`json:\"id\"`" + `
					Method string          ` + "`json:\"m\"`" + `
					Params json.RawMessage ` + "`json:\"p\"`" + `
				}
				if json.Unmarshal([]byte(js[start+len("receive("):end]), &env) == nil && env.Type == "call" {
					go func() {
						var res any
						switch env.Method {
						case "client.ping":
							res = PingResp{OK: true, Count: 3}
						case "client.getTitle":
							res = "Demo Title"
						case "client.showToast", "client.focus":
							res = nil
						}
						reply, _ := json.Marshal(map[string]any{
							"t":  "reply",
							"id": env.ID,
							"ok": true,
							"r":  res,
						})
						_ = b.HandleRawMessage(context.Background(), protocol.MessageEvent{
							Origin: "app://localhost",
							Body:   b.Secret() + ":" + string(reply),
						})
					}()
				}
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("bridge.New: %v", err)
	}
	defer b.Close()

	// 1. Bind generated host handlers and call all 4 method shapes.
	host := &hostImpl{}
	BindDemoHost(b, host)

	dispatch := func(body string) {
		t.Helper()
		if err := b.HandleRawMessage(context.Background(), protocol.MessageEvent{
			Origin: "app://localhost",
			Body:   b.Secret() + ":" + body,
		}); err != nil {
			t.Fatalf("HandleRawMessage(%s): %v", body, err)
		}
	}

	dispatch(` + "`" + `{"t":"call","id":1,"m":"demo.getUserID","p":{"id":"u-7"}}` + "`" + `)
	dispatch(` + "`" + `{"t":"call","id":2,"m":"demo.listUsers","p":null}` + "`" + `)
	dispatch(` + "`" + `{"t":"call","id":3,"m":"demo.notify","p":{"message":"hi"}}` + "`" + `)
	dispatch(` + "`" + `{"t":"call","id":4,"m":"resetAll","p":null}` + "`" + `)

	if host.notified != "hi" || host.resets != 1 {
		t.Fatalf("host state = %+v, want notified=hi resets=1", host)
	}

	// 2. Call all 4 Go -> JS client proxy methods.
	client := NewDemoClient(b)
	pingResp, err := client.Ping(context.Background(), PingReq{Note: "yo"})
	if err != nil || !pingResp.OK || pingResp.Count != 3 {
		t.Fatalf("Ping = (%+v, %v)", pingResp, err)
	}
	title, err := client.GetTitle(context.Background())
	if err != nil || title != "Demo Title" {
		t.Fatalf("GetTitle = (%q, %v)", title, err)
	}
	if err := client.ShowToast(context.Background(), NotifyReq{Message: "saved"}); err != nil {
		t.Fatalf("ShowToast: %v", err)
	}
	if err := client.Focus(context.Background()); err != nil {
		t.Fatalf("Focus: %v", err)
	}

	// 3. Emit all 4 Go -> JS host event shapes.
	events := NewDemoEvents(b)
	if err := events.ThemeChanged(ThemeChangedEvent{Theme: ThemeDark}); err != nil {
		t.Fatalf("ThemeChanged: %v", err)
	}
	if err := events.Heartbeat(); err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}
	events.Banner(NotifyReq{Message: "hello"})
	events.ReloadRequested()

	// 4. Bind JS -> Go client events and verify unsubscribe.
	cev := &clientEventsImpl{}
	unsub := BindDemoClientEvents(b, cev)
	dispatch(` + "`" + `{"t":"event","n":"telemetry","p":{"action":"click"}}` + "`" + `)
	dispatch(` + "`" + `{"t":"event","n":"ready","p":null}` + "`" + `)
	unsub()
	dispatch(` + "`" + `{"t":"event","n":"telemetry","p":{"action":"after-unsub"}}` + "`" + `)
	dispatch(` + "`" + `{"t":"event","n":"ready","p":null}` + "`" + `)

	if len(cev.actions) != 1 || cev.actions[0] != "click" || cev.ready != 1 {
		t.Fatalf("client events = %+v, want actions=[click] ready=1", cev)
	}

	// 5. Assert byte-for-byte parity between Option 1 (AST -> EmitTS) and
	// Option 2 (generated FullDemoBridgeContract() -> tsgen.GenerateFromContract).
	astTS, err := os.ReadFile("bridge.generated.ts")
	if err != nil {
		t.Fatalf("read bridge.generated.ts: %v", err)
	}
	contract := FullDemoBridgeContract()
	if err := contract.Validate(); err != nil {
		t.Fatalf("FullDemoBridgeContract().Validate(): %v", err)
	}
	reflectTS, err := tsgen.GenerateFromContract(contract, tsgen.Options{})
	if err != nil {
		t.Fatalf("GenerateFromContract: %v", err)
	}
	if !bytes.Equal(astTS, reflectTS) {
		t.Fatalf("Option 1 (AST) and Option 2 (reflection) TS output differ!\n--- AST ---\n%s\n--- REFLECT ---\n%s", astTS, reflectTS)
	}
}
`

func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	root := filepath.Clean(filepath.Join(wd, "..", ".."))
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("locate repo root from %s: %v", wd, err)
	}
	return root
}

func writeFixtureModule(t *testing.T, root string, contractSrc string) string {
	t.Helper()
	dir := t.TempDir()
	goMod := fmt.Sprintf("module example.com/fixture\n\ngo 1.24\n\nrequire ekesti.dev/etch-webview v0.0.0\n\nreplace ekesti.dev/etch-webview => %s\n", filepath.ToSlash(root))
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if goSum, err := os.ReadFile(filepath.Join(root, "go.sum")); err == nil {
		_ = os.WriteFile(filepath.Join(dir, "go.sum"), goSum, 0o644)
	}
	if err := os.WriteFile(filepath.Join(dir, "contract.go"), []byte(contractSrc), 0o644); err != nil {
		t.Fatalf("write contract.go: %v", err)
	}
	return dir
}

func TestEndToEndGenerateCompileRuntimeParityAndTSC(t *testing.T) {
	root := repoRoot(t)
	dir := writeFixtureModule(t, root, fullFixtureContractGo)

	goOut := filepath.Join(dir, "contract_webview_gen.go")
	tsOut := filepath.Join(dir, "bridge.generated.ts")

	var stdout, stderr bytes.Buffer
	if err := run([]string{"-dir", dir, "-go", goOut, "-ts", tsOut}, &stdout, &stderr); err != nil {
		t.Fatalf("run generate: %v\nstderr: %s", err, stderr.String())
	}

	// Verify -check passes when up to date.
	if err := run([]string{"-dir", dir, "-go", goOut, "-ts", tsOut, "-check"}, &stdout, &stderr); err != nil {
		t.Fatalf("run -check on clean output: %v", err)
	}

	// Verify idempotency: running again while contract_webview_gen.go exists produces identical output.
	goBefore, err := os.ReadFile(goOut)
	if err != nil {
		t.Fatalf("read goOut: %v", err)
	}
	tsBefore, err := os.ReadFile(tsOut)
	if err != nil {
		t.Fatalf("read tsOut: %v", err)
	}
	if err := run([]string{"-dir", dir, "-go", goOut, "-ts", tsOut}, &stdout, &stderr); err != nil {
		t.Fatalf("second run generate: %v", err)
	}
	goAfter, _ := os.ReadFile(goOut)
	tsAfter, _ := os.ReadFile(tsOut)
	if !bytes.Equal(goBefore, goAfter) || !bytes.Equal(tsBefore, tsAfter) {
		t.Fatal("generator output is not idempotent across repeated runs")
	}

	// Sanity-check key generated TS snippets.
	tsText := string(tsBefore)
	for _, want := range []string{
		"export const Theme = {",
		`  Light: "light",`,
		`  Dark: "dark",`,
		"export const Priority = {",
		"  Low: 0,",
		"  High: 2,",
		"export const StandaloneCode = {",
		"export type UserID = string;",
		"export interface Page_UserProfile {",
		"  createdAt: string;",
		"  traceId?: string;",
		"  shadowed: number;",
		"  countStr: string;",
		"  optNumStr?: string | null;",
		`  "-": string;`,
		"  avatar?: string;",
		"  rawMeta?: unknown;",
		"  timeout: number;",
		"  themeCounts: Partial<Record<Theme, number>>;",
		"  demoGetUserID(req: GetUserReq, opts?: CallOptions): Promise<UserProfile>;",
		"  demoListUsers(opts?: CallOptions): Promise<Page_UserProfile>;",
		"  demoNotify(req: NotifyReq, opts?: CallOptions): Promise<void>;",
		"  resetAll(opts?: CallOptions): Promise<void>;",
		"  onEvThemeChanged(fn: (payload: ThemeChangedEvent) => void): () => void;",
		"  onEvHeartbeat(fn: () => void): () => void;",
		"  onEvBanner(fn: (payload: NotifyReq) => void): () => void;",
		"  onReloadNow(fn: () => void): () => void;",
		"  emitTelemetry(payload: TelemetryEvent): void;",
		"  emitReady(): void;",
		"  handleClientPing(fn: (req: PingReq) => PingResp | Promise<PingResp>): () => void;",
		"  handleClientGetTitle(fn: () => string | Promise<string>): () => void;",
		"  handleClientShowToast(fn: (req: NotifyReq) => void | Promise<void>): () => void;",
		"  handleClientFocus(fn: () => void | Promise<void>): () => void;",
		"export function createFullDemoBridge(bridge?: EtchWebViewBridge): FullDemoBridge {",
	} {
		if !strings.Contains(tsText, want) {
			t.Errorf("generated TS missing %q\n--- TS ---\n%s", want, tsText)
		}
	}
	if strings.Contains(tsText, "Secret") || strings.Contains(tsText, "unexported") {
		t.Errorf("generated TS leaked omitted or unexported field:\n%s", tsText)
	}

	// Compile & run the generated Go bindings + live bridge + Option 1 == Option 2 parity assertion!
	if err := os.WriteFile(filepath.Join(dir, "runtime_test.go"), []byte(runtimeHarnessTestGo), 0o644); err != nil {
		t.Fatalf("write runtime_test.go: %v", err)
	}
	cmd := exec.Command("go", "test", "-mod=mod", "-v", "-count=1", ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOPROXY=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generated fixture go test failed: %v\n%s\n--- generated Go ---\n%s", err, string(out), string(goBefore))
	}

	// Verify strict TypeScript compilation with tsc if available.
	if tsc := findTSC(); tsc != "" {
		runStrictTSC(t, tsc, dir, tsOut)
	}
}

func TestCheckModeDetectsDrift(t *testing.T) {
	root := repoRoot(t)
	dir := writeFixtureModule(t, root, `package drift

import "context"

//webview:host
type DriftHost interface {
	Ping(ctx context.Context) error
}
`)
	goOut := filepath.Join(dir, "drift_webview_gen.go")
	tsOut := filepath.Join(dir, "drift.ts")

	var stdout, stderr bytes.Buffer
	// Missing files must fail -check.
	if err := run([]string{"-dir", dir, "-go", goOut, "-ts", tsOut, "-check"}, &stdout, &stderr); err == nil {
		t.Fatal("-check succeeded when output files were missing")
	}

	// Generate cleanly, then -check passes.
	if err := run([]string{"-dir", dir, "-go", goOut, "-ts", tsOut}, &stdout, &stderr); err != nil {
		t.Fatalf("generate: %v", err)
	}
	if err := run([]string{"-dir", dir, "-go", goOut, "-ts", tsOut, "-check"}, &stdout, &stderr); err != nil {
		t.Fatalf("-check after generate: %v", err)
	}

	// Tamper TS file -> -check must fail.
	tsOrig, _ := os.ReadFile(tsOut)
	if err := os.WriteFile(tsOut, append(tsOrig, []byte("\n// stale\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"-dir", dir, "-go", goOut, "-ts", tsOut, "-check"}, &stdout, &stderr); err == nil || !strings.Contains(err.Error(), "TypeScript bindings drift") {
		t.Fatalf("-check on stale TS err = %v, want TypeScript bindings drift", err)
	}

	// Restore TS, tamper Go file -> -check must fail.
	_ = os.WriteFile(tsOut, tsOrig, 0o644)
	goOrig, _ := os.ReadFile(goOut)
	if err := os.WriteFile(goOut, append(goOrig, []byte("\n// stale\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"-dir", dir, "-go", goOut, "-ts", tsOut, "-check"}, &stdout, &stderr); err == nil || !strings.Contains(err.Error(), "Go bindings drift") {
		t.Fatalf("-check on stale Go err = %v, want Go bindings drift", err)
	}
}

func TestFlagsOverridesAndIncludeAmbientFalse(t *testing.T) {
	root := repoRoot(t)
	dir := writeFixtureModule(t, root, `package custompkg

import "context"

//webview:host
type MiniHost interface {
	Hello(ctx context.Context, name string) (string, error)
}
`)
	goOut := filepath.Join(dir, "out_gen.go")
	tsOut := filepath.Join(dir, "out.ts")

	var stdout, stderr bytes.Buffer
	if err := run([]string{
		"-dir", dir,
		"-go", goOut,
		"-ts", tsOut,
		"-name", "CustomBridge",
		"-pkg", "overridepkg",
		"-include-ambient=false",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("run: %v", err)
	}

	goSrc, _ := os.ReadFile(goOut)
	if !strings.Contains(string(goSrc), "package overridepkg") {
		t.Fatalf("expected package overridepkg in Go output:\n%s", goSrc)
	}
	if !strings.Contains(string(goSrc), "func CustomBridgeContract()") {
		t.Fatalf("expected CustomBridgeContract in Go output:\n%s", goSrc)
	}

	tsSrc, _ := os.ReadFile(tsOut)
	if strings.Contains(string(tsSrc), "declare global") {
		t.Fatalf("expected no declare global when -include-ambient=false:\n%s", tsSrc)
	}
	if !strings.Contains(string(tsSrc), "export interface CustomBridge") {
		t.Fatalf("expected CustomBridge interface in TS output:\n%s", tsSrc)
	}
}

func TestValidationErrors(t *testing.T) {
	root := repoRoot(t)

	cases := []struct {
		name    string
		src     string
		wantErr string
	}{
		{
			name:    "missing directives",
			src:     "package empty\ntype Foo struct{}\n",
			wantErr: "no //webview:",
		},
		{
			name:    "host directive on non-interface",
			src:     "package bad\n//webview:host\ntype NotIface struct{}\n",
			wantErr: "must be placed on an interface type",
		},
		{
			name:    "host method missing context",
			src:     "package bad\n//webview:host\ntype BadHost interface { Greet(name string) (string, error) }\n",
			wantErr: "must have signature (context.Context",
		},
		{
			name:    "host method missing error return",
			src:     "package bad\nimport \"context\"\n//webview:host\ntype BadHost interface { Greet(ctx context.Context) string }\n",
			wantErr: "must return error or (Resp, error)",
		},
		{
			name:    "duplicate wire name",
			src:     "package bad\nimport \"context\"\n//webview:host\ntype DupHost interface {\n\t//webview:name same\n\tA(ctx context.Context) error\n\t//webview:name same\n\tB(ctx context.Context) error\n}\n",
			wantErr: "duplicate host method wire name",
		},
		{
			name:    "events method returning non-error",
			src:     "package bad\n//webview:events\ntype BadEv interface { Ping() string }\n",
			wantErr: "must return nothing or error",
		},
		{
			name:    "client-events returning value",
			src:     "package bad\nimport \"context\"\n//webview:client-events\ntype BadCEv interface { Ping(ctx context.Context) error }\n",
			wantErr: "must not return values",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeFixtureModule(t, root, tc.src)
			var stdout, stderr bytes.Buffer
			err := run([]string{"-dir", dir, "-ts", filepath.Join(dir, "out.ts")}, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func findTSC() string {
	if p := os.Getenv("ETCH_WEBVIEW_TSC"); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	if p, err := exec.LookPath("tsc"); err == nil {
		return p
	}
	const localFallback = "/Users/caelyreth/Craftbench/Ekesti/alias/node_modules/.bin/tsc"
	if _, err := os.Stat(localFallback); err == nil {
		return localFallback
	}
	return ""
}

func runStrictTSC(t *testing.T, tsc, dir, tsFile string) {
	t.Helper()
	cmd := exec.Command(tsc,
		"--noEmit",
		"--strict",
		"--target", "ES2022",
		"--module", "ESNext",
		"--moduleResolution", "bundler",
		"--isolatedModules",
		"--noUnusedLocals",
		"--noUnusedParameters",
		"--exactOptionalPropertyTypes",
		"--lib", "ES2022,DOM",
		tsFile,
	)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("tsc strict check failed: %v\n%s", err, string(out))
	}
}
