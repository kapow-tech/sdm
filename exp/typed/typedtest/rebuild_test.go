package typedtest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/kapow-tech/sdm/exp/typed/registry"
	"github.com/kapow-tech/sdm/pkg/sdm"
)

// Rebuilding an organisation's database from the chain, and recovering one
// that was never there. Both come down to the same question: what does Apply
// do when it is asked for a version that has already been applied, or for one
// whose approval it only ever saw as a finished fact?

// dropCurrent deletes an object's current rows, leaving its history alone: a
// current table truncated before a rebuild.
func dropCurrent(t *testing.T, ctx context.Context, id string) {
	t.Helper()
	for _, table := range []string{"invoices_private", "invoices"} {
		if _, err := pool.Exec(ctx, "DELETE FROM "+table+" WHERE invoice_id = $1", id); err != nil {
			t.Fatalf("clearing %s: %v", table, err)
		}
	}
}

// versionStates renders one object's history as "version:status:from..to" per
// line, which is what a rebuild has to leave untouched.
func versionStates(t *testing.T, ctx context.Context, repo *registry.InvoiceRepo, id string) string {
	t.Helper()
	hist, err := repo.History(ctx, id)
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	var out []string
	for _, h := range hist {
		out = append(out, fmt.Sprintf("%d:%s:%s..%s",
			h.Version, h.Status, dayPtr(h.EffectiveFrom), dayPtr(h.EffectiveTo)))
	}
	return strings.Join(out, " ")
}

// applyVersion proposes a change over the version in effect, approves it and
// applies it from a named date.
func applyVersion(t *testing.T, ctx context.Context, repo *registry.InvoiceRepo, m *registry.Invoice, base int32, on time.Time) int32 {
	t.Helper()
	v, err := repo.Propose(ctx, m, base, sdm.StatusInApproval)
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	if err := repo.SetStatus(ctx, m.InvoiceId, v, sdm.StatusApproved, sdm.Action{}); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if err := repo.Apply(ctx, m.InvoiceId, v, sdm.WithEffectiveDate(on)); err != nil {
		t.Fatalf("apply: %v", err)
	}
	return v
}

// TestApplyReplayAfterTruncate is the rebuild: history is intact, the current
// tables are empty, and the applier walks every version it has in order. The
// superseded ones are no-ops and the last one puts the object back.
func TestApplyReplayAfterTruncate(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	id := uniqueID("inv")
	m1 := sampleInvoice(id, newOrg(t))
	d1 := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	d2 := time.Date(2026, 4, 10, 0, 0, 0, 0, time.UTC)
	d3 := time.Date(2026, 9, 10, 0, 0, 0, 0, time.UTC)

	v1 := applyVersion(t, ctx, repo, m1, 0, d1)
	m2 := proto.Clone(m1).(*registry.Invoice)
	m2.LineCount = 20
	v2 := applyVersion(t, ctx, repo, m2, v1, d2)
	m3 := proto.Clone(m1).(*registry.Invoice)
	m3.LineCount = 30
	v3 := applyVersion(t, ctx, repo, m3, v2, d3)

	want := versionStates(t, ctx, repo, id)
	dropCurrent(t, ctx, id)
	if _, err := repo.Get(ctx, id); err == nil {
		t.Fatal("the current row is still there after dropping it")
	}

	// v1 and v2 are SUPERSEDED: no-ops, and they must not put the object back
	// to a version it has moved past.
	for _, tc := range []struct {
		v  int32
		on time.Time
	}{{v1, d1}, {v2, d2}} {
		if err := repo.Apply(ctx, id, tc.v, sdm.WithEffectiveDate(tc.on)); err != nil {
			t.Errorf("replaying superseded v%d: %v", tc.v, err)
		}
		if _, err := repo.Get(ctx, id); err == nil {
			t.Errorf("replaying superseded v%d wrote a current row", tc.v)
		}
		if rows := privateRows(t, ctx, id); rows != 0 {
			t.Errorf("replaying superseded v%d wrote %d private row(s)", tc.v, rows)
		}
	}

	// v3 is EFFECTIVE, and it is the one that should be in the current table.
	if err := repo.Apply(ctx, id, v3, sdm.WithEffectiveDate(d3)); err != nil {
		t.Fatalf("replaying effective v%d: %v", v3, err)
	}
	cur, err := repo.Get(ctx, id)
	if err != nil {
		t.Fatalf("after the rebuild: %v", err)
	}
	if cur.Version != v3 {
		t.Errorf("current version %d, want %d", cur.Version, v3)
	}
	if !proto.Equal(cur.Invoice, m3) {
		t.Errorf("the rebuilt row is not v%d's snapshot:\n got %v\nwant %v", v3, cur.Invoice, m3)
	}
	if rows := privateRows(t, ctx, id); rows != 1 {
		t.Errorf("the rebuild left %d private row(s), want 1", rows)
	}
	if got := versionStates(t, ctx, repo, id); got != want {
		t.Errorf("the rebuild changed the history:\n got %s\nwant %s", got, want)
	}

	// Replaying the whole thing a second time changes nothing either.
	for _, tc := range []struct {
		v  int32
		on time.Time
	}{{v1, d1}, {v2, d2}, {v3, d3}} {
		if err := repo.Apply(ctx, id, tc.v, sdm.WithEffectiveDate(tc.on)); err != nil {
			t.Errorf("second replay of v%d: %v", tc.v, err)
		}
	}
	if got := versionStates(t, ctx, repo, id); got != want {
		t.Errorf("the second replay changed the history:\n got %s\nwant %s", got, want)
	}
}

// TestApplyReplayWithShiftedDate is the other half: a replay that disagrees
// about when a version took effect is a replay of something else, and saying
// so is more use than silently keeping either date.
func TestApplyReplayWithShiftedDate(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	id := uniqueID("inv")
	m1 := sampleInvoice(id, newOrg(t))
	d1 := time.Date(2026, 2, 2, 0, 0, 0, 0, time.UTC)
	d2 := time.Date(2026, 6, 6, 0, 0, 0, 0, time.UTC)

	v1 := applyVersion(t, ctx, repo, m1, 0, d1)
	m2 := proto.Clone(m1).(*registry.Invoice)
	m2.LineCount = 20
	v2 := applyVersion(t, ctx, repo, m2, v1, d2)
	want := versionStates(t, ctx, repo, id)

	for _, tc := range []struct {
		name string
		v    int32
		on   time.Time
		day  string
	}{
		{"superseded", v1, d1.AddDate(0, 0, 1), day(d1)},
		{"effective", v2, d2.AddDate(0, 0, -1), day(d2)},
	} {
		err := repo.Apply(ctx, id, tc.v, sdm.WithEffectiveDate(tc.on))
		if !errors.Is(err, sdm.ErrChainMismatch) {
			t.Errorf("%s v%d with a shifted date: err = %v, want sdm.ErrChainMismatch", tc.name, tc.v, err)
			continue
		}
		// The message has to name both dates, or there is nothing to act on.
		for _, want := range []string{tc.day, day(tc.on)} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s v%d: %q does not name %s", tc.name, tc.v, err, want)
			}
		}
	}
	if got := versionStates(t, ctx, repo, id); got != want {
		t.Errorf("a refused replay changed the history:\n got %s\nwant %s", got, want)
	}

	// The recorded date is always accepted, and passing none is too: there is
	// nothing to disagree about.
	if err := repo.Apply(ctx, id, v2, sdm.WithEffectiveDate(d2)); err != nil {
		t.Errorf("replaying v%d with its own date: %v", v2, err)
	}
	if err := repo.Apply(ctx, id, v2); err != nil {
		t.Errorf("replaying v%d with no date: %v", v2, err)
	}
	if got := versionStates(t, ctx, repo, id); got != want {
		t.Errorf("an accepted replay changed the history:\n got %s\nwant %s", got, want)
	}
}

// TestRecoverFinalEventOnly is the applier that was not there for the
// approval: the first thing it ever hears about a version is that it is
// APPROVED, or that it was rejected.
func TestRecoverFinalEventOnly(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	org := newOrg(t)
	on := time.Date(2026, 3, 3, 0, 0, 0, 0, time.UTC)

	t.Run("approved", func(t *testing.T) {
		id := uniqueID("inv")
		m := sampleInvoice(id, org)
		if err := repo.RecordFromChain(ctx, m, 1, 0, sdm.StatusApproved, []byte{0x71},
			sdm.Action{Decision: "APPROVED"}); err != nil {
			t.Fatalf("recording an APPROVED first event: %v", err)
		}
		if err := repo.Apply(ctx, id, 1, sdm.WithEffectiveDate(on)); err != nil {
			t.Fatalf("apply: %v", err)
		}
		got, err := repo.GetVersion(ctx, id, 1)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != sdm.StatusEffective {
			t.Errorf("status %s, want EFFECTIVE", got.Status)
		}
		if got.EffectiveFrom == nil || day(*got.EffectiveFrom) != day(on) {
			t.Errorf("effective_from %v, want %s", got.EffectiveFrom, day(on))
		}
		if len(got.TxHashes) != 1 || len(got.Actions) != 1 {
			t.Errorf("tx_hashes %s, %d actions: want one of each", hexes(got.TxHashes), len(got.Actions))
		}
	})

	t.Run("rejected", func(t *testing.T) {
		id := uniqueID("inv")
		m := sampleInvoice(id, org)
		if err := repo.RecordFromChain(ctx, m, 1, 0, sdm.StatusRejected, []byte{0x72},
			sdm.Action{Decision: "REJECTED"}); err != nil {
			t.Fatalf("recording a REJECTED first event: %v", err)
		}
		got, err := repo.GetVersion(ctx, id, 1)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != sdm.StatusRejected {
			t.Errorf("status %s, want REJECTED", got.Status)
		}
		if _, err := repo.Get(ctx, id); err == nil {
			t.Error("a rejected first version put a row in the current table")
		}
		// And the number is kept: the object's next version is 2.
		next := proto.Clone(m).(*registry.Invoice)
		next.LineCount = 9
		if v, err := repo.Propose(ctx, next, 0, sdm.StatusDraft); err != nil || v != 2 {
			t.Errorf("the next proposal took v%d (err %v), want v2", v, err)
		}
	})
}

// TestRecoverWithoutPrivateData is the proposing organisation replaying a
// chain it cannot get its own private values back from: the events carry the
// shared tier and nothing else, so the versions it rebuilds hold NULL pii and
// applying them writes no private row.
func TestRecoverWithoutPrivateData(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	id := uniqueID("inv")
	m := sampleInvoice(id, newOrg(t))
	on := time.Date(2026, 4, 4, 0, 0, 0, 0, time.UTC)

	if err := repo.RecordFromChain(ctx, m, 1, 0, sdm.StatusApproved, []byte{0x81},
		sdm.Action{Decision: "APPROVED"}, sdm.ApplyIfApproved(), sdm.WithEffectiveDate(on)); err != nil {
		t.Fatalf("record and apply: %v", err)
	}
	if !piiIsNull(t, ctx, id, 1) {
		t.Error("the rebuilt version holds private values the chain cannot have carried")
	}
	if rows := privateRows(t, ctx, id); rows != 0 {
		t.Errorf("the rebuild wrote %d private row(s), want none", rows)
	}
	cur, err := repo.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if cur.Invoice.SellerGst != "" || cur.Invoice.BuyerName != "" {
		t.Errorf("the private fields came back as %q/%q, want empty",
			cur.Invoice.SellerGst, cur.Invoice.BuyerName)
	}
	if cur.Invoice.LineCount != m.LineCount {
		t.Errorf("line_count %d, want %d: the shared tier is all the chain carries",
			cur.Invoice.LineCount, m.LineCount)
	}

	// Then the private values come back from a backup. They belong to the
	// object, not to a new version, so they go into the private table on
	// their own: no proposal, no approval, no version.
	if _, err := pool.Exec(ctx, `
		INSERT INTO invoices_private (invoice_id, seller_gst, buyer_name, version)
		VALUES ($1, $2, $3, $4)
		    ON CONFLICT (invoice_id) DO UPDATE SET
		       seller_gst = EXCLUDED.seller_gst,
		       buyer_name = EXCLUDED.buyer_name,
		       version = EXCLUDED.version`,
		id, m.SellerGst, m.BuyerName, 1); err != nil {
		t.Fatalf("restoring the private row: %v", err)
	}
	restored, err := repo.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Invoice.SellerGst != m.SellerGst || restored.Invoice.BuyerName != m.BuyerName {
		t.Errorf("after the restore: %q/%q, want %q/%q",
			restored.Invoice.SellerGst, restored.Invoice.BuyerName, m.SellerGst, m.BuyerName)
	}
	if restored.Version != 1 {
		t.Errorf("the restore moved the current version to %d", restored.Version)
	}
	// It created no version, and left the frozen snapshot alone: history
	// still records that this organisation did not hold the private data when
	// the version was approved, which is the truth about that version.
	hist, err := repo.History(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(hist) != 1 {
		t.Errorf("the restore wrote %d versions, want 1", len(hist))
	}
	if !piiIsNull(t, ctx, id, 1) {
		t.Error("the restore changed the version's frozen snapshot")
	}
}
