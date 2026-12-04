// Command draftdemo exercises the chain-drafts configuration of the sdm sqlc
// pipeline against a real Postgres. Where cmd/demo covers type round-tripping,
// this covers the state machine: a staged edit is invisible to the committed
// view, visible through the overlay, and either promoted by CommitChain or
// discarded by DropChain — with the partial unique index refusing a second
// pending draft in the meantime.
//
// Usage:
//
//	DATABASE_URL=postgres://... go run ./drafts/cmd/draftdemo
//
// `make demo` runs it after cmd/demo, against the same database.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kapow-tech/sdm/exp/drafts/ledger"
	"github.com/kapow-tech/sdm/pkg/sdm"
)

type checks struct {
	passed int
	failed []string
}

func (c *checks) ok(name string, cond bool, detail ...any) {
	if cond {
		c.passed++
		fmt.Printf("  ok   %s\n", name)
		return
	}
	msg := name
	if len(detail) > 0 {
		msg = fmt.Sprintf("%s — %v", name, fmt.Sprint(detail...))
	}
	c.failed = append(c.failed, msg)
	fmt.Printf("  FAIL %s\n", msg)
}

func (c *checks) eq(name string, got, want any) {
	c.ok(name, fmt.Sprint(got) == fmt.Sprint(want), fmt.Sprintf("got %v, want %v", got, want))
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "draftdemo failed: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	ctx := context.Background()

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return errors.New("set DATABASE_URL (or use `make demo`, which starts one)")
	}

	if err := applySchema(ctx, dsn, filepath.Join("drafts", "sql", "schema")); err != nil {
		return fmt.Errorf("applying generated schema: %w", err)
	}
	fmt.Println("applied generated chain-drafts schema")

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()

	ctx = sdm.CtxWithActor(ctx, "draftdemo@kapow.tech")

	c := &checks{}
	if err := exerciseAccount(ctx, pool, c); err != nil {
		return fmt.Errorf("account: %w", err)
	}
	if err := exerciseEntry(ctx, pool, c); err != nil {
		return fmt.Errorf("entry: %w", err)
	}

	fmt.Printf("\n%d checks passed", c.passed)
	if len(c.failed) > 0 {
		fmt.Printf(", %d FAILED:\n", len(c.failed))
		for _, f := range c.failed {
			fmt.Printf("  - %s\n", f)
		}
		return errors.New("assertions failed")
	}
	fmt.Println(", none failed")
	return nil
}

// applySchema runs every .sql file in dir over the simple protocol — the files
// hold several statements each and `$$`-quoted function bodies.
func applySchema(ctx context.Context, dsn, dir string) error {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return err
	}
	cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol

	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)

	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && filepath.Ext(e.Name()) == ".sql" {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)

	for _, name := range names {
		body, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		if _, err := conn.Exec(ctx, string(body)); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}

// ── Account: PII-backed, draft/commit on the chain fields ───────────────────

func exerciseAccount(ctx context.Context, pool *pgxpool.Pool, c *checks) error {
	fmt.Println("\nAccount — PII-backed, chain-drafts on")
	repo := ledger.NewAccountRepo(pool)

	acct := &ledger.Account{
		Id:           "acc_001",
		Holder:       "Grace Hopper",
		Status:       "OPEN",
		BalanceMinor: 100000,
	}

	// Create writes the PII row and stages the chain fields as DRAFTED.
	if err := repo.Create(ctx, acct); err != nil {
		return err
	}
	c.ok("Create inserts PII and stages drafts", true)

	// The committed view therefore shows the PII columns but no chain values.
	committed, err := repo.Fetch(ctx, acct.Id, false)
	if err != nil {
		return err
	}
	c.eq("committed view has the PII column", committed.Holder.String, acct.Holder)
	c.ok("committed view has no chain value yet", !committed.Status.Valid, committed.Status)
	c.ok("committed view flags the pending draft", committed.HasPendingDrafts)

	// The overlay shows them.
	overlay, err := repo.Fetch(ctx, acct.Id, true)
	if err != nil {
		return err
	}
	c.eq("overlay view shows the staged value", overlay.Status.String, acct.Status)
	c.ok("overlay view flags the pending draft too", overlay.HasPendingDrafts)

	// A second draft while one is pending is refused by the partial unique index.
	acct.Status = "FROZEN"
	err = repo.DraftChain(ctx, acct)
	c.ok("a second pending draft returns ErrPendingDraftExists",
		errors.Is(err, ledger.ErrPendingDraftExists), err)

	// Dropping clears the pending edit; the committed view is untouched.
	if err := repo.DropChain(ctx, acct.Id); err != nil {
		return err
	}
	committed, err = repo.Fetch(ctx, acct.Id, false)
	if err != nil {
		return err
	}
	c.ok("after DropChain nothing is pending", !committed.HasPendingDrafts)
	c.ok("dropped values never reach the committed view", !committed.Status.Valid, committed.Status)

	overlay, err = repo.Fetch(ctx, acct.Id, true)
	if err != nil {
		return err
	}
	c.ok("dropped values are hidden from the overlay as well", !overlay.Status.Valid, overlay.Status)

	// Stage again and commit, with a tx hash.
	acct.Status = "OPEN"
	acct.BalanceMinor = 250000
	if err := repo.DraftChain(ctx, acct); err != nil {
		return err
	}
	if err := repo.CommitChain(ctx, acct.Id, "0xfeedface"); err != nil {
		return err
	}

	committed, err = repo.Fetch(ctx, acct.Id, false)
	if err != nil {
		return err
	}
	c.ok("after CommitChain nothing is pending", !committed.HasPendingDrafts)
	c.eq("committed view now shows the value", committed.Status.String, "OPEN")
	c.eq("CommitChain stamped the tx hash", committed.TxHash.String, "0xfeedface")

	got, err := ledger.AccountFromView(committed)
	if err != nil {
		return err
	}
	c.eq("round trip: holder (PII)", got.Holder, acct.Holder)
	c.eq("round trip: status (committed chain)", got.Status, acct.Status)
	c.eq("round trip: balance_minor (chain int)", got.BalanceMinor, acct.BalanceMinor)

	// CommitChain and DropChain are both no-ops with nothing pending.
	if err := repo.CommitChain(ctx, acct.Id, ""); err != nil {
		return err
	}
	if err := repo.DropChain(ctx, acct.Id); err != nil {
		return err
	}
	c.ok("CommitChain and DropChain are idempotent", true)

	// Update is strict: a missing record must not be inserted.
	err = repo.Update(ctx, &ledger.Account{Id: "acc_missing", Holder: "nobody", Status: "OPEN"})
	c.ok("Update on a missing record reports pgx.ErrNoRows", errors.Is(err, pgx.ErrNoRows), err)

	// ChangeLog carries every status, drops included.
	log, err := repo.ChangeLog(ctx, acct.Id)
	if err != nil {
		return err
	}
	c.ok("ChangeLog keeps dropped versions as history", len(log["status"]) >= 2,
		fmt.Sprintf("%d versions", len(log["status"])))

	return nil
}

// ── Entry: chain-only, DraftChain is the write path ─────────────────────────

func exerciseEntry(ctx context.Context, pool *pgxpool.Pool, c *checks) error {
	fmt.Println("\nEntry — chain-only, chain-drafts on")
	repo := ledger.NewEntryRepo(pool)

	entry := &ledger.Entry{
		EntryRef:    "ent_77",
		Memo:        "opening balance",
		AmountMinor: 100000,
	}

	if err := repo.DraftChain(ctx, entry); err != nil {
		return err
	}
	c.ok("DraftChain stages a chain-only record", true)

	// Exists is answered by committed rows, so a wholly drafted record does not
	// exist yet.
	exists, err := repo.Exists(ctx, entry.EntryRef)
	if err != nil {
		return err
	}
	c.ok("a wholly drafted record does not exist yet", !exists)

	// The committed view has no row at all: the key itself comes from the chain.
	_, err = repo.Fetch(ctx, entry.EntryRef, false)
	c.ok("committed view has no row for a drafted key", errors.Is(err, pgx.ErrNoRows), err)

	overlay, err := repo.Fetch(ctx, entry.EntryRef, true)
	if err != nil {
		return err
	}
	c.eq("overlay view shows the staged record", overlay.Memo.String, entry.Memo)

	if err := repo.CommitChain(ctx, entry.EntryRef, "0xabc123"); err != nil {
		return err
	}

	exists, err = repo.Exists(ctx, entry.EntryRef)
	if err != nil {
		return err
	}
	c.ok("after CommitChain the record exists", exists)

	committed, err := repo.Fetch(ctx, entry.EntryRef, false)
	if err != nil {
		return err
	}
	got, err := ledger.EntryFromView(committed)
	if err != nil {
		return err
	}
	c.eq("round trip: entry_ref (the chain key)", got.EntryRef, entry.EntryRef)
	c.eq("round trip: memo", got.Memo, entry.Memo)
	c.eq("round trip: amount_minor", got.AmountMinor, entry.AmountMinor)
	c.eq("CommitChain stamped the tx hash", committed.TxHash.String, "0xabc123")

	return nil
}
