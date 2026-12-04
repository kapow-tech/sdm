package typedtest

import (
	"errors"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/kapow-tech/sdm/exp/typed/registry"
	"github.com/kapow-tech/sdm/pkg/sdm"
)

// The applier's side of the write path: events arriving, arriving again, and
// arriving into a database that holds nothing yet.

// TestApplyStepIsSafeTwice is what makes an event stream replayable. The
// transaction hash on the action is the whole of how it tells: if the
// version's trail already holds it, the step has been recorded.
func TestApplyStepIsSafeTwice(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	m := sampleInvoice(uniqueID("inv"), newOrg(t))

	v, err := repo.ProposeVersion(ctx, m.InvoiceId, m)
	if err != nil {
		t.Fatal(err)
	}
	hash := txHash("twice")
	stepTwice := func() error {
		return repo.ApplyStep(ctx, m.InvoiceId, v, registry.Invoice_SELLER_APPROVED, nil,
			sdm.Action{Decision: "SELLER_OK", TxHash: hash})
	}
	if err := stepTwice(); err != nil {
		t.Fatal(err)
	}
	before, err := repo.GetVersion(ctx, m.InvoiceId, v)
	if err != nil {
		t.Fatal(err)
	}

	// The same event again — a replayed stream, a retried handler.
	if err := stepTwice(); err != nil {
		t.Fatalf("the second call: %v, want nil: a repeated event is not an error", err)
	}
	after, err := repo.GetVersion(ctx, m.InvoiceId, v)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Actions) != len(before.Actions) {
		t.Errorf("%d actions after the replay, want the %d there were",
			len(after.Actions), len(before.Actions))
	}
	if len(after.TxHashes) != 1 {
		t.Errorf("%d transactions recorded, want 1: %s", len(after.TxHashes), hexes(after.TxHashes))
	}

	// And the one that finishes the workflow replays the same way.
	final := sdm.Action{Decision: "BUYER_OK", TxHash: txHash("twice-final")}
	if err := repo.ApplyStep(ctx, m.InvoiceId, v, registry.Invoice_BUYER_APPROVED, nil, final); err != nil {
		t.Fatal(err)
	}
	effective, err := repo.GetVersion(ctx, m.InvoiceId, v)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.ApplyStep(ctx, m.InvoiceId, v, registry.Invoice_BUYER_APPROVED, nil, final); err != nil {
		t.Fatalf("replaying the step that took it effective: %v", err)
	}
	again, err := repo.GetVersion(ctx, m.InvoiceId, v)
	if err != nil {
		t.Fatal(err)
	}
	if len(again.Actions) != len(effective.Actions) {
		t.Errorf("%d actions after replaying the final step, want %d",
			len(again.Actions), len(effective.Actions))
	}
	if !sameInstant(again.EffectiveFrom, effective.EffectiveFrom) {
		t.Errorf("effective_from moved on the replay: %v, want %v",
			again.EffectiveFrom, effective.EffectiveFrom)
	}

	// A step with no transaction hash at all is never a replay: there is
	// nothing to recognise it by, so it is recorded. An unmarked status,
	// because the version has taken effect and its workflow is over.
	if err := repo.ApplyStep(ctx, m.InvoiceId, v, registry.Invoice_SELLER_APPROVED, nil,
		sdm.Action{Decision: "LOCAL"}); err != nil {
		t.Fatal(err)
	}
	last, err := repo.GetVersion(ctx, m.InvoiceId, v)
	if err != nil {
		t.Fatal(err)
	}
	if len(last.Actions) != len(again.Actions)+1 {
		t.Errorf("%d actions after a step with no hash, want %d",
			len(last.Actions), len(again.Actions)+1)
	}
}

// TestPiiCarriedForward is what keeps an organisation's own private values
// across a change somebody else proposed.
func TestPiiCarriedForward(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	m := sampleInvoice(uniqueID("inv"), newOrg(t))
	v1 := newInvoice(t, ctx, repo, m)

	// Another organisation proposes v2. Its event carries the shared values
	// and nothing private — it holds none of ours.
	shared := proto.Clone(m).(*registry.Invoice)
	shared.SellerGst, shared.BuyerName = "", ""
	shared.LineCount = 11
	if err := repo.ApplyStep(ctx, m.InvoiceId, v1+1, registry.Invoice_SELLER_APPROVED, shared,
		sdm.Action{Decision: "SUBMITTED", TxHash: txHash("carry")}); err != nil {
		t.Fatal(err)
	}

	_, draft, err := repo.GetWithOpen(ctx, m.InvoiceId)
	if err != nil {
		t.Fatal(err)
	}
	if draft == nil {
		t.Fatal("no draft was written")
	}
	if draft.Invoice.SellerGst != m.SellerGst || draft.Invoice.BuyerName != m.BuyerName {
		t.Errorf("the private tier was not carried forward: seller_gst %q, buyer_name %q, want %q and %q",
			draft.Invoice.SellerGst, draft.Invoice.BuyerName, m.SellerGst, m.BuyerName)
	}
	if draft.Invoice.LineCount != 11 {
		t.Errorf("line_count is %d, want the 11 the step carried", draft.Invoice.LineCount)
	}
	if got := deref32(draft.BaseVersion); got != v1 {
		t.Errorf("base_version is %d, want %d", got, v1)
	}

	// And it reaches the current row when the version takes effect.
	if err := repo.ApplyStep(ctx, m.InvoiceId, draft.Version, registry.Invoice_BUYER_APPROVED, nil,
		sdm.Action{TxHash: txHash("carry-eff")}); err != nil {
		t.Fatal(err)
	}
	cur, err := repo.Get(ctx, m.InvoiceId)
	if err != nil {
		t.Fatal(err)
	}
	if cur.Invoice.SellerGst != m.SellerGst {
		t.Errorf("the current row's seller_gst is %q, want %q", cur.Invoice.SellerGst, m.SellerGst)
	}
	if cur.Invoice.LineCount != 11 {
		t.Errorf("the current row's line_count is %d, want 11", cur.Invoice.LineCount)
	}
}

// TestRecoveryIntoEmptyDatabase is the case an organisation coming up from
// nothing hits on its very first event: the version does not exist here, and
// the event is the one that ends its workflow.
func TestRecoveryIntoEmptyDatabase(t *testing.T) {
	ctx := ctxActor(t, "bob", "beta")
	repo := registry.NewInvoiceRepo(pool)
	org := newOrg(t)

	t.Run("the first event takes the version effective", func(t *testing.T) {
		m := sampleInvoice(uniqueID("inv"), org)
		shared := proto.Clone(m).(*registry.Invoice)
		shared.SellerGst, shared.BuyerName = "", ""
		if err := repo.ApplyStep(ctx, m.InvoiceId, 1, registry.Invoice_BUYER_APPROVED, shared,
			sdm.Action{Decision: "APPROVED", TxHash: txHash("rec-eff", m.InvoiceId)}); err != nil {
			t.Fatal(err)
		}
		cur, draft, err := repo.GetWithOpen(ctx, m.InvoiceId)
		if err != nil {
			t.Fatal(err)
		}
		if draft != nil {
			t.Error("a draft survived")
		}
		if cur == nil || cur.Version != 1 {
			t.Fatalf("the current row is %v, want version 1", cur)
		}
		v, err := repo.GetVersion(ctx, m.InvoiceId, 1)
		if err != nil {
			t.Fatal(err)
		}
		if v.VersionStatus != sdm.StatusEffective {
			t.Errorf("version_status is %q, want EFFECTIVE", v.VersionStatus)
		}
		if got := deref(v.Source); got != "CHAIN" {
			t.Errorf("source is %q, want CHAIN", got)
		}
		if len(v.Actions) != 1 {
			t.Errorf("%d actions, want the one event", len(v.Actions))
		}
	})

	t.Run("the first event rejects the version", func(t *testing.T) {
		m := sampleInvoice(uniqueID("inv"), org)
		shared := proto.Clone(m).(*registry.Invoice)
		shared.SellerGst, shared.BuyerName = "", ""
		if err := repo.ApplyStep(ctx, m.InvoiceId, 1, registry.Invoice_REFUSED, shared,
			sdm.Action{Decision: "REFUSED", TxHash: txHash("rec-rej", m.InvoiceId)}); err != nil {
			t.Fatal(err)
		}
		// Nothing is in effect, and Get says so by labelling what it returns.
		cur, err := repo.Get(ctx, m.InvoiceId)
		if err != nil {
			t.Fatalf("Get after a refused first version: %v, want the refused version", err)
		}
		if cur.VersionStatus != sdm.StatusRejected {
			t.Errorf("Get returned version_status %q, want REJECTED", cur.VersionStatus)
		}
		if cur.Version != 1 || cur.Invoice.LineCount != m.LineCount {
			t.Errorf("Get returned version %d with line_count %d, want 1 and %d",
				cur.Version, cur.Invoice.LineCount, m.LineCount)
		}
		var live int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM invoices WHERE invoice_id = $1`, m.InvoiceId).Scan(&live); err != nil {
			t.Fatal(err)
		}
		if live != 0 {
			t.Errorf("a refused first version left %d current row(s)", live)
		}
		v, err := repo.GetVersion(ctx, m.InvoiceId, 1)
		if err != nil {
			t.Fatal(err)
		}
		if v.VersionStatus != sdm.StatusRejected {
			t.Errorf("version_status is %q, want REJECTED", v.VersionStatus)
		}
		// The number is kept, so the next proposal is 2.
		next, err := repo.ProposeVersion(ctx, m.InvoiceId, m)
		if err != nil {
			t.Fatal(err)
		}
		if next != 2 {
			t.Errorf("the next version is %d, want 2", next)
		}
	})

	t.Run("a step naming an unknown version with no values", func(t *testing.T) {
		m := sampleInvoice(uniqueID("inv"), org)
		err := repo.ApplyStep(ctx, m.InvoiceId, 1, registry.Invoice_SELLER_APPROVED, nil,
			sdm.Action{TxHash: txHash("rec-bare", m.InvoiceId)})
		if !errors.Is(err, sdm.ErrNoSuchVersion) {
			t.Errorf("err = %v, want ErrNoSuchVersion: there is nothing to write the version from", err)
		}
	})
}

// TestEffectiveDateFromTheApplier is what lets two organisations that have
// seen the same events hold the same periods: the instant comes from the
// event, not from the moment the applier happens to run.
//
// The instants carry a time of day, and the assertions are exact. That is the
// point of the test as much as the provenance is: effective_from is a
// timestamptz stored as given, so an implementation that rounded to a day
// would fail here rather than quietly agreeing.
func TestEffectiveDateFromTheApplier(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	m := sampleInvoice(uniqueID("inv"), newOrg(t))

	// A time that is not now, so "the moment it ran" and "the time it carries"
	// cannot be confused. Whole microseconds: that is a timestamptz's
	// precision, and the comparisons below do not round.
	first := time.Date(2026, 3, 14, 9, 15, 30, 123456000, time.UTC)
	v1, err := repo.ProposeVersion(ctx, m.InvoiceId, m)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.ApplyStep(ctx, m.InvoiceId, v1, registry.Invoice_BUYER_APPROVED, nil,
		sdm.Action{TxHash: txHash("date1")}, sdm.WithEffectiveDate(first)); err != nil {
		t.Fatal(err)
	}

	second := time.Date(2026, 4, 2, 16, 45, 0, 500000000, time.UTC)
	next := proto.Clone(m).(*registry.Invoice)
	next.LineCount = 8
	v2, err := repo.ProposeVersion(ctx, m.InvoiceId, next)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.ApplyStep(ctx, m.InvoiceId, v2, registry.Invoice_BUYER_APPROVED, nil,
		sdm.Action{TxHash: txHash("date2")}, sdm.WithEffectiveDate(second)); err != nil {
		t.Fatal(err)
	}

	one, err := repo.GetVersion(ctx, m.InvoiceId, v1)
	if err != nil {
		t.Fatal(err)
	}
	two, err := repo.GetVersion(ctx, m.InvoiceId, v2)
	if err != nil {
		t.Fatal(err)
	}
	if !sameInstant(one.EffectiveFrom, &first) {
		t.Errorf("v%d took effect on %v, want %v", v1, one.EffectiveFrom, first)
	}
	if !sameInstant(one.EffectiveTo, &second) {
		t.Errorf("v%d closes at %v, want %v", v1, one.EffectiveTo, second)
	}
	if !sameInstant(two.EffectiveFrom, &second) {
		t.Errorf("v%d took effect on %v, want %v", v2, two.EffectiveFrom, second)
	}

	// Which is what AsOf reads. The period is half-open, so its own start
	// belongs to it and its end does not — down to the microsecond.
	for _, tc := range []struct {
		on   time.Time
		want int32
	}{
		{first, v1},
		{second.Add(-time.Microsecond), v1},
		{second, v2},
		{time.Now().UTC(), v2},
	} {
		got, err := repo.AsOf(ctx, m.InvoiceId, tc.on)
		if err != nil {
			t.Fatalf("AsOf %s: %v", tc.on.Format(time.RFC3339Nano), err)
		}
		if got.Version != tc.want {
			t.Errorf("AsOf %s is version %d, want %d",
				tc.on.Format(time.RFC3339Nano), got.Version, tc.want)
		}
	}
	if _, err := repo.AsOf(ctx, m.InvoiceId, first.Add(-time.Microsecond)); err == nil {
		t.Error("AsOf one microsecond before the first version returned a row")
	}

	// Two versions taking effect on the same day, which a DATE column could
	// not hold: it closed the earlier one where the later one opened, both on
	// the same day, leaving the earlier with an empty period that AsOf could
	// never answer with. Now both periods are real and the boundary between
	// them is a time of day.
	third := second.Add(3 * time.Hour)
	if sameDay := third.Year() == second.Year() && third.YearDay() == second.YearDay(); !sameDay {
		t.Fatalf("the fixture is wrong: %s and %s are not the same day", second, third)
	}
	later := proto.Clone(m).(*registry.Invoice)
	later.LineCount = 12
	v3, err := repo.ProposeVersion(ctx, m.InvoiceId, later)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.ApplyStep(ctx, m.InvoiceId, v3, registry.Invoice_BUYER_APPROVED, nil,
		sdm.Action{TxHash: txHash("date3")}, sdm.WithEffectiveDate(third)); err != nil {
		t.Fatal(err)
	}
	twoAgain, err := repo.GetVersion(ctx, m.InvoiceId, v2)
	if err != nil {
		t.Fatal(err)
	}
	three, err := repo.GetVersion(ctx, m.InvoiceId, v3)
	if err != nil {
		t.Fatal(err)
	}
	if !sameInstant(twoAgain.EffectiveFrom, &second) || !sameInstant(twoAgain.EffectiveTo, &third) {
		t.Errorf("v%d holds [%v, %v), want [%v, %v)",
			v2, twoAgain.EffectiveFrom, twoAgain.EffectiveTo, second, third)
	}
	if twoAgain.EffectiveFrom.Equal(*twoAgain.EffectiveTo) {
		t.Errorf("v%d has an empty period at %v", v2, twoAgain.EffectiveFrom)
	}
	if !sameInstant(three.EffectiveFrom, &third) || three.EffectiveTo != nil {
		t.Errorf("v%d holds [%v, %v), want [%v, nil)",
			v3, three.EffectiveFrom, three.EffectiveTo, third)
	}
	for _, tc := range []struct {
		on   time.Time
		want int32
	}{
		{second, v2},
		{third.Add(-time.Microsecond), v2},
		{third, v3},
	} {
		got, err := repo.AsOf(ctx, m.InvoiceId, tc.on)
		if err != nil {
			t.Fatalf("AsOf %s: %v", tc.on.Format(time.RFC3339Nano), err)
		}
		if got.Version != tc.want {
			t.Errorf("AsOf %s is version %d, want %d — both versions took effect on %s",
				tc.on.Format(time.RFC3339Nano), got.Version, tc.want,
				second.Format(time.DateOnly))
		}
	}

	// The periods survive a replay of the same events: the dates are recorded,
	// and a step that repeats one is a no-op.
	if err := repo.ApplyStep(ctx, m.InvoiceId, v1, registry.Invoice_BUYER_APPROVED, nil,
		sdm.Action{TxHash: txHash("date1")}, sdm.WithEffectiveDate(first)); err != nil {
		t.Fatal(err)
	}
	replayed, err := repo.GetVersion(ctx, m.InvoiceId, v1)
	if err != nil {
		t.Fatal(err)
	}
	if !sameInstant(replayed.EffectiveFrom, one.EffectiveFrom) ||
		!sameInstant(replayed.EffectiveTo, one.EffectiveTo) {
		t.Errorf("the replay moved the period: [%v, %v), want [%v, %v)",
			replayed.EffectiveFrom, replayed.EffectiveTo, one.EffectiveFrom, one.EffectiveTo)
	}
	if replayed.VersionStatus != sdm.StatusSuperseded {
		t.Errorf("version_status is %q after the replay, want SUPERSEDED", replayed.VersionStatus)
	}
}

// sameInstant compares two optional instants exactly. It deliberately does not
// round: rounding is what the DATE columns used to do, and a comparison that
// rounded too would pass against an implementation that still truncated.
//
// A timestamptz keeps microseconds, so the values a test asserts on are built
// with whole microseconds — a nanosecond would not survive the round trip, and
// that is Postgres's precision rather than anything sdm chooses.
func sameInstant(a, b *time.Time) bool {
	switch {
	case a == nil && b == nil:
		return true
	case a == nil || b == nil:
		return false
	}
	return a.Equal(*b)
}
