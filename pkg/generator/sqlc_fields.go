package generator

import (
	"google.golang.org/protobuf/compiler/protogen"
)

// Field partitions used by the sqlc engine. The GORM generator inlines these
// decisions at each emission site; the sqlc generator needs the same splits in
// three places each (DDL column order, query column order, Go argument order),
// and the three must agree exactly or the positional parameters bind to the
// wrong columns. Naming them once removes that failure mode.

// pkGoFields returns the (sdm.primary_key) fields in declaration order.
func pkGoFields(msg *protogen.Message) []*protogen.Field {
	var out []*protogen.Field
	for _, f := range msg.Fields {
		if getFieldOptions(f).PrimaryKey {
			out = append(out, f)
		}
	}
	return out
}

// piiGoFields returns the fields that have a column on pii_<name>s: the primary
// key, anything marked (sdm.pii) or (sdm.query_index), and foreign keys. Same
// predicate the DDL in sql.go uses.
func piiGoFields(msg *protogen.Message) []*protogen.Field {
	var out []*protogen.Field
	for _, f := range msg.Fields {
		if isPiiColumn(getFieldOptions(f)) {
			out = append(out, f)
		}
	}
	return out
}

// insertablePiiGoFields is piiGoFields without the auto_increment columns —
// those are BIGSERIAL and must be left out of the INSERT column list so
// Postgres assigns them.
func insertablePiiGoFields(msg *protogen.Message) []*protogen.Field {
	var out []*protogen.Field
	for _, f := range piiGoFields(msg) {
		if getFieldOptions(f).AutoIncrement {
			continue
		}
		out = append(out, f)
	}
	return out
}

// autoIncrementGoFields returns the (sdm.auto_increment) fields — the values
// the repo copies back onto the caller's model after an INSERT.
func autoIncrementGoFields(msg *protogen.Message) []*protogen.Field {
	var out []*protogen.Field
	for _, f := range msg.Fields {
		if getFieldOptions(f).AutoIncrement {
			out = append(out, f)
		}
	}
	return out
}

// uniqueGoFields returns the (sdm.unique) fields — each one gets a FetchBy /
// ExistsBy pair.
func uniqueGoFields(msg *protogen.Message) []*protogen.Field {
	var out []*protogen.Field
	for _, f := range msg.Fields {
		if getFieldOptions(f).Unique {
			out = append(out, f)
		}
	}
	return out
}

// chainStoredGoFields returns the fields whose values are appended to
// chain_<name>s. Mirrors the chainAccept closure in repo.go: a PII-backed
// message chains everything that is not the PK, not PII and not a foreign key;
// a chain-only message chains everything except the chain identifier key
// itself, which becomes the row key rather than a field_value.
func chainStoredGoFields(msg *protogen.Message) []*protogen.Field {
	chainOnly := isChainOnly(msg)
	var out []*protogen.Field
	for _, f := range msg.Fields {
		if isChainColumn(getFieldOptions(f), chainOnly) {
			out = append(out, f)
		}
	}
	return out
}

// hashedGoFields returns the fields carrying (sdm.hashed) — each contributes a
// `hashed_<col>` chain row alongside (or instead of) its main value, and a
// `hashed_<col>` column on the view.
func hashedGoFields(msg *protogen.Message) []*protogen.Field {
	var out []*protogen.Field
	for _, f := range msg.Fields {
		if getFieldOptions(f).Hashed {
			out = append(out, f)
		}
	}
	return out
}

// fileHasSqlcRecord reports whether a file contains any message the sqlc engine
// should emit for — used to skip query/repo emission for files that hold only
// value-type messages.
func fileHasSqlcRecord(file *protogen.File) bool {
	for _, msg := range file.Messages {
		if isSdmRecord(msg) {
			return true
		}
	}
	return false
}
