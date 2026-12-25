package protocol

import (
	"fmt"
	"net"
	"net/url"
	"strings"
)

// OpaqueOrigin is the RFC 6454 / HTML serialization of an opaque origin
// (e.g. about:blank, data:, file:, or inline LoadHTML with no BaseURL).
const OpaqueOrigin = "null"

// OriginOf extracts the normalized RFC 6454 origin of rawURL.
//
// For hierarchical URLs (http, https, ws, wss, or custom schemes such as
// "app://localhost/index.html"), OriginOf returns "<scheme>://<host>" (plus
// ":<port>" when non-default) with lowercase scheme and host. For blob: URLs,
// OriginOf inspects the nested URL per the Fetch/HTML specification. For
// opaque, schemeless, file:, about:, data:, or unparseable URLs, OriginOf
// returns OpaqueOrigin ("null").
func OriginOf(rawURL string) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" || strings.EqualFold(rawURL, OpaqueOrigin) {
		return OpaqueOrigin
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" {
		return OpaqueOrigin
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "blob" {
		// blob:https://example.com/uuid -> origin of inner URL.
		inner := strings.TrimPrefix(rawURL, u.Scheme+":")
		if strings.HasPrefix(strings.ToLower(inner), "blob:") {
			return OpaqueOrigin
		}
		return OriginOf(inner)
	}
	switch scheme {
	case "about", "data", "javascript", "file", "mailto", "tel":
		return OpaqueOrigin
	}
	if u.Opaque != "" || u.Host == "" {
		return OpaqueOrigin
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return OpaqueOrigin
	}
	port := u.Port()
	if port != "" && isDefaultPort(scheme, port) {
		port = ""
	}
	if port != "" {
		return scheme + "://" + net.JoinHostPort(host, port)
	}
	if strings.Contains(host, ":") {
		return scheme + "://[" + host + "]"
	}
	return scheme + "://" + host
}

// NormalizeOrigin normalizes an origin string or URL into canonical origin form.
// Empty strings and "null" normalize to OpaqueOrigin ("null").
func NormalizeOrigin(origin string) string {
	origin = strings.TrimSpace(origin)
	if origin == "" || strings.EqualFold(origin, OpaqueOrigin) {
		return OpaqueOrigin
	}
	return OriginOf(origin)
}

// OriginAllowed reports whether origin is permitted by trusted.
//
// Rules:
//   - If len(trusted) == 0, every origin is permitted (including OpaqueOrigin
//     for inline LoadHTML with no BaseURL; callers still enforce per-view
//     bridge secret authentication).
//   - Otherwise, origin is normalized via NormalizeOrigin and checked against
//     each entry in trusted:
//   - "*" matches any origin.
//   - "null" matches OpaqueOrigin.
//   - "<scheme>://*" matches any non-opaque origin with that scheme and a
//     non-empty host (useful for custom URI schemes like "app://*").
//   - "<scheme>://*.<domain>" (with optional ":<port>") matches subdomains on
//     a dot boundary (e.g. "https://*.example.com" matches
//     "https://a.example.com" but not "https://evil-example.com" or
//     "https://example.com").
//   - Any other entry matches exact normalized origins.
func OriginAllowed(origin string, trusted []string) bool {
	if len(trusted) == 0 {
		return true
	}
	norm := NormalizeOrigin(origin)
	for _, pat := range trusted {
		pat = strings.TrimSpace(pat)
		if pat == "" {
			continue
		}
		if pat == "*" {
			return true
		}
		if strings.EqualFold(pat, OpaqueOrigin) {
			if norm == OpaqueOrigin {
				return true
			}
			continue
		}
		if norm == OpaqueOrigin {
			continue
		}
		if matchOriginPattern(norm, pat) {
			return true
		}
	}
	return false
}

func matchOriginPattern(normOrigin, pattern string) bool {
	lowerPat := strings.ToLower(strings.TrimRight(pattern, "/"))
	// Scheme wildcard: "<scheme>://*"
	if scheme, ok := strings.CutSuffix(lowerPat, "://*"); ok && scheme != "" {
		return strings.HasPrefix(normOrigin, scheme+"://")
	}
	// Subdomain wildcard: "<scheme>://*.<host>[:<port>]"
	if idx := strings.Index(lowerPat, "://*."); idx > 0 {
		patScheme := lowerPat[:idx]
		rest := lowerPat[idx+len("://*."):]
		if rest == "" || strings.ContainsAny(rest, "/*?") {
			return false
		}
		patHost, patPort := splitHostPortLoose(rest)
		if patPort != "" && isDefaultPort(patScheme, patPort) {
			patPort = ""
		}
		u, err := url.Parse(normOrigin)
		if err != nil || strings.ToLower(u.Scheme) != patScheme {
			return false
		}
		origHost := strings.ToLower(u.Hostname())
		origPort := u.Port()
		if origPort != "" && isDefaultPort(patScheme, origPort) {
			origPort = ""
		}
		if origPort != patPort {
			return false
		}
		return len(origHost) > len(patHost)+1 && strings.HasSuffix(origHost, "."+patHost)
	}
	return normOrigin == NormalizeOrigin(pattern)
}

func splitHostPortLoose(hostport string) (host, port string) {
	if h, p, err := net.SplitHostPort(hostport); err == nil {
		return strings.ToLower(h), p
	}
	return strings.ToLower(strings.Trim(hostport, "[]")), ""
}

func isDefaultPort(scheme, port string) bool {
	switch scheme {
	case "http", "ws":
		return port == "80"
	case "https", "wss":
		return port == "443"
	default:
		return false
	}
}

// ValidateScheme validates and canonicalizes (lowercases) a custom URI scheme
// name per RFC 3986 (alpha followed by alpha/digit/+/-/.), rejecting built-in
// web/system schemes that engines reserve.
func ValidateScheme(scheme string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(scheme))
	if s == "" {
		return "", fmt.Errorf("%w: empty scheme", ErrInvalidScheme)
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlpha := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		isSym := c == '+' || c == '-' || c == '.'
		if i == 0 {
			if !isAlpha {
				return "", fmt.Errorf("%w: %q must start with an ASCII letter", ErrInvalidScheme, scheme)
			}
		} else if !isAlpha && !isDigit && !isSym {
			return "", fmt.Errorf("%w: %q contains invalid character %q", ErrInvalidScheme, scheme, c)
		}
	}
	switch s {
	case "http", "https", "ws", "wss", "file", "about", "data", "javascript", "blob", "ftp":
		return "", fmt.Errorf("%w: %q is reserved", ErrInvalidScheme, scheme)
	}
	return s, nil
}
