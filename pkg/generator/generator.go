// Package generator is the SDM code generator. Each call to GenerateFile
// produces three artifacts for a single proto file — <prefix>_sdm_model.go,
// <prefix>_sdm_schema.sql, and <prefix>_sdm_repo.go — and GenerateHelpers
// emits a once-per-package sdm_helpers.go.
//
// The implementation is split across files by output artifact:
//
//	generator.go  — entry points (Options, DefaultOptions, GenerateFile)
//	helpers.go    — sdm_helpers.go emission + protojson serializers
//	models.go     — <prefix>_sdm_model.go emission (Go structs)
//	sql.go        — builds the DDL + views as SchemaObjects and renders <prefix>_sdm_schema.sql
//	schema_model.go — SchemaObject / ProtoSchema model and BuildProtoSchemas (migration order)
//	migrations.go — goose migration rendering (per-proto Up/Down) from the schema model
//	repo.go       — <prefix>_sdm_repo.go emission (GORM repository)
//	fields.go     — per-field / per-message introspection used by all of the above
//
// With Options.Engine set to EngineSqlc the model/repo pair is replaced by a
// sqlc pipeline — the DDL in sql.go stays as-is and becomes sqlc's schema:
//
//	sqlc_names.go   — table / view / query identifiers shared by the two halves
//	sqlc_fields.go  — field partitions the queries and the repo must agree on
//	sqlc_queries.go — <prefix>_sdm_queries.sql emission (sqlc-tagged queries)
//	sqlc_repo.go    — <prefix>_sdm_repo.go emission (repo over sqlc + pgx)
//	sqlc_config.go  — sqlc.yaml emission
//
// With Options.Storage set to StorageTypedVersioned the sqlc pipeline swaps
// its table layout: instead of a pii_ table plus per-field chain rows read
// back through a view, each entity gets typed current tables and a history
// table of full snapshots.
//
//	typed_model.go   — entity kinds, field partitions, column types, validation
//	typed_schema.go  — the DDL as SchemaObjects (tables, indexes, triggers)
//	typed_queries.go — the statement set, shared by the query file and the repo
//	typed_repo.go    — <prefix>_sdm_repo.go emission (propose / approve / apply)
//	typed_helpers.go — sdm_helpers.go emission for the typed mode
package generator

import (
	"strings"

	"google.golang.org/protobuf/compiler/protogen"
)

// Options configures optional generator features.
//
// CreateAuditTables controls whether each PII-backed message gets an
// audit_pii_<name>s table, the AFTER UPDATE/DELETE trigger, the
// <Name>PiiAudit Go struct, and the Repo.AuditLog method. When false,
// the actor still flows into pii.created_by / chain.created_by (those
// columns are independent), but the `sdm.actor` session-variable assignment
// is skipped — nothing reads it.
//
// ChainDrafts toggles the draft/commit workflow on chain rows. When true:
//   - chain rows carry a status (DRAFTED / CREATED / DROPPED)
//   - a partial unique index allows at most one DRAFTED per (key, field_name)
//   - a BEFORE UPDATE trigger enforces the state machine
//   - two views are emitted (committed-only and with-drafts)
//   - the repo emits DraftChain / CommitChain / DropChain methods plus
//     Upsert / Update (and SaveAll / SaveChain are NOT emitted)
//   - Create (PII strict INSERT) chains into DraftChain after the PII write
//   - Fetch / FetchBy* signatures gain a trailing `drafted bool` parameter
//   - the View struct gains a HasPendingDrafts bool field
//
// Engine selects which persistence layer to emit for. EngineGorm (the zero
// value, for back-compatibility) emits the GORM model + repo pair. EngineSqlc
// emits sqlc-tagged query SQL next to the DDL and a repo built on the bindings
// sqlc generates from it; SqlcImport and SqlcPackage then say where those
// bindings live so the repo can import them.
type Options struct {
	CreateAuditTables bool
	ChainDrafts       bool
	Engine            string
	// Storage selects the table layout, and is read only when Engine is
	// EngineSqlc. StorageChain (the zero value) is the historical pii_ +
	// chain_ pair read through a view. StorageTypedVersioned emits typed
	// current tables plus a per-entity history table of full snapshots, and
	// a repo whose writes go through propose / approve / apply rather than
	// save. The two are mutually exclusive, and ChainDrafts belongs to
	// StorageChain only.
	Storage string
	// SqlcImport is the Go import path of the sqlc bindings package, e.g.
	// "github.com/acme/app/gen/sdmdb". Required when Engine is EngineSqlc.
	SqlcImport string
	// SqlcPackage is the Go package name of those bindings. Defaults to the
	// last path element of SqlcImport when empty.
	SqlcPackage string
}

// Supported Options.Engine values. The empty string is treated as EngineGorm.
const (
	EngineGorm = "gorm"
	EngineSqlc = "sqlc"
)

// Supported Options.Storage values. The empty string is treated as
// StorageChain.
const (
	StorageChain          = "chain"
	StorageTypedVersioned = "typed-versioned"
)

// engine normalises Options.Engine, mapping the zero value to EngineGorm.
func (o Options) engine() string {
	if o.Engine == "" {
		return EngineGorm
	}
	return o.Engine
}

// storage normalises Options.Storage, mapping the zero value to StorageChain.
func (o Options) storage() string {
	if o.Storage == "" {
		return StorageChain
	}
	return o.Storage
}

// typed reports whether the typed-versioned layout is in effect. It is a
// property of the sqlc engine only: the GORM generator has no typed path, so
// asking for it there would silently produce the chain layout.
func (o Options) typed() bool {
	return o.engine() == EngineSqlc && o.storage() == StorageTypedVersioned
}

// sqlcPkg returns the Go package name to qualify sqlc identifiers with,
// falling back to the final element of the import path.
func (o Options) sqlcPkg() string {
	if o.SqlcPackage != "" {
		return o.SqlcPackage
	}
	if i := strings.LastIndex(o.SqlcImport, "/"); i >= 0 {
		return o.SqlcImport[i+1:]
	}
	return o.SqlcImport
}

// DefaultOptions returns the options used when callers don't supply any —
// audit tables are emitted by default; the chain draft workflow is opt-in.
func DefaultOptions() Options {
	return Options{CreateAuditTables: true, ChainDrafts: false, Engine: EngineGorm, Storage: StorageChain}
}

// GenerateFile generates the SDM artifacts for a single proto file.
// After iterating all files, call GenerateHelpers(gen, anyFile) exactly once.
func GenerateFile(gen *protogen.Plugin, file *protogen.File, opts Options) {
	if len(file.Messages) == 0 {
		return
	}

	// The DDL is engine-independent: the sqlc pipeline consumes the very same
	// CREATE TABLE / CREATE VIEW statements as its schema input.
	generateSQL(gen, file, opts)

	if opts.engine() == EngineSqlc {
		if opts.typed() {
			// The typed layout's repo executes the statements itself, so that
			// a filtered, sorted page can be one indexed query rather than a
			// query per combination of column and direction. The query file is
			// still emitted with the same statements, which is what has sqlc
			// type-check every one of them against the schema.
			generateTypedQueries(gen, file, opts)
			generateTypedRepo(gen, file, opts)
			return
		}
		// sqlc owns the row structs (it derives them from the DDL), so no
		// model file is emitted — only the query SQL it compiles and the repo
		// that orchestrates calls into the result.
		generateSqlcQueries(gen, file, opts)
		generateSqlcRepo(gen, file, opts)
		return
	}

	// generate Go models
	generateModels(gen, file, opts)
	// generate GORM repository
	generateRepo(gen, file, opts)
}
