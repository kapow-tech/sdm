package generator

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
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

func TestWriteDeclarativeMigrations(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "migrations")
	base := declSchemas(t, fixtureSources(), true, false)

	// First run: baseline + state.
	written, warns, err := WriteDeclarativeMigrations(dir, base, DeclarativeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(written) != 3 || len(warns) != 0 {
		t.Fatalf("baseline written %v warnings %v", written, warns)
	}
	statePath := filepath.Join(dir, MigrationsStateFile)
	if _, err := os.Stat(statePath); err != nil {
		t.Fatalf("state not written: %v", err)
	}

	snapshot := func() (map[string]string, map[string]int64) {
		contents, mtimes := map[string]string{}, map[string]int64{}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			b, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			info, err := e.Info()
			if err != nil {
				t.Fatal(err)
			}
			contents[e.Name()] = string(b)
			mtimes[e.Name()] = info.ModTime().UnixNano()
		}
		return contents, mtimes
	}
	// Age every file so an accidental rewrite changes the mtime.
	old := time.Now().Add(-time.Hour)
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if err := os.Chtimes(filepath.Join(dir, e.Name()), old, old); err != nil {
			t.Fatal(err)
		}
	}
	before, beforeTimes := snapshot()

	// Second identical run: nothing written, nothing touched.
	written, warns0, err := WriteDeclarativeMigrations(dir, base, DeclarativeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(written) != 0 || len(warns0) != 0 {
		t.Errorf("no-op run: written %v warnings %v", written, warns0)
	}
	after, afterTimes := snapshot()
	if !reflect.DeepEqual(before, after) || !reflect.DeepEqual(beforeTimes, afterTimes) {
		t.Errorf("no-op run changed the directory")
	}

	// Added field: exactly one new file, state updated.
	src := variantSources(t, "  int64  amount     = 6;", "  int64  amount     = 6;\n  string note = 12 [(sdm.pii) = true];")
	written, warns, err = WriteDeclarativeMigrations(dir, declSchemas(t, src, true, false), DeclarativeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(warns) != 0 {
		t.Errorf("add-column: warnings %v", warns)
	}
	want := filepath.Join(dir, "00004_invoice_add_note.sql")
	if !reflect.DeepEqual(written, []string{want}) {
		t.Fatalf("written = %v, want [%s]", written, want)
	}
	st, err := LoadMigrationsState(dir)
	if err != nil || st == nil || st.LastNumber != 4 {
		t.Errorf("state = %+v, err %v", st, err)
	}
	final, finalTimes := snapshot()
	for name, content := range before {
		if name == MigrationsStateFile {
			continue
		}
		if final[name] != content || finalTimes[name] != beforeTimes[name] {
			t.Errorf("%s was modified", name)
		}
	}
	if len(final) != len(before)+1 {
		t.Errorf("expected exactly one new file, have %d -> %d", len(before), len(final))
	}
}

func TestWriteDeclarativeMigrationsDestructiveWarns(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "m")
	if _, _, err := WriteDeclarativeMigrations(dir, declSchemas(t, fixtureSources(), true, false), DeclarativeOptions{}); err != nil {
		t.Fatal(err)
	}
	src := variantSources(t, "  string buyer_gst  = 3 [(sdm.pii) = true, (sdm.hashed) = true];\n", "")
	written, warns, err := WriteDeclarativeMigrations(dir, declSchemas(t, src, true, false), DeclarativeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(written) != 1 {
		t.Errorf("written = %v, want one file", written)
	}
	if len(warns) == 0 {
		t.Errorf("expected destructive-change warnings")
	}
}

func TestWriteDeclarativeMigrationsGuards(t *testing.T) {
	base := declSchemas(t, fixtureSources(), true, false)
	src := variantSources(t, "  int64  amount     = 6;", "  int64  amount     = 6;\n  string note = 12 [(sdm.pii) = true];")
	next := declSchemas(t, src, true, false)

	// Planned file already on disk.
	dir := filepath.Join(t.TempDir(), "m")
	if _, _, err := WriteDeclarativeMigrations(dir, base, DeclarativeOptions{}); err != nil {
		t.Fatal(err)
	}
	clash := filepath.Join(dir, "00004_invoice_add_note.sql")
	if err := os.WriteFile(clash, []byte("mine\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := WriteDeclarativeMigrations(dir, next, DeclarativeOptions{}); err == nil {
		t.Errorf("expected error for existing file")
	}
	if b, _ := os.ReadFile(clash); string(b) != "mine\n" {
		t.Errorf("existing file rewritten")
	}

	// Stale state.
	dir2 := filepath.Join(t.TempDir(), "m")
	if _, _, err := WriteDeclarativeMigrations(dir2, base, DeclarativeOptions{}); err != nil {
		t.Fatal(err)
	}
	extra := filepath.Join(dir2, "00009_x.sql")
	if err := os.WriteFile(extra, []byte(MigrationHeader+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	_, _, err := WriteDeclarativeMigrations(dir2, next, DeclarativeOptions{})
	if err == nil || !strings.Contains(err.Error(), "out of date") {
		t.Errorf("expected out-of-date error, got %v", err)
	}
}

func TestDeclarativeUnreadableOwnedFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read files regardless of mode")
	}
	base := declSchemas(t, fixtureSources(), true, false)
	dir := filepath.Join(t.TempDir(), "migrations")
	if _, _, err := WriteDeclarativeMigrations(dir, base, DeclarativeOptions{}); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, RenderPerProtoMigrations(base)[0].Name)
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(p, 0644) })

	_, _, err := WriteDeclarativeMigrations(dir, base, DeclarativeOptions{})
	if err == nil {
		t.Fatal("expected error")
	}
	if !errors.Is(err, fs.ErrPermission) {
		t.Errorf("want fs.ErrPermission, got %v", err)
	}
	if !strings.Contains(err.Error(), "failed to read migration") {
		t.Errorf("error not wrapped as a read failure: %v", err)
	}
}
