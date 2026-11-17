package generator

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestWritePerProtoMigrations(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "migrations")
	files := []MigrationFile{
		{Name: "00001_a.sql", Content: MigrationHeader + "\n-- +goose Up\n"},
		{Name: "00002_b.sql", Content: MigrationHeader + "\n-- +goose Up\n"},
	}

	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(dir, "00003_old.sql")
	custom := filepath.Join(dir, "00004_custom.sql")
	notes := filepath.Join(dir, "notes.txt")
	state := filepath.Join(dir, "sdm.migrations.state.json")
	sub := filepath.Join(dir, "00005_dir.sql")
	for p, c := range map[string]string{
		stale:  MigrationHeader + "\nold\n",
		custom: "-- hand written\n",
		notes:  "notes",
		state:  "{}",
	} {
		if err := os.WriteFile(p, []byte(c), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(sub, 0755); err != nil {
		t.Fatal(err)
	}

	written, removed, err := WritePerProtoMigrations(dir, files)
	if err != nil {
		t.Fatal(err)
	}
	wantWritten := []string{filepath.Join(dir, "00001_a.sql"), filepath.Join(dir, "00002_b.sql")}
	if !reflect.DeepEqual(written, wantWritten) {
		t.Errorf("written = %v, want %v", written, wantWritten)
	}
	if !reflect.DeepEqual(removed, []string{stale}) {
		t.Errorf("removed = %v, want [%s]", removed, stale)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale file still present")
	}
	for _, p := range []string{custom, notes, state, sub} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s should be untouched: %v", p, err)
		}
	}
	for _, f := range files {
		got, err := os.ReadFile(filepath.Join(dir, f.Name))
		if err != nil || string(got) != f.Content {
			t.Errorf("%s content mismatch (err %v)", f.Name, err)
		}
	}

	// Idempotent rewrite: same output, nothing more removed.
	written2, removed2, err := WritePerProtoMigrations(dir, files)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(written2, wantWritten) || len(removed2) != 0 {
		t.Errorf("rewrite: written=%v removed=%v", written2, removed2)
	}
}
