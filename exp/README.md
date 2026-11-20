# exp — the sdm pipeline on the sqlc engine

> This directory covers `storage: chain`, the default layout. The other one —
> `storage: typed-versioned`, typed tables plus a history table of full
> snapshots — has its own runnable project next door, in
> [typed/](typed/README.md).

A scratch project that runs the whole chain, end to end, against a real
Postgres. It exists so the sqlc path can be checked rather than reasoned about:
dummy protos go in, SQL and typed Go come out, and a demo asserts that every
value survives the round trip.

```
shop/shop.proto
  │
  │  sdm generate  (engine: sqlc)
  ├─────────────────────────► sql/schema/shop_sdm_schema.sql   tables, triggers, views
  ├─────────────────────────► sql/query/shop_sdm_queries.sql   sqlc-tagged queries
  ├─────────────────────────► sql/query/sdm_shared_queries.sql the per-package queries
  ├─────────────────────────► sqlc.yaml
  ├─────────────────────────► shop/shop.pb.go                  protoc-gen-go
  ├─────────────────────────► shop/shop_sdm_repo.go            repo over the bindings
  └─────────────────────────► shop/sdm_helpers.go              SdmDB, pgtype codecs
         │
         │  sqlc generate  (run for you by sdm generate)
         └─────────────────► sdmdb/                            row structs + query methods
```

## Running it

```bash
make demo
```

That generates everything, starts a throwaway Postgres in Docker, applies the
generated schema, and runs both demos. Other targets:

| Target | What it does |
|---|---|
| `make generate` | proto → SQL → sqlc → Go, for both configurations, then `go build ./...` |
| `make demo` | `generate`, then run both demos against Docker Postgres |
| `make pg-up` / `pg-down` | start / remove the Postgres container |
| `make pg-reset` | drop and recreate the database, for a clean run |
| `make clean` | delete everything generated |

The typed layout's project is separate: `make -C typed test`.

To point at your own database, set `DATABASE_URL` and run
`go run ./cmd/demo` from this directory.

Nothing here is committed-by-hand code except the two `.proto` files, the two
`sdm.cfg.yaml` files, and the two demo commands. Everything else is generated
and safe to delete.

## What the protos cover

Two configurations, because the generator emits a different method surface for
each, and both halves deserve to be exercised.

**`shop/shop.proto`** — `chain-drafts: false`, the default. Three message
shapes and every field type that takes its own serialisation path:

| Message | Shape | What it pins down |
|---|---|---|
| `Money` | value type — no key annotation | No tables of its own; stored inline as JSONB or as JSON text in a chain row |
| `Customer` | PII-backed, text primary key | PII text / bigint / `text[]` columns, a `query_index` column, a `hashed` sidecar, and chain-stored enum, message, `repeated string`, timestamp, JSON and double fields |
| `Order` | PII-backed, `BIGSERIAL` key **and** a separate `chain_identifier_key` | The key copied back onto the model after INSERT, an upsert whose conflict target is `order_ref` rather than the serial id, a foreign key into `Customer`, and PII repeated messages |
| `Shipment` | chain-only — no primary key, no PII | No `pii_` table, a view pivoted over the chain, and existence answered from the chain |

**`drafts/ledger/ledger.proto`** — `chain-drafts: true`. Deliberately small;
the point is the state machine, not type coverage:

| Message | What it pins down |
|---|---|
| `Account` | PII-backed. Staged edits invisible to the committed view and visible through the overlay, `ErrPendingDraftExists` on a second pending draft, `CommitChain` stamping a tx hash, `DropChain` discarding, both idempotent, and strict `Update` |
| `Entry` | Chain-only. `DraftChain` as the primary write path, and a wholly drafted record that does not yet exist |

It lives in its own directory because sdm writes `sqlc.yaml` next to the config
file, and sqlc compiles every query file it finds into a single `Queries` type —
two configurations sharing a query directory would collide on method names.

## What the demos assert

`cmd/demo` (54 checks) and `drafts/cmd/draftdemo` (28 checks) are assertion
programs, not samples: each prints `ok` / `FAIL` per check and exits non-zero if
any fail. They cover the write path (strict `Create`, upserting `SaveAll`,
skip-if-unchanged chain appends), the read path (`Fetch`, `FetchBy*`, `Exists`,
`ChangeLog`, `AuditLog`), actor attribution reaching `created_by` and the audit
trigger's `changed_by`, soft delete removing a record from the view while its
chain history survives, and — the part most worth having — a field-by-field
round trip proving each type recovers the value it was given.

One check is worth reading before you are surprised by it: `metadata` is
compared as JSON rather than as text. The column is JSONB, so Postgres reparses
the value and re-renders it in its own canonical form. The document survives;
the exact bytes do not, and never did.

## Notes

- The demos apply the schema themselves, over the simple protocol — the files
  hold several statements each and `$$`-quoted plpgsql bodies, and pgx's
  extended protocol allows only one statement per call.
- This is its own Go module, with a `replace` back to the parent, so the sdm
  module itself stays free of pgx and gorm. Only generated code depends on a
  driver.
- `sdm-proto` points at the repo root rather than at an exported copy, so the
  annotation protos are read in place and `sdm setup` is not needed here.
