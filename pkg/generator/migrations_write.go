package generator

import (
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
