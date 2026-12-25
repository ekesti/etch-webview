package protocol

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
)

// SchemeRequest describes an incoming custom-scheme HTTP request from a WebView.
type SchemeRequest struct {
	Method string
	URL    string
	Header http.Header
	Body   []byte
}

// SchemeResponse holds the complete result of executing a SchemeRequest against
// an in-process http.Handler off the OS main thread.
type SchemeResponse struct {
	StatusCode int
	StatusText string
	Header     http.Header
	Body       []byte
}

// ContentType returns the response's Content-Type header (or application/octet-stream
// if somehow absent).
func (r *SchemeResponse) ContentType() string {
	if r == nil || r.Header == nil {
		return "application/octet-stream"
	}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		return ct
	}
	return "application/octet-stream"
}

// SchemeResponder receives streamed HTTP status, headers, and body chunks from
// ServeSchemeStream. Implementations must be safe to call from the worker
// goroutine running ServeSchemeStream (marshaling to the OS main thread when
// required by the platform WebView API).
type SchemeResponder interface {
	WriteHeader(statusCode int, header http.Header) error
	WriteChunk(p []byte) error
	Finish() error
	Fail(err error)
}

// FindSchemeHandler resolves the registered http.Handler matching rawURL's
// scheme (case-insensitively).
func FindSchemeHandler(schemes []SchemeHandler, rawURL string) (http.Handler, bool) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Scheme == "" {
		return nil, false
	}
	scheme := strings.ToLower(u.Scheme)
	for _, sh := range schemes {
		if sh.Handler != nil && strings.EqualFold(strings.TrimSpace(sh.Scheme), scheme) {
			return sh.Handler, true
		}
	}
	return nil, false
}

// ClampOpenRange narrows an open-ended byte range header ("bytes=X-") to at
// most maxBytes ("bytes=X-(X+maxBytes-1)") so media elements fetching large
// resources receive bounded 206 chunks. Non-matching headers are returned
// unchanged.
func ClampOpenRange(rangeHeader string, maxBytes int64) string {
	if maxBytes <= 0 {
		return rangeHeader
	}
	spec, ok := strings.CutPrefix(strings.TrimSpace(rangeHeader), "bytes=")
	if !ok {
		return rangeHeader
	}
	first, last, ok := strings.Cut(spec, "-")
	if !ok || last != "" || first == "" || first[0] < '0' || first[0] > '9' {
		return rangeHeader
	}
	start, err := strconv.ParseInt(first, 10, 64)
	if err != nil || start < 0 || start > (1<<63-1)-maxBytes {
		return rangeHeader
	}
	return "bytes=" + first + "-" + strconv.FormatInt(start+maxBytes-1, 10)
}

const maxSchemeRedirects = 5

type schemeRedirectKey struct {
	method string
	url    string
}

type schemeRedirectState struct {
	origScheme string
	hops       int
	visited    map[schemeRedirectKey]bool
}

func newSchemeRedirectState(method string, u *url.URL) *schemeRedirectState {
	origScheme := ""
	if u != nil {
		origScheme = strings.ToLower(u.Scheme)
	}
	st := &schemeRedirectState{
		origScheme: origScheme,
		visited:    make(map[schemeRedirectKey]bool, 4),
	}
	if u != nil {
		st.visited[schemeRedirectKey{method: method, url: canonicalRedirectURL(u)}] = true
	}
	return st
}

func canonicalRedirectURL(u *url.URL) string {
	cp := *u
	cp.Scheme = strings.ToLower(cp.Scheme)
	cp.Host = strings.ToLower(cp.Host)
	cp.Fragment = ""
	cp.RawFragment = ""
	return cp.String()
}

func isRedirectStatus(code int) bool {
	switch code {
	case http.StatusMovedPermanently,
		http.StatusFound,
		http.StatusSeeOther,
		http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect:
		return true
	}
	return false
}

// resolveRedirect determines whether a handler response should be followed
// in-process for a same-scheme/relative redirect. Cross-scheme redirects,
// missing Location headers, and malformed targets are returned as-is (follow=false,
// err=nil). Redirect loops and chains exceeding maxSchemeRedirects fail with an
// error wrapping ErrTooManyRedirects.
func (st *schemeRedirectState) resolveRedirect(currReq SchemeRequest, currURL *url.URL, status int, hdr http.Header) (SchemeRequest, bool, error) {
	if st == nil || currURL == nil || !isRedirectStatus(status) {
		return SchemeRequest{}, false, nil
	}
	loc := strings.TrimSpace(hdr.Get("Location"))
	if loc == "" {
		return SchemeRequest{}, false, nil
	}
	nextURL, err := currURL.Parse(loc)
	if err != nil {
		return SchemeRequest{}, false, nil
	}
	nextURL.Fragment = ""
	nextURL.RawFragment = ""
	if !strings.EqualFold(nextURL.Scheme, st.origScheme) {
		return SchemeRequest{}, false, nil
	}

	method := strings.ToUpper(strings.TrimSpace(currReq.Method))
	if method == "" {
		method = http.MethodGet
	}
	var nextHdr http.Header
	if currReq.Header != nil {
		nextHdr = currReq.Header.Clone()
	}
	nextBody := currReq.Body
	stripBody := false

	switch status {
	case http.StatusSeeOther:
		if method != http.MethodGet && method != http.MethodHead {
			method = http.MethodGet
			stripBody = true
		}
	case http.StatusMovedPermanently, http.StatusFound:
		if method == http.MethodPost {
			method = http.MethodGet
			stripBody = true
		}
	case http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		// Preserve method and body per RFC 9110.
	}

	if stripBody {
		nextBody = nil
		if nextHdr != nil {
			nextHdr.Del("Content-Length")
			nextHdr.Del("Content-Type")
			nextHdr.Del("Content-Encoding")
			nextHdr.Del("Transfer-Encoding")
		}
	}

	key := schemeRedirectKey{method: method, url: canonicalRedirectURL(nextURL)}
	if st.visited[key] {
		return SchemeRequest{}, false, fmt.Errorf("%w: redirect cycle to %s", ErrTooManyRedirects, nextURL.String())
	}
	if st.hops >= maxSchemeRedirects {
		return SchemeRequest{}, false, fmt.Errorf("%w: exceeded %d hops", ErrTooManyRedirects, maxSchemeRedirects)
	}
	st.hops++
	st.visited[key] = true

	return SchemeRequest{
		Method: method,
		URL:    nextURL.String(),
		Header: nextHdr,
		Body:   nextBody,
	}, true, nil
}

// ServeSchemeRequest executes handler for req off the OS main thread and
// returns a fully populated SchemeResponse with status code, headers, MIME
// detection, bounded same-scheme/relative redirect following, optional single
// byte-range slicing (if the handler returned 200 OK to a Range request), and
// panic recovery.
//
// Callers MUST invoke ServeSchemeRequest on a worker goroutine (never blocking
// the AppKit/Win32/GLib main loop) and marshal the returned SchemeResponse back
// to the platform API thread.
func ServeSchemeRequest(ctx context.Context, handler http.Handler, req SchemeRequest) (*SchemeResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	currReq := req
	httpReq, u, err := buildSchemeHTTPRequest(ctx, currReq)
	if err != nil {
		return nil, err
	}
	if handler == nil {
		hdr := make(http.Header)
		hdr.Set("Content-Type", "text/plain; charset=utf-8")
		body := []byte("404 page not found\n")
		hdr.Set("Content-Length", strconv.Itoa(len(body)))
		return &SchemeResponse{
			StatusCode: http.StatusNotFound,
			StatusText: http.StatusText(http.StatusNotFound),
			Header:     hdr,
			Body:       body,
		}, nil
	}

	redir := newSchemeRedirectState(httpReq.Method, u)
	for {
		rec := newBufferedResponseWriter(u.Path)
		var panicErr error
		func() {
			defer func() {
				if r := recover(); r != nil {
					panicErr = fmt.Errorf("etch-webview: scheme handler panic: %v", r)
				}
			}()
			handler.ServeHTTP(rec, httpReq)
		}()

		if panicErr != nil {
			hdr := make(http.Header)
			hdr.Set("Content-Type", "text/plain; charset=utf-8")
			body := []byte("500 internal server error\n")
			hdr.Set("Content-Length", strconv.Itoa(len(body)))
			return &SchemeResponse{
				StatusCode: http.StatusInternalServerError,
				StatusText: http.StatusText(http.StatusInternalServerError),
				Header:     hdr,
				Body:       body,
			}, panicErr
		}
		if ctx.Err() != nil && !rec.wroteHeader && rec.body.Len() == 0 {
			return nil, ctx.Err()
		}

		status := rec.status
		if status == 0 {
			status = http.StatusOK
		}
		nextReq, follow, redirErr := redir.resolveRedirect(currReq, u, status, rec.header)
		if redirErr != nil {
			return nil, redirErr
		}
		if follow {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			currReq = nextReq
			httpReq, u, err = buildSchemeHTTPRequest(ctx, currReq)
			if err != nil {
				return nil, err
			}
			continue
		}

		hdr := rec.header.Clone()
		body := rec.body.Bytes()
		if hdr.Get("Content-Type") == "" && bodyAllowedForStatus(status) {
			hdr.Set("Content-Type", detectContentType(u.Path, body))
		}

		// If the client requested a single byte range and the handler returned a
		// full 200 OK body without disabling ranges, slice the response cleanly.
		if status == http.StatusOK && httpReq.Method != http.MethodHead {
			if rangeHdr := httpReq.Header.Get("Range"); rangeHdr != "" && !strings.EqualFold(hdr.Get("Accept-Ranges"), "none") {
				if sliced, cr, ok, unsat := sliceSingleByteRange(body, rangeHdr); unsat {
					status = http.StatusRequestedRangeNotSatisfiable
					hdr.Set("Content-Range", fmt.Sprintf("bytes */%d", len(body)))
					hdr.Set("Content-Length", "0")
					body = nil
				} else if ok {
					status = http.StatusPartialContent
					hdr.Set("Content-Range", cr)
					if hdr.Get("Accept-Ranges") == "" {
						hdr.Set("Accept-Ranges", "bytes")
					}
					body = sliced
					hdr.Set("Content-Length", strconv.Itoa(len(body)))
				}
			}
		}

		if httpReq.Method == http.MethodHead {
			if hdr.Get("Content-Length") == "" && len(body) > 0 {
				hdr.Set("Content-Length", strconv.Itoa(len(body)))
			}
			body = nil
		} else if !bodyAllowedForStatus(status) {
			body = nil
		} else if hdr.Get("Content-Length") == "" {
			hdr.Set("Content-Length", strconv.Itoa(len(body)))
		}

		return &SchemeResponse{
			StatusCode: status,
			StatusText: statusText(status),
			Header:     hdr,
			Body:       body,
		}, nil
	}
}

// ServeSchemeStream executes handler for req off the OS main thread and streams
// status, headers, and body chunks to responder without buffering large bodies
// in memory. It follows bounded same-scheme/relative redirects in-process,
// sniffs up to 512 bytes when Content-Type is unset, supports http.Flusher,
// recovers panics, and cancels cleanly via ctx.
func ServeSchemeStream(ctx context.Context, handler http.Handler, req SchemeRequest, responder SchemeResponder) error {
	if responder == nil {
		return errors.New("etch-webview: nil SchemeResponder")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		responder.Fail(err)
		return err
	}
	currReq := req
	httpReq, u, err := buildSchemeHTTPRequest(ctx, currReq)
	if err != nil {
		responder.Fail(err)
		return err
	}
	if handler == nil {
		hdr := http.Header{"Content-Type": {"text/plain; charset=utf-8"}, "Content-Length": {"19"}}
		if err := responder.WriteHeader(http.StatusNotFound, hdr); err != nil {
			return err
		}
		if httpReq.Method != http.MethodHead {
			if err := responder.WriteChunk([]byte("404 page not found\n")); err != nil {
				return err
			}
		}
		return responder.Finish()
	}

	redir := newSchemeRedirectState(httpReq.Method, u)
	for {
		sw := &streamResponseWriter{
			ctx:       ctx,
			urlPath:   u.Path,
			headOnly:  httpReq.Method == http.MethodHead,
			responder: responder,
			header:    make(http.Header),
			redir:     redir,
			currReq:   currReq,
			currURL:   u,
		}

		var panicErr error
		func() {
			defer func() {
				if r := recover(); r != nil {
					panicErr = fmt.Errorf("etch-webview: scheme handler panic: %v", r)
				}
			}()
			handler.ServeHTTP(sw, httpReq)
		}()

		if panicErr != nil {
			if !sw.headersSent {
				hdr := http.Header{"Content-Type": {"text/plain; charset=utf-8"}, "Content-Length": {"26"}}
				if err := responder.WriteHeader(http.StatusInternalServerError, hdr); err == nil {
					if !sw.headOnly {
						_ = responder.WriteChunk([]byte("500 internal server error\n"))
					}
					_ = responder.Finish()
				}
			} else {
				responder.Fail(panicErr)
			}
			return panicErr
		}
		if sw.redirectErr != nil {
			responder.Fail(sw.redirectErr)
			return sw.redirectErr
		}
		if sw.redirectNext != nil {
			if err := ctx.Err(); err != nil {
				responder.Fail(err)
				return err
			}
			currReq = *sw.redirectNext
			httpReq, u, err = buildSchemeHTTPRequest(ctx, currReq)
			if err != nil {
				responder.Fail(err)
				return err
			}
			continue
		}
		if sw.writeErr != nil {
			responder.Fail(sw.writeErr)
			return sw.writeErr
		}
		if err := sw.finish(); err != nil {
			responder.Fail(err)
			return err
		}
		return nil
	}
}

func buildSchemeHTTPRequest(ctx context.Context, req SchemeRequest) (*http.Request, *url.URL, error) {
	rawURL := strings.TrimSpace(req.URL)
	if rawURL == "" {
		return nil, nil, errors.New("etch-webview: empty scheme request URL")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, nil, fmt.Errorf("etch-webview: parse scheme URL %q: %w", req.URL, err)
	}
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodGet
	}
	var bodyReader io.Reader
	if len(req.Body) > 0 {
		bodyReader = bytes.NewReader(req.Body)
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		return nil, nil, fmt.Errorf("etch-webview: create scheme request: %w", err)
	}
	if httpReq.Body == nil {
		httpReq.Body = http.NoBody
	}
	if len(req.Body) > 0 {
		httpReq.ContentLength = int64(len(req.Body))
	}
	httpReq.Proto = "HTTP/1.1"
	httpReq.ProtoMajor = 1
	httpReq.ProtoMinor = 1
	httpReq.RequestURI = u.RequestURI()
	httpReq.Host = u.Host
	for k, vals := range req.Header {
		for _, v := range vals {
			httpReq.Header.Add(k, v)
		}
	}
	return httpReq, u, nil
}

type bufferedResponseWriter struct {
	urlPath     string
	header      http.Header
	status      int
	wroteHeader bool
	body        bytes.Buffer
}

func newBufferedResponseWriter(urlPath string) *bufferedResponseWriter {
	return &bufferedResponseWriter{
		urlPath: urlPath,
		header:  make(http.Header),
	}
}

func (w *bufferedResponseWriter) Header() http.Header { return w.header }

func (w *bufferedResponseWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	if code < 100 || code > 999 {
		code = http.StatusOK
	}
	w.status = code
	w.wroteHeader = true
}

func (w *bufferedResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.body.Write(p)
}

func (w *bufferedResponseWriter) Flush() {}

type streamResponseWriter struct {
	ctx          context.Context
	urlPath      string
	headOnly     bool
	responder    SchemeResponder
	header       http.Header
	status       int
	wroteHeader  bool
	headersSent  bool
	sniffBuf     []byte
	writeErr     error
	redir        *schemeRedirectState
	currReq      SchemeRequest
	currURL      *url.URL
	redirectNext *SchemeRequest
	redirectErr  error
	suppressBody bool
}

func (w *streamResponseWriter) Header() http.Header { return w.header }

func (w *streamResponseWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	if code < 100 || code > 999 {
		code = http.StatusOK
	}
	w.status = code
	w.wroteHeader = true
	if w.redir != nil && isRedirectStatus(code) {
		nextReq, follow, err := w.redir.resolveRedirect(w.currReq, w.currURL, code, w.header)
		if err != nil {
			w.redirectErr = err
			w.suppressBody = true
			return
		}
		if follow {
			w.redirectNext = &nextReq
			w.suppressBody = true
			return
		}
	}
	if !bodyAllowedForStatus(code) || w.headOnly || w.header.Get("Content-Type") != "" {
		w.sendHeaders(nil)
	}
}

func (w *streamResponseWriter) Write(p []byte) (int, error) {
	if w.suppressBody {
		return len(p), nil
	}
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	if err := w.ctx.Err(); err != nil {
		w.writeErr = err
		return 0, err
	}
	if !w.wroteHeader {
		w.status = http.StatusOK
		w.wroteHeader = true
	}
	if w.headOnly || !bodyAllowedForStatus(w.status) {
		if !w.headersSent {
			w.sendHeaders(nil)
		}
		return len(p), w.writeErr
	}
	if !w.headersSent {
		if w.header.Get("Content-Type") != "" {
			w.sendHeaders(nil)
			if w.writeErr != nil {
				return 0, w.writeErr
			}
			return w.emitChunk(p)
		}
		w.sniffBuf = append(w.sniffBuf, p...)
		if len(w.sniffBuf) >= 512 {
			w.Flush()
			if w.writeErr != nil {
				return 0, w.writeErr
			}
		}
		return len(p), nil
	}
	return w.emitChunk(p)
}

func (w *streamResponseWriter) Flush() {
	if w.suppressBody || w.writeErr != nil {
		return
	}
	if !w.wroteHeader {
		w.status = http.StatusOK
		w.wroteHeader = true
	}
	if !w.headersSent {
		w.sendHeaders(w.sniffBuf)
		if w.writeErr != nil {
			return
		}
	}
	if len(w.sniffBuf) > 0 {
		buf := w.sniffBuf
		w.sniffBuf = nil
		if !w.headOnly && bodyAllowedForStatus(w.status) {
			_, _ = w.emitChunk(buf)
		}
	}
}

func (w *streamResponseWriter) sendHeaders(sample []byte) {
	if w.headersSent {
		return
	}
	w.headersSent = true
	if w.status == 0 {
		w.status = http.StatusOK
	}
	hdr := w.header.Clone()
	if hdr.Get("Content-Type") == "" && bodyAllowedForStatus(w.status) {
		hdr.Set("Content-Type", detectContentType(w.urlPath, sample))
	}
	if err := w.responder.WriteHeader(w.status, hdr); err != nil {
		w.writeErr = err
	}
}

func (w *streamResponseWriter) emitChunk(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if err := w.responder.WriteChunk(p); err != nil {
		w.writeErr = err
		return 0, err
	}
	return len(p), nil
}

func (w *streamResponseWriter) finish() error {
	w.Flush()
	if w.writeErr != nil {
		return w.writeErr
	}
	return w.responder.Finish()
}

func detectContentType(urlPath string, body []byte) string {
	ext := strings.ToLower(path.Ext(urlPath))
	switch ext {
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".json":
		return "application/json; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".wasm":
		return "application/wasm"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".woff2":
		return "font/woff2"
	case ".woff":
		return "font/woff"
	}
	if ext != "" {
		if mt := mime.TypeByExtension(ext); mt != "" {
			return mt
		}
	}
	if len(body) > 0 {
		return http.DetectContentType(body)
	}
	return "application/octet-stream"
}

func bodyAllowedForStatus(status int) bool {
	switch {
	case status >= 100 && status <= 199:
		return false
	case status == http.StatusNoContent:
		return false
	case status == http.StatusNotModified:
		return false
	}
	return true
}

func statusText(code int) string {
	if t := http.StatusText(code); t != "" {
		return t
	}
	return "Unknown"
}

func sliceSingleByteRange(body []byte, rangeHeader string) (sliced []byte, contentRange string, ok bool, unsatisfiable bool) {
	spec, hasPrefix := strings.CutPrefix(strings.TrimSpace(rangeHeader), "bytes=")
	if !hasPrefix || strings.ContainsRune(spec, ',') {
		return nil, "", false, false
	}
	startStr, endStr, found := strings.Cut(spec, "-")
	if !found {
		return nil, "", false, false
	}
	size := int64(len(body))
	if size == 0 {
		return nil, "", false, true
	}
	var start, end int64
	if startStr == "" {
		// Suffix range: bytes=-N
		suffix, err := strconv.ParseInt(endStr, 10, 64)
		if err != nil || suffix <= 0 {
			return nil, "", false, true
		}
		if suffix >= size {
			start = 0
		} else {
			start = size - suffix
		}
		end = size - 1
	} else {
		var err error
		start, err = strconv.ParseInt(startStr, 10, 64)
		if err != nil || start < 0 {
			return nil, "", false, false
		}
		if start >= size {
			return nil, "", false, true
		}
		if endStr == "" {
			end = size - 1
		} else {
			end, err = strconv.ParseInt(endStr, 10, 64)
			if err != nil || end < start {
				return nil, "", false, false
			}
			if end >= size {
				end = size - 1
			}
		}
	}
	return body[start : end+1], fmt.Sprintf("bytes %d-%d/%d", start, end, size), true, false
}
