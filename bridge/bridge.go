// Package bridge implements a secret-authenticated bidirectional JS <-> Go
// RPC and event protocol layered on top of protocol.Page. It depends only on
// protocol and the Go standard library.
package bridge

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"ekesti.dev/etch-webview/protocol"
)

//go:embed bridge.js
var bridgeScriptSource string

// Handler handles a JS -> Go RPC invocation for a bound method name.
type Handler func(ctx context.Context, params json.RawMessage) (any, error)

// EventHandler handles a fire-and-forget JS -> Go event posted by
// window.__etchWebView.emit(name, payload).
type EventHandler func(ctx context.Context, payload json.RawMessage)

// Config configures a Bridge instance.
type Config struct {
	// TrustedOrigins restricts incoming JS messages to matching origins via
	// protocol.OriginAllowed. If empty, all origins are accepted (still
	// requiring the cryptographic per-view bridge secret).
	TrustedOrigins []string
	// SendJS evaluates JavaScript inside the target page to deliver RPC
	// replies, Go -> JS calls, and Go -> JS events.
	SendJS func(js string) error
}

type outboundEnvelope struct {
	Type   string `json:"t"`
	ID     uint64 `json:"id,omitempty"`
	OK     *bool  `json:"ok,omitempty"`
	Method string `json:"m,omitempty"`
	Name   string `json:"n,omitempty"`
	Params any    `json:"p,omitempty"`
	Result any    `json:"r,omitempty"`
	Error  string `json:"e,omitempty"`
}

type inboundEnvelope struct {
	Type   string          `json:"t"`
	ID     uint64          `json:"id,omitempty"`
	OK     *bool           `json:"ok,omitempty"`
	Method string          `json:"m,omitempty"`
	Name   string          `json:"n,omitempty"`
	Params json.RawMessage `json:"p,omitempty"`
	Result json.RawMessage `json:"r,omitempty"`
	Error  string          `json:"e,omitempty"`
}

type eventEntry struct {
	id uint64
	fn EventHandler
}

type callReply struct {
	raw json.RawMessage
	err error
}

// Bridge coordinates secret-authenticated bidirectional RPC calls and events
// between Go and page JavaScript. All methods are safe for concurrent use.
type Bridge struct {
	secret string
	sendJS func(string) error

	mu       sync.RWMutex
	trusted  []string
	handlers map[string]Handler
	events   map[string][]eventEntry
	pending  map[uint64]chan callReply
	closed   bool

	nextID atomic.Uint64
}

// New creates a Bridge with a fresh 128-bit cryptographic per-view secret.
func New(cfg Config) (*Bridge, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, fmt.Errorf("bridge: generate secret: %w", err)
	}
	return &Bridge{
		secret:   hex.EncodeToString(raw[:]),
		trusted:  slices.Clone(cfg.TrustedOrigins),
		sendJS:   cfg.SendJS,
		handlers: make(map[string]Handler),
		events:   make(map[string][]eventEntry),
		pending:  make(map[uint64]chan callReply),
	}, nil
}

// Secret returns the per-view framing secret embedded in InitScript.
func (b *Bridge) Secret() string { return b.secret }

// HasSecretPrefix reports in constant time whether body begins with this
// bridge's "<secret>:" framing prefix. It allows hosts to distinguish bridge
// frames from raw user postMessage traffic without leaking timing information.
func (b *Bridge) HasSecretPrefix(body string) bool {
	if b == nil {
		return false
	}
	prefix, _, ok := strings.Cut(body, ":")
	if !ok {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(prefix), []byte(b.secret)) == 1
}

// SetTrustedOrigins replaces the origin trust policy for incoming JS messages.
func (b *Bridge) SetTrustedOrigins(origins []string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.trusted = slices.Clone(origins)
	b.mu.Unlock()
}

// IsClosed reports whether Close has been called.
func (b *Bridge) IsClosed() bool {
	if b == nil {
		return true
	}
	b.mu.RLock()
	closed := b.closed
	b.mu.RUnlock()
	return closed
}

// Bind registers a raw Go RPC handler callable from page JavaScript via
// window.__etchWebView.invoke(name, params). Pass fn == nil to unregister.
func (b *Bridge) Bind(name string, fn Handler) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	if fn == nil {
		delete(b.handlers, name)
		return
	}
	b.handlers[name] = fn
}

// BindFunc registers a strongly-typed Go RPC handler callable from JavaScript
// via window.__etchWebView.invoke(name, req). Empty or JSON null params decode
// to the zero value of Req.
func BindFunc[Req, Resp any](b *Bridge, name string, fn func(ctx context.Context, req Req) (Resp, error)) {
	if fn == nil {
		b.Bind(name, nil)
		return
	}
	b.Bind(name, func(ctx context.Context, params json.RawMessage) (any, error) {
		var req Req
		trimmed := strings.TrimSpace(string(params))
		if trimmed != "" && trimmed != "null" {
			if err := json.Unmarshal(params, &req); err != nil {
				return nil, fmt.Errorf("bridge: decode params for %q: %w", name, err)
			}
		}
		return fn(ctx, req)
	})
}

// On subscribes to fire-and-forget events posted from page JavaScript via
// window.__etchWebView.emit(name, payload). The returned function unsubscribes
// this listener and is safe to call multiple times.
func (b *Bridge) On(name string, fn EventHandler) (unsubscribe func()) {
	if b == nil || fn == nil || name == "" {
		return func() {}
	}
	id := b.nextID.Add(1)
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return func() {}
	}
	b.events[name] = append(b.events[name], eventEntry{id: id, fn: fn})
	b.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			list := b.events[name]
			for i, ent := range list {
				if ent.id == id {
					list = slices.Delete(list, i, i+1)
					if len(list) == 0 {
						delete(b.events, name)
					} else {
						b.events[name] = list
					}
					return
				}
			}
		})
	}
}

// OnEvent registers a strongly-typed listener for JS -> Go events posted via
// window.__etchWebView.emit(name, payload). Malformed payloads are ignored.
func OnEvent[Payload any](b *Bridge, name string, fn func(ctx context.Context, payload Payload)) (unsubscribe func()) {
	if fn == nil {
		return func() {}
	}
	return b.On(name, func(ctx context.Context, raw json.RawMessage) {
		var payload Payload
		trimmed := strings.TrimSpace(string(raw))
		if trimmed != "" && trimmed != "null" {
			if err := json.Unmarshal(raw, &payload); err != nil {
				return
			}
		}
		fn(ctx, payload)
	})
}

// Emit pushes a named event payload from Go into page JavaScript listeners
// registered with window.__etchWebView.on(name, fn).
func (b *Bridge) Emit(name string, payload any) error {
	if b == nil || b.IsClosed() || b.sendJS == nil {
		return protocol.ErrClosed
	}
	return b.deliverEnvelope(outboundEnvelope{
		Type:   "event",
		Name:   name,
		Result: payload,
	})
}

// Call invokes a JavaScript handler registered with
// window.__etchWebView.handle(method, fn) and awaits its async result, honoring
// ctx cancellation and Bridge.Close.
func (b *Bridge) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if b == nil || b.sendJS == nil {
		return nil, protocol.ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	id := b.nextID.Add(1)
	ch := make(chan callReply, 1)

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, protocol.ErrClosed
	}
	b.pending[id] = ch
	b.mu.Unlock()

	if err := b.deliverEnvelope(outboundEnvelope{
		Type:   "call",
		ID:     id,
		Method: method,
		Params: params,
	}); err != nil {
		b.removePending(id)
		return nil, err
	}

	select {
	case rep := <-ch:
		return rep.raw, rep.err
	case <-ctx.Done():
		b.removePending(id)
		return nil, ctx.Err()
	}
}

// Invoke calls a JavaScript handler registered via window.__etchWebView.handle
// and JSON-decodes its response into Resp.
func Invoke[Resp any](ctx context.Context, b *Bridge, method string, params any) (Resp, error) {
	var zero Resp
	raw, err := b.Call(ctx, method, params)
	if err != nil {
		return zero, err
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return zero, nil
	}
	var out Resp
	if err := json.Unmarshal(raw, &out); err != nil {
		return zero, fmt.Errorf("bridge: decode response for %q: %w", method, err)
	}
	return out, nil
}

// InitScript returns the DocumentStart JavaScript bootstrap installing
// window.__etchWebView with this bridge's cryptographic secret captured only
// inside an isolated closure. Safe to re-inject across navigations.
func (b *Bridge) InitScript() string {
	cfg, _ := json.Marshal(struct {
		Secret string `json:"secret"`
	}{Secret: b.secret})
	return strings.TrimSpace(bridgeScriptSource) + "(" + string(cfg) + ");"
}

// HandleRawMessage validates origin trust and constant-time secret framing,
// then dispatches an inbound JS message to the registered RPC handler, event
// listener, or pending Go -> JS call waiter.
func (b *Bridge) HandleRawMessage(ctx context.Context, msg protocol.MessageEvent) error {
	if b == nil {
		return protocol.ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}

	b.mu.RLock()
	closed := b.closed
	trusted := b.trusted
	b.mu.RUnlock()
	if closed {
		return protocol.ErrClosed
	}
	if !protocol.OriginAllowed(msg.Origin, trusted) {
		return protocol.ErrUntrustedOrigin
	}
	prefix, body, ok := strings.Cut(msg.Body, ":")
	if !ok || subtle.ConstantTimeCompare([]byte(prefix), []byte(b.secret)) != 1 {
		return protocol.ErrUntrustedOrigin
	}

	var env inboundEnvelope
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		return fmt.Errorf("bridge: decode message: %w", err)
	}

	switch env.Type {
	case "call":
		b.mu.RLock()
		h := b.handlers[env.Method]
		isClosed := b.closed
		b.mu.RUnlock()
		if isClosed {
			return protocol.ErrClosed
		}
		if h == nil {
			return b.reply(env.ID, nil, fmt.Errorf("unknown method %q", env.Method))
		}
		res, callErr := invokeHandlerSafely(ctx, h, env.Params)
		return b.reply(env.ID, res, callErr)

	case "event":
		b.mu.RLock()
		isClosed := b.closed
		list := slices.Clone(b.events[env.Name])
		b.mu.RUnlock()
		if isClosed {
			return protocol.ErrClosed
		}
		payload := env.Params
		if len(payload) == 0 {
			payload = env.Result
		}
		for _, ent := range list {
			invokeEventSafely(ctx, ent.fn, payload)
		}
		return nil

	case "reply":
		ch := b.takePending(env.ID)
		if ch != nil {
			var repErr error
			if env.Error != "" {
				repErr = errors.New(env.Error)
			} else if env.OK != nil && !*env.OK {
				repErr = errors.New("bridge: js handler failed")
			}
			raw := env.Result
			if len(raw) == 0 {
				raw = env.Params
			}
			ch <- callReply{raw: raw, err: repErr}
		}
		return nil

	default:
		return fmt.Errorf("bridge: unsupported message type %q", env.Type)
	}
}

func invokeHandlerSafely(ctx context.Context, h Handler, params json.RawMessage) (res any, err error) {
	defer func() {
		if r := recover(); r != nil {
			res = nil
			err = fmt.Errorf("bridge: handler panic: %v", r)
		}
	}()
	return h(ctx, params)
}

func invokeEventSafely(ctx context.Context, fn EventHandler, payload json.RawMessage) {
	defer func() {
		_ = recover()
	}()
	fn(ctx, payload)
}

func (b *Bridge) reply(id uint64, result any, callErr error) error {
	if b.sendJS == nil || id == 0 || b.IsClosed() {
		return nil
	}
	okVal := callErr == nil
	env := outboundEnvelope{
		Type:   "reply",
		ID:     id,
		OK:     &okVal,
		Result: result,
	}
	if callErr != nil {
		env.Error = callErr.Error()
		env.Result = nil
	}
	return b.deliverEnvelope(env)
}

func (b *Bridge) deliverEnvelope(env outboundEnvelope) error {
	raw, err := json.Marshal(env)
	if err != nil {
		return err
	}
	return b.sendJS("window.__etchWebView&&window.__etchWebView.receive(" + string(raw) + ");")
}

func (b *Bridge) takePending(id uint64) chan callReply {
	b.mu.Lock()
	defer b.mu.Unlock()
	ch := b.pending[id]
	delete(b.pending, id)
	return ch
}

func (b *Bridge) removePending(id uint64) {
	b.mu.Lock()
	delete(b.pending, id)
	b.mu.Unlock()
}

// Close cancels all pending Go -> JS calls with protocol.ErrClosed, releases
// registered handlers and listeners, and prevents further message dispatch.
func (b *Bridge) Close() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	pending := b.pending
	b.pending = nil
	b.handlers = nil
	b.events = nil
	b.mu.Unlock()

	for _, ch := range pending {
		ch <- callReply{err: protocol.ErrClosed}
	}
	return nil
}
