package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/kapow-tech/sdm/pkg/config"
)

func TestResolveMigrations(t *testing.T) {
	cfgDir := filepath.Join(string(filepath.Separator), "proj")
	outSQL := filepath.Join(cfgDir, "gen", "sql")

	tests := []struct {
		name     string
		cfg      config.Config
		storage  string
		wantDir  string
		wantMode string
		wantErr  string
	}{
		{
			name:     "defaults",
			wantDir:  filepath.Join(outSQL, "migrations"),
			wantMode: config.MigrationsModePerProto,
		},
		{
			name:     "relative dir and declarative",
			cfg:      config.Config{Migrations: config.MigrationsConfig{Dir: "db/mig", Mode: "declarative"}},
			wantDir:  filepath.Join(cfgDir, "db", "mig"),
			wantMode: config.MigrationsModeDeclarative,
		},
		{
			name:     "absolute dir",
			cfg:      config.Config{Migrations: config.MigrationsConfig{Dir: filepath.Join(cfgDir, "abs")}},
			wantDir:  filepath.Join(cfgDir, "abs"),
			wantMode: config.MigrationsModePerProto,
		},
		{
			name:     "typed-versioned defaults to declarative",
			storage:  config.StorageTypedVersioned,
			wantDir:  filepath.Join(outSQL, "migrations"),
			wantMode: config.MigrationsModeDeclarative,
		},
		{
			name:     "typed-versioned keeps an explicit per-proto",
			storage:  config.StorageTypedVersioned,
			cfg:      config.Config{Migrations: config.MigrationsConfig{Mode: "per-proto"}},
			wantDir:  filepath.Join(outSQL, "migrations"),
			wantMode: config.MigrationsModePerProto,
		},
		{
			name:    "unknown mode",
			cfg:     config.Config{Migrations: config.MigrationsConfig{Mode: "bogus"}},
			wantErr: "per-proto",
		},
		{
			name:    "same as schema dir",
			cfg:     config.Config{Migrations: config.MigrationsConfig{Dir: "gen/sql/schema"}},
			wantErr: "duplicate",
		},
		{
			name:    "same as query dir",
			cfg:     config.Config{Migrations: config.MigrationsConfig{Dir: "gen/sql/query"}},
			wantErr: "duplicate",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			storage := tt.storage
			if storage == "" {
				storage = config.StorageChain
			}
			dir, mode, err := resolveMigrations(&tt.cfg, cfgDir, outSQL, storage)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if dir != tt.wantDir || mode != tt.wantMode {
				t.Errorf("got (%s, %s), want (%s, %s)", dir, mode, tt.wantDir, tt.wantMode)
			}
		})
	}
}
