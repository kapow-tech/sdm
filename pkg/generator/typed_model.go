package generator

import (
	"fmt"
	"strings"

	"google.golang.org/protobuf/compiler/protogen"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// This file is the field model of the typed-versioned storage mode: which
// table each proto field becomes a column on, what Postgres type that column
// has, and what Go code moves a value across the boundary. Every other typed-*
// file reads it, so the DDL, the queries and the repo cannot disagree about a
// column's name, position or type.
//
// The layout it describes, per entity (one proto message):
//
//	<name>s          one typed row per object — the version in effect
//	<name>s_private  the (sdm.pii) tier of that same row, written separately
//	<name>s_history  every proposal and every version, as a full typed snapshot
//
// Two message options cut across that, independently of each other.
// (sdm.local) = true drops the shared/private split: a local entity's rows
// never leave the organisation, so every field lands on the one current table
// and tx_hash stays NULL. (sdm.versioned) = false drops the lifecycle: no
// <name>s_history, no version column, no triggers, and the current table(s)
// are written directly. All four combinations exist.
//
// Contrast with the chain storage mode in sql.go, where a shared field is a
// row of (key, field_name, field_value TEXT, version) and the object is
// reassembled by a view with one DISTINCT ON subquery per field.

// typedEntityKind classifies an entity by which current tables it gets.
type typedEntityKind int

const (
	// typedShared has shared fields only: <name>s plus <name>s_history.
	typedShared typedEntityKind = iota
	// typedSharedPrivate has both tiers: <name>s, <name>s_private, <name>s_history.
	typedSharedPrivate
	// typedLocal is (sdm.local) = true: one current table holding every
	// field, and tx_hash is never written because nothing goes on chain.
	typedLocal
)

// typedKindOf classifies msg by its tiers only. Versioning is the other,
// independent dimension — typedNames.Versioned — so a kind says which current
// tables an entity has and nothing about whether it has a history table.
//
// (sdm.local) wins over (sdm.pii): a local entity has no shared tier, so there
// is nothing for the private tier to be separate from and every field lands on
// the one current table.
func typedKindOf(msg *protogen.Message) typedEntityKind {
	if isLocalEntity(msg) {
		return typedLocal
	}
	for _, f := range msg.Fields {
		if getFieldOptions(f).Pii {
			return typedSharedPrivate
		}
	}
	return typedShared
}

// hasPrivate reports whether the entity has a <name>s_private table.
func (k typedEntityKind) hasPrivate() bool { return k == typedSharedPrivate }

func (k typedEntityKind) String() string {
	switch k {
	case typedSharedPrivate:
		return "shared+private"
	case typedLocal:
		return "local"
	default:
		return "shared"
	}
}

// typedNames holds the identifiers of one entity's tables and of the database
// objects hanging off them.
type typedNames struct {
	Model   string // Invoice
	Lower   string // invoice
	Table   string // invoices
	Private string // invoices_private
	History string // invoices_history
	Kind    typedEntityKind
	// Versioned is (sdm.versioned), true unless the entity turned it off. A
	// versioned entity has History, the two triggers and a version column on
	// every current table; an unversioned one has none of them and is written
	// directly.
	Versioned bool
	// PKCol is the (sdm.primary_key) column: the object identity, and the
	// "id" the history table is keyed by.
	PKCol string
}

func newTypedNames(msg *protogen.Message) typedNames {
	model := msg.GoIdent.GoName
	lower := strings.ToLower(model)
	pk := ""
	if f := typedPKField(msg); f != nil {
		pk = string(f.Desc.Name())
	}
	return typedNames{
		Model:     model,
		Lower:     lower,
		Table:     lower + "s",
		Private:   lower + "s_private",
		History:   lower + "s_history",
		Kind:      typedKindOf(msg),
		Versioned: isVersionedEntity(msg),
		PKCol:     pk,
	}
}

// ApplyFn / ApplyTrigger promote an APPROVED version to EFFECTIVE when a
// current row is written with that version. GuardFn / GuardTrigger defend the
// history table against the statuses and the snapshot edits the application
// must not make.
func (n typedNames) ApplyFn() string      { return n.Table + "_apply_version" }
func (n typedNames) ApplyTrigger() string { return n.Table + "_apply_version_trigger" }
func (n typedNames) PrivateApplyTrigger() string {
	return n.Private + "_apply_version_trigger"
}
func (n typedNames) GuardFn() string      { return n.History + "_guard" }
func (n typedNames) GuardTrigger() string { return n.History + "_guard_trigger" }

// OpenIndex is the partial unique index enforcing one open proposal per
// object. Its name names neither its columns nor its predicate, so widening it
// to (id, field_group) later is a plain CREATE/DROP INDEX migration rather
// than a rename every caller has to learn about.
func (n typedNames) OpenIndex() string { return n.History + "_one_open" }

// AsOfIndex backs AsOf: the as-of-date lookup over the closed version periods.
func (n typedNames) AsOfIndex() string { return n.History + "_effective_idx" }

// PendingIndex backs ListWithOpen's pending row: the one proposal shown with
// an object. Partial on the four statuses a proposal can be waiting in, so the
// read never touches the EFFECTIVE and SUPERSEDED rows — which are almost all
// of the table, and none of them a candidate.
func (n typedNames) PendingIndex() string { return n.History + "_pending_idx" }

// ─────────────────────────────────────────────────────────────────────────────
// Field partitions
// ─────────────────────────────────────────────────────────────────────────────

// typedPKField returns the single (sdm.primary_key) field, or nil. Validation
// (ValidateTypedStorage) is what guarantees there is exactly one; callers that
// run after it may rely on a non-nil result.
func typedPKField(msg *protogen.Message) *protogen.Field {
	pk := pkGoFields(msg)
	if len(pk) == 0 {
		return nil
	}
	return pk[0]
}

// typedIsPrivateField reports whether a field's column lives on
// <name>s_private rather than on <name>s. Only an entity with both tiers
// splits; for a local entity (sdm.pii) has no shared tier to hide from and is
// ignored.
func typedIsPrivateField(kind typedEntityKind, field *protogen.Field) bool {
	return kind.hasPrivate() && getFieldOptions(field).Pii
}

// typedSnapshotFields returns every field that is part of the typed snapshot,
// in proto declaration order, excluding the primary key (which is the row's
// identity and is emitted first by every builder). The history table carries
// exactly these columns, both tiers together.
func typedSnapshotFields(msg *protogen.Message) []*protogen.Field {
	pk := typedPKField(msg)
	var out []*protogen.Field
	for _, f := range msg.Fields {
		if f == pk {
			continue
		}
		out = append(out, f)
	}
	return out
}

// typedTierFields returns the snapshot fields whose columns live on one
// current table, in proto declaration order and without the primary key.
// private=false is <name>s, private=true is <name>s_private.
func typedTierFields(msg *protogen.Message, private bool) []*protogen.Field {
	kind := typedKindOf(msg)
	var out []*protogen.Field
	for _, f := range typedSnapshotFields(msg) {
		if typedIsPrivateField(kind, f) == private {
			out = append(out, f)
		}
	}
	return out
}

// typedSharedSnapshotFields returns the snapshot fields on the shared current
// table: everything except the (sdm.pii) tier. These are the columns a change
// arriving over the chain carries — every organisation sees them, and they are
// what RecordFromChain compares a recorded version against.
func typedSharedSnapshotFields(msg *protogen.Message) []*protogen.Field {
	return typedTierFields(msg, false)
}

// typedPiiSnapshotFields returns the snapshot fields on <name>s_private, empty
// for an entity without a private tier. In the history table these columns are
// nullable: an organisation that did not propose a version never holds its
// private values, and NULL is how it records not holding them.
func typedPiiSnapshotFields(msg *protogen.Message) []*protogen.Field {
	return typedTierFields(msg, true)
}

// typedIndexedFields returns the fields List may filter and sort on: the
// primary key and every column carrying an index or a uniqueness constraint.
// Restricting List to these is what keeps a sorted page an index scan instead
// of a sort over the whole table.
func typedIndexedFields(msg *protogen.Message) []*protogen.Field {
	var out []*protogen.Field
	for _, f := range msg.Fields {
		o := getFieldOptions(f)
		if o.PrimaryKey || o.Unique || o.QueryIndex || o.References != "" {
			out = append(out, f)
		}
	}
	return out
}

// typedFileMessages returns the messages of one proto file that become
// entities, skipping value types (a message with no primary key, used inline
// as JSON).
func typedFileMessages(file *protogen.File) []*protogen.Message {
	var out []*protogen.Message
	for _, msg := range file.Messages {
		if isSdmRecord(msg) {
			out = append(out, msg)
		}
	}
	return out
}

// ─────────────────────────────────────────────────────────────────────────────
// Column types
// ─────────────────────────────────────────────────────────────────────────────

// typedBaseSQLType is the Postgres type sdm derives from a proto field's own
// type, before (sdm.sql_type) has a say. It is also the type a sql_type column
// is cast to on the way out and from on the way in, so a `string` field stored
// as numeric(78,0) is still written and read as text.
func typedBaseSQLType(field *protogen.Field) string {
	if isProtoTimestamp(field) {
		return "TIMESTAMPTZ"
	}
	if isJsonStored(field, getFieldOptions(field)) {
		// Nested messages, repeated messages and (sdm.json) strings all land
		// in a single JSONB column.
		return "JSONB"
	}
	base := typedScalarSQLType(field)
	if field.Desc.IsList() {
		return base + "[]"
	}
	return base
}

// typedScalarSQLType maps one proto scalar (or enum) kind to its Postgres
// type, ignoring repetition.
func typedScalarSQLType(field *protogen.Field) string {
	switch field.Desc.Kind() {
	case protoreflect.BytesKind:
		return "BYTEA"
	case protoreflect.BoolKind:
		return "BOOLEAN"
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind,
		protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return "INTEGER"
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind,
		protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return "BIGINT"
	case protoreflect.DoubleKind:
		return "DOUBLE PRECISION"
	case protoreflect.FloatKind:
		return "REAL"
	default:
		// Strings and enums both sit in a TEXT column; an enum stores its
		// proto name, which is what the generated reader reverses.
		return "TEXT"
	}
}

// typedColumnType is the type the column is declared with: (sdm.sql_type) when
// set, otherwise the derived type.
func typedColumnType(field *protogen.Field) string {
	if t := getFieldOptions(field).SQLType; t != "" {
		return t
	}
	return typedBaseSQLType(field)
}

// typedColumnDef renders a column of a current or history table.
// nullable=true drops the NOT NULL a field would otherwise get — the history
// table keeps each field's declared nullability, so a NOT NULL field has to be
// supplied by the proposal that introduces it.
func typedColumnDef(field *protogen.Field, nullable bool) ColumnDef {
	def := typedColumnType(field)
	if !nullable && !isOptionalField(field) {
		def += " NOT NULL"
	}
	if c := getFieldOptions(field).Check; c != "" {
		def += " CHECK (" + c + ")"
	}
	return ColumnDef{Name: string(field.Desc.Name()), Definition: def}
}

// typedHasSQLTypeOverride reports whether a field's column type was set by
// (sdm.sql_type), which is what makes the casts below necessary.
func typedHasSQLTypeOverride(field *protogen.Field) bool {
	return getFieldOptions(field).SQLType != ""
}

// typedSelectExpr is how a column is read: qualified by its table's alias, and
// cast back to the derived type when (sdm.sql_type) moved it off it. The alias
// of the resulting column is always the plain column name, so the position of
// a value in a result row matches the position of the field in the model.
func typedSelectExpr(field *protogen.Field, alias string) string {
	col := string(field.Desc.Name())
	ref := col
	if alias != "" {
		ref = alias + "." + col
	}
	if !typedHasSQLTypeOverride(field) {
		return ref
	}
	return fmt.Sprintf("%s::%s AS %s", ref, strings.ToLower(typedBaseSQLType(field)), col)
}

// typedBindExpr is how a value is written: the placeholder, cast through the
// derived type into the declared one when (sdm.sql_type) is in play. The
// double cast is deliberate — the first cast fixes the parameter's type so the
// driver knows what to send, the second is the assignment Postgres will not
// make implicitly.
func typedBindExpr(field *protogen.Field, n int) string {
	p := fmt.Sprintf("$%d", n)
	if !typedHasSQLTypeOverride(field) {
		return p
	}
	return fmt.Sprintf("%s::%s::%s", p,
		strings.ToLower(typedBaseSQLType(field)),
		strings.ToLower(typedColumnType(field)))
}

// ─────────────────────────────────────────────────────────────────────────────
// Validation
// ─────────────────────────────────────────────────────────────────────────────

// typedReservedColumnList are the columns the layout writes itself: the
// version bookkeeping on the current tables and the proposal bookkeeping on
// the history table. A proto field may not be named after any of them.
var typedReservedColumnList = []string{
	"version", "base_version", "tx_hash", "tx_hashes", "remark", "status",
	"effective_from", "effective_to", "source",
	"proposed_by", "proposed_by_org", "proposed_at", "actions",
}

var typedReservedColumns = func() map[string]bool {
	m := make(map[string]bool, len(typedReservedColumnList))
	for _, c := range typedReservedColumnList {
		m[c] = true
	}
	return m
}()

// ValidateTypedStorage checks the proto files against what the typed-versioned
// storage mode can express, and reports every problem it finds rather than the
// first — a proto set usually needs the same fix in several places.
//
// The rules:
//   - an entity needs exactly one (sdm.primary_key) field, because the history
//     table is keyed by (that column, version) and a composite identity has
//     nowhere to go in it;
//   - (sdm.chain_identifier_key) belongs to the chain layout: in the typed
//     layout the primary key is the identity;
//   - (sdm.auto_increment) cannot be the identity of a versioned object — a
//     proposal has to name the object it is a proposal for before the row
//     exists;
//   - (sdm.references) must name a generated entity, so the foreign key has a
//     table to point at;
//   - a field may not take one of the column names the layout itself uses, or
//     the version bookkeeping and the data would collide in the same table.
func ValidateTypedStorage(files []*protogen.File) error {
	var problems []string
	add := func(format string, args ...any) {
		problems = append(problems, fmt.Sprintf(format, args...))
	}

	// Entities that exist across the whole run, so a reference can be checked.
	entities := map[string]*protogen.Message{}
	for _, f := range files {
		if !f.Generate {
			continue
		}
		for _, msg := range typedFileMessages(f) {
			if _, dup := entities[string(msg.Desc.Name())]; !dup {
				entities[string(msg.Desc.Name())] = msg
			}
		}
	}

	for _, f := range files {
		if !f.Generate {
			continue
		}
		for _, msg := range typedFileMessages(f) {
			where := fmt.Sprintf("%s: %s", f.Desc.Path(), msg.Desc.Name())

			switch pk := pkGoFields(msg); len(pk) {
			case 1:
				if getFieldOptions(pk[0]).AutoIncrement {
					add("%s: %s is (sdm.primary_key) and (sdm.auto_increment): "+
						"storage typed-versioned needs the identity to exist before the row does, "+
						"because a proposal is written against it; drop (sdm.auto_increment)",
						where, pk[0].Desc.Name())
				}
			case 0:
				add("%s: no (sdm.primary_key) field: storage typed-versioned keys both the "+
					"current table and the history table on it", where)
			default:
				var names []string
				for _, f := range pk {
					names = append(names, string(f.Desc.Name()))
				}
				add("%s: %d (sdm.primary_key) fields (%s): storage typed-versioned supports a "+
					"single-column primary key, because the history table is keyed by "+
					"(that column, version)", where, len(pk), strings.Join(names, ", "))
			}

			for _, field := range msg.Fields {
				o := getFieldOptions(field)
				if col := string(field.Desc.Name()); typedReservedColumns[col] {
					add("%s.%s: %q is one of the columns storage typed-versioned writes "+
						"itself (%s); rename the field", where, field.Desc.Name(), col,
						strings.Join(typedReservedColumnList, ", "))
				}
				if o.ChainIdentifierKey {
					add("%s.%s: (sdm.chain_identifier_key) belongs to storage chain; "+
						"under storage typed-versioned the (sdm.primary_key) field is the identity",
						where, field.Desc.Name())
				}
				if o.References == "" {
					continue
				}
				parts := strings.SplitN(o.References, ".", 2)
				if len(parts) != 2 {
					add("%s.%s: malformed (sdm.references) %q (want \"Message.field\")",
						where, field.Desc.Name(), o.References)
					continue
				}
				target, ok := entities[parts[0]]
				if !ok {
					add("%s.%s: (sdm.references) %q names no generated entity %q",
						where, field.Desc.Name(), o.References, parts[0])
					continue
				}
				if tpk := typedPKField(target); tpk == nil || string(tpk.Desc.Name()) != parts[1] {
					want := "its primary key"
					if tpk != nil {
						want = fmt.Sprintf("%q, its primary key", tpk.Desc.Name())
					}
					add("%s.%s: (sdm.references) %q points at a column that is not %s: under "+
						"storage typed-versioned a foreign key targets the referenced entity's "+
						"primary key", where, field.Desc.Name(), o.References, want)
				}
			}
		}
	}

	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("storage typed-versioned: %d problem(s):\n  - %s",
		len(problems), strings.Join(problems, "\n  - "))
}

// ─────────────────────────────────────────────────────────────────────────────
// Migration state
// ─────────────────────────────────────────────────────────────────────────────

// buildFileEntities records what the generator was told about each entity of
// one proto file, for the migration state. It returns nothing outside the
// typed-versioned storage mode, which is what keeps a state file written by
// either mode readable by both.
func buildFileEntities(file *protogen.File, opts Options) []EntityState {
	if !opts.typed() {
		return nil
	}
	var out []EntityState
	for _, msg := range typedFileMessages(file) {
		pk := typedPKField(msg)
		if pk == nil {
			continue
		}
		n := newTypedNames(msg)
		e := EntityState{
			Message: string(msg.Desc.Name()),
			Kind:    n.Kind.String(),
			Table:   n.Table,
		}
		if n.Versioned {
			e.History = n.History
		} else {
			// Recorded the way the option reads, so a state file written
			// before (sdm.versioned) existed stays byte-identical.
			e.Unversioned = true
		}
		if n.Kind.hasPrivate() {
			e.Private = n.Private
		}
		e.Fields = append(e.Fields, typedFieldState(n, pk))
		for _, f := range typedSnapshotFields(msg) {
			e.Fields = append(e.Fields, typedFieldState(n, f))
		}
		out = append(out, e)
	}
	return out
}

// typedFieldState records one field.
func typedFieldState(n typedNames, field *protogen.Field) FieldState {
	o := getFieldOptions(field)
	tier := "shared"
	if typedIsPrivateField(n.Kind, field) {
		tier = "private"
	}
	return FieldState{
		Name:       string(field.Desc.Name()),
		Tier:       tier,
		ColumnType: typedColumnType(field),
		SQLType:    o.SQLType,
		Check:      o.Check,
		FieldGroup: o.FieldGroup,
		Nullable:   isOptionalField(field),
		PrimaryKey: o.PrimaryKey,
	}
}
