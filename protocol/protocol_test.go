package protocol_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"ekesti.dev/etch-webview/protocol"
)

func TestSentinelErrorsDistinct(t *testing.T) {
	t.Parallel()

	errs := []error{
		protocol.ErrRuntimeUnavailable,
		protocol.ErrUnsupported,
		protocol.ErrClosed,
		protocol.ErrUntrustedOrigin,
		protocol.ErrInvalidColor,
		protocol.ErrInvalidScheme,
		protocol.ErrEvalFailed,
		protocol.ErrNavigated,
		protocol.ErrTooManyRedirects,
	}
	for i := range errs {
		if errs[i] == nil {
			t.Fatalf("error %d is nil", i)
		}
		for j := i + 1; j < len(errs); j++ {
			if errors.Is(errs[i], errs[j]) {
				t.Fatalf("errors %d and %d unexpectedly match", i, j)
			}
		}
	}

	evalErr := &protocol.EvalError{Message: "ReferenceError: x is not defined"}
	if !errors.Is(evalErr, protocol.ErrEvalFailed) {
		t.Fatal("EvalError must unwrap to ErrEvalFailed")
	}
}

func TestParseColorAndLightDark(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in   string
		want protocol.Color
	}{
		{"transparent", protocol.Color{0, 0, 0, 0}},
		{"  TRANSPARENT ", protocol.Color{0, 0, 0, 0}},
		{"#f0a", protocol.Color{255, 0, 170, 255}},
		{"#f0a8", protocol.Color{255, 0, 170, 136}},
		{"#0f172a", protocol.Color{15, 23, 42, 255}},
		{"#0f172a80", protocol.Color{15, 23, 42, 128}},
		{"rgb(10, 20, 30)", protocol.Color{10, 20, 30, 255}},
		{"rgba(10, 20, 30, 0.5)", protocol.Color{10, 20, 30, 128}},
		{"rgb(100%, 0%, 50%)", protocol.Color{255, 0, 128, 255}},
		{"rgb(15 23 42 / 50%)", protocol.Color{15, 23, 42, 128}},
		{"rgba(15 23 42 / 0)", protocol.Color{15, 23, 42, 0}},
		{"rgb(300, -5, 128)", protocol.Color{255, 0, 128, 255}},
	}
	for _, tc := range tests {
		got, err := protocol.ParseColor(tc.in)
		if err != nil {
			t.Errorf("ParseColor(%q) err = %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseColor(%q) = %+v, want %+v", tc.in, got, tc.want)
		}
	}

	invalid := []string{
		"", "#", "#12", "#12345", "#1234567", "#zzzzzz",
		"rgb()", "rgb(1, 2)", "rgb(1, 2, 3, 4, 5)",
		"rgb(1, 2, 3 / 0.5)", "rgb(1 2 3 / 0.5 / 0.2)",
		"rgb(NaN, 0, 0)", "hsl(0, 100%, 50%)", "red",
	}
	for _, in := range invalid {
		if _, err := protocol.ParseColor(in); !errors.Is(err, protocol.ErrInvalidColor) {
			t.Errorf("ParseColor(%q) err = %v, want ErrInvalidColor", in, err)
		}
	}

	bg, err := protocol.ParseBackground("light-dark(#ffffff, rgba(15, 23, 42, 0.5))")
	if err != nil {
		t.Fatalf("ParseBackground: %v", err)
	}
	if !bg.Adaptive {
		t.Fatal("expected Adaptive=true for light-dark()")
	}
	if got := bg.Resolve(false); got != (protocol.Color{255, 255, 255, 255}) {
		t.Fatalf("light color = %+v", got)
	}
	if got := bg.Resolve(true); got != (protocol.Color{15, 23, 42, 128}) {
		t.Fatalf("dark color = %+v", got)
	}
	r, g, b, a := bg.Dark.RGBA64()
	if r < 0.05 || g < 0.08 || b < 0.16 || a < 0.49 || a > 0.51 {
		t.Fatalf("RGBA64 unexpected: %v %v %v %v", r, g, b, a)
	}

	if _, err := protocol.ParseBackground("light-dark(#fff)"); !errors.Is(err, protocol.ErrInvalidColor) {
		t.Fatalf("malformed light-dark err = %v, want ErrInvalidColor", err)
	}
	if _, err := protocol.ParseBackground("light-dark(#fff, #000, #111)"); !errors.Is(err, protocol.ErrInvalidColor) {
		t.Fatalf("3-arg light-dark err = %v, want ErrInvalidColor", err)
	}
}

func TestOriginOfAndOriginAllowed(t *testing.T) {
	t.Parallel()

	originTests := []struct {
		raw  string
		want string
	}{
		{"https://Example.COM:443/path?q=1", "https://example.com"},
		{"http://Example.COM:80/a", "http://example.com"},
		{"https://example.com:8443/a", "https://example.com:8443"},
		{"app://LocalHost/index.html", "app://localhost"},
		{"app://MyApp:8080/foo", "app://myapp:8080"},
		{"http://[::1]:8080/x", "http://[::1]:8080"},
		{"http://[::1]:80/x", "http://[::1]"},
		{"blob:https://example.com/1234-5678", "https://example.com"},
		{"about:blank", "null"},
		{"data:text/html,<h1>hi</h1>", "null"},
		{"file:///tmp/index.html", "null"},
		{"javascript:void(0)", "null"},
		{"", "null"},
	}
	for _, tc := range originTests {
		if got := protocol.OriginOf(tc.raw); got != tc.want {
			t.Errorf("OriginOf(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	// Empty trusted list permits all (including opaque inline LoadHTML).
	if !protocol.OriginAllowed("", nil) || !protocol.OriginAllowed("https://any.example", nil) {
		t.Fatal("empty trusted list should allow origins")
	}

	trusted := []string{"app://localhost", "https://Example.com:443/", "custom://*", "https://*.trusted.dev"}
	allowed := []string{
		"app://localhost",
		"app://LOCALHOST/page",
		"https://example.com",
		"custom://assets",
		"custom://viewer",
		"https://api.trusted.dev",
		"https://a.b.trusted.dev",
	}
	for _, o := range allowed {
		if !protocol.OriginAllowed(o, trusted) {
			t.Errorf("OriginAllowed(%q) = false, want true", o)
		}
	}

	denied := []string{
		"",
		"null",
		"https://evil.example",
		"http://example.com",
		"https://trusted.dev",
		"https://eviltrusted.dev",
		"https://api.trusted.dev:8443",
		"app://other",
	}
	for _, o := range denied {
		if protocol.OriginAllowed(o, trusted) {
			t.Errorf("OriginAllowed(%q) = true, want false", o)
		}
	}

	if !protocol.OriginAllowed("", []string{"null"}) {
		t.Fatal("explicit null trusted entry should allow empty/opaque origin")
	}
	if !protocol.OriginAllowed("", []string{"*"}) {
		t.Fatal("wildcard * should allow any origin")
	}
}

func TestValidateSchemeAndMergeUserScripts(t *testing.T) {
	t.Parallel()

	if got, err := protocol.ValidateScheme("  App-Ui.1+v "); err != nil || got != "app-ui.1+v" {
		t.Fatalf("ValidateScheme valid = (%q, %v)", got, err)
	}
	for _, bad := range []string{"", "1app", "app_1", "http", "https", "file", "about", "data"} {
		if _, err := protocol.ValidateScheme(bad); !errors.Is(err, protocol.ErrInvalidScheme) {
			t.Errorf("ValidateScheme(%q) err = %v, want ErrInvalidScheme", bad, err)
		}
	}

	existing := []protocol.UserScript{
		{Source: "bridge()", Internal: true},
		{Source: "oldUser()"},
	}
	merged := protocol.MergeUserScripts(existing, []protocol.UserScript{{Source: "newUser()"}})
	if len(merged) != 2 || merged[0].Source != "bridge()" || !merged[0].Internal || merged[1].Source != "newUser()" {
		t.Fatalf("MergeUserScripts unexpected: %+v", merged)
	}
}

func TestServeSchemeRequestAndStream(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	mux.HandleFunc("/app.js", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "console.log('hello');")
	})
	mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("X-Method", r.Method)
		w.Header().Set("X-Custom", r.Header.Get("X-In"))
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write(body)
	})
	mux.HandleFunc("/data.bin", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("0123456789"))
	})
	mux.HandleFunc("/panic", func(w http.ResponseWriter, r *http.Request) {
		panic("boom")
	})

	// 1. Extension MIME sniffing (.js -> text/javascript).
	resp, err := protocol.ServeSchemeRequest(context.Background(), mux, protocol.SchemeRequest{
		URL: "app://localhost/app.js",
	})
	if err != nil {
		t.Fatalf("ServeSchemeRequest /app.js: %v", err)
	}
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.ContentType(), "text/javascript") {
		t.Fatalf("unexpected /app.js resp: status=%d ct=%q", resp.StatusCode, resp.ContentType())
	}

	// 2. POST body + custom headers.
	resp, err = protocol.ServeSchemeRequest(context.Background(), mux, protocol.SchemeRequest{
		Method: http.MethodPost,
		URL:    "app://localhost/echo",
		Header: http.Header{"X-In": {"etch"}},
		Body:   []byte("payload"),
	})
	if err != nil {
		t.Fatalf("ServeSchemeRequest /echo: %v", err)
	}
	if resp.StatusCode != http.StatusCreated || resp.Header.Get("X-Custom") != "etch" || string(resp.Body) != "payload" {
		t.Fatalf("unexpected /echo resp: %+v", resp)
	}

	// 3. Automatic single byte-range slicing on 200 OK handler.
	resp, err = protocol.ServeSchemeRequest(context.Background(), mux, protocol.SchemeRequest{
		URL:    "app://localhost/data.bin",
		Header: http.Header{"Range": {"bytes=2-5"}},
	})
	if err != nil {
		t.Fatalf("ServeSchemeRequest range: %v", err)
	}
	if resp.StatusCode != http.StatusPartialContent || string(resp.Body) != "2345" || resp.Header.Get("Content-Range") != "bytes 2-5/10" {
		t.Fatalf("unexpected range resp: status=%d cr=%q body=%q", resp.StatusCode, resp.Header.Get("Content-Range"), string(resp.Body))
	}

	// 4. Out-of-bounds range -> 416 with Content-Length: 0 even if handler set a length.
	resp, err = protocol.ServeSchemeRequest(context.Background(), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "10")
		_, _ = w.Write([]byte("0123456789"))
	}), protocol.SchemeRequest{
		URL:    "app://localhost/data.bin",
		Header: http.Header{"Range": {"bytes=20-30"}},
	})
	if err != nil || resp.StatusCode != http.StatusRequestedRangeNotSatisfiable || resp.Header.Get("Content-Length") != "0" {
		t.Fatalf("unexpected 416 resp: status=%v cl=%q err=%v", resp, resp.Header.Get("Content-Length"), err)
	}

	// 5. Panic recovery -> 500 + non-nil error.
	resp, err = protocol.ServeSchemeRequest(context.Background(), mux, protocol.SchemeRequest{
		URL: "app://localhost/panic",
	})
	if err == nil || resp == nil || resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("panic recovery failed: resp=%+v err=%v", resp, err)
	}

	// 6. ClampOpenRange.
	if got := protocol.ClampOpenRange("bytes=100-", 1024); got != "bytes=100-1123" {
		t.Fatalf("ClampOpenRange = %q", got)
	}
	if got := protocol.ClampOpenRange("bytes=100-200", 1024); got != "bytes=100-200" {
		t.Fatalf("ClampOpenRange closed range modified: %q", got)
	}

	// 7. Streaming responder.
	rec := &testStreamResponder{}
	if err := protocol.ServeSchemeStream(context.Background(), mux, protocol.SchemeRequest{
		URL: "app://localhost/app.js",
	}, rec); err != nil {
		t.Fatalf("ServeSchemeStream: %v", err)
	}
	if rec.status != 200 || !rec.finished || rec.body.String() != "console.log('hello');" {
		t.Fatalf("unexpected stream result: %+v", rec)
	}

	// 8. FindSchemeHandler.
	h, ok := protocol.FindSchemeHandler([]protocol.SchemeHandler{{Scheme: "App", Handler: mux}}, "app://localhost/app.js")
	if !ok || h == nil {
		t.Fatal("FindSchemeHandler failed case-insensitive match")
	}
}

func TestEvalWrappingAndUnwrapping(t *testing.T) {
	t.Parallel()

	if !strings.Contains(protocol.WrapEvalExpression("1 + 1;"), "1 + 1") {
		t.Fatal("WrapEvalExpression missing expression")
	}
	if !strings.Contains(protocol.WrapAsyncEvalBody("return await Promise.resolve(42);"), "Promise.resolve(42)") {
		t.Fatal("WrapAsyncEvalBody missing body")
	}

	// Direct envelope (WKWebView / WPE).
	got, err := protocol.UnwrapEvalResult(`{"ok":true,"v":{"a":1}}`)
	if err != nil || got != `{"a":1}` {
		t.Fatalf("UnwrapEvalResult direct = (%q, %v)", got, err)
	}
	// Double-quoted JSON string envelope (WebView2 ExecuteScript).
	got, err = protocol.UnwrapEvalResult(`"{\"ok\":true,\"v\":\"hi\"}"`)
	if err != nil || got != `"hi"` {
		t.Fatalf("UnwrapEvalResult double-quoted = (%q, %v)", got, err)
	}
	// Null / undefined.
	got, err = protocol.UnwrapEvalResult(`{"ok":true,"v":null}`)
	if err != nil || got != "null" {
		t.Fatalf("UnwrapEvalResult null = (%q, %v)", got, err)
	}
	// JS exception.
	_, err = protocol.UnwrapEvalResult(`{"ok":false,"e":"TypeError: bad"}`)
	if !errors.Is(err, protocol.ErrEvalFailed) || !strings.Contains(err.Error(), "TypeError: bad") {
		t.Fatalf("UnwrapEvalResult error = %v", err)
	}
	// Navigated away.
	_, err = protocol.UnwrapEvalResult(`{"left":true}`)
	if !errors.Is(err, protocol.ErrNavigated) {
		t.Fatalf("UnwrapEvalResult left = %v, want ErrNavigated", err)
	}
	// Bare "" or "null" (e.g. WebView2 ExecuteScript syntax error) -> ErrEvalFailed.
	for _, bare := range []string{"", "null"} {
		if _, err := protocol.UnwrapEvalResult(bare); !errors.Is(err, protocol.ErrEvalFailed) {
			t.Fatalf("UnwrapEvalResult(%q) err = %v, want ErrEvalFailed", bare, err)
		}
	}
}

type testStreamResponder struct {
	status   int
	header   http.Header
	body     bytes.Buffer
	finished bool
	failed   error
}

func (r *testStreamResponder) WriteHeader(code int, h http.Header) error {
	r.status = code
	r.header = h.Clone()
	return nil
}

func (r *testStreamResponder) WriteChunk(p []byte) error {
	_, _ = r.body.Write(slices.Clone(p))
	return nil
}

func (r *testStreamResponder) Finish() error {
	r.finished = true
	return nil
}

func (r *testStreamResponder) Fail(err error) {
	r.failed = err
}
