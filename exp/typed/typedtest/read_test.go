package typedtest

import (
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"

	"github.com/kapow-tech/sdm/exp/typed/registry"
	"github.com/kapow-tech/sdm/pkg/sdm"
)

// TestEntityKinds covers the three shapes the generator treats differently,
// against the thing that distinguishes them: an Organisation has no private
// tier, an Invoice has one and the values from both tables come back as one
// object, and a Reminder is local, so nothing ever puts a tx_hash on it.
func TestEntityKinds(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")

	t.Run("shared only", func(t *testing.T) {
		repo := registry.NewOrganisationRepo(pool)
		id := uniqueID("org")
		m := &registry.Organisation{OrgId: id, Name: uniqueID("Name"), Country: "GB", Active: true}
		v, err := repo.Propose(ctx, m, 0, sdm.StatusInApproval)
		if err != nil {
			t.Fatalf("propose: %v", err)
		}
		if err := repo.SetStatus(ctx, id, v, sdm.StatusApproved, sdm.Action{}); err != nil {
			t.Fatal(err)
		}
		if err := repo.Apply(ctx, id, v); err != nil {
			t.Fatalf("apply: %v", err)
		}
		cur, err := repo.Get(ctx, id)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if !proto.Equal(cur.Organisation, m) {
			t.Errorf("round trip:\n got %v\nwant %v", cur.Organisation, m)
		}

		// There is no organisations_private table to read from.
		var exists bool
		if err := pool.QueryRow(ctx,
			"SELECT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_name = 'organisations_private')").
			Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if exists {
			t.Error("organisations_private exists; a shared-only entity should have no private tier")
		}
	})

	t.Run("private tier", func(t *testing.T) {
		repo := registry.NewInvoiceRepo(pool)
		id := uniqueID("inv")
		m := sampleInvoice(id, newOrg(t))
		applyNew(t, ctx, repo, m)

		// The pii fields are in the other table, and Get reads both.
		var gst string
		if err := pool.QueryRow(ctx,
			"SELECT seller_gst FROM invoices_private WHERE invoice_id = $1", id).Scan(&gst); err != nil {
			t.Fatalf("reading the private tier: %v", err)
		}
		if gst != m.SellerGst {
			t.Errorf("invoices_private.seller_gst = %q, want %q", gst, m.SellerGst)
		}
		var n int
		if err := pool.QueryRow(ctx,
			"SELECT count(*) FROM information_schema.columns WHERE table_name = 'invoices' AND column_name = 'seller_gst'").
			Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Error("invoices has a seller_gst column; a (sdm.pii) field belongs to the private tier only")
		}

		cur, err := repo.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if cur.Invoice.SellerGst != m.SellerGst || cur.Invoice.OrgId != m.OrgId {
			t.Errorf("Get returned %v; it should join both tiers", cur.Invoice)
		}
		// Both current tables carry the version.
		var shared, private int32
		if err := pool.QueryRow(ctx, "SELECT version FROM invoices WHERE invoice_id = $1", id).Scan(&shared); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, "SELECT version FROM invoices_private WHERE invoice_id = $1", id).Scan(&private); err != nil {
			t.Fatal(err)
		}
		if shared != private {
			t.Errorf("invoices.version = %d, invoices_private.version = %d: both tiers hold one version", shared, private)
		}
	})

	t.Run("local", func(t *testing.T) {
		repo := registry.NewReminderRepo(pool)
		invRepo := registry.NewInvoiceRepo(pool)
		invID := uniqueID("inv")
		applyNew(t, ctx, invRepo, sampleInvoice(invID, newOrg(t)))

		id := uniqueID("rem")
		priority := int32(2)
		payload := `{"channel": "email"}`
		m := &registry.Reminder{
			ReminderId: id,
			InvoiceId:  invID,
			Body:       "chase the buyer",
			Priority:   &priority,
			DueAt:      mustTimestamp(time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)),
			Payload:    &payload,
		}
		v, err := repo.Propose(ctx, m, 0, sdm.StatusInApproval)
		if err != nil {
			t.Fatalf("propose: %v", err)
		}
		if err := repo.SetStatus(ctx, id, v, sdm.StatusApproved, sdm.Action{}); err != nil {
			t.Fatal(err)
		}
		if err := repo.Apply(ctx, id, v); err != nil {
			t.Fatalf("apply: %v", err)
		}
		cur, err := repo.Get(ctx, id)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if !proto.Equal(cur.Reminder, m) {
			t.Errorf("round trip:\n got %v\nwant %v", cur.Reminder, m)
		}
		if cur.TxHash != nil {
			t.Errorf("tx_hash = %x, want nil: a local entity never goes on chain", cur.TxHash)
		}
		if _, err := pool.Exec(ctx, "SELECT 1 FROM reminders_private"); err == nil {
			t.Error("reminders_private exists; a local entity has one current table")
		}

		// An optional field left unset is NULL, and comes back unset.
		id2 := uniqueID("rem")
		m2 := &registry.Reminder{ReminderId: id2, InvoiceId: invID, Body: "no priority",
			DueAt: mustTimestamp(time.Now().UTC())}
		v2, err := repo.Propose(ctx, m2, 0, sdm.StatusInApproval)
		if err != nil {
			t.Fatalf("propose: %v", err)
		}
		if err := repo.SetStatus(ctx, id2, v2, sdm.StatusApproved, sdm.Action{}); err != nil {
			t.Fatal(err)
		}
		if err := repo.Apply(ctx, id2, v2); err != nil {
			t.Fatal(err)
		}
		cur2, err := repo.Get(ctx, id2)
		if err != nil {
			t.Fatal(err)
		}
		if cur2.Reminder.Priority != nil {
			t.Errorf("priority = %v, want nil", cur2.Reminder.Priority)
		}
		if cur2.Reminder.Payload != nil {
			t.Errorf("payload = %v, want nil", cur2.Reminder.Payload)
		}
		var null bool
		if err := pool.QueryRow(ctx,
			"SELECT priority IS NULL AND payload IS NULL FROM reminders WHERE reminder_id = $1", id2).Scan(&null); err != nil {
			t.Fatal(err)
		}
		if !null {
			t.Error("an unset optional field should be NULL in the column")
		}
	})
}

// TestConstraints checks that the typed columns really do carry the
// constraints the annotations ask for — the whole point of the layout is that
// the database refuses bad data rather than storing it as text.
func TestConstraints(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	orgID := newOrg(t)

	t.Run("check", func(t *testing.T) {
		m := sampleInvoice(uniqueID("inv"), orgID)
		m.Currency = "inr" // (sdm.check) = "currency = upper(currency)"
		if _, err := repo.Propose(ctx, m, 0, sdm.StatusDraft); err == nil {
			t.Error("a lower-case currency was accepted; the CHECK constraint should refuse it")
		}
		m2 := sampleInvoice(uniqueID("inv"), orgID)
		m2.LineCount = -1 // (sdm.check) = "line_count >= 0"
		if _, err := repo.Propose(ctx, m2, 0, sdm.StatusDraft); err == nil {
			t.Error("a negative line_count was accepted; the CHECK constraint should refuse it")
		}
	})

	t.Run("not null", func(t *testing.T) {
		m := sampleInvoice(uniqueID("inv"), orgID)
		m.Metadata = "" // (sdm.json), declared without optional, so NOT NULL
		if _, err := repo.Propose(ctx, m, 0, sdm.StatusDraft); err == nil {
			t.Error("an absent metadata document was accepted; the column is NOT NULL")
		}
	})

	t.Run("foreign key", func(t *testing.T) {
		m := sampleInvoice(uniqueID("inv"), "no-such-org")
		v, err := repo.Propose(ctx, m, 0, sdm.StatusInApproval)
		if err != nil {
			// The history table carries no foreign keys — a proposal naming a
			// party that does not exist has to be storable so it can be
			// rejected. The constraint bites when the version is applied.
			t.Fatalf("propose: %v", err)
		}
		if err := repo.SetStatus(ctx, m.InvoiceId, v, sdm.StatusApproved, sdm.Action{}); err != nil {
			t.Fatal(err)
		}
		if err := repo.Apply(ctx, m.InvoiceId, v); err == nil {
			t.Error("applying a version with a dangling org_id succeeded; the foreign key should refuse it")
		}
	})

	t.Run("unique", func(t *testing.T) {
		orgRepo := registry.NewOrganisationRepo(pool)
		name := uniqueID("Name")
		a := &registry.Organisation{OrgId: uniqueID("org"), Name: name, Country: "IN", Active: true}
		b := &registry.Organisation{OrgId: uniqueID("org"), Name: name, Country: "IN", Active: true}
		for _, m := range []*registry.Organisation{a, b} {
			v, err := orgRepo.Propose(ctx, m, 0, sdm.StatusInApproval)
			if err != nil {
				t.Fatalf("propose %s: %v", m.OrgId, err)
			}
			if err := orgRepo.SetStatus(ctx, m.OrgId, v, sdm.StatusApproved, sdm.Action{}); err != nil {
				t.Fatal(err)
			}
			err = orgRepo.Apply(ctx, m.OrgId, v)
			if m == a && err != nil {
				t.Fatalf("apply the first: %v", err)
			}
			if m == b && err == nil {
				t.Error("two organisations took the same name; (sdm.unique) should refuse the second")
			}
		}
	})
}

// TestListFilterOrderPage covers the read surface List offers: narrowing on an
// indexed column of either tier, sorting either way, and paging.
func TestListFilterOrderPage(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	orgID := newOrg(t)
	gst := uniqueID("GST")

	// Five invoices of one organisation, issued a day apart.
	base := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	var ids []string
	for i := range 5 {
		m := sampleInvoice(uniqueID("inv"), orgID)
		m.SellerGst = gst
		m.IssuedAt = mustTimestamp(base.AddDate(0, 0, i))
		m.LineCount = int64(i)
		applyNew(t, ctx, repo, m)
		ids = append(ids, m.InvoiceId)
	}

	t.Run("filter on a shared column", func(t *testing.T) {
		got, err := repo.List(ctx, registry.InvoiceFilter{OrgId: &orgID}, registry.InvoiceOrder{}, sdm.Page{})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 5 {
			t.Errorf("got %d rows, want 5", len(got))
		}
		total, err := repo.Count(ctx, registry.InvoiceFilter{OrgId: &orgID})
		if err != nil {
			t.Fatal(err)
		}
		if total != 5 {
			t.Errorf("count = %d, want 5", total)
		}
	})

	t.Run("filter on a private column", func(t *testing.T) {
		got, err := repo.List(ctx, registry.InvoiceFilter{SellerGst: &gst}, registry.InvoiceOrder{}, sdm.Page{})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 5 {
			t.Errorf("got %d rows, want 5", len(got))
		}
	})

	t.Run("order and page", func(t *testing.T) {
		order := registry.InvoiceOrder{By: registry.InvoiceOrderByIssuedAt, Desc: true}
		got, err := repo.List(ctx, registry.InvoiceFilter{OrgId: &orgID}, order, sdm.Page{Limit: 2})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 {
			t.Fatalf("got %d rows, want 2", len(got))
		}
		if got[0].Invoice.LineCount != 4 || got[1].Invoice.LineCount != 3 {
			t.Errorf("newest first gave line_counts %d, %d; want 4, 3",
				got[0].Invoice.LineCount, got[1].Invoice.LineCount)
		}
		next, err := repo.List(ctx, registry.InvoiceFilter{OrgId: &orgID}, order, sdm.Page{Limit: 2, Offset: 2})
		if err != nil {
			t.Fatal(err)
		}
		if len(next) != 2 || next[0].Invoice.LineCount != 2 {
			t.Errorf("second page gave %d rows starting at line_count %d; want 2 rows starting at 2",
				len(next), next[0].Invoice.LineCount)
		}
	})

	t.Run("two conditions", func(t *testing.T) {
		got, err := repo.List(ctx,
			registry.InvoiceFilter{OrgId: &orgID, InvoiceId: &ids[0]},
			registry.InvoiceOrder{}, sdm.Page{})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].Invoice.InvoiceId != ids[0] {
			t.Errorf("got %d rows, want just %s", len(got), ids[0])
		}
	})

	t.Run("no match", func(t *testing.T) {
		missing := "no-such-org"
		got, err := repo.List(ctx, registry.InvoiceFilter{OrgId: &missing}, registry.InvoiceOrder{}, sdm.Page{})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 0 {
			t.Errorf("got %d rows, want none", len(got))
		}
	})
}

// TestGetWithOpen covers the three states the combined read distinguishes.
func TestGetWithOpen(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	id := uniqueID("inv")
	m := sampleInvoice(id, newOrg(t))

	t.Run("neither", func(t *testing.T) {
		cur, open, err := repo.GetWithOpen(ctx, "no-such-invoice")
		if err != nil {
			t.Fatal(err)
		}
		if cur != nil || open != nil {
			t.Errorf("got (%v, %v), want (nil, nil)", cur, open)
		}
	})

	v1 := applyNew(t, ctx, repo, m)

	t.Run("current only", func(t *testing.T) {
		cur, open, err := repo.GetWithOpen(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if cur == nil || cur.Version != v1 {
			t.Errorf("current = %v, want version %d", cur, v1)
		}
		if open != nil {
			t.Errorf("open = %v, want nil", open)
		}
	})

	m2 := proto.Clone(m).(*registry.Invoice)
	m2.LineCount = 9
	v2, err := repo.Propose(ctx, m2, v1, sdm.StatusDraft)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("both", func(t *testing.T) {
		cur, open, err := repo.GetWithOpen(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if cur == nil || cur.Version != v1 {
			t.Errorf("current = %v, want version %d", cur, v1)
		}
		if open == nil || open.Version != v2 {
			t.Fatalf("open = %v, want version %d", open, v2)
		}
		if open.Invoice.LineCount != 9 {
			t.Errorf("open snapshot line_count = %d, want 9", open.Invoice.LineCount)
		}
		if cur.Invoice.LineCount != m.LineCount {
			t.Errorf("current line_count = %d, want %d: an open proposal changes nothing",
				cur.Invoice.LineCount, m.LineCount)
		}
	})
}

// TestMissingVersion checks the errors the repo reports for a version that is
// not there to act on.
func TestMissingVersion(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	id := uniqueID("inv")
	m := sampleInvoice(id, newOrg(t))
	v1 := applyNew(t, ctx, repo, m)

	if err := repo.SetStatus(ctx, id, 99, sdm.StatusApproved, sdm.Action{}); !errors.Is(err, sdm.ErrNotOpen) {
		t.Errorf("SetStatus on a version that does not exist: err = %v, want sdm.ErrNotOpen", err)
	}
	// A version the database has applied is no longer the application's to
	// move, which SetStatus reports the same way.
	if err := repo.SetStatus(ctx, id, v1, sdm.StatusDraft, sdm.Action{}); !errors.Is(err, sdm.ErrNotOpen) {
		t.Errorf("SetStatus on an applied version: err = %v, want sdm.ErrNotOpen", err)
	}
	if err := repo.Apply(ctx, id, 99); !errors.Is(err, sdm.ErrNoSuchVersion) {
		t.Errorf("Apply a version that does not exist: err = %v, want sdm.ErrNoSuchVersion", err)
	}
	if _, err := repo.GetVersion(ctx, id, 99); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("GetVersion of a version that does not exist: err = %v, want pgx.ErrNoRows", err)
	}
	if hist, err := repo.History(ctx, "no-such-invoice"); err != nil {
		t.Errorf("History of an object that does not exist: %v", err)
	} else if len(hist) != 0 {
		t.Errorf("History of an object that does not exist = %d versions, want none", len(hist))
	}
}

// TestJSONNormalised documents what a JSONB column does to a document that is
// not already in the form Postgres renders: it survives, but not byte for
// byte. The layout stores JSON as JSONB on purpose — it is queryable and
// validated — and reparsing is the price.
//
// Nothing downstream should compare these fields as text. ApplyFromChain does
// not: it asks the database whether the values are equal, where jsonb
// equality is the document's, so a replayed chain change with a differently
// spelled document is still a no-op.
func TestJSONNormalised(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	id := uniqueID("inv")
	m := sampleInvoice(id, newOrg(t))
	m.Metadata = `{"channel":"api","retries":0}`
	applyNew(t, ctx, repo, m)

	cur, err := repo.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if cur.Invoice.Metadata == m.Metadata {
		t.Skip("this Postgres renders JSONB exactly as it was given; nothing to document")
	}
	var same bool
	if err := pool.QueryRow(ctx, "SELECT $1::jsonb = $2::jsonb", m.Metadata, cur.Invoice.Metadata).Scan(&same); err != nil {
		t.Fatal(err)
	}
	if !same {
		t.Errorf("metadata came back as a different document:\n got %s\nwant %s", cur.Invoice.Metadata, m.Metadata)
	}

	// Which is why replaying it is still a no-op.
	v, err := repo.ApplyFromChain(ctx, m, "carol", "globex", []byte{0x09}, "replay")
	if err != nil {
		t.Fatal(err)
	}
	if v != cur.Version {
		t.Errorf("replay allocated version %d, want the %d already in effect: the comparison "+
			"must be the database's, not a text comparison", v, cur.Version)
	}
}
