package typedtest

import (
	"fmt"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/kapow-tech/sdm/exp/typed/registry"
	"github.com/kapow-tech/sdm/pkg/sdm"
)

// ListWithOpen: one row per object whether or not it has a version in effect.
// List reads the current tables, so an object whose first proposal is still
// being decided on is not in it — which is right for "what is in effect" and
// wrong for a screen that has to show work in progress.

// TestListWithOpen builds one of each case in a single organisation and reads
// them back together.
func TestListWithOpen(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	org := newOrg(t)
	base := uniqueID("inv")
	id := func(i int) string { return fmt.Sprintf("%s-%d", base, i) }

	// 1 — applied, nothing pending.
	a := sampleInvoice(id(1), org)
	a.LineCount = 11
	v1a := applyNew(t, ctx, repo, a)

	// 2 — applied, with a change under review on top of it.
	b := sampleInvoice(id(2), org)
	b.LineCount = 21
	v1b := applyNew(t, ctx, repo, b)
	bOpen := proto.Clone(b).(*registry.Invoice)
	bOpen.LineCount = 22
	v2b, err := repo.Propose(ctx, bOpen, v1b, sdm.StatusInApproval)
	if err != nil {
		t.Fatal(err)
	}

	// 3 — never applied: its first version is still under review.
	c := sampleInvoice(id(3), org)
	c.LineCount = 31
	v1c, err := repo.Propose(ctx, c, 0, sdm.StatusInApproval)
	if err != nil {
		t.Fatal(err)
	}

	// 4 — never applied: its only version was rejected.
	d := sampleInvoice(id(4), org)
	d.LineCount = 41
	v1d, err := repo.Propose(ctx, d, 0, sdm.StatusInApproval, sdm.WithRemark("outside the mandate"))
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.SetStatus(ctx, id(4), v1d, sdm.StatusRejected, sdm.Action{}); err != nil {
		t.Fatal(err)
	}

	// 5 — never applied: still a draft, which has never left this
	// organisation.
	e := sampleInvoice(id(5), org)
	e.LineCount = 51
	v1e, err := repo.Propose(ctx, e, 0, sdm.StatusDraft)
	if err != nil {
		t.Fatal(err)
	}

	// 6 — a change another organisation proposed, under review here with no
	// private values of its own.
	f := sampleInvoice(id(6), org)
	f.LineCount = 61
	if err := repo.RecordFromChain(ctx, f, 1, 0, sdm.StatusInApproval, []byte{0x91},
		sdm.Action{Decision: "SUBMITTED"}); err != nil {
		t.Fatal(err)
	}

	mine := registry.InvoiceFilter{OrgId: &org}
	byID := registry.InvoiceOrder{By: registry.InvoiceOrderByInvoiceId}

	// List sees only the three that have a version in effect — one of which
	// is not in this organisation's own set, so compare counts rather than
	// contents.
	inEffect, err := repo.List(ctx, mine, byID, sdm.Page{})
	if err != nil {
		t.Fatal(err)
	}
	if len(inEffect) != 2 {
		t.Errorf("List returned %d rows, want the 2 with a version in effect", len(inEffect))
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
		version     *int32
		openVersion *int32
		openStatus  sdm.ProposalStatus
		remark      string
		pii         string
		// actions is how many decisions the shown proposal should carry.
		// Propose appends none — it writes the version, it does not decide on
		// it — so only a proposal that has been through SetStatus or arrived
		// from the chain has any.
		actions int
	}
	wants := []want{
		{line: 11, version: &v1a, openStatus: ""},
		{line: 21, version: &v1b, openVersion: &v2b, openStatus: sdm.StatusInApproval},
		{line: 31, openVersion: &v1c, openStatus: sdm.StatusInApproval},
		{line: 41, openVersion: &v1d, openStatus: sdm.StatusRejected, remark: "outside the mandate", actions: 1},
		{line: 51, openVersion: &v1e, openStatus: sdm.StatusDraft},
		{line: 61, openVersion: ptr32(1), openStatus: sdm.StatusInApproval, pii: "-", actions: 1},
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
		if g.OpenStatus != w.openStatus {
			t.Errorf("row %d: OpenStatus %q, want %q", i+1, g.OpenStatus, w.openStatus)
		}
		if w.remark != "" && (g.OpenRemark == nil || *g.OpenRemark != w.remark) {
			t.Errorf("row %d: OpenRemark %v, want %q", i+1, g.OpenRemark, w.remark)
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
				t.Errorf("row %d: seller_gst is empty, want the private tier", i+1)
			}
		}
	}

	// The status filter is how a caller decides what to show. Asking for what
	// is under review leaves out the applied-and-settled object, the draft and
	// the rejection.
	underReview, err := repo.ListWithOpen(ctx,
		registry.InvoiceFilter{OrgId: &org, OpenStatus: []sdm.ProposalStatus{sdm.StatusInApproval}},
		byID, sdm.Page{})
	if err != nil {
		t.Fatal(err)
	}
	if len(underReview) != 3 {
		t.Errorf("under review: %d rows, want 3:\n%s", len(underReview), listedLines(underReview))
	}
	for _, g := range underReview {
		if g.OpenStatus != sdm.StatusInApproval {
			t.Errorf("under review: a row with OpenStatus %q", g.OpenStatus)
		}
	}
	reviewTotal, err := repo.CountWithOpen(ctx,
		registry.InvoiceFilter{OrgId: &org, OpenStatus: []sdm.ProposalStatus{sdm.StatusInApproval}})
	if err != nil {
		t.Fatal(err)
	}
	if int(reviewTotal) != len(underReview) {
		t.Errorf("CountWithOpen = %d, ListWithOpen returned %d", reviewTotal, len(underReview))
	}

	// Hiding drafts and rejections is the same filter, the other way round.
	visible, err := repo.ListWithOpen(ctx,
		registry.InvoiceFilter{OrgId: &org, OpenStatus: []sdm.ProposalStatus{
			sdm.StatusInApproval, sdm.StatusApproved}}, byID, sdm.Page{})
	if err != nil {
		t.Fatal(err)
	}
	if len(visible) != 3 {
		t.Errorf("without drafts or rejections: %d rows, want 3", len(visible))
	}

	// Paging and ordering run over the mix, on the values as shown.
	var paged []registry.InvoiceListed
	for off := int32(0); off < 6; off += 2 {
		page, err := repo.ListWithOpen(ctx, mine, byID, sdm.Page{Limit: 2, Offset: off})
		if err != nil {
			t.Fatal(err)
		}
		if len(page) != 2 {
			t.Fatalf("page at offset %d has %d rows, want 2", off, len(page))
		}
		paged = append(paged, page...)
	}
	if listedLines(paged) != listedLines(got) {
		t.Errorf("paging changed the order:\n got %s\nwant %s", listedLines(paged), listedLines(got))
	}

	desc, err := repo.ListWithOpen(ctx, mine, registry.InvoiceOrder{By: registry.InvoiceOrderByInvoiceId, Desc: true}, sdm.Page{})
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
		out += fmt.Sprintf("    %s line=%d version=%s open=%s/%s\n",
			r.Invoice.InvoiceId, r.Invoice.LineCount, show32(r.Version), show32(r.OpenVersion), r.OpenStatus)
	}
	return out
}

// TestWithOpenMergedMatchesUnmerged checks the two ways ListWithOpen reads a
// page against each other.
//
// A page with a limit is read as two indexed, ordered, limited reads merged; a
// page without one, and any page narrowing on the shown proposal's status, is
// read in one pass over both sources. They are the same statement assembled
// differently, and they have to answer the same — including which rows a page
// holds when several share a sort key, which is what the primary-key tiebreak
// on each side is for.
func TestWithOpenMergedMatchesUnmerged(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	org := newOrg(t)
	base := uniqueID("inv")

	// Six objects, one of each case, and every one with the same issued_at —
	// so the order is decided entirely by the tiebreak and a merge that cut a
	// side differently from the other path would show it.
	for i := 1; i <= 6; i++ {
		m := sampleInvoice(fmt.Sprintf("%s-%d", base, i), org)
		m.LineCount = int64(i)
		switch i {
		case 1:
			applyNew(t, ctx, repo, m)
		case 2:
			v := applyNew(t, ctx, repo, m)
			next := proto.Clone(m).(*registry.Invoice)
			next.LineCount = 20
			if _, err := repo.Propose(ctx, next, v, sdm.StatusInApproval); err != nil {
				t.Fatal(err)
			}
		case 3, 4:
			if _, err := repo.Propose(ctx, m, 0, sdm.StatusInApproval); err != nil {
				t.Fatal(err)
			}
		case 5:
			v, err := repo.Propose(ctx, m, 0, sdm.StatusInApproval)
			if err != nil {
				t.Fatal(err)
			}
			if err := repo.SetStatus(ctx, m.InvoiceId, v, sdm.StatusRejected, sdm.Action{}); err != nil {
				t.Fatal(err)
			}
		case 6:
			if _, err := repo.Propose(ctx, m, 0, sdm.StatusDraft); err != nil {
				t.Fatal(err)
			}
		}
	}

	mine := registry.InvoiceFilter{OrgId: &org}
	underReview := registry.InvoiceFilter{OrgId: &org,
		OpenStatus: []sdm.ProposalStatus{sdm.StatusInApproval}}
	for _, tc := range []struct {
		name   string
		filter registry.InvoiceFilter
		order  registry.InvoiceOrder
	}{
		{"by primary key", mine, registry.InvoiceOrder{By: registry.InvoiceOrderByInvoiceId}},
		{"by primary key, descending", mine, registry.InvoiceOrder{By: registry.InvoiceOrderByInvoiceId, Desc: true}},
		{"by a column every row shares", mine, registry.InvoiceOrder{By: registry.InvoiceOrderByIssuedAt}},
		{"by a column every row shares, descending", mine, registry.InvoiceOrder{By: registry.InvoiceOrderByIssuedAt, Desc: true}},
		{"narrowed to what is under review", underReview, registry.InvoiceOrder{By: registry.InvoiceOrderByIssuedAt}},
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
