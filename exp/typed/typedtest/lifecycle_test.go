package typedtest

import (
	"errors"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/kapow-tech/sdm/exp/typed/registry"
	"github.com/kapow-tech/sdm/pkg/sdm"
)

// The rules, one test each: what the three methods refuse, and what the two
// triggers refuse to anything that writes behind them.
//
// The trigger tests write with pool.Exec rather than through the repo, because
// the repo is exactly what is not supposed to be needed for the rule to hold.
// They check the SQLSTATE, since nothing translated the error for them.

// TestOneOpenDraft is the rule the whole lifecycle rests on: a draft at a
// time, so "the draft" is always a thing that can be named.
func TestOneOpenDraft(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	m := sampleInvoice(uniqueID("inv"), newOrg(t))

	v1, err := repo.ProposeVersion(ctx, m.InvoiceId, m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.ProposeVersion(ctx, m.InvoiceId, m); !errors.Is(err, sdm.ErrDraftOpen) {
		t.Errorf("a second draft: %v, want ErrDraftOpen", err)
	}

	// Finishing the first frees the object for the next one.
	if err := repo.ApplyStep(ctx, m.InvoiceId, v1, registry.Invoice_BUYER_APPROVED, nil,
		sdm.Action{TxHash: txHash("one-open")}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.ProposeVersion(ctx, m.InvoiceId, m); err != nil {
		t.Errorf("a draft after the last one took effect: %v", err)
	}
}

// TestFirstProposalsRace is the same rule where there is no row to lock yet:
// two first proposals of one object, and one of them has to lose.
func TestFirstProposalsRace(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	m := sampleInvoice(uniqueID("inv"), newOrg(t))

	const racers = 4
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		won  int
		lost int
		odd  []error
	)
	for range racers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := repo.ProposeVersion(ctx, m.InvoiceId, m)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				won++
			case errors.Is(err, sdm.ErrDraftOpen):
				lost++
			default:
				odd = append(odd, err)
			}
		}()
	}
	wg.Wait()
	if len(odd) > 0 {
		t.Fatalf("a racer failed with something other than ErrDraftOpen: %v", odd)
	}
	if won != 1 || lost != racers-1 {
		t.Errorf("%d proposals won and %d lost, want 1 and %d", won, lost, racers-1)
	}
	if n := countVersions(t, ctx, repo, m.InvoiceId); n != 1 {
		t.Errorf("%d versions after the race, want 1", n)
	}
}

// TestUpdateDraftPII is the one write that changes values without a step: the
// private tier is local, so correcting it needs nobody's agreement — and no
// new version.
func TestUpdateDraftPII(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	m := sampleInvoice(uniqueID("inv"), newOrg(t))

	v, err := repo.ProposeVersion(ctx, m.InvoiceId, m)
	if err != nil {
		t.Fatal(err)
	}
	fixed := proto.Clone(m).(*registry.Invoice)
	fixed.BuyerName = "Roberta Buyer"
	if err := repo.UpdateDraftPII(ctx, m.InvoiceId, v, fixed); err != nil {
		t.Fatal(err)
	}

	_, draft, err := repo.GetWithOpen(ctx, m.InvoiceId)
	if err != nil {
		t.Fatal(err)
	}
	if draft.Invoice.BuyerName != "Roberta Buyer" {
		t.Errorf("buyer_name is %q, want the corrected one", draft.Invoice.BuyerName)
	}
	if draft.Invoice.SellerGst != m.SellerGst {
		t.Errorf("seller_gst is %q, want %q: the call replaces every private column",
			draft.Invoice.SellerGst, m.SellerGst)
	}
	if n := countVersions(t, ctx, repo, m.InvoiceId); n != 1 {
		t.Errorf("%d versions after correcting the private tier, want 1", n)
	}
	if len(draft.Actions) != 0 {
		t.Errorf("%d actions, want none: correcting private data is not a decision", len(draft.Actions))
	}

	// Once the version is in effect it holds what took effect.
	if err := repo.ApplyStep(ctx, m.InvoiceId, v, registry.Invoice_BUYER_APPROVED, nil,
		sdm.Action{TxHash: txHash("pii")}); err != nil {
		t.Fatal(err)
	}
	if err := repo.UpdateDraftPII(ctx, m.InvoiceId, v, fixed); !errors.Is(err, sdm.ErrNotDraft) {
		t.Errorf("correcting a version in effect: %v, want ErrNotDraft", err)
	}
	cur, err := repo.Get(ctx, m.InvoiceId)
	if err != nil {
		t.Fatal(err)
	}
	if cur.Invoice.BuyerName != "Roberta Buyer" {
		t.Errorf("the current row has buyer_name %q, want the corrected one that took effect",
			cur.Invoice.BuyerName)
	}
}

// TestStepOnEffectiveVersion is the second of ApplyStep's two shapes: the
// application's status moves on an object whose data does not.
func TestStepOnEffectiveVersion(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	m := sampleInvoice(uniqueID("inv"), newOrg(t))
	v := newInvoice(t, ctx, repo, m)

	// A step carrying data is refused: that is a new version's job.
	changed := proto.Clone(m).(*registry.Invoice)
	changed.LineCount = 42
	err := repo.ApplyStep(ctx, m.InvoiceId, v, registry.Invoice_SELLER_APPROVED, changed,
		sdm.Action{TxHash: txHash("eff-data")})
	if !errors.Is(err, sdm.ErrStepNotAllowed) {
		t.Errorf("a step carrying data on a version in effect: %v, want ErrStepNotAllowed", err)
	}

	// A step carrying only a status is recorded, and the current row follows.
	step(t, ctx, repo, m.InvoiceId, v, registry.Invoice_SELLER_APPROVED)
	cur, err := repo.Get(ctx, m.InvoiceId)
	if err != nil {
		t.Fatal(err)
	}
	if cur.Invoice.Status != registry.Invoice_SELLER_APPROVED {
		t.Errorf("the current row's status is %s, want the one the step wrote", cur.Invoice.Status)
	}
	if cur.Invoice.LineCount != m.LineCount {
		t.Errorf("line_count is %d, want %d: a step on an effective version changes no data",
			cur.Invoice.LineCount, m.LineCount)
	}
	version, err := repo.GetVersion(ctx, m.InvoiceId, v)
	if err != nil {
		t.Fatal(err)
	}
	if version.VersionStatus != sdm.StatusEffective {
		t.Errorf("version_status is %q, want EFFECTIVE still", version.VersionStatus)
	}
	if len(version.Actions) != 2 {
		t.Errorf("%d actions, want 2: the one that took it effective and this one", len(version.Actions))
	}
}

// TestFrozenDataRefused walks the guard's third rule over the three statuses it
// applies to.
func TestFrozenDataRefused(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	org := newOrg(t)

	// One object in each state: in effect, superseded, and rejected.
	effective := sampleInvoice(uniqueID("inv"), org)
	v1 := newInvoice(t, ctx, repo, effective)

	superseded := sampleInvoice(uniqueID("inv"), org)
	sv1 := newInvoice(t, ctx, repo, superseded)
	next := proto.Clone(superseded).(*registry.Invoice)
	next.LineCount = 7
	sv2, err := repo.ProposeVersion(ctx, superseded.InvoiceId, next)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.ApplyStep(ctx, superseded.InvoiceId, sv2, registry.Invoice_BUYER_APPROVED, nil,
		sdm.Action{TxHash: txHash("sup")}); err != nil {
		t.Fatal(err)
	}

	rejected := sampleInvoice(uniqueID("inv"), org)
	rv, err := repo.ProposeVersion(ctx, rejected.InvoiceId, rejected)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.ApplyStep(ctx, rejected.InvoiceId, rv, registry.Invoice_REFUSED, nil,
		sdm.Action{TxHash: txHash("ref")}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name    string
		id      string
		version int32
		sql     string
	}{
		{"data of the version in effect", effective.InvoiceId, v1,
			`UPDATE invoices_history SET line_count = 11 WHERE invoice_id = $1 AND version = $2`},
		{"data of a superseded version", superseded.InvoiceId, sv1,
			`UPDATE invoices_history SET line_count = 11 WHERE invoice_id = $1 AND version = $2`},
		{"the application's status of a superseded version", superseded.InvoiceId, sv1,
			`UPDATE invoices_history SET status = 'CREATED' WHERE invoice_id = $1 AND version = $2`},
		{"data of a rejected version", rejected.InvoiceId, rv,
			`UPDATE invoices_history SET line_count = 11 WHERE invoice_id = $1 AND version = $2`},
		{"the remark of the version in effect", effective.InvoiceId, v1,
			`UPDATE invoices_history SET remark = 'edited' WHERE invoice_id = $1 AND version = $2`},
		{"when a version took effect", effective.InvoiceId, v1,
			`UPDATE invoices_history SET effective_from = TIMESTAMPTZ '2020-01-01 00:00:00Z' WHERE invoice_id = $1 AND version = $2`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := pool.Exec(ctx, tc.sql, tc.id, tc.version)
			if !containsCode(err, "SD004") {
				t.Errorf("err = %v, want SD004", err)
			}
		})
	}

	// And the one thing that may still change on an effective version.
	if _, err := pool.Exec(ctx,
		`UPDATE invoices_history SET status = 'SELLER_APPROVED' WHERE invoice_id = $1 AND version = $2`,
		effective.InvoiceId, v1); err != nil {
		t.Errorf("writing the application's status on a version in effect: %v, want it allowed", err)
	}
}

// TestTransitionsRefused walks the guard's list of allowed moves.
func TestTransitionsRefused(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	org := newOrg(t)

	draft := sampleInvoice(uniqueID("inv"), org)
	dv, err := repo.ProposeVersion(ctx, draft.InvoiceId, draft)
	if err != nil {
		t.Fatal(err)
	}

	done := sampleInvoice(uniqueID("inv"), org)
	ev := newInvoice(t, ctx, repo, done)

	refused := sampleInvoice(uniqueID("inv"), org)
	rv, err := repo.ProposeVersion(ctx, refused.InvoiceId, refused)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.ApplyStep(ctx, refused.InvoiceId, rv, registry.Invoice_REFUSED, nil,
		sdm.Action{TxHash: txHash("t-ref")}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name    string
		id      string
		version int32
		to      string
	}{
		{"a draft cannot jump to SUPERSEDED", draft.InvoiceId, dv, "SUPERSEDED"},
		{"a version in effect cannot go back to DRAFT", done.InvoiceId, ev, "DRAFT"},
		{"a version in effect cannot be rejected behind the repo's back", done.InvoiceId, ev, "REJECTED"},
		{"a rejected version cannot be reopened", refused.InvoiceId, rv, "DRAFT"},
		{"a rejected version cannot take effect", refused.InvoiceId, rv, "EFFECTIVE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := pool.Exec(ctx,
				`UPDATE invoices_history SET version_status = $3 WHERE invoice_id = $1 AND version = $2`,
				tc.id, tc.version, tc.to)
			if !containsCode(err, "SD003") {
				t.Errorf("err = %v, want SD003", err)
			}
		})
	}

	t.Run("a version is born a DRAFT", func(t *testing.T) {
		_, err := pool.Exec(ctx, `
			INSERT INTO invoices_history (
			  invoice_id, version, org_id, amount, currency, line_count, disputed,
			  doc_hash, issued_at, tags, kind, lines, metadata, status, version_status
			) VALUES ($1, 99, $2, 1, 'INR', 0, false, '\x00', NOW(), '{}', 'GOODS',
			  '[]'::jsonb, '{}'::jsonb, 'CREATED', 'EFFECTIVE')`,
			draft.InvoiceId, org)
		if !containsCode(err, "SD003") {
			t.Errorf("err = %v, want SD003", err)
		}
	})
}

// TestTrailsAppendOnly covers the two columns that record what happened: a
// step may be added, and what was recorded cannot be edited.
func TestTrailsAppendOnly(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	m := sampleInvoice(uniqueID("inv"), newOrg(t))
	v, err := repo.ProposeVersion(ctx, m.InvoiceId, m)
	if err != nil {
		t.Fatal(err)
	}
	step(t, ctx, repo, m.InvoiceId, v, registry.Invoice_SELLER_APPROVED)

	for _, tc := range []struct {
		name, sql, code string
	}{
		{"rewriting a transaction",
			`UPDATE invoices_history SET tx_hashes = ARRAY['\xdead'::bytea] WHERE invoice_id = $1 AND version = $2`,
			"SD006"},
		{"dropping a transaction",
			`UPDATE invoices_history SET tx_hashes = '{}' WHERE invoice_id = $1 AND version = $2`,
			"SD006"},
		{"rewriting a decision",
			`UPDATE invoices_history SET actions = '[{"decision": "INVENTED"}]'::jsonb WHERE invoice_id = $1 AND version = $2`,
			"SD007"},
		{"dropping a decision",
			`UPDATE invoices_history SET actions = '[]'::jsonb WHERE invoice_id = $1 AND version = $2`,
			"SD007"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := pool.Exec(ctx, tc.sql, m.InvoiceId, v)
			if !containsCode(err, tc.code) {
				t.Errorf("err = %v, want %s", err, tc.code)
			}
		})
	}

	t.Run("appending is allowed", func(t *testing.T) {
		if _, err := pool.Exec(ctx, `
			UPDATE invoices_history
			   SET tx_hashes = tx_hashes || '\xfeed'::bytea,
			       actions = actions || '[{"decision": "NOTED"}]'::jsonb
			 WHERE invoice_id = $1 AND version = $2`, m.InvoiceId, v); err != nil {
			t.Errorf("appending to both trails: %v", err)
		}
	})
}

// TestCurrentRowCannotDrift is the drift check: the current table is derived
// data, and a row that does not hold the version it names is refused however
// it is written.
func TestCurrentRowCannotDrift(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	m := sampleInvoice(uniqueID("inv"), newOrg(t))
	v := newInvoice(t, ctx, repo, m)

	t.Run("an in-place edit of a value", func(t *testing.T) {
		_, err := pool.Exec(ctx,
			`UPDATE invoices SET line_count = 11 WHERE invoice_id = $1`, m.InvoiceId)
		if !containsCode(err, "SD005") {
			t.Errorf("err = %v, want SD005", err)
		}
	})

	t.Run("an in-place edit of a private value", func(t *testing.T) {
		_, err := pool.Exec(ctx,
			`UPDATE invoices SET seller_gst = 'XXX' WHERE invoice_id = $1`, m.InvoiceId)
		if !containsCode(err, "SD005") {
			t.Errorf("err = %v, want SD005", err)
		}
	})

	t.Run("naming a version that does not exist", func(t *testing.T) {
		_, err := pool.Exec(ctx,
			`UPDATE invoices SET version = 99 WHERE invoice_id = $1`, m.InvoiceId)
		if !containsCode(err, "SD001") {
			t.Errorf("err = %v, want SD001", err)
		}
	})

	t.Run("naming a version that is not in effect", func(t *testing.T) {
		next := proto.Clone(m).(*registry.Invoice)
		next.LineCount = 5
		v2, err := repo.ProposeVersion(ctx, m.InvoiceId, next)
		if err != nil {
			t.Fatal(err)
		}
		_, err = pool.Exec(ctx,
			`UPDATE invoices SET version = $2 WHERE invoice_id = $1`, m.InvoiceId, v2)
		if !containsCode(err, "SD005") {
			t.Errorf("err = %v, want SD005", err)
		}
		if err := repo.DiscardDraft(ctx, m.InvoiceId, v2); err != nil {
			t.Fatal(err)
		}
	})

	// The row is still the version that took effect.
	cur, err := repo.Get(ctx, m.InvoiceId)
	if err != nil {
		t.Fatal(err)
	}
	if cur.Version != v || cur.Invoice.LineCount != m.LineCount {
		t.Errorf("the current row drifted: version %d, line_count %d", cur.Version, cur.Invoice.LineCount)
	}
}

// TestDiscardDraft is the one thing that removes a row from the history, and
// it only ever removes a draft.
func TestDiscardDraft(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	m := sampleInvoice(uniqueID("inv"), newOrg(t))

	v, err := repo.ProposeVersion(ctx, m.InvoiceId, m)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.DiscardDraft(ctx, m.InvoiceId, v); err != nil {
		t.Fatal(err)
	}
	if n := countVersions(t, ctx, repo, m.InvoiceId); n != 0 {
		t.Errorf("%d versions after discarding the only draft, want 0", n)
	}

	// The number goes back to the next proposal, so the numbers this
	// organisation allocates stay the ones the chain will carry.
	again, err := repo.ProposeVersion(ctx, m.InvoiceId, m)
	if err != nil {
		t.Fatal(err)
	}
	if again != v {
		t.Errorf("the next proposal is version %d, want %d back", again, v)
	}

	if err := repo.ApplyStep(ctx, m.InvoiceId, again, registry.Invoice_BUYER_APPROVED, nil,
		sdm.Action{TxHash: txHash("disc")}); err != nil {
		t.Fatal(err)
	}
	if err := repo.DiscardDraft(ctx, m.InvoiceId, again); !errors.Is(err, sdm.ErrNotDraft) {
		t.Errorf("discarding a version in effect: %v, want ErrNotDraft", err)
	}
}

// TestStaleDraft is the check that keeps a draft from quietly discarding a
// change that took effect while it was being decided on.
//
// One draft per object is what makes it unreachable today: the only way the
// object can move is a draft taking effect, and there is only one. The check
// is there because that is the invariant the layout rests on rather than a
// consequence of it — widen the open-draft index to (id, field_group) and the
// situation becomes ordinary — so the test builds it by hand, which is the
// only way to build it at all.
func TestStaleDraft(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	m := sampleInvoice(uniqueID("inv"), newOrg(t))
	v1 := newInvoice(t, ctx, repo, m)

	next := proto.Clone(m).(*registry.Invoice)
	next.LineCount = 2
	v2, err := repo.ProposeVersion(ctx, m.InvoiceId, next)
	if err != nil {
		t.Fatal(err)
	}

	// A draft's data is editable, base_version included, so this is a write
	// the guard allows: it says the draft was a change to a version that is
	// not the one in effect.
	if _, err := pool.Exec(ctx, `
		UPDATE invoices_history SET base_version = 99
		 WHERE invoice_id = $1 AND version = $2`, m.InvoiceId, v2); err != nil {
		t.Fatal(err)
	}

	err = repo.ApplyStep(ctx, m.InvoiceId, v2, registry.Invoice_BUYER_APPROVED, nil,
		sdm.Action{TxHash: txHash("stale")})
	if !errors.Is(err, sdm.ErrStale) {
		t.Fatalf("taking a draft effective that was based on another version: %v, want ErrStale", err)
	}

	// And nothing moved: the whole step is one transaction.
	cur, err := repo.Get(ctx, m.InvoiceId)
	if err != nil {
		t.Fatal(err)
	}
	if cur.Version != v1 {
		t.Errorf("the current row holds version %d, want %d", cur.Version, v1)
	}
	version, err := repo.GetVersion(ctx, m.InvoiceId, v2)
	if err != nil {
		t.Fatal(err)
	}
	if version.VersionStatus != sdm.StatusDraft {
		t.Errorf("the draft is %q, want DRAFT still", version.VersionStatus)
	}
	if len(version.Actions) != 0 {
		t.Errorf("%d actions on the refused step, want none: it was rolled back", len(version.Actions))
	}
}

// TestMarkersDecideTheOutcome reads the markers off both fixtures' status
// enums. Invoice has one value of each kind; Mandate has one that finishes a
// workflow and two that end it, and the one that finishes is not the last
// declared — so nothing can be inferring the outcome from the order.
func TestMarkersDecideTheOutcome(t *testing.T) {
	for _, tc := range []struct {
		status registry.Invoice_Status
		want   sdm.StepOutcome
	}{
		{registry.Invoice_STATUS_UNSPECIFIED, sdm.StepOngoing},
		{registry.Invoice_CREATED, sdm.StepOngoing},
		{registry.Invoice_SELLER_APPROVED, sdm.StepOngoing},
		{registry.Invoice_BUYER_APPROVED, sdm.StepEffective},
		{registry.Invoice_REFUSED, sdm.StepRejected},
	} {
		if got := registry.InvoiceStepOutcome(tc.status); got != tc.want {
			t.Errorf("InvoiceStepOutcome(%s) = %s, want %s", tc.status, got, tc.want)
		}
	}
	for _, tc := range []struct {
		state registry.Mandate_State
		want  sdm.StepOutcome
	}{
		{registry.Mandate_REQUESTED, sdm.StepOngoing},
		{registry.Mandate_ACTIVE, sdm.StepEffective},
		{registry.Mandate_DECLINED, sdm.StepRejected},
		{registry.Mandate_WITHDRAWN, sdm.StepRejected},
	} {
		if got := registry.MandateStepOutcome(tc.state); got != tc.want {
			t.Errorf("MandateStepOutcome(%s) = %s, want %s", tc.state, got, tc.want)
		}
	}
}

// TestMandateLifecycle drives the second marked entity end to end, so the
// generated code is exercised for an enum whose markers sit elsewhere — and
// for an entity whose foreign key points at an unversioned one.
func TestMandateLifecycle(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	ledgers := registry.NewLedgerRepo(pool)
	mandates := registry.NewMandateRepo(pool)

	ledgerID := uniqueID("ledger")
	if err := ledgers.Insert(ctx, &registry.Ledger{
		LedgerId:   ledgerID,
		AccountRef: "acct-1",
		OrgId:      newOrg(t),
		Label:      uniqueID("Label"),
		Currency:   "INR",
		Balance:    10,
	}); err != nil {
		t.Fatal(err)
	}

	id := uniqueID("mandate")
	holder := "Holder One"
	m := &registry.Mandate{
		MandateId:  id,
		LedgerId:   ledgerID,
		StatusNote: "requested by the buyer",
		Holder:     &holder,
		State:      registry.Mandate_REQUESTED,
	}
	v, err := mandates.ProposeVersion(ctx, id, m)
	if err != nil {
		t.Fatal(err)
	}

	// WITHDRAWN ends the workflow without the version taking effect.
	if err := mandates.ApplyStep(ctx, id, v, registry.Mandate_WITHDRAWN, nil,
		sdm.Action{TxHash: txHash("mandate-w")}); err != nil {
		t.Fatal(err)
	}
	withdrawn, err := mandates.Get(ctx, id)
	if err != nil {
		t.Fatalf("Get after a withdrawal: %v, want the withdrawn version", err)
	}
	if withdrawn.VersionStatus != sdm.StatusRejected {
		t.Errorf("version_status is %q, want REJECTED: WITHDRAWN carries that marker",
			withdrawn.VersionStatus)
	}

	// And a second attempt goes through.
	v2, err := mandates.ProposeVersion(ctx, id, m)
	if err != nil {
		t.Fatal(err)
	}
	if err := mandates.ApplyStep(ctx, id, v2, registry.Mandate_ACTIVE, nil,
		sdm.Action{TxHash: txHash("mandate-a")}); err != nil {
		t.Fatal(err)
	}
	cur, err := mandates.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if cur.VersionStatus != sdm.StatusEffective {
		t.Errorf("version_status is %q, want EFFECTIVE", cur.VersionStatus)
	}
	if cur.Mandate.State != registry.Mandate_ACTIVE {
		t.Errorf("state is %s, want ACTIVE", cur.Mandate.State)
	}
	if cur.Mandate.Holder == nil || *cur.Mandate.Holder != holder {
		t.Errorf("holder is %v, want %q: the private tier is on the current row", cur.Mandate.Holder, holder)
	}
}

// TestMarkedStatusNeedsADraft is the other half of the marker rule: a value
// that ends a workflow can only end a draft's.
//
// Once a version has taken effect there is nothing left to end. A value that
// would reject it cannot — the object exists, and rows elsewhere may already
// point at it — and one that would take it effective has nothing to do. The
// rest of a business flow is unmarked statuses, which is what the test above
// this one exercises.
func TestMarkedStatusNeedsADraft(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	m := sampleInvoice(uniqueID("inv"), newOrg(t))
	v := newInvoice(t, ctx, repo, m)

	before, err := repo.GetVersion(ctx, m.InvoiceId, v)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		status registry.Invoice_Status
	}{
		{"rejecting the version in effect", registry.Invoice_REFUSED},
		{"taking the version in effect effective again", registry.Invoice_BUYER_APPROVED},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := repo.ApplyStep(ctx, m.InvoiceId, v, tc.status, nil,
				sdm.Action{Decision: tc.status.String(), TxHash: txHash("marked", tc.name)})
			if !errors.Is(err, sdm.ErrMarkedNotDraft) {
				t.Fatalf("err = %v, want ErrMarkedNotDraft", err)
			}
			// And nothing was written: not the status, not the trail.
			after, err := repo.GetVersion(ctx, m.InvoiceId, v)
			if err != nil {
				t.Fatal(err)
			}
			if after.VersionStatus != before.VersionStatus {
				t.Errorf("version_status became %q, want %q", after.VersionStatus, before.VersionStatus)
			}
			if after.Invoice.Status != before.Invoice.Status {
				t.Errorf("the application's status became %s, want %s",
					after.Invoice.Status, before.Invoice.Status)
			}
			if len(after.Actions) != len(before.Actions) {
				t.Errorf("%d actions, want the %d there were", len(after.Actions), len(before.Actions))
			}
			if len(after.TxHashes) != len(before.TxHashes) {
				t.Errorf("%d transactions, want the %d there were",
					len(after.TxHashes), len(before.TxHashes))
			}
		})
	}

	// Replaying the event that did end the workflow is still a no-op, decided
	// by its hash before any of the above is considered.
	if err := repo.ApplyStep(ctx, m.InvoiceId, v, registry.Invoice_BUYER_APPROVED, nil,
		sdm.Action{Decision: "APPROVED", TxHash: txHash("inv", m.InvoiceId, v)}); err != nil {
		t.Errorf("replaying the step that took it effective: %v, want nil", err)
	}
}

// TestRejectedStaysVisible is what keeps an object that never took effect from
// looking like an object that was never proposed.
//
// A rejection is an outcome, and an outcome is a thing to show. So every read
// falls back to the last version rejected on an object that has nothing in
// effect and nothing under way — labelled REJECTED, so a caller can tell it
// apart — and Filter.IncludeRejected = false is how a screen that only wants
// what took effect says so.
func TestRejectedStaysVisible(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	org := newOrg(t)

	// One object refused outright, and one refused on top of a version that
	// is in effect.
	refused := sampleInvoice(uniqueID("inv"), org)
	refused.LineCount = 7
	rv, err := repo.ProposeVersion(ctx, refused.InvoiceId, refused)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.ApplyStep(ctx, refused.InvoiceId, rv, registry.Invoice_REFUSED, nil,
		sdm.Action{Decision: "REFUSED", TxHash: txHash("vis-r1")}); err != nil {
		t.Fatal(err)
	}

	settled := sampleInvoice(uniqueID("inv"), org)
	settled.LineCount = 8
	sv1 := newInvoice(t, ctx, repo, settled)
	later := proto.Clone(settled).(*registry.Invoice)
	later.LineCount = 99
	sv2, err := repo.ProposeVersion(ctx, settled.InvoiceId, later)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.ApplyStep(ctx, settled.InvoiceId, sv2, registry.Invoice_REFUSED, nil,
		sdm.Action{Decision: "REFUSED", TxHash: txHash("vis-r2")}); err != nil {
		t.Fatal(err)
	}

	t.Run("a first version refused outright is shown", func(t *testing.T) {
		cur, err := repo.Get(ctx, refused.InvoiceId)
		if err != nil {
			t.Fatalf("Get: %v, want the refused version", err)
		}
		if cur.VersionStatus != sdm.StatusRejected {
			t.Errorf("version_status is %q, want REJECTED", cur.VersionStatus)
		}
		if cur.Version != rv || cur.Invoice.LineCount != 7 {
			t.Errorf("version %d with line_count %d, want %d and 7", cur.Version, cur.Invoice.LineCount, rv)
		}
		if cur.Invoice.SellerGst != refused.SellerGst {
			t.Errorf("seller_gst is %q, want the private value: it is on the history row too",
				cur.Invoice.SellerGst)
		}
	})

	t.Run("a later version refused shows the one in effect", func(t *testing.T) {
		cur, err := repo.Get(ctx, settled.InvoiceId)
		if err != nil {
			t.Fatal(err)
		}
		if cur.VersionStatus != sdm.StatusEffective {
			t.Errorf("version_status is %q, want EFFECTIVE", cur.VersionStatus)
		}
		if cur.Version != sv1 || cur.Invoice.LineCount != 8 {
			t.Errorf("version %d with line_count %d, want %d and 8", cur.Version, cur.Invoice.LineCount, sv1)
		}
		_, open, err := repo.GetWithOpen(ctx, settled.InvoiceId)
		if err != nil {
			t.Fatal(err)
		}
		if open != nil {
			t.Errorf("GetWithOpen showed version %d as pending: a refusal on top of the "+
				"version in effect is history, not something waiting", open.Version)
		}
	})

	mine := registry.InvoiceFilter{OrgId: &org}
	t.Run("list shows both, labelled", func(t *testing.T) {
		rows, err := repo.List(ctx, mine, registry.InvoiceOrder{}, sdm.Page{})
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]sdm.VersionStatus{}
		for _, row := range rows {
			got[row.Invoice.InvoiceId] = row.VersionStatus
		}
		if got[refused.InvoiceId] != sdm.StatusRejected {
			t.Errorf("List has %s as %q, want REJECTED", refused.InvoiceId, got[refused.InvoiceId])
		}
		if got[settled.InvoiceId] != sdm.StatusEffective {
			t.Errorf("List has %s as %q, want EFFECTIVE", settled.InvoiceId, got[settled.InvoiceId])
		}
		total, err := repo.Count(ctx, mine)
		if err != nil {
			t.Fatal(err)
		}
		if int(total) != len(rows) {
			t.Errorf("Count = %d, List returned %d", total, len(rows))
		}
	})

	t.Run("the filter leaves the refused one out", func(t *testing.T) {
		no := false
		only := registry.InvoiceFilter{OrgId: &org, IncludeRejected: &no}
		rows, err := repo.List(ctx, only, registry.InvoiceOrder{}, sdm.Page{})
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			if row.Invoice.InvoiceId == refused.InvoiceId {
				t.Errorf("%s is in a list that asked for only what took effect", refused.InvoiceId)
			}
			if row.VersionStatus != sdm.StatusEffective {
				t.Errorf("%s is %q in that list", row.Invoice.InvoiceId, row.VersionStatus)
			}
		}
		total, err := repo.Count(ctx, only)
		if err != nil {
			t.Fatal(err)
		}
		if int(total) != len(rows) {
			t.Errorf("Count = %d, List returned %d", total, len(rows))
		}
	})

	t.Run("ListWithOpen shows it as a rejection and not as a draft", func(t *testing.T) {
		rows, err := repo.ListWithOpen(ctx, mine, registry.InvoiceOrder{}, sdm.Page{})
		if err != nil {
			t.Fatal(err)
		}
		var seen bool
		for _, row := range rows {
			if row.Invoice.InvoiceId != refused.InvoiceId {
				continue
			}
			seen = true
			if row.VersionStatus != sdm.StatusRejected || row.OpenStatus != sdm.StatusRejected {
				t.Errorf("shown as %q / open %q, want REJECTED and REJECTED",
					row.VersionStatus, row.OpenStatus)
			}
			if row.Version != nil {
				t.Errorf("Version is %d, want nil: nothing is in effect", *row.Version)
			}
			if row.OpenVersion == nil || *row.OpenVersion != rv {
				t.Errorf("OpenVersion is %v, want %d", row.OpenVersion, rv)
			}
		}
		if !seen {
			t.Errorf("%s is missing from ListWithOpen:\n%s", refused.InvoiceId, listedLines(rows))
		}

		// And asking for only the work in progress leaves it out: it is not
		// in progress, it is over.
		yes := true
		underWay, err := repo.ListWithOpen(ctx,
			registry.InvoiceFilter{OrgId: &org, OpenDraft: &yes}, registry.InvoiceOrder{}, sdm.Page{})
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range underWay {
			if row.Invoice.InvoiceId == refused.InvoiceId {
				t.Errorf("%s is in a list of the work in progress", refused.InvoiceId)
			}
		}
	})
}
