package generator

import (
	"fmt"
	"path"
	"strings"

	"google.golang.org/protobuf/compiler/protogen"
)

// SchemaObjectKind classifies a SchemaObject.
type SchemaObjectKind string

// The kinds of schema object sdm emits.
const (
	KindTable    SchemaObjectKind = "table"
	KindFunction SchemaObjectKind = "function"
	KindTrigger  SchemaObjectKind = "trigger"
	KindIndex    SchemaObjectKind = "index"
	KindView     SchemaObjectKind = "view"
)

// ColumnDef is one table column. Definition is everything after the column
// name exactly as emitted, e.g. "TEXT NOT NULL DEFAULT ”".
type ColumnDef struct {
	Name       string `json:"name"`
	Definition string `json:"definition"`
}

// SchemaObject is one database object the generator creates. The schema file
// (<name>_sdm_schema.sql) is rendered from these, as are the goose migrations.
type SchemaObject struct {
	Kind SchemaObjectKind `json:"kind"`
	// Name is the object name, e.g. pii_users, chain_users_set_version_trigger.
	Name string `json:"name"`
	// Table is the owning table for triggers and indexes; empty otherwise.
	Table string `json:"table,omitempty"`
	// Create is the exact SQL as written to the schema file, without the
	// trailing blank line.
	Create string `json:"create"`
	// Drop is the single statement that removes the object.
	Drop string `json:"drop"`
	// Columns lists a table's columns in order (tables only).
	Columns []ColumnDef `json:"columns,omitempty"`
	// Constraints lists a table's table-level constraints exactly as emitted,
	// without indentation or trailing comma (tables only).
	Constraints []string `json:"constraints,omitempty"`
}

// FieldState is what the generator was told about one field of one entity,
// recorded in the migration state. Objects already say what was emitted; this
// says what asked for it, which is the part a later migration has to reason
// about — a type override is a decision, not a derivation, and a field group
// has no effect on the schema yet at all.
type FieldState struct {
	// Name is the column name.
	Name string `json:"name"`
	// Tier is "shared" or "private": which current table the column is on.
	Tier string `json:"tier"`
	// ColumnType is the type the column was emitted with.
	ColumnType string `json:"column_type"`
	// SQLType is the (sdm.sql_type) override, when one was given. Empty means
	// ColumnType was derived from the proto type.
	SQLType string `json:"sql_type,omitempty"`
	// Check is the (sdm.check) expression, when one was given.
	Check string `json:"check,omitempty"`
	// FieldGroup is the (sdm.field_group) the field was put in. Recorded and
	// otherwise unused: the open-proposal index is per object today, and
	// widening it to one proposal per field group is meant to be a plain
	// migration rather than a re-derivation.
	FieldGroup string `json:"field_group,omitempty"`
	// Nullable is whether the column permits NULL — that is, whether the
	// proto field was declared `optional`.
	Nullable bool `json:"nullable,omitempty"`
	// PrimaryKey marks the column that is the object's identity.
	PrimaryKey bool `json:"primary_key,omitempty"`
}

// EntityState is what the generator was told about one entity. Only the
// typed-versioned storage mode records it; the chain layout leaves it empty,
// so a state file written by either mode reads back the same way.
type EntityState struct {
	// Message is the proto message name.
	Message string `json:"message"`
	// Kind is "shared", "shared+private" or "local".
	Kind string `json:"kind"`
	// Table and History are the entity's two tables. History is empty for an
	// unversioned entity, which has none. The (sdm.pii) tier has no table of
	// its own: it is a set of columns on these two, and FieldState.Tier is
	// where a column's tier is recorded.
	Table   string `json:"table"`
	History string `json:"history,omitempty"`
	// Unversioned records (sdm.versioned) = false. Written this way round so
	// that a state file from before the option existed stays byte-identical.
	Unversioned bool `json:"unversioned,omitempty"`
	// Fields are in proto declaration order.
	Fields []FieldState `json:"fields"`
}

// ProtoSchema is the schema produced by one proto file.
type ProtoSchema struct {
	// Name is the migration slug: the lowercase base name of the proto file
	// without extension, sanitised to [a-z0-9_] and made unique.
	Name string `json:"name"`
	// ProtoPath is the proto file path as compiled.
	ProtoPath string `json:"proto_path"`
	// DependsOn holds the Names of other ProtoSchemas this one references via
	// sdm.references.
	DependsOn []string `json:"depends_on,omitempty"`
	// Objects are in create order, exactly the order of the schema file.
	Objects []SchemaObject `json:"objects"`
	// Entities records the per-entity decisions of the typed-versioned
	// storage mode. Empty under the chain layout.
	Entities []EntityState `json:"entities,omitempty"`
}

// BuildProtoSchema builds the schema of a single proto file. DependsOn is left
// empty and Name is not made unique across files; BuildProtoSchemas does both.
func BuildProtoSchema(file *protogen.File, opts Options) ProtoSchema {
	return ProtoSchema{
		Name:      protoSlug(file.Desc.Path()),
		ProtoPath: file.Desc.Path(),
		Objects:   buildFileObjects(file, opts),
		Entities:  buildFileEntities(file, opts),
	}
}

// protoSlug turns a proto path into a migration slug.
func protoSlug(protoPath string) string {
	base := path.Base(protoPath)
	base = strings.TrimSuffix(base, path.Ext(base))
	var b strings.Builder
	for _, r := range strings.ToLower(base) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "schema"
	}
	return b.String()
}

// FilesInRequestOrder returns the files to generate in the order the request
// lists them: user-protos order for `sdm generate`, command-line order for
// protoc. gen.Files is not usable for this: it puts imports first.
func FilesInRequestOrder(gen *protogen.Plugin) []*protogen.File {
	out := make([]*protogen.File, 0, len(gen.Request.FileToGenerate))
	for _, p := range gen.Request.FileToGenerate {
		if f, ok := gen.FilesByPath[p]; ok {
			out = append(out, f)
		}
	}
	return out
}

// BuildProtoSchemas builds the schema of every file that is generated and has
// at least one sdm record. The result is in migration order: topological over
// DependsOn (referenced protos first), ties broken by the order of files. It
// fails on a reference cycle between protos or a reference to a message that
// has no table.
func BuildProtoSchemas(files []*protogen.File, opts Options) ([]ProtoSchema, error) {
	var (
		selected []*protogen.File
		schemas  []ProtoSchema
		used     = map[string]bool{}
	)
	for _, f := range files {
		if !f.Generate {
			continue
		}
		has := false
		for _, m := range f.Messages {
			if isSdmRecord(m) {
				has = true
				break
			}
		}
		if !has {
			continue
		}
		s := BuildProtoSchema(f, opts)
		// Disambiguate colliding slugs deterministically, in input order.
		if used[s.Name] {
			base := s.Name
			for n := 2; ; n++ {
				cand := fmt.Sprintf("%s_%d", base, n)
				if !used[cand] {
					s.Name = cand
					break
				}
			}
		}
		used[s.Name] = true
		selected = append(selected, f)
		schemas = append(schemas, s)
	}

	// Message name -> index of the schema whose proto defines its PII table.
	owner := map[string]int{}
	for i, f := range selected {
		for _, m := range f.Messages {
			if isSdmRecord(m) && !isChainOnly(m) {
				if _, dup := owner[string(m.Desc.Name())]; !dup {
					owner[string(m.Desc.Name())] = i
				}
			}
		}
	}

	deps := make([]map[int]bool, len(schemas))
	for i, f := range selected {
		deps[i] = map[int]bool{}
		for _, m := range f.Messages {
			// Chain-only messages emit no foreign keys.
			if !isSdmRecord(m) || isChainOnly(m) {
				continue
			}
			for _, field := range m.Fields {
				ref := getFieldOptions(field).References
				if ref == "" {
					continue
				}
				parts := strings.SplitN(ref, ".", 2)
				if len(parts) != 2 {
					return nil, fmt.Errorf("%s: %s.%s: malformed reference %q (want \"Message.field\")",
						f.Desc.Path(), m.Desc.Name(), field.Desc.Name(), ref)
				}
				j, ok := owner[parts[0]]
				if !ok {
					return nil, fmt.Errorf("%s: %s.%s references %q, but no generated message %q with a table was found",
						f.Desc.Path(), m.Desc.Name(), field.Desc.Name(), ref, parts[0])
				}
				if j != i {
					deps[i][j] = true
				}
			}
		}
	}
	for i := range schemas {
		for j := range schemas {
			if deps[i][j] {
				schemas[i].DependsOn = append(schemas[i].DependsOn, schemas[j].Name)
			}
		}
	}

	// Kahn's algorithm, always picking the lowest input index that is ready.
	done := make([]bool, len(schemas))
	order := make([]ProtoSchema, 0, len(schemas))
	for len(order) < len(schemas) {
		picked := -1
		for i := range schemas {
			if done[i] {
				continue
			}
			ready := true
			for j := range deps[i] {
				if !done[j] {
					ready = false
					break
				}
			}
			if ready {
				picked = i
				break
			}
		}
		if picked < 0 {
			var stuck []string
			for i := range schemas {
				if !done[i] {
					stuck = append(stuck, schemas[i].ProtoPath)
				}
			}
			return nil, fmt.Errorf("reference cycle between protos: %s", strings.Join(stuck, ", "))
		}
		done[picked] = true
		order = append(order, schemas[picked])
	}
	return order, nil
}
