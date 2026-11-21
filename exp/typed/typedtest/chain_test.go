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

// The chain-driven half of the write path. Approvals happen on chain, so DRAFT
// is the only status an organisation holds alone: every step after it arrives
// as an event and every organisation's applier records it. Two things follow,
// and they are what these tests are about.
//
// Only the organisation that proposed a version holds its private values. In
// every other one the private columns of that version are NULL, no private row
// is written when it is applied, and a change arriving from elsewhere must not
// blank the private values of the organisation that does hold them.
//
// And a version goes through several transactions, not one: proposed, then
// approved by each organisation that has to. tx_hashes keeps all of them, in
// order, and the current row carries the last.

// privateRows counts the rows one Invoice has in invoices_private. Asked
// directly, because the repo reads the two current tables through an outer
// join and cannot tell "no private row" from "a private row of empty values".
func privateRows(t *testing.T, ctx context.Context, id string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM invoices_private WHERE invoice_id = $1`, id).Scan(&n); err != nil {
		t.Fatalf("counting private rows: %v", err)
	}
	return n
}

// piiIsNull reports whether one version's private columns are all NULL, which
// is how an organisation records not holding the private data for it.
func piiIsNull(t *testing.T, ctx context.Context, id string, version int32) bool {
	t.Helper()
	var null bool
	if err := pool.QueryRow(ctx,
		`SELECT seller_gst IS NULL AND buyer_name IS NULL
		   FROM invoices_history WHERE invoice_id = $1 AND version = $2`,
		id, version).Scan(&null); err != nil {
		t.Fatalf("reading the private columns of version %d: %v", version, err)
	}
	return null
}

// TestChainRecordWithoutPrivateData is the organisation that did not propose
// the change: it records every step of the approval, holds none of the private
// data, and when the version takes effect it writes the shared row only.
//
// This is the case the first cut got wrong twice — the private columns were
// NOT NULL, so there was nowhere to put "we do not hold this", and applying
// wrote a private row of blanks.
func TestChainRecordWithoutPrivateData(t *testing.T) {
	ctx := ctxActor(t, "dave", "globex")
	repo := registry.NewInvoiceRepo(pool)
	id := uniqueID("inv")
	// The event carries the shared fields. Whatever is in the private ones is
	// ignored — it is not on the chain, so it cannot be.
	m := sampleInvoice(id, newOrg(t))

	submitted := []byte{0xa1, 0x01}
	if err := repo.RecordFromChain(ctx, m, 1, 0, sdm.StatusInApproval, submitted,
		sdm.Action{Remark: "submitted"}); err != nil {
		t.Fatalf("recording the proposal: %v", err)
	}

	// Recording a proposal changes nothing about the object in effect.
	if _, err := repo.Get(ctx, id); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("Get after recording a proposal = %v, want pgx.ErrNoRows", err)
	}

	v, err := repo.GetVersion(ctx, id, 1)
	if err != nil {
		t.Fatalf("get version 1: %v", err)
	}
	if v.Status != sdm.StatusInApproval {
		t.Errorf("status = %s, want %s", v.Status, sdm.StatusInApproval)
	}
	if v.Source == nil || *v.Source != "CHAIN" {
		t.Errorf("source = %v, want CHAIN", v.Source)
	}
	if !piiIsNull(t, ctx, id, 1) {
		t.Error("the private columns are not NULL: this organisation holds no private data for this version")
	}
	if v.Invoice.SellerGst != "" || v.Invoice.BuyerName != "" {
		t.Errorf("private values read back as %q / %q, want empty",
			v.Invoice.SellerGst, v.Invoice.BuyerName)
	}
	if v.Invoice.Amount != m.Amount {
		t.Errorf("shared value amount = %q, want %q", v.Invoice.Amount, m.Amount)
	}

	// The approval arrives, and this organisation wants the version in effect.
	approved := []byte{0xa1, 0x02}
	if err := repo.RecordFromChain(ctx, m, 1, 0, sdm.StatusApproved, approved,
		sdm.Action{Remark: "approved on chain"}, sdm.ApplyIfApproved()); err != nil {
		t.Fatalf("recording the approval: %v", err)
	}

	cur, err := repo.Get(ctx, id)
	if err != nil {
		t.Fatalf("get after applying: %v", err)
	}
	if cur.Version != 1 {
		t.Errorf("current version = %d, want 1", cur.Version)
	}
	if string(cur.TxHash) != string(approved) {
		t.Errorf("current tx_hash = %x, want the last recorded transaction %x", cur.TxHash, approved)
	}
	if cur.Invoice.SellerGst != "" {
		t.Errorf("seller_gst = %q, want empty: no private data was ever recorded here", cur.Invoice.SellerGst)
	}
	if n := privateRows(t, ctx, id); n != 0 {
		t.Errorf("invoices_private holds %d rows, want 0: there is nothing private to store", n)
	}
}

// TestChainRecordOnOwnDraft is the proposing organisation: the chain step lands
// on the draft it already has rather than starting a second version, and the
// private values it holds survive the whole approval.
func TestChainRecordOnOwnDraft(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	id := uniqueID("inv")
	m := sampleInvoice(id, newOrg(t))

	v, err := repo.Propose(ctx, m, 0, sdm.StatusDraft)
	if err != nil {
		t.Fatalf("propose: %v", err)
	}

	submitted := []byte{0xb1, 0x01}
	if err := repo.RecordFromChain(ctx, m, v, 0, sdm.StatusInApproval, submitted, sdm.Action{}); err != nil {
		t.Fatalf("recording the proposal on our own draft: %v", err)
	}

	hist, err := repo.History(ctx, id)
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	if len(hist) != 1 {
		t.Fatalf("history holds %d versions, want 1: the chain step belongs on the draft", len(hist))
	}
	if hist[0].Status != sdm.StatusInApproval {
		t.Errorf("status = %s, want %s", hist[0].Status, sdm.StatusInApproval)
	}
	if hist[0].Invoice.SellerGst != m.SellerGst {
		t.Errorf("seller_gst = %q, want %q: recording a step must not touch the snapshot",
			hist[0].Invoice.SellerGst, m.SellerGst)
	}
	// The version originated here, so it stays a USER version however many
	// chain steps are recorded against it.
	if hist[0].Source == nil || *hist[0].Source != "USER" {
		t.Errorf("source = %v, want USER", hist[0].Source)
	}

	approved := []byte{0xb1, 0x02}
	if err := repo.RecordFromChain(ctx, m, v, 0, sdm.StatusApproved, approved,
		sdm.Action{}, sdm.ApplyIfApproved()); err != nil {
		t.Fatalf("recording the approval: %v", err)
	}

	cur, err := repo.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if cur.Invoice.SellerGst != m.SellerGst || cur.Invoice.BuyerName != m.BuyerName {
		t.Errorf("private values = %q / %q, want %q / %q",
			cur.Invoice.SellerGst, cur.Invoice.BuyerName, m.SellerGst, m.BuyerName)
	}
	if n := privateRows(t, ctx, id); n != 1 {
		t.Errorf("invoices_private holds %d rows, want 1", n)
	}
	if string(cur.TxHash) != string(approved) {
		t.Errorf("current tx_hash = %x, want %x", cur.TxHash, approved)
	}
}

// TestChainChangeKeepsPrivateValues is the case that decides whether the
// layout is usable at all: this organisation holds the private data, another
// one changes a shared field, and the private values have to survive it. They
// are carried forward from this organisation's own private row — the event
// cannot carry them, and writing what it does carry would blank them.
func TestChainChangeKeepsPrivateValues(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	id := uniqueID("inv")
	orgID := newOrg(t)
	m := sampleInvoice(id, orgID)
	v1 := applyNew(t, ctx, repo, m)

	// The other organisation's view of the invoice: the shared fields it
	// changed, and nothing private.
	changed := sampleInvoice(id, orgID)
	changed.SellerGst = ""
	changed.BuyerName = ""
	changed.Amount = "999"

	txHash := []byte{0xc1, 0x01}
	v2, err := repo.ApplyFromChain(ctx, changed, "carol", "globex", txHash, "repriced")
	if err != nil {
		t.Fatalf("apply from chain: %v", err)
	}
	if v2 != v1+1 {
		t.Errorf("version = %d, want %d", v2, v1+1)
	}

	cur, err := repo.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if cur.Invoice.Amount != "999" {
		t.Errorf("amount = %q, want 999", cur.Invoice.Amount)
	}
	if cur.Invoice.SellerGst != m.SellerGst || cur.Invoice.BuyerName != m.BuyerName {
		t.Errorf("a change from another organisation blanked our private values: %q / %q, want %q / %q",
			cur.Invoice.SellerGst, cur.Invoice.BuyerName, m.SellerGst, m.BuyerName)
	}
	if n := privateRows(t, ctx, id); n != 1 {
		t.Errorf("invoices_private holds %d rows, want 1", n)
	}
	// The new version's snapshot holds them too, so History and AsOf answer
	// with the whole object rather than with the shared half of it.
	v, err := repo.GetVersion(ctx, id, v2)
	if err != nil {
		t.Fatalf("get version %d: %v", v2, err)
	}
	if v.Invoice.SellerGst != m.SellerGst {
		t.Errorf("version %d seller_gst = %q, want %q", v2, v.Invoice.SellerGst, m.SellerGst)
	}

	// Replaying the same event adds no version.
	again, err := repo.ApplyFromChain(ctx, changed, "carol", "globex", txHash, "repriced")
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if again != v2 {
		t.Errorf("replay reported version %d, want %d", again, v2)
	}
	hist, err := repo.History(ctx, id)
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	if len(hist) != 2 {
		t.Errorf("history holds %d versions after a replay, want 2", len(hist))
	}
}

// TestChainMismatch is two organisations that are not looking at the same
// proposal. Recording the step anyway would quietly rewrite what is under
// approval here, so it is refused and the draft is left alone.
func TestChainMismatch(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	id := uniqueID("inv")
	m := sampleInvoice(id, newOrg(t))

	v, err := repo.Propose(ctx, m, 0, sdm.StatusDraft)
	if err != nil {
		t.Fatalf("propose: %v", err)
	}

	other := sampleInvoice(id, m.OrgId)
	other.Amount = "1"
	err = repo.RecordFromChain(ctx, other, v, 0, sdm.StatusInApproval, []byte{0xd1}, sdm.Action{})
	if !errors.Is(err, sdm.ErrChainMismatch) {
		t.Fatalf("recording a step with different shared values = %v, want sdm.ErrChainMismatch", err)
	}

	hist, err := repo.History(ctx, id)
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	if len(hist) != 1 || hist[0].Status != sdm.StatusDraft {
		t.Fatalf("the draft was touched: %d versions, first is %s", len(hist), hist[0].Status)
	}
	if hist[0].Invoice.Amount != m.Amount {
		t.Errorf("amount = %q, want %q", hist[0].Invoice.Amount, m.Amount)
	}
	if len(hist[0].TxHashes) != 0 {
		t.Errorf("tx_hashes = %s, want empty", hexes(hist[0].TxHashes))
	}
}

// TestChainVersionDrift is an event whose version number is not the one this
// organisation would allocate. Recording it would leave two organisations
// disagreeing about what version a change is, so the applier has to catch up
// or be repaired first.
func TestChainVersionDrift(t *testing.T) {
	ctx := ctxActor(t, "dave", "globex")
	repo := registry.NewInvoiceRepo(pool)
	id := uniqueID("inv")
	m := sampleInvoice(id, newOrg(t))

	err := repo.RecordFromChain(ctx, m, 5, 0, sdm.StatusInApproval, []byte{0xe1}, sdm.Action{})
	if !errors.Is(err, sdm.ErrVersionDrift) {
		t.Fatalf("recording version 5 of an object with no history = %v, want sdm.ErrVersionDrift", err)
	}
	hist, err := repo.History(ctx, id)
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	if len(hist) != 0 {
		t.Errorf("history holds %d versions, want 0: nothing should have been written", len(hist))
	}

	// Version 1 is the one it would allocate, and it is taken.
	if err := repo.RecordFromChain(ctx, m, 1, 0, sdm.StatusInApproval, []byte{0xe2}, sdm.Action{}); err != nil {
		t.Fatalf("recording version 1: %v", err)
	}
	err = repo.RecordFromChain(ctx, m, 3, 1, sdm.StatusInApproval, []byte{0xe3}, sdm.Action{})
	if !errors.Is(err, sdm.ErrVersionDrift) {
		t.Fatalf("recording version 3 after version 1 = %v, want sdm.ErrVersionDrift", err)
	}
}

// TestChainReplayAddsNothing pins replay: the gateway may see the same event
// twice, and a transaction already in a version's trail is recorded once.
func TestChainReplayAddsNothing(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	id := uniqueID("inv")
	m := sampleInvoice(id, newOrg(t))

	v, err := repo.Propose(ctx, m, 0, sdm.StatusDraft)
	if err != nil {
		t.Fatalf("propose: %v", err)
	}

	txHash := []byte{0xf1, 0x01}
	for i := 0; i < 3; i++ {
		if err := repo.RecordFromChain(ctx, m, v, 0, sdm.StatusInApproval, txHash,
			sdm.Action{Remark: "submitted"}); err != nil {
			t.Fatalf("recording the same step (attempt %d): %v", i+1, err)
		}
	}

	got, err := repo.GetVersion(ctx, id, v)
	if err != nil {
		t.Fatalf("get version: %v", err)
	}
	if len(got.TxHashes) != 1 {
		t.Errorf("tx_hashes = %s, want one entry", hexes(got.TxHashes))
	}
	if len(got.Actions) != 1 {
		t.Errorf("actions = %d entries, want 1", len(got.Actions))
	}
	if len(got.Actions) == 1 && string(got.Actions[0].TxHash) != string(txHash) {
		t.Errorf("action tx_hash = %x, want %x", got.Actions[0].TxHash, txHash)
	}
}

// TestTxHashesAppendOnly pins the trail: every transaction a version went
// through, in order, with the last of them on the current row — and no way to
// rewrite it after the fact.
func TestTxHashesAppendOnly(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	id := uniqueID("inv")
	m := sampleInvoice(id, newOrg(t))

	v, err := repo.Propose(ctx, m, 0, sdm.StatusDraft)
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	submitted := []byte{0x01, 0x01}
	approved := []byte{0x01, 0x02}
	if err := repo.RecordFromChain(ctx, m, v, 0, sdm.StatusInApproval, submitted, sdm.Action{}); err != nil {
		t.Fatalf("recording the proposal: %v", err)
	}
	if err := repo.RecordFromChain(ctx, m, v, 0, sdm.StatusApproved, approved,
		sdm.Action{}, sdm.ApplyIfApproved()); err != nil {
		t.Fatalf("recording the approval: %v", err)
	}

	got, err := repo.GetVersion(ctx, id, v)
	if err != nil {
		t.Fatalf("get version: %v", err)
	}
	if len(got.TxHashes) != 2 ||
		string(got.TxHashes[0]) != string(submitted) ||
		string(got.TxHashes[1]) != string(approved) {
		t.Fatalf("tx_hashes = %s, want [%x %x] in that order", hexes(got.TxHashes), submitted, approved)
	}
	cur, err := repo.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if string(cur.TxHash) != string(approved) {
		t.Errorf("current tx_hash = %x, want the last entry %x", cur.TxHash, approved)
	}

	// Behind the repo's back, which is the only way to try: appending is the
	// one edit the guard allows.
	_, err = pool.Exec(ctx,
		`UPDATE invoices_history SET tx_hashes = '{}' WHERE invoice_id = $1 AND version = $2`, id, v)
	if !containsCode(err, "SD006") {
		t.Errorf("shortening tx_hashes = %v, want SD006", err)
	}
	_, err = pool.Exec(ctx,
		`UPDATE invoices_history SET tx_hashes = ARRAY[$3::bytea, $4::bytea]
		  WHERE invoice_id = $1 AND version = $2`, id, v, approved, submitted)
	if !containsCode(err, "SD006") {
		t.Errorf("reordering tx_hashes = %v, want SD006", err)
	}
	_, err = pool.Exec(ctx,
		`UPDATE invoices_history SET tx_hashes = tx_hashes || $3::bytea
		  WHERE invoice_id = $1 AND version = $2`, id, v, []byte{0x01, 0x03})
	if err != nil {
		t.Errorf("appending to tx_hashes was refused: %v", err)
	}
}

// TestDiscardDraft pins the one row that may leave the history table. A draft
// thrown away must not keep its version number, or this organisation would
// allocate the next one and the chain would carry a number it does not have.
func TestDiscardDraft(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	id := uniqueID("inv")
	m := sampleInvoice(id, newOrg(t))

	v, err := repo.Propose(ctx, m, 0, sdm.StatusDraft)
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	if err := repo.DiscardDraft(ctx, id, v); err != nil {
		t.Fatalf("discard draft: %v", err)
	}
	hist, err := repo.History(ctx, id)
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	if len(hist) != 0 {
		t.Errorf("history holds %d versions after discarding the only draft, want 0", len(hist))
	}

	// The number is free again.
	again, err := repo.Propose(ctx, m, 0, sdm.StatusDraft)
	if err != nil {
		t.Fatalf("propose after discarding: %v", err)
	}
	if again != v {
		t.Errorf("version after discarding the draft = %d, want %d reused", again, v)
	}

	// Once it is under approval it is part of the record.
	if err := repo.RecordFromChain(ctx, m, again, 0, sdm.StatusInApproval,
		[]byte{0x02, 0x01}, sdm.Action{}); err != nil {
		t.Fatalf("recording the proposal: %v", err)
	}
	err = repo.DiscardDraft(ctx, id, again)
	if !errors.Is(err, sdm.ErrNotDraft) {
		t.Errorf("discarding a version under approval = %v, want sdm.ErrNotDraft", err)
	}
	if _, err := repo.GetVersion(ctx, id, again); err != nil {
		t.Errorf("the version was deleted anyway: %v", err)
	}
}

// TestChainRejected is a proposal the chain turned down: nothing takes effect,
// the version is kept, and its number is not handed to the next proposal.
func TestChainRejected(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	id := uniqueID("inv")
	m := sampleInvoice(id, newOrg(t))

	v, err := repo.Propose(ctx, m, 0, sdm.StatusDraft)
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	if err := repo.RecordFromChain(ctx, m, v, 0, sdm.StatusInApproval,
		[]byte{0x03, 0x01}, sdm.Action{}); err != nil {
		t.Fatalf("recording the proposal: %v", err)
	}
	if err := repo.RecordFromChain(ctx, m, v, 0, sdm.StatusRejected,
		[]byte{0x03, 0x02}, sdm.Action{Remark: "rejected by the counterparty"},
		sdm.ApplyIfApproved()); err != nil {
		t.Fatalf("recording the rejection: %v", err)
	}

	got, err := repo.GetVersion(ctx, id, v)
	if err != nil {
		t.Fatalf("get version: %v", err)
	}
	if got.Status != sdm.StatusRejected {
		t.Errorf("status = %s, want %s", got.Status, sdm.StatusRejected)
	}
	if got.EffectiveFrom != nil || got.EffectiveTo != nil {
		t.Errorf("a rejected version has a period: %v to %v", got.EffectiveFrom, got.EffectiveTo)
	}
	if _, err := repo.Get(ctx, id); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("Get after a rejection = %v, want pgx.ErrNoRows: nothing took effect", err)
	}

	// A rejected version keeps its number — only a discarded draft gives one
	// back — so the next proposal takes the one after it.
	next, err := repo.Propose(ctx, m, 0, sdm.StatusDraft)
	if err != nil {
		t.Fatalf("propose after a rejection: %v", err)
	}
	if next != v+1 {
		t.Errorf("version after a rejection = %d, want %d: a rejected version is kept", next, v+1)
	}
}

// TestRecordFromChainRejectsDraft pins the one status the chain never carries:
// a draft is the only state that stays inside the organisation that wrote it.
func TestRecordFromChainRejectsDraft(t *testing.T) {
	ctx := ctxActor(t, "dave", "globex")
	repo := registry.NewInvoiceRepo(pool)
	id := uniqueID("inv")
	m := sampleInvoice(id, newOrg(t))

	err := repo.RecordFromChain(ctx, m, 1, 0, sdm.StatusDraft, []byte{0x04, 0x01}, sdm.Action{})
	if !errors.Is(err, sdm.ErrBadStatus) {
		t.Errorf("recording a DRAFT from the chain = %v, want sdm.ErrBadStatus", err)
	}
	for _, s := range []sdm.ProposalStatus{sdm.StatusEffective, sdm.StatusSuperseded} {
		if err := repo.RecordFromChain(ctx, m, 1, 0, s, []byte{0x04, 0x02}, sdm.Action{}); !errors.Is(err, sdm.ErrBadStatus) {
			t.Errorf("recording %s from the chain = %v, want sdm.ErrBadStatus", s, err)
		}
	}
}

// TestChainStaleProposal pins base_version on the chain path: an event written
// against a version that is no longer in effect is refused rather than
// recorded and applied over whatever happened in between.
func TestChainStaleProposal(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	id := uniqueID("inv")
	m := sampleInvoice(id, newOrg(t))
	v1 := applyNew(t, ctx, repo, m)

	// The event says it was written against nothing, but version 1 is in
	// effect.
	next := sampleInvoice(id, m.OrgId)
	next.Amount = "777"
	err := repo.RecordFromChain(ctx, next, v1+1, 0, sdm.StatusApproved, []byte{0x05, 0x01}, sdm.Action{})
	if !errors.Is(err, sdm.ErrStale) {
		t.Fatalf("recording a version based on nothing over version %d = %v, want sdm.ErrStale", v1, err)
	}

	// Based on the version in effect, it is recorded.
	if err := repo.RecordFromChain(ctx, next, v1+1, v1, sdm.StatusApproved,
		[]byte{0x05, 0x02}, sdm.Action{}, sdm.ApplyIfApproved()); err != nil {
		t.Fatalf("recording a version based on %d: %v", v1, err)
	}
	cur, err := repo.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if cur.Version != v1+1 || cur.Invoice.Amount != "777" {
		t.Errorf("current = version %d amount %q, want version %d amount 777",
			cur.Version, cur.Invoice.Amount, v1+1)
	}
}

// TestChainFullReplayTouchesNothing is the rebuild case: an organisation that
// kept its history table and replays the chain over it has to end up where it
// started. Every RecordFromChain is a no-op on its transaction hash, and
// applying a version that is already in effect is accepted and changes
// nothing, so the second pass writes neither a version nor a row.
func TestChainFullReplayTouchesNothing(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	id := uniqueID("inv")
	m := sampleInvoice(id, newOrg(t))
	on := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	submitted := []byte{0x51}
	approved := []byte{0x52}

	// The chain, as four steps: proposed, approved, and the apply the
	// organisation does when it wants the version in effect.
	replay := func() {
		if err := repo.RecordFromChain(ctx, m, 1, 0, sdm.StatusInApproval, submitted,
			sdm.Action{Decision: "SUBMITTED"}); err != nil {
			t.Fatalf("record IN_APPROVAL: %v", err)
		}
		if err := repo.RecordFromChain(ctx, m, 1, 0, sdm.StatusApproved, approved,
			sdm.Action{Decision: "APPROVED"}); err != nil {
			t.Fatalf("record APPROVED: %v", err)
		}
		if err := repo.Apply(ctx, id, 1, sdm.WithEffectiveDate(on)); err != nil {
			t.Fatalf("apply: %v", err)
		}
	}

	replay()
	before, err := repo.History(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	curBefore, err := repo.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	replay()
	after, err := repo.History(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	curAfter, err := repo.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	if len(after) != len(before) {
		t.Fatalf("the replay wrote %d versions, want the %d that were there", len(after), len(before))
	}
	a, b := after[0], before[0]
	if a.Status != b.Status {
		t.Errorf("status %s, was %s", a.Status, b.Status)
	}
	if hexes(a.TxHashes) != hexes(b.TxHashes) {
		t.Errorf("tx_hashes %s, were %s: a replayed step must not be appended", hexes(a.TxHashes), hexes(b.TxHashes))
	}
	if len(a.Actions) != len(b.Actions) {
		t.Errorf("%d actions, were %d", len(a.Actions), len(b.Actions))
	}
	if !equalDatePtr(a.EffectiveFrom, b.EffectiveFrom) || !equalDatePtr(a.EffectiveTo, b.EffectiveTo) {
		t.Errorf("period %v..%v, was %v..%v", a.EffectiveFrom, a.EffectiveTo, b.EffectiveFrom, b.EffectiveTo)
	}
	if curAfter.Version != curBefore.Version || !proto.Equal(curAfter.Invoice, curBefore.Invoice) {
		t.Errorf("the current row changed: version %d, was %d", curAfter.Version, curBefore.Version)
	}
}
