package generator

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// WritePerProtoMigrations writes files into dir, then removes stale
// sdm-generated migrations. A file is sdm-owned only if its name matches
// MigrationFilePattern and its first line is exactly MigrationHeader; owned
// files absent from the new set are removed. Anything else (other names, files
// without the header, the declarative state file, subdirectories) is never
// touched. Returned paths are sorted.
func WritePerProtoMigrations(dir string, files []MigrationFile) (written []string, removed []string, err error) {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, nil, err
	}

	keep := make(map[string]bool, len(files))
	for _, f := range files {
		keep[f.Name] = true
		p := filepath.Join(dir, f.Name)
		if err := os.WriteFile(p, []byte(f.Content), 0644); err != nil {
			return written, nil, fmt.Errorf("failed to write migration %s: %w", p, err)
		}
		written = append(written, p)
	}
	sort.Strings(written)

	entries, err := os.ReadDir(dir)
	if err != nil {
		return written, nil, err
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || keep[name] {
			continue
		}
		_, ok, err := readOwnedMigration(dir, name)
		if err != nil {
			return written, removed, err
		}
		if !ok {
			continue
		}
		p := filepath.Join(dir, name)
		if err := os.Remove(p); err != nil {
			return written, removed, err
		}
		removed = append(removed, p)
	}
	sort.Strings(removed)
	return written, removed, nil
}

// WriteDeclarativeMigrations plans and writes the next declarative migration
// for current. Existing migration files are never rewritten or deleted. The
// outcomes are:
//
//   - Normal run: the new migration files and the state file are written.
//     written lists the migration paths in plan order; warnings holds the
//     destructive-change warnings (same as DeclarativePlan.Warnings); notes is
//     empty.
//   - No-op (nothing changed): nothing is written; written, notes and warnings
//     are all empty.
//   - Adoption (no state file, and the sdm-owned files on disk match the
//     baseline byte for byte): only the state file is written, no migrations.
//     written and warnings are empty and notes holds one adoption message.
//   - Conflict or mismatch (a planned file already exists, the state file's
//     LastNumber is lower than the highest owned migration, or the owned files
//     differ from the baseline): it returns an error and writes nothing.
//   - I/O failure: if writing a migration or the state file fails partway,
//     some files may already be written. The function returns those paths in
//     written (plus warnings) together with the error.
//
// Outside adoption, the state file is rewritten only when its bytes change, so
// a no-op run touches nothing.
func WriteDeclarativeMigrations(dir string, current []ProtoSchema) (written, notes, warnings []string, err error) {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, nil, nil, err
	}
	prev, err := LoadMigrationsState(dir)
	if err != nil {
		return nil, nil, nil, err
	}

	if prev != nil {
		highest, err := highestOwnedMigration(dir)
		if err != nil {
			return nil, nil, nil, err
		}
		if prev.LastNumber < highest {
			return nil, nil, nil, fmt.Errorf("%s records last migration %0*d but %s contains migration %0*d: the state file looks out of date (restore it from version control)",
				filepath.Join(dir, MigrationsStateFile), migrationNumberWidth, prev.LastNumber, dir, migrationNumberWidth, highest)
		}
	}

	plan, err := PlanDeclarativeMigrations(prev, current)
	if err != nil {
		return nil, nil, nil, err
	}

	if prev == nil {
		owned, err := ownedMigrations(dir)
		if err != nil {
			return nil, nil, nil, err
		}
		if len(owned) > 0 {
			if err := adoptPerProtoBaseline(dir, owned, plan.Files); err != nil {
				return nil, nil, nil, err
			}
			highest := maxOwned(owned)
			plan.State.LastNumber = highest
			data, err := plan.State.Marshal()
			if err != nil {
				return nil, nil, nil, err
			}
			statePath := filepath.Join(dir, MigrationsStateFile)
			if err := os.WriteFile(statePath, data, 0644); err != nil {
				return nil, nil, nil, fmt.Errorf("failed to write %s: %w", statePath, err)
			}
			note := fmt.Sprintf("adopted the existing per-proto migrations in %s as the declarative baseline (last migration %0*d); no new migrations written", dir, migrationNumberWidth, highest)
			return nil, []string{note}, nil, nil
		}
	}

	for _, f := range plan.Files {
		p := filepath.Join(dir, f.Name)
		if _, err := os.Lstat(p); err == nil {
			return nil, nil, nil, fmt.Errorf("refusing to overwrite existing migration %s: declarative mode never rewrites migrations", p)
		} else if !os.IsNotExist(err) {
			return nil, nil, nil, err
		}
	}

	for _, f := range plan.Files {
		p := filepath.Join(dir, f.Name)
		if err := os.WriteFile(p, []byte(f.Content), 0644); err != nil {
			return written, nil, plan.Warnings, fmt.Errorf("failed to write migration %s: %w", p, err)
		}
		written = append(written, p)
	}

	data, err := plan.State.Marshal()
	if err != nil {
		return written, nil, plan.Warnings, err
	}
	statePath := filepath.Join(dir, MigrationsStateFile)
	if old, err := os.ReadFile(statePath); err != nil || !bytes.Equal(old, data) {
		if err := os.WriteFile(statePath, data, 0644); err != nil {
			return written, nil, plan.Warnings, fmt.Errorf("failed to write %s: %w", statePath, err)
		}
	}
	return written, nil, plan.Warnings, nil
}

// highestOwnedMigration returns the largest number among the migration files
// in dir that readOwnedMigration reports as sdm-owned, or 0 if there are none.
func highestOwnedMigration(dir string) (int, error) {
	owned, err := ownedMigrations(dir)
	if err != nil {
		return 0, err
	}
	return maxOwned(owned), nil
}

// maxOwned returns the largest migration number in owned, or 0 if it is empty.
func maxOwned(owned map[string]ownedMigration) int {
	highest := 0
	for _, o := range owned {
		if o.Number > highest {
			highest = o.Number
		}
	}
	return highest
}

// ownedMigrations maps the name of every sdm-owned migration file in dir to
// its number and content.
func ownedMigrations(dir string) (map[string]ownedMigration, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	owned := map[string]ownedMigration{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		o, ok, err := readOwnedMigration(dir, e.Name())
		if err != nil {
			return nil, err
		}
		if ok {
			owned[e.Name()] = o
		}
	}
	return owned, nil
}

// adoptPerProtoBaseline compares the owned migration contents that were
// already read (owned) against the baseline files a first declarative run would
// write. It does no I/O and uses dir only in the error message. It returns nil
// when they match byte for byte, otherwise an error listing the differences.
func adoptPerProtoBaseline(dir string, owned map[string]ownedMigration, baseline []MigrationFile) error {
	want := make(map[string]string, len(baseline))
	for _, f := range baseline {
		want[f.Name] = f.Content
	}
	var missing, extra, differ []string
	for name, content := range want {
		o, ok := owned[name]
		if !ok {
			missing = append(missing, name)
			continue
		}
		if string(o.Content) != content {
			differ = append(differ, name)
		}
	}
	for name := range owned {
		if _, ok := want[name]; !ok {
			extra = append(extra, name)
		}
	}
	if len(missing) == 0 && len(extra) == 0 && len(differ) == 0 {
		return nil
	}
	sort.Strings(missing)
	sort.Strings(extra)
	sort.Strings(differ)
	var b strings.Builder
	fmt.Fprintf(&b, "cannot adopt the existing migrations in %s as the declarative baseline: they do not match what the current protos and config generate.", dir)
	for _, g := range []struct {
		label string
		names []string
	}{{"missing", missing}, {"extra", extra}, {"different", differ}} {
		if len(g.names) > 0 {
			fmt.Fprintf(&b, "\n  %s: %s", g.label, strings.Join(g.names, ", "))
		}
	}
	b.WriteString("\nTo fix: (1) set migrations mode to per-proto and run sdm generate with the protos and config that match what is already deployed to the database, not the current working tree; (2) switch the mode to declarative; (3) run sdm generate again to adopt; (4) only then change the protos (see \"Switching from per-proto to declarative\" in the README). Nothing was written.")
	return errors.New(b.String())
}
