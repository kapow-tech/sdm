package generator

import (
	"strings"
	"testing"
)

// TestValidateTypedStorage covers the proto shapes the typed layout cannot
// express. Each one has to be reported against the proto, because the
// alternative is SQL that does not compile or, worse, that does.
func TestValidateTypedStorage(t *testing.T) {
	const head = `syntax = "proto3";
package t;
import "sdmprotos/annotations.proto";
option go_package = "example.com/app/t";
`
	cases := []struct {
		name    string
		body    string
		wantErr string
	}{
		{
			name: "valid",
			body: `message A {
  string a_id = 1 [(sdm.primary_key) = true];
  string x = 2;
}`,
		},
		{
			name: "no primary key",
			body: `message A {
  string a_id = 1 [(sdm.chain_identifier_key) = true];
  string x = 2;
}`,
			wantErr: "no (sdm.primary_key) field",
		},
		{
			name: "composite primary key",
			body: `message A {
  string org_id = 1 [(sdm.primary_key) = true];
  string a_id   = 2 [(sdm.primary_key) = true];
}`,
			wantErr: "single-column primary key",
		},
		{
			name: "auto increment primary key",
			body: `message A {
  int64 a_id = 1 [(sdm.primary_key) = true, (sdm.auto_increment) = true];
}`,
			wantErr: "(sdm.auto_increment)",
		},
		{
			name: "chain identifier key",
			body: `message A {
  string a_id = 1 [(sdm.primary_key) = true];
  string k    = 2 [(sdm.chain_identifier_key) = true];
}`,
			wantErr: "(sdm.chain_identifier_key) belongs to storage chain",
		},
		{
			name: "reserved column name",
			body: `message A {
  string a_id = 1 [(sdm.primary_key) = true];
  int64  version = 2;
}`,
			wantErr: `"version" is one of the columns storage typed-versioned writes itself`,
		},
		{
			name: "reference to an unknown entity",
			body: `message A {
  string a_id = 1 [(sdm.primary_key) = true];
  string b_id = 2 [(sdm.references) = "B.b_id"];
}`,
			wantErr: `names no generated entity "B"`,
		},
		{
			name: "reference to a column that is not the primary key",
			body: `message A {
  string a_id = 1 [(sdm.primary_key) = true];
  string name = 2 [(sdm.unique) = true];
}
message B {
  string b_id = 1 [(sdm.primary_key) = true];
  string a    = 2 [(sdm.references) = "A.name"];
}`,
			wantErr: `"a_id", its primary key`,
		},
		{
			name: "malformed reference",
			body: `message A {
  string a_id = 1 [(sdm.primary_key) = true];
  string b    = 2 [(sdm.references) = "nope"];
}`,
			wantErr: "malformed (sdm.references)",
		},
		{
			name: "every problem is reported, not just the first",
			body: `message A {
  int64 version = 1;
}
message B {
  string b_id = 1 [(sdm.chain_identifier_key) = true];
  int64  status = 2;
}`,
			// A has no key annotation at all, so it is not an entity and is
			// skipped — its reserved column name is nobody's problem. B is
			// one, and has three: no primary key, a chain identifier key, and
			// a field named after a column the layout writes itself.
			wantErr: "3 problem(s)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gen := newTestPlugin(t, map[string]string{"t/t.proto": head + tc.body}, []string{"t/t.proto"})
			err := ValidateTypedStorage(gen.Files)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("err = nil, want one containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("err = %v,\nwant one containing %q", err, tc.wantErr)
			}
		})
	}
}

// TestTypedEntityKinds pins which tables each entity kind gets, which is the
// one decision everything else in the layout follows from.
func TestTypedEntityKinds(t *testing.T) {
	gen := newTestPlugin(t, typedSources(), typedOrder())
	byMessage := map[string][]SchemaObject{}
	kinds := map[string]string{}
	for _, f := range FilesInRequestOrder(gen) {
		for _, msg := range typedFileMessages(f) {
			name := string(msg.Desc.Name())
			byMessage[name] = buildTypedMessageObjects(msg, typedOptions())
			kinds[name] = typedKindOf(msg).String()
		}
	}

	cases := []struct {
		message string
		kind    string
		tables  []string
	}{
		{"Organisation", "shared", []string{"organisations", "organisations_history"}},
		{"Invoice", "shared+private", []string{"invoices", "invoices_private", "invoices_history"}},
		{"Reminder", "local", []string{"reminders", "reminders_history"}},
	}
	for _, tc := range cases {
		t.Run(tc.message, func(t *testing.T) {
			if kinds[tc.message] != tc.kind {
				t.Errorf("kind = %q, want %q", kinds[tc.message], tc.kind)
			}
			var tables []string
			for _, o := range byMessage[tc.message] {
				if o.Kind == KindTable {
					tables = append(tables, o.Name)
				}
			}
			if strings.Join(tables, ",") != strings.Join(tc.tables, ",") {
				t.Errorf("tables = %v, want %v", tables, tc.tables)
			}

			// Every kind gets a history table and both triggers, so a
			// migration has the same shape whichever kind it is for.
			for _, want := range []SchemaObjectKind{KindTable, KindIndex, KindFunction, KindTrigger} {
				found := false
				for _, o := range byMessage[tc.message] {
					if o.Kind == want {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("no object of kind %s", want)
				}
			}
		})
	}
}

// TestTypedDeclaredEnumIsGoOnly pins the one thing an entity's approval-stage
// enum must not do: appear in the database. It is declared on the message and
// never used as a field type, so protoc-gen-go emits the Go enum and sdm emits
// nothing at all.
func TestTypedDeclaredEnumIsGoOnly(t *testing.T) {
	gen := newTestPlugin(t, typedSources(), typedOrder())
	files := generateAll(t, gen, typedOptions())

	for name, content := range files {
		if !strings.HasSuffix(name, ".sql") {
			continue
		}
		for _, word := range []string{"approval_stage", "ApprovalStage", "CHECKER", "APPROVER"} {
			if strings.Contains(content, word) {
				t.Errorf("%s mentions %q; a declared-only enum belongs in Go and nowhere else",
					name, word)
			}
		}
	}

	// The stored enum, by contrast, is a TEXT column holding the proto name.
	schema := files["billing/billing_sdm_schema.sql"]
	if !strings.Contains(schema, "kind TEXT NOT NULL") {
		t.Errorf("the stored enum is not a TEXT column:\n%s", schema)
	}
}

// TestTypedColumnTypes pins the proto-to-Postgres mapping, including the
// override and the nullability rule.
func TestTypedColumnTypes(t *testing.T) {
	gen := newTestPlugin(t, typedSources(), typedOrder())
	files := generateAll(t, gen, typedOptions())
	schema := files["billing/billing_sdm_schema.sql"]

	for _, want := range []string{
		"invoice_id TEXT NOT NULL",
		"amount numeric(78,0) NOT NULL",
		"currency char(3) NOT NULL CHECK (currency = upper(currency))",
		"line_count BIGINT NOT NULL CHECK (line_count >= 0)",
		// Declared `optional`, so nullable; everything else is NOT NULL.
		"note TEXT,",
		"settled_at TIMESTAMPTZ,",
		"total JSONB,",
		"disputed BOOLEAN NOT NULL",
		"doc_hash BYTEA NOT NULL",
		"issued_at TIMESTAMPTZ NOT NULL",
		"tags TEXT[] NOT NULL",
		"lines JSONB NOT NULL",
		"metadata JSONB NOT NULL",
	} {
		if !strings.Contains(schema, want) {
			t.Errorf("the schema does not contain %q", want)
		}
	}

	reminder := files["reminder/reminder_sdm_schema.sql"]
	for _, want := range []string{
		"priority INTEGER,",
		"payload JSONB,",
		"due_at TIMESTAMPTZ NOT NULL",
	} {
		if !strings.Contains(reminder, want) {
			t.Errorf("the reminder schema does not contain %q", want)
		}
	}
}

// TestTypedPrivateTierHasNoForeignKey pins the one deliberate omission: the
// private tier does not point at the shared table, because it is written
// before the chain confirms the shared row and has to survive a rebuild of it.
func TestTypedPrivateTierHasNoForeignKey(t *testing.T) {
	gen := newTestPlugin(t, typedSources(), typedOrder())
	files := generateAll(t, gen, typedOptions())
	schema := files["billing/billing_sdm_schema.sql"]

	private, _, found := strings.Cut(
		strings.SplitN(schema, "CREATE TABLE IF NOT EXISTS invoices_private", 2)[1], ");")
	if !found {
		t.Fatalf("could not find the invoices_private table in:\n%s", schema)
	}
	if strings.Contains(private, "FOREIGN KEY") {
		t.Errorf("invoices_private carries a foreign key:\n%s", private)
	}

	// The history table carries none either: it holds many versions of one
	// object, and a rejected proposal has to be storable whatever it says.
	history, _, _ := strings.Cut(
		strings.SplitN(schema, "CREATE TABLE IF NOT EXISTS invoices_history", 2)[1], ");")
	for _, unwanted := range []string{"FOREIGN KEY", "UNIQUE ("} {
		if strings.Contains(history, unwanted) {
			t.Errorf("invoices_history carries %s:\n%s", unwanted, history)
		}
	}

	// The shared table does carry the foreign key the annotation asked for.
	shared, _, _ := strings.Cut(
		strings.SplitN(schema, "CREATE TABLE IF NOT EXISTS invoices ", 2)[1], ");")
	if !strings.Contains(shared, "FOREIGN KEY (org_id) REFERENCES organisations(org_id)") {
		t.Errorf("invoices does not carry the org_id foreign key:\n%s", shared)
	}
}

// TestTypedStorageIgnoredByGorm pins that the knob is scoped to the sqlc
// engine: asking for the typed layout on the gorm engine must not quietly
// change what gorm emits.
func TestTypedStorageIgnoredByGorm(t *testing.T) {
	opts := Options{Engine: EngineGorm, Storage: StorageTypedVersioned, CreateAuditTables: true}
	if opts.typed() {
		t.Fatal("Options.typed() is true for the gorm engine")
	}
	gen := newTestPlugin(t, fixtureSources(), []string{"user/user.proto"})
	files := generateAll(t, gen, opts)
	schema := files["user/user_sdm_schema.sql"]
	if !strings.Contains(schema, "CREATE TABLE IF NOT EXISTS pii_users") {
		t.Errorf("the gorm engine stopped emitting the chain layout:\n%s", schema)
	}
	if strings.Contains(schema, "users_history") {
		t.Errorf("the gorm engine emitted a history table:\n%s", schema)
	}
}
