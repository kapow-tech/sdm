package generator

import (
	"fmt"

	"google.golang.org/protobuf/compiler/protogen"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// sqlcKind is the Go type sqlc gives a column, as a small closed set. The repo
// generator needs it on both sides of every call: to wrap a proto value on the
// way into a params struct, and to unwrap a row field on the way back into a
// proto message.
//
// The mapping below is sqlc's postgres/pgx-v5 default, confirmed against
// sqlc v1.31 output rather than inferred: a nullable scalar becomes a pgtype
// wrapper, a NOT NULL scalar becomes the plain Go type, timestamptz is always a
// pgtype.Timestamptz regardless of nullability, jsonb is []byte, and an array
// column becomes a Go slice of the element type. If a later sqlc release
// changes any of this, the generated repo stops compiling — a loud failure,
// which is the behaviour to want here.
type sqlcKind int

const (
	kindText        sqlcKind = iota // pgtype.Text
	kindTextNotNull                 // string
	kindInt8                        // pgtype.Int8
	kindInt8NotNull                 // int64
	kindFloat8                      // pgtype.Float8
	kindTimestamptz                 // pgtype.Timestamptz
	kindJSONB                       // []byte
	kindStringArray                 // []string
	kindInt8Array                   // []int64
	kindFloat8Array                 // []float64
)

// piiColumnKind returns the sqlc kind of a field's column on pii_<name>s.
// Nullability follows the DDL: only primary-key columns are NOT NULL, because
// sql.go emits no other NOT NULL constraints on PII columns.
func piiColumnKind(field *protogen.Field, opts SdmOptions) sqlcKind {
	notNull := opts.PrimaryKey

	switch {
	case opts.AutoIncrement:
		// BIGSERIAL, and always the primary key in practice.
		return kindInt8NotNull
	case isProtoTimestamp(field):
		return kindTimestamptz
	case isJsonStored(field, opts):
		// Nested messages, repeated messages and (sdm.json) strings all land in
		// a single JSONB column.
		return kindJSONB
	case field.Desc.IsList():
		return arrayKind(field)
	}

	switch field.Desc.Kind() {
	case protoreflect.Int64Kind, protoreflect.Int32Kind:
		if notNull {
			return kindInt8NotNull
		}
		return kindInt8
	case protoreflect.DoubleKind, protoreflect.FloatKind:
		return kindFloat8
	default:
		// Strings and enums both sit in a TEXT column.
		if notNull {
			return kindTextNotNull
		}
		return kindText
	}
}

// viewColumnKind returns the sqlc kind of a field's column on the generated
// view. PII-backed columns are projected straight through, so they keep their
// table kind; chain-stored columns come from chain_<name>s.field_value, which is
// TEXT, and only the casts the view applies change that — ::jsonb for JSON and
// message fields, ::timestamptz for timestamps.
//
// The consequence worth noting: a chain-stored repeated scalar arrives as TEXT
// holding a Postgres array literal, not as a real array column, so reading it
// back means parsing that literal.
func viewColumnKind(field *protogen.Field, opts SdmOptions, chainOnly bool) sqlcKind {
	if chainOnly && opts.ChainIdentifierKey {
		// A chain-only view has no PII table to project from: the key column is
		// `keys.key`, which is chain_<name>s.key — TEXT NOT NULL — whatever the
		// proto field's own type is.
		return kindTextNotNull
	}
	if isPiiColumn(opts) {
		return piiColumnKind(field, opts)
	}
	switch {
	case isProtoTimestamp(field):
		return kindTimestamptz
	case isJsonStored(field, opts):
		return kindJSONB
	default:
		return kindText
	}
}

// arrayKind maps a repeated scalar field to the Go slice sqlc produces for its
// Postgres array column.
func arrayKind(field *protogen.Field) sqlcKind {
	switch field.Desc.Kind() {
	case protoreflect.Int64Kind, protoreflect.Int32Kind:
		return kindInt8Array
	case protoreflect.DoubleKind, protoreflect.FloatKind:
		return kindFloat8Array
	default:
		return kindStringArray
	}
}

// ── Crossing into sqlc ──────────────────────────────────────────────────────

// sqlcParamExpr returns the Go expression that converts `src` — a field on the
// caller's proto model — into the value a sqlc params struct field expects.
// jsonVar supplies the name of the pre-marshalled []byte variable for message
// fields, which must be computed ahead of the struct literal so a marshal error
// can be returned.
func sqlcParamExpr(field *protogen.Field, opts SdmOptions, kind sqlcKind, src, jsonVar string) string {
	switch kind {
	case kindJSONB:
		switch {
		case needsProtojsonMarshal(field), needsRepeatedProtojsonMarshal(field):
			return jsonVar
		default:
			// (sdm.json) string — the caller already holds JSON text.
			return fmt.Sprintf("[]byte(%s)", src)
		}
	case kindTimestamptz:
		// AsTime is nil-safe: a nil Timestamp yields the zero time.
		return fmt.Sprintf("sdmTimestamptz(%s.AsTime())", src)
	case kindStringArray, kindInt8Array, kindFloat8Array:
		return src
	case kindTextNotNull:
		switch {
		case field.Desc.Kind() == protoreflect.EnumKind:
			return fmt.Sprintf("%s.String()", src)
		case field.Desc.Kind() == protoreflect.StringKind:
			return src
		default:
			// A non-string Go value bound to a TEXT column — the chain key of a
			// chain-only message, which is TEXT however the proto declares it.
			return fmt.Sprintf("fmt.Sprintf(\"%%v\", %s)", src)
		}
	case kindText:
		if field.Desc.Kind() == protoreflect.EnumKind {
			// Store the enum's proto name, matching how the chain table stores
			// it, so both representations read back through the same _value map.
			return fmt.Sprintf("sdmText(%s.String())", src)
		}
		return fmt.Sprintf("sdmText(%s)", src)
	case kindInt8NotNull:
		return src
	case kindInt8:
		return fmt.Sprintf("sdmInt8(int64(%s))", src)
	case kindFloat8:
		return fmt.Sprintf("sdmFloat8(float64(%s))", src)
	default:
		return src
	}
}

// ── Chain serialisation ─────────────────────────────────────────────────────

// chainValueExpr returns the Go expression producing the TEXT that goes into
// chain_<name>s.field_value. The exact byte form matters beyond storage: the
// skip-if-unchanged check compares it against what the table already holds, so
// a change here would make every field look modified on the next save.
func chainValueExpr(field *protogen.Field, opts SdmOptions, src, jsonVar string) string {
	switch {
	case isProtoTimestamp(field):
		return fmt.Sprintf("%s.AsTime().Format(time.RFC3339Nano)", src)
	case needsProtojsonMarshal(field), needsRepeatedProtojsonMarshal(field):
		return fmt.Sprintf("string(%s)", jsonVar)
	case opts.Json:
		return fmt.Sprintf("string(%s)", src)
	case field.Desc.IsList():
		// Postgres array literal, so the view's text value survives a ::text[]
		// cast if a caller adds one.
		return fmt.Sprintf("pgArrayLiteral(sdmFormatSlice(%s))", src)
	default:
		// Enums stringify to their proto name here, which is what the view
		// exposes and what the _value map reverses.
		return fmt.Sprintf("fmt.Sprintf(\"%%v\", %s)", src)
	}
}
