package protocol

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Color represents an sRGB RGBA color with 8-bit channels.
type Color struct {
	R, G, B, A uint8
}

// RGBA64 returns the color channels normalized to [0, 1] as float64 values,
// suitable for AppKit NSColor and WebKit/WPE WebKitColor APIs.
func (c Color) RGBA64() (r, g, b, a float64) {
	return float64(c.R) / 255.0, float64(c.G) / 255.0, float64(c.B) / 255.0, float64(c.A) / 255.0
}

// RGBA32 returns the color channels normalized to [0, 1] as float32 values.
func (c Color) RGBA32() (r, g, b, a float32) {
	return float32(c.R) / 255.0, float32(c.G) / 255.0, float32(c.B) / 255.0, float32(c.A) / 255.0
}

// IsTransparent reports whether the color has zero alpha.
func (c Color) IsTransparent() bool { return c.A == 0 }

// Hex formats c as #rrggbb when opaque or #rrggbbaa when translucent.
func (c Color) Hex() string {
	if c.A == 255 {
		return fmt.Sprintf("#%02x%02x%02x", c.R, c.G, c.B)
	}
	return fmt.Sprintf("#%02x%02x%02x%02x", c.R, c.G, c.B, c.A)
}

func (c Color) String() string { return c.Hex() }

// Background holds either a single color or a light/dark appearance pair parsed
// from CSS light-dark(<light>, <dark>).
type Background struct {
	Light    Color
	Dark     Color
	Adaptive bool
}

// Resolve returns Dark when dark is true and Light otherwise.
func (b Background) Resolve(dark bool) Color {
	if dark {
		return b.Dark
	}
	return b.Light
}

// ParseColor parses a CSS color string into an 8-bit RGBA Color.
// Supported syntaxes (case-insensitive, surrounding whitespace ignored):
//   - "transparent"
//   - #rgb, #rgba, #rrggbb, #rrggbbaa
//   - rgb(r, g, b), rgba(r, g, b, a)
//   - rgb(r g b), rgb(r g b / a), rgba(r g b / a) with numbers or percentages
func ParseColor(s string) (Color, error) {
	orig := s
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" {
		return Color{}, fmt.Errorf("%w: %q", ErrInvalidColor, orig)
	}
	if s == "transparent" {
		return Color{}, nil
	}
	if strings.HasPrefix(s, "#") {
		return parseHexColor(s[1:], orig)
	}
	if strings.HasPrefix(s, "rgb(") || strings.HasPrefix(s, "rgba(") {
		return parseRGBColor(s, orig)
	}
	return Color{}, fmt.Errorf("%w: %q", ErrInvalidColor, orig)
}

// ParseBackground parses either a single CSS color or CSS light-dark(<light>, <dark>).
func ParseBackground(s string) (Background, error) {
	orig := s
	trimmed := strings.TrimSpace(s)
	lower := strings.ToLower(trimmed)
	if !strings.HasPrefix(lower, "light-dark(") {
		c, err := ParseColor(trimmed)
		if err != nil {
			return Background{}, err
		}
		return Background{Light: c, Dark: c, Adaptive: false}, nil
	}
	if !strings.HasSuffix(trimmed, ")") {
		return Background{}, fmt.Errorf("%w: %q", ErrInvalidColor, orig)
	}
	inner := trimmed[len("light-dark(") : len(trimmed)-1]
	depth := 0
	splitAt := -1
	for i, r := range inner {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
			if depth < 0 {
				return Background{}, fmt.Errorf("%w: %q", ErrInvalidColor, orig)
			}
		case ',':
			if depth == 0 {
				if splitAt >= 0 {
					return Background{}, fmt.Errorf("%w: %q", ErrInvalidColor, orig)
				}
				splitAt = i
			}
		}
	}
	if depth != 0 || splitAt < 0 {
		return Background{}, fmt.Errorf("%w: %q", ErrInvalidColor, orig)
	}
	light, err := ParseColor(inner[:splitAt])
	if err != nil {
		return Background{}, fmt.Errorf("%w: %q", ErrInvalidColor, orig)
	}
	dark, err := ParseColor(inner[splitAt+1:])
	if err != nil {
		return Background{}, fmt.Errorf("%w: %q", ErrInvalidColor, orig)
	}
	return Background{Light: light, Dark: dark, Adaptive: true}, nil
}

// ResolveColor parses s via ParseBackground and resolves it for the requested
// dark-mode appearance.
func ResolveColor(s string, dark bool) (Color, error) {
	bg, err := ParseBackground(s)
	if err != nil {
		return Color{}, err
	}
	return bg.Resolve(dark), nil
}

func parseHexColor(hex, orig string) (Color, error) {
	switch len(hex) {
	case 3:
		hex = string([]byte{hex[0], hex[0], hex[1], hex[1], hex[2], hex[2], 'f', 'f'})
	case 4:
		hex = string([]byte{hex[0], hex[0], hex[1], hex[1], hex[2], hex[2], hex[3], hex[3]})
	case 6:
		hex += "ff"
	case 8:
	default:
		return Color{}, fmt.Errorf("%w: %q", ErrInvalidColor, orig)
	}
	v, err := strconv.ParseUint(hex, 16, 32)
	if err != nil {
		return Color{}, fmt.Errorf("%w: %q", ErrInvalidColor, orig)
	}
	return Color{
		R: uint8(v >> 24),
		G: uint8(v >> 16),
		B: uint8(v >> 8),
		A: uint8(v),
	}, nil
}

func parseRGBColor(s, orig string) (Color, error) {
	if !strings.HasSuffix(s, ")") {
		return Color{}, fmt.Errorf("%w: %q", ErrInvalidColor, orig)
	}
	open := strings.IndexByte(s, '(')
	if open < 0 {
		return Color{}, fmt.Errorf("%w: %q", ErrInvalidColor, orig)
	}
	args := strings.TrimSpace(s[open+1 : len(s)-1])
	if args == "" {
		return Color{}, fmt.Errorf("%w: %q", ErrInvalidColor, orig)
	}

	var parts []string
	if strings.ContainsRune(args, ',') {
		// Legacy comma syntax: disallow mixing '/' with commas.
		if strings.ContainsRune(args, '/') {
			return Color{}, fmt.Errorf("%w: %q", ErrInvalidColor, orig)
		}
		raw := strings.Split(args, ",")
		if len(raw) != 3 && len(raw) != 4 {
			return Color{}, fmt.Errorf("%w: %q", ErrInvalidColor, orig)
		}
		parts = make([]string, len(raw))
		for i, p := range raw {
			p = strings.TrimSpace(p)
			if p == "" {
				return Color{}, fmt.Errorf("%w: %q", ErrInvalidColor, orig)
			}
			parts[i] = p
		}
	} else if slash := strings.IndexByte(args, '/'); slash >= 0 {
		// Modern space + slash syntax: r g b / a
		if strings.IndexByte(args[slash+1:], '/') >= 0 {
			return Color{}, fmt.Errorf("%w: %q", ErrInvalidColor, orig)
		}
		rgbParts := strings.Fields(args[:slash])
		alphaParts := strings.Fields(args[slash+1:])
		if len(rgbParts) != 3 || len(alphaParts) != 1 {
			return Color{}, fmt.Errorf("%w: %q", ErrInvalidColor, orig)
		}
		parts = append(rgbParts, alphaParts[0])
	} else {
		// Modern space syntax: r g b
		rgbParts := strings.Fields(args)
		if len(rgbParts) != 3 {
			return Color{}, fmt.Errorf("%w: %q", ErrInvalidColor, orig)
		}
		parts = rgbParts
	}

	c := Color{A: 255}
	for i, p := range parts {
		v, err := parseColorChannel(p, i == 3)
		if err != nil {
			return Color{}, fmt.Errorf("%w: %q", ErrInvalidColor, orig)
		}
		switch i {
		case 0:
			c.R = v
		case 1:
			c.G = v
		case 2:
			c.B = v
		case 3:
			c.A = v
		}
	}
	return c, nil
}

func parseColorChannel(s string, alpha bool) (uint8, error) {
	pct := strings.HasSuffix(s, "%")
	numStr := strings.TrimSuffix(s, "%")
	v, err := strconv.ParseFloat(numStr, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, ErrInvalidColor
	}
	switch {
	case pct:
		v = v / 100.0 * 255.0
	case alpha:
		v *= 255.0
	}
	return uint8(math.Round(min(max(v, 0), 255))), nil
}
