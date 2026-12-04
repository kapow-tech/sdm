package config

import (
	"os"
	"path/filepath"
	"testing"
)

func loadYAML(t *testing.T, body string) *Config {
	t.Helper()
	p := filepath.Join(t.TempDir(), "sdm.cfg.yaml")
	if err := os.WriteFile(p, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestStorageConfig(t *testing.T) {
	t.Run("absent", func(t *testing.T) {
		cfg := loadYAML(t, "engine: sqlc\n")
		if got := cfg.StorageOrDefault(); got != StorageChain {
			t.Errorf("storage = %q, want %q", got, StorageChain)
		}
	})
	t.Run("typed-versioned", func(t *testing.T) {
		cfg := loadYAML(t, "engine: sqlc\nstorage: typed-versioned\n")
		if got := cfg.StorageOrDefault(); got != StorageTypedVersioned {
			t.Errorf("storage = %q, want %q", got, StorageTypedVersioned)
		}
	})
}

func TestMigrationsConfig(t *testing.T) {
	t.Run("without block", func(t *testing.T) {
		cfg := loadYAML(t, "engine: sqlc\n")
		if cfg.Migrations.Dir != "" {
			t.Errorf("Dir = %q, want empty", cfg.Migrations.Dir)
		}
		if got := cfg.MigrationsModeOrDefault(); got != MigrationsModePerProto {
			t.Errorf("mode = %q, want %q", got, MigrationsModePerProto)
		}
	})
	t.Run("with block", func(t *testing.T) {
		cfg := loadYAML(t, "engine: sqlc\nmigrations:\n  dir: db/migrations\n  mode: declarative\n")
		if cfg.Migrations.Dir != "db/migrations" {
			t.Errorf("Dir = %q", cfg.Migrations.Dir)
		}
		if got := cfg.MigrationsModeOrDefault(); got != MigrationsModeDeclarative {
			t.Errorf("mode = %q", got)
		}
	})
}
