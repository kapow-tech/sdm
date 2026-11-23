package typedtest

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/proto"

	"github.com/kapow-tech/sdm/exp/typed/registry"
	"github.com/kapow-tech/sdm/pkg/sdm"
)

// Two organisations, two databases. Every other test here plays both sides in
// one database and tells them apart by whether the private row is present,
// which is enough for the mechanics; this one gives each organisation its own
// Postgres database with the same generated schema, feeds the same chain
// events to both, and compares what they end up holding.
//
// What has to come out identical is the shared half: the same version numbers,
// the same statuses, the same periods, the same transaction trails and the
// same decision trails. What has to differ is the private tier — only the
// organisation that proposed a version holds its values — and the provenance
// columns, which record where each organisation learned about a version:
// source is USER where it was proposed and CHAIN where it arrived, and the
// proposer columns are only filled in by a proposal made here.

// twoOrgExcluded are the history columns the two organisations are *not*
// expected to agree on: the private tier, and the provenance of the row.
var twoOrgExcluded = []string{
	"seller_gst", "buyer_name", // the private tier
	"source", "proposed_by", "proposed_by_org", "proposed_at", // where this org got it
}

// secondDatabase creates a fresh database next to the one under test, applies
// the same migrations to it, and returns a pool for it.
func secondDatabase(t *testing.T, name string) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()

	// CREATE DATABASE cannot run inside a transaction, which is why this goes
	// through the pool's autocommit Exec rather than a tx. FORCE closes any
	// connection an earlier interrupted run left behind.
	if _, err := pool.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)"); err != nil {
		t.Fatalf("dropping %s: %v", name, err)
	}
	if _, err := pool.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("creating %s: %v", name, err)
	}

	cfg, err := pgxpool.ParseConfig(os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Database = name
	cfg.MaxConns = 2
	other, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connecting to %s: %v", name, err)
	}
	if err := applyMigrations(ctx, other); err != nil {
		other.Close()
		t.Fatalf("migrating %s: %v", name, err)
	}
	t.Cleanup(func() {
		other.Close()
		if _, err := pool.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)"); err != nil {
			t.Logf("dropping %s: %v", name, err)
		}
	})
	return other
}

// rowText renders the named rows of one table as one text line each, through
// Postgres's own row rendering, so every column is compared and a column
// added later is compared without anyone remembering to add it here. The
// excluded columns are left out by name.
func rowText(t *testing.T, db *pgxpool.Pool, table, key, id string, exclude []string) []string {
	t.Helper()
	ctx := context.Background()
	if exclude == nil {
		// = ANY(NULL) is NULL, not false, so an empty exclusion list has to
		// be an empty array rather than a nil one.
		exclude = []string{}
	}
	var cols string
	if err := db.QueryRow(ctx, `
		SELECT string_agg(column_name, ', ' ORDER BY ordinal_position)
		  FROM information_schema.columns
		 WHERE table_schema = 'public' AND table_name = $1
		   AND NOT (column_name = ANY($2))`, table, exclude).Scan(&cols); err != nil {
		t.Fatalf("reading the columns of %s: %v", table, err)
	}
	order := "1"
	if strings.HasSuffix(table, "_history") {
		order = "version"
	}
	rows, err := db.Query(ctx,
		"SELECT ROW("+cols+")::text FROM "+table+" WHERE "+key+" = $1 ORDER BY "+order, id)
	if err != nil {
		t.Fatalf("reading %s: %v", table, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		out = append(out, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func countIn(t *testing.T, db *pgxpool.Pool, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// TestTwoOrganisationsTwoDatabases walks one object's whole life through two
// organisations' gateways and compares the two databases afterwards.
func TestTwoOrganisationsTwoDatabases(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	dbB := secondDatabase(t, "sdmtyped_org_b")

	a := registry.NewInvoiceRepo(pool)
	b := registry.NewInvoiceRepo(dbB)
	orgsA := registry.NewOrganisationRepo(pool)
	orgsB := registry.NewOrganisationRepo(dbB)

	// The Organisation the Invoice points at has to exist in both: a foreign
	// key is a foreign key in every organisation's own database.
	orgID := uniqueID("org")
	org := &registry.Organisation{OrgId: orgID, Name: uniqueID("Name"), Country: "IN", Active: true}
	at := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
	on := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	for _, repo := range []*registry.OrganisationRepo{orgsA, orgsB} {
		if err := repo.RecordFromChain(ctx, org, 1, 0, sdm.StatusApproved, []byte{0xa0},
			sdm.Action{Actor: "alice", ActorOrg: "acme", Decision: "APPROVED", At: at},
			sdm.ApplyIfApproved(), sdm.WithEffectiveDate(on)); err != nil {
			t.Fatalf("seeding the organisation: %v", err)
		}
	}

	id := uniqueID("inv")
	m := sampleInvoice(id, orgID)

	// ── v1: A proposes it, the chain approves it, both apply ───────────────
	// A holds the private values because it is the one making the change. B
	// records the same steps and holds none: the events carry the shared tier
	// and there is nothing else for them to carry.
	v1, err := a.Propose(ctx, m, 0, sdm.StatusDraft)
	if err != nil {
		t.Fatalf("A proposes v1: %v", err)
	}
	if v1 != 1 {
		t.Fatalf("A allocated v%d for a new object", v1)
	}
	steps := []struct {
		status sdm.ProposalStatus
		tx     []byte
		who    string
		org    string
	}{
		{sdm.StatusInApproval, []byte{0xa1}, "alice", "acme"},
		{sdm.StatusApproved, []byte{0xa2}, "bob", "globex"},
	}
	for _, s := range steps {
		// The same event, with the same timestamp, to both appliers: an
		// action is part of what the organisations have to agree on, so it
		// cannot be stamped with each one's own clock.
		action := sdm.Action{Actor: s.who, ActorOrg: s.org, Decision: string(s.status), At: at}
		for name, repo := range map[string]*registry.InvoiceRepo{"A": a, "B": b} {
			if err := repo.RecordFromChain(ctx, m, 1, 0, s.status, s.tx, action); err != nil {
				t.Fatalf("%s records %s: %v", name, s.status, err)
			}
		}
	}
	for name, repo := range map[string]*registry.InvoiceRepo{"A": a, "B": b} {
		if err := repo.Apply(ctx, id, 1, sdm.WithEffectiveDate(on)); err != nil {
			t.Fatalf("%s applies v1: %v", name, err)
		}
	}

	// ── v2: A proposes a change, the chain rejects it ──────────────────────
	m2 := proto.Clone(m).(*registry.Invoice)
	m2.LineCount = 77
	v2, err := a.Propose(ctx, m2, 1, sdm.StatusDraft)
	if err != nil {
		t.Fatalf("A proposes v2: %v", err)
	}
	for _, s := range []struct {
		status sdm.ProposalStatus
		tx     []byte
	}{
		{sdm.StatusInApproval, []byte{0xb1}},
		{sdm.StatusRejected, []byte{0xb2}},
	} {
		action := sdm.Action{Actor: "bob", ActorOrg: "globex", Decision: string(s.status), At: at}
		for name, repo := range map[string]*registry.InvoiceRepo{"A": a, "B": b} {
			if err := repo.RecordFromChain(ctx, m2, v2, 1, s.status, s.tx, action); err != nil {
				t.Fatalf("%s records %s on v%d: %v", name, s.status, v2, err)
			}
		}
	}

	// ── v3: a draft of A's that never leaves it ────────────────────────────
	m3 := proto.Clone(m).(*registry.Invoice)
	m3.LineCount = 88
	v3, err := a.Propose(ctx, m3, 1, sdm.StatusDraft)
	if err != nil {
		t.Fatalf("A proposes v3: %v", err)
	}

	// ── What B holds ───────────────────────────────────────────────────────
	if n := countIn(t, dbB, `SELECT count(*) FROM invoices_private WHERE invoice_id = $1`, id); n != 0 {
		t.Errorf("B holds %d private row(s) for an object it did not propose", n)
	}
	if n := countIn(t, dbB, `SELECT count(*) FROM invoices_history
		 WHERE invoice_id = $1 AND (seller_gst IS NOT NULL OR buyer_name IS NOT NULL)`, id); n != 0 {
		t.Errorf("B holds private values in %d history row(s)", n)
	}
	// A does, for the versions it proposed.
	if n := countIn(t, pool, `SELECT count(*) FROM invoices_private WHERE invoice_id = $1`, id); n != 1 {
		t.Errorf("A holds %d private row(s), want 1", n)
	}
	if n := countIn(t, pool, `SELECT count(*) FROM invoices_history
		 WHERE invoice_id = $1 AND seller_gst IS NOT NULL`, id); n != 3 {
		t.Errorf("A holds private values in %d history row(s), want 3", n)
	}

	// A's draft is A's alone: the one status that never goes on chain.
	if n := countIn(t, dbB, `SELECT count(*) FROM invoices_history WHERE invoice_id = $1`, id); n != 2 {
		t.Errorf("B holds %d versions, want 2 — v%d is a draft of A's", n, v3)
	}
	if n := countIn(t, dbB, `SELECT count(*) FROM invoices_history
		 WHERE invoice_id = $1 AND status = 'DRAFT'`, id); n != 0 {
		t.Errorf("B holds %d draft(s)", n)
	}
	if n := countIn(t, pool, `SELECT count(*) FROM invoices_history WHERE invoice_id = $1`, id); n != 3 {
		t.Errorf("A holds %d versions, want 3", n)
	}

	// ── What the two agree on ──────────────────────────────────────────────
	// Every history column except the private tier and the provenance, for
	// the versions both of them have: identical, row for row.
	histA := rowText(t, pool, "invoices_history", "invoice_id", id, twoOrgExcluded)
	histB := rowText(t, dbB, "invoices_history", "invoice_id", id, twoOrgExcluded)
	if len(histA) != 3 || len(histB) != 2 {
		t.Fatalf("A has %d versions and B has %d, want 3 and 2", len(histA), len(histB))
	}
	for i := range histB {
		if histA[i] != histB[i] {
			t.Errorf("version %d differs between the organisations:\n  A %s\n  B %s", i+1, histA[i], histB[i])
		}
	}

	// And the shared current table, which has no private columns at all.
	curA := rowText(t, pool, "invoices", "invoice_id", id, nil)
	curB := rowText(t, dbB, "invoices", "invoice_id", id, nil)
	if len(curA) != 1 || len(curB) != 1 {
		t.Fatalf("A has %d current rows and B has %d, want 1 each", len(curA), len(curB))
	}
	if curA[0] != curB[0] {
		t.Errorf("the current rows differ:\n  A %s\n  B %s", curA[0], curB[0])
	}

	// The provenance is what they are allowed to disagree about, and they do:
	// A proposed v1, B first heard of it from the chain.
	var srcA, srcB string
	if err := pool.QueryRow(ctx, `SELECT source FROM invoices_history WHERE invoice_id = $1 AND version = 1`, id).Scan(&srcA); err != nil {
		t.Fatal(err)
	}
	if err := dbB.QueryRow(ctx, `SELECT source FROM invoices_history WHERE invoice_id = $1 AND version = 1`, id).Scan(&srcB); err != nil {
		t.Fatal(err)
	}
	if srcA != "USER" || srcB != "CHAIN" {
		t.Errorf("source: A %q, B %q; want USER and CHAIN", srcA, srcB)
	}

	// Read back through the repos as well, so the comparison is not only at
	// the SQL level: the shared values and the bookkeeping match, and the
	// private fields come back zero in B.
	gotA, err := a.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	gotB, err := b.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if gotA.Version != gotB.Version || string(gotA.TxHash) != string(gotB.TxHash) {
		t.Errorf("A is at v%d (tx %x), B at v%d (tx %x)", gotA.Version, gotA.TxHash, gotB.Version, gotB.TxHash)
	}
	if gotA.Invoice.LineCount != gotB.Invoice.LineCount {
		t.Errorf("line_count: A %d, B %d", gotA.Invoice.LineCount, gotB.Invoice.LineCount)
	}
	if gotA.Invoice.SellerGst == "" {
		t.Error("A lost the private values of the version it proposed")
	}
	if gotB.Invoice.SellerGst != "" || gotB.Invoice.BuyerName != "" {
		t.Errorf("B returned private values %q/%q", gotB.Invoice.SellerGst, gotB.Invoice.BuyerName)
	}

	// Both organisations agree about the decision trail of the rejected
	// version, which is the part a dispute would turn on.
	verA, err := a.GetVersion(ctx, id, v2)
	if err != nil {
		t.Fatal(err)
	}
	verB, err := b.GetVersion(ctx, id, v2)
	if err != nil {
		t.Fatal(err)
	}
	if verA.Status != sdm.StatusRejected || verB.Status != sdm.StatusRejected {
		t.Errorf("v%d: A %s, B %s; want REJECTED in both", v2, verA.Status, verB.Status)
	}
	if hexes(verA.TxHashes) != hexes(verB.TxHashes) {
		t.Errorf("v%d tx_hashes: A %s, B %s", v2, hexes(verA.TxHashes), hexes(verB.TxHashes))
	}
	if len(verA.Actions) != len(verB.Actions) {
		t.Errorf("v%d actions: A %d, B %d", v2, len(verA.Actions), len(verB.Actions))
	}
}
