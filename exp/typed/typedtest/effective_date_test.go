package typedtest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"

	"github.com/kapow-tech/sdm/exp/typed/registry"
	"github.com/kapow-tech/sdm/pkg/sdm"
)

// TestApplyWithEffectiveDate applies with a date the caller names rather than
// the one the proposal asked for or the day the apply runs on. The date is in
// the future on every day the test could run, so "it took today's date" and
// "it took the caller's" cannot look alike.
//
// It is the applier's decision, not the proposer's: v2 is proposed asking for
// one date and applied with another, and the one the apply names is what the
// period starts at and what AsOf answers from.
func TestApplyWithEffectiveDate(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	id := uniqueID("inv")
	m := sampleInvoice(id, newOrg(t))

	today := time.Now().UTC().Truncate(24 * time.Hour)
	on1 := today.AddDate(0, 0, 30)
	on2 := today.AddDate(0, 0, 60)
	// What v2's proposer asked for, which the apply overrides.
	asked := today.AddDate(0, 0, 45)

	v1 := applyNew(t, ctx, repo, m, sdm.WithEffectiveDate(on1))

	m2 := proto.Clone(m).(*registry.Invoice)
	m2.LineCount = 7
	v2, err := repo.Propose(ctx, m2, v1, sdm.StatusInApproval, sdm.WithEffectiveFrom(asked))
	if err != nil {
		t.Fatalf("propose v2: %v", err)
	}
	if err := repo.SetStatus(ctx, id, v2, sdm.StatusApproved, sdm.Action{}); err != nil {
		t.Fatalf("approve v2: %v", err)
	}
	if err := repo.Apply(ctx, id, v2, sdm.WithEffectiveDate(on2)); err != nil {
		t.Fatalf("apply v2: %v", err)
	}

	// The two periods abut at the date the second apply named, and nothing
	// kept the date the proposal asked for.
	want := []string{
		day(on1) + ".." + day(on2),
		day(on2) + "..",
	}
	if got := periods(t, ctx, repo, id); !equalStrings(got, want) {
		t.Errorf("periods = %v, want %v (v2 asked for %s)", got, want, day(asked))
	}

	// And AsOf reads the same dates: the version in effect changes on the day
	// the apply named, not on the day it ran or the day the proposer wanted.
	for _, tc := range []struct {
		on   time.Time
		want int32
	}{
		{on1, v1},
		{asked, v1},
		{on2.AddDate(0, 0, -1), v1},
		{on2, v2},
	} {
		got, err := repo.AsOf(ctx, id, tc.on)
		if err != nil {
			t.Fatalf("AsOf %s: %v", day(tc.on), err)
		}
		if got.Version != tc.want {
			t.Errorf("AsOf %s = version %d, want %d", day(tc.on), got.Version, tc.want)
		}
	}
	// Before the first apply's date the Invoice was not in effect at all —
	// including today, although both versions are applied and current.
	for _, on := range []time.Time{today, on1.AddDate(0, 0, -1)} {
		if _, err := repo.AsOf(ctx, id, on); !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("AsOf %s: err = %v, want pgx.ErrNoRows", day(on), err)
		}
	}
}

// TestEffectiveDateSurvivesRebuild is why the date is the caller's to give: an
// organisation that lost its database and replays the chain has to land on the
// periods the chain carries, not on the dates of the catch-up.
//
// It applies two versions from chain events, each naming its date, records the
// periods, then forgets the Invoice entirely and replays the same two events
// with the same dates. The periods have to come back identical — which they
// cannot if an apply writes the day it runs on.
func TestEffectiveDateSurvivesRebuild(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewInvoiceRepo(pool)
	id := uniqueID("inv")
	m := sampleInvoice(id, newOrg(t))
	m2 := proto.Clone(m).(*registry.Invoice)
	m2.LineCount = 11

	on1 := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	on2 := time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC)
	tx1 := []byte{0xc0, 0x01}
	tx2 := []byte{0xc0, 0x02}

	// The chain, replayed from nothing twice over.
	replay := func(t *testing.T) []string {
		t.Helper()
		if v, err := repo.ApplyFromChain(ctx, m, "bob", "globex", tx1, "v1 on chain",
			sdm.WithEffectiveDate(on1)); err != nil || v != 1 {
			t.Fatalf("ApplyFromChain v1 = %d, %v; want version 1", v, err)
		}
		if v, err := repo.ApplyFromChain(ctx, m2, "bob", "globex", tx2, "v2 on chain",
			sdm.WithEffectiveDate(on2)); err != nil || v != 2 {
			t.Fatalf("ApplyFromChain v2 = %d, %v; want version 2", v, err)
		}
		return periods(t, ctx, repo, id)
	}

	first := replay(t)
	want := []string{
		day(on1) + ".." + day(on2),
		day(on2) + "..",
	}
	if !equalStrings(first, want) {
		t.Fatalf("periods = %v, want %v", first, want)
	}

	forgetInvoice(t, id)
	if second := replay(t); !equalStrings(second, first) {
		t.Errorf("periods after the rebuild = %v, want the %v the first run produced", second, first)
	}
}

// forgetInvoice deletes every row of one Invoice, in both current tables and
// in the history table, so the next version proposed for that id is version 1
// again. It is the test's stand-in for an organisation starting from an empty
// database — and it writes behind the repo's back on purpose: nothing in the
// generated API drops a history that has versions in effect.
func forgetInvoice(t *testing.T, id string) {
	t.Helper()
	ctx := context.Background()
	for _, table := range []string{"invoices_private", "invoices", "invoices_history"} {
		if _, err := pool.Exec(ctx, "DELETE FROM "+table+" WHERE invoice_id = $1", id); err != nil {
			t.Fatalf("clearing %s: %v", table, err)
		}
	}
}

// periods renders an Invoice's history as one "from..to" per version, oldest
// first, with an open end left empty. Dates compare as text so a failure
// prints what the database holds rather than two lists of pointers.
func periods(t *testing.T, ctx context.Context, repo *registry.InvoiceRepo, id string) []string {
	t.Helper()
	hist, err := repo.History(ctx, id)
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	out := make([]string, 0, len(hist))
	for _, h := range hist {
		out = append(out, fmt.Sprintf("%s..%s", dayPtr(h.EffectiveFrom), dayPtr(h.EffectiveTo)))
	}
	return out
}

// day and dayPtr render a date the way the DATE columns hold it: no clock, no
// zone, and "" for a date the row does not have.
func day(t time.Time) string { return t.UTC().Format(time.DateOnly) }

func dayPtr(t *time.Time) string {
	if t == nil {
		return ""
	}
	return day(*t)
}

func equalStrings(a, b []string) bool {
	return strings.Join(a, "|") == strings.Join(b, "|")
}
