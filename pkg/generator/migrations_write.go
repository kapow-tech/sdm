package generator

import (
	"bytes"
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
		_, ok, err := ownedMigrationNumber(dir, name)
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
// for current. Existing migration files are never rewritten or deleted: if a
// planned file already exists, or the state file's LastNumber is lower than the
// highest sdm-owned migration on disk, it returns an error and writes nothing.
// The state file is written only when it changed, so a no-op run touches
// nothing. Returned paths are in plan order.
func WriteDeclarativeMigrations(dir string, current []ProtoSchema) (written []string, warnings []string, err error) {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, nil, err
	}
	prev, err := LoadMigrationsState(dir)
	if err != nil {
		return nil, nil, err
	}

	if prev != nil {
		highest, err := highestOwnedMigration(dir)
		if err != nil {
			return nil, nil, err
		}
		if prev.LastNumber < highest {
			return nil, nil, fmt.Errorf("%s records last migration %05d but %s contains migration %05d: the state file looks out of date (restore it from version control)",
				filepath.Join(dir, MigrationsStateFile), prev.LastNumber, dir, highest)
		}
	}

	plan, err := PlanDeclarativeMigrations(prev, current)
	if err != nil {
		return nil, nil, err
	}

	if prev == nil {
		owned, err := ownedMigrations(dir)
		if err != nil {
			return nil, nil, err
		}
		if len(owned) > 0 {
			if err := adoptPerProtoBaseline(dir, owned, plan.Files); err != nil {
				return nil, nil, err
			}
			highest := 0
			for _, n := range owned {
				if n > highest {
					highest = n
				}
			}
			plan.State.LastNumber = highest
			data, err := plan.State.Marshal()
			if err != nil {
				return nil, nil, err
			}
			statePath := filepath.Join(dir, MigrationsStateFile)
			if err := os.WriteFile(statePath, data, 0644); err != nil {
				return nil, nil, fmt.Errorf("failed to write %s: %w", statePath, err)
			}
			return nil, []string{fmt.Sprintf("adopted the existing per-proto migrations in %s as the declarative baseline (last migration %05d); no new migrations written", dir, highest)}, nil
		}
	}

	for _, f := range plan.Files {
		p := filepath.Join(dir, f.Name)
		if _, err := os.Lstat(p); err == nil {
			return nil, nil, fmt.Errorf("refusing to overwrite existing migration %s: declarative mode never rewrites migrations", p)
		} else if !os.IsNotExist(err) {
			return nil, nil, err
		}
	}

	for _, f := range plan.Files {
		p := filepath.Join(dir, f.Name)
		if err := os.WriteFile(p, []byte(f.Content), 0644); err != nil {
			return written, plan.Warnings, fmt.Errorf("failed to write migration %s: %w", p, err)
		}
		written = append(written, p)
	}

	data, err := plan.State.Marshal()
	if err != nil {
		return written, plan.Warnings, err
	}
	statePath := filepath.Join(dir, MigrationsStateFile)
	if old, err := os.ReadFile(statePath); err != nil || !bytes.Equal(old, data) {
		if err := os.WriteFile(statePath, data, 0644); err != nil {
			return written, plan.Warnings, fmt.Errorf("failed to write %s: %w", statePath, err)
		}
	}
	return written, plan.Warnings, nil
}

// highestOwnedMigration returns the largest number among sdm-owned migration
// files (name matches MigrationFilePattern and first line is MigrationHeader).
func highestOwnedMigration(dir string) (int, error) {
	owned, err := ownedMigrations(dir)
	if err != nil {
		return 0, err
	}
	highest := 0
	for _, n := range owned {
		if n > highest {
			highest = n
		}
	}
	return highest, nil
}

// ownedMigrations maps the name of every sdm-owned migration file in dir to
// its number.
func ownedMigrations(dir string) (map[string]int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	owned := map[string]int{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		n, ok, err := ownedMigrationNumber(dir, e.Name())
		if err != nil {
			return nil, err
		}
		if ok {
			owned[e.Name()] = n
		}
	}
	return owned, nil
}

// adoptPerProtoBaseline checks that the sdm-owned migrations already in dir
// are exactly the baseline files a first declarative run would write. It
// returns nil when they match, otherwise an error listing the differences.
func adoptPerProtoBaseline(dir string, owned map[string]int, baseline []MigrationFile) error {
	want := make(map[string]string, len(baseline))
	for _, f := range baseline {
		want[f.Name] = f.Content
	}
	var missing, extra, differ []string
	for name, content := range want {
		if _, ok := owned[name]; !ok {
			missing = append(missing, name)
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		if string(data) != content {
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
	b.WriteString("\nTo fix: set migrations mode to per-proto and run sdm generate with the current protos and config so the migrations are regenerated, then switch the mode to declarative (see \"Switching from per-proto to declarative\" in the README). Nothing was written.")
	return fmt.Errorf("%s", b.String())
}
