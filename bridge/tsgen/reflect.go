package tsgen

import (
	"encoding/json"
	"fmt"
	"path"
	"reflect"
	"slices"
	"time"

	"ekesti.dev/etch-webview/bridge"
)

var (
	voidReflectType       = reflect.TypeFor[bridge.Void]()
	timeReflectType       = reflect.TypeFor[time.Time]()
	durationReflectType   = reflect.TypeFor[time.Duration]()
	rawMessageReflectType = reflect.TypeFor[json.RawMessage]()
)

// FromContract inspects a runtime bridge.Contract via reflection and produces
// a canonical Schema IR ready for EmitTS.
//
// Go-to-TypeScript mapping rules:
//   - bridge.Void -> void
//   - time.Time -> string (RFC3339)
//   - time.Duration -> number (int64 nanoseconds)
//   - encoding/json.RawMessage, any/interface{} -> unknown
//   - []byte -> string (base64)
//   - *T -> T | null (nullable)
//   - []T, [N]T -> T[] (use omitempty/omitzero for optional fields or *[]T for nullable arrays)
//   - map[K]V -> Record<K, V> (emitted as Partial<Record<K, V>> when K is an enum)
//   - json:"-" omits the field; json:"name,omitempty"/omitzero marks Optional;
//     json:",string" maps JSON-stringified primitives to string (or string | null for pointers)
//   - Anonymous embedded structs follow encoding/json dominant-field flattening and
//     shadowing rules; fields promoted through pointer embeds are marked Optional.
func FromContract(c *bridge.Contract) (*Schema, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}

	b := &reflectBuilder{
		enums:      make(map[reflect.Type]bridge.EnumSpec),
		typeDocs:   make(map[reflect.Type]bridge.TypeDocSpec),
		typeNames:  make(map[reflect.Type]string),
		usedNames:  make(map[string]reflect.Type),
		namedTypes: make(map[string]NamedType),
		building:   make(map[reflect.Type]bool),
	}

	for _, e := range c.Enums() {
		b.enums[e.Type] = e
	}
	for _, td := range c.TypeDocs() {
		b.typeDocs[td.Type] = td
	}

	schema := &Schema{
		Name: c.Name(),
		Doc:  c.Doc(),
	}

	for _, m := range c.Methods() {
		req, err := b.resolveType(m.Request)
		if err != nil {
			return nil, fmt.Errorf("tsgen: host method %q request: %w", m.Name, err)
		}
		resp, err := b.resolveType(m.Response)
		if err != nil {
			return nil, fmt.Errorf("tsgen: host method %q response: %w", m.Name, err)
		}
		schema.HostMethods = append(schema.HostMethods, MethodIR{
			Name:     m.Name,
			Doc:      m.Doc,
			Request:  req,
			Response: resp,
		})
	}

	for _, m := range c.ClientMethods() {
		req, err := b.resolveType(m.Request)
		if err != nil {
			return nil, fmt.Errorf("tsgen: client method %q request: %w", m.Name, err)
		}
		resp, err := b.resolveType(m.Response)
		if err != nil {
			return nil, fmt.Errorf("tsgen: client method %q response: %w", m.Name, err)
		}
		schema.ClientMethods = append(schema.ClientMethods, MethodIR{
			Name:     m.Name,
			Doc:      m.Doc,
			Request:  req,
			Response: resp,
		})
	}

	for _, ev := range c.HostEvents() {
		payload, err := b.resolveType(ev.Payload)
		if err != nil {
			return nil, fmt.Errorf("tsgen: host event %q payload: %w", ev.Name, err)
		}
		schema.HostEvents = append(schema.HostEvents, EventIR{
			Name:    ev.Name,
			Doc:     ev.Doc,
			Payload: payload,
		})
	}

	for _, ev := range c.ClientEvents() {
		payload, err := b.resolveType(ev.Payload)
		if err != nil {
			return nil, fmt.Errorf("tsgen: client event %q payload: %w", ev.Name, err)
		}
		schema.ClientEvents = append(schema.ClientEvents, EventIR{
			Name:    ev.Name,
			Doc:     ev.Doc,
			Payload: payload,
		})
	}

	// Ensure all explicitly registered enums are included in Schema.Types even
	// if not directly referenced by a method/event signature.
	for _, e := range c.Enums() {
		if _, err := b.resolveType(e.Type); err != nil {
			return nil, fmt.Errorf("tsgen: enum %v: %w", e.Type, err)
		}
	}

	schema.Types = make([]NamedType, 0, len(b.namedOrder))
	for _, name := range b.namedOrder {
		schema.Types = append(schema.Types, b.namedTypes[name])
	}

	return schema, nil
}

// GenerateFromContract builds a Schema from c via FromContract and renders it
// into strict TypeScript source code via EmitTS.
func GenerateFromContract(c *bridge.Contract, opts Options) ([]byte, error) {
	schema, err := FromContract(c)
	if err != nil {
		return nil, err
	}
	return EmitTS(schema, opts)
}

type reflectBuilder struct {
	enums      map[reflect.Type]bridge.EnumSpec
	typeDocs   map[reflect.Type]bridge.TypeDocSpec
	typeNames  map[reflect.Type]string
	usedNames  map[string]reflect.Type
	namedTypes map[string]NamedType
	namedOrder []string
	building   map[reflect.Type]bool
}

func isSpecialBuiltin(t reflect.Type) bool {
	return t == voidReflectType || t == timeReflectType || t == durationReflectType || t == rawMessageReflectType
}

func (b *reflectBuilder) resolveType(t reflect.Type) (TypeRef, error) {
	if t == nil {
		return AnyType(), nil
	}

	// Special built-in types first (before checking named types).
	switch t {
	case voidReflectType:
		return VoidType(), nil
	case timeReflectType:
		return StringType(), nil
	case durationReflectType:
		return NumberType(), nil
	case rawMessageReflectType:
		return AnyType(), nil
	}

	// Registered enums.
	if spec, ok := b.enums[t]; ok {
		return b.registerEnum(t, spec)
	}

	// Named package-defined types (structs and defined type aliases).
	if t.Name() != "" && t.PkgPath() != "" {
		name := b.tsNameFor(t)
		if _, exists := b.namedTypes[name]; exists || b.building[t] {
			return NamedTypeRef(name), nil
		}
		b.building[t] = true
		defer delete(b.building, t)

		doc := b.typeDoc(t)
		if t.Kind() == reflect.Struct {
			fields, err := b.resolveStructFields(t)
			if err != nil {
				return TypeRef{}, err
			}
			b.addNamedType(NamedType{
				Name:   name,
				Doc:    doc,
				Kind:   NamedKindStruct,
				Fields: fields,
			})
			return NamedTypeRef(name), nil
		}

		underlying, err := b.resolveUnnamedKind(t)
		if err != nil {
			return TypeRef{}, err
		}
		b.addNamedType(NamedType{
			Name:  name,
			Doc:   doc,
			Kind:  NamedKindAlias,
			Alias: &underlying,
		})
		return NamedTypeRef(name), nil
	}

	return b.resolveUnnamedKind(t)
}

func (b *reflectBuilder) registerEnum(t reflect.Type, spec bridge.EnumSpec) (TypeRef, error) {
	name := b.tsNameFor(t)
	if _, exists := b.namedTypes[name]; exists {
		return NamedTypeRef(name), nil
	}
	var baseKind EnumBaseKind
	switch t.Kind() {
	case reflect.String:
		baseKind = EnumBaseString
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		baseKind = EnumBaseNumber
	default:
		return TypeRef{}, fmt.Errorf("unsupported enum underlying kind %s for %v", t.Kind(), t)
	}

	doc := b.typeDoc(t)
	if doc == "" {
		doc = spec.Doc
	}
	vals := make([]EnumValueIR, len(spec.Values))
	for i, v := range spec.Values {
		vals[i] = EnumValueIR{
			Name:  v.Name,
			Value: v.Value,
			Doc:   v.Doc,
		}
	}
	b.addNamedType(NamedType{
		Name:         name,
		Doc:          doc,
		Kind:         NamedKindEnum,
		EnumValues:   vals,
		EnumBaseKind: baseKind,
	})
	return NamedTypeRef(name), nil
}

func (b *reflectBuilder) resolveUnnamedKind(t reflect.Type) (TypeRef, error) {
	switch t.Kind() {
	case reflect.Bool:
		return BoolType(), nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64:
		return NumberType(), nil
	case reflect.String:
		return StringType(), nil
	case reflect.Pointer:
		elem, err := b.resolveType(t.Elem())
		if err != nil {
			return TypeRef{}, err
		}
		return NullableType(elem), nil
	case reflect.Slice:
		// []byte / []uint8 marshals as base64 JSON string per encoding/json.
		if t.Elem().Kind() == reflect.Uint8 && t.Elem().PkgPath() == "" {
			return StringType(), nil
		}
		elem, err := b.resolveType(t.Elem())
		if err != nil {
			return TypeRef{}, err
		}
		return ArrayType(elem), nil
	case reflect.Array:
		// Fixed arrays (including [N]byte) marshal as JSON arrays.
		elem, err := b.resolveType(t.Elem())
		if err != nil {
			return TypeRef{}, err
		}
		return ArrayType(elem), nil
	case reflect.Map:
		key, err := b.resolveType(t.Key())
		if err != nil {
			return TypeRef{}, err
		}
		val, err := b.resolveType(t.Elem())
		if err != nil {
			return TypeRef{}, err
		}
		return RecordType(key, val), nil
	case reflect.Struct:
		fields, err := b.resolveStructFields(t)
		if err != nil {
			return TypeRef{}, err
		}
		return InlineStructType(fields...), nil
	case reflect.Interface:
		return AnyType(), nil
	default:
		return TypeRef{}, fmt.Errorf("unsupported Go type %v (kind %s)", t, t.Kind())
	}
}

type fieldCandidate struct {
	field FieldIR
	depth int
	tag   bool
	order int
}

type structWalkFrame struct {
	typ       reflect.Type
	depth     int
	viaPtr    bool
	ancestors map[reflect.Type]bool
}

func (b *reflectBuilder) resolveStructFields(root reflect.Type) ([]FieldIR, error) {
	queue := []structWalkFrame{{
		typ:       root,
		depth:     0,
		viaPtr:    false,
		ancestors: map[reflect.Type]bool{root: true},
	}}

	var candidates []fieldCandidate
	order := 0

	for len(queue) > 0 {
		frame := queue[0]
		queue = queue[1:]

		for i := 0; i < frame.typ.NumField(); i++ {
			sf := frame.typ.Field(i)
			tagName, tagOpts := ParseJSONTag(sf.Tag.Get("json"))
			if tagOpts.Skip {
				continue
			}

			isExported := sf.IsExported()
			if !isExported && !sf.Anonymous {
				continue
			}

			if sf.Anonymous && !tagOpts.HasExplicitName {
				ft := sf.Type
				ptrEmbed := false
				if ft.Kind() == reflect.Pointer {
					ft = ft.Elem()
					ptrEmbed = true
				}
				if ft.Kind() == reflect.Struct && !isSpecialBuiltin(ft) {
					if !frame.ancestors[ft] {
						nextAnc := make(map[reflect.Type]bool, len(frame.ancestors)+1)
						for k, v := range frame.ancestors {
							nextAnc[k] = v
						}
						nextAnc[ft] = true
						queue = append(queue, structWalkFrame{
							typ:       ft,
							depth:     frame.depth + 1,
							viaPtr:    frame.viaPtr || ptrEmbed,
							ancestors: nextAnc,
						})
					}
					continue
				}
				if !isExported {
					continue
				}
			}

			jsonName := sf.Name
			if tagOpts.HasExplicitName {
				jsonName = tagName
			}

			fieldType, err := b.resolveFieldType(sf.Type, tagOpts.StringEncoded)
			if err != nil {
				return nil, fmt.Errorf("struct %v field %s: %w", frame.typ, sf.Name, err)
			}

			candidates = append(candidates, fieldCandidate{
				field: FieldIR{
					Name:     sf.Name,
					JSONName: jsonName,
					Type:     fieldType,
					Optional: tagOpts.OmitEmpty || frame.viaPtr,
					Doc:      b.fieldDoc(frame.typ, sf.Name),
				},
				depth: frame.depth,
				tag:   tagOpts.HasExplicitName,
				order: order,
			})
			order++
		}
	}

	return resolveDominantFields(candidates), nil
}

// resolveDominantFields applies encoding/json's dominant-field precedence rules:
// shallower depth wins; at equal depth an explicitly tagged field wins over
// untagged fields; any remaining tie cancels all colliding fields.
func resolveDominantFields(candidates []fieldCandidate) []FieldIR {
	byName := make(map[string][]fieldCandidate, len(candidates))
	for _, c := range candidates {
		byName[c.field.JSONName] = append(byName[c.field.JSONName], c)
	}

	kept := make([]fieldCandidate, 0, len(byName))
	for _, group := range byName {
		if winner, ok := dominantCandidate(group); ok {
			kept = append(kept, winner)
		}
	}

	slices.SortFunc(kept, func(a, b fieldCandidate) int {
		return a.order - b.order
	})

	out := make([]FieldIR, len(kept))
	for i, c := range kept {
		out[i] = c.field
	}
	return out
}

func dominantCandidate(group []fieldCandidate) (fieldCandidate, bool) {
	if len(group) == 1 {
		return group[0], true
	}
	minDepth := group[0].depth
	for _, c := range group[1:] {
		if c.depth < minDepth {
			minDepth = c.depth
		}
	}
	var shallow []fieldCandidate
	for _, c := range group {
		if c.depth == minDepth {
			shallow = append(shallow, c)
		}
	}
	if len(shallow) == 1 {
		return shallow[0], true
	}
	var tagged []fieldCandidate
	for _, c := range shallow {
		if c.tag {
			tagged = append(tagged, c)
		}
	}
	if len(tagged) == 1 {
		return tagged[0], true
	}
	return fieldCandidate{}, false
}

func (b *reflectBuilder) resolveFieldType(t reflect.Type, stringEncoded bool) (TypeRef, error) {
	if stringEncoded {
		if t.Kind() == reflect.Pointer && isJSONStringifiable(t.Elem()) {
			return NullableType(StringType()), nil
		}
		if isJSONStringifiable(t) {
			return StringType(), nil
		}
	}
	return b.resolveType(t)
}

func isJSONStringifiable(t reflect.Type) bool {
	if isSpecialBuiltin(t) {
		return false
	}
	switch t.Kind() {
	case reflect.Bool, reflect.String,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64:
		return true
	default:
		return false
	}
}

func (b *reflectBuilder) tsNameFor(t reflect.Type) string {
	if name, ok := b.typeNames[t]; ok {
		return name
	}
	base := SanitizeTypeName(t.Name())
	if existing, taken := b.usedNames[base]; !taken || existing == t {
		b.typeNames[t] = base
		b.usedNames[base] = t
		return base
	}
	// Disambiguate colliding short names from different packages deterministically.
	pkgBase := UpperCamelName(path.Base(t.PkgPath()))
	candidate := base
	if pkgBase != "" {
		candidate = pkgBase + base
	}
	if existing, taken := b.usedNames[candidate]; !taken || existing == t {
		b.typeNames[t] = candidate
		b.usedNames[candidate] = t
		return candidate
	}
	for n := 2; ; n++ {
		numbered := fmt.Sprintf("%s_%d", candidate, n)
		if existing, taken := b.usedNames[numbered]; !taken || existing == t {
			b.typeNames[t] = numbered
			b.usedNames[numbered] = t
			return numbered
		}
	}
}

func (b *reflectBuilder) addNamedType(nt NamedType) {
	if _, exists := b.namedTypes[nt.Name]; !exists {
		b.namedOrder = append(b.namedOrder, nt.Name)
	}
	b.namedTypes[nt.Name] = nt
}

func (b *reflectBuilder) typeDoc(t reflect.Type) string {
	if td, ok := b.typeDocs[t]; ok {
		return td.Doc
	}
	return ""
}

func (b *reflectBuilder) fieldDoc(t reflect.Type, fieldName string) string {
	if td, ok := b.typeDocs[t]; ok && td.FieldDocs != nil {
		return td.FieldDocs[fieldName]
	}
	return ""
}
