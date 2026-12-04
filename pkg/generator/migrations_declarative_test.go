package generator

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// variantSources returns the fixture sources with invoice.proto rewritten by
// replacing old with new (which must occur in it).
func variantSources(t *testing.T, old, repl string) map[string]string {
	t.Helper()
	src := fixtureSources()
	if !strings.Contains(src["invoice/invoice.proto"], old) {
		t.Fatalf("fixture does not contain %q", old)
	}
	src["invoice/invoice.proto"] = strings.Replace(src["invoice/invoice.proto"], old, repl, 1)
	return src
}

func declSchemas(t *testing.T, src map[string]string, audit, drafts bool) []ProtoSchema {
	t.Helper()
	return buildSchemas(t, src, nil, sqlcOpts(audit, drafts))
}

// baselineState plans the baseline for schemas and returns its state.
func baselineState(t *testing.T, schemas []ProtoSchema) *MigrationsState {
	t.Helper()
	plan, err := PlanDeclarativeMigrations(nil, schemas)
	if err != nil {
		t.Fatal(err)
	}
	st := plan.State
	return &st
}

func planNext(t *testing.T, prev, next []ProtoSchema) DeclarativePlan {
	t.Helper()
	plan, err := PlanDeclarativeMigrations(baselineState(t, prev), next)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func onlyFile(t *testing.T, plan DeclarativePlan) MigrationFile {
	t.Helper()
	if len(plan.Files) != 1 {
		t.Fatalf("want exactly 1 file, got %d", len(plan.Files))
	}
	return plan.Files[0]
}

var (
	createObjRe = regexp.MustCompile(`(?m)^CREATE (?:OR REPLACE )?(?:UNIQUE )?(TABLE|VIEW|FUNCTION|INDEX|TRIGGER)(?: IF NOT EXISTS)? (\w+)`)
	dropObjRe   = regexp.MustCompile(`(?m)^DROP (TABLE|VIEW|FUNCTION|INDEX|TRIGGER) IF EXISTS (\w+)`)
	innerDropRe = regexp.MustCompile(`(?m)^DROP TRIGGER IF EXISTS \w+ ON \w+;\n(CREATE TRIGGER)`)
)

func objectCounts(re *regexp.Regexp, text string) []string {
	text = innerDropRe.ReplaceAllString(text, "$1")
	var out []string
	for _, m := range re.FindAllStringSubmatch(text, -1) {
		out = append(out, m[1]+" "+m[2])
	}
	sort.Strings(out)
	return out
}

// assertPairs checks that every object created in Up is dropped in Down and
// every object dropped in Up is created in Down.
func assertPairs(t *testing.T, f MigrationFile) {
	t.Helper()
	up, down := upSection(t, f.Content), downSection(t, f.Content)
	if c, d := objectCounts(createObjRe, up), objectCounts(dropObjRe, down); !reflect.DeepEqual(c, d) {
		t.Errorf("%s: Up creates %v but Down drops %v", f.Name, c, d)
	}
	if d, c := objectCounts(dropObjRe, up), objectCounts(createObjRe, down); !reflect.DeepEqual(d, c) {
		t.Errorf("%s: Up drops %v but Down creates %v", f.Name, d, c)
	}
	if strings.Count(up, "ADD COLUMN") != strings.Count(down, "DROP COLUMN") ||
		strings.Count(up, "DROP COLUMN") != strings.Count(down, "ADD COLUMN") {
		t.Errorf("%s: ADD/DROP COLUMN not mirrored", f.Name)
	}
}

func mustContain(t *testing.T, what, text string, subs ...string) {
	t.Helper()
	for _, s := range subs {
		if !strings.Contains(text, s) {
			t.Errorf("%s: missing %q in:\n%s", what, s, text)
		}
	}
}

func mustNotContain(t *testing.T, what, text string, subs ...string) {
	t.Helper()
	for _, s := range subs {
		if strings.Contains(text, s) {
			t.Errorf("%s: unexpected %q in:\n%s", what, s, text)
		}
	}
}

func TestDeclarativeBaseline(t *testing.T) {
	schemas := declSchemas(t, fixtureSources(), true, false)
	plan, err := PlanDeclarativeMigrations(nil, schemas)
	if err != nil {
		t.Fatal(err)
	}
	if want := RenderPerProtoMigrations(schemas); !reflect.DeepEqual(plan.Files, want) {
		t.Errorf("baseline differs from per-proto output")
	}
	if plan.State.LastNumber != len(schemas) || plan.State.LastNumber != len(plan.Files) {
		t.Errorf("LastNumber = %d, want %d", plan.State.LastNumber, len(schemas))
	}
	if plan.State.Version != MigrationsStateVersion || len(plan.Warnings) != 0 {
		t.Errorf("state version %d warnings %v", plan.State.Version, plan.Warnings)
	}
	for _, f := range plan.Files {
		assertPairs(t, f)
	}
}

func TestDeclarativeNoOp(t *testing.T) {
	schemas := declSchemas(t, fixtureSources(), true, true)
	prev := baselineState(t, schemas)
	plan, err := PlanDeclarativeMigrations(prev, declSchemas(t, fixtureSources(), true, true))
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Files) != 0 || len(plan.Warnings) != 0 {
		t.Errorf("want no files/warnings, got %d / %v", len(plan.Files), plan.Warnings)
	}
	if !reflect.DeepEqual(plan.State, *prev) {
		t.Errorf("state changed on no-op")
	}
}

func TestDeclarativeAddColumn(t *testing.T) {
	prev := declSchemas(t, fixtureSources(), true, false)
	src := variantSources(t, "  int64  amount     = 6;", "  int64  amount     = 6;\n  string note = 12 [(sdm.pii) = true];")
	plan := planNext(t, prev, declSchemas(t, src, true, false))
	f := onlyFile(t, plan)
	if f.Name != "00004_invoice_add_note.sql" {
		t.Errorf("name = %s", f.Name)
	}
	if plan.State.LastNumber != 4 || len(plan.Warnings) != 0 {
		t.Errorf("LastNumber %d warnings %v", plan.State.LastNumber, plan.Warnings)
	}
	up, down := upSection(t, f.Content), downSection(t, f.Content)
	mustContain(t, "up", up, "ALTER TABLE pii_invoices ADD COLUMN note TEXT;",
		"DROP VIEW IF EXISTS invoices;", "CREATE OR REPLACE VIEW invoices AS")
	mustContain(t, "down", down, "ALTER TABLE pii_invoices DROP COLUMN note;",
		"DROP VIEW IF EXISTS invoices;", "CREATE OR REPLACE VIEW invoices AS")
	mustNotContain(t, "up", up, "DROP COLUMN", "CREATE TABLE")
	if strings.Index(up, "DROP VIEW") > strings.Index(up, "ADD COLUMN") ||
		strings.Index(up, "ADD COLUMN") > strings.Index(up, "CREATE OR REPLACE VIEW") {
		t.Errorf("Up order wrong:\n%s", up)
	}
	assertPairs(t, f)
	if !MigrationFilePattern.MatchString(f.Name) {
		t.Errorf("bad file name %s", f.Name)
	}
}

func TestDeclarativeDropColumn(t *testing.T) {
	prev := declSchemas(t, fixtureSources(), true, false)
	src := variantSources(t, "  string buyer_gst  = 3 [(sdm.pii) = true, (sdm.hashed) = true];\n", "")
	plan := planNext(t, prev, declSchemas(t, src, true, false))
	f := onlyFile(t, plan)
	if len(plan.Warnings) == 0 || !strings.Contains(strings.Join(plan.Warnings, "\n"), "pii_invoices.buyer_gst") {
		t.Errorf("warnings = %v", plan.Warnings)
	}
	mustContain(t, "file", f.Content, "-- WARNING: dropping column pii_invoices.buyer_gst",
		"Down restores the schema only, not data removed by the Up")
	mustContain(t, "up", upSection(t, f.Content), "ALTER TABLE pii_invoices DROP COLUMN buyer_gst;")
	mustContain(t, "down", downSection(t, f.Content), "ALTER TABLE pii_invoices ADD COLUMN buyer_gst TEXT;")
	if !strings.HasPrefix(f.Content, MigrationHeader+"\n") {
		t.Errorf("missing header")
	}
	assertPairs(t, f)
}

func TestDeclarativeTypeChange(t *testing.T) {
	prev := declSchemas(t, fixtureSources(), true, false)
	src := fixtureSources()
	src["user/user.proto"] = strings.Replace(userProto, "string name    = 5", "int64  name    = 5", 1)
	plan := planNext(t, prev, declSchemas(t, src, true, false))
	f := onlyFile(t, plan)
	up, down := upSection(t, f.Content), downSection(t, f.Content)
	mustContain(t, "up", up, "ALTER TABLE pii_users ALTER COLUMN name TYPE BIGINT USING name::BIGINT;")
	mustContain(t, "down", down, "ALTER TABLE pii_users ALTER COLUMN name TYPE TEXT USING name::TEXT;")
	mustContain(t, "file", f.Content, "-- WARNING: changing type of column pii_users.name")
	if len(plan.Warnings) == 0 {
		t.Errorf("no warnings")
	}
	assertPairs(t, f)
}

func TestDeclarativeChainDraftsToggle(t *testing.T) {
	off := declSchemas(t, fixtureSources(), true, false)
	on := declSchemas(t, fixtureSources(), true, true)

	plan := planNext(t, off, on)
	f := onlyFile(t, plan)
	up, down := upSection(t, f.Content), downSection(t, f.Content)
	mustContain(t, "up", up,
		"ALTER TABLE chain_users ADD COLUMN status TEXT NOT NULL DEFAULT 'CREATED' CHECK (status IN ('DRAFTED', 'CREATED', 'DROPPED'));",
		"CREATE UNIQUE INDEX IF NOT EXISTS chain_users_one_draft",
		"CREATE OR REPLACE FUNCTION chain_users_status_guard()",
		"CREATE TRIGGER chain_users_status_guard_trigger",
		"CREATE OR REPLACE VIEW users_with_drafts AS",
		"DROP VIEW IF EXISTS users;", "CREATE OR REPLACE VIEW users AS")
	mustContain(t, "down", down,
		"ALTER TABLE chain_users DROP COLUMN status;",
		"DROP INDEX IF EXISTS chain_users_one_draft;",
		"DROP FUNCTION IF EXISTS chain_users_status_guard();",
		"DROP TRIGGER IF EXISTS chain_users_status_guard_trigger ON chain_users;",
		"DROP VIEW IF EXISTS users_with_drafts;")
	if len(plan.Warnings) != 0 {
		t.Errorf("turning drafts on should not warn: %v", plan.Warnings)
	}
	assertPairs(t, f)

	plan = planNext(t, on, off)
	f = onlyFile(t, plan)
	up, down = upSection(t, f.Content), downSection(t, f.Content)
	mustContain(t, "up", up,
		"ALTER TABLE chain_users DROP COLUMN status;",
		"DROP INDEX IF EXISTS chain_users_one_draft;",
		"DROP FUNCTION IF EXISTS chain_users_status_guard();",
		"DROP TRIGGER IF EXISTS chain_users_status_guard_trigger ON chain_users;",
		"DROP VIEW IF EXISTS users_with_drafts;")
	mustContain(t, "down", down, "ALTER TABLE chain_users ADD COLUMN status TEXT NOT NULL",
		"CREATE OR REPLACE VIEW users_with_drafts AS")
	if joined := strings.Join(plan.Warnings, "\n"); !strings.Contains(joined, "chain-drafts") ||
		!strings.Contains(joined, "chain_users.status") {
		t.Errorf("warnings = %v", plan.Warnings)
	}
	mustContain(t, "file", f.Content, "-- WARNING: chain-drafts turned off")
	// The index must go before the column it uses.
	if strings.Index(up, "DROP INDEX") > strings.Index(up, "DROP COLUMN status") {
		t.Errorf("index dropped after column:\n%s", up)
	}
	assertPairs(t, f)
}

func TestDeclarativeAuditToggle(t *testing.T) {
	off := declSchemas(t, fixtureSources(), false, false)
	on := declSchemas(t, fixtureSources(), true, false)

	plan := planNext(t, off, on)
	f := onlyFile(t, plan)
	mustContain(t, "up", upSection(t, f.Content),
		"CREATE TABLE IF NOT EXISTS audit_pii_users (",
		"CREATE OR REPLACE FUNCTION audit_pii_users_log()",
		"CREATE TRIGGER audit_pii_users_log_trigger")
	mustContain(t, "down", downSection(t, f.Content),
		"DROP TABLE IF EXISTS audit_pii_users;",
		"DROP FUNCTION IF EXISTS audit_pii_users_log();",
		"DROP TRIGGER IF EXISTS audit_pii_users_log_trigger ON pii_users;")
	if len(plan.Warnings) != 0 {
		t.Errorf("warnings: %v", plan.Warnings)
	}
	assertPairs(t, f)

	plan = planNext(t, on, off)
	f = onlyFile(t, plan)
	up := upSection(t, f.Content)
	mustContain(t, "up", up,
		"DROP TABLE IF EXISTS audit_pii_users;",
		"DROP FUNCTION IF EXISTS audit_pii_users_log();",
		"DROP TRIGGER IF EXISTS audit_pii_users_log_trigger ON pii_users;")
	mustContain(t, "down", downSection(t, f.Content), "CREATE TABLE IF NOT EXISTS audit_pii_users (")
	if strings.Index(up, "DROP TRIGGER") > strings.Index(up, "DROP TABLE") {
		t.Errorf("trigger must be dropped before the table:\n%s", up)
	}
	if len(plan.Warnings) == 0 || !strings.Contains(strings.Join(plan.Warnings, "\n"), "audit_pii_users") {
		t.Errorf("warnings = %v", plan.Warnings)
	}
	assertPairs(t, f)
}

func TestDeclarativeRemovedProto(t *testing.T) {
	prev := declSchemas(t, fixtureSources(), true, false)
	src := fixtureSources()
	delete(src, "ledger/ledger.proto")
	plan := planNext(t, prev, declSchemas(t, src, true, false))
	f := onlyFile(t, plan)
	if !strings.HasSuffix(f.Name, "_drop_ledger.sql") {
		t.Errorf("name = %s", f.Name)
	}
	if len(plan.Warnings) == 0 {
		t.Errorf("dropping tables must warn")
	}
	assertPairs(t, f)

	// And back: adding the proto again creates it.
	plan2, err := PlanDeclarativeMigrations(&plan.State, prev)
	if err != nil {
		t.Fatal(err)
	}
	f2 := onlyFile(t, plan2)
	if !strings.HasSuffix(f2.Name, "_add_ledger.sql") || plan2.State.LastNumber != plan.State.LastNumber+1 {
		t.Errorf("name %s last %d", f2.Name, plan2.State.LastNumber)
	}
	assertPairs(t, f2)
}

func TestMigrationsStateRoundTrip(t *testing.T) {
	dir := t.TempDir()
	if s, err := LoadMigrationsState(dir); s != nil || err != nil {
		t.Fatalf("absent file: %v %v", s, err)
	}
	st := baselineState(t, declSchemas(t, fixtureSources(), true, true))
	data, err := st.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(data), "}\n") || strings.HasSuffix(string(data), "\n\n") {
		t.Errorf("want exactly one trailing newline")
	}
	again, _ := st.Marshal()
	if string(again) != string(data) {
		t.Errorf("Marshal not deterministic")
	}
	if err := os.WriteFile(filepath.Join(dir, MigrationsStateFile), data, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := LoadMigrationsState(dir)
	if err != nil || got == nil {
		t.Fatalf("load: %v", err)
	}
	if got.Version != st.Version || got.LastNumber != st.LastNumber || len(got.Protos) != len(st.Protos) {
		t.Errorf("loaded state differs")
	}
	data2, _ := got.Marshal()
	if string(data2) != string(data) {
		t.Errorf("round trip changed bytes")
	}
	// A reloaded state plans as a no-op against the same schemas.
	plan, err := PlanDeclarativeMigrations(got, st.Protos)
	if err != nil || len(plan.Files) != 0 {
		t.Errorf("reloaded state not a no-op: %v %d", err, len(plan.Files))
	}

	for name, content := range map[string]string{
		"newer":   `{"version": 2, "last_number": 1, "protos": []}`,
		"missing": `{"last_number": 1}`,
		"bad":     `{not json`,
	} {
		d := t.TempDir()
		if err := os.WriteFile(filepath.Join(d, MigrationsStateFile), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if s, err := LoadMigrationsState(d); err == nil {
			t.Errorf("%s: want error, got %v", name, s)
		}
	}
}
