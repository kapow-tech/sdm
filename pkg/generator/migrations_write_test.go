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
	written, notes, warns, err := WriteDeclarativeMigrations(dir, base)
	if err != nil {
		t.Fatal(err)
	}
	if len(written) != 3 || len(warns) != 0 || len(notes) != 0 {
		t.Fatalf("baseline written %v notes %v warnings %v", written, notes, warns)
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
	written, notes0, warns0, err := WriteDeclarativeMigrations(dir, base)
	if err != nil {
		t.Fatal(err)
	}
	if len(written) != 0 || len(notes0) != 0 || len(warns0) != 0 {
		t.Errorf("no-op run: written %v notes %v warnings %v", written, notes0, warns0)
	}
	after, afterTimes := snapshot()
	if !reflect.DeepEqual(before, after) || !reflect.DeepEqual(beforeTimes, afterTimes) {
		t.Errorf("no-op run changed the directory")
	}

	// Added field: exactly one new file, state updated.
	src := variantSources(t, "  int64  amount     = 6;", "  int64  amount     = 6;\n  string note = 12 [(sdm.pii) = true];")
	written, notes, warns, err = WriteDeclarativeMigrations(dir, declSchemas(t, src, true, false))
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 0 || len(warns) != 0 {
		t.Errorf("add-column: notes %v warnings %v", notes, warns)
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
	if _, _, _, err := WriteDeclarativeMigrations(dir, declSchemas(t, fixtureSources(), true, false)); err != nil {
		t.Fatal(err)
	}
	src := variantSources(t, "  string buyer_gst  = 3 [(sdm.pii) = true, (sdm.hashed) = true];\n", "")
	written, notes, warns, err := WriteDeclarativeMigrations(dir, declSchemas(t, src, true, false))
	if err != nil {
		t.Fatal(err)
	}
	if len(written) != 1 {
		t.Errorf("written = %v, want one file", written)
	}
	if len(notes) != 0 {
		t.Errorf("destructive change must not produce notes, got %v", notes)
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
	if _, _, _, err := WriteDeclarativeMigrations(dir, base); err != nil {
		t.Fatal(err)
	}
	clash := filepath.Join(dir, "00004_invoice_add_note.sql")
	if err := os.WriteFile(clash, []byte("mine\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := WriteDeclarativeMigrations(dir, next); err == nil {
		t.Errorf("expected error for existing file")
	}
	if b, _ := os.ReadFile(clash); string(b) != "mine\n" {
		t.Errorf("existing file rewritten")
	}

	// Stale state.
	dir2 := filepath.Join(t.TempDir(), "m")
	if _, _, _, err := WriteDeclarativeMigrations(dir2, base); err != nil {
		t.Fatal(err)
	}
	extra := filepath.Join(dir2, "00009_x.sql")
	if err := os.WriteFile(extra, []byte(MigrationHeader+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	_, _, _, err := WriteDeclarativeMigrations(dir2, next)
	if err == nil || !strings.Contains(err.Error(), "out of date") {
		t.Errorf("expected out-of-date error, got %v", err)
	}
}

// dirSnapshot returns name -> content for every file in dir.
func dirSnapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[e.Name()] = string(b)
	}
	return out
}

// perProtoDir writes the per-proto migrations for schemas into a new dir.
func perProtoDir(t *testing.T, schemas []ProtoSchema) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "migrations")
	if _, _, err := WritePerProtoMigrations(dir, RenderPerProtoMigrations(schemas)); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestDeclarativeAdopt(t *testing.T) {
	base := declSchemas(t, fixtureSources(), true, false)
	dir := perProtoDir(t, base)
	before := dirSnapshot(t, dir)

	written, notes, warns, err := WriteDeclarativeMigrations(dir, base)
	if err != nil {
		t.Fatal(err)
	}
	if len(written) != 0 {
		t.Errorf("adoption wrote migrations: %v", written)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "adopted") {
		t.Errorf("want one adoption note, got %v", notes)
	}
	if len(warns) != 0 {
		t.Errorf("adoption must not warn, got %v", warns)
	}
	st, err := LoadMigrationsState(dir)
	if err != nil || st == nil {
		t.Fatalf("state not written: %v", err)
	}
	if st.LastNumber != len(before) {
		t.Errorf("LastNumber = %d, want %d", st.LastNumber, len(before))
	}
	after := dirSnapshot(t, dir)
	for name, content := range before {
		if after[name] != content {
			t.Errorf("%s changed", name)
		}
	}
	if len(after) != len(before)+1 {
		t.Errorf("expected only the state file to be added: %d -> %d", len(before), len(after))
	}

	// Second run is a no-op.
	state1 := after[MigrationsStateFile]
	written, notes, warns, err = WriteDeclarativeMigrations(dir, base)
	if err != nil || len(written) != 0 || len(notes) != 0 || len(warns) != 0 {
		t.Fatalf("second run: written=%v notes=%v warns=%v err=%v", written, notes, warns, err)
	}
	if got := dirSnapshot(t, dir); !reflect.DeepEqual(got, after) || got[MigrationsStateFile] != state1 {
		t.Errorf("second run changed the directory")
	}

	// A later add-column gets highest owned + 1.
	src := variantSources(t, "  int64  amount     = 6;", "  int64  amount     = 6;\n  string note = 12 [(sdm.pii) = true];")
	written, _, _, err = WriteDeclarativeMigrations(dir, declSchemas(t, src, true, false))
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(dir, MigrationFileName(len(before)+1, "invoice_add_note"))
	if !reflect.DeepEqual(written, []string{want}) {
		t.Errorf("written = %v, want [%s]", written, want)
	}
}

func TestDeclarativeAdoptMismatch(t *testing.T) {
	base := declSchemas(t, fixtureSources(), true, false)
	cases := map[string]struct {
		mutate func(t *testing.T, dir string, names []string)
		want   string
	}{
		"edited": {func(t *testing.T, dir string, names []string) {
			p := filepath.Join(dir, names[0])
			b, _ := os.ReadFile(p)
			if err := os.WriteFile(p, append(b, []byte("-- edited\n")...), 0644); err != nil {
				t.Fatal(err)
			}
		}, "different:"},
		"missing": {func(t *testing.T, dir string, names []string) {
			if err := os.Remove(filepath.Join(dir, names[len(names)-1])); err != nil {
				t.Fatal(err)
			}
		}, "missing:"},
		"extra": {func(t *testing.T, dir string, names []string) {
			p := filepath.Join(dir, "00099_extra.sql")
			if err := os.WriteFile(p, []byte(MigrationHeader+"\n"), 0644); err != nil {
				t.Fatal(err)
			}
		}, "extra:"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			dir := perProtoDir(t, base)
			var names []string
			for _, f := range RenderPerProtoMigrations(base) {
				names = append(names, f.Name)
			}
			c.mutate(t, dir, names)
			before := dirSnapshot(t, dir)
			written, _, _, err := WriteDeclarativeMigrations(dir, base)
			if err == nil {
				t.Fatal("expected error")
			}
			for _, s := range []string{c.want, "per-proto", "declarative", "deployed", "again"} {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("error missing %q: %v", s, err)
				}
			}
			if len(written) != 0 {
				t.Errorf("wrote %v", written)
			}
			if after := dirSnapshot(t, dir); !reflect.DeepEqual(before, after) {
				t.Errorf("directory changed")
			}
		})
	}
}

func TestDeclarativeUnreadableOwnedFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read files regardless of mode")
	}
	base := declSchemas(t, fixtureSources(), true, false)
	dir := perProtoDir(t, base)
	files := RenderPerProtoMigrations(base)
	p := filepath.Join(dir, files[0].Name)
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(p, 0644) })

	_, _, _, err := WriteDeclarativeMigrations(dir, base)
	if err == nil {
		t.Fatal("expected error")
	}
	if !errors.Is(err, fs.ErrPermission) {
		t.Errorf("want fs.ErrPermission, got %v", err)
	}
	if !strings.Contains(err.Error(), "failed to read migration") {
		t.Errorf("error not wrapped as a read failure: %v", err)
	}
	if strings.Contains(err.Error(), "do not match") {
		t.Errorf("I/O error reported as a mismatch: %v", err)
	}
}

func TestDeclarativeAdoptIgnoresNonSdmFiles(t *testing.T) {
	base := declSchemas(t, fixtureSources(), true, false)
	dir := perProtoDir(t, base)
	others := map[string]string{
		"00050_handwritten.sql": "-- mine\nSELECT 1;\n", // pattern match, no header
		"README.txt":            "notes\n",
	}
	for n, c := range others {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(c), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, _, err := WriteDeclarativeMigrations(dir, base); err != nil {
		t.Fatal(err)
	}
	after := dirSnapshot(t, dir)
	for n, c := range others {
		if after[n] != c {
			t.Errorf("%s was touched", n)
		}
	}
	st, err := LoadMigrationsState(dir)
	if err != nil || st == nil || st.LastNumber != len(RenderPerProtoMigrations(base)) {
		t.Errorf("state = %+v, err %v (handwritten file must not count)", st, err)
	}
}
