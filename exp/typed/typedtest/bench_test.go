package typedtest

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/kapow-tech/sdm/exp/typed/registry"
	"github.com/kapow-tech/sdm/pkg/sdm"
)

// benchCount is how many Invoices the read measurements run against. The
// number comes from the consumer this layout was built for: 20k invoices,
// where the chain layout's list page took seconds.
const benchCount = 20000

// benchBudget is what a read of a typed table should cost. The chain layout
// answered the same three questions in 2–7 seconds, by rebuilding every object
// from its per-field rows; here each one is an index lookup.
const benchBudget = 5 * time.Millisecond

var (
	benchOnce  sync.Once
	benchOrgID string
	benchErr   error
)

// seedBench fills the Invoice tables with benchCount objects, each at version
// 1 and EFFECTIVE.
//
// It writes them in bulk rather than through the repo — one statement per
// table instead of four per object — but it goes through the real state
// machine all the same: the history rows are inserted APPROVED, and inserting
// the current rows is what the apply trigger promotes them on. So the rows the
// measurements read are rows the layout itself produced.
func seedBench(tb testing.TB) string {
	tb.Helper()
	benchOnce.Do(func() {
		ctx := context.Background()
		orgID := uniqueID("benchorg")
		repo := registry.NewOrganisationRepo(pool)
		actorCtx := sdm.CtxWithActor(ctx, "bench")
		m := &registry.Organisation{OrgId: orgID, Name: uniqueID("BenchOrg"), Country: "IN", Active: true}
		v, err := repo.Propose(actorCtx, m, 0, sdm.StatusInApproval)
		if err != nil {
			benchErr = fmt.Errorf("seeding the organisation: %w", err)
			return
		}
		if err := repo.SetStatus(actorCtx, orgID, v, sdm.StatusApproved, sdm.Action{}); err != nil {
			benchErr = err
			return
		}
		if err := repo.Apply(actorCtx, orgID, v); err != nil {
			benchErr = err
			return
		}

		prefix := uniqueID("bench")
		// issued_at spreads over benchCount minutes, so ordering by it is a
		// total order and a page of it is a real index scan.
		if _, err := pool.Exec(ctx, `
			INSERT INTO invoices_history (
			  invoice_id, version, base_version,
			  seller_gst, buyer_name, org_id, amount, currency, line_count,
			  note, disputed, doc_hash, issued_at, settled_at, tags, kind,
			  total, lines, metadata,
			  status, source, proposed_by, proposed_at
			)
			SELECT $1 || '-' || g, 1, NULL,
			  'GST' || $1 || '-' || g, 'Buyer ' || g, $2,
			  (g * 1000)::numeric(78,0), 'INR', g % 7,
			  NULL, false, decode(lpad(to_hex(g), 8, '0'), 'hex'),
			  TIMESTAMPTZ '2026-01-01 00:00:00Z' + (g * INTERVAL '1 minute'), NULL,
			  ARRAY['bench'], 'GOODS',
			  NULL, '[]'::jsonb, '{"seeded": true}'::jsonb,
			  'APPROVED', 'USER', 'bench', NOW()
			FROM generate_series(1, $3) g`, prefix, orgID, benchCount); err != nil {
			benchErr = fmt.Errorf("seeding history: %w", err)
			return
		}
		// Inserting the shared rows is what the apply trigger promotes the
		// versions on; the private rows then find the version already in
		// effect and only carry it.
		if _, err := pool.Exec(ctx, `
			INSERT INTO invoices (
			  invoice_id, org_id, amount, currency, line_count, note, disputed,
			  doc_hash, issued_at, settled_at, tags, kind, total, lines, metadata,
			  version, tx_hash, remark
			)
			SELECT h.invoice_id, h.org_id, h.amount, h.currency, h.line_count, h.note,
			  h.disputed, h.doc_hash, h.issued_at, h.settled_at, h.tags, h.kind,
			  h.total, h.lines, h.metadata, h.version,
			  h.tx_hashes[array_length(h.tx_hashes, 1)], h.remark
			FROM invoices_history h WHERE h.invoice_id LIKE $1 || '-%'`, prefix); err != nil {
			benchErr = fmt.Errorf("seeding the shared tier: %w", err)
			return
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO invoices_private (invoice_id, seller_gst, buyer_name, version)
			SELECT h.invoice_id, h.seller_gst, h.buyer_name, h.version
			FROM invoices_history h WHERE h.invoice_id LIKE $1 || '-%'`, prefix); err != nil {
			benchErr = fmt.Errorf("seeding the private tier: %w", err)
			return
		}
		if _, err := pool.Exec(ctx, "ANALYZE invoices, invoices_private, invoices_history"); err != nil {
			benchErr = err
			return
		}
		benchOrgID = prefix
	})
	if benchErr != nil {
		tb.Fatal(benchErr)
	}
	return benchOrgID
}

// benchReads are the three questions the chain layout was slow at. Each one is
// measured on its own, over the seeded 20k.
func benchReads(tb testing.TB, prefix string) []struct {
	name string
	run  func() error
} {
	ctx := context.Background()
	repo := registry.NewInvoiceRepo(pool)
	// A middling object, so a lookup is not answered by whatever happens to be
	// at the start or the end of the index.
	id := fmt.Sprintf("%s-%d", prefix, benchCount/2)
	gst := "GST" + id

	return []struct {
		name string
		run  func() error
	}{
		{"Get by primary key", func() error {
			_, err := repo.Get(ctx, id)
			return err
		}},
		{"list page sorted by an indexed timestamp", func() error {
			_, err := repo.List(ctx, registry.InvoiceFilter{},
				registry.InvoiceOrder{By: registry.InvoiceOrderByIssuedAt, Desc: true},
				sdm.Page{Limit: 50})
			return err
		}},
		{"lookup by a query_index column", func() error {
			rows, err := repo.List(ctx, registry.InvoiceFilter{SellerGst: &gst},
				registry.InvoiceOrder{}, sdm.Page{Limit: 10})
			if err != nil {
				return err
			}
			if len(rows) != 1 {
				return fmt.Errorf("got %d rows for %s, want 1", len(rows), gst)
			}
			return nil
		}},
	}
}

// TestReadBudget is the measurement that matters for this layout existing: the
// three reads the per-field chain layout answered in seconds, over the same
// 20k objects, each inside benchBudget.
//
// It reports the median of 100 runs. A median rather than a mean because a
// stray scheduling delay should not decide whether the layout works, and 100
// runs because the numbers are in the low milliseconds either way.
func TestReadBudget(t *testing.T) {
	prefix := seedBench(t)

	for _, tc := range benchReads(t, prefix) {
		t.Run(tc.name, func(t *testing.T) {
			const runs = 100
			// Warm up: the first call of each statement pays for its plan.
			for range 5 {
				if err := tc.run(); err != nil {
					t.Fatal(err)
				}
			}
			took := make([]time.Duration, 0, runs)
			for range runs {
				start := time.Now()
				if err := tc.run(); err != nil {
					t.Fatal(err)
				}
				took = append(took, time.Since(start))
			}
			sort.Slice(took, func(i, j int) bool { return took[i] < took[j] })
			median := took[len(took)/2]
			p95 := took[len(took)*95/100]
			t.Logf("%d objects: median %v, p95 %v, slowest %v", benchCount, median, p95, took[len(took)-1])
			if median > benchBudget {
				t.Errorf("median %v over the %v budget", median, benchBudget)
			}
		})
	}
}

// TestApplyStatementBudget counts the statements one Apply sends. Five is the
// budget: begin, the probe that decides what applying this version means, the
// write to each current table, commit — five for this entity, because the
// snapshot is copied inside the database rather than sent back down and the
// promotion happens in a trigger rather than in further round trips.
func TestApplyStatementBudget(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	orgID := newOrg(t)

	// Warm up on an object of its own: a connection that has not run these
	// statements before pays for describing them.
	warm := sampleInvoice(uniqueID("inv"), orgID)
	applyNew(t, ctx, repo, warm)

	m := sampleInvoice(uniqueID("inv"), orgID)
	v, err := repo.Propose(ctx, m, 0, sdm.StatusInApproval)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.SetStatus(ctx, m.InvoiceId, v, sdm.StatusApproved, sdm.Action{}); err != nil {
		t.Fatal(err)
	}

	queries.Store(0)
	if err := repo.Apply(ctx, m.InvoiceId, v); err != nil {
		t.Fatal(err)
	}
	sent := queries.Load()
	t.Logf("Apply sent %d statements (begin, probe, %s, %s, commit)", sent, "invoices", "invoices_private")
	if sent > 5 {
		t.Errorf("Apply sent %d statements, want at most 5", sent)
	}

	// A replay of a version that is already in effect sends no more than the
	// same five, and one that is superseded stops after the probe.
	queries.Store(0)
	if err := repo.Apply(ctx, m.InvoiceId, v); err != nil {
		t.Fatal(err)
	}
	if replayed := queries.Load(); replayed > 5 {
		t.Errorf("replaying an applied version sent %d statements, want at most 5", replayed)
	}
}

// The benchmarks report the same three reads for anyone who wants numbers
// rather than a pass or a fail.

func BenchmarkTypedReads(b *testing.B) {
	prefix := seedBench(b)
	for _, tc := range benchReads(b, prefix) {
		b.Run(tc.name, func(b *testing.B) {
			for b.Loop() {
				if err := tc.run(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
