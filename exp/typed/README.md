# exp/typed — the sqlc engine with `storage: typed-versioned`

The sibling of `../`, for the other table layout. Dummy protos go in; typed
tables, a history table, migrations and a repo whose writes go through
propose / approve / apply come out, and the tests assert against a real
Postgres that the state machine behaves — most of which lives in triggers and
cannot be checked by reading the generated code.

```
registry/registry.proto
  │
  │  sdm generate  (engine: sqlc, storage: typed-versioned)
  ├─────────────────────────► sql/schema/registry_sdm_schema.sql   tables, indexes, triggers
  ├─────────────────────────► sql/query/registry_sdm_queries.sql   the statements the repo runs
  ├─────────────────────────► sql/migrations/00001_registry.sql    goose, declarative
  ├─────────────────────────► sqlc.yaml
  ├─────────────────────────► registry/registry.pb.go              protoc-gen-go
  ├─────────────────────────► registry/registry_sdm_repo.go        the repo
  └─────────────────────────► registry/sdm_helpers.go              SdmDB, error translation
         │
         │  sqlc generate  (run for you by sdm generate)
         └─────────────────► sdmdb/                                row structs + query methods
```

## Running it

```bash
make test
```

That generates everything, starts a throwaway Postgres in Docker, applies the
generated migrations and runs the tests. Other targets:

| Target | What it does |
|---|---|
| `make generate` | proto → SQL → sqlc → Go, then `go build` and `go vet` |
| `make test` | `generate`, then the tests against Docker Postgres |
| `make bench` | the read benchmarks over 20k objects |
| `make pg-up` / `pg-down` | start / remove the Postgres container |
| `make pg-reset` | drop and recreate the database |
| `make clean` | delete everything generated |

To point at your own database, set `DATABASE_URL` and run
`go test ./typed/typedtest/...` from `..`. Without `DATABASE_URL` the tests
skip rather than fail.

## What the proto covers

`registry/registry.proto` has one entity of each kind, because the generator
emits a different set of tables for each:

| Message | Kind | What it pins down |
|---|---|---|
| `Money` | value type — no key annotation | No tables of its own; stored inline as JSONB |
| `Organisation` | shared fields only | `organisations` + `organisations_history`, no private tier; `(sdm.sql_type)` with a `(sdm.check)`, and `(sdm.unique)` |
| `Invoice` | pii + shared | `invoices` + `invoices_private` + `invoices_history`; a foreign key, two type overrides, a field group, an optional scalar and timestamp, bytes, an enum, a repeated scalar, a nested message, repeated messages and an `(sdm.json)` string — plus an approval-stage enum that is declared and never stored |
| `Reminder` | local (`(sdm.local) = true`) | `reminders` + `reminders_history`, one current table however the fields are annotated, `tx_hash` never written, an optional `int32` and an optional `(sdm.json)` string |

## What the tests assert

`typedtest/` is where the layout earns its keep.

**`lifecycle_test.go`** — the state machine. One version walked from DRAFT
through IN_APPROVAL and APPROVED to applied, checking that the current row
holds it, that it is EFFECTIVE and that the version it replaced is SUPERSEDED
with its period closed where the new one opens. Then each way it can go wrong:
a second open proposal (`ErrOpenProposal`), applying something rejected
(`ErrNotApproved`), applying a proposal the object has moved past
(`ErrStale`), setting EFFECTIVE or SUPERSEDED from the application, and editing
a snapshot that has left DRAFT. Plus `ApplyFromChain` replayed with the same
values adding no second version, and `AsOf` across a change.

**`read_test.go`** — the read surface and the constraints. The three entity
kinds and what distinguishes them, a field-by-field round trip proving each
type recovers the value it was given, `List` narrowed on a column of either
tier and sorted either way with paging, `GetWithOpen` in each of its three
states, and the CHECK, NOT NULL, UNIQUE and foreign-key constraints actually
refusing bad data — which is the difference from the chain layout, where every
value is TEXT and `''` stands for "unset".

**`bench_test.go`** — the measurements the layout exists for. Over 20k
invoices: `Get` by primary key, a page sorted by an indexed timestamp, and a
lookup by a `(sdm.query_index)` column, each required to come in under 5 ms;
and a count of the statements one `Apply` sends, required to be at most 5.

On the machine this was written on, with 20k objects:

| Read | Median | p95 |
|---|---|---|
| `Get` by primary key | 0.46 ms | 0.72 ms |
| page sorted by an indexed timestamp | 2.51 ms | 3.04 ms |
| lookup by a `query_index` column | 0.69 ms | 0.98 ms |

`Apply` sends four statements: begin, one write per current table, commit. The
snapshot is copied from the history row inside the database and the promotion
happens in a trigger, so neither costs a round trip.

## Notes

- The tests apply the generated **migrations**, not the schema file. The
  migrations are what sqlc reads as its schema, so applying them keeps the
  test on the same definition the bindings were generated from.
- Each test run tags its object ids with a nonce, so a second `go test` against
  a database that was not dropped in between does not collide with what the
  first one left.
- `TestJSONNormalised` documents the one thing that does not round-trip byte
  for byte: a JSONB column reparses the document and renders it in Postgres's
  own form. Nothing compares those fields as text — `ApplyFromChain` asks the
  database whether the values are equal, where `jsonb` equality is the
  document's.
- This directory is part of the `exp` module, with a `replace` back to the
  parent, so the sdm module itself stays free of a driver dependency.
- `sdm-proto` points at the repo root rather than at an exported copy, so the
  annotation protos are read in place and `sdm setup` is not needed here.
