package generator

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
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
		if e.IsDir() || keep[name] || !MigrationFilePattern.MatchString(name) {
			continue
		}
		p := filepath.Join(dir, name)
		data, err := os.ReadFile(p)
		if err != nil {
			return written, removed, err
		}
		first, _, _ := strings.Cut(string(data), "\n")
		if strings.TrimSuffix(first, "\r") != MigrationHeader {
			continue
		}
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
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	highest := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !MigrationFilePattern.MatchString(name) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return 0, err
		}
		first, _, _ := strings.Cut(string(data), "\n")
		if strings.TrimSuffix(first, "\r") != MigrationHeader {
			continue
		}
		n, err := strconv.Atoi(name[:5])
		if err == nil && n > highest {
			highest = n
		}
	}
	return highest, nil
}
