# exp/typed — the sqlc engine with `storage: typed-versioned`

The sibling of `../`, for the other table layout. Dummy protos go in; two
typed tables per entity, migrations and a repo whose writes are propose / step
come out, and the tests assert against a real Postgres that the lifecycle
behaves — most of which lives in triggers and cannot be checked by reading the
generated code.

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
| `Organisation` | shared fields only, **no `(sdm.app_status)`** | `organisations` + `organisations_history`; `(sdm.sql_type)` with a `(sdm.check)`, and `(sdm.unique)`. Its `ApplyStep` is the one that takes `sdm.StepOutcome` directly, because there is no status enum for the markers to be on |
| `Invoice` | pii + shared, with a status | `invoices` + `invoices_history`; a foreign key, two type overrides, a field group, an optional scalar and timestamp, bytes, an enum, a repeated scalar, a nested message, repeated messages, an `(sdm.json)` string — plus an approval-stage enum that is declared and never stored, and a field literally called `status` carrying `(sdm.app_status)`, which is the point of the name `version_status` |
| `Reminder` | local (`(sdm.local) = true`) | `reminders` + `reminders_history`, one current table however the fields are annotated, nothing on chain, an optional `int32` and an optional `(sdm.json)` string |
| `Request` + `RequestDocuments` | a parent and a child | Where the markers belong: `ISSUED` is marked `(sdm.effective)` because that is where the instrument's data is agreed, not where its business flow ends, and `DOCS_REJECTED` after issuance is an ordinary status with no marker. The child is keyed by the parent's id and carries a foreign key to it, so it cannot take effect until the parent has |
| `Mandate` | versioned, with a differently marked status | `mandates` + `mandates_history`; its `State` enum has one value marked `(sdm.effective)` that is *not* the last declared and two marked `(sdm.rejected)`, so nothing can be inferring an outcome from the order |

## What the tests assert

`typedtest/` is where the layout earns its keep.

**`scenarios_test.go`** — the seven scenarios, one test each, in the order the
root README tells them: creating an object, a workflow step, a version taking
effect, a data change proposed after it did, a rejected change, a version
arriving from another organisation, and a transaction failing.

That last one is the shortest test in the directory and the most important.
When the transaction carrying a change fails there is nothing for sdm to undo,
because nothing in sdm moved: the version is still a draft, still the only open
one, still editable, and its trail is still empty. The application retries, or
a later step rejects it. A layout where the version's status had recorded "sent
to the chain" would have had something to roll back, and nothing safe to roll
it back to.

**`lifecycle_test.go`** — the rules, one test each: what the three methods
refuse and what the two triggers refuse to anything that writes behind them.
The trigger tests write with `pool.Exec` rather than through the repo, because
the repo is exactly what is not supposed to be needed for the rule to hold, and
they check the SQLSTATE since nothing translated the error for them.

One draft at a time (`ErrDraftOpen`), including four goroutines racing to
propose the first version of one object, where exactly one wins and the rest
see an open draft. `UpdateDraftPII` changing private values on a draft without
producing a version or a decision, and refusing once the version is in effect.
A step on the version in effect writing the status and refusing to carry data
(`ErrStepNotAllowed`). Then the guard: data frozen on effective, superseded and
rejected versions (`SD004`), with the application's status still writable on
the effective one; every `version_status` move that is not one of the three
allowed (`SD003`), including a version inserted as anything but a draft; both
trails refusing a rewrite or a truncation while accepting an append (`SD006`,
`SD007`). Then the current-row check: an in-place edit of a value or a private
value, a version that does not exist, and a version that is not the one in
effect (`SD005`, `SD001`). Plus `DiscardDraft` giving the number back and
refusing anything else, the stale check built by hand because one draft per
object makes it otherwise unreachable, and the markers on both fixtures' status
enums read out loud.

**`applier_test.go`** — the applier's side. The same event twice recording
nothing the second time, for an ordinary step and for the one that finishes the
workflow, with the periods unmoved — and a step with no transaction hash at all
never counting as a repeat, because there is nothing to recognise it by. This
organisation's private values carried forward into a version another
organisation proposed, and reaching the current row when it takes effect.
Recovery into an empty database: a first event that is already the finishing
one, a first event that rejects, and a step naming an unknown version with no
values to write it from (`ErrNoSuchVersion`). Then the effective time: two
versions taking effect at instants the steps named rather than the moment the
test runs, asserted exactly — the columns are `timestamptz` and nothing rounds
them — `AsOf` answering on either side of a boundary one microsecond wide, a
third version taking effect later on the same day as the second so that both
hold a real period, and a replay of the same events leaving every period
exactly where it was.

**`unversioned_test.go`** — the other half of the matrix. Ledger is
`(sdm.versioned) = false` with a private tier, Device is unversioned and
local, and Mandate is versioned and points at Ledger, so with Organisation,
Invoice and Reminder the fixtures cover every combination of `(sdm.local)` and
`(sdm.versioned)` and both foreign-key directions across the versioning
boundary. It checks the shape in the catalogue — the history tables that do
not exist, the `_private` tables that no longer exist for anyone, the `version`
columns that are not there, the triggers that are not installed — then the four
direct writes and what each one refuses: a second insert, an update or delete of
a row that is not there (`sdm.ErrNoSuchObject`), a CHECK, a UNIQUE and a foreign
key. The versioned-to-unversioned key is the interesting one: a Mandate naming a
Ledger that does not exist is *proposable*, because the history table carries no
foreign key, and the violation arrives at the step that takes it effective.

**`twoorg_test.go`** — two organisations in two Postgres databases with the
same generated schema, fed the same chain events. Afterwards every column of
both tables except the private tier and the provenance is compared row for row
through Postgres's own row rendering, so a column added later is compared
without anyone remembering to add it to the test. B holds no private values
anywhere; A's draft never appears in B, because a draft is the one thing that
never goes on chain; the two agree on version numbers, version statuses, the
application's status, periods, transaction trails and decision trails, and
disagree only where they should — `source` is `USER` in A and `CHAIN` in B.

An action is part of what the two have to agree about, so the test stamps every
one with the same `At`. Two organisations cannot agree on a trail each one
timestamps with its own clock.

**`withopen_test.go`** — `ListWithOpen` over one organisation holding one of
each case: in effect and settled, in effect with a change under way, never in
effect and under way, never in effect and refused, and a change another
organisation proposed that this one holds no pii for. The refused one is the
case worth stating: it is in neither read, because nothing is in effect on it
and nothing is under way, and it is seeded precisely so that the reads have a
row they must not look at. Then the `OpenDraft` filter that decides what a
screen shows, paging and ordering over the mix, and `CountWithOpen` agreeing
with the page.

`TestWithOpenMergedMatchesUnmerged` holds the two ways the page is read
against each other. A page with a limit is two indexed, ordered, limited reads
merged; a page without one, and any page narrowing on `OpenDraft`, is one pass
over both sources. Five objects are given the same `issued_at`, so the order is
decided entirely by the primary-key tiebreak and a cut taken differently by one
path than the other would show up as a page that disagrees.

**`parentchild_test.go`** — the worked example from the root README, run end
to end: created, approved twice, issued, documents submitted, more asked for,
documents resubmitted as a version of their own, documents refused with an
unmarked status, redeemable, settled. One version of the request for its whole
life and eight decisions on it — the flow after issuance produced no versions,
because none of it changed what the instrument is.

Two refusals around it. Documents proposed while the request is still a draft
are *proposable* and the step that would submit them is refused by the foreign
key, because the row it points at is written by the step that issues the
request. And a request refused before issuance leaves no current row, so
nothing can hang off it — while still being returned by `Get` and `List`,
labelled `REJECTED`.

**`read_test.go`** — the read surface and the constraints. The three entity
kinds and what distinguishes them, a field-by-field round trip proving each
type recovers the value it was given, `List` narrowed on a column of either
tier and sorted either way with paging, `GetWithOpen` in each of its three
states, and the CHECK, NOT NULL, UNIQUE and foreign-key constraints actually
refusing bad data — which is the difference from the chain layout, where every
value is TEXT and `''` stands for "unset". It also asserts that a `(sdm.pii)`
column is nullable on the current table, which is what "this organisation
holds none" needs in order to be expressible.

**`bench_test.go`** — the measurements the layout exists for. Over 20k
invoices: `Get` by primary key, a page sorted by an indexed timestamp, and a
lookup by a `(sdm.query_index)` column, each required to come in under 5 ms;
the same two reads through `ListWithOpen`; and a count of the statements each
shape of step sends.

The seed is 20k objects in effect plus the work in progress the with-open reads
have to find among them — 200 changes under way on objects already in effect,
100 objects whose first version has never taken effect, and 50 whose only
version was refused. Their `issued_at` values fall inside the range the settled
objects cover, so ordering by it interleaves the two sides rather than putting
one after the other. The history rows are inserted as drafts and then taken
effective, because that is the only way a version can be written at all: the
guard refuses one born in any other status, even to a bulk seeder. The seeder
ends with `VACUUM (ANALYZE)` and not just `ANALYZE`: a bulk `INSERT` leaves the
visibility map unset, which no table a real workload has been running against
looks like, and until it is set Postgres cannot answer a primary-key test from
the index alone.

On the machine this was written on, with 20k objects in effect and 300 drafts
open:

| Read | Median | p95 |
|---|---|---|
| `Get` by primary key | 0.31 ms | 0.60 ms |
| page sorted by an indexed timestamp | 1.57 ms | 2.87 ms |
| lookup by a `query_index` column | 0.40 ms | 1.72 ms |
| `ListWithOpen` by a `query_index` column | 1.18 ms | 1.91 ms |
| `ListWithOpen` first page sorted by that timestamp | 9.06 ms | 11.79 ms |

All five got faster when the private table went away: one row per object means
one lookup and no join.

What is left of the last one is mostly one primary-key lookup per open draft,
which is how the read finds out which drafts belong to objects that have never
been in effect — so its cost follows the page and the work in progress, not the
20k.

And the statements per step:

| Step | Statements |
|---|---|
| an ordinary step | 4 — begin, probe, the step, commit |
| the step that finishes the workflow | 8 — begin, probe, the step, the version in effect, promote, supersede, the current row, commit |
| the same event again | 3 — begin, probe, commit |

The finishing step is the expensive one, and all of it is work that has to
happen: the draft takes effect, the version it replaces is closed, and the
current row is written — from the history row, inside the database, so the
values never come back down the wire.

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
  own form. The document survives; the exact bytes do not, so nothing should
  compare those fields as text.
- Every step a test records carries a transaction hash of its own, built from
  what produced it. `ApplyStep` is idempotent on the hash, so a test that
  reused one would find its second step quietly doing nothing.
- This directory is part of the `exp` module, with a `replace` back to the
  parent, so the sdm module itself stays free of a driver dependency.
- `sdm-proto` points at the repo root rather than at an exported copy, so the
  annotation protos are read in place and `sdm setup` is not needed here.
