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
//     destructive-change warnings (same as DeclarativePlan.Warnings).
//   - No-op (nothing changed): nothing is written; written and warnings are
//     empty.
//   - Conflict (a planned file already exists, or the state file's LastNumber
//     is lower than the highest owned migration): it returns an error and
//     writes nothing.
//   - I/O failure: if writing a migration or the state file fails partway,
//     some files may already be written. The function returns those paths in
//     written (plus warnings) together with the error.
//
// The state file is rewritten only when its bytes change, so a no-op run
// touches nothing.
func WriteDeclarativeMigrations(dir string, current []ProtoSchema, opts DeclarativeOptions) (written, warnings []string, err error) {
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
			return nil, nil, fmt.Errorf("%s records last migration %0*d but %s contains migration %0*d: the state file looks out of date (restore it from version control)",
				filepath.Join(dir, MigrationsStateFile), migrationNumberWidth, prev.LastNumber, dir, migrationNumberWidth, highest)
		}
	}

	plan, err := PlanDeclarativeMigrations(prev, current)
	if err != nil {
		return nil, nil, err
	}
	if len(plan.HistoryDrops) > 0 && !opts.AllowDropHistory {
		return nil, plan.Warnings, fmt.Errorf("refusing to drop %s: %s went from (sdm.versioned) = true to false, "+
			"and the history table holds every version of every object that is still there, "+
			"including the drafts and the rejected proposals. Nothing recreates it. "+
			"Pass --allow-drop-history to say that is what you mean",
			strings.Join(plan.HistoryDrops, ", "), plural2(len(plan.HistoryDrops), "that entity", "those entities"))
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

// DeclarativeOptions carries the decisions a declarative run cannot make on
// its own.
type DeclarativeOptions struct {
	// AllowDropHistory permits a migration that drops an entity's history
	// table, which is what switching it to (sdm.versioned) = false asks for.
	// Without it such a run is refused and nothing is written: every other
	// destructive change is reported as a warning, because the proto stopped
	// describing a column or a table, while this one throws away versions of
	// objects that are still there. sdm generate --allow-drop-history sets it.
	AllowDropHistory bool
}

// plural2 picks between two phrasings by count, for an error message that
// names one entity or several.
func plural2(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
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
// its number.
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
