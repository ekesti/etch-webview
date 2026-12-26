package bridge_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"

	"ekesti.dev/etch-webview/bridge"
	"ekesti.dev/etch-webview/protocol"
)

func TestBridgeDTSEmbedded(t *testing.T) {
	t.Parallel()
	for _, want := range []string{
		"interface EtchWebViewBridge",
		"invoke<Resp = unknown>",
		"emit(name: string, payload?: unknown): void;",
		"on<T = unknown>",
		"once<T = unknown>",
		"handle<Req = unknown, Resp = unknown>",
		"receive(msg: unknown): void;",
		"readonly __etchWebView?: EtchWebViewBridge;",
	} {
		if !strings.Contains(bridge.BridgeDTS, want) {
			t.Errorf("BridgeDTS missing %q", want)
		}
	}
}

func TestContractDescriptorsRoundTrip(t *testing.T) {
	t.Parallel()

	type greetReq struct {
		Name string `json:"name"`
	}
	type greetResp struct {
		Greeting string `json:"greeting"`
	}
	type pingReq struct {
		Note string `json:"note"`
	}
	type pingResp struct {
		OK bool `json:"ok"`
	}
	type themeEvent struct {
		Dark bool `json:"dark"`
	}
	type logEvent struct {
		Msg string `json:"msg"`
	}

	greet := bridge.NewMethod[greetReq, greetResp]("greet").Doc("Greets the caller.")
	reset := bridge.NewMethod[bridge.Void, bridge.Void]("reset").Doc("Resets state.")
	ping := bridge.NewClientMethod[pingReq, pingResp]("ping").Doc("Pings JS.")
	focus := bridge.NewClientMethod[bridge.Void, bridge.Void]("focus").Doc("Focuses JS.")
	onTheme := bridge.NewHostEvent[themeEvent]("theme").Doc("Notifies JS of theme changes.")
	onReady := bridge.NewHostEvent[bridge.Void]("ready").Doc("Signals host readiness.")
	evLog := bridge.NewClientEvent[logEvent]("log").Doc("Receives JS logs.")
	evBeat := bridge.NewClientEvent[bridge.Void]("heartbeat").Doc("Receives JS heartbeat.")

	var b *bridge.Bridge
	var mu sync.Mutex
	var sent []string

	var err error
	b, err = bridge.New(bridge.Config{
		TrustedOrigins: []string{"app://localhost"},
		SendJS: func(js string) error {
			mu.Lock()
			sent = append(sent, js)
			mu.Unlock()

			// Simulate JS responding to Go -> JS calls.
			start := strings.Index(js, `receive(`)
			end := strings.LastIndex(js, `);`)
			if start >= 0 && end > start {
				var env struct {
					Type   string          `json:"t"`
					ID     uint64          `json:"id"`
					Method string          `json:"m"`
					Params json.RawMessage `json:"p"`
				}
				if json.Unmarshal([]byte(js[start+len(`receive(`):end]), &env) == nil && env.Type == "call" {
					switch env.Method {
					case "ping":
						go func(id uint64, p json.RawMessage) {
							var req pingReq
							_ = json.Unmarshal(p, &req)
							reply, _ := json.Marshal(map[string]any{
								"t":  "reply",
								"id": id,
								"ok": true,
								"r":  pingResp{OK: req.Note == "hi"},
							})
							_ = b.HandleRawMessage(context.Background(), protocol.MessageEvent{
								Origin: "app://localhost",
								Body:   b.Secret() + ":" + string(reply),
							})
						}(env.ID, env.Params)
					case "focus":
						go func(id uint64, p json.RawMessage) {
							// Ensure Void request arrived as null / omitted, not "{}".
							ok := len(p) == 0 || string(p) == "null"
							reply, _ := json.Marshal(map[string]any{
								"t":  "reply",
								"id": id,
								"ok": ok,
								"r":  "ignored-by-void-resp",
							})
							_ = b.HandleRawMessage(context.Background(), protocol.MessageEvent{
								Origin: "app://localhost",
								Body:   b.Secret() + ":" + string(reply),
							})
						}(env.ID, env.Params)
					}
				}
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("bridge.New: %v", err)
	}
	defer b.Close()

	// Bind typed methods (including Void).
	greet.Bind(b, func(_ context.Context, req greetReq) (greetResp, error) {
		return greetResp{Greeting: "hello " + req.Name}, nil
	})
	resetCalled := false
	reset.Bind(b, func(_ context.Context, _ bridge.Void) (bridge.Void, error) {
		resetCalled = true
		return bridge.Void{}, nil
	})

	// Subscribe to client events (typed + Void).
	var logs []string
	offLog := evLog.On(b, func(_ context.Context, ev logEvent) {
		logs = append(logs, ev.Msg)
	})
	beats := 0
	offBeat := evBeat.On(b, func(_ context.Context, _ bridge.Void) {
		beats++
	})

	// 1. JS -> Go typed RPC call.
	if err := b.HandleRawMessage(context.Background(), protocol.MessageEvent{
		Origin: "app://localhost",
		Body:   b.Secret() + `:{"t":"call","id":1,"m":"greet","p":{"name":"etch"}}`,
	}); err != nil {
		t.Fatalf("greet call: %v", err)
	}
	// 2. JS -> Go Void RPC call.
	if err := b.HandleRawMessage(context.Background(), protocol.MessageEvent{
		Origin: "app://localhost",
		Body:   b.Secret() + `:{"t":"call","id":2,"m":"reset","p":null}`,
	}); err != nil {
		t.Fatalf("reset call: %v", err)
	}
	if !resetCalled {
		t.Fatal("reset handler was not called")
	}

	mu.Lock()
	if len(sent) != 2 {
		t.Fatalf("expected 2 reply frames, got %d: %v", len(sent), sent)
	}
	if !strings.Contains(sent[0], `"greeting":"hello etch"`) {
		t.Fatalf("unexpected greet reply: %s", sent[0])
	}
	if strings.Contains(sent[1], `"r":{}`) {
		t.Fatalf("Void response should omit result rather than emitting empty object: %s", sent[1])
	}
	mu.Unlock()

	// 3. Unregister via Bind(b, nil).
	greet.Bind(b, nil)
	if err := b.HandleRawMessage(context.Background(), protocol.MessageEvent{
		Origin: "app://localhost",
		Body:   b.Secret() + `:{"t":"call","id":3,"m":"greet","p":{"name":"x"}}`,
	}); err != nil {
		t.Fatalf("greet after unbind: %v", err)
	}
	mu.Lock()
	if !strings.Contains(sent[2], `unknown method`) {
		t.Fatalf("expected unknown method reply after unbind, got %s", sent[2])
	}
	mu.Unlock()

	// 4. Go -> JS typed ClientMethod.Invoke + Void ClientMethod.Invoke.
	resp, err := ping.Invoke(context.Background(), b, pingReq{Note: "hi"})
	if err != nil || !resp.OK {
		t.Fatalf("ping.Invoke = (%+v, %v), want ({OK:true}, nil)", resp, err)
	}
	if _, err := focus.Invoke(context.Background(), b, bridge.Void{}); err != nil {
		t.Fatalf("focus.Invoke(Void) err = %v", err)
	}

	// 5. Go -> JS HostEvent.Emit (typed + Void).
	if err := onTheme.Emit(b, themeEvent{Dark: true}); err != nil {
		t.Fatalf("onTheme.Emit: %v", err)
	}
	if err := onReady.Emit(b, bridge.Void{}); err != nil {
		t.Fatalf("onReady.Emit: %v", err)
	}
	mu.Lock()
	lastTwo := sent[len(sent)-2:]
	mu.Unlock()
	if !strings.Contains(lastTwo[0], `"n":"theme"`) || !strings.Contains(lastTwo[0], `"dark":true`) {
		t.Fatalf("unexpected theme event: %s", lastTwo[0])
	}
	if !strings.Contains(lastTwo[1], `"n":"ready"`) || strings.Contains(lastTwo[1], `"r":{}`) {
		t.Fatalf("unexpected ready Void event: %s", lastTwo[1])
	}

	// 6. JS -> Go ClientEvent.On (typed + Void) and unsubscribe.
	for _, body := range []string{
		`{"t":"event","n":"log","p":{"msg":"one"}}`,
		`{"t":"event","n":"heartbeat","p":null}`,
	} {
		if err := b.HandleRawMessage(context.Background(), protocol.MessageEvent{
			Origin: "app://localhost",
			Body:   b.Secret() + ":" + body,
		}); err != nil {
			t.Fatalf("event %s: %v", body, err)
		}
	}
	offLog()
	offBeat()
	for _, body := range []string{
		`{"t":"event","n":"log","p":{"msg":"two"}}`,
		`{"t":"event","n":"heartbeat","p":null}`,
	} {
		_ = b.HandleRawMessage(context.Background(), protocol.MessageEvent{
			Origin: "app://localhost",
			Body:   b.Secret() + ":" + body,
		})
	}
	if len(logs) != 1 || logs[0] != "one" {
		t.Fatalf("logs = %v, want [one]", logs)
	}
	if beats != 1 {
		t.Fatalf("beats = %d, want 1", beats)
	}
}

func TestDescriptorNilAndEmptySafety(t *testing.T) {
	t.Parallel()

	m := bridge.NewMethod[int, int]("m")
	m.Bind(nil, func(_ context.Context, x int) (int, error) { return x, nil })

	cm := bridge.NewClientMethod[int, int]("cm")
	if _, err := cm.Invoke(context.Background(), nil, 1); !errors.Is(err, protocol.ErrClosed) {
		t.Fatalf("Invoke(nil) err = %v, want ErrClosed", err)
	}
	emptyCM := bridge.NewClientMethod[int, int]("")
	b, err := bridge.New(bridge.Config{SendJS: func(string) error { return nil }})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer b.Close()
	if _, err := emptyCM.Invoke(context.Background(), b, 1); err == nil {
		t.Fatal("expected error for empty client method name")
	}

	he := bridge.NewHostEvent[int]("he")
	if err := he.Emit(nil, 1); !errors.Is(err, protocol.ErrClosed) {
		t.Fatalf("Emit(nil) err = %v, want ErrClosed", err)
	}
	emptyHE := bridge.NewHostEvent[int]("")
	if err := emptyHE.Emit(b, 1); err == nil {
		t.Fatal("expected error for empty host event name")
	}

	ce := bridge.NewClientEvent[int]("ce")
	ce.On(nil, func(context.Context, int) {})()
	ce.On(b, nil)()
	bridge.NewClientEvent[int]("").On(b, func(context.Context, int) {})()

	var nilContract *bridge.Contract
	if nilContract.Name() != "" || nilContract.Doc() != "" || nilContract.Methods() != nil ||
		nilContract.ClientMethods() != nil || nilContract.HostEvents() != nil ||
		nilContract.ClientEvents() != nil || nilContract.Enums() != nil || nilContract.TypeDocs() != nil {
		t.Fatal("nil Contract accessors should return zero values")
	}
	nilContract.SetDoc("x").AddMethod(m).AddClientMethod(cm).AddHostEvent(he).AddClientEvent(ce).Merge(nil)
	if err := nilContract.Validate(); err == nil {
		t.Fatal("expected error validating nil Contract")
	}
}

func TestContractRegistryMergeAndValidation(t *testing.T) {
	t.Parallel()

	type Theme string
	const (
		ThemeLight Theme = "light"
		ThemeDark  Theme = "dark"
	)
	type Status int
	const (
		StatusIdle Status = iota
		StatusBusy
	)
	type Payload struct {
		Theme  Theme  `json:"theme"`
		Status Status `json:"status"`
	}

	c1 := bridge.NewContract("AppBridge").
		SetDoc("Primary app contract.").
		AddMethod(bridge.NewMethod[Payload, bridge.Void]("apply").Doc("Applies state.")).
		AddHostEvent(bridge.NewHostEvent[Theme]("themeChanged"))
	bridge.AddEnum(c1,
		bridge.EnumValue[Theme]{Name: "Light", Value: ThemeLight, Doc: "Light palette"},
		bridge.EnumValue[Theme]{Name: "Dark", Value: ThemeDark, Doc: "Dark palette"},
	)
	bridge.AddTypeDoc[Payload](c1, "Payload doc.", map[string]string{"Theme": "Active theme."})

	c2 := bridge.NewContract("SubContract").
		AddClientMethod(bridge.NewClientMethod[bridge.Void, Status]("status")).
		AddClientEvent(bridge.NewClientEvent[string]("telemetry"))
	// Register the exact same Theme enum in c2 to test deduplication on Merge.
	bridge.AddEnum(c2,
		bridge.EnumValue[Theme]{Name: "Light", Value: ThemeLight, Doc: "Light palette"},
		bridge.EnumValue[Theme]{Name: "Dark", Value: ThemeDark, Doc: "Dark palette"},
	)
	bridge.AddEnum(c2,
		bridge.EnumValue[Status]{Name: "Idle", Value: StatusIdle},
		bridge.EnumValue[Status]{Name: "Busy", Value: StatusBusy},
	)

	c1.Merge(c2)
	if err := c1.Validate(); err != nil {
		t.Fatalf("Validate merged contract: %v", err)
	}
	if len(c1.Methods()) != 1 || len(c1.ClientMethods()) != 1 || len(c1.HostEvents()) != 1 || len(c1.ClientEvents()) != 1 {
		t.Fatalf("unexpected counts after merge: m=%d cm=%d he=%d ce=%d",
			len(c1.Methods()), len(c1.ClientMethods()), len(c1.HostEvents()), len(c1.ClientEvents()))
	}
	if len(c1.Enums()) != 2 {
		t.Fatalf("expected 2 deduplicated enums after merge, got %d", len(c1.Enums()))
	}
	if c1.Methods()[0].Request != reflect.TypeFor[Payload]() || c1.Methods()[0].Response != reflect.TypeFor[bridge.Void]() {
		t.Fatalf("unexpected method spec: %+v", c1.Methods()[0])
	}

	// Read-only accessor mutation must not corrupt internal contract state.
	methods := c1.Methods()
	methods[0].Name = "mutated"
	if c1.Methods()[0].Name != "apply" {
		t.Fatal("Methods() did not return defensive copy")
	}

	// Duplicate method name fails Validate.
	dupMethod := bridge.NewContract("Dup").
		AddMethod(bridge.NewMethod[int, int]("foo")).
		AddMethod(bridge.NewMethod[string, string]("foo"))
	if err := dupMethod.Validate(); err == nil || !strings.Contains(err.Error(), "duplicate host method") {
		t.Fatalf("expected duplicate host method error, got %v", err)
	}

	// Duplicate client method fails Validate.
	dupClient := bridge.NewContract("Dup").
		AddClientMethod(bridge.NewClientMethod[int, int]("bar")).
		AddClientMethod(bridge.NewClientMethod[int, int]("bar"))
	if err := dupClient.Validate(); err == nil || !strings.Contains(err.Error(), "duplicate client method") {
		t.Fatalf("expected duplicate client method error, got %v", err)
	}

	// Duplicate host event fails Validate.
	dupHostEv := bridge.NewContract("Dup").
		AddHostEvent(bridge.NewHostEvent[int]("ev")).
		AddHostEvent(bridge.NewHostEvent[int]("ev"))
	if err := dupHostEv.Validate(); err == nil || !strings.Contains(err.Error(), "duplicate host event") {
		t.Fatalf("expected duplicate host event error, got %v", err)
	}

	// Duplicate client event fails Validate.
	dupClientEv := bridge.NewContract("Dup").
		AddClientEvent(bridge.NewClientEvent[int]("ev")).
		AddClientEvent(bridge.NewClientEvent[int]("ev"))
	if err := dupClientEv.Validate(); err == nil || !strings.Contains(err.Error(), "duplicate client event") {
		t.Fatalf("expected duplicate client event error, got %v", err)
	}

	// Invalid names fail Validate.
	if err := bridge.NewContract("").Validate(); err == nil {
		t.Fatal("expected error for empty contract name")
	}
	if err := bridge.NewContract("Bad Name").Validate(); err == nil {
		t.Fatal("expected error for contract name with space")
	}
	if err := bridge.NewContract("Ok").AddMethod(bridge.NewMethod[int, int]("has space")).Validate(); err == nil {
		t.Fatal("expected error for method name with space")
	}

	// Invalid enums fail Validate (unnamed primitive, empty values, duplicate member).
	unnamedEnum := bridge.NewContract("Ok")
	bridge.AddEnum(unnamedEnum, bridge.EnumValue[string]{Name: "A", Value: "a"})
	if err := unnamedEnum.Validate(); err == nil || !strings.Contains(err.Error(), "named type") {
		t.Fatalf("expected unnamed enum error, got %v", err)
	}
	emptyEnum := bridge.NewContract("Ok")
	bridge.AddEnum[Theme](emptyEnum)
	if err := emptyEnum.Validate(); err == nil || !strings.Contains(err.Error(), "no values") {
		t.Fatalf("expected empty enum error, got %v", err)
	}
	dupMember := bridge.NewContract("Ok")
	bridge.AddEnum(dupMember,
		bridge.EnumValue[Theme]{Name: "Light", Value: ThemeLight},
		bridge.EnumValue[Theme]{Name: "Light", Value: ThemeDark},
	)
	if err := dupMember.Validate(); err == nil || !strings.Contains(err.Error(), "duplicate member") {
		t.Fatalf("expected duplicate member error, got %v", err)
	}
}
