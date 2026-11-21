// Package typedtest exercises the artifacts the sdm pipeline produces for
// storage: typed-versioned against a real Postgres.
//
//	registry/registry.proto
//	  -> sql/migrations      (applied here)
//	  -> sql/query -> sqlc -> sdmdb
//	  -> registry.OrganisationRepo / InvoiceRepo / ReminderRepo
//
// The point is the state machine: who may set which status, what applying a
// version does to the one it replaces, and what happens when two changes race.
// None of that can be checked by reading the generated code, because most of
// it lives in triggers.
//
// Usage:
//
//	DATABASE_URL=postgres://... go test ./typed/typedtest/...
//
// `make -C typed test` starts a throwaway Postgres and sets DATABASE_URL.
// Without DATABASE_URL every test here skips.
package typedtest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/kapow-tech/sdm/exp/typed/registry"
	"github.com/kapow-tech/sdm/pkg/sdm"
)

// pool is the shared connection pool, and queries counts every statement that
// crossed it since the last reset — which is how the Apply statement budget is
// checked.
var (
	pool    *pgxpool.Pool
	queries atomic.Int64
)

// countingTracer counts the statements pgx sends, Begin and Commit included:
// they are ordinary Exec calls on the connection.
type countingTracer struct{}

func (countingTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	queries.Add(1)
	return ctx
}

func (countingTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestMain(m *testing.M) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		fmt.Fprintln(os.Stderr, "typedtest: set DATABASE_URL (or run `make -C typed test`); skipping")
		os.Exit(0)
	}
	ctx := context.Background()

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		fmt.Fprintf(os.Stderr, "typedtest: %v\n", err)
		os.Exit(1)
	}
	cfg.ConnConfig.Tracer = countingTracer{}
	// One connection: a statement budget is only meaningful against a single
	// session, and the row locks the state machine takes are easier to reason
	// about when the tests do not accidentally hold two.
	cfg.MaxConns = 4

	pool, err = pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "typedtest: %v\n", err)
		os.Exit(1)
	}
	defer pool.Close()

	if err := applyMigrations(ctx, pool); err != nil {
		fmt.Fprintf(os.Stderr, "typedtest: applying migrations: %v\n", err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// applyMigrations runs the Up section of every generated goose migration that
// has not been applied to this database yet, in order. The migrations are what
// sqlc reads as its schema, so applying them rather than the schema file keeps
// the test on the same definition the bindings were generated from.
//
// It keeps its own record of what it applied, the way goose keeps
// goose_db_version: the first migration creates its objects with IF NOT
// EXISTS, but a later one that alters them does not and cannot, so running the
// tests twice against a database that was not dropped in between would fail on
// the second pass without this.
//
// Each Up section is sent as one statement string over the simple protocol:
// the sections hold several statements and $$-quoted plpgsql bodies, which
// pgx's extended protocol will not take.
func applyMigrations(ctx context.Context, pool *pgxpool.Pool) error {
	if _, err := pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS sdm_test_migrations (
		  name       TEXT PRIMARY KEY,
		  applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`); err != nil {
		return fmt.Errorf("creating the migration record: %w", err)
	}
	applied := map[string]bool{}
	rows, err := pool.Query(ctx, `SELECT name FROM sdm_test_migrations`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		applied[name] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	dir := filepath.Join("..", "sql", "migrations")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		return fmt.Errorf("no migrations in %s: run `make -C typed generate`", dir)
	}
	for _, name := range names {
		if applied[name] {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		up, _, found := strings.Cut(string(data), "-- +goose Down")
		if !found {
			return fmt.Errorf("%s: no -- +goose Down marker", name)
		}
		if _, err := pool.Exec(ctx, up); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO sdm_test_migrations (name) VALUES ($1)`, name); err != nil {
			return fmt.Errorf("recording %s: %w", name, err)
		}
	}
	return nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Fixtures
// ─────────────────────────────────────────────────────────────────────────────

// ids keeps the objects of one test apart from every other test's: the tests
// share a database and all of them write. runTag keeps them apart from an
// earlier run's as well, so a second `go test` against a database that was not
// dropped in between does not collide with what the first one left.
var (
	ids    atomic.Int64
	runTag = strconv.FormatInt(time.Now().UnixNano(), 36)
)

func uniqueID(prefix string) string {
	return fmt.Sprintf("%s-%s-%d", prefix, runTag, ids.Add(1))
}

// ctxActor is a context naming who is acting, which is where Propose and
// SetStatus read proposed_by and the action's actor from.
func ctxActor(t *testing.T, actor, org string) context.Context {
	t.Helper()
	return sdm.CtxWithActorOrg(sdm.CtxWithActor(context.Background(), actor), org)
}

// newOrg proposes, approves and applies one Organisation, and returns its id
// at version 1. Several tests need an Organisation to point a foreign key at.
func newOrg(t *testing.T) string {
	t.Helper()
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewOrganisationRepo(pool)
	id := uniqueID("org")
	m := &registry.Organisation{OrgId: id, Name: uniqueID("Name"), Country: "IN", Active: true}
	v, err := repo.Propose(ctx, m, 0, sdm.StatusDraft)
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	mustSetStatus(t, ctx, repo, id, v, sdm.StatusInApproval)
	mustSetStatus(t, ctx, repo, id, v, sdm.StatusApproved)
	if err := repo.Apply(ctx, id, v); err != nil {
		t.Fatalf("apply: %v", err)
	}
	return id
}

func mustSetStatus(t *testing.T, ctx context.Context, repo *registry.OrganisationRepo, id string, v int32, s sdm.ProposalStatus) {
	t.Helper()
	if err := repo.SetStatus(ctx, id, v, s, sdm.Action{Remark: "ok"}); err != nil {
		t.Fatalf("set status %s: %v", s, err)
	}
}

// sampleInvoice is an Invoice with every field type the generator treats
// differently set to something distinguishable, so a round trip proves each
// one recovers the value it was given.
//
// Metadata is written in the form Postgres renders JSONB in — key, colon,
// space — so the round-trip assertions can compare the message byte for byte.
// TestJSONNormalised covers what happens to a document that is not in that
// form already.
func sampleInvoice(id, orgID string) *registry.Invoice {
	note := "first draft"
	settled := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	return &registry.Invoice{
		InvoiceId: id,
		SellerGst: "27AAAAA0000A1Z5",
		BuyerName: "Bob Buyer",
		OrgId:     orgID,
		Amount:    "123456789012345678901234567890",
		Currency:  "INR",
		LineCount: 3,
		Note:      &note,
		Disputed:  false,
		DocHash:   []byte{0x00, 0xff, 0x10},
		IssuedAt:  mustTimestamp(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
		SettledAt: mustTimestamp(settled),
		Tags:      []string{"urgent", "export"},
		Kind:      registry.Invoice_GOODS,
		Total:     &registry.Money{Amount: "100", Currency: "INR"},
		Lines:     []*registry.Money{{Amount: "60", Currency: "INR"}, {Amount: "40", Currency: "INR"}},
		Metadata:  `{"channel": "api"}`,
	}
}

// mustTimestamp is timestamppb.New, named so the fixtures read as data.
func mustTimestamp(t time.Time) *timestamppb.Timestamp { return timestamppb.New(t) }

// lastTxHash is the transaction that finished a version: the last entry of its
// trail, which is what the current row carries. An empty trail has none.
func lastTxHash(hashes [][]byte) []byte {
	if len(hashes) == 0 {
		return nil
	}
	return hashes[len(hashes)-1]
}

// hexes renders a transaction trail for a failure message.
func hexes(hashes [][]byte) string {
	parts := make([]string, 0, len(hashes))
	for _, h := range hashes {
		parts = append(parts, fmt.Sprintf("%x", h))
	}
	return "[" + strings.Join(parts, " ") + "]"
}

// containsCode reports whether err is a Postgres error with this SQLSTATE.
// The tests that write behind the repo's back check the code rather than the
// sentinel, because nothing translated the error for them.
func containsCode(err error, code string) bool {
	var pg *pgconn.PgError
	if !errors.As(err, &pg) {
		return false
	}
	return pg.Code == code
}
