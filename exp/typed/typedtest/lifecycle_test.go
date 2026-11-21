package typedtest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"

	"github.com/kapow-tech/sdm/exp/typed/registry"
	"github.com/kapow-tech/sdm/pkg/sdm"
)

// TestProposeApproveApply walks one version all the way through and checks
// what the database did on the way: the current row holds the version, the
// version is EFFECTIVE, and the version it replaced is SUPERSEDED with its
// period closed where the new one starts.
func TestProposeApproveApply(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	orgID := newOrg(t)
	id := uniqueID("inv")

	m := sampleInvoice(id, orgID)
	v1, err := repo.Propose(ctx, m, 0, sdm.StatusDraft, sdm.WithRemark("as agreed"))
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	if v1 != 1 {
		t.Errorf("first version = %d, want 1", v1)
	}

	// A proposal changes nothing about the object in effect.
	if _, err := repo.Get(ctx, id); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("Get before any Apply: err = %v, want pgx.ErrNoRows", err)
	}
	// GetWithOpen is what sees an object that has only a proposal.
	cur, open, err := repo.GetWithOpen(ctx, id)
	if err != nil {
		t.Fatalf("get with open: %v", err)
	}
	if cur != nil {
		t.Errorf("current = %+v, want nil before the first Apply", cur)
	}
	if open == nil {
		t.Fatal("open proposal = nil, want the draft")
	}
	if open.Status != sdm.StatusDraft {
		t.Errorf("open status = %q, want %q", open.Status, sdm.StatusDraft)
	}
	if open.ProposedBy == nil || *open.ProposedBy != "alice" {
		t.Errorf("proposed_by = %v, want alice", open.ProposedBy)
	}
	if open.ProposedByOrg == nil || *open.ProposedByOrg != "acme" {
		t.Errorf("proposed_by_org = %v, want acme", open.ProposedByOrg)
	}
	if !proto.Equal(open.Invoice, m) {
		t.Errorf("proposed snapshot does not round-trip:\n got %v\nwant %v", open.Invoice, m)
	}

	if err := repo.SetStatus(ctx, id, v1, sdm.StatusInApproval, sdm.Action{Remark: "to checker"}); err != nil {
		t.Fatalf("set IN_APPROVAL: %v", err)
	}
	if err := repo.SetStatus(ctx, id, v1, sdm.StatusApproved, sdm.Action{Remark: "looks right"}); err != nil {
		t.Fatalf("set APPROVED: %v", err)
	}

	// Each SetStatus appended one action.
	version, err := repo.GetVersion(ctx, id, v1)
	if err != nil {
		t.Fatalf("get version: %v", err)
	}
	if len(version.Actions) != 2 {
		t.Fatalf("actions = %d, want 2: %+v", len(version.Actions), version.Actions)
	}
	if got := version.Actions[1]; got.Actor != "alice" || got.ActorOrg != "acme" ||
		got.Decision != string(sdm.StatusApproved) || got.At.IsZero() {
		t.Errorf("second action = %+v, want it filled in from the ctx and the status", got)
	}

	if err := repo.Apply(ctx, id, v1); err != nil {
		t.Fatalf("apply: %v", err)
	}

	cur, err = repo.Get(ctx, id)
	if err != nil {
		t.Fatalf("get after apply: %v", err)
	}
	if cur.Version != v1 {
		t.Errorf("current version = %d, want %d", cur.Version, v1)
	}
	if !proto.Equal(cur.Invoice, m) {
		t.Errorf("applied snapshot does not round-trip:\n got %v\nwant %v", cur.Invoice, m)
	}

	// Propose a second version against the first, approve it, apply it.
	m2 := proto.Clone(m).(*registry.Invoice)
	m2.LineCount = 4
	m2.Disputed = true
	effFrom := time.Date(2030, 6, 1, 0, 0, 0, 0, time.UTC)
	v2, err := repo.Propose(ctx, m2, v1, sdm.StatusInApproval,
		sdm.WithEffectiveFrom(effFrom), sdm.WithRemark("one more line"))
	if err != nil {
		t.Fatalf("propose v2: %v", err)
	}
	if v2 != 2 {
		t.Errorf("second version = %d, want 2", v2)
	}
	if err := repo.SetStatus(ctx, id, v2, sdm.StatusApproved, sdm.Action{}); err != nil {
		t.Fatalf("approve v2: %v", err)
	}
	if err := repo.Apply(ctx, id, v2); err != nil {
		t.Fatalf("apply v2: %v", err)
	}

	hist, err := repo.History(ctx, id)
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	if len(hist) != 2 {
		t.Fatalf("history = %d versions, want 2", len(hist))
	}
	if hist[0].Status != sdm.StatusSuperseded {
		t.Errorf("v1 status = %q, want %q", hist[0].Status, sdm.StatusSuperseded)
	}
	if hist[1].Status != sdm.StatusEffective {
		t.Errorf("v2 status = %q, want %q", hist[1].Status, sdm.StatusEffective)
	}
	if hist[0].EffectiveTo == nil {
		t.Fatal("v1 effective_to = nil, want the date v2 starts from")
	}
	if hist[1].EffectiveFrom == nil {
		t.Fatal("v2 effective_from = nil")
	}
	if !hist[0].EffectiveTo.Equal(*hist[1].EffectiveFrom) {
		t.Errorf("v1 effective_to = %v, v2 effective_from = %v: the periods should abut",
			hist[0].EffectiveTo, hist[1].EffectiveFrom)
	}
	if hist[1].EffectiveFrom.UTC() != effFrom {
		t.Errorf("v2 effective_from = %v, want the requested %v", hist[1].EffectiveFrom, effFrom)
	}
	if hist[1].BaseVersion == nil || *hist[1].BaseVersion != v1 {
		t.Errorf("v2 base_version = %v, want %d", hist[1].BaseVersion, v1)
	}
	if hist[0].BaseVersion != nil {
		t.Errorf("v1 base_version = %v, want nil", hist[0].BaseVersion)
	}
}

// TestApplyCopiesTxHashAndRemark pins the invariant the trigger defends: the
// current row's tx_hash and remark are the ones on the version it holds,
// because Apply copies them from it inside the database.
func TestApplyCopiesTxHashAndRemark(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	id := uniqueID("inv")
	m := sampleInvoice(id, newOrg(t))

	txHash := []byte{0xde, 0xad, 0xbe, 0xef}
	if _, err := repo.ApplyFromChain(ctx, m, "carol", "globex", txHash, "settled on chain"); err != nil {
		t.Fatalf("apply from chain: %v", err)
	}

	cur, err := repo.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if string(cur.TxHash) != string(txHash) {
		t.Errorf("current tx_hash = %x, want %x", cur.TxHash, txHash)
	}
	if cur.Remark == nil || *cur.Remark != "settled on chain" {
		t.Errorf("current remark = %v, want %q", cur.Remark, "settled on chain")
	}

	effective, err := repo.GetVersion(ctx, id, cur.Version)
	if err != nil {
		t.Fatalf("get version: %v", err)
	}
	if len(effective.TxHashes) != 1 {
		t.Errorf("history tx_hashes = %x, want one entry", effective.TxHashes)
	}
	if string(lastTxHash(effective.TxHashes)) != string(cur.TxHash) {
		t.Errorf("history tx_hashes last = %x, current = %x", lastTxHash(effective.TxHashes), cur.TxHash)
	}
	if effective.Remark == nil || cur.Remark == nil || *effective.Remark != *cur.Remark {
		t.Errorf("history remark = %v, current = %v", effective.Remark, cur.Remark)
	}
	if effective.Source == nil || *effective.Source != "CHAIN" {
		t.Errorf("source = %v, want CHAIN", effective.Source)
	}
	if effective.ProposedBy == nil || *effective.ProposedBy != "carol" {
		t.Errorf("proposed_by = %v, want carol", effective.ProposedBy)
	}
	if effective.ProposedByOrg == nil || *effective.ProposedByOrg != "globex" {
		t.Errorf("proposed_by_org = %v, want globex", effective.ProposedByOrg)
	}
}

// TestProposeWhileOpen pins the one-open-proposal rule.
func TestProposeWhileOpen(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	id := uniqueID("inv")
	m := sampleInvoice(id, newOrg(t))

	if _, err := repo.Propose(ctx, m, 0, sdm.StatusDraft); err != nil {
		t.Fatalf("first propose: %v", err)
	}
	_, err := repo.Propose(ctx, m, 0, sdm.StatusDraft)
	if !errors.Is(err, sdm.ErrOpenProposal) {
		t.Fatalf("second propose: err = %v, want sdm.ErrOpenProposal", err)
	}

	// A rejected proposal is not open, so the next one goes through.
	if err := repo.SetStatus(ctx, id, 1, sdm.StatusRejected, sdm.Action{Remark: "wrong buyer"}); err != nil {
		t.Fatalf("reject: %v", err)
	}
	if _, err := repo.Propose(ctx, m, 0, sdm.StatusDraft); err != nil {
		t.Fatalf("propose after reject: %v", err)
	}
}

// TestRejectedProposal checks that a rejected proposal leaves the object
// alone and cannot be applied.
func TestRejectedProposal(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	id := uniqueID("inv")
	m := sampleInvoice(id, newOrg(t))

	// Put version 1 into effect, so there is something for a rejected
	// version 2 to have left alone.
	v1 := applyNew(t, ctx, repo, m)

	m2 := proto.Clone(m).(*registry.Invoice)
	m2.LineCount = 99
	v2, err := repo.Propose(ctx, m2, v1, sdm.StatusInApproval)
	if err != nil {
		t.Fatalf("propose v2: %v", err)
	}
	if err := repo.SetStatus(ctx, id, v2, sdm.StatusRejected, sdm.Action{Remark: "no"}); err != nil {
		t.Fatalf("reject: %v", err)
	}

	cur, err := repo.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if cur.Version != v1 {
		t.Errorf("current version = %d, want %d: a rejection must not move the object", cur.Version, v1)
	}
	if cur.Invoice.LineCount != m.LineCount {
		t.Errorf("current line_count = %d, want %d", cur.Invoice.LineCount, m.LineCount)
	}

	if err := repo.Apply(ctx, id, v2); !errors.Is(err, sdm.ErrNotApproved) {
		t.Fatalf("apply a rejected version: err = %v, want sdm.ErrNotApproved", err)
	}
}

// TestApplyStale checks the base-version guard: a proposal written against a
// version that has since been replaced cannot be applied, because doing so
// would discard whatever happened in between.
func TestApplyStale(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	id := uniqueID("inv")
	m := sampleInvoice(id, newOrg(t))

	v1 := applyNew(t, ctx, repo, m)

	// Two people read version 1 and each propose from it. The first one
	// through moves the object to version 2; the second is now stale.
	m2 := proto.Clone(m).(*registry.Invoice)
	m2.LineCount = 10
	v2, err := repo.Propose(ctx, m2, v1, sdm.StatusInApproval)
	if err != nil {
		t.Fatalf("propose v2: %v", err)
	}
	if err := repo.SetStatus(ctx, id, v2, sdm.StatusApproved, sdm.Action{}); err != nil {
		t.Fatalf("approve v2: %v", err)
	}
	if err := repo.Apply(ctx, id, v2); err != nil {
		t.Fatalf("apply v2: %v", err)
	}

	m3 := proto.Clone(m).(*registry.Invoice)
	m3.LineCount = 20
	v3, err := repo.Propose(ctx, m3, v1, sdm.StatusInApproval)
	if err != nil {
		t.Fatalf("propose v3: %v", err)
	}
	if err := repo.SetStatus(ctx, id, v3, sdm.StatusApproved, sdm.Action{}); err != nil {
		t.Fatalf("approve v3: %v", err)
	}
	if err := repo.Apply(ctx, id, v3); !errors.Is(err, sdm.ErrStale) {
		t.Fatalf("apply a stale version: err = %v, want sdm.ErrStale", err)
	}

	// The failed Apply rolled back: version 2 is still the one in effect and
	// version 3 is still waiting.
	cur, err := repo.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if cur.Version != v2 {
		t.Errorf("current version = %d, want %d", cur.Version, v2)
	}
	stale, err := repo.GetVersion(ctx, id, v3)
	if err != nil {
		t.Fatalf("get v3: %v", err)
	}
	if stale.Status != sdm.StatusApproved {
		t.Errorf("v3 status = %q, want %q: the rolled-back Apply must leave it alone", stale.Status, sdm.StatusApproved)
	}
}

// TestReservedStatusRejected checks that the application cannot set the two
// statuses the database owns, by either route: proposing with one, or
// updating a version to one behind the repo's back.
func TestReservedStatusRejected(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	id := uniqueID("inv")
	m := sampleInvoice(id, newOrg(t))

	for _, s := range []sdm.ProposalStatus{sdm.StatusEffective, sdm.StatusSuperseded} {
		if _, err := repo.Propose(ctx, m, 0, s); !errors.Is(err, sdm.ErrBadStatus) {
			t.Errorf("Propose with %s: err = %v, want sdm.ErrBadStatus", s, err)
		}
		if err := repo.SetStatus(ctx, id, 1, s, sdm.Action{}); !errors.Is(err, sdm.ErrBadStatus) {
			t.Errorf("SetStatus to %s: err = %v, want sdm.ErrBadStatus", s, err)
		}
	}

	// And the trigger is there for a writer that does not go through the repo.
	v1, err := repo.Propose(ctx, m, 0, sdm.StatusDraft)
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	_, err = pool.Exec(ctx,
		"UPDATE invoices_history SET status = 'EFFECTIVE' WHERE invoice_id = $1 AND version = $2", id, v1)
	if err == nil {
		t.Fatal("UPDATE ... SET status = 'EFFECTIVE' succeeded, want the guard to refuse it")
	}
	if !containsCode(err, "SD003") {
		t.Errorf("error = %v, want SQLSTATE SD003", err)
	}
}

// TestSnapshotFrozen checks that a version's values stop being editable when
// it leaves DRAFT — what is under review is what was submitted.
func TestSnapshotFrozen(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	id := uniqueID("inv")
	m := sampleInvoice(id, newOrg(t))

	v1, err := repo.Propose(ctx, m, 0, sdm.StatusDraft)
	if err != nil {
		t.Fatalf("propose: %v", err)
	}

	// While it is a draft, editing is allowed.
	if _, err := pool.Exec(ctx,
		"UPDATE invoices_history SET line_count = 7 WHERE invoice_id = $1 AND version = $2", id, v1); err != nil {
		t.Fatalf("editing a draft: %v", err)
	}

	if err := repo.SetStatus(ctx, id, v1, sdm.StatusInApproval, sdm.Action{}); err != nil {
		t.Fatalf("set IN_APPROVAL: %v", err)
	}
	_, err = pool.Exec(ctx,
		"UPDATE invoices_history SET line_count = 8 WHERE invoice_id = $1 AND version = $2", id, v1)
	if err == nil {
		t.Fatal("editing a version in approval succeeded, want the guard to refuse it")
	}
	if !containsCode(err, "SD004") {
		t.Errorf("error = %v, want SQLSTATE SD004", err)
	}

	// The bookkeeping around the snapshot is still writable: that is how the
	// approval flow works at all.
	if err := repo.SetStatus(ctx, id, v1, sdm.StatusApproved, sdm.Action{Remark: "fine"}); err != nil {
		t.Errorf("approving after the freeze: %v", err)
	}
}

// TestApplyFromChainIdempotent checks that replaying the same chain change
// does not add a version per replay.
func TestApplyFromChainIdempotent(t *testing.T) {
	ctx := context.Background()
	repo := registry.NewInvoiceRepo(pool)
	id := uniqueID("inv")
	m := sampleInvoice(id, newOrg(t))

	v1, err := repo.ApplyFromChain(ctx, m, "carol", "globex", []byte{0x01}, "first")
	if err != nil {
		t.Fatalf("first apply from chain: %v", err)
	}
	v2, err := repo.ApplyFromChain(ctx, m, "carol", "globex", []byte{0x02}, "replayed")
	if err != nil {
		t.Fatalf("replayed apply from chain: %v", err)
	}
	if v1 != v2 {
		t.Errorf("replay allocated version %d, want the %d already in effect", v2, v1)
	}

	hist, err := repo.History(ctx, id)
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	if len(hist) != 1 {
		t.Fatalf("history = %d versions, want 1: the replay should be a no-op", len(hist))
	}

	// A genuine change does add one.
	m2 := proto.Clone(m).(*registry.Invoice)
	m2.Disputed = true
	v3, err := repo.ApplyFromChain(ctx, m2, "carol", "globex", []byte{0x03}, "disputed")
	if err != nil {
		t.Fatalf("changed apply from chain: %v", err)
	}
	if v3 != v1+1 {
		t.Errorf("changed version = %d, want %d", v3, v1+1)
	}
	if hist, err = repo.History(ctx, id); err != nil {
		t.Fatalf("history: %v", err)
	} else if len(hist) != 2 {
		t.Errorf("history = %d versions, want 2", len(hist))
	}
}

// TestAsOf checks the as-of read across a change: a date before the object
// existed has no answer, a date in the first version's period gives the first
// version, and a date after the second took effect gives the second.
func TestAsOf(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	id := uniqueID("inv")
	m := sampleInvoice(id, newOrg(t))

	// v1 effective from a fixed past date, v2 from a fixed later one, so the
	// assertions do not depend on the day the test runs.
	from1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	from2 := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)

	v1, err := repo.Propose(ctx, m, 0, sdm.StatusApproved)
	if !errors.Is(err, sdm.ErrBadStatus) {
		t.Fatalf("Propose straight to APPROVED: err = %v, want sdm.ErrBadStatus", err)
	}
	v1, err = repo.Propose(ctx, m, 0, sdm.StatusInApproval, sdm.WithEffectiveFrom(from1))
	if err != nil {
		t.Fatalf("propose v1: %v", err)
	}
	if err := repo.SetStatus(ctx, id, v1, sdm.StatusApproved, sdm.Action{}); err != nil {
		t.Fatalf("approve v1: %v", err)
	}
	if err := repo.Apply(ctx, id, v1); err != nil {
		t.Fatalf("apply v1: %v", err)
	}

	m2 := proto.Clone(m).(*registry.Invoice)
	m2.LineCount = 42
	v2, err := repo.Propose(ctx, m2, v1, sdm.StatusInApproval, sdm.WithEffectiveFrom(from2))
	if err != nil {
		t.Fatalf("propose v2: %v", err)
	}
	if err := repo.SetStatus(ctx, id, v2, sdm.StatusApproved, sdm.Action{}); err != nil {
		t.Fatalf("approve v2: %v", err)
	}
	if err := repo.Apply(ctx, id, v2); err != nil {
		t.Fatalf("apply v2: %v", err)
	}

	if _, err := repo.AsOf(ctx, id, from1.AddDate(0, 0, -1)); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("AsOf before the first version: err = %v, want pgx.ErrNoRows", err)
	}

	for _, tc := range []struct {
		on   time.Time
		want int32
	}{
		{from1, v1},
		{from2.AddDate(0, 0, -1), v1},
		{from2, v2},
		{from2.AddDate(1, 0, 0), v2},
	} {
		got, err := repo.AsOf(ctx, id, tc.on)
		if err != nil {
			t.Fatalf("AsOf %s: %v", tc.on.Format(time.DateOnly), err)
		}
		if got.Version != tc.want {
			t.Errorf("AsOf %s = version %d, want %d", tc.on.Format(time.DateOnly), got.Version, tc.want)
		}
	}

	// The snapshot AsOf returns is the one that was in effect then, not the
	// one in effect now.
	old, err := repo.AsOf(ctx, id, from1)
	if err != nil {
		t.Fatal(err)
	}
	if old.Invoice.LineCount != m.LineCount {
		t.Errorf("AsOf %s line_count = %d, want %d", from1.Format(time.DateOnly), old.Invoice.LineCount, m.LineCount)
	}
}

// applyNew proposes, approves and applies one Invoice, returning its version.
// Options go to the apply, so a caller can name the date it takes effect from.
func applyNew(t *testing.T, ctx context.Context, repo *registry.InvoiceRepo, m *registry.Invoice, opts ...sdm.ProposeOption) int32 {
	t.Helper()
	v, err := repo.Propose(ctx, m, 0, sdm.StatusInApproval)
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	if err := repo.SetStatus(ctx, m.InvoiceId, v, sdm.StatusApproved, sdm.Action{}); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if err := repo.Apply(ctx, m.InvoiceId, v, opts...); err != nil {
		t.Fatalf("apply: %v", err)
	}
	return v
}

// TestEffectiveRowCannotBeEdited closes the one way a current row could have
// drifted from the version it names. Writing a row whose version is already
// EFFECTIVE is allowed — the second current table of an apply does it, and so
// does a replayed apply — but only with that version's own values.
func TestEffectiveRowCannotBeEdited(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	id := uniqueID("inv")
	m := sampleInvoice(id, newOrg(t))
	v1 := applyNew(t, ctx, repo, m)

	// An in-place edit of the shared tier, keeping the version number.
	_, err := pool.Exec(ctx, `UPDATE invoices SET line_count = line_count + 1 WHERE invoice_id = $1`, id)
	if !containsCode(err, "SD005") {
		t.Errorf("editing a shared value in place: err = %v, want SD005", err)
	}
	// And of the private tier.
	_, err = pool.Exec(ctx, `UPDATE invoices_private SET seller_gst = 'XX' WHERE invoice_id = $1`, id)
	if !containsCode(err, "SD005") {
		t.Errorf("editing a private value in place: err = %v, want SD005", err)
	}
	// The row still holds what was approved.
	cur, err := repo.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if cur.Invoice.LineCount != m.LineCount || cur.Invoice.SellerGst != m.SellerGst {
		t.Errorf("after the refused edits: line_count %d, seller_gst %q", cur.Invoice.LineCount, cur.Invoice.SellerGst)
	}

	// Applying the same version again writes the same values, so it is
	// accepted and changes nothing: that is what makes a replay over existing
	// history a no-op rather than an error to special-case.
	hist, err := repo.History(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Apply(ctx, id, v1); err != nil {
		t.Errorf("re-applying the version in effect: %v", err)
	}
	again, err := repo.History(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != len(hist) {
		t.Errorf("re-applying added versions: %d, want %d", len(again), len(hist))
	}
	if again[0].Status != hist[0].Status ||
		!equalDatePtr(again[0].EffectiveFrom, hist[0].EffectiveFrom) ||
		!equalDatePtr(again[0].EffectiveTo, hist[0].EffectiveTo) {
		t.Errorf("re-applying changed the version: %v/%v..%v, was %v/%v..%v",
			again[0].Status, again[0].EffectiveFrom, again[0].EffectiveTo,
			hist[0].Status, hist[0].EffectiveFrom, hist[0].EffectiveTo)
	}

	// Nor can a current row be given a version that does not exist, or one
	// whose snapshot it does not carry.
	_, err = pool.Exec(ctx, `UPDATE invoices SET version = version + 99 WHERE invoice_id = $1`, id)
	if !containsCode(err, "SD001") {
		t.Errorf("pointing a current row at a version that does not exist: err = %v, want SD001", err)
	}
}

// equalDatePtr compares two optional dates, nil included.
func equalDatePtr(a, b *time.Time) bool {
	switch {
	case a == nil && b == nil:
		return true
	case a == nil || b == nil:
		return false
	}
	return a.Equal(*b)
}
