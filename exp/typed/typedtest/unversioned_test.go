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

// Ledger is (sdm.versioned) = false with a private tier, Device is
// unversioned and local, and Mandate is versioned and points at Ledger. With
// Organisation, Invoice and Reminder that is every combination of
// (sdm.local) x (sdm.versioned), and both foreign-key directions between a
// versioned entity and an unversioned one.

// TestUnversionedTables is the shape of it: an unversioned entity has its
// current tables and nothing else — no history table, no triggers on the
// tables it does have, and no version column on them.
func TestUnversionedTables(t *testing.T) {
	ctx := context.Background()

	for _, tc := range []struct {
		table   string
		history bool
	}{
		{"ledgers", false},
		{"ledgers_private", false},
		{"devices", false},
		{"mandates", true},
		{"mandates_history", true},
	} {
		var exists bool
		if err := pool.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM information_schema.tables
			                 WHERE table_schema = 'public' AND table_name = $1)`,
			tc.table).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if !exists {
			t.Errorf("table %s does not exist", tc.table)
		}
	}
	for _, table := range []string{"ledgers_history", "devices_history"} {
		var exists bool
		if err := pool.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM information_schema.tables
			                 WHERE table_schema = 'public' AND table_name = $1)`,
			table).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if exists {
			t.Errorf("table %s exists: an unversioned entity should have no history table", table)
		}
	}

	// No version column, and no trigger, on either unversioned table.
	for _, table := range []string{"ledgers", "ledgers_private", "devices"} {
		var hasVersion bool
		if err := pool.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM information_schema.columns
			                 WHERE table_name = $1 AND column_name = 'version')`,
			table).Scan(&hasVersion); err != nil {
			t.Fatal(err)
		}
		if hasVersion {
			t.Errorf("%s has a version column", table)
		}
		var triggers int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM pg_trigger tg
			   JOIN pg_class c ON c.oid = tg.tgrelid
			  WHERE c.relname = $1 AND NOT tg.tgisinternal`,
			table).Scan(&triggers); err != nil {
			t.Fatal(err)
		}
		if triggers != 0 {
			t.Errorf("%s has %d trigger(s): an unversioned entity has no lifecycle to enforce", table, triggers)
		}
	}
}

// TestUnversionedWrites walks the whole write surface of an unversioned
// entity with two tiers: the four verbs, both tables, and what each one
// refuses.
func TestUnversionedWrites(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewLedgerRepo(pool)
	orgID := newOrg(t)
	id := uniqueID("led")
	m := &registry.Ledger{
		LedgerId:   id,
		AccountRef: "AC-" + id,
		OrgId:      orgID,
		Label:      uniqueID("label"),
		Currency:   "INR",
		Balance:    5000,
	}

	// Insert writes both tiers, and the row is readable straight away: there
	// is no proposal to approve and no version to apply.
	txHash := []byte{0xab, 0xcd}
	if err := repo.Insert(ctx, m, sdm.WithTxHash(txHash), sdm.WithRemark("opened")); err != nil {
		t.Fatalf("insert: %v", err)
	}
	got, err := repo.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !proto.Equal(got.Ledger, m) {
		t.Errorf("get returned %v, want %v", got.Ledger, m)
	}
	if string(got.TxHash) != string(txHash) {
		t.Errorf("tx_hash = %x, want %x", got.TxHash, txHash)
	}
	if got.Remark == nil || *got.Remark != "opened" {
		t.Errorf("remark = %v, want \"opened\"", got.Remark)
	}

	// A second insert of the same object is a unique violation on the primary
	// key, which is how a caller learns it is already there.
	if err := repo.Insert(ctx, m); err == nil {
		t.Error("inserting the same Ledger twice was allowed")
	}

	// Update replaces both tiers.
	m2 := proto.Clone(m).(*registry.Ledger)
	m2.Balance = 7000
	m2.AccountRef = "AC2-" + id
	if err := repo.Update(ctx, m2); err != nil {
		t.Fatalf("update: %v", err)
	}
	got, err = repo.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Ledger.Balance != 7000 || got.Ledger.AccountRef != "AC2-"+id {
		t.Errorf("after update: balance %d, account_ref %q", got.Ledger.Balance, got.Ledger.AccountRef)
	}
	// And it says so when there is nothing to update.
	missing := proto.Clone(m).(*registry.Ledger)
	missing.LedgerId = uniqueID("led")
	if err := repo.Update(ctx, missing); !errors.Is(err, sdm.ErrNoSuchObject) {
		t.Errorf("updating a Ledger that is not there: err = %v, want sdm.ErrNoSuchObject", err)
	}

	// Upsert does not mind either way.
	m3 := proto.Clone(m2).(*registry.Ledger)
	m3.Balance = 9000
	if err := repo.Upsert(ctx, m3); err != nil {
		t.Fatalf("upsert over an existing row: %v", err)
	}
	fresh := proto.Clone(m).(*registry.Ledger)
	fresh.LedgerId = uniqueID("led")
	fresh.Label = uniqueID("label")
	if err := repo.Upsert(ctx, fresh); err != nil {
		t.Fatalf("upsert of a new row: %v", err)
	}

	// The column constraints are the whole of what guards it: there is no
	// proposal for anything to reject first.
	bad := proto.Clone(m).(*registry.Ledger)
	bad.LedgerId = uniqueID("led")
	bad.Label = uniqueID("label")
	bad.Balance = -1
	if err := repo.Insert(ctx, bad); !containsCode(err, "23514") {
		t.Errorf("inserting a negative balance: err = %v, want a CHECK violation", err)
	}
	bad.Balance = 1
	bad.Currency = "inr"
	if err := repo.Insert(ctx, bad); !containsCode(err, "23514") {
		t.Errorf("inserting a lowercase currency: err = %v, want a CHECK violation", err)
	}
	bad.Currency = "INR"
	bad.Label = m.Label
	if err := repo.Insert(ctx, bad); !containsCode(err, "23505") {
		t.Errorf("reusing a label: err = %v, want a UNIQUE violation", err)
	}
	bad.Label = uniqueID("label")
	bad.OrgId = uniqueID("nosuchorg")
	if err := repo.Insert(ctx, bad); !containsCode(err, "23503") {
		t.Errorf("pointing at an Organisation that is not there: err = %v, want a foreign-key violation", err)
	}

	// Delete removes both tiers and reports an object that was not there.
	if err := repo.Delete(ctx, id); err != nil {
		t.Fatalf("delete: %v", err)
	}
	var left int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM ledgers_private WHERE ledger_id = $1`, id).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Errorf("after delete, ledgers_private holds %d row(s)", left)
	}
	if err := repo.Delete(ctx, id); !errors.Is(err, sdm.ErrNoSuchObject) {
		t.Errorf("deleting twice: err = %v, want sdm.ErrNoSuchObject", err)
	}
}

// TestUnversionedLocal is the same surface on a local entity: one table, and
// (sdm.pii) has no tier to move a column to.
func TestUnversionedLocal(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	repo := registry.NewDeviceRepo(pool)
	id := uniqueID("dev")
	m := &registry.Device{
		DeviceId: id,
		Owner:    "Asha Rao",
		Label:    uniqueID("label"),
		SeenAt:   mustTimestamp(time.Date(2026, 5, 5, 12, 0, 0, 0, time.UTC)),
	}
	if err := repo.Insert(ctx, m); err != nil {
		t.Fatalf("insert: %v", err)
	}
	got, err := repo.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !proto.Equal(got.Device, m) {
		t.Errorf("get returned %v, want %v", got.Device, m)
	}
	if got.TxHash != nil {
		t.Errorf("tx_hash = %x, want nil: nothing local goes on chain", got.TxHash)
	}
	// owner is an ordinary column on devices, not a private tier.
	var onDevices bool
	if err := pool.QueryRow(context.Background(),
		`SELECT EXISTS (SELECT 1 FROM information_schema.columns
		                 WHERE table_name = 'devices' AND column_name = 'owner')`).Scan(&onDevices); err != nil {
		t.Fatal(err)
	}
	if !onDevices {
		t.Error("devices has no owner column: (sdm.pii) on a local entity has no tier to move it to")
	}
	if err := repo.Delete(ctx, id); err != nil {
		t.Fatalf("delete: %v", err)
	}
}

// TestForeignKeysBothWays checks that a reference across the versioning
// boundary is a real foreign key in both directions: Ledger is unversioned and
// points at a versioned Organisation, Mandate is versioned and points at an
// unversioned Ledger.
func TestForeignKeysBothWays(t *testing.T) {
	ctx := ctxActor(t, "alice", "acme")
	ledgers := registry.NewLedgerRepo(pool)
	mandates := registry.NewMandateRepo(pool)

	// unversioned -> versioned, enforced on insert.
	orphan := &registry.Ledger{
		LedgerId: uniqueID("led"), AccountRef: "AC", OrgId: uniqueID("nosuchorg"),
		Label: uniqueID("label"), Currency: "INR", Balance: 1,
	}
	if err := ledgers.Insert(ctx, orphan); !containsCode(err, "23503") {
		t.Errorf("Ledger pointing at no Organisation: err = %v, want a foreign-key violation", err)
	}

	// versioned -> unversioned. The history table carries no foreign key, so
	// a proposal naming a Ledger that does not exist is storable — that is
	// how it can be rejected — and the key is enforced when it is applied.
	ledgerID := uniqueID("led")
	if err := ledgers.Insert(ctx, &registry.Ledger{
		LedgerId: ledgerID, AccountRef: "AC-" + ledgerID, OrgId: newOrg(t),
		Label: uniqueID("label"), Currency: "INR", Balance: 10,
	}); err != nil {
		t.Fatal(err)
	}
	holder := "Asha Rao"
	mandateID := uniqueID("man")
	good := &registry.Mandate{MandateId: mandateID, LedgerId: ledgerID, StatusNote: "live", Holder: &holder}
	v, err := mandates.Propose(ctx, good, 0, sdm.StatusInApproval)
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	if err := mandates.SetStatus(ctx, mandateID, v, sdm.StatusApproved, sdm.Action{}); err != nil {
		t.Fatal(err)
	}
	if err := mandates.Apply(ctx, mandateID, v); err != nil {
		t.Fatalf("apply: %v", err)
	}

	badID := uniqueID("man")
	bad := &registry.Mandate{MandateId: badID, LedgerId: uniqueID("nosuchledger"), StatusNote: "live"}
	bv, err := mandates.Propose(ctx, bad, 0, sdm.StatusInApproval)
	if err != nil {
		t.Fatalf("proposing a Mandate against a Ledger that does not exist should be storable: %v", err)
	}
	if err := mandates.SetStatus(ctx, badID, bv, sdm.StatusApproved, sdm.Action{}); err != nil {
		t.Fatal(err)
	}
	if err := mandates.Apply(ctx, badID, bv); !containsCode(err, "23503") {
		t.Errorf("applying it: err = %v, want a foreign-key violation", err)
	}

	// And the Ledger cannot be deleted while the applied Mandate points at it.
	if err := ledgers.Delete(ctx, ledgerID); !containsCode(err, "23503") {
		t.Errorf("deleting a Ledger a Mandate points at: err = %v, want a foreign-key violation", err)
	}
}
