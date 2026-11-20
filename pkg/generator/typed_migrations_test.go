package generator

import (
	"strings"
	"testing"
)

// TestTypedNoProtoChangeNoMigration pins the rule that makes declarative mode
// usable: a run that changes no proto writes nothing.
func TestTypedNoProtoChangeNoMigration(t *testing.T) {
	schemas := typedSchemas(t, typedSources())
	first, err := PlanDeclarativeMigrations(nil, schemas)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Files) != 3 {
		t.Fatalf("baseline wrote %d migrations, want one per proto", len(first.Files))
	}

	again, err := PlanDeclarativeMigrations(&first.State, typedSchemas(t, typedSources()))
	if err != nil {
		t.Fatal(err)
	}
	if len(again.Files) != 0 {
		t.Errorf("an unchanged proto set planned %d migrations:\n%s",
			len(again.Files), again.Files[0].Content)
	}
	if again.State.LastNumber != first.State.LastNumber {
		t.Errorf("last migration number moved from %d to %d with nothing to migrate",
			first.State.LastNumber, again.State.LastNumber)
	}
}

// TestTypedAddFieldTouchesEveryTable is the migration property the layout
// needs: a field is a column on the current table and on the history table,
// so adding one has to reach both in the same migration. A migration that
// added it to only one would leave the snapshot unable to hold the value the
// current row is supposed to get.
func TestTypedAddFieldTouchesEveryTable(t *testing.T) {
	cases := []struct {
		name string
		// field is inserted into the entity named by message.
		file, field string
		// tables the new column must reach.
		tables []string
	}{
		{
			name:   "shared field of an entity with both tiers",
			file:   "billing/billing.proto",
			field:  `  string buyer_ref = 20;`,
			tables: []string{"invoices", "invoices_history"},
		},
		{
			name:   "pii field of an entity with both tiers",
			file:   "billing/billing.proto",
			field:  `  string buyer_phone = 20 [(sdm.pii) = true];`,
			tables: []string{"invoices_private", "invoices_history"},
		},
		{
			name:   "field of a shared-only entity",
			file:   "org/org.proto",
			field:  `  string registry_no = 20;`,
			tables: []string{"organisations", "organisations_history"},
		},
		{
			name:   "field of a local entity",
			file:   "reminder/reminder.proto",
			field:  `  optional string channel = 20;`,
			tables: []string{"reminders", "reminders_history"},
		},
	}

	before, err := PlanDeclarativeMigrations(nil, typedSchemas(t, typedSources()))
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			after, err := PlanDeclarativeMigrations(&before.State,
				typedSchemas(t, withField(t, tc.file, tc.field)))
			if err != nil {
				t.Fatal(err)
			}
			if len(after.Files) != 1 {
				t.Fatalf("adding one field planned %d migrations, want 1", len(after.Files))
			}
			up, _, _ := strings.Cut(after.Files[0].Content, "-- +goose Down")
			col := columnName(tc.field)
			for _, table := range tc.tables {
				want := "ALTER TABLE " + table + " ADD COLUMN " + col
				if !strings.Contains(up, want) {
					t.Errorf("the migration does not add %s to %s:\n%s", col, table, up)
				}
			}
			// And nowhere else: a shared field has no business on the private
			// tier, nor a pii field on the shared one.
			for _, table := range []string{"invoices", "invoices_private", "organisations", "reminders"} {
				if contains(tc.tables, table) {
					continue
				}
				if strings.Contains(up, "ALTER TABLE "+table+" ADD COLUMN "+col) {
					t.Errorf("the migration also adds %s to %s:\n%s", col, table, up)
				}
			}
		})
	}
}

// TestTypedDropFieldWarns checks that losing a column is reported as the
// destructive change it is, on both tables.
func TestTypedDropFieldWarns(t *testing.T) {
	withExtra := withField(t, "org/org.proto", `  string registry_no = 20;`)
	with, err := PlanDeclarativeMigrations(nil, typedSchemas(t, withExtra))
	if err != nil {
		t.Fatal(err)
	}
	without, err := PlanDeclarativeMigrations(&with.State, typedSchemas(t, typedSources()))
	if err != nil {
		t.Fatal(err)
	}
	if len(without.Files) != 1 {
		t.Fatalf("removing one field planned %d migrations, want 1", len(without.Files))
	}
	joined := strings.Join(without.Warnings, "\n")
	for _, table := range []string{"organisations", "organisations_history"} {
		if !strings.Contains(joined, table+".registry_no") {
			t.Errorf("no warning about dropping %s.registry_no:\n%s", table, joined)
		}
	}
}

// TestTypedFieldGroupRecordedWithoutMigration pins what (sdm.field_group) does
// today: it lands in the migration state and produces no schema change, so a
// later move to one open proposal per field group is a migration of its own
// rather than a re-derivation of everything.
func TestTypedFieldGroupRecordedWithoutMigration(t *testing.T) {
	sources := typedSources()
	before, err := PlanDeclarativeMigrations(nil, typedSchemas(t, sources))
	if err != nil {
		t.Fatal(err)
	}

	grouped := typedSources()
	grouped["org/org.proto"] = strings.Replace(grouped["org/org.proto"],
		`string name    = 2 [(sdm.unique) = true];`,
		`string name    = 2 [(sdm.unique) = true, (sdm.field_group) = "identity"];`, 1)
	if grouped["org/org.proto"] == sources["org/org.proto"] {
		t.Fatal("the fixture edit did not apply")
	}

	after, err := PlanDeclarativeMigrations(&before.State, typedSchemas(t, grouped))
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Files) != 0 {
		t.Errorf("a field group planned %d migrations, want none:\n%s",
			len(after.Files), after.Files[0].Content)
	}
	if got := fieldGroupOf(after.State, "Organisation", "name"); got != "identity" {
		t.Errorf("the state records field_group %q for Organisation.name, want %q", got, "identity")
	}
}

// TestTypedSQLTypeChangeMigrates checks that a type override is a schema
// change like any other, on both tables.
func TestTypedSQLTypeChangeMigrates(t *testing.T) {
	before, err := PlanDeclarativeMigrations(nil, typedSchemas(t, typedSources()))
	if err != nil {
		t.Fatal(err)
	}
	wider := typedSources()
	wider["org/org.proto"] = strings.Replace(wider["org/org.proto"], `"char(2)"`, `"char(3)"`, 1)

	after, err := PlanDeclarativeMigrations(&before.State, typedSchemas(t, wider))
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Files) != 1 {
		t.Fatalf("a type override change planned %d migrations, want 1", len(after.Files))
	}
	up, _, _ := strings.Cut(after.Files[0].Content, "-- +goose Down")
	for _, table := range []string{"organisations", "organisations_history"} {
		if !strings.Contains(up, "ALTER TABLE "+table+" ALTER COLUMN country TYPE char(3)") {
			t.Errorf("the migration does not widen %s.country:\n%s", table, up)
		}
	}
	if got := sqlTypeOf(after.State, "Organisation", "country"); got != "char(3)" {
		t.Errorf("the state records sql_type %q for Organisation.country, want %q", got, "char(3)")
	}
}

// ── helpers ─────────────────────────────────────────────────────────────────

// withField returns the fixture set with one extra field spliced into the last
// message of one file, just before its closing brace.
func withField(t *testing.T, file, field string) map[string]string {
	t.Helper()
	out := typedSources()
	src, ok := out[file]
	if !ok {
		t.Fatalf("no fixture %s", file)
	}
	i := strings.LastIndex(src, "}")
	if i < 0 {
		t.Fatalf("%s: no closing brace", file)
	}
	out[file] = src[:i] + field + "\n" + src[i:]
	return out
}

// columnName pulls the column name out of a proto field declaration.
func columnName(field string) string {
	parts := strings.Fields(strings.TrimSpace(field))
	for i, p := range parts {
		if p == "=" && i > 0 {
			return parts[i-1]
		}
	}
	return ""
}

func contains(haystack []string, needle string) bool {
	for _, h := range haystack {
		if h == needle {
			return true
		}
	}
	return false
}

// fieldStateOf finds one field's recorded state.
func fieldStateOf(state MigrationsState, message, field string) *FieldState {
	for _, p := range state.Protos {
		for _, e := range p.Entities {
			if e.Message != message {
				continue
			}
			for i := range e.Fields {
				if e.Fields[i].Name == field {
					return &e.Fields[i]
				}
			}
		}
	}
	return nil
}

func fieldGroupOf(state MigrationsState, message, field string) string {
	if f := fieldStateOf(state, message, field); f != nil {
		return f.FieldGroup
	}
	return ""
}

func sqlTypeOf(state MigrationsState, message, field string) string {
	if f := fieldStateOf(state, message, field); f != nil {
		return f.SQLType
	}
	return ""
}
