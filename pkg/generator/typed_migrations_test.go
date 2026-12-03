package generator

import (
	"os"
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
//
// Both tiers take the same two tables. (sdm.pii) says who holds a column's
// values, not where the column lives.
func TestTypedAddFieldTouchesEveryTable(t *testing.T) {
	cases := []struct {
		name string
		// field is inserted into message, which lives in file.
		file, message, field string
		// tables the new column must reach.
		tables []string
	}{
		{
			name:    "shared field of an entity with both tiers",
			file:    "billing/billing.proto",
			message: "Invoice",
			field:   `  string buyer_ref = 20;`,
			tables:  []string{"invoices", "invoices_history"},
		},
		{
			name:    "pii field of an entity with both tiers",
			file:    "billing/billing.proto",
			message: "Invoice",
			field:   `  string buyer_phone = 20 [(sdm.pii) = true];`,
			tables:  []string{"invoices", "invoices_history"},
		},
		{
			name:    "field of a shared-only entity",
			file:    "org/org.proto",
			message: "Organisation",
			field:   `  string registry_no = 20;`,
			tables:  []string{"organisations", "organisations_history"},
		},
		{
			name:    "field of a local entity",
			file:    "reminder/reminder.proto",
			message: "Reminder",
			field:   `  optional string channel = 20;`,
			tables:  []string{"reminders", "reminders_history"},
		},
	}

	before, err := PlanDeclarativeMigrations(nil, typedSchemas(t, typedSources()))
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			after, err := PlanDeclarativeMigrations(&before.State,
				typedSchemas(t, withField(t, tc.file, tc.message, tc.field)))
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
			// And nowhere else: one entity's field has no business on
			// another's tables.
			for _, table := range []string{"invoices", "organisations", "reminders"} {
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
	withExtra := withField(t, "org/org.proto", "Organisation", `  string registry_no = 20;`)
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
func withField(t *testing.T, file, message, field string) map[string]string {
	t.Helper()
	out := typedSources()
	src, ok := out[file]
	if !ok {
		t.Fatalf("no fixture %s", file)
	}
	// The message's own closing brace: the first one at column zero after its
	// declaration. The fixtures indent everything inside a message, so this
	// does not need a proto parser — but it does need to be the named
	// message's brace rather than the file's last one, because a file holds
	// several entities.
	start := strings.Index(src, "message "+message+" {")
	if start < 0 {
		t.Fatalf("%s: no message %s", file, message)
	}
	end := strings.Index(src[start:], "\n}\n")
	if end < 0 {
		t.Fatalf("%s: message %s has no closing brace", file, message)
	}
	at := start + end + 1
	out[file] = src[:at] + field + "\n" + src[at:]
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

// TestTypedVersioningSwitchMigrates covers (sdm.versioned) changing in each
// direction: the history table, the triggers and the version column come and
// go together, and the direction that loses versions is refused unless the
// caller said to allow it.
func TestTypedVersioningSwitchMigrates(t *testing.T) {
	versioned := typedSources()
	unversioned := withOption(t, "reminder/reminder.proto", "Reminder",
		`  option (sdm.versioned) = false;`)

	t.Run("versioned to unversioned", func(t *testing.T) {
		before := baselineState(t, typedSchemas(t, versioned))
		plan, err := PlanDeclarativeMigrations(before, typedSchemas(t, unversioned))
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.Files) != 1 {
			t.Fatalf("planned %d migrations, want 1", len(plan.Files))
		}
		up, _, _ := strings.Cut(plan.Files[0].Content, "-- +goose Down")
		for _, want := range []string{
			"DROP TABLE IF EXISTS reminders_history",
			"DROP TRIGGER IF EXISTS reminders_check_version_trigger ON reminders",
			"DROP TRIGGER IF EXISTS reminders_history_guard_trigger ON reminders_history",
			"DROP FUNCTION IF EXISTS reminders_check_version()",
			"DROP FUNCTION IF EXISTS reminders_history_guard()",
			"ALTER TABLE reminders DROP COLUMN version",
		} {
			if !strings.Contains(up, want) {
				t.Errorf("the migration does not %q:\n%s", want, up)
			}
		}
		if got := plan.HistoryDrops; len(got) != 1 || got[0] != "reminders_history" {
			t.Errorf("HistoryDrops = %v, want [reminders_history]", got)
		}
	})

	t.Run("unversioned to versioned", func(t *testing.T) {
		before := baselineState(t, typedSchemas(t, unversioned))
		plan, err := PlanDeclarativeMigrations(before, typedSchemas(t, versioned))
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.Files) != 1 {
			t.Fatalf("planned %d migrations, want 1", len(plan.Files))
		}
		up, _, _ := strings.Cut(plan.Files[0].Content, "-- +goose Down")
		for _, want := range []string{
			"CREATE TABLE IF NOT EXISTS reminders_history",
			"CREATE TRIGGER reminders_check_version_trigger",
			"CREATE TRIGGER reminders_history_guard_trigger",
			"ALTER TABLE reminders ADD COLUMN version INTEGER NOT NULL",
		} {
			if !strings.Contains(up, want) {
				t.Errorf("the migration does not %q:\n%s", want, up)
			}
		}
		// Nothing is lost going this way, so nothing has to be allowed.
		if len(plan.HistoryDrops) != 0 {
			t.Errorf("HistoryDrops = %v, want none", plan.HistoryDrops)
		}
	})

	t.Run("dropping history needs the flag", func(t *testing.T) {
		dir := t.TempDir()
		if _, _, err := WriteDeclarativeMigrations(dir, typedSchemas(t, versioned), DeclarativeOptions{}); err != nil {
			t.Fatal(err)
		}
		before, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}

		written, _, err := WriteDeclarativeMigrations(dir, typedSchemas(t, unversioned), DeclarativeOptions{})
		if err == nil {
			t.Fatal("dropping a history table without --allow-drop-history was allowed")
		}
		if !strings.Contains(err.Error(), "reminders_history") ||
			!strings.Contains(err.Error(), "--allow-drop-history") {
			t.Errorf("the refusal does not say what to do about it: %v", err)
		}
		if len(written) != 0 {
			t.Errorf("the refused run wrote %v", written)
		}
		after, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(after) != len(before) {
			t.Errorf("the refused run left %d files, want the %d it started with", len(after), len(before))
		}

		written, _, err = WriteDeclarativeMigrations(dir, typedSchemas(t, unversioned),
			DeclarativeOptions{AllowDropHistory: true})
		if err != nil {
			t.Fatalf("with --allow-drop-history: %v", err)
		}
		if len(written) != 1 {
			t.Errorf("with --allow-drop-history wrote %v, want one migration", written)
		}
	})
}

// withOption returns the fixture sources with one message option added to the
// named message.
func withOption(t *testing.T, file, message, option string) map[string]string {
	t.Helper()
	out := typedSources()
	src, ok := out[file]
	if !ok {
		t.Fatalf("no fixture %s", file)
	}
	at := strings.Index(src, "message "+message+" {")
	if at < 0 {
		t.Fatalf("%s: no message %s", file, message)
	}
	at += len("message " + message + " {")
	out[file] = src[:at] + "\n" + option + src[at:]
	return out
}
