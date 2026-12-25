package protocol_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/fstest"

	"ekesti.dev/etch-webview/protocol"
)

func TestServeSchemeRedirectsBothPaths(t *testing.T) {
	t.Parallel()

	// Helper running the same assertion against both ServeSchemeRequest and ServeSchemeStream.
	runBoth := func(t *testing.T, handler http.Handler, req protocol.SchemeRequest, check func(t *testing.T, mode string, status int, hdr http.Header, body string, err error)) {
		t.Helper()
		resp, err := protocol.ServeSchemeRequest(context.Background(), handler, req)
		if resp != nil {
			check(t, "request", resp.StatusCode, resp.Header, string(resp.Body), err)
		} else {
			check(t, "request", 0, nil, "", err)
		}

		rec := &testStreamResponder{}
		serr := protocol.ServeSchemeStream(context.Background(), handler, req, rec)
		check(t, "stream", rec.status, rec.header, rec.body.String(), serr)
		if serr != nil && rec.failed == nil {
			t.Errorf("stream: returned err=%v without calling responder.Fail", serr)
		}
		if serr == nil && !rec.finished {
			t.Errorf("stream: returned nil err without calling responder.Finish")
		}
	}

	t.Run("http_FileServer_index_html_301_to_200", func(t *testing.T) {
		t.Parallel()
		memFS := fstest.MapFS{
			"index.html": {Data: []byte("<!doctype html><html><body>hello-embed</body></html>")},
			"app.js":     {Data: []byte("window.ok = true;")},
		}
		fsHandler := http.FileServer(http.FS(memFS))

		runBoth(t, fsHandler, protocol.SchemeRequest{
			URL: "app://localhost/index.html",
		}, func(t *testing.T, mode string, status int, hdr http.Header, body string, err error) {
			if err != nil {
				t.Fatalf("%s: unexpected err: %v", mode, err)
			}
			if status != http.StatusOK {
				t.Fatalf("%s: status = %d, want 200", mode, status)
			}
			if !strings.Contains(body, "hello-embed") {
				t.Fatalf("%s: body = %q, want hello-embed", mode, body)
			}
			if ct := hdr.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
				t.Fatalf("%s: Content-Type = %q, want text/html", mode, ct)
			}
		})
	})

	t.Run("relative_multi_hop_up_to_5", func(t *testing.T) {
		t.Parallel()
		mux := http.NewServeMux()
		mux.HandleFunc("/h0", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "h1", http.StatusMovedPermanently) })
		mux.HandleFunc("/h1", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/h2", http.StatusFound) })
		mux.HandleFunc("/h2", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "./h3?ok=1", http.StatusSeeOther) })
		mux.HandleFunc("/h3", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "app://localhost/h4", http.StatusTemporaryRedirect)
		})
		mux.HandleFunc("/h4", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/final#ignored", http.StatusPermanentRedirect)
		})
		mux.HandleFunc("/final", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "reached-final")
		})

		runBoth(t, mux, protocol.SchemeRequest{URL: "app://localhost/h0"}, func(t *testing.T, mode string, status int, _ http.Header, body string, err error) {
			if err != nil || status != http.StatusOK || body != "reached-final" {
				t.Fatalf("%s: got (status=%d, body=%q, err=%v), want (200, reached-final, nil)", mode, status, body, err)
			}
		})
	})

	t.Run("exceeds_max_5_hops", func(t *testing.T) {
		t.Parallel()
		mux := http.NewServeMux()
		mux.HandleFunc("/h0", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/h1", http.StatusFound) })
		mux.HandleFunc("/h1", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/h2", http.StatusFound) })
		mux.HandleFunc("/h2", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/h3", http.StatusFound) })
		mux.HandleFunc("/h3", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/h4", http.StatusFound) })
		mux.HandleFunc("/h4", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/h5", http.StatusFound) })
		mux.HandleFunc("/h5", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/h6", http.StatusFound) })
		mux.HandleFunc("/h6", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "too-far") })

		runBoth(t, mux, protocol.SchemeRequest{URL: "app://localhost/h0"}, func(t *testing.T, mode string, status int, _ http.Header, _ string, err error) {
			if !errors.Is(err, protocol.ErrTooManyRedirects) {
				t.Fatalf("%s: err = %v (status=%d), want ErrTooManyRedirects", mode, err, status)
			}
		})
	})

	t.Run("cycle_detection", func(t *testing.T) {
		t.Parallel()
		mux := http.NewServeMux()
		mux.HandleFunc("/a", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/b", http.StatusFound) })
		mux.HandleFunc("/b", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/a", http.StatusFound) })

		runBoth(t, mux, protocol.SchemeRequest{URL: "app://localhost/a"}, func(t *testing.T, mode string, _ int, _ http.Header, _ string, err error) {
			if !errors.Is(err, protocol.ErrTooManyRedirects) {
				t.Fatalf("%s: err = %v, want ErrTooManyRedirects on cycle", mode, err)
			}
		})
	})

	t.Run("method_and_body_semantics", func(t *testing.T) {
		t.Parallel()
		mux := http.NewServeMux()
		mux.HandleFunc("/301", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/inspect", http.StatusMovedPermanently)
		})
		mux.HandleFunc("/302", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/inspect", http.StatusFound) })
		mux.HandleFunc("/303", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/inspect", http.StatusSeeOther) })
		mux.HandleFunc("/307", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/inspect", http.StatusTemporaryRedirect)
		})
		mux.HandleFunc("/308", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/inspect", http.StatusPermanentRedirect)
		})
		// Post/Redirect/Get to the same URL must NOT be flagged as a cycle!
		mux.HandleFunc("/prg", func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				http.Redirect(w, r, "/prg", http.StatusSeeOther)
				return
			}
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "prg-get-ok")
		})
		mux.HandleFunc("/inspect", func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("X-Method", r.Method)
			w.Header().Set("X-Req-CT", r.Header.Get("Content-Type"))
			w.Header().Set("X-Req-Auth", r.Header.Get("X-Custom"))
			_, _ = w.Write(b)
		})

		cases := []struct {
			name       string
			method     string
			path       string
			wantMethod string
			wantBody   string
			wantReqCT  string
		}{
			{"301_POST_to_GET", http.MethodPost, "/301", http.MethodGet, "", ""},
			{"302_POST_to_GET", http.MethodPost, "/302", http.MethodGet, "", ""},
			{"303_POST_to_GET", http.MethodPost, "/303", http.MethodGet, "", ""},
			{"303_PUT_to_GET", http.MethodPut, "/303", http.MethodGet, "", ""},
			{"303_HEAD_kept", http.MethodHead, "/303", http.MethodHead, "", "application/json"},
			{"307_POST_preserved", http.MethodPost, "/307", http.MethodPost, `{"k":1}`, "application/json"},
			{"308_POST_preserved", http.MethodPost, "/308", http.MethodPost, `{"k":1}`, "application/json"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				req := protocol.SchemeRequest{
					Method: tc.method,
					URL:    "app://localhost" + tc.path,
					Header: http.Header{
						"Content-Type": {"application/json"},
						"X-Custom":     {"keep"},
					},
					Body: []byte(`{"k":1}`),
				}
				runBoth(t, mux, req, func(t *testing.T, mode string, status int, hdr http.Header, body string, err error) {
					if err != nil {
						t.Fatalf("%s: err = %v", mode, err)
					}
					if status != http.StatusOK {
						t.Fatalf("%s: status = %d, want 200", mode, status)
					}
					if got := hdr.Get("X-Method"); got != tc.wantMethod {
						t.Fatalf("%s: method = %q, want %q", mode, got, tc.wantMethod)
					}
					if body != tc.wantBody {
						t.Fatalf("%s: body = %q, want %q", mode, body, tc.wantBody)
					}
					if got := hdr.Get("X-Req-CT"); got != tc.wantReqCT {
						t.Fatalf("%s: req Content-Type = %q, want %q", mode, got, tc.wantReqCT)
					}
					if got := hdr.Get("X-Req-Auth"); got != "keep" {
						t.Fatalf("%s: custom header lost: %q", mode, got)
					}
				})
			})
		}

		// Verify PRG (POST /prg -> 303 /prg -> GET /prg) succeeds.
		runBoth(t, mux, protocol.SchemeRequest{
			Method: http.MethodPost,
			URL:    "app://localhost/prg",
			Body:   []byte("form=1"),
		}, func(t *testing.T, mode string, status int, _ http.Header, body string, err error) {
			if err != nil || status != http.StatusOK || body != "prg-get-ok" {
				t.Fatalf("%s: PRG got (status=%d, body=%q, err=%v)", mode, status, body, err)
			}
		})
	})

	t.Run("cross_scheme_not_followed", func(t *testing.T) {
		t.Parallel()
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://example.com/landing", http.StatusFound)
		})
		runBoth(t, handler, protocol.SchemeRequest{URL: "app://localhost/out"}, func(t *testing.T, mode string, status int, hdr http.Header, _ string, err error) {
			if err != nil {
				t.Fatalf("%s: unexpected err = %v", mode, err)
			}
			if status != http.StatusFound {
				t.Fatalf("%s: status = %d, want 302", mode, status)
			}
			if got := hdr.Get("Location"); got != "https://example.com/landing" {
				t.Fatalf("%s: Location = %q, want https://example.com/landing", mode, got)
			}
		})
	})

	t.Run("missing_location_returned_as_is", func(t *testing.T) {
		t.Parallel()
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusFound)
		})
		runBoth(t, handler, protocol.SchemeRequest{URL: "app://localhost/noloc"}, func(t *testing.T, mode string, status int, _ http.Header, _ string, err error) {
			if err != nil || status != http.StatusFound {
				t.Fatalf("%s: got (status=%d, err=%v), want (302, nil)", mode, status, err)
			}
		})
	})

	t.Run("range_slicing_after_redirect", func(t *testing.T) {
		t.Parallel()
		mux := http.NewServeMux()
		mux.HandleFunc("/old.bin", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/new.bin", http.StatusMovedPermanently)
		})
		mux.HandleFunc("/new.bin", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("abcdefghij"))
		})
		resp, err := protocol.ServeSchemeRequest(context.Background(), mux, protocol.SchemeRequest{
			URL:    "app://localhost/old.bin",
			Header: http.Header{"Range": {"bytes=2-5"}},
		})
		if err != nil || resp.StatusCode != http.StatusPartialContent || string(resp.Body) != "cdef" {
			t.Fatalf("range after redirect: resp=%+v err=%v", resp, err)
		}
	})
}

func TestWithCSPMiddleware(t *testing.T) {
	t.Parallel()

	if !strings.Contains(protocol.DefaultAppCSP, "default-src 'self'") ||
		!strings.Contains(protocol.DefaultAppCSP, "script-src 'self'") ||
		!strings.Contains(protocol.DefaultAppCSP, "object-src 'none'") {
		t.Fatalf("unexpected DefaultAppCSP: %q", protocol.DefaultAppCSP)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/default", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	})
	mux.HandleFunc("/custom", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'none'")
		_, _ = io.WriteString(w, "custom")
	})
	mux.HandleFunc("/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "part1-")
		if flusher != nil {
			flusher.Flush()
		}
		_, _ = io.WriteString(w, "part2")
	})
	mux.HandleFunc("/empty", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	wrapped := protocol.WithCSP("", mux) // empty policy uses DefaultAppCSP

	// 1. Default CSP injected when handler sets none.
	resp, err := protocol.ServeSchemeRequest(context.Background(), wrapped, protocol.SchemeRequest{URL: "app://localhost/default"})
	if err != nil {
		t.Fatalf("ServeSchemeRequest /default: %v", err)
	}
	if got := resp.Header.Get("Content-Security-Policy"); got != protocol.DefaultAppCSP {
		t.Fatalf("CSP = %q, want DefaultAppCSP", got)
	}

	// 2. Handler-provided CSP is NEVER clobbered.
	resp, err = protocol.ServeSchemeRequest(context.Background(), wrapped, protocol.SchemeRequest{URL: "app://localhost/custom"})
	if err != nil {
		t.Fatalf("ServeSchemeRequest /custom: %v", err)
	}
	if vals := resp.Header.Values("Content-Security-Policy"); len(vals) != 1 || vals[0] != "default-src 'none'" {
		t.Fatalf("custom CSP clobbered: %v", vals)
	}

	// 3. Explicit custom policy + streaming Flusher + ServeSchemeStream.
	customPolicy := "default-src 'self'; img-src https:"
	rec := &testStreamResponder{}
	if err := protocol.ServeSchemeStream(context.Background(), protocol.WithCSP(customPolicy, mux), protocol.SchemeRequest{URL: "app://localhost/stream"}, rec); err != nil {
		t.Fatalf("ServeSchemeStream /stream: %v", err)
	}
	if rec.header.Get("Content-Security-Policy") != customPolicy || rec.body.String() != "part1-part2" {
		t.Fatalf("stream CSP result = (csp=%q, body=%q)", rec.header.Get("Content-Security-Policy"), rec.body.String())
	}

	// 4. Works seamlessly with http.FileServer redirects!
	memFS := fstest.MapFS{"index.html": {Data: []byte("<h1>hi</h1>")}}
	fsWrapped := protocol.WithCSP(protocol.DefaultAppCSP, http.FileServer(http.FS(memFS)))
	resp, err = protocol.ServeSchemeRequest(context.Background(), fsWrapped, protocol.SchemeRequest{URL: "app://localhost/index.html"})
	if err != nil || resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Security-Policy") != protocol.DefaultAppCSP {
		t.Fatalf("WithCSP + FileServer redirect: resp=%+v err=%v", resp, err)
	}

	// 5. 204 No Content still carries CSP header; nil handler degrades cleanly to 404 with CSP.
	resp, err = protocol.ServeSchemeRequest(context.Background(), wrapped, protocol.SchemeRequest{URL: "app://localhost/empty"})
	if err != nil || resp.StatusCode != http.StatusNoContent || resp.Header.Get("Content-Security-Policy") != protocol.DefaultAppCSP {
		t.Fatalf("204 CSP: resp=%+v err=%v", resp, err)
	}
	resp, err = protocol.ServeSchemeRequest(context.Background(), protocol.WithCSP(protocol.DefaultAppCSP, nil), protocol.SchemeRequest{URL: "app://localhost/missing"})
	if err != nil || resp.StatusCode != http.StatusNotFound || resp.Header.Get("Content-Security-Policy") != protocol.DefaultAppCSP {
		t.Fatalf("nil handler WithCSP: resp=%+v err=%v", resp, err)
	}
}
