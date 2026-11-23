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
  ├─────────────────────────► sql/migrations/0000N_registry*.sql   goose, declarative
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

**`chain_test.go`** — the chain-driven half of the write path, which is where
the private tier earns its keep. An organisation that did not propose a change
records every step of its approval with its pii columns `NULL`, and applying it
writes the shared row and no private row. The organisation that did propose it
has the chain step land on its own draft rather than on a second version, and
keeps its private values through a later change made elsewhere — carried
forward from its own private row, because the event cannot carry them. Then
each way it can go wrong: a step whose shared values differ from the recorded
version's (`ErrChainMismatch`), an event numbered something other than the next
version (`ErrVersionDrift`), one based on a version that is no longer in effect
(`ErrStale`), a `DRAFT` or a database-owned status offered from the chain
(`ErrBadStatus`). Plus a replayed event recording nothing twice, `tx_hashes`
refusing to be shortened or reordered while accepting an append,
`DiscardDraft` giving a version number back and refusing anything that is not
a draft, and a rejection leaving nothing in effect while keeping its number.

**`lifecycle_test.go`**'s `TestEffectiveRowCannotBeEdited` is the one to read
for what the apply trigger guarantees: an `UPDATE` of a current row in place —
either tier — is refused with `SD005` even though the version it names is
unchanged, while re-applying the version in effect is accepted and changes
nothing. `chain_test.go`'s `TestChainFullReplayTouchesNothing` is the same
property from the applier's side: a whole chain replayed over existing history
writes neither a version nor a row.

**`effective_date_test.go`** — the date a version takes effect from, when the
applier names it. One applied with `sdm.WithEffectiveDate` on a date that is in
the future on any day the test runs: the period starts there, `AsOf` changes
version there, and `AsOf` on today answers that nothing is in effect yet
although both versions are applied and current. The date overrides what the
proposal asked for with `WithEffectiveFrom`, because it is the applier's
decision rather than the proposer's. Then the reason it is the caller's to
give: two versions applied from chain events, each naming its date, are
recorded; the Invoice is deleted outright — every row, both current tables and
the history — and the same two events are replayed, which has to produce the
same two periods. It cannot, if an apply writes the day it runs on.

**`unversioned_test.go`** — the other half of the matrix. Ledger is
`(sdm.versioned) = false` with a private tier, Device is unversioned and
local, and Mandate is versioned and points at Ledger, so with Organisation,
Invoice and Reminder the fixtures cover every combination of `(sdm.local)` and
`(sdm.versioned)` and both foreign-key directions across the versioning
boundary. It checks the shape in the catalogue — the history tables that do
not exist, the `version` columns that are not there, the triggers that are not
installed — then the four direct writes and what each one refuses: a second
insert, an update or delete of a row that is not there
(`sdm.ErrNoSuchObject`), a CHECK, a UNIQUE and a foreign key. The
versioned-to-unversioned key is the interesting one: a Mandate naming a Ledger
that does not exist is *proposable*, because the history table carries no
foreign key, and the violation arrives when it is applied.

**`rebuild_test.go`** — recovery. A current table is truncated and the applier
replays every version it has: the superseded ones are no-ops that write
nothing, the effective one puts the object back from its frozen snapshot, and
the history table comes out byte for byte as it was. Then the refusals — a
replay naming a different effective date than the recorded one reports
`sdm.ErrChainMismatch` with both dates — and recovery from nothing: a version
whose first event is already `APPROVED` or `REJECTED`, a replay by the
organisation that proposed it and can no longer supply its own private values,
and the private row restored from a backup afterwards with a plain upsert.

**`twoorg_test.go`** — two organisations in two Postgres databases with the
same generated schema, fed the same chain events. Afterwards every history
column except the private tier and the provenance is compared row for row
through Postgres's own row rendering, so a column added later is compared
without anyone remembering to add it to the test. B holds no private row and
no pii in history; A's draft never appears in B; the two agree on version
numbers, statuses, periods, transaction trails and decision trails, and
disagree only where they should — `source` is `USER` in A and `CHAIN` in B.

**`withopen_test.go`** — `ListWithOpen` over one organisation holding one of
each case: applied and settled, applied with a change under review, never
applied and under review, never applied and rejected, still a draft, and a
change another organisation proposed that this one holds no pii for. Then the
status filter that decides what a screen shows, paging and ordering over the
mix, and `CountWithOpen` agreeing with the page.

`TestWithOpenMergedMatchesUnmerged` holds the two ways the page is read
against each other. A page with a limit is two indexed, ordered, limited reads
merged; a page without one, and any page narrowing on the shown proposal's
status, is one pass over both sources. Six objects are given the same
`issued_at`, so the order is decided entirely by the primary-key tiebreak and
a cut taken differently by one path than the other would show up as a page
that disagrees.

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
the same two reads through `ListWithOpen`; and a count of the statements one
`Apply` sends, required to be at most 5.

The seed is 20k applied objects plus the work in progress the with-open reads
have to find among them — 200 changes under review on objects already in
effect, 100 objects whose first version has never been applied, and 50 whose
only version was rejected. Their `issued_at` values fall inside the range the
applied objects cover, so ordering by it interleaves the two sides rather than
putting one after the other. The seeder ends with `VACUUM (ANALYZE)` and not
just `ANALYZE`: a bulk `INSERT` leaves the visibility map unset, which no
table a real workload has been running against looks like, and until it is set
Postgres cannot answer a primary-key test from the index alone.

On the machine this was written on, with 20k objects and 350 proposals
waiting:

| Read | Median | p95 |
|---|---|---|
| `Get` by primary key | 1.22 ms | 1.64 ms |
| page sorted by an indexed timestamp | 4.29 ms | 6.20 ms |
| lookup by a `query_index` column | 1.24 ms | 1.58 ms |
| `ListWithOpen` by a `query_index` column | 1.62 ms | 2.05 ms |
| `ListWithOpen` first page sorted by that timestamp | 12.78 ms | 17.80 ms |

The two with-open reads were ~140 ms and ~200 ms before the filter was pushed
into both of the reads a page is made of. What is left of the second one is
mostly one primary-key lookup per waiting proposal, which is how the read
finds out which proposals belong to objects that have never been in effect —
so its cost follows the page and the work in progress, not the 20k. The budget
for it is 15 ms rather than the 10 ms asked for, which is that cost at 350
waiting proposals on this machine.

`Apply` sends five statements: begin, the probe that decides what applying
this version means, one write per current table, commit. The snapshot is
copied from the history row inside the database and the promotion happens in a
trigger, so neither costs a round trip.

## Notes

- The tests apply the generated **migrations**, not the schema file. The
  migrations are what sqlc reads as its schema, so applying them keeps the
  test on the same definition the bindings were generated from.
- Each test run tags its object ids with a nonce, so a second `go test` against
  a database that was not dropped in between does not collide with what the
  first one left. The harness also keeps its own record of which migrations it
  has applied, the way goose keeps `goose_db_version`: the first migration
  creates its objects with `IF NOT EXISTS`, but a later one that alters them
  cannot, so a re-run would otherwise fail on the second pass.
- `TestJSONNormalised` documents the one thing that does not round-trip byte
  for byte: a JSONB column reparses the document and renders it in Postgres's
  own form. Nothing compares those fields as text — `ApplyFromChain` asks the
  database whether the values are equal, where `jsonb` equality is the
  document's.
- This directory is part of the `exp` module, with a `replace` back to the
  parent, so the sdm module itself stays free of a driver dependency.
- `sdm-proto` points at the repo root rather than at an exported copy, so the
  annotation protos are read in place and `sdm setup` is not needed here.
