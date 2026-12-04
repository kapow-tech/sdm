// Command demo exercises the artifacts the sdm sqlc pipeline produced for
// shop/shop.proto against a real Postgres, so the experiment proves the whole
// chain rather than just that it compiles:
//
//	shop.proto -> sql/schema (applied here) -> sql/query -> sqlc -> sdmdb
//	           -> shop.CustomerRepo / OrderRepo / ShipmentRepo
//
// It covers the three message shapes the generator treats differently — a
// PII-backed message with a text key, one with a BIGSERIAL key and a separate
// chain identifier key, and a chain-only message — and every field type that
// takes its own serialisation path.
//
// Usage:
//
//	DATABASE_URL=postgres://... go run ./cmd/demo
//
// `make demo` starts a throwaway Postgres in Docker and sets DATABASE_URL.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/kapow-tech/sdm/exp/shop"
	"github.com/kapow-tech/sdm/pkg/sdm"
)

// checks tracks assertions so one run reports everything that is wrong rather
// than stopping at the first surprise.
type checks struct {
	passed int
	failed []string
}

func (c *checks) ok(name string, cond bool, detail ...any) {
	if cond {
		c.passed++
		fmt.Printf("  ok   %s\n", name)
		return
	}
	msg := name
	if len(detail) > 0 {
		msg = fmt.Sprintf("%s — %v", name, fmt.Sprint(detail...))
	}
	c.failed = append(c.failed, msg)
	fmt.Printf("  FAIL %s\n", msg)
}

func (c *checks) eq(name string, got, want any) {
	c.ok(name, fmt.Sprint(got) == fmt.Sprint(want), fmt.Sprintf("got %v, want %v", got, want))
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "demo failed: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	ctx := context.Background()

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return errors.New("set DATABASE_URL (or use `make demo`, which starts one)")
	}

	if err := applySchema(ctx, dsn, filepath.Join("sql", "schema")); err != nil {
		return fmt.Errorf("applying generated schema: %w", err)
	}
	fmt.Println("applied generated schema")

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()

	// Every write below is attributed to this actor: the repo copies it into
	// pii.created_by and chain.created_by, and installs it as the `sdm.actor`
	// session variable the audit trigger reads for changed_by.
	ctx = sdm.CtxWithActor(ctx, "demo@kapow.tech")

	c := &checks{}
	if err := exerciseCustomer(ctx, pool, c); err != nil {
		return fmt.Errorf("customer: %w", err)
	}
	if err := exerciseOrder(ctx, pool, c); err != nil {
		return fmt.Errorf("order: %w", err)
	}
	if err := exerciseShipment(ctx, pool, c); err != nil {
		return fmt.Errorf("shipment: %w", err)
	}

	fmt.Printf("\n%d checks passed", c.passed)
	if len(c.failed) > 0 {
		fmt.Printf(", %d FAILED:\n", len(c.failed))
		for _, f := range c.failed {
			fmt.Printf("  - %s\n", f)
		}
		return errors.New("assertions failed")
	}
	fmt.Println(", none failed")
	return nil
}

// applySchema runs every .sql file in dir, in name order. The files contain
// `$$`-quoted plpgsql function bodies and several statements each, so they go
// over the simple protocol — pgx's extended protocol allows only one statement
// per call.
func applySchema(ctx context.Context, dsn, dir string) error {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return err
	}
	cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol

	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)

	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && filepath.Ext(e.Name()) == ".sql" {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)

	for _, name := range names {
		body, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		if _, err := conn.Exec(ctx, string(body)); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}

// sameJSON compares two JSON documents by value.
func sameJSON(a, b string) bool {
	var av, bv any
	if err := json.Unmarshal([]byte(a), &av); err != nil {
		return false
	}
	if err := json.Unmarshal([]byte(b), &bv); err != nil {
		return false
	}
	return reflect.DeepEqual(av, bv)
}

// ── Customer: PII-backed, text primary key ──────────────────────────────────

func exerciseCustomer(ctx context.Context, pool *pgxpool.Pool, c *checks) error {
	fmt.Println("\nCustomer — PII-backed, text primary key")
	repo := shop.NewCustomerRepo(pool)

	signedUp := time.Date(2026, 3, 14, 9, 26, 53, 0, time.UTC)
	cust := &shop.Customer{
		Id:            "cus_001",
		Email:         "ada@example.com",
		FullName:      "Ada Lovelace",
		Phone:         "+44 20 7946 0001",
		Country:       "GB",
		LoyaltyPoints: 4200,
		Aliases:       []string{"ada", "al"},
		Tier:          shop.Customer_GOLD,
		LifetimeValue: &shop.Money{Currency: "GBP", AmountMinor: 1234500},
		Tags:          []string{"beta", "vip"},
		SignedUpAt:    timestamppb.New(signedUp),
		Metadata:      `{"source":"import"}`,
		DiscountRate:  0.125,
	}

	// Create is a strict INSERT of the PII row and nothing else.
	if err := repo.Create(ctx, cust); err != nil {
		return err
	}
	c.ok("Create inserts the PII row", true)

	// A second Create on the same key must not become an upsert.
	err := repo.Create(ctx, cust)
	c.ok("Create is strict — a duplicate key errors", err != nil)

	exists, err := repo.Exists(ctx, cust.Id)
	if err != nil {
		return err
	}
	c.ok("Exists finds the record", exists)

	byEmail, err := repo.ExistsByEmail(ctx, cust.Email)
	if err != nil {
		return err
	}
	c.ok("ExistsByEmail finds the record", byEmail)

	// SaveAll upserts the PII row and appends the chain fields.
	if err := repo.SaveAll(ctx, cust, true); err != nil {
		return err
	}
	c.ok("SaveAll upserts PII and appends chain rows", true)

	view, err := repo.Fetch(ctx, cust.Id)
	if err != nil {
		return err
	}
	c.eq("view.created_by carries the ctx actor", view.CreatedBy, "demo@kapow.tech")
	c.ok("view exposes the hashed_email sidecar", view.HashedEmail.Valid && len(view.HashedEmail.String) == 64,
		view.HashedEmail.String)

	// The round trip is the real test: every field type has to survive
	// serialisation into its column and recovery back into the proto.
	got, err := shop.CustomerFromView(view)
	if err != nil {
		return err
	}
	c.eq("round trip: id", got.Id, cust.Id)
	c.eq("round trip: email (PII text)", got.Email, cust.Email)
	c.eq("round trip: country (query_index text)", got.Country, cust.Country)
	c.eq("round trip: loyalty_points (PII bigint)", got.LoyaltyPoints, cust.LoyaltyPoints)
	c.eq("round trip: aliases (PII text[])", got.Aliases, cust.Aliases)
	c.eq("round trip: tier (chain enum)", got.Tier, cust.Tier)
	c.eq("round trip: lifetime_value (chain message)", got.LifetimeValue.String(), cust.LifetimeValue.String())
	c.eq("round trip: tags (chain text[] literal)", got.Tags, cust.Tags)
	c.eq("round trip: signed_up_at (chain timestamp)", got.SignedUpAt.AsTime().UTC(), signedUp)
	// Compared as JSON, not as text: the column is JSONB, so Postgres reparses
	// the value and re-renders it in its own canonical form (key order, spacing).
	// The document is preserved; the exact bytes are not, and never were.
	c.ok("round trip: metadata (chain jsonb)", sameJSON(got.Metadata, cust.Metadata),
		fmt.Sprintf("got %s, want %s", got.Metadata, cust.Metadata))
	c.eq("round trip: discount_rate (chain double)", got.DiscountRate, cust.DiscountRate)

	viaEmail, err := repo.FetchByEmail(ctx, cust.Email)
	if err != nil {
		return err
	}
	c.eq("FetchByEmail reaches the same record", viaEmail.ID, cust.Id)

	// Saving the same values again must append nothing: the chain records
	// changes, not saves.
	if err := repo.SaveAll(ctx, cust, true); err != nil {
		return err
	}
	log, err := repo.ChangeLog(ctx, cust.Id)
	if err != nil {
		return err
	}
	c.eq("unchanged save appends no version (tier)", len(log["tier"]), 1)
	c.eq("unchanged save appends no version (tags)", len(log["tags"]), 1)

	// One changed field appends one version, and only for that field.
	cust.Tier = shop.Customer_SILVER
	if err := repo.SaveAll(ctx, cust, true); err != nil {
		return err
	}
	log, err = repo.ChangeLog(ctx, cust.Id)
	if err != nil {
		return err
	}
	c.eq("changed field gains a version", len(log["tier"]), 2)
	c.eq("untouched field keeps one version", len(log["tags"]), 1)
	c.eq("version 2 holds the new value", log["tier"][2].Value, "SILVER")
	c.eq("version 1 holds the old value", log["tier"][1].Value, "GOLD")
	c.eq("chain entry records the actor", log["tier"][2].Actor, "demo@kapow.tech")

	// The audit trigger fires on UPDATE, so the upserts above left a trail.
	audit, err := repo.AuditLog(ctx, cust.Id)
	if err != nil {
		return err
	}
	c.ok("AuditLog has pre-update snapshots", len(audit) > 0, fmt.Sprintf("%d rows", len(audit)))
	if len(audit) > 0 {
		c.eq("audit row records the actor", audit[0].ChangedBy, "demo@kapow.tech")
		c.eq("audit row records the operation", audit[0].ChangeType, "UPDATE")
	}

	// Soft delete is reachable through the query set even though no repo method
	// wraps it; afterwards the record is gone from the view but its chain
	// history is not.
	n, err := repo.Queries().SoftDeleteCustomerPii(ctx, cust.Id)
	if err != nil {
		return err
	}
	c.eq("SoftDeleteCustomerPii affects one row", n, int64(1))

	_, err = repo.Fetch(ctx, cust.Id)
	c.ok("soft-deleted record is absent from the view", errors.Is(err, pgx.ErrNoRows), err)

	log, err = repo.ChangeLog(ctx, cust.Id)
	if err != nil {
		return err
	}
	c.eq("chain history outlives the soft delete", len(log["tier"]), 2)

	return nil
}

// ── Order: BIGSERIAL key plus a separate chain identifier key ───────────────

func exerciseOrder(ctx context.Context, pool *pgxpool.Pool, c *checks) error {
	fmt.Println("\nOrder — BIGSERIAL key, separate chain identifier key, FK to Customer")
	repo := shop.NewOrderRepo(pool)

	// The FK means the customer has to exist. The one above is soft-deleted but
	// still present as a row, which is what the constraint checks.
	placed := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	order := &shop.Order{
		OrderRef:   "ord_1001",
		CustomerId: "cus_001",
		Total:      &shop.Money{Currency: "GBP", AmountMinor: 9900},
		PlacedAt:   timestamppb.New(placed),
		Refunds: []*shop.Money{
			{Currency: "GBP", AmountMinor: 500},
			{Currency: "GBP", AmountMinor: 250},
		},
		Status: "PLACED",
		Adjustments: []*shop.Money{
			{Currency: "GBP", AmountMinor: -1000},
		},
	}

	if err := repo.Create(ctx, order); err != nil {
		return err
	}
	c.ok("Create copies the BIGSERIAL key back onto the model", order.Id > 0,
		fmt.Sprintf("id=%d", order.Id))

	if err := repo.SaveAll(ctx, order, true); err != nil {
		return err
	}

	view, err := repo.Fetch(ctx, order.Id)
	if err != nil {
		return err
	}
	got, err := shop.OrderFromView(view)
	if err != nil {
		return err
	}
	c.eq("round trip: order_ref (chain identifier key on PII)", got.OrderRef, order.OrderRef)
	c.eq("round trip: customer_id (FK column)", got.CustomerId, order.CustomerId)
	c.eq("round trip: total (PII message)", got.Total.String(), order.Total.String())
	c.eq("round trip: placed_at (PII timestamp)", got.PlacedAt.AsTime().UTC(), placed)
	c.eq("round trip: refunds (PII repeated message)", len(got.Refunds), len(order.Refunds))
	if len(got.Refunds) == len(order.Refunds) {
		c.eq("round trip: refunds[1]", got.Refunds[1].String(), order.Refunds[1].String())
	}
	c.eq("round trip: status (chain text)", got.Status, order.Status)
	c.eq("round trip: adjustments (chain repeated message)", len(got.Adjustments), 1)
	if len(got.Adjustments) == 1 {
		c.eq("round trip: adjustments[0]", got.Adjustments[0].String(), order.Adjustments[0].String())
	}

	byRef, err := repo.FetchByOrderRef(ctx, order.OrderRef)
	if err != nil {
		return err
	}
	c.eq("FetchByOrderRef reaches the same record", byRef.ID, order.Id)

	// The chain key is order_ref, not the BIGSERIAL id, so ChangeLog takes it.
	log, err := repo.ChangeLog(ctx, order.OrderRef)
	if err != nil {
		return err
	}
	c.ok("ChangeLog is keyed by the chain identifier key", len(log["status"]) == 1, log)

	// The upsert's conflict target is order_ref too, so saving under a new
	// BIGSERIAL id must update the existing row rather than insert a second.
	order.Status = "SHIPPED"
	order.Id = 0
	if err := repo.SaveAll(ctx, order, true); err != nil {
		return err
	}
	log, err = repo.ChangeLog(ctx, order.OrderRef)
	if err != nil {
		return err
	}
	c.eq("upsert conflicts on order_ref, not the serial id", len(log["status"]), 2)
	c.eq("latest status version is the new value", log["status"][2].Value, "SHIPPED")

	return nil
}

// ── Shipment: chain-only ────────────────────────────────────────────────────

func exerciseShipment(ctx context.Context, pool *pgxpool.Pool, c *checks) error {
	fmt.Println("\nShipment — chain-only, no PII table")
	repo := shop.NewShipmentRepo(pool)

	dispatched := time.Date(2026, 4, 2, 8, 30, 0, 0, time.UTC)
	ship := &shop.Shipment{
		TrackingId:   "trk_77",
		Carrier:      "Royal Mail",
		OrderRef:     "ord_1001",
		DispatchedAt: timestamppb.New(dispatched),
	}

	// With no PII table, withChain=true is the whole write.
	if err := repo.SaveAll(ctx, ship, true); err != nil {
		return err
	}
	c.ok("SaveAll writes chain rows only", true)

	exists, err := repo.Exists(ctx, ship.TrackingId)
	if err != nil {
		return err
	}
	c.ok("Exists answers from the chain table", exists)

	view, err := repo.Fetch(ctx, ship.TrackingId)
	if err != nil {
		return err
	}
	got, err := shop.ShipmentFromView(view)
	if err != nil {
		return err
	}
	c.eq("round trip: tracking_id (the chain key itself)", got.TrackingId, ship.TrackingId)
	c.eq("round trip: carrier", got.Carrier, ship.Carrier)
	c.eq("round trip: order_ref (references, no FK possible)", got.OrderRef, ship.OrderRef)
	c.eq("round trip: dispatched_at", got.DispatchedAt.AsTime().UTC(), dispatched)

	log, err := repo.ChangeLog(ctx, ship.TrackingId)
	if err != nil {
		return err
	}
	c.eq("ChangeLog covers every chain field", len(log), 3)

	_, err = repo.Fetch(ctx, "trk_missing")
	c.ok("a missing record reports pgx.ErrNoRows", errors.Is(err, pgx.ErrNoRows), err)

	return nil
}
