package typedtest

import (
	"context"
	"errors"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/kapow-tech/sdm/exp/typed/registry"
	"github.com/kapow-tech/sdm/pkg/sdm"
)

// Where the markers belong, driven end to end.
//
// Request is a trade instrument and RequestDocuments is the paperwork that
// arrives against it. The marker on Request.Status is on ISSUED — the point
// where the instrument's data is agreed and the thing exists for everybody —
// and not at the end of its business flow. Everything after issuance is a
// status-only step on the version in effect: documents submitted, more asked
// for, documents refused, redeemable, settled.
//
// The documents are the part that keeps changing, so they are their own
// entity, keyed by the request's id, with their own versions. The request's
// data is frozen from issuance and never needs an exception for them.

// requestOf is a Request ready to propose.
func requestOf(id, orgID string) *registry.Request {
	contact := "buyer@example.com"
	return &registry.Request{
		RequestId:     id,
		OrgId:         orgID,
		InstrumentRef: uniqueID("LC"),
		Amount:        "500000",
		BuyerContact:  &contact,
		Status:        registry.Request_CREATED,
	}
}

// requestStep records a status-only step on a Request, which is every step
// after the one that issued it.
func requestStep(t *testing.T, ctx context.Context, repo *registry.RequestRepo,
	id string, v int32, status registry.Request_Status) {
	t.Helper()
	if err := repo.ApplyStep(ctx, id, v, status, nil,
		sdm.Action{Decision: status.String(), TxHash: txHash("req", id, v, status)}); err != nil {
		t.Fatalf("step %s: %v", status, err)
	}
}

// TestParentChildFlow walks the whole life of one instrument.
func TestParentChildFlow(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	requests := registry.NewRequestRepo(pool)
	docs := registry.NewRequestDocumentsRepo(pool)
	org := newOrg(t)
	id := uniqueID("req")

	// ── Created by the buyer ───────────────────────────────────────────────
	m := requestOf(id, org)
	v1, err := requests.ProposeVersion(ctx, id, m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := requests.Get(ctx, id); !errors.Is(err, errNoRows) {
		t.Errorf("Get while the first version is a draft: %v, want no rows", err)
	}

	// ── Buyer checker and issuer maker approve ─────────────────────────────
	// Status-only steps on the draft: the instrument is not agreed yet, so
	// nothing exists for anybody else.
	requestStep(t, ctx, requests, id, v1, registry.Request_BUYER_APPROVED)
	requestStep(t, ctx, requests, id, v1, registry.Request_ISSUER_MAKER_APPROVED)
	draft, err := requests.GetVersion(ctx, id, v1)
	if err != nil {
		t.Fatal(err)
	}
	if draft.VersionStatus != sdm.StatusDraft {
		t.Errorf("version_status is %q after two approvals, want DRAFT: neither value "+
			"carries a marker", draft.VersionStatus)
	}

	// ── A child cannot exist yet ───────────────────────────────────────────
	// The foreign key points at the request's current row, and there is none:
	// proposing the documents is fine, because the history table carries no
	// foreign key, and the step that would take them effective is refused.
	early := &registry.RequestDocuments{
		RequestId:    id,
		DocumentRefs: []string{"doc-early"},
		SubmittedBy:  "seller",
		State:        registry.RequestDocuments_UPLOADED,
	}
	ev, err := docs.ProposeVersion(ctx, id, early)
	if err != nil {
		t.Fatalf("proposing documents against a draft request: %v, want it allowed", err)
	}
	err = docs.ApplyStep(ctx, id, ev, registry.RequestDocuments_SUBMITTED, nil,
		sdm.Action{TxHash: txHash("docs-early", id)})
	if !containsCode(err, "23503") {
		t.Errorf("submitting documents before the request is issued: %v, want a "+
			"foreign-key violation", err)
	}
	if err := docs.DiscardDraft(ctx, id, ev); err != nil {
		t.Fatal(err)
	}

	// ── Issuer checker approves, and the instrument is issued ──────────────
	requestStep(t, ctx, requests, id, v1, registry.Request_ISSUED)
	issued, err := requests.Get(ctx, id)
	if err != nil {
		t.Fatalf("Get after issuance: %v", err)
	}
	if issued.VersionStatus != sdm.StatusEffective || issued.Version != v1 {
		t.Errorf("the request is %q at version %d, want EFFECTIVE at %d",
			issued.VersionStatus, issued.Version, v1)
	}
	if issued.Request.Status != registry.Request_ISSUED {
		t.Errorf("the application's status is %s, want ISSUED", issued.Request.Status)
	}

	// ── Seller uploads documents ───────────────────────────────────────────
	// A status-only step on the request, and a version of its own on the
	// child.
	requestStep(t, ctx, requests, id, v1, registry.Request_DOCS_SUBMITTED)
	first := &registry.RequestDocuments{
		RequestId:    id,
		DocumentRefs: []string{"bill-of-lading", "invoice"},
		SubmittedBy:  "seller",
		State:        registry.RequestDocuments_UPLOADED,
	}
	dv1, err := docs.ProposeVersion(ctx, id, first)
	if err != nil {
		t.Fatal(err)
	}
	if err := docs.ApplyStep(ctx, id, dv1, registry.RequestDocuments_SUBMITTED, nil,
		sdm.Action{TxHash: txHash("docs1", id)}); err != nil {
		t.Fatalf("submitting documents against an issued request: %v", err)
	}
	set, err := docs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(set.RequestDocuments.DocumentRefs) != 2 {
		t.Errorf("%d documents in effect, want 2", len(set.RequestDocuments.DocumentRefs))
	}

	// ── Issuer asks for more documents ─────────────────────────────────────
	requestStep(t, ctx, requests, id, v1, registry.Request_MODIFICATION_REQUESTED)

	// ── Buyer uploads the extra documents ──────────────────────────────────
	// The child is versioned on its own: v2 takes effect and v1 is superseded,
	// while the request stays at v1 throughout.
	requestStep(t, ctx, requests, id, v1, registry.Request_DOCS_SUBMITTED)
	second := proto.Clone(first).(*registry.RequestDocuments)
	second.DocumentRefs = append(second.DocumentRefs, "certificate-of-origin")
	second.SubmittedBy = "buyer"
	dv2, err := docs.ProposeVersion(ctx, id, second)
	if err != nil {
		t.Fatal(err)
	}
	if dv2 != dv1+1 {
		t.Errorf("the second submission is version %d, want %d", dv2, dv1+1)
	}
	if err := docs.ApplyStep(ctx, id, dv2, registry.RequestDocuments_SUBMITTED, nil,
		sdm.Action{TxHash: txHash("docs2", id)}); err != nil {
		t.Fatal(err)
	}
	set, err = docs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if set.Version != dv2 || len(set.RequestDocuments.DocumentRefs) != 3 {
		t.Errorf("the documents are at version %d with %d refs, want %d and 3",
			set.Version, len(set.RequestDocuments.DocumentRefs), dv2)
	}
	wasFirst, err := docs.GetVersion(ctx, id, dv1)
	if err != nil {
		t.Fatal(err)
	}
	if wasFirst.VersionStatus != sdm.StatusSuperseded {
		t.Errorf("the first submission is %q, want SUPERSEDED", wasFirst.VersionStatus)
	}

	// ── Seller checker rejects the documents ───────────────────────────────
	// An ordinary status with no marker. The request stays in effect at v1
	// carrying it, and its data has not moved.
	requestStep(t, ctx, requests, id, v1, registry.Request_DOCS_REJECTED)
	refusedDocs, err := requests.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if refusedDocs.VersionStatus != sdm.StatusEffective || refusedDocs.Version != v1 {
		t.Errorf("after DOCS_REJECTED the request is %q at version %d, want EFFECTIVE at %d: "+
			"what was refused was a submission, not the request",
			refusedDocs.VersionStatus, refusedDocs.Version, v1)
	}
	if refusedDocs.Request.Status != registry.Request_DOCS_REJECTED {
		t.Errorf("the application's status is %s, want DOCS_REJECTED", refusedDocs.Request.Status)
	}
	if refusedDocs.Request.Amount != m.Amount {
		t.Errorf("amount is %q, want %q: the request's data is frozen from issuance",
			refusedDocs.Request.Amount, m.Amount)
	}

	// ── Final approval, then settlement ────────────────────────────────────
	requestStep(t, ctx, requests, id, v1, registry.Request_REDEEMABLE)
	requestStep(t, ctx, requests, id, v1, registry.Request_SETTLED)
	settled, err := requests.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if settled.Version != v1 || settled.Request.Status != registry.Request_SETTLED {
		t.Errorf("the request is at version %d with status %s, want %d and SETTLED",
			settled.Version, settled.Request.Status, v1)
	}

	// One version of the request for its whole life, and one decision per
	// step on it. The flow after issuance produced no versions at all.
	history, err := requests.History(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 1 {
		t.Errorf("%d versions of the request, want 1: everything after issuance was a "+
			"status-only step", len(history))
	}
	if len(history[0].Actions) != 8 {
		t.Errorf("%d decisions on it, want 8 — one per step", len(history[0].Actions))
	}
}

// TestRequestRejectedBeforeIssuance is the other way the parent's workflow can
// end: the issuer checker refuses, nothing takes effect, and the request is
// still an answer to a read.
func TestRequestRejectedBeforeIssuance(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	requests := registry.NewRequestRepo(pool)
	docs := registry.NewRequestDocumentsRepo(pool)
	org := newOrg(t)
	id := uniqueID("req")

	m := requestOf(id, org)
	v1, err := requests.ProposeVersion(ctx, id, m)
	if err != nil {
		t.Fatal(err)
	}
	requestStep(t, ctx, requests, id, v1, registry.Request_BUYER_APPROVED)
	requestStep(t, ctx, requests, id, v1, registry.Request_ISSUER_REJECTED)

	version, err := requests.GetVersion(ctx, id, v1)
	if err != nil {
		t.Fatal(err)
	}
	if version.VersionStatus != sdm.StatusRejected {
		t.Errorf("version_status is %q, want REJECTED", version.VersionStatus)
	}
	var live int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM requests WHERE request_id = $1`, id).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if live != 0 {
		t.Errorf("%d current row(s) for a request that was refused", live)
	}

	// And it is still returned, labelled, rather than looking like a request
	// nobody ever made.
	cur, err := requests.Get(ctx, id)
	if err != nil {
		t.Fatalf("Get on a refused request: %v, want the refused version", err)
	}
	if cur.VersionStatus != sdm.StatusRejected || cur.Version != v1 {
		t.Errorf("Get returned %q at version %d, want REJECTED at %d",
			cur.VersionStatus, cur.Version, v1)
	}
	if cur.Request.Status != registry.Request_ISSUER_REJECTED {
		t.Errorf("the application's status is %s, want ISSUER_REJECTED", cur.Request.Status)
	}

	mine := registry.RequestFilter{OrgId: &org}
	rows, err := requests.List(ctx, mine, registry.RequestOrder{}, sdm.Page{})
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, row := range rows {
		if row.Request.RequestId == id {
			found = true
			if row.VersionStatus != sdm.StatusRejected {
				t.Errorf("List has it as %q, want REJECTED", row.VersionStatus)
			}
		}
	}
	if !found {
		t.Errorf("%s is missing from List", id)
	}

	// Nothing may hang off it: the row the foreign key points at was never
	// written.
	set := &registry.RequestDocuments{
		RequestId:    id,
		DocumentRefs: []string{"doc"},
		SubmittedBy:  "seller",
		State:        registry.RequestDocuments_UPLOADED,
	}
	dv, err := docs.ProposeVersion(ctx, id, set)
	if err != nil {
		t.Fatal(err)
	}
	if err := docs.ApplyStep(ctx, id, dv, registry.RequestDocuments_SUBMITTED, nil,
		sdm.Action{TxHash: txHash("docs-refused", id)}); !containsCode(err, "23503") {
		t.Errorf("documents against a refused request: %v, want a foreign-key violation", err)
	}
}
