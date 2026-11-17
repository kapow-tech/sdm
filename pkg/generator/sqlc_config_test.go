package generator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteSqlcConfigSchemaDir(t *testing.T) {
	root := t.TempDir()
	cfgPath := filepath.Join(root, "sqlc.yaml")
	err := WriteSqlcConfig(SqlcConfigParams{
		ConfigPath: cfgPath,
		SchemaDir:  filepath.Join(root, "gen", "sql", "migrations"),
		QueryDir:   filepath.Join(root, "gen", "sql", "query"),
		OutDir:     filepath.Join(root, "gen", "sdmdb"),
		Package:    "sdmdb",
	})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	s := string(data)
	for _, want := range []string{
		`schema: "gen/sql/migrations"`,
		`queries: "gen/sql/query"`,
		`out: "gen/sdmdb"`,
		"goose migrations",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("sqlc.yaml missing %q:\n%s", want, s)
		}
	}
}
