package config

import (
	"os"

	"gopkg.in/yaml.v3"
)

type Config struct {
	SdmVersion string   `yaml:"sdm"`
	SdmProto   string   `yaml:"sdm-proto"`
	Source     string   `yaml:"source"`
	UserProtos []string `yaml:"user-protos"`
	Output     string   `yaml:"output"`
	OutputSQL  string   `yaml:"output-sql"`
	// CreateAuditTables toggles emission of audit_pii_<name>s tables, the
	// AFTER UPDATE/DELETE trigger, the <Name>PiiAudit Go struct, and the
	// Repo.AuditLog method. Pointer so a missing YAML key defaults to true
	// (back-compat with configs written before this knob existed).
	CreateAuditTables *bool `yaml:"create-audit-tables"`
	// ChainDrafts toggles the draft/commit workflow on chain rows. When true,
	// each chain row carries a status (DRAFTED / CREATED / DROPPED), a partial
	// unique index allows at most one DRAFTED row per (key, field_name), a
	// BEFORE UPDATE trigger enforces legal transitions, and two views are
	// emitted (committed-only and with-drafts). The generator emits
	// DraftChain / CommitChain / DropChain methods plus Upsert / Update
	// (instead of SaveAll / SaveChain). Pointer so a missing YAML key
	// defaults to false (back-compat with configs written before this knob).
	ChainDrafts *bool `yaml:"chain-drafts"`
	// Engine selects the persistence layer the generator targets.
	//   "gorm" (default) — emit <name>_sdm_model.go GORM structs and a
	//                      GORM-backed <name>_sdm_repo.go.
	//   "sqlc"           — emit <name>_sdm_schema.sql (DDL) plus
	//                      <name>_sdm_queries.sql (sqlc-tagged queries) and a
	//                      repo built on the sqlc-generated pgx bindings.
	// Empty means "gorm" so configs written before this knob keep working.
	Engine string `yaml:"engine"`
	// Storage selects the table layout the sqlc engine emits. Only read when
	// Engine == "sqlc"; the gorm engine ignores it.
	//
	//   "chain" (default) — the historical layout: a pii_<name>s table plus a
	//                       chain_<name>s table of per-field EAV rows, read
	//                       back through a view.
	//   "typed-versioned" — one typed row per object in <name>s (and
	//                       <name>s_private for the pii tier) plus a
	//                       <name>s_history table holding every proposal and
	//                       version as a full typed snapshot.
	//
	// Empty means "chain" so configs written before this knob keep working.
	Storage string `yaml:"storage"`
	// Sqlc configures where the sqlc bindings land. Only read when
	// Engine == "sqlc".
	Sqlc SqlcConfig `yaml:"sqlc"`
	// Migrations configures the goose migrations written for the sqlc engine.
	// Only read when Engine == "sqlc"; the gorm engine ignores it.
	Migrations MigrationsConfig `yaml:"migrations"`
}

// MigrationsConfig describes where goose migrations are written and how they
// are produced. Only read when Engine == "sqlc".
type MigrationsConfig struct {
	// Dir is the migrations directory, relative to the config file. Defaults to
	// "<output-sql>/migrations".
	Dir string `yaml:"dir"`
	// Mode is "per-proto" (default) or "declarative".
	Mode string `yaml:"mode"`
}

// Supported values for MigrationsConfig.Mode.
const (
	MigrationsModePerProto    = "per-proto"
	MigrationsModeDeclarative = "declarative"
)

// MigrationsModeOrDefault returns the configured migrations mode, defaulting to
// "per-proto" when unset.
func (c *Config) MigrationsModeOrDefault() string {
	if c.Migrations.Mode == "" {
		return MigrationsModePerProto
	}
	return c.Migrations.Mode
}

// SqlcConfig describes the sqlc output package. SDM writes a sqlc.yaml next to
// sdm.cfg.yaml pointing sqlc at the generated schema/ and query/ directories
// and at Out; the generated repos import Import to reach the bindings.
type SqlcConfig struct {
	// Out is the directory sqlc writes its bindings into, relative to the
	// config file. Defaults to "<output>/sdmdb".
	Out string `yaml:"out"`
	// Package is the Go package name for those bindings. Defaults to the
	// base name of Out.
	Package string `yaml:"package"`
	// Import is the Go import path of the bindings package. When empty SDM
	// derives it from the nearest go.mod module path plus Out's position
	// inside the module.
	Import string `yaml:"import"`
	// SQLPackage is sqlc's sql_package. Defaults to "pgx/v5"; the generated
	// repos assume pgx/v5 semantics, so override with care.
	SQLPackage string `yaml:"sql-package"`
}

// EngineOrDefault returns the configured engine, defaulting to "gorm" when the
// YAML key is absent.
func (c *Config) EngineOrDefault() string {
	if c.Engine == "" {
		return EngineGorm
	}
	return c.Engine
}

// Supported values for Config.Engine.
const (
	EngineGorm = "gorm"
	EngineSqlc = "sqlc"
)

// Supported values for Config.Storage.
const (
	StorageChain          = "chain"
	StorageTypedVersioned = "typed-versioned"
)

// StorageOrDefault returns the configured storage layout, defaulting to
// "chain" when the YAML key is absent.
func (c *Config) StorageOrDefault() string {
	if c.Storage == "" {
		return StorageChain
	}
	return c.Storage
}

// AuditTablesEnabled returns the effective value of CreateAuditTables,
// defaulting to true when unset.
func (c *Config) AuditTablesEnabled() bool {
	if c.CreateAuditTables == nil {
		return true
	}
	return *c.CreateAuditTables
}

// ChainDraftsEnabled returns the effective value of ChainDrafts,
// defaulting to false when unset (the draft workflow is opt-in).
func (c *Config) ChainDraftsEnabled() bool {
	if c.ChainDrafts == nil {
		return false
	}
	return *c.ChainDrafts
}

func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg Config
	err = yaml.Unmarshal(data, &cfg)
	if err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) Save(path string) error {
	data, err := yaml.Marshal(c)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0644)
}
