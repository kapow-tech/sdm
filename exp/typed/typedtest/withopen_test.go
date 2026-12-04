package typedtest

import (
	"fmt"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/kapow-tech/sdm/exp/typed/registry"
	"github.com/kapow-tech/sdm/pkg/sdm"
)

// ListWithOpen: one row per object, whether or not it has a version in effect.
// List reads the current table, so an object whose first version is still
// going through its workflow is not in it — which is right for "what is in
// effect" and wrong for a screen that has to show work in progress.

// TestListWithOpen builds one of each case in a single organisation and reads
// them back together.
func TestListWithOpen(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	org := newOrg(t)
	base := uniqueID("inv")
	id := func(i int) string { return fmt.Sprintf("%s-%d", base, i) }

	// 1 — in effect, nothing under way.
	a := sampleInvoice(id(1), org)
	a.LineCount = 11
	v1a := newInvoice(t, ctx, repo, a)

	// 2 — in effect, with a change going through its workflow on top of it.
	b := sampleInvoice(id(2), org)
	b.LineCount = 21
	v1b := newInvoice(t, ctx, repo, b)
	bOpen := proto.Clone(b).(*registry.Invoice)
	bOpen.LineCount = 22
	v2b, err := repo.ProposeVersion(ctx, id(2), bOpen)
	if err != nil {
		t.Fatal(err)
	}

	// 3 — never in effect: its first version is still a draft.
	c := sampleInvoice(id(3), org)
	c.LineCount = 31
	v1c, err := repo.ProposeVersion(ctx, id(3), c)
	if err != nil {
		t.Fatal(err)
	}

	// 4 — never in effect, and never will be: its only version was refused.
	// Shown by that version, labelled REJECTED, because an object that was
	// refused is an outcome rather than an absence.
	d := sampleInvoice(id(4), org)
	d.LineCount = 41
	v1d, err := repo.ProposeVersion(ctx, id(4), d)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.ApplyStep(ctx, id(4), v1d, registry.Invoice_REFUSED, nil,
		sdm.Action{Decision: "REFUSED", Remark: "outside the mandate",
			TxHash: txHash("wo-refused")}); err != nil {
		t.Fatal(err)
	}

	// 5 — a draft nobody has stepped on yet.
	e := sampleInvoice(id(5), org)
	e.LineCount = 51
	v1e, err := repo.ProposeVersion(ctx, id(5), e)
	if err != nil {
		t.Fatal(err)
	}

	// 6 — a change another organisation proposed, under way here with no
	// private values of its own.
	f := sampleInvoice(id(6), org)
	f.LineCount = 61
	f.SellerGst, f.BuyerName = "", ""
	if err := repo.ApplyStep(ctx, id(6), 1, registry.Invoice_SELLER_APPROVED, f,
		sdm.Action{Decision: "SUBMITTED", TxHash: txHash("wo-chain")}); err != nil {
		t.Fatal(err)
	}

	mine := registry.InvoiceFilter{OrgId: &org}
	byID := registry.InvoiceOrder{By: registry.InvoiceOrderByInvoiceId}

	// List sees the two with a version in effect, plus the one that was
	// refused: those are the objects that are something rather than pending.
	inEffect, err := repo.List(ctx, mine, byID, sdm.Page{})
	if err != nil {
		t.Fatal(err)
	}
	if len(inEffect) != 3 {
		t.Errorf("List returned %d rows, want 2 in effect and 1 refused", len(inEffect))
	}
	// And only the two when the refused one is not wanted.
	no := false
	onlyEffective, err := repo.List(ctx,
		registry.InvoiceFilter{OrgId: &org, IncludeRejected: &no}, byID, sdm.Page{})
	if err != nil {
		t.Fatal(err)
	}
	if len(onlyEffective) != 2 {
		t.Errorf("List without the refused: %d rows, want 2", len(onlyEffective))
	}

	got, err := repo.ListWithOpen(ctx, mine, byID, sdm.Page{})
	if err != nil {
		t.Fatalf("ListWithOpen: %v", err)
	}
	if len(got) != 6 {
		t.Fatalf("ListWithOpen returned %d rows, want 6:\n%s", len(got), listedLines(got))
	}
	total, err := repo.CountWithOpen(ctx, mine)
	if err != nil {
		t.Fatal(err)
	}
	if total != 6 {
		t.Errorf("CountWithOpen = %d, want 6", total)
	}

	type want struct {
		line        int64
		shown       sdm.VersionStatus
		version     *int32
		openVersion *int32
		openStatus  sdm.VersionStatus
		remark      string
		pii         string
		// actions is how many decisions the shown version should carry.
		// ProposeVersion appends none — it writes the version, it does not
		// decide on it — so only a version a step has reached has any.
		actions int
	}
	wants := []want{
		{line: 11, shown: sdm.StatusEffective, version: &v1a},
		{line: 21, shown: sdm.StatusEffective, version: &v1b,
			openVersion: &v2b, openStatus: sdm.StatusDraft},
		{line: 31, shown: sdm.StatusDraft, openVersion: &v1c, openStatus: sdm.StatusDraft},
		{line: 41, shown: sdm.StatusRejected, openVersion: &v1d, openStatus: sdm.StatusRejected,
			remark: "outside the mandate", actions: 1},
		{line: 51, shown: sdm.StatusDraft, openVersion: &v1e, openStatus: sdm.StatusDraft},
		{line: 61, shown: sdm.StatusDraft, openVersion: ptr32(1), openStatus: sdm.StatusDraft,
			pii: "-", actions: 1},
	}
	for i, w := range wants {
		g := got[i]
		if g.Invoice.LineCount != w.line {
			t.Errorf("row %d: line_count %d, want %d (values come from whichever side has them)",
				i+1, g.Invoice.LineCount, w.line)
		}
		if !equal32(g.Version, w.version) {
			t.Errorf("row %d: Version %v, want %v", i+1, show32(g.Version), show32(w.version))
		}
		if !equal32(g.OpenVersion, w.openVersion) {
			t.Errorf("row %d: OpenVersion %v, want %v", i+1, show32(g.OpenVersion), show32(w.openVersion))
		}
		if g.VersionStatus != w.shown {
			t.Errorf("row %d: VersionStatus %q, want %q", i+1, g.VersionStatus, w.shown)
		}
		if g.OpenStatus != w.openStatus {
			t.Errorf("row %d: OpenStatus %q, want %q", i+1, g.OpenStatus, w.openStatus)
		}
		if w.remark != "" {
			// On the decision, not on the version: a note about a decision is
			// not data about the object, which is why recording one never
			// produces a version.
			if len(g.OpenActions) == 0 || g.OpenActions[0].Remark != w.remark {
				t.Errorf("row %d: the decision's remark is %+v, want %q", i+1, g.OpenActions, w.remark)
			}
		}
		if len(g.OpenActions) != w.actions {
			t.Errorf("row %d: %d OpenActions, want %d", i+1, len(g.OpenActions), w.actions)
		}
		switch w.pii {
		case "-":
			if g.Invoice.SellerGst != "" {
				t.Errorf("row %d: seller_gst %q, want empty — this organisation holds none",
					i+1, g.Invoice.SellerGst)
			}
		default:
			if g.Invoice.SellerGst == "" {
				t.Errorf("row %d: seller_gst is empty, want the private value", i+1)
			}
		}
	}

	// OpenDraft is how a caller decides what to show. Asking for the work in
	// progress leaves out the object that is settled and the one that was
	// refused: neither has anything under way.
	yes := true
	underWay, err := repo.ListWithOpen(ctx,
		registry.InvoiceFilter{OrgId: &org, OpenDraft: &yes}, byID, sdm.Page{})
	if err != nil {
		t.Fatal(err)
	}
	if len(underWay) != 4 {
		t.Errorf("with a draft: %d rows, want 4:\n%s", len(underWay), listedLines(underWay))
	}
	for _, g := range underWay {
		if g.OpenVersion == nil {
			t.Errorf("with a draft: %s has none", g.Invoice.InvoiceId)
		}
	}
	underWayTotal, err := repo.CountWithOpen(ctx,
		registry.InvoiceFilter{OrgId: &org, OpenDraft: &yes})
	if err != nil {
		t.Fatal(err)
	}
	if int(underWayTotal) != len(underWay) {
		t.Errorf("CountWithOpen = %d, ListWithOpen returned %d", underWayTotal, len(underWay))
	}

	// And the other way round: what has no draft — the settled object and the
	// refused one.
	settled, err := repo.ListWithOpen(ctx,
		registry.InvoiceFilter{OrgId: &org, OpenDraft: &no}, byID, sdm.Page{})
	if err != nil {
		t.Fatal(err)
	}
	if len(settled) != 2 {
		t.Errorf("without a draft: %d rows, want 2:\n%s", len(settled), listedLines(settled))
	}
	// Narrowing to what took effect leaves the refused one out of this read
	// too.
	effective, err := repo.ListWithOpen(ctx,
		registry.InvoiceFilter{OrgId: &org, IncludeRejected: &no}, byID, sdm.Page{})
	if err != nil {
		t.Fatal(err)
	}
	if len(effective) != 5 {
		t.Errorf("without the refused: %d rows, want 5:\n%s", len(effective), listedLines(effective))
	}
	for _, row := range effective {
		if row.OpenStatus == sdm.StatusRejected {
			t.Errorf("%s is shown by a rejection in that read", row.Invoice.InvoiceId)
		}
	}

	// Paging and ordering run over the mix, on the values as shown.
	var paged []registry.InvoiceListed
	for off := int32(0); off < int32(len(got)); off += 2 {
		page, err := repo.ListWithOpen(ctx, mine, byID, sdm.Page{Limit: 2, Offset: off})
		if err != nil {
			t.Fatal(err)
		}
		paged = append(paged, page...)
	}
	if listedLines(paged) != listedLines(got) {
		t.Errorf("paging changed the order:\n got %s\nwant %s", listedLines(paged), listedLines(got))
	}

	desc, err := repo.ListWithOpen(ctx, mine,
		registry.InvoiceOrder{By: registry.InvoiceOrderByInvoiceId, Desc: true}, sdm.Page{})
	if err != nil {
		t.Fatal(err)
	}
	for i := range desc {
		if desc[i].Invoice.InvoiceId != got[len(got)-1-i].Invoice.InvoiceId {
			t.Errorf("descending row %d is %s, want %s", i,
				desc[i].Invoice.InvoiceId, got[len(got)-1-i].Invoice.InvoiceId)
		}
	}
}

// TestWithOpenMergedMatchesUnmerged checks the two ways ListWithOpen reads a
// page against each other.
//
// A page with a limit is read as two indexed, ordered, limited reads merged; a
// page without one, and any page narrowing on whether there is a draft, is
// read in one pass over both sources. They are the same statement assembled
// differently, and they have to answer the same — including which rows a page
// holds when several share a sort key, which is what the primary-key tiebreak
// on each side is for.
func TestWithOpenMergedMatchesUnmerged(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	org := newOrg(t)
	base := uniqueID("inv")

	// Five objects, one of each case, and every one with the same issued_at —
	// so the order is decided entirely by the tiebreak and a merge that cut a
	// side differently from the other path would show it.
	for i := 1; i <= 5; i++ {
		m := sampleInvoice(fmt.Sprintf("%s-%d", base, i), org)
		m.LineCount = int64(i)
		switch i {
		case 1:
			newInvoice(t, ctx, repo, m)
		case 2:
			v := newInvoice(t, ctx, repo, m)
			next := proto.Clone(m).(*registry.Invoice)
			next.LineCount = 20
			if _, err := repo.ProposeVersion(ctx, m.InvoiceId, next); err != nil {
				t.Fatal(err)
			}
			_ = v
		case 3, 4:
			if _, err := repo.ProposeVersion(ctx, m.InvoiceId, m); err != nil {
				t.Fatal(err)
			}
		case 5:
			v, err := repo.ProposeVersion(ctx, m.InvoiceId, m)
			if err != nil {
				t.Fatal(err)
			}
			step(t, ctx, repo, m.InvoiceId, v, registry.Invoice_SELLER_APPROVED)
		}
	}

	mine := registry.InvoiceFilter{OrgId: &org}
	yes := true
	underWay := registry.InvoiceFilter{OrgId: &org, OpenDraft: &yes}
	for _, tc := range []struct {
		name   string
		filter registry.InvoiceFilter
		order  registry.InvoiceOrder
	}{
		{"by primary key", mine, registry.InvoiceOrder{By: registry.InvoiceOrderByInvoiceId}},
		{"by primary key, descending", mine, registry.InvoiceOrder{By: registry.InvoiceOrderByInvoiceId, Desc: true}},
		{"by a column every row shares", mine, registry.InvoiceOrder{By: registry.InvoiceOrderByIssuedAt}},
		{"by a column every row shares, descending", mine, registry.InvoiceOrder{By: registry.InvoiceOrderByIssuedAt, Desc: true}},
		{"narrowed to the work in progress", underWay, registry.InvoiceOrder{By: registry.InvoiceOrderByIssuedAt}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// One pass over both sources: no limit to cut either side to.
			all, err := repo.ListWithOpen(ctx, tc.filter, tc.order, sdm.Page{})
			if err != nil {
				t.Fatal(err)
			}
			// The same read as a merge of two limited ones, a page at a time.
			var merged []registry.InvoiceListed
			for off := int32(0); off < int32(len(all)); off += 2 {
				page, err := repo.ListWithOpen(ctx, tc.filter, tc.order, sdm.Page{Limit: 2, Offset: off})
				if err != nil {
					t.Fatal(err)
				}
				merged = append(merged, page...)
			}
			if listedLines(merged) != listedLines(all) {
				t.Errorf("the merged read and the single pass disagree:\n merged %s\n  whole %s",
					listedLines(merged), listedLines(all))
			}
			// And in one page, which is the shape a screen asks for.
			one, err := repo.ListWithOpen(ctx, tc.filter, tc.order, sdm.Page{Limit: int32(len(all))})
			if err != nil {
				t.Fatal(err)
			}
			if listedLines(one) != listedLines(all) {
				t.Errorf("one limited page and the single pass disagree:\n limited %s\n   whole %s",
					listedLines(one), listedLines(all))
			}
		})
	}
}

func ptr32(v int32) *int32 { return &v }

func equal32(a, b *int32) bool {
	switch {
	case a == nil && b == nil:
		return true
	case a == nil || b == nil:
		return false
	}
	return *a == *b
}

func show32(v *int32) string {
	if v == nil {
		return "nil"
	}
	return fmt.Sprint(*v)
}

// listedLines renders a with-open page for a failure message.
func listedLines(rows []registry.InvoiceListed) string {
	out := ""
	for _, r := range rows {
		out += fmt.Sprintf("    %s line=%d shown=%s version=%s open=%s/%s\n",
			r.Invoice.InvoiceId, r.Invoice.LineCount, r.VersionStatus,
			show32(r.Version), show32(r.OpenVersion), r.OpenStatus)
	}
	return out
}
