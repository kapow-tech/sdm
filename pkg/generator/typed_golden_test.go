package generator

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// The golden files of the typed-versioned storage mode. Unlike the chain
// layout's hash table in golden_test.go these are the generated text itself,
// kept in testdata/typed: the whole point of this layout is the shape of the
// SQL and the Go it produces, and a hash tells a reviewer only that it
// changed, not what to.
//
// Regenerate with:
//
//	SDM_UPDATE_GOLDEN=1 go test ./pkg/generator -run TestTypedGolden
//
// and read the diff before committing it.

const typedGoldenDir = "testdata/typed"

func TestTypedGolden(t *testing.T) {
	gen := newTestPlugin(t, typedSources(), typedOrder())
	if err := ValidateTypedStorage(gen.Files); err != nil {
		t.Fatalf("the fixtures do not validate: %v", err)
	}
	files := generateAll(t, gen, typedOptions())

	var names []string
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)

	// Every file the generator emitted is checked: a file that stops being
	// emitted, or starts being, should fail too.
	want := []string{
		"billing/billing_sdm_queries.sql",
		"billing/billing_sdm_repo.go",
		"billing/billing_sdm_schema.sql",
		"billing/sdm_helpers.go",
		"org/org_sdm_queries.sql",
		"org/org_sdm_repo.go",
		"org/org_sdm_schema.sql",
		"org/sdm_helpers.go",
		"reminder/reminder_sdm_queries.sql",
		"reminder/reminder_sdm_repo.go",
		"reminder/reminder_sdm_schema.sql",
		"reminder/sdm_helpers.go",
	}
	if strings.Join(names, "\n") != strings.Join(want, "\n") {
		t.Errorf("emitted files changed:\n got %v\nwant %v", names, want)
	}

	for _, name := range names {
		checkGoldenFile(t, name, files[name])
	}
}

// TestTypedGoldenMigrations pins the declarative baseline: the first run's
// migration, and the state file that records what the generator was told.
func TestTypedGoldenMigrations(t *testing.T) {
	schemas := typedSchemas(t, typedSources())
	plan, err := PlanDeclarativeMigrations(nil, schemas)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range plan.Files {
		checkGoldenFile(t, filepath.Join("migrations", f.Name), f.Content)
	}
	// Only the entity metadata is pinned, not the whole state file: the rest
	// of the state is the schema objects, whose text the migration goldens
	// above already hold, and repeating 40KB of it here would bury the part
	// that is new in this mode.
	type entitiesOf struct {
		Proto    string        `json:"proto"`
		Entities []EntityState `json:"entities"`
	}
	var view []entitiesOf
	for _, s := range plan.State.Protos {
		view = append(view, entitiesOf{Proto: s.Name, Entities: s.Entities})
	}
	blob, err := json.MarshalIndent(view, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	checkGoldenFile(t, filepath.Join("migrations", "entities.json"), string(blob)+"\n")
}

// checkGoldenFile compares got against testdata/typed/<name>, writing it
// instead when SDM_UPDATE_GOLDEN is set.
func checkGoldenFile(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join(typedGoldenDir, name+".golden")
	if os.Getenv("SDM_UPDATE_GOLDEN") != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%s: %v (regenerate with SDM_UPDATE_GOLDEN=1)", path, err)
	}
	if string(want) == got {
		return
	}
	t.Errorf("%s differs from the golden file.\n%s", name, firstDifference(string(want), got))
}

// firstDifference reports the first line the two differ on, with a little
// context — enough to see what changed without printing a whole file.
func firstDifference(want, got string) string {
	w := strings.Split(want, "\n")
	g := strings.Split(got, "\n")
	for i := 0; i < len(w) || i < len(g); i++ {
		var wl, gl string
		if i < len(w) {
			wl = w[i]
		}
		if i < len(g) {
			gl = g[i]
		}
		if wl == gl {
			continue
		}
		var b strings.Builder
		for j := max(0, i-3); j < i; j++ {
			b.WriteString("    " + g[j] + "\n")
		}
		b.WriteString("line " + itoa(i+1) + ":\n")
		b.WriteString("  - " + wl + "\n")
		b.WriteString("  + " + gl + "\n")
		return b.String()
	}
	return "  (the files differ only in trailing content)\n"
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits []byte
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}

// typedSchemas builds the schema model of a typed proto set, in migration
// order.
func typedSchemas(t *testing.T, sources map[string]string) []ProtoSchema {
	t.Helper()
	var order []string
	for p := range sources {
		order = append(order, p)
	}
	sort.Strings(order)
	gen := newTestPlugin(t, sources, order)
	if err := ValidateTypedStorage(gen.Files); err != nil {
		t.Fatalf("the fixtures do not validate: %v", err)
	}
	schemas, err := BuildProtoSchemas(FilesInRequestOrder(gen), typedOptions())
	if err != nil {
		t.Fatal(err)
	}
	return schemas
}
