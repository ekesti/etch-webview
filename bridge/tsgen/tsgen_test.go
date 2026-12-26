package tsgen_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ekesti.dev/etch-webview/bridge"
	"ekesti.dev/etch-webview/bridge/tsgen"
)

type Theme string

const (
	ThemeLight Theme = "light"
	ThemeDark  Theme = "dark"
)

type Priority int

const (
	PriorityLow    Priority = -1
	PriorityNormal Priority = 0
	PriorityHigh   Priority = 10
)

type UserID string
type RawBytes []byte

type hiddenEmbedded struct {
	Promoted string `json:"promoted"`
	secret   string
}

type BaseMeta struct {
	ID       string `json:"id"`
	Shadowed string `json:"shadowed"`
	Ambig    string
	TieWin   string
}

type OtherMeta struct {
	Ambig    string
	WinField string `json:"TieWin"`
}

type OptionalEmbed struct {
	FromPtr string `json:"fromPtr"`
}

type SelfEmbed struct {
	*SelfEmbed
	Label string `json:"label"`
}

type NamedEmbed struct {
	Code int `json:"code"`
}

type TreeNode struct {
	Value    string      `json:"value"`
	Parent   *TreeNode   `json:"parent,omitempty"`
	Children []TreeNode  `json:"children"`
	PtrKids  []*TreeNode `json:"ptrKids,omitempty"`
}

type Page[T any] struct {
	Items []T `json:"items"`
	Total int `json:"total"`
}

type Pair[A, B any] struct {
	First  A `json:"first"`
	Second B `json:"second"`
}

type ComplexPayload struct {
	hiddenEmbedded
	BaseMeta
	OtherMeta
	*OptionalEmbed
	NamedEmbed `json:"namedEmbed"`

	Shadowed     string            `json:"shadowed"`
	UserID       UserID            `json:"userId"`
	Theme        Theme             `json:"theme"`
	Priority     Priority          `json:"priority"`
	CreatedAt    time.Time         `json:"createdAt"`
	Timeout      time.Duration     `json:"timeout"`
	Blob         []byte            `json:"blob"`
	NamedBlob    RawBytes          `json:"namedBlob"`
	FixedBytes   [4]byte           `json:"fixedBytes"`
	Raw          json.RawMessage   `json:"raw"`
	Dynamic      any               `json:"dynamic"`
	OptCount     int               `json:"optCount,omitempty"`
	ZeroCount    int               `json:"zeroCount,omitzero"`
	Skipped      string            `json:"-"`
	LiteralDash  string            `json:"-,"`
	KebabKey     string            `json:"content-type"`
	StringInt    int64             `json:"stringInt,string"`
	StringPtr    *bool             `json:"stringPtr,string,omitempty"`
	NullableList *[]string         `json:"nullableList"`
	EnumMap      map[Theme]int     `json:"enumMap"`
	UserMap      map[UserID]string `json:"userMap"`
	IntMap       map[int]bool      `json:"intMap"`
	Inline       struct {
		Nested string `json:"nested"`
	} `json:"inline"`
	EmptyInline struct{}                  `json:"emptyInline"`
	Tree        *TreeNode                 `json:"tree,omitempty"`
	Self        *SelfEmbed                `json:"self,omitempty"`
	Paged       Page[TreeNode]            `json:"paged"`
	Paired      Pair[[]string, *TreeNode] `json:"paired"`
	unexported  string                    //nolint:unused
}

func buildTestContract() *bridge.Contract {
	c := bridge.NewContract("KitchenSinkBridge").
		SetDoc("Kitchen-sink contract exercising all Go -> TS mappings.\nIncludes multi-line docs & */ escape safety.").
		AddMethod(bridge.NewMethod[ComplexPayload, Page[TreeNode]]("app.submit").Doc("Submits complex payload.")).
		AddMethod(bridge.NewMethod[bridge.Void, TreeNode]("getRoot").Doc("Returns root node.")).
		AddMethod(bridge.NewMethod[UserID, bridge.Void]("deleteUser")).
		AddMethod(bridge.NewMethod[bridge.Void, bridge.Void]("noop")).
		AddHostEvent(bridge.NewHostEvent[Theme]("app.theme").Doc("Host theme update.")).
		AddHostEvent(bridge.NewHostEvent[bridge.Void]("ready")).
		AddClientEvent(bridge.NewClientEvent[ComplexPayload]("telemetry")).
		AddClientEvent(bridge.NewClientEvent[bridge.Void]("heartbeat")).
		AddClientMethod(bridge.NewClientMethod[UserID, bool]("app.confirm")).
		AddClientMethod(bridge.NewClientMethod[bridge.Void, string]("getTitle")).
		AddClientMethod(bridge.NewClientMethod[string, bridge.Void]("notify")).
		AddClientMethod(bridge.NewClientMethod[bridge.Void, bridge.Void]("focus"))

	bridge.AddEnum(c,
		bridge.EnumValue[Theme]{Name: "Light", Value: ThemeLight, Doc: "Light theme."},
		bridge.EnumValue[Theme]{Name: "Dark", Value: ThemeDark, Doc: "Dark theme."},
	)
	bridge.AddEnum(c,
		bridge.EnumValue[Priority]{Name: "Low", Value: PriorityLow},
		bridge.EnumValue[Priority]{Name: "Normal", Value: PriorityNormal},
		bridge.EnumValue[Priority]{Name: "High", Value: PriorityHigh},
	)
	bridge.AddTypeDoc[Theme](c, "UI color theme.", nil)
	bridge.AddTypeDoc[ComplexPayload](c, "Complex payload struct.", map[string]string{
		"UserID": "Owner identifier.",
	})
	return c
}

func TestHelpers(t *testing.T) {
	t.Parallel()

	name, opts := tsgen.ParseJSONTag("-")
	if !opts.Skip || name != "" {
		t.Fatalf("ParseJSONTag(-) = (%q, %+v)", name, opts)
	}
	name, opts = tsgen.ParseJSONTag("-,")
	if opts.Skip || name != "-" || !opts.HasExplicitName {
		t.Fatalf("ParseJSONTag(-,) = (%q, %+v)", name, opts)
	}
	name, opts = tsgen.ParseJSONTag("count,omitempty,string")
	if name != "count" || !opts.HasExplicitName || !opts.OmitEmpty || !opts.StringEncoded {
		t.Fatalf("ParseJSONTag(count,omitempty,string) = (%q, %+v)", name, opts)
	}
	name, opts = tsgen.ParseJSONTag(",omitzero")
	if name != "" || opts.HasExplicitName || !opts.OmitEmpty {
		t.Fatalf("ParseJSONTag(,omitzero) = (%q, %+v)", name, opts)
	}

	cases := map[string]string{
		"Increment":       "increment",
		"GetUserID":       "getUserID",
		"HTTPServer":      "httpServer",
		"ID":              "id",
		"app.greet":       "appGreet",
		"app/counter_inc": "appCounterInc",
	}
	for in, want := range cases {
		if got := tsgen.LowerCamelName(in); got != want {
			t.Errorf("LowerCamelName(%q) = %q, want %q", in, got, want)
		}
	}

	upperCases := map[string]string{
		"theme":        "Theme",
		"themeChanged": "ThemeChanged",
		"app.accent":   "AppAccent",
		"user_id":      "UserId",
	}
	for in, want := range upperCases {
		if got := tsgen.UpperCamelName(in); got != want {
			t.Errorf("UpperCamelName(%q) = %q, want %q", in, got, want)
		}
	}

	sanitizeCases := map[string]string{
		"User":                           "User",
		"Page[ekesti.dev/app.User]":      "Page_User",
		"Pair[[]string, *pkg.Item]":      "Pair_SliceString_PtrItem",
		"Wrap[[4]byte]":                  "Wrap_Array4Uint8",
		"Holder[map[string]interface{}]": "Holder_MapStringAny",
		"123Bad":                         "_123Bad",
	}
	for in, want := range sanitizeCases {
		if got := tsgen.SanitizeTypeName(in); got != want {
			t.Errorf("SanitizeTypeName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFromContractAndEmitTS(t *testing.T) {
	t.Parallel()

	c := buildTestContract()
	out, err := tsgen.GenerateFromContract(c, tsgen.Options{})
	if err != nil {
		t.Fatalf("GenerateFromContract: %v", err)
	}
	src := string(out)

	wants := []string{
		"// Code generated by etch-webview; DO NOT EDIT.",
		"declare global {",
		"interface EtchWebViewBridge {",
		"readonly __etchWebView?: EtchWebViewBridge;",
		"export interface CallOptions {",
		// JSDoc + escaping
		`*\/ escape safety.`,
		"/** Owner identifier. */",
		"/** UI color theme. */",
		// Enums
		"export const Theme = {",
		`Light: "light",`,
		`Dark: "dark",`,
		"export type Theme = (typeof Theme)[keyof typeof Theme];",
		"export const Priority = {",
		"Low: -1,",
		"High: 10,",
		// Named aliases
		"export type UserID = string;",
		"export type RawBytes = string;",
		// Struct field mappings
		"promoted: string;",
		"id: string;",
		"TieWin: string;",
		"fromPtr?: string;",
		"namedEmbed: NamedEmbed;",
		"shadowed: string;",
		"createdAt: string;",
		"timeout: number;",
		"blob: string;",
		"namedBlob: RawBytes;",
		"fixedBytes: number[];",
		"raw: unknown;",
		"dynamic: unknown;",
		"optCount?: number;",
		"zeroCount?: number;",
		`"-": string;`,
		`"content-type": string;`,
		"stringInt: string;",
		"stringPtr?: string | null;",
		"nullableList: string[] | null;",
		"enumMap: Partial<Record<Theme, number>>;",
		"userMap: Record<UserID, string>;",
		"intMap: Record<number, boolean>;",
		"emptyInline: Record<string, never>;",
		"ptrKids?: (TreeNode | null)[];",
		"paged: Page_TreeNode;",
		"paired: Pair_SliceString_PtrTreeNode;",
		// Client interface & factory signatures
		"export interface KitchenSinkBridge {",
		"appSubmit(req: ComplexPayload, opts?: CallOptions): Promise<Page_TreeNode>;",
		"getRoot(opts?: CallOptions): Promise<TreeNode>;",
		"deleteUser(req: UserID, opts?: CallOptions): Promise<void>;",
		"noop(opts?: CallOptions): Promise<void>;",
		"onAppTheme(fn: (payload: Theme) => void): () => void;",
		"onReady(fn: () => void): () => void;",
		"emitTelemetry(payload: ComplexPayload): void;",
		"emitHeartbeat(): void;",
		"handleAppConfirm(fn: (req: UserID) => boolean | Promise<boolean>): () => void;",
		"handleGetTitle(fn: () => string | Promise<string>): () => void;",
		"handleNotify(fn: (req: string) => void | Promise<void>): () => void;",
		"handleFocus(fn: () => void | Promise<void>): () => void;",
		"export function createKitchenSinkBridge(bridge?: EtchWebViewBridge): KitchenSinkBridge {",
	}
	for _, want := range wants {
		if !strings.Contains(src, want) {
			t.Errorf("generated TS missing %q\n--- OUTPUT ---\n%s", want, src)
		}
	}

	// Ensure skipped, unexported, and ambiguous embedded fields are NOT emitted.
	for _, forbid := range []string{"Skipped", "skipped", "unexported", "secret:", "Ambig:"} {
		if strings.Contains(src, forbid) {
			t.Errorf("generated TS unexpectedly contains %q", forbid)
		}
	}
}

func TestEmitTSDeterminismAndTuple(t *testing.T) {
	t.Parallel()

	s1 := &tsgen.Schema{
		Name: "DetBridge",
		Types: []tsgen.NamedType{
			{
				Name: "ZType",
				Kind: tsgen.NamedKindAlias,
				Alias: func() *tsgen.TypeRef {
					r := tsgen.TupleType(tsgen.StringType(), tsgen.NumberType(), tsgen.BoolType())
					return &r
				}(),
			},
			{
				Name: "AType",
				Kind: tsgen.NamedKindStruct,
			},
		},
		HostMethods: []tsgen.MethodIR{
			{Name: "zebra", Request: tsgen.VoidType(), Response: tsgen.NamedTypeRef("ZType")},
			{Name: "alpha", Request: tsgen.NamedTypeRef("AType"), Response: tsgen.VoidType()},
		},
	}
	s2 := &tsgen.Schema{
		Name: "DetBridge",
		Types: []tsgen.NamedType{
			s1.Types[1],
			s1.Types[0],
		},
		HostMethods: []tsgen.MethodIR{
			s1.HostMethods[1],
			s1.HostMethods[0],
		},
	}

	out1, err := tsgen.EmitTS(s1, tsgen.Options{})
	if err != nil {
		t.Fatalf("EmitTS(s1): %v", err)
	}
	out2, err := tsgen.EmitTS(s2, tsgen.Options{})
	if err != nil {
		t.Fatalf("EmitTS(s2): %v", err)
	}
	if !bytes.Equal(out1, out2) {
		t.Fatalf("EmitTS not deterministic across input orderings:\n--- out1 ---\n%s\n--- out2 ---\n%s", out1, out2)
	}
	if !strings.Contains(string(out1), "export type ZType = [string, number, boolean];") {
		t.Fatalf("missing tuple emission:\n%s", out1)
	}
	if !strings.Contains(string(out1), "export interface AType {}") {
		t.Fatalf("missing empty interface emission:\n%s", out1)
	}
}

func TestEmitTSErrors(t *testing.T) {
	t.Parallel()

	if _, err := tsgen.EmitTS(nil, tsgen.Options{}); err == nil {
		t.Fatal("expected error for nil schema")
	}
	if _, err := tsgen.EmitTS(&tsgen.Schema{}, tsgen.Options{}); err == nil {
		t.Fatal("expected error for empty schema name")
	}

	// Colliding derived TS names.
	collision := &tsgen.Schema{
		Name: "Collide",
		HostMethods: []tsgen.MethodIR{
			{Name: "foo.bar", Request: tsgen.VoidType(), Response: tsgen.VoidType()},
			{Name: "foo_bar", Request: tsgen.VoidType(), Response: tsgen.VoidType()},
		},
	}
	if _, err := tsgen.EmitTS(collision, tsgen.Options{}); err == nil || !strings.Contains(err.Error(), "collides") {
		t.Fatalf("expected TS member collision error, got %v", err)
	}

	// Unsupported Go type in Contract.
	bad := bridge.NewContract("Bad").AddMethod(bridge.NewMethod[chan int, bridge.Void]("bad"))
	if _, err := tsgen.FromContract(bad); err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("expected unsupported type error, got %v", err)
	}
}

func TestWriteAndCheckFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "bridge.generated.ts")
	want := []byte("// Code generated by etch-webview; DO NOT EDIT.\nexport type X = number;\n")

	if err := tsgen.CheckFile(path, want); !errors.Is(err, tsgen.ErrOutOfDate) {
		t.Fatalf("CheckFile(missing) err = %v, want ErrOutOfDate", err)
	}
	if err := tsgen.WriteFile(path, want); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := tsgen.CheckFile(path, want); err != nil {
		t.Fatalf("CheckFile(up-to-date) err = %v", err)
	}
	// Second WriteFile with identical bytes is a clean no-op.
	if err := tsgen.WriteFile(path, want); err != nil {
		t.Fatalf("WriteFile(noop): %v", err)
	}
	drifted := []byte("// Code generated by etch-webview; DO NOT EDIT.\nexport type X = string;\n")
	if err := tsgen.CheckFile(path, drifted); !errors.Is(err, tsgen.ErrOutOfDate) || !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("CheckFile(drifted) err = %v, want ErrOutOfDate with line 2", err)
	}
}

func TestGeneratedTSPassesStrictTSC(t *testing.T) {
	t.Parallel()

	tscPath := findTSC()
	if tscPath == "" {
		t.Skip("tsc not available in environment")
	}

	c1 := buildTestContract()
	c2 := bridge.NewContract("SecondBridge").
		AddMethod(bridge.NewMethod[string, int]("count"))

	out1, err := tsgen.GenerateFromContract(c1, tsgen.Options{})
	if err != nil {
		t.Fatalf("GenerateFromContract(c1): %v", err)
	}
	out1NoAmbient, err := tsgen.GenerateFromContract(c1, tsgen.Options{OmitAmbient: true})
	if err != nil {
		t.Fatalf("GenerateFromContract(c1, OmitAmbient): %v", err)
	}
	out2, err := tsgen.GenerateFromContract(c2, tsgen.Options{})
	if err != nil {
		t.Fatalf("GenerateFromContract(c2): %v", err)
	}

	runTSC := func(t *testing.T, files map[string][]byte) {
		t.Helper()
		dir := t.TempDir()
		var names []string
		for name, content := range files {
			full := filepath.Join(dir, name)
			if err := os.WriteFile(full, content, 0o644); err != nil {
				t.Fatalf("write %s: %v", name, err)
			}
			names = append(names, full)
		}
		args := append([]string{
			"--noEmit",
			"--strict",
			"--isolatedModules",
			"--noUnusedLocals",
			"--noUnusedParameters",
			"--exactOptionalPropertyTypes",
			"--lib", "es2022,dom",
			"--target", "es2022",
			"--module", "esnext",
		}, names...)
		cmd := exec.Command(tscPath, args...)
		if combined, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("tsc failed: %v\n%s", err, combined)
		}
	}

	t.Run("standalone_with_ambient", func(t *testing.T) {
		runTSC(t, map[string][]byte{
			"kitchen.ts": out1,
		})
	})

	t.Run("omit_ambient_with_bridge_dts", func(t *testing.T) {
		runTSC(t, map[string][]byte{
			"bridge.d.ts": []byte(bridge.BridgeDTS),
			"kitchen.ts":  out1NoAmbient,
		})
	})

	t.Run("multi_contract_and_bridge_dts_no_global_conflict", func(t *testing.T) {
		runTSC(t, map[string][]byte{
			"bridge.d.ts": []byte(bridge.BridgeDTS),
			"kitchen.ts":  out1,
			"second.ts":   out2,
			"consumer.ts": []byte(`
import { createKitchenSinkBridge, Theme } from "./kitchen";
import { createSecondBridge } from "./second";

export async function verifyConsumer(): Promise<void> {
  const api = createKitchenSinkBridge();
  const second = createSecondBridge();
  const ac = new AbortController();
  const root = await api.getRoot({ signal: ac.signal });
  const offTheme = api.onAppTheme((t: Theme) => {
    void t;
  });
  const offReady = api.onReady(() => {});
  api.emitHeartbeat();
  const offConfirm = api.handleAppConfirm((id) => id.length > 0);
  const offFocus = api.handleFocus(async () => {});
  const n: number = await second.count(root.value);
  void n;
  offTheme();
  offReady();
  offConfirm();
  offFocus();
}
`),
		})
	})
}

func findTSC() string {
	if env := os.Getenv("ETCH_WEBVIEW_TSC"); env != "" {
		if _, err := os.Stat(env); err == nil {
			return env
		}
	}
	if p, err := exec.LookPath("tsc"); err == nil {
		return p
	}
	return ""
}
