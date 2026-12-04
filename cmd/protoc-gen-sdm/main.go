package main

import (
	"flag"
	"fmt"
	"os"
	"path"

	"github.com/kapow-tech/sdm/pkg/config"
	"github.com/kapow-tech/sdm/pkg/generator"
	"google.golang.org/protobuf/compiler/protogen"
	"google.golang.org/protobuf/types/pluginpb"
)

func main() {
	var flags flag.FlagSet
	// Defaults mirror the YAML defaults. Override with --sdm_opt=KEY=VALUE
	// when invoking protoc-gen-sdm directly (e.g. from buf.gen.yaml).
	createAuditTables := flags.Bool("create-audit-tables", true,
		"emit audit_pii_<name>s tables, trigger, struct, and Repo.AuditLog method")
	chainDrafts := flags.Bool("chain-drafts", false,
		"emit chain status (DRAFTED/CREATED/DROPPED), DraftChain/CommitChain/DropChain, Upsert/Update; skip SaveAll/SaveChain")
	engine := flags.String("engine", generator.EngineGorm,
		"persistence layer to generate for: gorm (default) or sqlc")
	storage := flags.String("storage", generator.StorageChain,
		"table layout for engine=sqlc: chain (default) or typed-versioned")
	// Required for engine=sqlc: the plugin cannot derive the import path the way
	// `sdm generate` does, because protoc hands it no project root to look for
	// a go.mod in.
	sqlcImport := flags.String("sqlc-import", "",
		"import path of the sqlc bindings package (required with engine=sqlc)")
	sqlcPackage := flags.String("sqlc-package", "",
		"Go package name of the sqlc bindings (defaults to the last element of sqlc-import)")
	// Migrations (engine=sqlc only). The directory is relative to the plugin's
	// output root.
	migrationsDir := flags.String("migrations-dir", "migrations",
		"directory for goose migrations, relative to the output root (engine=sqlc)")
	migrationsMode := flags.String("migrations-mode", config.MigrationsModePerProto,
		"migrations mode: per-proto (default); declarative needs `sdm generate`")

	protogen.Options{
		ParamFunc: flags.Set,
	}.Run(func(gen *protogen.Plugin) error {
		gen.SupportedFeatures = uint64(pluginpb.CodeGeneratorResponse_FEATURE_PROTO3_OPTIONAL)

		switch *engine {
		case generator.EngineGorm, generator.EngineSqlc:
		default:
			return fmt.Errorf("unknown engine %q: expected %q or %q",
				*engine, generator.EngineGorm, generator.EngineSqlc)
		}
		if *engine == generator.EngineSqlc && *sqlcImport == "" {
			return fmt.Errorf("engine=sqlc needs --sdm_opt=sqlc-import=<import path of the sqlc bindings>")
		}

		switch *storage {
		case generator.StorageChain, generator.StorageTypedVersioned:
		default:
			return fmt.Errorf("unknown storage %q: expected %q or %q",
				*storage, generator.StorageChain, generator.StorageTypedVersioned)
		}
		if *storage == generator.StorageTypedVersioned {
			if *engine != generator.EngineSqlc {
				return fmt.Errorf("storage=%s needs engine=%s: the gorm generator has only the %q layout",
					generator.StorageTypedVersioned, generator.EngineSqlc, generator.StorageChain)
			}
			if *chainDrafts {
				return fmt.Errorf("chain-drafts is not supported with storage=%s: the draft/commit "+
					"workflow stages per-field chain rows, and the typed layout proposes whole "+
					"versions instead", generator.StorageTypedVersioned)
			}
			if err := generator.ValidateTypedStorage(gen.Files); err != nil {
				return err
			}
		}

		switch *migrationsMode {
		case config.MigrationsModePerProto:
		case config.MigrationsModeDeclarative:
			return fmt.Errorf("migrations-mode=declarative needs `sdm generate`: the plugin cannot read prior state or delete files because protoc owns the output")
		default:
			return fmt.Errorf("unknown migrations-mode %q: expected %q",
				*migrationsMode, config.MigrationsModePerProto)
		}

		opts := generator.Options{
			CreateAuditTables: *createAuditTables,
			ChainDrafts:       *chainDrafts,
			Engine:            *engine,
			Storage:           *storage,
			SqlcImport:        *sqlcImport,
			SqlcPackage:       *sqlcPackage,
		}

		// sdm_helpers.go is emitted once per output directory (one Go package).
		// Keyed by directory rather than emitted for the first file only: with
		// two packages the second would otherwise go without helpers.
		emittedHelpers := map[string]bool{}
		for _, f := range gen.Files {
			if !f.Generate {
				continue
			}
			generator.GenerateFile(gen, f, opts)
			dir := generator.PackageDir(f)
			if !emittedHelpers[dir] {
				generator.GenerateHelpers(gen, f, opts)
				emittedHelpers[dir] = true
			}
		}

		// sqlc compiles every query file into one Queries type, so the queries
		// that are not per-message are emitted exactly once per run.
		if *engine == generator.EngineSqlc {
			generator.GenerateSqlcSharedQueries(gen, opts)
		}

		// Per-proto goose migrations. Unlike `sdm generate`, stale migrations
		// cannot be cleaned up here: protoc owns the output and the plugin can
		// only add files. With storage=typed-versioned this is the one mode
		// available through the plugin; `sdm generate` is what diffs against
		// the previous schema and writes one migration per change.
		if *engine == generator.EngineSqlc {
			schemas, err := generator.BuildProtoSchemas(generator.FilesInRequestOrder(gen), opts)
			if err != nil {
				return fmt.Errorf("failed to build schema model: %w", err)
			}
			for _, f := range generator.RenderPerProtoMigrations(schemas) {
				gf := gen.NewGeneratedFile(path.Join(*migrationsDir, f.Name), "")
				if _, err := gf.Write([]byte(f.Content)); err != nil {
					return err
				}
			}
		}

		// Unlike `sdm generate`, the plugin cannot run sqlc itself: protoc owns
		// the output, and nothing has been written to disk when this returns.
		if *engine == generator.EngineSqlc {
			fmt.Fprintln(os.Stderr, "protoc-gen-sdm: run `sqlc generate` after buf/protoc to produce the bindings")
		}
		return nil
	})
}
