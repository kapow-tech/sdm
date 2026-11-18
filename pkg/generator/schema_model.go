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
}

// BuildProtoSchema builds the schema of a single proto file. DependsOn is left
// empty and Name is not made unique across files; BuildProtoSchemas does both.
func BuildProtoSchema(file *protogen.File, opts Options) ProtoSchema {
	return ProtoSchema{
		Name:      protoSlug(file.Desc.Path()),
		ProtoPath: file.Desc.Path(),
		Objects:   buildFileObjects(file, opts),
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
