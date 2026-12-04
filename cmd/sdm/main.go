package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"

	"github.com/bufbuild/protocompile"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/compiler/protogen"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/pluginpb"

	"github.com/kapow-tech/sdm/pkg/config"
	"github.com/kapow-tech/sdm/pkg/generator"
)

var (
	cfgFile   string
	protoFile string
	outputDir string
	engine    string
	storage   string
	// allowDropHistory answers the one destructive change the generator
	// refuses on its own: a (sdm.versioned) entity that stops being one, so
	// its history table goes.
	allowDropHistory bool
	version          = "dev"
)

func main() {
	cmd := newRootCmd()
	if err := cmd.Execute(); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
}

func newRootCmd() *cobra.Command {
	var rootCmd = &cobra.Command{
		Use:     "sdm",
		Short:   "SDM Tool",
		Version: getVersion(),
	}

	// sdm config
	var configCmd = &cobra.Command{
		Use:   "config",
		Short: "Generate sdm.cfg.yaml",
		RunE:  runConfig,
	}

	// sdm setup
	var setupCmd = &cobra.Command{
		Use:   "setup",
		Short: "Setup sdm tool environment",
		RunE:  runSetup,
	}

	// sdm generate
	var generateCmd = &cobra.Command{
		Use:   "generate",
		Short: "Generate SDM files from proto definitions",
		RunE:  runGenerate,
	}

	generateCmd.Flags().StringVar(&outputDir, "out", "", "Directory to output the generated files")
	generateCmd.Flags().StringVar(&protoFile, "proto", "", "Input proto file")
	generateCmd.Flags().StringVar(&cfgFile, "cfg", "sdm.cfg.yaml", "Config file sdm.cfg.yaml")
	generateCmd.Flags().StringVar(&engine, "engine", "", "Persistence engine to generate for: gorm (default) or sqlc")
	generateCmd.Flags().StringVar(&storage, "storage", "", "Table layout for the sqlc engine: chain (default) or typed-versioned")
	generateCmd.Flags().BoolVar(&allowDropHistory, "allow-drop-history", false,
		"Allow a migration that drops an entity's history table, which switching it to (sdm.versioned) = false asks for. Every version of every object in it is lost and nothing recreates it")

	rootCmd.AddCommand(configCmd)
	rootCmd.AddCommand(setupCmd)
	rootCmd.AddCommand(generateCmd)

	return rootCmd
}

// getVersion determines the version of the tool.
// Priority:
// 1. ldflags (main.version) if set (not "dev")
// 2. debug.ReadBuildInfo().Main.Version (if known/valid)
// 3. VCS revision (pseudo-version format)
func getVersion() string {
	if version != "dev" && version != "" {
		return version
	}

	info, ok := debug.ReadBuildInfo()
	if !ok {
		return version
	}

	// If installed via go install (and has version tag)
	if info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}

	// Construct pseudo-version from VCS info
	var vcsRevision string
	var vcsModified bool

	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			vcsRevision = setting.Value
		case "vcs.modified":
			vcsModified = setting.Value == "true"
		}
	}

	if vcsRevision != "" {
		// Shorten revision
		shortRev := vcsRevision
		if len(shortRev) > 12 {
			shortRev = shortRev[:12]
		}

		// Format similar to pseudo-version: v0.0.0-TIME-REV
		// Time in buildInfo is typically RFC3339. pseudo-version needs yyyymmddhhmmss.
		// However, simple RFC3339 string might be enough to distinguish or we parse it.
		// For simplicity, let's use the raw string if we can't parse easily without extra libs,
		// but Go's time package is available.

		// Let's just use the vcsTime as is or try to format it if possible.
		// But to avoid complex time parsing dependencies, we can return a formatted string.
		// v0.0.0-<rev>
		ver := fmt.Sprintf("v0.0.0-%s", shortRev)
		if vcsModified {
			ver += "-dirty"
		}
		return ver
	}

	return version
}

func runConfig(cmd *cobra.Command, args []string) error {
	content := fmt.Sprintf(`# Version of the sdm to use
sdm: "%s"

# Note: all the paths are relative to the directory containing this file

# Directory where the sdm proto files from the sdm repo are imported using buf export
# sdm-proto: "sdm/"

# List of proto files to generate
# user-protos:
#   - "invoice/invoice.proto"

# Directory where to write the generated files
# output: "gen/"

# Directory where to write the generated SQL files (defaults to output if not set)
# output-sql: "gen/sql/"

# Emit per-PII audit tables + AFTER UPDATE/DELETE trigger + <Name>PiiAudit
# struct + Repo.AuditLog method. Defaults to true when this key is absent.
# Set to false if you don't need row-level audit history (the actor still
# populates pii.created_by / chain.created_by — those are independent).
# create-audit-tables: true

# Opt-in chain draft/commit workflow. When true: chain rows carry a status
# (DRAFTED / CREATED / DROPPED), the repo emits DraftChain / CommitChain /
# DropChain plus Upsert / Update (SaveAll and SaveChain are NOT emitted),
# Create chains into DraftChain after the PII write, Fetch / FetchBy* take an
# additional 'drafted bool' parameter, and two views are emitted (committed
# and with-drafts). Defaults to false.
# chain-drafts: false

# Persistence layer to generate for: "gorm" (the default) or "sqlc".
#
# With "sqlc" the generator writes the DDL as usual, adds a query file with a
# sqlc "-- name:" tag per operation, writes sqlc.yaml, and runs sqlc to produce
# typed pgx bindings; the repo is built on those instead of on GORM. The
# repository surface is the same either way.
# engine: "gorm"

# Only read when engine is "sqlc".
# sqlc:
#   # Where sqlc writes its bindings (default: <output>/sdmdb)
#   out: "gen/sdmdb"
#   # Their Go package name (default: the last element of out)
#   package: "sdmdb"
#   # Their import path. Derived from the nearest enclosing go.mod when
#   # omitted; set it for an unusual layout (a nested module, say).
#   import: "github.com/acme/app/gen/sdmdb"

# Goose migrations written for the sqlc engine; sqlc.yaml reads them as its
# schema. Only read when engine is "sqlc".
# migrations:
#   # Where the migration files go (default: <output-sql>/migrations)
#   dir: "gen/sql/migrations"
#   # per-proto: one migration per proto file, regenerated every run (default,
#   #   except with storage typed-versioned, where declarative is the default).
#   # declarative: new migrations are diffed against the last generated schema.
#   mode: "per-proto"

# Table layout for the sqlc engine: "chain" (the default) or "typed-versioned".
#
# "chain" keeps each shared field as a row of (key, field_name, field_value,
# version) in chain_<name>s and rebuilds the object through a view.
#
# "typed-versioned" gives every entity typed tables instead: <name>s holds one
# row per object (plus <name>s_private for its (sdm.pii) fields), and
# <name>s_history holds every proposal and version as a full typed snapshot.
# Writes go through Propose / SetStatus / Apply rather than Save, real column
# types and constraints apply, and a filtered or sorted page is an index scan.
# Not compatible with chain-drafts.
# storage: "chain"
`, version)
	if err := os.WriteFile("sdm.cfg.yaml", []byte(content), 0644); err != nil {
		return fmt.Errorf("failed to write sdm.cfg.yaml: %w", err)
	}
	fmt.Println("Generated sdm.cfg.yaml")
	return nil
}

func runSetup(cmd *cobra.Command, args []string) error {
	// 1. Install required binaries
	binaries := []string{
		"google.golang.org/protobuf/cmd/protoc-gen-go@latest",
		"github.com/bufbuild/buf/cmd/buf@latest",
		"github.com/kapow-tech/sdm/cmd/protoc-gen-sdm@latest",
	}

	for _, bin := range binaries {
		parts := strings.Split(bin, "@")
		name := filepath.Base(parts[0])
		if _, err := exec.LookPath(name); err != nil {
			fmt.Printf("Installing %s...\n", name)
			installCmd := exec.Command("go", "install", bin)
			installCmd.Stdout = os.Stdout
			installCmd.Stderr = os.Stderr
			if err := installCmd.Run(); err != nil {
				return fmt.Errorf("failed to install %s: %w", name, err)
			}
		} else {
			fmt.Printf("%s is already installed.\n", name)
		}
	}

	// 2. Initialize buf module
	if _, err := os.Stat("buf.yaml"); os.IsNotExist(err) {
		fmt.Println("Initializing buf module...")
		initCmd := exec.Command("buf", "mod", "init")
		initCmd.Stdout = os.Stdout
		initCmd.Stderr = os.Stderr
		if err := initCmd.Run(); err != nil {
			return fmt.Errorf("failed to init buf: %w", err)
		}
	}

	// 3. Import sdm proto files
	cfg, err := config.LoadConfig("sdm.cfg.yaml")
	if err != nil {
		// If config missing, verify if we should just warn or fail.
		// "Dest folder is mentioned in sdm.cfg.yaml" -> implies config exists.
		return fmt.Errorf("failed to load sdm.cfg.yaml (run 'sdm config' first?): %w", err)
	}

	sdmProtoDir := cfg.SdmProto
	if sdmProtoDir == "" {
		sdmProtoDir = "sdmprotos" // default
	}

	fmt.Printf("Exporting sdm protos to %s...\n", sdmProtoDir)
	exportCmd := exec.Command("buf", "export", "https://github.com/kapow-tech/sdm.git", "--output", sdmProtoDir)
	exportCmd.Stdout = os.Stdout
	exportCmd.Stderr = os.Stderr
	if err := exportCmd.Run(); err != nil {
		return fmt.Errorf("failed to export sdm protos: %w", err)
	}

	// 4. Generate buf.work.yaml
	bufWorkContent := fmt.Sprintf(`version: v1
directories:
  - .
  - %s
`, sdmProtoDir)
	if err := os.WriteFile("buf.work.yaml", []byte(bufWorkContent), 0644); err != nil {
		return fmt.Errorf("failed to write buf.work.yaml: %w", err)
	}
	fmt.Println("Generated buf.work.yaml")

	return nil
}

func runGenerate(cmd *cobra.Command, args []string) error {
	// Parse config
	cfg, err := config.LoadConfig(cfgFile)
	if err != nil {
		// It has the following arguments ... --cfg, --proto and --out.
		// However, if user provides --proto and --out, they don't need config for that specific run
		// Let's treat config as optional if flags are provided".
		if !os.IsNotExist(err) {
			return fmt.Errorf("failed to load config %s: %w", cfgFile, err)
		}
		cfg = &config.Config{} // Empty config
	}

	// Determine inputs
	absCfgFile, _ := filepath.Abs(cfgFile)
	configDir := filepath.Dir(absCfgFile)
	var filesToGenerate []string

	// // Resolve Source directory
	// sourceDir := cfg.Source
	// if sourceDir != "" && !filepath.IsAbs(sourceDir) {
	// 	sourceDir = filepath.Join(configDir, sourceDir)
	// }

	if protoFile != "" {
		// We add its directory to import paths
		// and use the path for compilation. Our new resolution logic will
		// find the best relative path.
		filesToGenerate = []string{protoFile}
	} else {
		for _, p := range cfg.UserProtos {
			// 	}
			// }

			filesToGenerate = append(filesToGenerate, p)
		}
	}

	if len(filesToGenerate) == 0 {
		return fmt.Errorf("no proto files specified (use --proto or config user-protos)")
	}

	// Determine output
	out := outputDir
	if out == "" {
		out = cfg.Output
		if out != "" && !filepath.IsAbs(out) {
			out = filepath.Join(configDir, out)
		}
	}

	outSQL := cfg.OutputSQL
	if outSQL != "" && !filepath.IsAbs(outSQL) {
		outSQL = filepath.Join(configDir, outSQL)
	}
	if outSQL == "" {
		outSQL = out
	}

	sdmProtoDir := cfg.SdmProto
	if sdmProtoDir == "" {
		sdmProtoDir = "sdmprotos"
	}
	if !filepath.IsAbs(sdmProtoDir) {
		sdmProtoDir = filepath.Join(configDir, sdmProtoDir)
	}

	importPaths := []string{".", configDir, sdmProtoDir}
	// if sourceDir != "" {
	// 	// Add sourceDir to import paths, preferably early
	// 	importPaths = append([]string{sourceDir}, importPaths...)
	// }

	if protoFile != "" {
		dir := filepath.Dir(protoFile)
		if dir != "." {
			// Prepend the directory so it takes precedence
			importPaths = append([]string{dir}, importPaths...)
		}
	}

	compiler := protocompile.Compiler{
		Resolver: protocompile.WithStandardImports(&protocompile.SourceResolver{
			ImportPaths: importPaths,
		}),
	}

	// Make filesToGenerate relative to import paths if possible
	var resolvedFilesToGenerate []string
	for _, f := range filesToGenerate {
		absF, err := filepath.Abs(f)
		if err != nil {
			resolvedFilesToGenerate = append(resolvedFilesToGenerate, f)
			continue
		}

		// Pick the shortest path that stays inside an import root, so the proto
		// is named the way it is imported. The candidate must be seeded from the
		// first match rather than from f, and tracked per file — keying off
		// whether the result slice is still empty made every import root after
		// the first overwrite the best candidate, so the last root won instead
		// of the shortest.
		bestRel := f
		haveRel := false
		for _, ip := range importPaths {
			absIP, err := filepath.Abs(ip)
			if err != nil {
				continue
			}
			rel, err := filepath.Rel(absIP, absF)
			if err != nil || strings.HasPrefix(rel, "..") {
				continue
			}
			if !haveRel || len(rel) < len(bestRel) {
				bestRel = rel
				haveRel = true
			}
		}
		resolvedFilesToGenerate = append(resolvedFilesToGenerate, bestRel)
	}
	filesToGenerate = resolvedFilesToGenerate

	files, err := compiler.Compile(context.Background(), filesToGenerate...)
	if err != nil {
		return fmt.Errorf("failed to compile protos: %w", err)
	}

	// ... (Rest of generation logic similar to before) ...

	req := &pluginpb.CodeGeneratorRequest{
		FileToGenerate: filesToGenerate,
		Parameter:      proto.String("paths=source_relative"),
	}

	// Collect descriptors logic
	seen := make(map[string]bool)
	var collect func(f protoreflect.FileDescriptor)
	collect = func(f protoreflect.FileDescriptor) {
		if seen[f.Path()] {
			return
		}
		seen[f.Path()] = true
		for i := 0; i < f.Imports().Len(); i++ {
			collect(f.Imports().Get(i))
		}
		req.ProtoFile = append(req.ProtoFile, protodesc.ToFileDescriptorProto(f))
	}

	for _, f := range files {
		collect(f)
	}

	opts := protogen.Options{}
	gen, err := opts.New(req)
	if err != nil {
		return fmt.Errorf("failed to create plugin: %w", err)
	}

	// Effective generator options. `create-audit-tables` defaults to true
	// and `chain-drafts` defaults to false when the YAML keys are absent —
	// preserves behavior for configs written before these knobs existed.
	// The --engine flag wins over the config key so a single proto set can be
	// generated both ways (e.g. to diff the two repos) without editing config.
	effEngine := cfg.EngineOrDefault()
	if engine != "" {
		effEngine = engine
	}
	switch effEngine {
	case config.EngineGorm, config.EngineSqlc:
	default:
		return fmt.Errorf("unknown engine %q: expected %q or %q", effEngine, config.EngineGorm, config.EngineSqlc)
	}

	// Table layout. Same precedence as the engine: the flag wins over the
	// config key, so one proto set can be generated both ways without editing
	// the config.
	effStorage := cfg.StorageOrDefault()
	if storage != "" {
		effStorage = storage
	}
	switch effStorage {
	case config.StorageChain, config.StorageTypedVersioned:
	default:
		return fmt.Errorf("unknown storage %q: expected %q or %q",
			effStorage, config.StorageChain, config.StorageTypedVersioned)
	}
	if effStorage == config.StorageTypedVersioned {
		if effEngine != config.EngineSqlc {
			return fmt.Errorf("storage %q needs engine %q: the gorm generator has only the %q layout",
				config.StorageTypedVersioned, config.EngineSqlc, config.StorageChain)
		}
		if cfg.ChainDraftsEnabled() {
			return fmt.Errorf("chain-drafts is not supported with storage %q: the draft/commit workflow "+
				"stages per-field chain rows, and the typed layout proposes whole versions instead "+
				"(see Propose / SetStatus / Apply). Turn one of the two off in %s",
				config.StorageTypedVersioned, cfgFile)
		}
	}

	genOpts := generator.Options{
		CreateAuditTables: cfg.AuditTablesEnabled(),
		ChainDrafts:       cfg.ChainDraftsEnabled(),
		Engine:            effEngine,
		Storage:           effStorage,
	}

	// The typed layout has rules the chain layout does not — a single-column
	// primary key above all — and reporting them here, against the proto, is
	// far kinder than letting the generated SQL fail to compile.
	if effStorage == config.StorageTypedVersioned {
		if err := generator.ValidateTypedStorage(gen.Files); err != nil {
			return err
		}
	}

	// sqlc layout. Schema and query SQL go into sibling directories under the
	// SQL output root because sqlc wants them separated: it loads one as the
	// schema it type-checks against and the other as the queries to compile.
	var sqlcOutDir string
	var migrationsDir, migrationsMode string
	if effEngine == config.EngineSqlc {
		migrationsDir, migrationsMode, err = resolveMigrations(cfg, configDir, outSQL, effStorage)
		if err != nil {
			return err
		}

		sqlcOut := cfg.Sqlc.Out
		if sqlcOut == "" {
			if out == "" {
				return fmt.Errorf("engine sqlc needs an output directory: set output (or --out), or sqlc.out, in %s", cfgFile)
			}
			sqlcOut = filepath.Join(out, "sdmdb")
		} else if !filepath.IsAbs(sqlcOut) {
			sqlcOut = filepath.Join(configDir, sqlcOut)
		}
		sqlcOutDir = sqlcOut

		sqlcPkg := cfg.Sqlc.Package
		if sqlcPkg == "" {
			sqlcPkg = filepath.Base(sqlcOut)
		}

		sqlcImport := cfg.Sqlc.Import
		if sqlcImport == "" {
			derived, err := generator.DeriveSqlcImportPath(sqlcOut)
			if err != nil {
				return fmt.Errorf("could not work out the import path for the sqlc bindings: %w", err)
			}
			sqlcImport = derived
		}

		genOpts.SqlcImport = sqlcImport
		genOpts.SqlcPackage = sqlcPkg

		if err := generator.WriteSqlcConfig(generator.SqlcConfigParams{
			ConfigPath: filepath.Join(configDir, "sqlc.yaml"),
			SchemaDir:  migrationsDir,
			QueryDir:   filepath.Join(outSQL, "query"),
			OutDir:     sqlcOut,
			Package:    sqlcPkg,
			SQLPackage: cfg.Sqlc.SQLPackage,
		}); err != nil {
			return fmt.Errorf("failed to write sqlc.yaml: %w", err)
		}
		fmt.Printf("Generated: %s\n", filepath.Join(configDir, "sqlc.yaml"))
	}

	// Emit sdm_helpers.go once per output directory (≈ Go package). Using a single
	// "firstFile" only works when all user protos share one package — with two
	// packages (e.g. invoice/, user/) the second package ends up without helpers,
	// missing pgArrayLiteral and the protojson serializer init().
	emittedHelpers := map[string]bool{}
	for _, f := range gen.Files {
		if !f.Generate {
			continue
		}
		generator.GenerateFile(gen, f, genOpts)
		dir := generator.PackageDir(f)
		if !emittedHelpers[dir] {
			generator.GenerateHelpers(gen, f, genOpts)
			emittedHelpers[dir] = true
		}
	}

	// sqlc compiles every query file into one Queries type, so the queries that
	// aren't per-message are emitted exactly once for the whole run.
	if effEngine == config.EngineSqlc {
		generator.GenerateSqlcSharedQueries(gen, genOpts)
	}

	var migrationFiles []generator.MigrationFile
	var migrationSchemas []generator.ProtoSchema
	if effEngine == config.EngineSqlc {
		schemas, err := generator.BuildProtoSchemas(generator.FilesInRequestOrder(gen), genOpts)
		if err != nil {
			return fmt.Errorf("failed to build schema model: %w", err)
		}
		if migrationsMode == config.MigrationsModePerProto {
			migrationFiles = generator.RenderPerProtoMigrations(schemas)
		} else {
			migrationSchemas = schemas
		}
	}

	response := gen.Response()
	if response.Error != nil {
		return fmt.Errorf("generator error: %s", response.GetError())
	}

	// Run protoc-gen-go
	if err := runProtocGenGo(req, response); err != nil {
		return fmt.Errorf("failed to run protoc-gen-go: %w", err)
	}

	for _, file := range response.File {
		name := file.GetName()
		targetDir := out
		if strings.HasSuffix(name, ".sql") {
			// SQL files are flattened — the proto directory structure carries no
			// meaning for SQL, and sqlc reads each directory as a flat set.
			name = filepath.Base(name)
			targetDir = outSQL
			if effEngine == config.EngineSqlc {
				// sqlc needs the schema it type-checks against kept apart from
				// the queries it compiles, so they land in sibling directories.
				if strings.HasSuffix(name, "_sdm_schema.sql") {
					targetDir = filepath.Join(outSQL, "schema")
				} else {
					targetDir = filepath.Join(outSQL, "query")
				}
			}
		}

		if targetDir != "" {
			name = filepath.Join(targetDir, name)
		}

		content := file.GetContent()
		if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
			return err
		}
		if err := os.WriteFile(name, []byte(content), 0644); err != nil {
			return fmt.Errorf("failed to write file %s: %w", name, err)
		}
		fmt.Printf("Generated: %s\n", name)
	}

	// Migrations are written after everything else and before sqlc runs, since
	// sqlc reads them as its schema.
	if migrationFiles != nil {
		written, removed, err := generator.WritePerProtoMigrations(migrationsDir, migrationFiles)
		if err != nil {
			return fmt.Errorf("failed to write migrations: %w", err)
		}
		for _, p := range written {
			fmt.Printf("Generated: %s\n", p)
		}
		for _, p := range removed {
			fmt.Printf("Removed: %s\n", p)
		}
	}

	if effEngine == config.EngineSqlc && migrationsMode == config.MigrationsModeDeclarative {
		written, warnings, err := generator.WriteDeclarativeMigrations(migrationsDir, migrationSchemas,
			generator.DeclarativeOptions{AllowDropHistory: allowDropHistory})
		if err != nil {
			return fmt.Errorf("failed to write migrations: %w", err)
		}
		for _, p := range written {
			fmt.Printf("Generated: %s\n", p)
		}
		if len(written) == 0 {
			fmt.Println("No schema changes; no migration written.")
		}
		for _, w := range warnings {
			fmt.Printf("warning: %s\n", w)
		}
	}

	// Close the loop: the SQL we just wrote is sqlc's input, so run sqlc here
	// rather than leaving the user with half a pipeline. A missing binary is a
	// warning, not an error — the SQL and the repo are still valid output, and
	// CI images that install sqlc separately should not fail generation.
	if effEngine == config.EngineSqlc {
		if err := runSqlcGenerate(configDir); err != nil {
			fmt.Printf("warning: %v\n", err)
			fmt.Printf("         run `sqlc generate` yourself to produce the bindings in %s\n", sqlcOutDir)
		} else {
			fmt.Printf("Generated: sqlc bindings in %s\n", sqlcOutDir)
		}
	}

	return nil
}

// resolveMigrations works out the goose migrations directory and mode for the
// sqlc engine. The directory must not be the schema or query directory, since
// sqlc would then see duplicate definitions.
func resolveMigrations(cfg *config.Config, configDir, outSQL, storage string) (dir, mode string, err error) {
	mode = cfg.MigrationsModeOrDefault()
	// The typed layout defaults to declarative: its migrations have to carry
	// a column onto the current and the history table together, which is a
	// diff against the previous schema, and a run that changes no proto should
	// write no migration. per-proto still works if a project asks for it, with
	// the behaviour it always has — every migration rewritten every run.
	if storage == config.StorageTypedVersioned && cfg.Migrations.Mode == "" {
		mode = config.MigrationsModeDeclarative
	}
	switch mode {
	case config.MigrationsModePerProto, config.MigrationsModeDeclarative:
	default:
		return "", "", fmt.Errorf("unknown migrations mode %q: expected %q or %q",
			mode, config.MigrationsModePerProto, config.MigrationsModeDeclarative)
	}

	dir = cfg.Migrations.Dir
	if dir == "" {
		dir = filepath.Join(outSQL, "migrations")
	} else if !filepath.IsAbs(dir) {
		dir = filepath.Join(configDir, dir)
	}
	dir = filepath.Clean(dir)

	for _, reserved := range []string{filepath.Join(outSQL, "schema"), filepath.Join(outSQL, "query")} {
		if dir == filepath.Clean(reserved) {
			return "", "", fmt.Errorf("migrations dir %s must differ from %s: sqlc would see duplicate definitions", dir, reserved)
		}
	}
	return dir, mode, nil
}

// runSqlcGenerate shells out to `sqlc generate` in dir, where sqlc.yaml was just
// written. Falls back to GOPATH/bin when sqlc is not on PATH, which is where
// `go install github.com/sqlc-dev/sqlc/cmd/sqlc@latest` puts it.
func runSqlcGenerate(dir string) error {
	bin := "sqlc"
	if _, err := exec.LookPath(bin); err != nil {
		goPath := os.Getenv("GOPATH")
		if goPath == "" {
			homeDir, _ := os.UserHomeDir()
			goPath = filepath.Join(homeDir, "go")
		}
		candidate := filepath.Join(goPath, "bin", "sqlc")
		if _, err := os.Stat(candidate); err != nil {
			return fmt.Errorf("sqlc not found on PATH (install it with `go install github.com/sqlc-dev/sqlc/cmd/sqlc@latest`)")
		}
		bin = candidate
	}

	cmd := exec.Command(bin, "generate")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("sqlc generate failed: %v\n%s", err, out)
	}
	if len(out) > 0 {
		fmt.Print(string(out))
	}
	return nil
}

func runProtocGenGo(req *pluginpb.CodeGeneratorRequest, resp *pluginpb.CodeGeneratorResponse) error {
	data, err := proto.Marshal(req)
	if err != nil {
		return err
	}

	cmd := exec.Command("protoc-gen-go")
	if _, err := exec.LookPath("protoc-gen-go"); err != nil {
		// Try to find in GOPATH/bin
		goPath := os.Getenv("GOPATH")
		if goPath == "" {
			homeDir, _ := os.UserHomeDir()
			goPath = filepath.Join(homeDir, "go")
		}
		candidate := filepath.Join(goPath, "bin", "protoc-gen-go")
		if _, err := os.Stat(candidate); err == nil {
			cmd = exec.Command(candidate)
		}
	}

	cmd.Stdin = bytes.NewReader(data)
	var out bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if os.IsNotExist(err) || err.Error() == "exec: \"protoc-gen-go\": executable file not found in $PATH" {
			return fmt.Errorf("protoc-gen-go executable not found in $PATH")
		}
		return fmt.Errorf("exec error: %v, stderr: %s", err, stderr.String())
	}

	var goResp pluginpb.CodeGeneratorResponse
	if err := proto.Unmarshal(out.Bytes(), &goResp); err != nil {
		return err
	}

	if goResp.Error != nil {
		return fmt.Errorf("protoc-gen-go error: %s", goResp.GetError())
	}

	resp.File = append(resp.File, goResp.File...)
	return nil
}
