package generator

import (
	"strings"
	"testing"
)

func sqlcOpts(audit, drafts bool) Options {
	return Options{
		CreateAuditTables: audit,
		ChainDrafts:       drafts,
		Engine:            EngineSqlc,
		SqlcImport:        "example.com/app/sdmdb",
	}
}

func buildSchemas(t *testing.T, sources map[string]string, order []string, opts Options) []ProtoSchema {
	t.Helper()
	gen := newTestPlugin(t, sources, order)
	schemas, err := BuildProtoSchemas(FilesInRequestOrder(gen), opts)
	if err != nil {
		t.Fatalf("BuildProtoSchemas: %v", err)
	}
	return schemas
}

// upSection returns the text between "-- +goose Up" and "-- +goose Down".
func upSection(t *testing.T, content string) string {
	t.Helper()
	i := strings.Index(content, "-- +goose Up\n")
	j := strings.Index(content, "-- +goose Down\n")
	if i < 0 || j < i {
		t.Fatalf("missing goose sections in:\n%s", content)
	}
	return content[i+len("-- +goose Up\n") : j]
}

func downSection(t *testing.T, content string) string {
	t.Helper()
	j := strings.Index(content, "-- +goose Down\n")
	if j < 0 {
		t.Fatalf("missing Down section in:\n%s", content)
	}
	return content[j+len("-- +goose Down\n"):]
}

func TestPerProtoMigrations(t *testing.T) {
	// invoice.proto is listed first but references User, so user goes first.
	order := []string{"invoice/invoice.proto", "user/user.proto"}
	opts := sqlcOpts(true, false)
	schemas := buildSchemas(t, fixtureSources(), order, opts)
	files := RenderPerProtoMigrations(schemas)

	if len(files) != 2 {
		t.Fatalf("got %d migrations, want 2", len(files))
	}
	if files[0].Name != "00001_user.sql" || files[1].Name != "00002_invoice.sql" {
		t.Fatalf("names = %q, %q", files[0].Name, files[1].Name)
	}
	if got := schemas[1].DependsOn; len(got) != 1 || got[0] != "user" {
		t.Errorf("invoice DependsOn = %v, want [user]", got)
	}
	for _, f := range files {
		if !MigrationFilePattern.MatchString(f.Name) {
			t.Errorf("%s does not match MigrationFilePattern", f.Name)
		}
		if !strings.HasPrefix(f.Content, MigrationHeader+"\n") {
			t.Errorf("%s does not start with the header", f.Name)
		}
	}

	// Up carries the same statements as the schema file.
	gen := newTestPlugin(t, fixtureSources(), order)
	emitted := generateAll(t, gen, opts)
	for i, name := range []string{"user/user_sdm_schema.sql", "invoice/invoice_sdm_schema.sql"} {
		schema := emitted[name]
		up := upSection(t, files[i].Content)
		for _, o := range schemas[i].Objects {
			if !strings.Contains(schema, o.Create) {
				t.Errorf("%s: object %s not in schema file", name, o.Name)
			}
			if !strings.Contains(up, o.Create) {
				t.Errorf("%s: object %s not in Up", files[i].Name, o.Name)
			}
		}
		// The schema file is exactly the model rendered.
		if schema != renderSchemaFile(schemas[i].Objects) {
			t.Errorf("%s differs from rendered model", name)
		}
	}
}

func TestPerProtoMigrationOrderTieBreak(t *testing.T) {
	// No references between user and ledger: input order wins.
	order := []string{"ledger/ledger.proto", "user/user.proto", "invoice/invoice.proto"}
	schemas := buildSchemas(t, fixtureSources(), order, sqlcOpts(true, false))
	var names []string
	for _, s := range schemas {
		names = append(names, s.Name)
	}
	if got, want := strings.Join(names, ","), "ledger,user,invoice"; got != want {
		t.Errorf("order = %s, want %s", got, want)
	}
}

func TestPerProtoMigrationOrderIgnoresImports(t *testing.T) {
	// ledger imports user but has no sdm.references to it, so this is a tie:
	// user-protos order wins even though protogen lists user first.
	src := fixtureSources()
	src["ledger/ledger.proto"] = strings.Replace(src["ledger/ledger.proto"],
		`import "sdmprotos/annotations.proto";`,
		"import \"sdmprotos/annotations.proto\";\nimport \"user/user.proto\";", 1)
	schemas := buildSchemas(t, src, []string{"ledger/ledger.proto", "user/user.proto"}, sqlcOpts(true, false))
	if len(schemas) != 2 || schemas[0].Name != "ledger" || schemas[1].Name != "user" {
		var names []string
		for _, s := range schemas {
			names = append(names, s.Name)
		}
		t.Errorf("order = %v, want [ledger user]", names)
	}
}

func TestPerProtoMigrationUpDownSymmetry(t *testing.T) {
	for _, audit := range []bool{true, false} {
		for _, drafts := range []bool{true, false} {
			schemas := buildSchemas(t, fixtureSources(), nil, sqlcOpts(audit, drafts))
			files := RenderPerProtoMigrations(schemas)
			for i, s := range schemas {
				content := files[i].Content
				down := downSection(t, content)
				up := upSection(t, content)
				rank := func(k SchemaObjectKind) int {
					switch k {
					case KindView:
						return 0
					case KindTrigger, KindFunction:
						return 1
					case KindIndex:
						return 2
					}
					return 3
				}
				lastRank := 0
				for _, o := range s.Objects {
					if c := strings.Count(down, o.Drop); c != 1 {
						t.Errorf("%s audit=%t drafts=%t: %q appears %d times in Down", s.Name, audit, drafts, o.Drop, c)
					}
					if o.Kind == KindTrigger && !strings.Contains(o.Create, "CREATE TRIGGER "+o.Name) {
						t.Errorf("trigger %s create statement is wrong", o.Name)
					}
				}
				for _, stmt := range DownStatements(s.Objects) {
					var kind SchemaObjectKind
					for _, o := range s.Objects {
						if o.Drop == stmt {
							kind = o.Kind
						}
					}
					r := rank(kind)
					if r < lastRank {
						t.Errorf("%s: %q out of order in Down", s.Name, stmt)
					}
					lastRank = r
				}

				// Triggers drop before the function they run; tables in reverse.
				idx := func(sub string) int { return strings.Index(down, sub) }
				if a, b := idx("DROP TRIGGER IF EXISTS chain_"+s.Name+"s_set_version_trigger"), idx("DROP FUNCTION IF EXISTS chain_"+s.Name+"s_set_version()"); s.Name != "ledger" && a >= 0 && a > b {
					t.Errorf("%s: trigger dropped after function", s.Name)
				}
				if audit && s.Name == "user" {
					if idx("DROP TABLE IF EXISTS audit_pii_users;") > idx("DROP TABLE IF EXISTS pii_users;") {
						t.Errorf("audit table must drop before pii table")
					}
				}

				// Every $$ body is wrapped, in both sections.
				for _, sec := range []string{up, down} {
					if strings.Count(sec, "$$") != 2*strings.Count(sec, "-- +goose StatementBegin\n") ||
						strings.Count(sec, "-- +goose StatementBegin\n") != strings.Count(sec, "-- +goose StatementEnd\n") {
						t.Errorf("%s: unbalanced StatementBegin/End", s.Name)
					}
				}
				for _, o := range s.Objects {
					if strings.Contains(o.Create, "$$") &&
						!strings.Contains(up, "-- +goose StatementBegin\n"+o.Create+"\n-- +goose StatementEnd\n") {
						t.Errorf("%s: function %s not wrapped", s.Name, o.Name)
					}
				}
			}
		}
	}
}

func TestPerProtoMigrationsAuditAndChainDrafts(t *testing.T) {
	render := func(audit, drafts bool) (user MigrationFile) {
		files := RenderPerProtoMigrations(buildSchemas(t, fixtureSources(), []string{"user/user.proto"}, sqlcOpts(audit, drafts)))
		return files[0]
	}

	off := render(false, false)
	for _, s := range []string{"audit_pii_users", "audit_pii_users_log", "status_guard", "one_draft", "users_with_drafts"} {
		if strings.Contains(off.Content, s) {
			t.Errorf("audit=off drafts=off: %q should not appear", s)
		}
	}

	on := render(true, true)
	up, down := upSection(t, on.Content), downSection(t, on.Content)
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS audit_pii_users",
		"CREATE OR REPLACE FUNCTION audit_pii_users_log()",
		"CREATE OR REPLACE FUNCTION chain_users_status_guard()",
		"CREATE TRIGGER chain_users_status_guard_trigger",
		"CREATE UNIQUE INDEX IF NOT EXISTS chain_users_one_draft",
		"CREATE OR REPLACE VIEW users_with_drafts AS",
	} {
		if !strings.Contains(up, want) {
			t.Errorf("Up missing %q", want)
		}
	}
	for _, want := range []string{
		"DROP TABLE IF EXISTS audit_pii_users;",
		"DROP FUNCTION IF EXISTS audit_pii_users_log();",
		"DROP TRIGGER IF EXISTS chain_users_status_guard_trigger ON chain_users;",
		"DROP FUNCTION IF EXISTS chain_users_status_guard();",
		"DROP INDEX IF EXISTS chain_users_one_draft;",
		"DROP VIEW IF EXISTS users_with_drafts;",
		"DROP VIEW IF EXISTS users;",
	} {
		if !strings.Contains(down, want) {
			t.Errorf("Down missing %q", want)
		}
	}
	if strings.Contains(down, "audit") == false {
		t.Error("audit objects missing from Down")
	}

	// Audit off, drafts on: no audit anywhere, drafts objects remain.
	mixed := render(false, true)
	if strings.Contains(mixed.Content, "audit_pii") {
		t.Error("audit=off still mentions audit_pii")
	}
	if !strings.Contains(mixed.Content, "chain_users_one_draft") {
		t.Error("drafts=on missing one_draft index")
	}
}

func TestBuildProtoSchemasCycle(t *testing.T) {
	const a = `syntax = "proto3";
package a;
import "sdmprotos/annotations.proto";
option go_package = "example.com/app/a";
message A {
  int64 id = 1 [(sdm.primary_key) = true, (sdm.auto_increment) = true];
  int64 b_id = 2 [(sdm.references) = "B.id"];
}
`
	const b = `syntax = "proto3";
package b;
import "sdmprotos/annotations.proto";
option go_package = "example.com/app/b";
message B {
  int64 id = 1 [(sdm.primary_key) = true, (sdm.auto_increment) = true];
  int64 a_id = 2 [(sdm.references) = "A.id"];
}
`
	gen := newTestPlugin(t, map[string]string{"a/a.proto": a, "b/b.proto": b}, nil)
	_, err := BuildProtoSchemas(gen.Files, sqlcOpts(true, false))
	if err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("err = %v, want a cycle error", err)
	}
}

func TestBuildProtoSchemasUnresolvableReference(t *testing.T) {
	src := map[string]string{"invoice/invoice.proto": invoiceProto}
	gen := newTestPlugin(t, src, nil)
	if _, err := BuildProtoSchemas(gen.Files, sqlcOpts(true, false)); err == nil {
		t.Fatal("expected an error for a reference to a missing message")
	}
}

func TestRenderGooseMigration(t *testing.T) {
	got := RenderGooseMigration(
		[]string{"CREATE TABLE a (x INT);", "CREATE FUNCTION f() AS $$ BEGIN; END; $$;"},
		[]string{"DROP TABLE a;"},
		[]string{"WARNING: drops data"},
	)
	want := MigrationHeader + "\n" +
		"-- WARNING: drops data\n" +
		"\n-- +goose Up\n" +
		"CREATE TABLE a (x INT);\n\n" +
		"-- +goose StatementBegin\nCREATE FUNCTION f() AS $$ BEGIN; END; $$;\n-- +goose StatementEnd\n\n" +
		"-- +goose Down\n" +
		"DROP TABLE a;\n\n"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestProtoSlugCollision(t *testing.T) {
	mk := func(pkg string) string {
		return `syntax = "proto3";
package ` + pkg + `;
import "sdmprotos/annotations.proto";
option go_package = "example.com/app/` + pkg + `";
message ` + strings.ToUpper(pkg) + ` {
  int64 id = 1 [(sdm.primary_key) = true];
}
`
	}
	src := map[string]string{"x/user.proto": mk("x"), "y/user.proto": mk("y")}
	schemas := buildSchemas(t, src, []string{"x/user.proto", "y/user.proto"}, sqlcOpts(true, false))
	if schemas[0].Name != "user" || schemas[1].Name != "user_2" {
		t.Errorf("names = %q, %q", schemas[0].Name, schemas[1].Name)
	}
}
