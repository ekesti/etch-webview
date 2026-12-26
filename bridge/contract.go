package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"unicode"

	"ekesti.dev/etch-webview/protocol"
)

// Void is the canonical zero-payload marker for RPC requests, RPC responses,
// and events that carry no payload.
type Void struct{}

var voidType = reflect.TypeFor[Void]()

func isVoidType[T any]() bool {
	return reflect.TypeFor[T]() == voidType
}

// MethodSpec describes the reflection metadata of a Host RPC method or a
// Client RPC method registered in a Contract.
type MethodSpec struct {
	Name     string
	Doc      string
	Request  reflect.Type
	Response reflect.Type
}

// EventSpec describes the reflection metadata of a Host -> JS or JS -> Go
// event registered in a Contract.
type EventSpec struct {
	Name    string
	Doc     string
	Payload reflect.Type
}

// EnumScalar constrains Go named enum types that can be registered in a
// Contract and emitted as TypeScript const enums/unions.
type EnumScalar interface {
	~string |
		~int | ~int8 | ~int16 | ~int32 | ~int64 |
		~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64
}

// EnumValue binds a TypeScript member name to a concrete Go enum value.
type EnumValue[T EnumScalar] struct {
	Name  string
	Value T
	Doc   string
}

// EnumMember is the type-erased form of EnumValue stored in EnumSpec.
type EnumMember struct {
	Name  string
	Value any
	Doc   string
}

// EnumSpec describes a named Go enum type and its exported members.
type EnumSpec struct {
	Type   reflect.Type
	Doc    string
	Values []EnumMember
}

// TypeDocSpec attaches optional documentation comments to a Go type and its
// struct fields for TypeScript JSDoc emission.
type TypeDocSpec struct {
	Type      reflect.Type
	Doc       string
	FieldDocs map[string]string
}

// HostMethodDescriptor is implemented by Method[Req, Resp] descriptors.
type HostMethodDescriptor interface {
	Spec() MethodSpec
	hostMethod()
}

// ClientMethodDescriptor is implemented by ClientMethod[Req, Resp] descriptors.
type ClientMethodDescriptor interface {
	Spec() MethodSpec
	clientMethod()
}

// HostEventDescriptor is implemented by HostEvent[Payload] descriptors.
type HostEventDescriptor interface {
	Spec() EventSpec
	hostEvent()
}

// ClientEventDescriptor is implemented by ClientEvent[Payload] descriptors.
type ClientEventDescriptor interface {
	Spec() EventSpec
	clientEvent()
}

// Method is a strongly-typed descriptor for a JS -> Go RPC method bound on a
// Bridge via Bind.
type Method[Req, Resp any] struct {
	name string
	doc  string
}

// NewMethod constructs a typed descriptor for a JS -> Go RPC method.
func NewMethod[Req, Resp any](name string) Method[Req, Resp] {
	return Method[Req, Resp]{name: name}
}

// Name returns the wire method name.
func (m Method[Req, Resp]) Name() string { return m.name }

// Doc returns a copy of the descriptor with the provided documentation comment.
func (m Method[Req, Resp]) Doc(doc string) Method[Req, Resp] {
	m.doc = doc
	return m
}

// Spec returns the reflection metadata for this RPC method.
func (m Method[Req, Resp]) Spec() MethodSpec {
	return MethodSpec{
		Name:     m.name,
		Doc:      m.doc,
		Request:  reflect.TypeFor[Req](),
		Response: reflect.TypeFor[Resp](),
	}
}

func (Method[Req, Resp]) hostMethod() {}

// Bind registers fn as the handler for this method on b. Passing b == nil or
// an empty method name is a safe no-op. Passing fn == nil unregisters the
// method. When Resp is Void, successful replies omit the JSON result payload
// so JavaScript receives undefined.
func (m Method[Req, Resp]) Bind(b *Bridge, fn func(context.Context, Req) (Resp, error)) {
	if b == nil || m.name == "" {
		return
	}
	if fn == nil {
		b.Bind(m.name, nil)
		return
	}
	reqVoid := isVoidType[Req]()
	respVoid := isVoidType[Resp]()
	b.Bind(m.name, func(ctx context.Context, params json.RawMessage) (any, error) {
		var req Req
		if !reqVoid {
			trimmed := strings.TrimSpace(string(params))
			if trimmed != "" && trimmed != "null" {
				if err := json.Unmarshal(params, &req); err != nil {
					return nil, fmt.Errorf("bridge: decode params for %q: %w", m.name, err)
				}
			}
		}
		resp, err := fn(ctx, req)
		if err != nil {
			return nil, err
		}
		if respVoid {
			return nil, nil
		}
		return resp, nil
	})
}

// ClientMethod is a strongly-typed descriptor for a Go -> JS RPC method
// handled in JavaScript via window.__etchWebView.handle.
type ClientMethod[Req, Resp any] struct {
	name string
	doc  string
}

// NewClientMethod constructs a typed descriptor for a Go -> JS RPC method.
func NewClientMethod[Req, Resp any](name string) ClientMethod[Req, Resp] {
	return ClientMethod[Req, Resp]{name: name}
}

// Name returns the wire method name.
func (m ClientMethod[Req, Resp]) Name() string { return m.name }

// Doc returns a copy of the descriptor with the provided documentation comment.
func (m ClientMethod[Req, Resp]) Doc(doc string) ClientMethod[Req, Resp] {
	m.doc = doc
	return m
}

// Spec returns the reflection metadata for this client RPC method.
func (m ClientMethod[Req, Resp]) Spec() MethodSpec {
	return MethodSpec{
		Name:     m.name,
		Doc:      m.doc,
		Request:  reflect.TypeFor[Req](),
		Response: reflect.TypeFor[Resp](),
	}
}

func (ClientMethod[Req, Resp]) clientMethod() {}

// Invoke calls the JavaScript handler for this method on b and decodes its
// response into Resp. When Req is Void, null is sent as params; when Resp is
// Void, any non-error reply succeeds with Void{}.
func (m ClientMethod[Req, Resp]) Invoke(ctx context.Context, b *Bridge, req Req) (Resp, error) {
	var zero Resp
	if b == nil {
		return zero, protocol.ErrClosed
	}
	if m.name == "" {
		return zero, errors.New("bridge: empty client method name")
	}
	var params any = req
	if isVoidType[Req]() {
		params = nil
	}
	raw, err := b.Call(ctx, m.name, params)
	if err != nil {
		return zero, err
	}
	if isVoidType[Resp]() {
		return zero, nil
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return zero, nil
	}
	var out Resp
	if err := json.Unmarshal(raw, &out); err != nil {
		return zero, fmt.Errorf("bridge: decode response for %q: %w", m.name, err)
	}
	return out, nil
}

// HostEvent is a strongly-typed descriptor for a Go -> JS event emitted via
// Bridge.Emit.
type HostEvent[Payload any] struct {
	name string
	doc  string
}

// NewHostEvent constructs a typed descriptor for a Go -> JS event.
func NewHostEvent[Payload any](name string) HostEvent[Payload] {
	return HostEvent[Payload]{name: name}
}

// Name returns the wire event name.
func (e HostEvent[Payload]) Name() string { return e.name }

// Doc returns a copy of the descriptor with the provided documentation comment.
func (e HostEvent[Payload]) Doc(doc string) HostEvent[Payload] {
	e.doc = doc
	return e
}

// Spec returns the reflection metadata for this host event.
func (e HostEvent[Payload]) Spec() EventSpec {
	return EventSpec{
		Name:    e.name,
		Doc:     e.doc,
		Payload: reflect.TypeFor[Payload](),
	}
}

func (HostEvent[Payload]) hostEvent() {}

// Emit delivers payload to JavaScript listeners subscribed to this event on b.
// When Payload is Void, nil is emitted.
func (e HostEvent[Payload]) Emit(b *Bridge, payload Payload) error {
	if b == nil {
		return protocol.ErrClosed
	}
	if e.name == "" {
		return errors.New("bridge: empty host event name")
	}
	if isVoidType[Payload]() {
		return b.Emit(e.name, nil)
	}
	return b.Emit(e.name, payload)
}

// ClientEvent is a strongly-typed descriptor for a JS -> Go event subscribed
// via Bridge.On.
type ClientEvent[Payload any] struct {
	name string
	doc  string
}

// NewClientEvent constructs a typed descriptor for a JS -> Go event.
func NewClientEvent[Payload any](name string) ClientEvent[Payload] {
	return ClientEvent[Payload]{name: name}
}

// Name returns the wire event name.
func (e ClientEvent[Payload]) Name() string { return e.name }

// Doc returns a copy of the descriptor with the provided documentation comment.
func (e ClientEvent[Payload]) Doc(doc string) ClientEvent[Payload] {
	e.doc = doc
	return e
}

// Spec returns the reflection metadata for this client event.
func (e ClientEvent[Payload]) Spec() EventSpec {
	return EventSpec{
		Name:    e.name,
		Doc:     e.doc,
		Payload: reflect.TypeFor[Payload](),
	}
}

func (ClientEvent[Payload]) clientEvent() {}

// On registers fn as a listener for this JS -> Go event on b and returns an
// idempotent unsubscribe function. Passing b == nil, fn == nil, or an empty
// event name safely returns a no-op unsubscribe function.
func (e ClientEvent[Payload]) On(b *Bridge, fn func(context.Context, Payload)) func() {
	if b == nil || fn == nil || e.name == "" {
		return func() {}
	}
	if isVoidType[Payload]() {
		return b.On(e.name, func(ctx context.Context, _ json.RawMessage) {
			var zero Payload
			fn(ctx, zero)
		})
	}
	return OnEvent(b, e.name, fn)
}

// Contract collects typed RPC method, event, enum, and documentation metadata
// for runtime validation and TypeScript binding generation (bridge/tsgen).
type Contract struct {
	name          string
	doc           string
	methods       []MethodSpec
	clientMethods []MethodSpec
	hostEvents    []EventSpec
	clientEvents  []EventSpec
	enums         []EnumSpec
	typeDocs      []TypeDocSpec
}

// NewContract creates a new Contract with the given exported client name
// (for example "AppBridge").
func NewContract(name string) *Contract {
	return &Contract{name: name}
}

// Name returns the contract name.
func (c *Contract) Name() string {
	if c == nil {
		return ""
	}
	return c.name
}

// Doc returns the optional documentation comment attached to the contract.
func (c *Contract) Doc() string {
	if c == nil {
		return ""
	}
	return c.doc
}

// SetDoc attaches a documentation comment to the contract and returns c for chaining.
func (c *Contract) SetDoc(doc string) *Contract {
	if c == nil {
		return nil
	}
	c.doc = doc
	return c
}

// AddMethod registers a JS -> Go RPC method descriptor in the contract.
func (c *Contract) AddMethod(m HostMethodDescriptor) *Contract {
	if c == nil || m == nil {
		return c
	}
	c.methods = append(c.methods, m.Spec())
	return c
}

// AddClientMethod registers a Go -> JS RPC method descriptor in the contract.
func (c *Contract) AddClientMethod(m ClientMethodDescriptor) *Contract {
	if c == nil || m == nil {
		return c
	}
	c.clientMethods = append(c.clientMethods, m.Spec())
	return c
}

// AddHostEvent registers a Go -> JS event descriptor in the contract.
func (c *Contract) AddHostEvent(e HostEventDescriptor) *Contract {
	if c == nil || e == nil {
		return c
	}
	c.hostEvents = append(c.hostEvents, e.Spec())
	return c
}

// AddClientEvent registers a JS -> Go event descriptor in the contract.
func (c *Contract) AddClientEvent(e ClientEventDescriptor) *Contract {
	if c == nil || e == nil {
		return c
	}
	c.clientEvents = append(c.clientEvents, e.Spec())
	return c
}

// AddEnum registers the finite member values of a named string or integer Go
// enum type on c.
func AddEnum[T EnumScalar](c *Contract, values ...EnumValue[T]) *Contract {
	if c == nil {
		return nil
	}
	t := reflect.TypeFor[T]()
	members := make([]EnumMember, len(values))
	for i, v := range values {
		members[i] = EnumMember{
			Name:  v.Name,
			Value: normalizeEnumScalar(reflect.ValueOf(v.Value)),
			Doc:   v.Doc,
		}
	}
	c.enums = append(c.enums, EnumSpec{
		Type:   t,
		Values: members,
	})
	return c
}

func normalizeEnumScalar(v reflect.Value) any {
	switch v.Kind() {
	case reflect.String:
		return v.String()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return v.Uint()
	default:
		return v.Interface()
	}
}

// AddTypeDoc attaches optional type and struct-field documentation comments
// for T so TypeScript emission from a runtime Contract can include JSDoc
// comments matching source AST generation.
func AddTypeDoc[T any](c *Contract, doc string, fieldDocs map[string]string) *Contract {
	if c == nil {
		return nil
	}
	t := reflect.TypeFor[T]()
	c.setTypeDoc(TypeDocSpec{
		Type:      t,
		Doc:       doc,
		FieldDocs: maps.Clone(fieldDocs),
	})
	return c
}

func (c *Contract) setTypeDoc(spec TypeDocSpec) {
	if spec.Type == nil {
		return
	}
	for i := range c.typeDocs {
		if c.typeDocs[i].Type == spec.Type {
			if spec.Doc != "" {
				c.typeDocs[i].Doc = spec.Doc
			}
			if len(spec.FieldDocs) > 0 {
				if c.typeDocs[i].FieldDocs == nil {
					c.typeDocs[i].FieldDocs = make(map[string]string, len(spec.FieldDocs))
				}
				maps.Copy(c.typeDocs[i].FieldDocs, spec.FieldDocs)
			}
			return
		}
	}
	c.typeDocs = append(c.typeDocs, TypeDocSpec{
		Type:      spec.Type,
		Doc:       spec.Doc,
		FieldDocs: maps.Clone(spec.FieldDocs),
	})
}

// Merge appends all methods, events, enums, and type docs from other into c.
// Identical EnumSpecs already present in c are deduplicated so sub-contracts
// sharing common enum types can be merged cleanly.
func (c *Contract) Merge(other *Contract) *Contract {
	if c == nil || other == nil {
		return c
	}
	c.methods = append(c.methods, other.methods...)
	c.clientMethods = append(c.clientMethods, other.clientMethods...)
	c.hostEvents = append(c.hostEvents, other.hostEvents...)
	c.clientEvents = append(c.clientEvents, other.clientEvents...)
	for _, e := range other.enums {
		if !c.hasIdenticalEnum(e) {
			c.enums = append(c.enums, EnumSpec{
				Type:   e.Type,
				Doc:    e.Doc,
				Values: slices.Clone(e.Values),
			})
		}
	}
	for _, td := range other.typeDocs {
		c.setTypeDoc(td)
	}
	return c
}

func (c *Contract) hasIdenticalEnum(target EnumSpec) bool {
	for _, existing := range c.enums {
		if existing.Type == target.Type && existing.Doc == target.Doc && slices.Equal(existing.Values, target.Values) {
			return true
		}
	}
	return false
}

// Methods returns a read-only copy of registered JS -> Go RPC methods.
func (c *Contract) Methods() []MethodSpec {
	if c == nil {
		return nil
	}
	return slices.Clone(c.methods)
}

// ClientMethods returns a read-only copy of registered Go -> JS RPC methods.
func (c *Contract) ClientMethods() []MethodSpec {
	if c == nil {
		return nil
	}
	return slices.Clone(c.clientMethods)
}

// HostEvents returns a read-only copy of registered Go -> JS events.
func (c *Contract) HostEvents() []EventSpec {
	if c == nil {
		return nil
	}
	return slices.Clone(c.hostEvents)
}

// ClientEvents returns a read-only copy of registered JS -> Go events.
func (c *Contract) ClientEvents() []EventSpec {
	if c == nil {
		return nil
	}
	return slices.Clone(c.clientEvents)
}

// Enums returns a read-only copy of registered enum specifications.
func (c *Contract) Enums() []EnumSpec {
	if c == nil {
		return nil
	}
	out := make([]EnumSpec, len(c.enums))
	for i, e := range c.enums {
		out[i] = EnumSpec{
			Type:   e.Type,
			Doc:    e.Doc,
			Values: slices.Clone(e.Values),
		}
	}
	return out
}

// TypeDocs returns a read-only copy of registered type documentation metadata.
func (c *Contract) TypeDocs() []TypeDocSpec {
	if c == nil {
		return nil
	}
	out := make([]TypeDocSpec, len(c.typeDocs))
	for i, td := range c.typeDocs {
		out[i] = TypeDocSpec{
			Type:      td.Type,
			Doc:       td.Doc,
			FieldDocs: maps.Clone(td.FieldDocs),
		}
	}
	return out
}

// Validate checks the contract for invalid names, duplicate registrations,
// missing reflect types, or malformed enum definitions.
func (c *Contract) Validate() error {
	if c == nil {
		return errors.New("bridge: nil contract")
	}
	if !isValidWireName(c.name) {
		return fmt.Errorf("bridge: invalid contract name %q", c.name)
	}
	if err := validateMethodSpecs("host method", c.methods); err != nil {
		return err
	}
	if err := validateMethodSpecs("client method", c.clientMethods); err != nil {
		return err
	}
	if err := validateEventSpecs("host event", c.hostEvents); err != nil {
		return err
	}
	if err := validateEventSpecs("client event", c.clientEvents); err != nil {
		return err
	}
	seenEnums := make(map[reflect.Type]struct{}, len(c.enums))
	for _, e := range c.enums {
		if e.Type == nil {
			return errors.New("bridge: enum registered with nil type")
		}
		if e.Type.Name() == "" || e.Type.PkgPath() == "" {
			return fmt.Errorf("bridge: enum type %v must be a package-defined named type", e.Type)
		}
		if _, dup := seenEnums[e.Type]; dup {
			return fmt.Errorf("bridge: duplicate enum registration for type %v", e.Type)
		}
		seenEnums[e.Type] = struct{}{}
		if len(e.Values) == 0 {
			return fmt.Errorf("bridge: enum %v has no values", e.Type)
		}
		seenMembers := make(map[string]struct{}, len(e.Values))
		for _, m := range e.Values {
			if !isValidWireName(m.Name) {
				return fmt.Errorf("bridge: enum %v has invalid member name %q", e.Type, m.Name)
			}
			if _, dup := seenMembers[m.Name]; dup {
				return fmt.Errorf("bridge: enum %v has duplicate member %q", e.Type, m.Name)
			}
			seenMembers[m.Name] = struct{}{}
		}
	}
	return nil
}

func validateMethodSpecs(kind string, specs []MethodSpec) error {
	seen := make(map[string]struct{}, len(specs))
	for _, s := range specs {
		if !isValidWireName(s.Name) {
			return fmt.Errorf("bridge: invalid %s name %q", kind, s.Name)
		}
		if s.Request == nil || s.Response == nil {
			return fmt.Errorf("bridge: %s %q has nil request or response type", kind, s.Name)
		}
		if _, dup := seen[s.Name]; dup {
			return fmt.Errorf("bridge: duplicate %s name %q", kind, s.Name)
		}
		seen[s.Name] = struct{}{}
	}
	return nil
}

func validateEventSpecs(kind string, specs []EventSpec) error {
	seen := make(map[string]struct{}, len(specs))
	for _, s := range specs {
		if !isValidWireName(s.Name) {
			return fmt.Errorf("bridge: invalid %s name %q", kind, s.Name)
		}
		if s.Payload == nil {
			return fmt.Errorf("bridge: %s %q has nil payload type", kind, s.Name)
		}
		if _, dup := seen[s.Name]; dup {
			return fmt.Errorf("bridge: duplicate %s name %q", kind, s.Name)
		}
		seen[s.Name] = struct{}{}
	}
	return nil
}

func isValidWireName(name string) bool {
	if name == "" {
		return false
	}
	for _, r := range name {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}
