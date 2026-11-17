package generator

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
)

// goldenHashes maps "<engine>/audit=<b>/drafts=<b>/<file>" to the sha256 of the
// file as produced by the generator before the schema-model refactor.
var goldenHashes = map[string]string{
	"gorm/audit=true/drafts=true/invoice/invoice_sdm_model.go":     "6c098ec9171c16cec7890f207a2cdad5c033c74195ddf321a3e2a8b26ac08bf0",
	"gorm/audit=true/drafts=true/invoice/invoice_sdm_repo.go":      "e911ed9bfbb41865bbe3995d496785fe8e1efdf47d1d7993013df7968c19c008",
	"gorm/audit=true/drafts=true/invoice/invoice_sdm_schema.sql":   "1a7b0fff43a23bccc7f41bd70c30ead04017a3635ce09a1261643b87c3993664",
	"gorm/audit=true/drafts=true/invoice/sdm_helpers.go":           "403e45826a82c83ae1f39ca3e427793f674cb1063b658c980db3e96ab2c9a20b",
	"gorm/audit=true/drafts=true/ledger/ledger_sdm_model.go":       "13d806281c539a5dcb0a5d310efe7bd21196acdfe47bc3b9a79982533d81f743",
	"gorm/audit=true/drafts=true/ledger/ledger_sdm_repo.go":        "6d16cdc7fd4dd2a57f6b73eec53cb2c54d271b1535e3c212f6aa3daa1399e2b4",
	"gorm/audit=true/drafts=true/ledger/ledger_sdm_schema.sql":     "971025a8289bb5d0871fb808f5a1cbcf4663f28c4a124a980afb99bc16069636",
	"gorm/audit=true/drafts=true/ledger/sdm_helpers.go":            "a024809458df89aeee062b347ea9c620953d748985e5d849a4f670728b01b96f",
	"gorm/audit=true/drafts=true/user/sdm_helpers.go":              "2258522eb611a5309deab2950df60c2026f83318735c0f941475a3c2832fece2",
	"gorm/audit=true/drafts=true/user/user_sdm_model.go":           "07a02eb3f7cd79f1c7a4e22355bd24c11517c5afb2e7eec941e3ccadf188362a",
	"gorm/audit=true/drafts=true/user/user_sdm_repo.go":            "6ee24a3f93d5f702c9766fa9db9ff356e70b09024527f3fa8ea4f25589e405da",
	"gorm/audit=true/drafts=true/user/user_sdm_schema.sql":         "ff1e78348c8f63b0fbe829157b05272e3e8756a7d4e98ad7c85fc61f43cc0bf9",
	"gorm/audit=true/drafts=false/invoice/invoice_sdm_model.go":    "d21eca18a9132b0890db49ea3ce3ea316fde715ad5b7c1c38e306d46d8b0554f",
	"gorm/audit=true/drafts=false/invoice/invoice_sdm_repo.go":     "fd52515b5d993984d512adf907a40ab036855a04acbf5ac4a1f5c9603f8cfa32",
	"gorm/audit=true/drafts=false/invoice/invoice_sdm_schema.sql":  "bd659b195642166d852befe22b199975433c4f88dcf97a7a2798bb670a290d57",
	"gorm/audit=true/drafts=false/invoice/sdm_helpers.go":          "07a188a4b1c09f94979a74217d037b88bbe28d8de113880ea2daac4f832ef1bb",
	"gorm/audit=true/drafts=false/ledger/ledger_sdm_model.go":      "6fb187d1a9634c237ab50543d8654043a716f8e5ee8707fc9c70dcc87ba6beb0",
	"gorm/audit=true/drafts=false/ledger/ledger_sdm_repo.go":       "18075ad01ea0eb7e70730dd85313657978bd1e160c338136f67af4801c626c4a",
	"gorm/audit=true/drafts=false/ledger/ledger_sdm_schema.sql":    "5dce63975f6c45d2e55dc06b8d9249251501e20a23347dc7ce60fc259e6c78bb",
	"gorm/audit=true/drafts=false/ledger/sdm_helpers.go":           "3aa003ddf624405dd008ca37098c2fe8a230508f1e7adac8975555c953361bbc",
	"gorm/audit=true/drafts=false/user/sdm_helpers.go":             "c8d5400cd7178a22312bfd18ab52bf4c545de651e953b7c7cfdf4ebcc9a4ab30",
	"gorm/audit=true/drafts=false/user/user_sdm_model.go":          "a303065906fdafbe0c5f9ea1e61bcb5691b9c820c944524af886066d2827b202",
	"gorm/audit=true/drafts=false/user/user_sdm_repo.go":           "6b3275b1399bbd8e795d7d8d6b863f0bbf65a69af469f308fa5e9f6b7480b793",
	"gorm/audit=true/drafts=false/user/user_sdm_schema.sql":        "67e58bc14f904e1d97bbfbeb8d60538b5381f008641edcef58194e0611e16194",
	"gorm/audit=false/drafts=true/invoice/invoice_sdm_model.go":    "98408a7b56492f64300ba15114094c9e41a4c4ff97841beae864f2b6a9c2ce92",
	"gorm/audit=false/drafts=true/invoice/invoice_sdm_repo.go":     "67715a5cbe04d38988b7db21c41bfcb734c24aeb1458c9bbd9b630ca9684e03a",
	"gorm/audit=false/drafts=true/invoice/invoice_sdm_schema.sql":  "ec536cd4bca707b782bf2518b6dd02e175bb20047c02df8077644b3f04a1d561",
	"gorm/audit=false/drafts=true/invoice/sdm_helpers.go":          "403e45826a82c83ae1f39ca3e427793f674cb1063b658c980db3e96ab2c9a20b",
	"gorm/audit=false/drafts=true/ledger/ledger_sdm_model.go":      "13d806281c539a5dcb0a5d310efe7bd21196acdfe47bc3b9a79982533d81f743",
	"gorm/audit=false/drafts=true/ledger/ledger_sdm_repo.go":       "66f265bc8c9f3092dc5d6a5b3e0ac955da3f842f35cb2ecdfef749860a50957f",
	"gorm/audit=false/drafts=true/ledger/ledger_sdm_schema.sql":    "971025a8289bb5d0871fb808f5a1cbcf4663f28c4a124a980afb99bc16069636",
	"gorm/audit=false/drafts=true/ledger/sdm_helpers.go":           "a024809458df89aeee062b347ea9c620953d748985e5d849a4f670728b01b96f",
	"gorm/audit=false/drafts=true/user/sdm_helpers.go":             "2258522eb611a5309deab2950df60c2026f83318735c0f941475a3c2832fece2",
	"gorm/audit=false/drafts=true/user/user_sdm_model.go":          "e2ba1b4d210571c065b38851204713038e3ad6ba9a3e4ded16516a14e01d4c8a",
	"gorm/audit=false/drafts=true/user/user_sdm_repo.go":           "690cb22ab93a96bf1825ffba42f262e6031071136d8a12d516e9643ea8b08b51",
	"gorm/audit=false/drafts=true/user/user_sdm_schema.sql":        "4dcc2270b93f837cf7717e5e74e7357f966ed0287359efd953108017abb52508",
	"gorm/audit=false/drafts=false/invoice/invoice_sdm_model.go":   "46a0d34aa368b9126dda368638b105f88b986111f97d8e94070e291e4f9c421d",
	"gorm/audit=false/drafts=false/invoice/invoice_sdm_repo.go":    "65307059d465edf2fa4c3bd59a5dcd19c7edca359dcd0b9e9bb258687dfe0605",
	"gorm/audit=false/drafts=false/invoice/invoice_sdm_schema.sql": "761bebf05b82f7881fcb8308be24576fe529d683aec8f59c40cbc7a8f76bcae6",
	"gorm/audit=false/drafts=false/invoice/sdm_helpers.go":         "07a188a4b1c09f94979a74217d037b88bbe28d8de113880ea2daac4f832ef1bb",
	"gorm/audit=false/drafts=false/ledger/ledger_sdm_model.go":     "6fb187d1a9634c237ab50543d8654043a716f8e5ee8707fc9c70dcc87ba6beb0",
	"gorm/audit=false/drafts=false/ledger/ledger_sdm_repo.go":      "18075ad01ea0eb7e70730dd85313657978bd1e160c338136f67af4801c626c4a",
	"gorm/audit=false/drafts=false/ledger/ledger_sdm_schema.sql":   "5dce63975f6c45d2e55dc06b8d9249251501e20a23347dc7ce60fc259e6c78bb",
	"gorm/audit=false/drafts=false/ledger/sdm_helpers.go":          "3aa003ddf624405dd008ca37098c2fe8a230508f1e7adac8975555c953361bbc",
	"gorm/audit=false/drafts=false/user/sdm_helpers.go":            "c8d5400cd7178a22312bfd18ab52bf4c545de651e953b7c7cfdf4ebcc9a4ab30",
	"gorm/audit=false/drafts=false/user/user_sdm_model.go":         "5818855d42db0117f96894842f1322e9c3c1f701fc5adbcfb994cfd9bf36bfd3",
	"gorm/audit=false/drafts=false/user/user_sdm_repo.go":          "422560bc5384e77d83b06aeb65a1292216b8a69b08e488bb209a95b679e33326",
	"gorm/audit=false/drafts=false/user/user_sdm_schema.sql":       "fbc2209409f3f2cd732e25f1d504033c66b04c3cdcf195064e38e9d2ffe16557",
	"sqlc/audit=true/drafts=true/invoice/invoice_sdm_schema.sql":   "1a7b0fff43a23bccc7f41bd70c30ead04017a3635ce09a1261643b87c3993664",
	"sqlc/audit=true/drafts=true/ledger/ledger_sdm_schema.sql":     "971025a8289bb5d0871fb808f5a1cbcf4663f28c4a124a980afb99bc16069636",
	"sqlc/audit=true/drafts=true/user/user_sdm_schema.sql":         "ff1e78348c8f63b0fbe829157b05272e3e8756a7d4e98ad7c85fc61f43cc0bf9",
	"sqlc/audit=true/drafts=false/invoice/invoice_sdm_schema.sql":  "bd659b195642166d852befe22b199975433c4f88dcf97a7a2798bb670a290d57",
	"sqlc/audit=true/drafts=false/ledger/ledger_sdm_schema.sql":    "5dce63975f6c45d2e55dc06b8d9249251501e20a23347dc7ce60fc259e6c78bb",
	"sqlc/audit=true/drafts=false/user/user_sdm_schema.sql":        "67e58bc14f904e1d97bbfbeb8d60538b5381f008641edcef58194e0611e16194",
	"sqlc/audit=false/drafts=true/invoice/invoice_sdm_schema.sql":  "ec536cd4bca707b782bf2518b6dd02e175bb20047c02df8077644b3f04a1d561",
	"sqlc/audit=false/drafts=true/ledger/ledger_sdm_schema.sql":    "971025a8289bb5d0871fb808f5a1cbcf4663f28c4a124a980afb99bc16069636",
	"sqlc/audit=false/drafts=true/user/user_sdm_schema.sql":        "4dcc2270b93f837cf7717e5e74e7357f966ed0287359efd953108017abb52508",
	"sqlc/audit=false/drafts=false/invoice/invoice_sdm_schema.sql": "761bebf05b82f7881fcb8308be24576fe529d683aec8f59c40cbc7a8f76bcae6",
	"sqlc/audit=false/drafts=false/ledger/ledger_sdm_schema.sql":   "5dce63975f6c45d2e55dc06b8d9249251501e20a23347dc7ce60fc259e6c78bb",
	"sqlc/audit=false/drafts=false/user/user_sdm_schema.sql":       "fbc2209409f3f2cd732e25f1d504033c66b04c3cdcf195064e38e9d2ffe16557",
}

func goldenKey(engine string, opts Options, name string) string {
	return fmt.Sprintf("%s/audit=%t/drafts=%t/%s", engine, opts.CreateAuditTables, opts.ChainDrafts, name)
}

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func goldenCombos() []Options {
	var out []Options
	for _, audit := range []bool{true, false} {
		for _, drafts := range []bool{true, false} {
			out = append(out, Options{CreateAuditTables: audit, ChainDrafts: drafts})
		}
	}
	return out
}

func checkGolden(t *testing.T, engine string, keep func(name string) bool) {
	t.Helper()
	dump := os.Getenv("SDM_DUMP_GOLDEN") != ""
	for _, opts := range goldenCombos() {
		opts.Engine = engine
		if engine == EngineSqlc {
			opts.SqlcImport = "example.com/app/sdmdb"
		}
		gen := newTestPlugin(t, fixtureSources(), []string{"user/user.proto", "invoice/invoice.proto", "ledger/ledger.proto"})
		files := generateAll(t, gen, opts)
		var names []string
		for n := range files {
			if keep(n) {
				names = append(names, n)
			}
		}
		sort.Strings(names)
		if len(names) == 0 {
			t.Fatalf("no files selected for %s", engine)
		}
		for _, n := range names {
			key := goldenKey(engine, opts, n)
			got := sha(files[n])
			if dump {
				fmt.Printf("\t%q: %q,\n", key, got)
				continue
			}
			want, ok := goldenHashes[key]
			if !ok {
				t.Errorf("no golden hash for %s", key)
			} else if got != want {
				t.Errorf("%s changed: got %s want %s", key, got, want)
			}
		}
	}
}

func TestGormOutputUnchanged(t *testing.T) {
	checkGolden(t, EngineGorm, func(string) bool { return true })
}

func TestSchemaFileUnchanged(t *testing.T) {
	checkGolden(t, EngineSqlc, func(n string) bool { return strings.HasSuffix(n, "_sdm_schema.sql") })
}
