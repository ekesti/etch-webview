// Package bridge implements a secret-authenticated bidirectional JS <-> Go
// RPC and event protocol layered on top of protocol.Page.
package bridge

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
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

// Handler handles a JS -> Go RPC invocation for a bound method name.
type Handler func(ctx context.Context, params json.RawMessage) (any, error)

// Config configures a Bridge instance.
type Config struct {
	// TrustedOrigins restricts incoming JS messages to exact matching origins.
	// If empty, all origins are accepted (suitable only for controlled local content).
	TrustedOrigins []string
	// SendJS evaluates JavaScript inside the target page to deliver RPC
	// responses and Go -> JS events.
	SendJS func(js string) error
}

type envelope struct {
	Type   string          `json:"t"`
	ID     uint64          `json:"id,omitempty"`
	Method string          `json:"m,omitempty"`
	Name   string          `json:"n,omitempty"`
	Params json.RawMessage `json:"p,omitempty"`
	Result any             `json:"r,omitempty"`
	Error  string          `json:"e,omitempty"`
}

// Bridge coordinates secret-framed RPC calls and events between Go and page JS.
type Bridge struct {
	secret  string
	trusted []string
	sendJS  func(string) error

	mu       sync.RWMutex
	handlers map[string]Handler
	pending  map[uint64]chan callReply
	closed   bool

	nextID atomic.Uint64
}

type callReply struct {
	raw json.RawMessage
	err error
}

// New creates a Bridge with a fresh cryptographic per-view secret.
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
		pending:  make(map[uint64]chan callReply),
	}, nil
}

// Secret returns the per-view framing secret injected into the page script.
func (b *Bridge) Secret() string { return b.secret }

// Bind registers a Go RPC handler callable from page JavaScript as name.
func (b *Bridge) Bind(name string, fn Handler) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if fn == nil {
		delete(b.handlers, name)
		return
	}
	b.handlers[name] = fn
}

// Emit pushes a named event payload from Go into page JavaScript.
func (b *Bridge) Emit(name string, payload any) error {
	if b.sendJS == nil {
		return protocol.ErrClosed
	}
	raw, err := json.Marshal(envelope{Type: "event", Name: name, Result: payload})
	if err != nil {
		return err
	}
	return b.sendJS("window.__etchWebView&&window.__etchWebView.receive(" + string(raw) + ");")
}

// InitScript returns the DocumentStart JavaScript bootstrap installing
// window.__etchWebView with this bridge's secret framing.
func (b *Bridge) InitScript() string {
	cfg, _ := json.Marshal(struct {
		Secret string `json:"secret"`
	}{Secret: b.secret})
	return "(function(cfg){" +
		"if(window.__etchWebView)return;" +
		"var pending=new Map(),listeners=new Map(),seq=0;" +
		"function post(obj){" +
		"var msg=cfg.secret+':'+JSON.stringify(obj);" +
		"if(window.webkit&&window.webkit.messageHandlers&&window.webkit.messageHandlers.etch){window.webkit.messageHandlers.etch.postMessage(msg);}" +
		"else if(window.chrome&&window.chrome.webview){window.chrome.webview.postMessage(msg);}" +
		"}" +
		"window.__etchWebView={" +
		"invoke:function(m,p){return new Promise(function(res,rej){var id=++seq;pending.set(id,[res,rej]);post({t:'call',id:id,m:m,p:p});});}," +
		"on:function(n,fn){var s=listeners.get(n);if(!s){s=new Set();listeners.set(n,s);}s.add(fn);return function(){s.delete(fn);};}," +
		"receive:function(msg){" +
		"if(msg.t==='reply'){var h=pending.get(msg.id);if(!h)return;pending.delete(msg.id);msg.e?h[1](new Error(msg.e)):h[0](msg.r);}" +
		"else if(msg.t==='event'){var s=listeners.get(msg.n);if(s)s.forEach(function(fn){try{fn(msg.r);}catch(_){}});}" +
		"}" +
		"};" +
		"})(" + string(cfg) + ");"
}

// HandleRawMessage validates origin and secret framing, then dispatches an
// inbound JS message to the registered handler or pending RPC waiter.
func (b *Bridge) HandleRawMessage(ctx context.Context, msg protocol.MessageEvent) error {
	if !b.originAllowed(msg.Origin) {
		return protocol.ErrUntrustedOrigin
	}
	prefix, body, ok := strings.Cut(msg.Body, ":")
	if !ok || subtle.ConstantTimeCompare([]byte(prefix), []byte(b.secret)) != 1 {
		return protocol.ErrUntrustedOrigin
	}
	var env envelope
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		return fmt.Errorf("bridge: decode message: %w", err)
	}
	switch env.Type {
	case "call":
		b.mu.RLock()
		h := b.handlers[env.Method]
		closed := b.closed
		b.mu.RUnlock()
		if closed {
			return protocol.ErrClosed
		}
		if h == nil {
			return b.reply(env.ID, nil, fmt.Errorf("unknown method %q", env.Method))
		}
		res, err := h(ctx, env.Params)
		return b.reply(env.ID, res, err)
	case "reply":
		b.mu.Lock()
		ch := b.pending[env.ID]
		delete(b.pending, env.ID)
		b.mu.Unlock()
		if ch != nil {
			var err error
			if env.Error != "" {
				err = errors.New(env.Error)
			}
			ch <- callReply{raw: env.Params, err: err}
		}
		return nil
	default:
		return fmt.Errorf("bridge: unsupported message type %q", env.Type)
	}
}

func (b *Bridge) reply(id uint64, result any, callErr error) error {
	if b.sendJS == nil || id == 0 {
		return nil
	}
	env := envelope{Type: "reply", ID: id, Result: result}
	if callErr != nil {
		env.Error = callErr.Error()
		env.Result = nil
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return err
	}
	return b.sendJS("window.__etchWebView&&window.__etchWebView.receive(" + string(raw) + ");")
}

func (b *Bridge) originAllowed(origin string) bool {
	if len(b.trusted) == 0 {
		return true
	}
	return slices.Contains(b.trusted, origin)
}

// Close cancels all pending Go -> JS calls and stops further dispatch.
func (b *Bridge) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	pending := b.pending
	b.pending = nil
	b.mu.Unlock()
	for _, ch := range pending {
		ch <- callReply{err: protocol.ErrClosed}
	}
	return nil
}
