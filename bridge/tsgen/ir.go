// Package tsgen provides an AST- and reflection-agnostic intermediate
// representation (Schema IR) and deterministic TypeScript emitter for
// etch-webview bridge contracts.
//
// Both compile-time generation (cmd/etch-webview-gen) and runtime contract
// reflection (FromContract / GenerateFromContract) target the same Schema IR
// and EmitTS renderer so both paths produce identical, strict TypeScript.
package tsgen

import (
	"strings"
	"unicode"
)

// TypeKind discriminates the shape of a TypeRef.
type TypeKind string

const (
	KindVoid         TypeKind = "void"
	KindAny          TypeKind = "any" // Emits as TypeScript `unknown`.
	KindBool         TypeKind = "bool"
	KindNumber       TypeKind = "number"
	KindString       TypeKind = "string"
	KindNamed        TypeKind = "named"
	KindArray        TypeKind = "array"
	KindRecord       TypeKind = "record"
	KindNullable     TypeKind = "nullable"
	KindTuple        TypeKind = "tuple"
	KindInlineStruct TypeKind = "inline_struct"
)

// TypeRef represents a TypeScript type expression in the Schema IR.
type TypeRef struct {
	Kind   TypeKind
	Ref    string    // KindNamed: references NamedType.Name
	Elem   *TypeRef  // KindArray, KindNullable
	Key    *TypeRef  // KindRecord
	Value  *TypeRef  // KindRecord
	Elems  []TypeRef // KindTuple
	Fields []FieldIR // KindInlineStruct
}

// VoidType returns a KindVoid TypeRef.
func VoidType() TypeRef { return TypeRef{Kind: KindVoid} }

// AnyType returns a KindAny TypeRef (emitted as `unknown`).
func AnyType() TypeRef { return TypeRef{Kind: KindAny} }

// BoolType returns a KindBool TypeRef (`boolean`).
func BoolType() TypeRef { return TypeRef{Kind: KindBool} }

// NumberType returns a KindNumber TypeRef (`number`).
func NumberType() TypeRef { return TypeRef{Kind: KindNumber} }

// StringType returns a KindString TypeRef (`string`).
func StringType() TypeRef { return TypeRef{Kind: KindString} }

// NamedTypeRef returns a KindNamed TypeRef referencing name.
func NamedTypeRef(name string) TypeRef { return TypeRef{Kind: KindNamed, Ref: name} }

// ArrayType returns a KindArray TypeRef (`T[]`).
func ArrayType(elem TypeRef) TypeRef { return TypeRef{Kind: KindArray, Elem: &elem} }

// RecordType returns a KindRecord TypeRef (`Record<K, V>`).
func RecordType(key, value TypeRef) TypeRef {
	return TypeRef{Kind: KindRecord, Key: &key, Value: &value}
}

// NullableType returns a KindNullable TypeRef (`T | null`), collapsing
// redundant wrappers around already-nullable, any (`unknown`), or void types.
func NullableType(elem TypeRef) TypeRef {
	if elem.Kind == KindNullable || elem.Kind == KindAny || elem.Kind == KindVoid {
		return elem
	}
	return TypeRef{Kind: KindNullable, Elem: &elem}
}

// TupleType returns a KindTuple TypeRef (`[T0, T1, ...]`).
func TupleType(elems ...TypeRef) TypeRef {
	return TypeRef{Kind: KindTuple, Elems: elems}
}

// InlineStructType returns a KindInlineStruct TypeRef.
func InlineStructType(fields ...FieldIR) TypeRef {
	return TypeRef{Kind: KindInlineStruct, Fields: fields}
}

// NamedTypeKind discriminates top-level exported declarations in Schema.Types.
type NamedTypeKind string

const (
	NamedKindStruct NamedTypeKind = "struct"
	NamedKindAlias  NamedTypeKind = "alias"
	NamedKindEnum   NamedTypeKind = "enum"
)

// EnumBaseKind specifies whether an enum's underlying values are strings or numbers.
type EnumBaseKind string

const (
	EnumBaseString EnumBaseKind = "string"
	EnumBaseNumber EnumBaseKind = "number"
)

// EnumValueIR describes a single member of a NamedKindEnum declaration.
type EnumValueIR struct {
	Name  string
	Value any // string, int64, or uint64 (or any Go int/uint type)
	Doc   string
}

// FieldIR describes a single JSON property on a struct or inline object type.
type FieldIR struct {
	Name     string  // Go struct field name (informational)
	JSONName string  // JSON property name on the wire
	Type     TypeRef // TypeScript property type
	Optional bool    // Emits `?` when true (omitempty / omitzero / pointer-embedded)
	Doc      string  // Optional JSDoc comment
}

// NamedType describes an exported TypeScript interface, type alias, or const enum.
type NamedType struct {
	Name         string
	Doc          string
	Kind         NamedTypeKind
	Fields       []FieldIR     // NamedKindStruct
	Alias        *TypeRef      // NamedKindAlias
	EnumValues   []EnumValueIR // NamedKindEnum
	EnumBaseKind EnumBaseKind  // NamedKindEnum
}

// MethodIR describes either a JS -> Go host RPC method or a Go -> JS client RPC method.
type MethodIR struct {
	Name     string // Wire method name
	TSName   string // Optional TS method name override; derived from Name when empty
	Doc      string
	Request  TypeRef
	Response TypeRef
}

// EventIR describes either a Go -> JS host event or a JS -> Go client event.
type EventIR struct {
	Name    string // Wire event name
	TSName  string // Optional TS method name override; derived from Name when empty
	Doc     string
	Payload TypeRef
}

// Schema is the canonical, source-agnostic IR consumed by EmitTS.
type Schema struct {
	Name          string
	Package       string // Informational metadata only; not emitted into TS output.
	Doc           string
	Types         []NamedType
	HostMethods   []MethodIR
	ClientMethods []MethodIR
	HostEvents    []EventIR
	ClientEvents  []EventIR
}

// JSONTagOptions holds parsed Go `json:"..."` struct tag directives.
type JSONTagOptions struct {
	Skip            bool
	HasExplicitName bool
	OmitEmpty       bool
	StringEncoded   bool
}

// ParseJSONTag parses a Go `json` struct tag value according to encoding/json rules:
//   - `json:"-"` sets Skip = true.
//   - `json:"-,"` sets name = "-" and HasExplicitName = true.
//   - `omitempty` and `omitzero` set OmitEmpty = true.
//   - `string` sets StringEncoded = true.
func ParseJSONTag(tag string) (string, JSONTagOptions) {
	if tag == "-" {
		return "", JSONTagOptions{Skip: true}
	}
	if tag == "" {
		return "", JSONTagOptions{}
	}
	parts := strings.Split(tag, ",")
	name := parts[0]
	opts := JSONTagOptions{
		HasExplicitName: name != "",
	}
	for _, opt := range parts[1:] {
		switch opt {
		case "omitempty", "omitzero":
			opts.OmitEmpty = true
		case "string":
			opts.StringEncoded = true
		}
	}
	return name, opts
}

// LowerCamelName converts a Go identifier or delimited wire name into a
// lowerCamelCase TypeScript identifier (e.g. "GetUserID" -> "getUserID",
// "HTTPServer" -> "httpServer", "app.greet" -> "appGreet").
func LowerCamelName(s string) string {
	segs := splitIdentSegments(s)
	if len(segs) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(lowerFirstSegment(segs[0]))
	for _, seg := range segs[1:] {
		b.WriteString(upperFirstRune(seg))
	}
	return ensureLeadingIdentChar(b.String())
}

// UpperCamelName converts a Go identifier or delimited wire name into an
// UpperCamelCase TypeScript identifier fragment (e.g. "theme" -> "Theme",
// "app.accent" -> "AppAccent", "userID" -> "UserID").
func UpperCamelName(s string) string {
	segs := splitIdentSegments(s)
	if len(segs) == 0 {
		return ""
	}
	var b strings.Builder
	for _, seg := range segs {
		b.WriteString(upperFirstRune(seg))
	}
	return ensureLeadingIdentChar(b.String())
}

// SanitizeTypeName converts a Go type name (including instantiated generic
// names such as `Page[ekesti.dev/app.User]` or `Pair[[]string, *pkg.Item]`)
// into a deterministic, valid TypeScript identifier.
func SanitizeTypeName(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "Type"
	}
	out := sanitizeTypeExpr(raw)
	if out == "" {
		return "Type"
	}
	return ensureLeadingIdentChar(out)
}

func sanitizeTypeExpr(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	// Handle leading composite syntax that can appear inside Go generic args.
	switch {
	case strings.HasPrefix(s, "*"):
		return "Ptr" + upperFirstRune(sanitizeTypeExpr(s[1:]))
	case strings.HasPrefix(s, "[]"):
		if strings.TrimSpace(s[2:]) == "uint8" || strings.TrimSpace(s[2:]) == "byte" {
			return "Bytes"
		}
		return "Slice" + upperFirstRune(sanitizeTypeExpr(s[2:]))
	case strings.HasPrefix(s, "["):
		closeIdx := findMatchingBracket(s, 0)
		if closeIdx > 1 {
			n := sanitizeIdentChars(s[1:closeIdx])
			elem := sanitizeTypeExpr(s[closeIdx+1:])
			return "Array" + n + upperFirstRune(elem)
		}
	case strings.HasPrefix(s, "map["):
		closeIdx := findMatchingBracket(s, 3)
		if closeIdx > 3 {
			k := sanitizeTypeExpr(s[4:closeIdx])
			v := sanitizeTypeExpr(s[closeIdx+1:])
			return "Map" + upperFirstRune(k) + upperFirstRune(v)
		}
	case s == "interface{}" || s == "any":
		return "Any"
	case s == "struct{}":
		return "Struct"
	case s == "byte":
		return "uint8"
	case s == "rune":
		return "int32"
	}

	// Handle generic instantiation Base[Arg1, Arg2, ...].
	if openIdx := strings.IndexByte(s, '['); openIdx >= 0 {
		closeIdx := findMatchingBracket(s, openIdx)
		if closeIdx > openIdx {
			base := stripPkgPath(s[:openIdx])
			argList := splitTopLevelComma(s[openIdx+1 : closeIdx])
			var parts []string
			if b := sanitizeIdentChars(base); b != "" {
				parts = append(parts, b)
			}
			for _, arg := range argList {
				if a := sanitizeTypeExpr(arg); a != "" {
					parts = append(parts, upperFirstRune(a))
				}
			}
			return strings.Join(parts, "_")
		}
	}

	return sanitizeIdentChars(stripPkgPath(s))
}

func stripPkgPath(s string) string {
	// Keep only the identifier after the last '.' (e.g. "ekesti.dev/foo.User" -> "User").
	if idx := strings.LastIndexByte(s, '.'); idx >= 0 {
		return s[idx+1:]
	}
	return s
}

func findMatchingBracket(s string, openIdx int) int {
	depth := 0
	for i := openIdx; i < len(s); i++ {
		switch s[i] {
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func splitTopLevelComma(s string) []string {
	var parts []string
	depth := 0
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '[':
			depth++
		case ']':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				parts = append(parts, strings.TrimSpace(s[start:i]))
				start = i + 1
			}
		}
	}
	if tail := strings.TrimSpace(s[start:]); tail != "" {
		parts = append(parts, tail)
	}
	return parts
}

func sanitizeIdentChars(s string) string {
	var b strings.Builder
	prevUnderscore := false
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '$' {
			b.WriteRune(r)
			prevUnderscore = false
		} else if !prevUnderscore && b.Len() > 0 {
			b.WriteByte('_')
			prevUnderscore = true
		}
	}
	return strings.TrimRight(b.String(), "_")
}

func splitIdentSegments(s string) []string {
	var segs []string
	var cur strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
		} else if cur.Len() > 0 {
			segs = append(segs, cur.String())
			cur.Reset()
		}
	}
	if cur.Len() > 0 {
		segs = append(segs, cur.String())
	}
	return segs
}

func lowerFirstSegment(seg string) string {
	runes := []rune(seg)
	if len(runes) == 0 {
		return ""
	}
	if !unicode.IsUpper(runes[0]) {
		return seg
	}
	// Count leading uppercase run:
	//   "ID"         -> "id"
	//   "HTTPServer" -> "httpServer"
	//   "GetUserID"  -> "getUserID"
	upperCount := 0
	for upperCount < len(runes) && unicode.IsUpper(runes[upperCount]) {
		upperCount++
	}
	if upperCount == len(runes) {
		for i := range runes {
			runes[i] = unicode.ToLower(runes[i])
		}
		return string(runes)
	}
	if upperCount == 1 {
		runes[0] = unicode.ToLower(runes[0])
		return string(runes)
	}
	for i := 0; i < upperCount-1; i++ {
		runes[i] = unicode.ToLower(runes[i])
	}
	return string(runes)
}

func upperFirstRune(s string) string {
	runes := []rune(s)
	if len(runes) == 0 {
		return ""
	}
	runes[0] = unicode.ToUpper(runes[0])
	return string(runes)
}

func ensureLeadingIdentChar(s string) string {
	if s == "" {
		return ""
	}
	r := []rune(s)[0]
	if unicode.IsDigit(r) {
		return "_" + s
	}
	return s
}
