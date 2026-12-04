package generator

import (
	"fmt"
	"strings"

	"google.golang.org/protobuf/compiler/protogen"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// The Go side of the typed-versioned field model: what a column is scanned
// into, how that lands back on the proto field, and how a proto field is bound
// as a parameter. The three have to be exact inverses of each other, so they
// live next to one another.

// typedScalarGoType is the Go type of one proto scalar — the type the
// protoc-gen-go field has, ignoring repetition and presence.
func typedScalarGoType(field *protogen.Field) string {
	switch field.Desc.Kind() {
	case protoreflect.StringKind:
		return "string"
	case protoreflect.BoolKind:
		return "bool"
	case protoreflect.BytesKind:
		return "[]byte"
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		return "int32"
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return "uint32"
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return "int64"
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return "uint64"
	case protoreflect.DoubleKind:
		return "float64"
	case protoreflect.FloatKind:
		return "float32"
	case protoreflect.EnumKind:
		return field.Enum.GoIdent.GoName
	default:
		return "string"
	}
}

// typedRawScalarGoType is the Go type one column's value arrives as. It
// follows the column's Postgres type, which for an enum is TEXT and for an
// unsigned proto integer is the signed type of the same width.
func typedRawScalarGoType(field *protogen.Field) string {
	switch typedScalarSQLType(field) {
	case "BOOLEAN":
		return "bool"
	case "BYTEA":
		return "[]byte"
	case "INTEGER":
		return "int32"
	case "BIGINT":
		return "int64"
	case "DOUBLE PRECISION":
		return "float64"
	case "REAL":
		return "float32"
	default:
		return "string"
	}
}

// typedRawGoType is the Go type a column is scanned into: a pointer for a
// scalar, so NULL is representable, a slice for an array or for anything
// stored as bytes.
//
// A (sdm.sql_type) column does not change this — reads cast it back to the
// type the proto field implies, which is the point of the cast.
func typedRawGoType(field *protogen.Field) string {
	if isProtoTimestamp(field) {
		return "*time.Time"
	}
	if isJsonStored(field, getFieldOptions(field)) {
		// A nested message, a repeated message or an (sdm.json) string: one
		// JSONB column either way.
		return "[]byte"
	}
	if field.Desc.IsList() {
		return "[]" + typedRawScalarGoType(field)
	}
	if t := typedRawScalarGoType(field); t == "[]byte" {
		return t
	}
	return "*" + typedRawScalarGoType(field)
}

// typedRawFieldName is the name of a column's field on the generated scan
// struct: the column name in Go spelling, first letter lower-cased.
// ValidateTypedStorage keeps proto fields off the bookkeeping column names, so
// these cannot collide with version / txHash / remark.
func typedRawFieldName(field *protogen.Field) string {
	return lowerFirst(sqlcGoName(string(field.Desc.Name())))
}

// typedAssign emits the statements that put one scanned column back on the
// proto message. raw and msg are the variable names holding the scan struct
// and the message being built.
func typedAssign(g *protogen.GeneratedFile, field *protogen.Field, raw, msg string) {
	o := getFieldOptions(field)
	src := raw + "." + typedRawFieldName(field)
	dst := msg + "." + field.GoName

	switch {
	case isProtoTimestamp(field):
		g.P("  if ", src, " != nil {")
		g.P("    ", dst, " = timestamppb.New(*", src, ")")
		g.P("  }")

	case needsProtojsonMarshal(field):
		g.P("  if len(", src, ") > 0 {")
		g.P("    _m := &", field.Message.GoIdent.GoName, "{}")
		g.P("    if err := protojson.Unmarshal(", src, ", _m); err != nil { return nil, err }")
		g.P("    ", dst, " = _m")
		g.P("  }")

	case needsRepeatedProtojsonMarshal(field):
		g.P("  if len(", src, ") > 0 {")
		g.P("    var _raw []json.RawMessage")
		g.P("    if err := json.Unmarshal(", src, ", &_raw); err != nil { return nil, err }")
		g.P("    _out := make([]*", field.Message.GoIdent.GoName, ", 0, len(_raw))")
		g.P("    for _, _r := range _raw {")
		g.P("      _m := &", field.Message.GoIdent.GoName, "{}")
		g.P("      if err := protojson.Unmarshal(_r, _m); err != nil { return nil, err }")
		g.P("      _out = append(_out, _m)")
		g.P("    }")
		g.P("    ", dst, " = _out")
		g.P("  }")

	case o.Json:
		// The column is JSONB; the proto field is the JSON text itself.
		if isOptionalField(field) {
			g.P("  if ", src, " != nil {")
			g.P("    _s := string(", src, ")")
			g.P("    ", dst, " = &_s")
			g.P("  }")
			return
		}
		g.P("  ", dst, " = string(", src, ")")

	case field.Desc.IsList():
		if field.Desc.Kind() == protoreflect.EnumKind {
			enum := field.Enum.GoIdent.GoName
			g.P("  if len(", src, ") > 0 {")
			g.P("    _out := make([]", enum, ", 0, len(", src, "))")
			g.P("    for _, _s := range ", src, " { _out = append(_out, ", enum, "(", enum, "_value[_s])) }")
			g.P("    ", dst, " = _out")
			g.P("  }")
			return
		}
		if typedScalarGoType(field) != typedRawScalarGoType(field) {
			// An unsigned proto integer in a signed column.
			g.P("  if len(", src, ") > 0 {")
			g.P("    _out := make([]", typedScalarGoType(field), ", 0, len(", src, "))")
			g.P("    for _, _v := range ", src, " { _out = append(_out, ", typedScalarGoType(field), "(_v)) }")
			g.P("    ", dst, " = _out")
			g.P("  }")
			return
		}
		g.P("  ", dst, " = ", src)

	case field.Desc.Kind() == protoreflect.EnumKind:
		enum := field.Enum.GoIdent.GoName
		if isOptionalField(field) {
			g.P("  if ", src, " != nil {")
			g.P("    _e := ", enum, "(", enum, "_value[*", src, "])")
			g.P("    ", dst, " = &_e")
			g.P("  }")
			return
		}
		g.P("  if ", src, " != nil {")
		g.P("    ", dst, " = ", enum, "(", enum, "_value[*", src, "])")
		g.P("  }")

	case field.Desc.Kind() == protoreflect.BytesKind:
		g.P("  ", dst, " = ", src)

	case isOptionalField(field):
		if typedScalarGoType(field) == typedRawScalarGoType(field) {
			// Same shape on both sides: the scanned pointer is the field.
			g.P("  ", dst, " = ", src)
			return
		}
		g.P("  if ", src, " != nil {")
		g.P("    _v := ", typedScalarGoType(field), "(*", src, ")")
		g.P("    ", dst, " = &_v")
		g.P("  }")

	default:
		g.P("  if ", src, " != nil {")
		if typedScalarGoType(field) == typedRawScalarGoType(field) {
			g.P("    ", dst, " = *", src)
		} else {
			g.P("    ", dst, " = ", typedScalarGoType(field), "(*", src, ")")
		}
		g.P("  }")
	}
}

// typedBindPre emits the statements that have to run before one proto field
// can be bound — a protojson marshal can fail, and a composite argument list
// has nowhere to put the error — leaving the value in the local
// typedBindTemp names. onErr is what the enclosing function returns on a
// marshal failure, e.g. "0, err".
//
// The bound expression's type matches what typedAssign reads back, so a value
// written and then read returns as it went in.
func typedBindPre(g *protogen.GeneratedFile, field *protogen.Field, msg, onErr string) {
	src := msg + "." + field.GoName
	v := typedBindTemp(field)
	switch {
	case needsProtojsonMarshal(field):
		g.P("    var ", v, " []byte")
		g.P("    if ", src, " != nil {")
		g.P("      _b, err := protojson.Marshal(", src, ")")
		g.P("      if err != nil { return ", onErr, " }")
		g.P("      ", v, " = _b")
		g.P("    }")
	case needsRepeatedProtojsonMarshal(field):
		// Seeded with the empty array so an empty slice is still valid JSON.
		g.P("    ", v, " := []byte(\"[]\")")
		g.P("    if len(", src, ") > 0 {")
		g.P("      _parts := make([]string, 0, len(", src, "))")
		g.P("      for _, _item := range ", src, " {")
		g.P("        _b, err := protojson.Marshal(_item)")
		g.P("        if err != nil { return ", onErr, " }")
		g.P("        _parts = append(_parts, string(_b))")
		g.P("      }")
		g.P("      ", v, " = []byte(\"[\" + strings.Join(_parts, \",\") + \"]\")")
		g.P("    }")
	case field.Desc.IsList() && field.Desc.Kind() == protoreflect.EnumKind:
		g.P("    ", v, " := make([]string, 0, len(", src, "))")
		g.P("    for _, _e := range ", src, " { ", v, " = append(", v, ", _e.String()) }")
	case field.Desc.IsList() && typedScalarGoType(field) != typedRawScalarGoType(field):
		raw := typedRawScalarGoType(field)
		g.P("    ", v, " := make([]", raw, ", 0, len(", src, "))")
		g.P("    for _, _v := range ", src, " { ", v, " = append(", v, ", ", raw, "(_v)) }")
	case isOptionalField(field) && typedScalarGoType(field) != typedRawScalarGoType(field):
		raw := typedRawScalarGoType(field)
		g.P("    var ", v, " *", raw)
		g.P("    if ", src, " != nil {")
		g.P("      _v := ", raw, "(*", src, ")")
		g.P("      ", v, " = &_v")
		g.P("    }")
	case isOptionalField(field) && field.Desc.Kind() == protoreflect.EnumKind:
		g.P("    var ", v, " *string")
		g.P("    if ", src, " != nil {")
		g.P("      _s := ", src, ".String()")
		g.P("      ", v, " = &_s")
		g.P("    }")
	}
}

// typedBindTemp is the name of the local holding a pre-computed bind value.
func typedBindTemp(field *protogen.Field) string {
	return "_arg" + field.GoName
}

// typedBindExprGo returns the argument expression for one proto field.
func typedBindExprGo(field *protogen.Field, msg string) string {
	o := getFieldOptions(field)
	src := msg + "." + field.GoName
	switch {
	case needsProtojsonMarshal(field), needsRepeatedProtojsonMarshal(field):
		return typedBindTemp(field)
	case o.Json:
		// An empty document is bound as NULL rather than as the empty string:
		// '' is not valid JSON, so a nullable column gets the absence it
		// means and a NOT NULL one reports a missing value rather than a
		// syntax error.
		if isOptionalField(field) {
			return "sdmTypedJSONPtr(" + src + ")"
		}
		return "sdmTypedJSON(" + src + ")"
	case isProtoTimestamp(field):
		return "sdmTypedTime(" + src + ")"
	case field.Desc.IsList():
		if field.Desc.Kind() == protoreflect.EnumKind ||
			typedScalarGoType(field) != typedRawScalarGoType(field) {
			return typedBindTemp(field)
		}
		return src
	case field.Desc.Kind() == protoreflect.EnumKind:
		if isOptionalField(field) {
			return typedBindTemp(field)
		}
		return src + ".String()"
	case field.Desc.Kind() == protoreflect.BytesKind:
		return src
	case isOptionalField(field):
		if typedScalarGoType(field) != typedRawScalarGoType(field) {
			return typedBindTemp(field)
		}
		return src
	default:
		if typedScalarGoType(field) != typedRawScalarGoType(field) {
			return typedRawScalarGoType(field) + "(" + src + ")"
		}
		return src
	}
}

// typedKeyGoType is the Go type of the primary key as a method parameter.
func typedKeyGoType(field *protogen.Field) string {
	if field.Desc.Kind() == protoreflect.EnumKind {
		return "string"
	}
	return typedScalarGoType(field)
}

// typedKeyFieldExpr converts a primary-key parameter back into the value the
// proto field holds, for the one place that assigns it rather than binds it:
// building the message a proposal is written from, where the identity comes
// from the parameter and not from either half the caller passed.
func typedKeyFieldExpr(g *protogen.GeneratedFile, field *protogen.Field, name string) string {
	if field.Desc.Kind() == protoreflect.EnumKind {
		// An enum key travels as the value's proto name, which is how it is
		// stored; the generated name-to-value map is what turns it back.
		enum := g.QualifiedGoIdent(field.Enum.GoIdent)
		return enum + "(" + enum + "_value[" + name + "])"
	}
	if typedScalarGoType(field) != typedKeyGoType(field) {
		return typedScalarGoType(field) + "(" + name + ")"
	}
	return name
}

// typedKeyArgExpr binds a primary-key parameter.
func typedKeyArgExpr(field *protogen.Field, name string) string {
	if typedScalarGoType(field) != typedRawScalarGoType(field) {
		return typedRawScalarGoType(field) + "(" + name + ")"
	}
	return name
}

// typedFilterFields returns the fields List and Count may narrow on: the
// indexed columns, minus the shapes an equality test on a btree index does not
// fit — a repeated column and anything stored as JSON.
func typedFilterFields(msg *protogen.Message) []*protogen.Field {
	var out []*protogen.Field
	for _, f := range typedIndexedFields(msg) {
		if f.Desc.IsList() || isJsonStored(f, getFieldOptions(f)) {
			continue
		}
		out = append(out, f)
	}
	return out
}

// typedFilterGoType is the Go type of one filter field: a pointer, so "not
// set" is distinct from "equals the zero value".
func typedFilterGoType(field *protogen.Field) string {
	if isProtoTimestamp(field) {
		return "*time.Time"
	}
	if field.Desc.Kind() == protoreflect.BytesKind {
		return "[]byte"
	}
	return "*" + typedScalarGoType(field)
}

// typedFilterBind returns the condition's bind expression and the Go
// expression that tests whether the filter field is set.
func typedFilterBind(field *protogen.Field, recv string) (set, bind string) {
	src := recv + "." + field.GoName
	switch {
	case isProtoTimestamp(field):
		return src + " != nil", "*" + src
	case field.Desc.Kind() == protoreflect.BytesKind:
		return "len(" + src + ") > 0", src
	case field.Desc.Kind() == protoreflect.EnumKind:
		return src + " != nil", "(*" + src + ").String()"
	default:
		if typedScalarGoType(field) != typedRawScalarGoType(field) {
			return src + " != nil", typedRawScalarGoType(field) + "(*" + src + ")"
		}
		return src + " != nil", "*" + src
	}
}

// typedQualifiedColumn names a field's column with the alias of the table it
// lives on, as every current-row statement aliases them.
func typedQualifiedColumn(n typedNames, field *protogen.Field) string {
	// One current table, so one alias. The (sdm.pii) tier is columns of it
	// like any other: what makes them private is who holds a value there, not
	// where the column lives.
	return "s." + string(field.Desc.Name())
}

// typedOrderConstName is the Go constant naming one sortable column.
func typedOrderConstName(n typedNames, field *protogen.Field) string {
	return n.Model + "OrderBy" + field.GoName
}

// article is "a" or "an" for a word, so the generated doc comments read like
// prose rather than like a template.
func article(word string) string {
	if word == "" {
		return "a"
	}
	switch word[0] {
	case 'A', 'E', 'I', 'O', 'U', 'a', 'e', 'i', 'o', 'u':
		return "an"
	}
	return "a"
}

// goStringLit renders s as a Go raw string literal when it is safe to, and as
// an interpreted one otherwise. The SQL sdm generates never contains a
// backtick, so the raw form is what is used in practice and the generated file
// stays readable.
func goStringLit(s string) string {
	if !strings.Contains(s, "`") {
		return "`" + s + "`"
	}
	return fmt.Sprintf("%q", s)
}
