package protocol

import (
	"net/http"
	"strings"
)

// DefaultAppCSP is a strict Content-Security-Policy suitable for bundled
// in-process custom-scheme apps (e.g. app://localhost served from embed.FS).
// It confines scripts and connections to same-origin, permits data:/blob:
// images and media, allows inline styles for UI frameworks, and blocks
// plugins, base-uri hijacking, and framing.
const DefaultAppCSP = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; font-src 'self' data:; media-src 'self' data: blob:; connect-src 'self'; object-src 'none'; base-uri 'self'; frame-ancestors 'none'"

// WithCSP wraps next so every response carries a Content-Security-Policy header
// set to policy (or DefaultAppCSP when policy is empty or whitespace-only)
// without clobbering any Content-Security-Policy already set by next.
func WithCSP(policy string, next http.Handler) http.Handler {
	policy = strings.TrimSpace(policy)
	if policy == "" {
		policy = DefaultAppCSP
	}
	if next == nil {
		next = http.NotFoundHandler()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cw := &cspResponseWriter{
			ResponseWriter: w,
			policy:         policy,
		}
		next.ServeHTTP(cw, r)
		cw.ensureHeader()
	})
}

type cspResponseWriter struct {
	http.ResponseWriter
	policy      string
	wroteHeader bool
}

func (w *cspResponseWriter) ensureHeader() {
	if w.wroteHeader {
		return
	}
	if w.Header().Get("Content-Security-Policy") == "" {
		w.Header().Set("Content-Security-Policy", w.policy)
	}
}

func (w *cspResponseWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.ensureHeader()
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *cspResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.ensureHeader()
		w.wroteHeader = true
	}
	return w.ResponseWriter.Write(p)
}

func (w *cspResponseWriter) Flush() {
	if !w.wroteHeader {
		w.ensureHeader()
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *cspResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
