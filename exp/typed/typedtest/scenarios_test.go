package typedtest

import (
	"context"
	"errors"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/kapow-tech/sdm/exp/typed/registry"
	"github.com/kapow-tech/sdm/pkg/sdm"
)

// The seven scenarios the layout exists for, one test each, in the order the
// README tells them. Between them they are the whole of the write path: three
// methods, four version statuses, and one rule about who writes the current
// row.
//
// What is deliberately not here is any notion of a transaction being in
// flight. TestScenarioTransactionFails is where that shows: when the
// transaction carrying a change fails, nothing in sdm has to be undone,
// because nothing in sdm moved.

// TestScenarioCreateObject — the API writes a draft and nothing else changes.
func TestScenarioCreateObject(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	m := sampleInvoice(uniqueID("inv"), newOrg(t))

	v, err := repo.ProposeVersion(ctx, m.InvoiceId, m, m)
	if err != nil {
		t.Fatal(err)
	}
	if v != 1 {
		t.Errorf("the first version is %d, want 1", v)
	}

	// Nothing is in effect: the current row is not written by proposing.
	if _, err := repo.Get(ctx, m.InvoiceId); err == nil {
		t.Error("Get found a row for an object whose first version is still a draft")
	}

	// The draft is there, and it is a DRAFT.
	cur, draft, err := repo.GetWithOpen(ctx, m.InvoiceId)
	if err != nil {
		t.Fatal(err)
	}
	if cur != nil {
		t.Error("GetWithOpen returned a current row")
	}
	if draft == nil {
		t.Fatal("GetWithOpen returned no draft")
	}
	if draft.VersionStatus != sdm.StatusDraft {
		t.Errorf("version_status is %q, want DRAFT", draft.VersionStatus)
	}
	if draft.BaseVersion != nil {
		t.Errorf("base_version is %v, want nil: the first version is based on nothing", *draft.BaseVersion)
	}
	if draft.Invoice.Status != registry.Invoice_CREATED {
		t.Errorf("the application's status is %s, want CREATED", draft.Invoice.Status)
	}
	if got := deref(draft.ProposedBy); got != "alice" {
		t.Errorf("proposed_by is %q, want alice", got)
	}
	if got := deref(draft.Source); got != "USER" {
		t.Errorf("source is %q, want USER: this organisation proposed it", got)
	}
	if len(draft.Actions) != 0 {
		t.Errorf("a fresh draft carries %d actions, want none: nothing has happened to it yet",
			len(draft.Actions))
	}
}

// TestScenarioWorkflowStep — a step moves the application's status and leaves
// the version where it is.
func TestScenarioWorkflowStep(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	m := sampleInvoice(uniqueID("inv"), newOrg(t))

	v, err := repo.ProposeVersion(ctx, m.InvoiceId, m, m)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.ApplyStep(ctx, m.InvoiceId, v, registry.Invoice_SELLER_APPROVED, nil,
		sdm.Action{Decision: "SELLER_OK", Remark: "seller signed", TxHash: txHash("s1")}); err != nil {
		t.Fatal(err)
	}

	_, draft, err := repo.GetWithOpen(ctx, m.InvoiceId)
	if err != nil {
		t.Fatal(err)
	}
	if draft.VersionStatus != sdm.StatusDraft {
		t.Errorf("version_status is %q, want DRAFT: SELLER_APPROVED carries no marker", draft.VersionStatus)
	}
	if draft.Invoice.Status != registry.Invoice_SELLER_APPROVED {
		t.Errorf("the application's status is %s, want SELLER_APPROVED", draft.Invoice.Status)
	}
	if len(draft.Actions) != 1 {
		t.Fatalf("%d actions, want 1", len(draft.Actions))
	}
	a := draft.Actions[0]
	if a.Actor != "alice" || a.ActorOrg != "acme" {
		t.Errorf("the action says %q of %q, want alice of acme", a.Actor, a.ActorOrg)
	}
	if a.Remark != "seller signed" {
		t.Errorf("the action's remark is %q, want the one the step carried", a.Remark)
	}
	if a.At.IsZero() {
		t.Error("the action has no time")
	}
	// The remark is on the decision, not on the object: recording it created
	// no version.
	if n := countVersions(t, ctx, repo, m.InvoiceId); n != 1 {
		t.Errorf("%d versions after one step, want 1: a decision is not a version", n)
	}
	if len(draft.TxHashes) != 1 {
		t.Errorf("%d transactions recorded, want 1: %s", len(draft.TxHashes), hexes(draft.TxHashes))
	}
}

// TestScenarioTakesEffect — the step marked (sdm.effective) finishes the
// workflow, and that is the one thing that writes the current row.
func TestScenarioTakesEffect(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	m := sampleInvoice(uniqueID("inv"), newOrg(t))

	v, err := repo.ProposeVersion(ctx, m.InvoiceId, m, m)
	if err != nil {
		t.Fatal(err)
	}
	if got := registry.InvoiceStepOutcome(registry.Invoice_BUYER_APPROVED); got != sdm.StepEffective {
		t.Fatalf("BUYER_APPROVED is %s, want the outcome that finishes a workflow", got)
	}
	if err := repo.ApplyStep(ctx, m.InvoiceId, v, registry.Invoice_BUYER_APPROVED, nil,
		sdm.Action{Decision: "BUYER_OK", TxHash: txHash("eff")}); err != nil {
		t.Fatal(err)
	}

	cur, draft, err := repo.GetWithOpen(ctx, m.InvoiceId)
	if err != nil {
		t.Fatal(err)
	}
	if draft != nil {
		t.Errorf("there is still a draft at version %d", draft.Version)
	}
	if cur == nil {
		t.Fatal("no current row after the version took effect")
	}
	if cur.Version != v {
		t.Errorf("the current row holds version %d, want %d", cur.Version, v)
	}
	if !proto.Equal(cur.Invoice, withStatus(m, registry.Invoice_BUYER_APPROVED)) {
		t.Errorf("the current row is not the version that took effect:\n got %v\nwant %v",
			cur.Invoice, m)
	}
	// Both tiers are on the one row.
	if cur.Invoice.SellerGst != m.SellerGst {
		t.Errorf("seller_gst is %q, want the private value this organisation holds", cur.Invoice.SellerGst)
	}

	version, err := repo.GetVersion(ctx, m.InvoiceId, v)
	if err != nil {
		t.Fatal(err)
	}
	if version.VersionStatus != sdm.StatusEffective {
		t.Errorf("version_status is %q, want EFFECTIVE", version.VersionStatus)
	}
	if version.EffectiveFrom == nil {
		t.Error("the version has no effective_from")
	}
	if version.EffectiveTo != nil {
		t.Errorf("effective_to is %v, want nil while the version is still in effect", *version.EffectiveTo)
	}
}

// TestScenarioChangeAfterEffect — a data change is a new version, and taking
// it effective retires the one before it.
func TestScenarioChangeAfterEffect(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	m := sampleInvoice(uniqueID("inv"), newOrg(t))
	v1 := newInvoice(t, ctx, repo, m)

	next := proto.Clone(m).(*registry.Invoice)
	next.LineCount = 9
	v2, err := repo.ProposeVersion(ctx, m.InvoiceId, m, next)
	if err != nil {
		t.Fatal(err)
	}
	if v2 != v1+1 {
		t.Errorf("the next version is %d, want %d", v2, v1+1)
	}

	// While the draft runs, what is in effect is still v1.
	cur, draft, err := repo.GetWithOpen(ctx, m.InvoiceId)
	if err != nil {
		t.Fatal(err)
	}
	if cur.Version != v1 || cur.Invoice.LineCount != m.LineCount {
		t.Errorf("the current row moved while a draft was open: version %d, line_count %d",
			cur.Version, cur.Invoice.LineCount)
	}
	if draft == nil || draft.Version != v2 {
		t.Fatalf("the draft is %v, want version %d", draft, v2)
	}
	if got := deref32(draft.BaseVersion); got != v1 {
		t.Errorf("base_version is %d, want %d: the draft is a change to the version in effect", got, v1)
	}

	if err := repo.ApplyStep(ctx, m.InvoiceId, v2, registry.Invoice_BUYER_APPROVED, nil,
		sdm.Action{TxHash: txHash("eff2")}); err != nil {
		t.Fatal(err)
	}

	cur, draft, err = repo.GetWithOpen(ctx, m.InvoiceId)
	if err != nil {
		t.Fatal(err)
	}
	if draft != nil {
		t.Error("a draft survived the step that took it effective")
	}
	if cur.Version != v2 || cur.Invoice.LineCount != 9 {
		t.Errorf("the current row holds version %d with line_count %d, want %d and 9",
			cur.Version, cur.Invoice.LineCount, v2)
	}

	// The periods abut: v1 closes where v2 opens, so a date has one answer.
	first, err := repo.GetVersion(ctx, m.InvoiceId, v1)
	if err != nil {
		t.Fatal(err)
	}
	second, err := repo.GetVersion(ctx, m.InvoiceId, v2)
	if err != nil {
		t.Fatal(err)
	}
	if first.VersionStatus != sdm.StatusSuperseded {
		t.Errorf("version %d is %q, want SUPERSEDED", v1, first.VersionStatus)
	}
	if first.EffectiveTo == nil || second.EffectiveFrom == nil ||
		!first.EffectiveTo.Equal(*second.EffectiveFrom) {
		t.Errorf("the periods do not abut: v%d closes at %v, v%d opens at %v",
			v1, first.EffectiveTo, v2, second.EffectiveFrom)
	}
}

// TestScenarioRejectedChange — the workflow ends and the object in effect does
// not move.
func TestScenarioRejectedChange(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	m := sampleInvoice(uniqueID("inv"), newOrg(t))
	v1 := newInvoice(t, ctx, repo, m)

	next := proto.Clone(m).(*registry.Invoice)
	next.LineCount = 99
	v2, err := repo.ProposeVersion(ctx, m.InvoiceId, m, next)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.ApplyStep(ctx, m.InvoiceId, v2, registry.Invoice_REFUSED, nil,
		sdm.Action{Decision: "REFUSED", Remark: "outside the mandate", TxHash: txHash("rej")}); err != nil {
		t.Fatal(err)
	}

	cur, draft, err := repo.GetWithOpen(ctx, m.InvoiceId)
	if err != nil {
		t.Fatal(err)
	}
	if cur.Version != v1 || cur.Invoice.LineCount != m.LineCount {
		t.Errorf("the current row moved on a rejection: version %d, line_count %d",
			cur.Version, cur.Invoice.LineCount)
	}
	if draft != nil {
		t.Errorf("a rejected version is still shown as the open draft (version %d)", draft.Version)
	}

	// It is kept, with the reason on the decision.
	refused, err := repo.GetVersion(ctx, m.InvoiceId, v2)
	if err != nil {
		t.Fatal(err)
	}
	if refused.VersionStatus != sdm.StatusRejected {
		t.Errorf("version_status is %q, want REJECTED", refused.VersionStatus)
	}
	if refused.EffectiveFrom != nil {
		t.Errorf("a rejected version has effective_from %v, want nil: it was never in effect",
			*refused.EffectiveFrom)
	}
	if len(refused.Actions) != 1 || refused.Actions[0].Remark != "outside the mandate" {
		t.Errorf("the reason is not on the decision: %+v", refused.Actions)
	}

	// And the number is not reused: the next proposal is v3.
	v3, err := repo.ProposeVersion(ctx, m.InvoiceId, m, next)
	if err != nil {
		t.Fatal(err)
	}
	if v3 != v2+1 {
		t.Errorf("the next version after a rejection is %d, want %d", v3, v2+1)
	}
}

// TestScenarioVersionFromAnotherOrg — a step naming a version this
// organisation has never seen writes it first.
func TestScenarioVersionFromAnotherOrg(t *testing.T) {
	ctx := ctxActor(t, "bob", "beta")
	repo := registry.NewInvoiceRepo(pool)
	m := sampleInvoice(uniqueID("inv"), newOrg(t))

	// Nothing has been proposed here. The step carries the shared values.
	shared := proto.Clone(m).(*registry.Invoice)
	shared.SellerGst, shared.BuyerName = "", "" // another organisation's to hold
	if err := repo.ApplyStep(ctx, m.InvoiceId, 1, registry.Invoice_SELLER_APPROVED, shared,
		sdm.Action{Decision: "SUBMITTED", TxHash: txHash("other")}); err != nil {
		t.Fatal(err)
	}

	_, draft, err := repo.GetWithOpen(ctx, m.InvoiceId)
	if err != nil {
		t.Fatal(err)
	}
	if draft == nil {
		t.Fatal("the step wrote no draft")
	}
	if got := deref(draft.Source); got != "CHAIN" {
		t.Errorf("source is %q, want CHAIN: another organisation proposed it", got)
	}
	if draft.Invoice.LineCount != m.LineCount {
		t.Errorf("line_count is %d, want the value the step carried (%d)",
			draft.Invoice.LineCount, m.LineCount)
	}
	if draft.Invoice.SellerGst != "" {
		t.Errorf("seller_gst is %q, want empty: this organisation holds no private values for it",
			draft.Invoice.SellerGst)
	}
	if draft.Invoice.Status != registry.Invoice_SELLER_APPROVED {
		t.Errorf("the application's status is %s, want the one the step set", draft.Invoice.Status)
	}
	if len(draft.Actions) != 1 {
		t.Errorf("%d actions, want the one step that wrote it", len(draft.Actions))
	}

	// And it finishes like any other version.
	if err := repo.ApplyStep(ctx, m.InvoiceId, 1, registry.Invoice_BUYER_APPROVED, nil,
		sdm.Action{TxHash: txHash("other2")}); err != nil {
		t.Fatal(err)
	}
	cur, err := repo.Get(ctx, m.InvoiceId)
	if err != nil {
		t.Fatal(err)
	}
	if cur.Version != 1 {
		t.Errorf("the current row holds version %d, want 1", cur.Version)
	}
	if cur.Invoice.SellerGst != "" {
		t.Errorf("seller_gst is %q on the current row, want empty", cur.Invoice.SellerGst)
	}
}

// TestScenarioTransactionFails — the draft stays open and sdm is untouched.
//
// There is nothing for sdm to do here, and that is the point. A failed
// transaction is a fact about the application's outbox; the version is still a
// draft, still the only open one, and still editable. The application retries,
// or a step rejects it.
func TestScenarioTransactionFails(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	m := sampleInvoice(uniqueID("inv"), newOrg(t))

	v, err := repo.ProposeVersion(ctx, m.InvoiceId, m, m)
	if err != nil {
		t.Fatal(err)
	}
	// The transaction that would have carried it never came back. No step was
	// recorded, so nothing in sdm moved.
	_, draft, err := repo.GetWithOpen(ctx, m.InvoiceId)
	if err != nil {
		t.Fatal(err)
	}
	if draft == nil || draft.VersionStatus != sdm.StatusDraft {
		t.Fatalf("the draft is %v, want one that is still a DRAFT", draft)
	}
	if len(draft.TxHashes) != 0 {
		t.Errorf("%d transactions recorded, want none: nothing came back", len(draft.TxHashes))
	}

	// A second proposal is refused: the draft is still the open one.
	if _, err := repo.ProposeVersion(ctx, m.InvoiceId, m, m); !errors.Is(err, sdm.ErrDraftOpen) {
		t.Errorf("a second proposal while the first is open: %v, want ErrDraftOpen", err)
	}

	// The retry carries a new transaction and finishes.
	if err := repo.ApplyStep(ctx, m.InvoiceId, v, registry.Invoice_BUYER_APPROVED, nil,
		sdm.Action{Decision: "APPROVED", TxHash: txHash("retry")}); err != nil {
		t.Fatal(err)
	}
	cur, err := repo.Get(ctx, m.InvoiceId)
	if err != nil {
		t.Fatal(err)
	}
	if cur.Version != v {
		t.Errorf("the current row holds version %d, want %d", cur.Version, v)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Helpers
// ─────────────────────────────────────────────────────────────────────────────

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func deref32(v *int32) int32 {
	if v == nil {
		return 0
	}
	return *v
}

// withStatus is m with the application's status the step left it at, for
// comparing a current row against what was proposed.
func withStatus(m *registry.Invoice, status registry.Invoice_Status) *registry.Invoice {
	out := proto.Clone(m).(*registry.Invoice)
	out.Status = status
	return out
}

func countVersions(t *testing.T, ctx context.Context, repo *registry.InvoiceRepo, id string) int {
	t.Helper()
	vs, err := repo.History(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return len(vs)
}

// day is the date part of a time, which is what effective_from and
// effective_to hold.
func day(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}
