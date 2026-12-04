# Sensitive Data Management (SDM)

SDM is a Go toolset for separating sensitive data (PII) from append-only chain
history using Protobuf annotations. From a single annotated `.proto` file it
generates Go GORM structs, PostgreSQL DDL, a type-safe repository, and an
optional audit trail — keeping the *what changed* (chain) physically separate
from the *who-they-are* (PII) so each can be retained, encrypted, or purged
independently.

## Why SDM?

Most line-of-business systems eventually grow three intertwined concerns:

1. **PII** that needs to be queryable but should be isolated, encrypt-at-rest,
   and erasable on request (GDPR / KYC retention rules).
2. **Auditable history** of who-changed-what-when, separate from the live row
   so deletes don't take the trail with them.
3. **Append-only versioned data** (regulatory records, ledger entries,
   compliance documents) that must survive even if the PII anchor is later
   forgotten.

The conventional shape — one wide table with `updated_at` and a sidecar audit
log written by application code — couples all three onto a single row, hides
schema invariants in business logic, and makes "drop this user's PII"
non-trivial.

SDM compiles those concerns into three first-class tables backed by triggers
and a generated repository:

- `pii_<name>s` — current PII (sensitive, single row per record, soft-deletable, erasable in place)
- `chain_<name>s` — append-only per-field versioned history with a stable
  `(key, field_name, version)` PK, independent of the PII row's lifetime
- `audit_pii_<name>s` *(optional)* — DB-trigger-written `OLD`-row snapshots
  capturing every UPDATE/DELETE on the PII table

Plus a `<name>s` view that joins the three so reads stay a single SELECT.

You write `.proto` annotations to describe **shape**; the generator handles
table layout, triggers, repository methods, and serialization. Two config
knobs (`create-audit-tables`, `chain-drafts`) opt in to additional behavior.

A runnable end-to-end demo lives at
[sdm-tool/sdm-example/demo](https://github.com/jinuthankachan/sdm-examples).

## Table of contents

- [How it fits together](#how-it-fits-together)
- [Quick start](#quick-start)
- [Engines: GORM or sqlc](#engines-gorm-or-sqlc)
- [Storage layouts: chain or typed-versioned](#storage-layouts-chain-or-typed-versioned)
- [Features](#features)
  - [Field annotations](#field-annotations-sdmprotosannotationsproto)
  - [Type handling](#type-handling)
  - [Baked-in audit + soft-delete](#baked-in-audit--soft-delete)
  - [Actor attribution](#actor-attribution)
  - [Chain versioning](#chain-versioning)
  - [Chain drafts (opt-in)](#chain-drafts-opt-in)
  - [Change log](#change-log)
  - [PII audit log](#pii-audit-log)
  - [View → base model](#view--base-model)
- [Installation](#installation)
- [Configuration (`sdm.cfg.yaml`)](#configuration-sdmcfgyaml)
- [Usage](#usage)
- [CLI reference](#cli-reference)
- [Generated artifacts](#generated-artifacts)
- [Repository surface (per message)](#repository-surface-per-message)
- [Migration guide](#migration-guide)
- [Recipes](#recipes)
- [Testing patterns](#testing-patterns)
- [Operational notes](#operational-notes)
- [Limitations and roadmap](#limitations-and-roadmap)
- [Using with buf directly](#using-with-buf-directly)
- [Project layout](#project-layout)
- [Contributing](#contributing)

## How it fits together

For each annotated message, the generator emits **three tables** and **one (or
two) views**:

```
   ┌──────────────────────────────────────────────────────────────────────┐
   │                                                                      │
   │  pii_<name>s                                                         │
   │    └── one row per record. PII / FK / query-indexed columns,         │
   │        plus audit cols (created_at, updated_at, deleted_at, created_by)
   │        Soft-deletable via gorm.DeletedAt.                            │
   │                                                                      │
   │  chain_<name>s                                                       │
   │    └── append-only history. PK (key, field_name, version).           │
   │        Each chain-stored field gets its own row per change;          │
   │        version bumps via a BEFORE INSERT trigger.                    │
   │                                                                      │
   │  audit_pii_<name>s     [optional: create-audit-tables: true]         │
   │    └── per-mutation snapshot of OLD row + change_type + changed_by.  │
   │        Written by an AFTER UPDATE/DELETE trigger on pii_<name>s.     │
   │                                                                      │
   │  <name>s     (view)                                                  │
   │    └── joins pii + latest chain row per field. Single SELECT for     │
   │        Fetch. Surfaces HasPendingDrafts when chain-drafts is on.     │
   │                                                                      │
   │  <name>s_with_drafts  (view, chain-drafts mode only)                 │
   │    └── overlay view that surfaces DRAFTED chain values too.          │
   │                                                                      │
   └──────────────────────────────────────────────────────────────────────┘
```

Application code talks to a **generated repository** that wraps GORM and
threads a ctx-carried actor (`sdm.CtxWithActor`) into all three sinks
(`pii.created_by`, `chain.created_by`, `audit.changed_by`).

```
                  Application
                       │
                       ▼
              ┌─────────────────┐
              │   <Name>Repo    │   ◄── sdm.CtxWithActor(ctx, "alice")
              └────────┬────────┘
                       │ Create / Upsert / Update / SaveAll
       ┌───────────────┼─────────────────────┐
       ▼               ▼                     ▼
   INSERT/UPSERT   APPEND CHAIN           SELECT FROM
   pii_<name>s     chain_<name>s          <name>s (view)
       │                                       ▲
       │  AFTER UPDATE/DELETE  trigger         │
       ▼                                       │
   audit_pii_<name>s ◄── reads sdm.actor       │
   (snapshot of OLD)     session variable      │
                                               │
                Fetch / FetchBy* / Exists ─────┘
```

**Two opt-in knobs** in `sdm.cfg.yaml` change the generated surface:

| Knob | Default | Effect when **true** |
|---|---|---|
| `create-audit-tables` | `true` | Emits `audit_pii_<name>s`, the AFTER trigger, the `<Name>PiiAudit` struct, and `Repo.AuditLog`. See [PII audit log](#pii-audit-log). |
| `chain-drafts` | `false` | Each chain row carries a `status` (DRAFTED / CREATED / DROPPED). Repo emits `DraftChain` / `CommitChain` / `DropChain` + `Upsert` / `Update` (SaveAll / SaveChain are not emitted). Fetch gains a `drafted bool` parameter. See [Chain drafts](#chain-drafts-opt-in). |

## Quick start

```bash
# 1. Install the CLI
go install github.com/kapow-tech/sdm/cmd/sdm@latest

# 2. In your project: set up config + tooling
sdm config       # writes sdm.cfg.yaml
sdm setup        # installs protoc-gen-go, buf, protoc-gen-sdm; exports SDM protos

# 3. Annotate your .proto (see "Field annotations" below)
# 4. Generate
sdm generate

# 5. Use the generated repo
go run .
```

A complete worked example — proto files, generator config, application code,
SQL schema, and an integration test suite — lives at
[sdm-example/demo](https://github.com/jinuthankachan/sdm-examples).

## Engines: GORM or sqlc

The annotations, the schema and the repository surface are the same either way.
What differs is where the SQL comes from.

| | `engine: gorm` (default) | `engine: sqlc` |
|---|---|---|
| SQL | built at runtime by the ORM | generated, checked in, type-checked at build time |
| Row structs | hand-generated with `gorm:"..."` tags | derived by sqlc from the DDL |
| Driver | whatever the `*gorm.DB` was opened with | pgx/v5 |
| Constructor | `NewXxxRepo(db *gorm.DB)` | `NewXxxRepo(db SdmDB)` — a `*pgxpool.Pool` or a `pgx.Tx` |
| Extra artifacts | — | `<name>_sdm_queries.sql`, goose migrations (+ `sdm.migrations.state.json` in declarative mode), `sqlc.yaml`, the `sqlc` bindings package |

`gorm` remains the default, so nothing changes for an existing project until the
key is set; its output is untouched. Nothing in the two engines' *schema*
differs: `<name>_sdm_schema.sql` is the same either way. With `engine: sqlc` the
same DDL is also written as goose migrations, and `sqlc.yaml`'s `schema` points
at the migrations directory. sqlc reads only the `-- +goose Up` sections, so the
DDL that builds the database is what type-checks the queries and the two cannot
drift. `schema/<name>_sdm_schema.sql` is still written as a readable
current-state reference, but it is not fed to sqlc (that would define every
object twice).

### Turning it on

```yaml
# sdm.cfg.yaml
engine: "sqlc"

sqlc:
  out: "gen/sdmdb"        # where sqlc writes its bindings (default: <output>/sdmdb)
  package: "sdmdb"        # their Go package name (default: the last element of out)
  # import: ...           # their import path; derived from the nearest go.mod when omitted

migrations:
  dir: "gen/sql/migrations"   # goose migrations (default: <output-sql>/migrations)
  mode: "per-proto"           # or "declarative" (default: per-proto)
```

```bash
sdm generate
```

That writes the DDL, the goose migrations, the query set and `sqlc.yaml`, then runs `sqlc generate`
for you. If `sqlc` is not on `PATH` it says so and leaves the SQL in place for
you to run it yourself:

```bash
go install github.com/sqlc-dev/sqlc/cmd/sqlc@latest
```

`--engine sqlc` on the command line overrides the config key, which is handy for
generating a proto set both ways to compare the two repos.

### What gets written where

```
<output>/<proto dir>/
  <name>.pb.go                      protoc-gen-go
  <name>_sdm_repo.go                the repo, over the sqlc bindings
  sdm_helpers.go                    SdmDB, the transaction helper, pgtype codecs
<output-sql>/
  schema/<name>_sdm_schema.sql      tables, triggers, views — current-state reference, not read by sqlc
  query/<name>_sdm_queries.sql      one `-- name:` block per operation
  query/sdm_shared_queries.sql      the queries that are per-package, not per-message
<migrations dir>/                   default <output-sql>/migrations
  00001_<name>.sql                  goose migration (-- +goose Up / -- +goose Down)
  00002_<name>.sql                  ...
  sdm.migrations.state.json         declarative mode only; commit it
<sqlc.out>/
  db.go, models.go, querier.go, *.sql.go     generated by sqlc
sqlc.yaml                           generated next to sdm.cfg.yaml
```

Schema and queries go in sibling directories because sqlc wants them apart: the
migrations directory is the schema it type-checks against (only the
`-- +goose Up` sections), the other the queries it compiles. The migrations
directory may not be the `schema/` or `query/` directory. See
[Goose migrations](#goose-migrations-sqlc-engine) for how the files are named
and maintained.

### Using the generated repo

```go
pool, err := pgxpool.New(ctx, dsn)
if err != nil { ... }

repo := invoice.NewInvoiceRepo(pool)

ctx = sdm.CtxWithActor(ctx, "alice@acme.com")
if err := repo.SaveAll(ctx, inv, true); err != nil { ... }

view, err := repo.Fetch(ctx, inv.Id)
if err != nil { ... }

back, err := invoice.InvoiceFromView(view)   // the AsBaseModel equivalent
```

`SdmDB` is sqlc's `DBTX` plus `Begin`, because a write has to put the PII row
and the chain rows in one transaction. A `*pgxpool.Pool` satisfies it, and so
does a `pgx.Tx` — handing a repo an open transaction runs every method inside
it, and the repo's own transactions nest as savepoints.

### Differences to expect when porting a caller

Three, and no others:

1. **A missing row reports `pgx.ErrNoRows`**, not `gorm.ErrRecordNotFound`.
   `Fetch`, `FetchBy*`, `Update` and `ChangeLog` all use it.
2. **`View.AsBaseModel()` becomes `<Name>FromView(view)`**, and it returns
   `(*T, error)`. It has to be a function: the row struct is defined in the sqlc
   package, and Go does not allow methods on another package's type. The error
   is there because recovering a message field means unmarshalling stored JSON.
3. **Nullable columns are `pgtype` values on the view row** — `pgtype.Text`,
   `pgtype.Int8`, `pgtype.Timestamptz` — because that is how sqlc models
   nullability for pgx. Read them via `.String` / `.Int64` / `.Time` after
   checking `.Valid`, or just call `<Name>FromView`, which resolves NULL to the
   Go zero value the proto model would have used anyway.

`<Name>View`, `<Name>Pii`, `<Name>Chain` and `<Name>PiiAudit` are emitted as
type aliases for the sqlc row structs, so the type names in your code do not
change and you do not import the sqlc package directly.

### Reaching the rest of the query set

`Repo.Queries()` returns the full `*Queries`, including the queries no repo
method wraps — `Get<Name>Pii` (the PII row without the chain join),
`SoftDelete<Name>Pii`, and `Count<Name>ChainFieldValue` (the chain uniqueness
probe that was `Chain.EnsureUnique` under GORM). Calls through it bypass actor
attribution and chain bookkeeping, which is the point of keeping them off the
repo.

### A worked example

`exp/` in this repository is a runnable one: dummy protos covering every field
type and all three message shapes, both `chain-drafts` settings, and 82
assertions run against a Postgres in Docker.

```bash
cd exp && make demo
```

See [exp/README.md](exp/README.md).

## Storage layouts: chain or typed-versioned

The `sqlc` engine can write an entity's shared data two ways. They are not
variations of one schema — the tables, the repository surface and what the
database enforces are all different — so which one a project is on is a
decision about the project, not a tuning knob.

| | `storage: chain` (default) | `storage: typed-versioned` |
|---|---|---|
| A shared field is | a row of `(key, field_name, field_value TEXT, version)` in `chain_<name>s` | a typed column on `<name>s` |
| An object is read by | a view with one `DISTINCT ON` subquery per field | selecting a row |
| Column types | everything is `TEXT`; `''` stands for "unset" | `bytea`, `integer`, `bigint`, `boolean`, `text`, `timestamptz`, or whatever `(sdm.sql_type)` says |
| `NOT NULL`, `CHECK`, `UNIQUE`, foreign keys | not possible | ordinary column and table constraints |
| History | one row per field change | one row per version, holding the full typed snapshot |
| Versions | `MAX(version) + 1` in a trigger, per `(key, field_name)` | allocated under a row lock, per object |
| Writes | `SaveAll` — the values go in | `ProposeVersion` writes a draft, and `ApplyStep` records what the workflow does to it |
| Workflows | not a concept | the application's own, through `(sdm.app_status)`; a step that writes a value marked `(sdm.effective)` is what puts a version into effect |

Measured in a consumer with 20k invoices (240k chain rows):

| | `chain` | `typed-versioned` |
|---|---|---|
| list page, sorted or filtered on a shared field | 2–7 s | ~1–2 ms |
| the same page including the work in progress (`ListWithOpen`) | — | ~1 ms filtered, ~9 ms for a first page sorted |
| lookup by an indexed field | 4–5 s | ~0.5 ms |
| storage for the shared data | 104 MB | 7.6 MB |
| statements per write | ~30 | 4 for a step, 8 for the one that ends a workflow |

`chain` is the default and is untouched: a project that does not set the key
gets exactly what it got before. The two are mutually exclusive, and
`chain-drafts` belongs to `chain` only — asking for both is an error rather
than a silent precedence rule, because the draft/commit workflow stages
per-field chain rows and the typed layout proposes whole versions instead.

`create-audit-tables` is a chain-layout knob too, and is ignored here rather
than rejected, since its default is on: the history table *is* the audit trail
under this layout, and it records every version with the actor, the
organisation and the decision trail that produced it. Set it to `false` to say
so plainly in the config.

### Turning it on

```yaml
# sdm.cfg.yaml
engine: "sqlc"            # required: the gorm generator has only the chain layout
storage: "typed-versioned"
chain-drafts: false       # must not be true
```

`migrations.mode` defaults to `declarative` under this layout rather than
`per-proto`: a field is a column on the current table *and* on the history
table, so adding one is a diff against the previous schema that has to reach
both in the same migration. A run that changes no proto writes no migration.

There is a `--storage` flag on `sdm generate` with the same precedence as
`--engine`, and `--sdm_opt=storage=typed-versioned` for direct buf/protoc use.

### Proto → schema

Each message is an entity. Which tables it gets is decided by its fields and
by two message options that are independent of each other.

**`option (sdm.local) = true`** says the object never leaves this
organisation. There is no shared tier for the pii tier to be separate from, so
every field lands on the one current table and `tx_hash` is never written.

**`option (sdm.versioned) = false`** says the entity has no version
lifecycle: no `<name>s_history`, no `version` column, no triggers, and writes
that go straight into the current table. It defaults to true, so an entity
that says nothing is versioned.

All four combinations exist, and the table count does not depend on the tiers:

| | versioned (default) | `(sdm.versioned) = false` |
|---|---|---|
| has `(sdm.pii)` fields | `<name>s`, `<name>s_history` | `<name>s` |
| shared fields only | `<name>s`, `<name>s_history` | `<name>s` |
| `(sdm.local) = true` | `<name>s`, `<name>s_history` | `<name>s` |

Every versioned entity gets a history table and the same two triggers, so a
migration has the same shape whichever kind it is for. An unversioned entity's
current table is the versioned one with `tx_hash` and `remark` in place of the
`version` column, with every column annotation — the types, the `CHECK`s, the
`NOT NULL`s, the `UNIQUE`s, the foreign keys and the indexes — exactly as a
versioned entity's current table carries them. Those two columns stay because a
plain table may still be written from a chain transaction and has no history row
to keep the fact on.

`(sdm.references)` crosses the boundary in both directions. The foreign key is
always on the current table, pointing at the referenced entity's current
table, and neither side cares whether the other is versioned.

An entity needs **exactly one** `(sdm.primary_key)` field, which is the object's
identity and the column the history table is keyed by together with the version.
`(sdm.chain_identifier_key)` and `(sdm.auto_increment)` on the key belong to the
chain layout and are rejected here — a proposal has to name the object it is
for before the row exists. Problems like these are reported against the proto,
all of them at once, before anything is generated.

#### Types

| Proto | Column |
|---|---|
| `string` | `TEXT` |
| `bool` | `BOOLEAN` |
| `bytes` | `BYTEA` |
| `int32` (and the other 32-bit integers) | `INTEGER` |
| `int64` (and the other 64-bit integers) | `BIGINT` |
| `double` / `float` | `DOUBLE PRECISION` / `REAL` |
| `google.protobuf.Timestamp` | `TIMESTAMPTZ` |
| an enum used as a field type | `TEXT`, holding the value's proto name |
| a nested message, a repeated message, or `(sdm.json)` | `JSONB` |
| a repeated scalar | the scalar's type as an array, e.g. `TEXT[]` |

A field is `NOT NULL` unless it is declared `optional`. That is the whole rule,
and it applies to messages and timestamps as well as to scalars: a value that
may be absent has to say so in the proto, and a field that does not say so and
is left unset is refused by the database rather than stored as a zero.

An enum **declared** on a message and never used as a field type produces the Go
enum and nothing in the database — which is where an application's approval
stages belong, since what they mean is the application's business.

#### New annotations

| Annotation | Effect |
|---|---|
| `(sdm.sql_type) = "numeric(78,0)"` | Overrides the derived column type, verbatim. The value is still written and read as the proto type, cast through it, so a `string` field stored as `numeric(78,0)` or `char(3)` stays a `string` in Go. |
| `(sdm.check) = "amount >= 0"` | A `CHECK` constraint on the column, emitted verbatim after its definition, so it may name only this column. |
| `(sdm.field_group) = "money"` | Recorded in `sdm.migrations.state.json` and otherwise unused today. It exists so that moving from one open draft per object to one per field group is a plain migration rather than a re-derivation. |
| `(sdm.app_status) = true` | Marks the enum field holding **the application's own status**. At most one per entity, it must be an enum, it cannot be repeated, optional or `(sdm.pii)`, and the entity must be versioned. sdm does not define its values or enforce an order between them: it reads the two markers below and nothing else. |
| `(sdm.effective) = true` | An **enum value** option: writing this value finishes a version's workflow, and the version takes effect. |
| `(sdm.rejected) = true` | An enum value option: writing this value ends the workflow without the version taking effect. A value may carry one marker or neither; both, or either on an enum no `(sdm.app_status)` field uses, fails generation. |
| `option (sdm.local) = true` | A message option, not a field one: the entity is local (see above). It says nothing about versioning. |
| `option (sdm.versioned) = false` | A message option: the entity has no history table and no lifecycle (see above). Defaults to true. |

`(sdm.primary_key)`, `(sdm.unique)`, `(sdm.query_index)`, `(sdm.references)`
and `(sdm.json)` all apply, to real columns. `(sdm.unique)` is a `UNIQUE`
constraint, `(sdm.query_index)` an index, and `(sdm.references)` a foreign key
to the referenced entity's primary key **and** an index on it — all on the
current table the column is on. The index under a foreign key is sdm's
addition: Postgres does not create one, and `XFilter` offers the column, so
without it narrowing a page on a foreign key would be the scan the filter
promises not to be. `(sdm.query_index)` on a column that already carries
`(sdm.references)` is redundant and yields one index, not two.

The history table carries none of the constraints: it holds many versions of
one object, so a `UNIQUE` on it would refuse the second version that keeps a
value, and a version naming something that does not exist has to be storable
so that it can be refused. Only `NOT NULL`, the column types and the
`(sdm.check)` expressions are on both.

That has a consequence worth planning for: a clash on a `UNIQUE` column or a
foreign key is not detected when a version is proposed, or at any point during
its workflow, but at the step that **puts it into effect** — after whatever had
to agree to it has. Two organisations can each have a draft taking the same
unique value, and the second one to finish is the one that fails. sdm does not
pre-check it; see the limitations at the end for why an advisory check cannot
be made authoritative.

### Table shapes

Two tables per versioned entity. There is no table for the `(sdm.pii)` tier:
those are columns of these two, and what makes them private is that only the
organisation holding them has values there.

**`<name>s`** — one denormalized row per object, holding the version in effect:

```
<pk>              the primary-key field, typed
<shared fields>   the typed fields, declared nullability kept
<pii fields>      the same, but always nullable — see below
version   int     NOT NULL — which history version this row holds
```

No `tx_hash` and no `remark`. The version number names the history row, and
that row holds the transactions the version went through and whatever note
travelled with it; copying either here would be two places to disagree.

An unversioned entity's table is this with `tx_hash bytea` and `remark text`
in place of `version`: it has no history row to name, so what it knows about
where it came from has to be on the row.

**`<name>s_history`** — one row per version, kept forever:

```
<pk>, version                 primary key (<pk>, version)
base_version      int         the version this one was proposed against;
                              NULL for the first
<shared fields>               the typed snapshot, declared nullability kept
<pii fields>                  the same, but always nullable
version_status    text        NOT NULL DEFAULT 'DRAFT',
                              CHECK over the four statuses below
effective_from    timestamptz when this version took effect
effective_to      timestamptz when it stopped; NULL while it still is
source            text        CHECK ('USER', 'CHAIN')
tx_hashes         bytea[]     NOT NULL DEFAULT '{}' — every chain transaction
                              this version went through, in order; append-only
proposed_by       text
proposed_by_org   text
proposed_at       timestamptz
actions           jsonb       NOT NULL DEFAULT '[]' — the decision trail,
                              append-only
remark            text
```

The lifecycle column is `version_status`, not `status`. That is deliberate:
`status` is the name an application reaches for first, and it belongs to the
application — the entity's `(sdm.app_status)` field can simply be called
`status`, and sdm will not be in the way.

Every pii column is nullable on **both** tables whatever the proto field says,
and that is the one asymmetry in the layout worth knowing about. Workflows run
on chain and **every** organisation records every step, but only the one that
proposed a version holds its private values. `NULL` is how the others record
not holding them — the alternative is storing `''` and `0`, which is the thing
this layout exists to stop.

`tx_hashes` is a trail rather than a single hash because a version goes through
several transactions, one per step. The history guard allows appending to it
and nothing else — not a rewrite, not a reorder, not a truncation — so how a
version was decided cannot be edited after the fact. The same holds for
`actions`. An `sdm.Action` carries its own `TxHash`, which is what says which
step each entry belongs to, and what makes `ApplyStep` idempotent.

Plus three kinds of index on the history table:

| Index | What it is for |
|---|---|
| `<name>s_history_one_open` | A unique index on the primary key where `version_status = 'DRAFT'`. This is what allows **one open draft per object**, and it is what every read of the draft looks it up by — so joining the draft on needs no ordering and no choosing. |
| `<name>s_history_effective_idx` | `(<pk>, effective_from DESC)` where the status is `EFFECTIVE` or `SUPERSEDED` — the as-of read. The column is a `timestamptz`, which a btree orders the same way a date was ordered, so as-of stays one backwards index scan. |
| `<name>s_history_<col>_idx` | One per filterable column, partial on `DRAFT`. This is the draft side of a `ListWithOpen` filter: the same narrowing the current table's own index answers, over the objects that have no current row. |

The partial indexes keep a with-open read off every version whose workflow is
over, and those are all but a handful of the table.

The one-open index is named after neither its columns nor its predicate, so
widening it to `(<pk>, field_group)` later is a plain `CREATE`/`DROP INDEX`
rather than a rename every caller has to learn about.

### Three statuses, and sdm owns one

The thing to get right about this layout is that three different things are
going on, and only one of them is sdm's.

| | What it is | Where it lives |
|---|---|---|
| **The version's lifecycle** | Whether this version of the object is being worked out, in force, retired or refused | `version_status` — sdm's, and the only one it owns |
| **The application's status** | What the object is doing, as the application understands it: `CREATED`, `SELLER_APPROVED`, `Redeemable` | An ordinary enum column on the entity, marked `(sdm.app_status)` |
| **The transaction's state** | Whether the transaction carrying a change is queued, sent, confirmed or failed | The application's outbox. **sdm has no column for it and makes no assumption about it** |

Keeping them apart is what the redesign was for. When they were one column it
was impossible to say when a version was proposed as against when its chain
event came back, and there was nowhere safe to put the application's own
status: writing it before the chain confirmed the change left nothing to undo
if the transaction failed.

#### The version's lifecycle

```
   ProposeVersion ───► DRAFT ───► EFFECTIVE ───► SUPERSEDED
                         │            ▲
      DiscardDraft ◄─────┤            │ a newer version takes effect
                         └──────► REJECTED
```

| Status | Meaning |
|---|---|
| `DRAFT` | The version is going through its workflow. It is not in force, its data may still change, and **at most one version per object may be a draft** — `<name>s_history_one_open` enforces it. |
| `EFFECTIVE` | The workflow finished with a value marked `(sdm.effective)`. This is the version the current row holds. It says the workflow is done, **not** that the chain has confirmed anything — confirmation is what made the applier write the step that finished it. |
| `SUPERSEDED` | The version was in force until a newer one took effect. Its `effective_to` is where the newer one starts. |
| `REJECTED` | The workflow ended with a value marked `(sdm.rejected)`. The version is kept — a change that was proposed and refused is part of the record — and the number is not reused. |

Those three moves are the only ones there are, and a version is always born a
`DRAFT`. The guard on the history table refuses everything else, from any
writer, by any route.

#### The application's status, and the two markers

`(sdm.app_status)` marks the enum field holding it. sdm does not define the
values, does not enforce an order between them, and has no opinion about who
may set which. It reads exactly two things — the markers on the values:

```proto
message Invoice {
  enum Status {
    STATUS_UNSPECIFIED = 0;
    CREATED            = 1;
    SELLER_APPROVED    = 2;
    BUYER_APPROVED     = 3 [(sdm.effective) = true];
    REFUSED            = 4 [(sdm.rejected) = true];
  }

  string invoice_id = 1 [(sdm.primary_key) = true];
  // ...
  Status status = 18 [(sdm.app_status) = true];
}
```

A step that writes `BUYER_APPROVED` finishes the workflow and the version takes
effect. One that writes `REFUSED` ends it and the version is rejected. One that
writes `SELLER_APPROVED` is a step along the way, and the version stays where
it is. The generated `InvoiceStepOutcome(status)` is that mapping, exported so
that an applier can ask before it writes anything.

An entity with no `(sdm.app_status)` field — a registry entry, say, with no
workflow of its own — gets an `ApplyStep` that takes `sdm.StepOutcome`
(`StepOngoing`, `StepEffective`, `StepRejected`) directly. Same mechanism, the
choice made in Go instead of read off an enum.

#### Where to put the markers

This is the one modelling decision the layout asks of you, and getting it
wrong is the only way to end up fighting the frozen data.

**Put `(sdm.effective)` where the object's data is agreed, not at the end of
its business flow.** From that point:

- the object exists for everyone, and child entities can point at it with
  foreign keys;
- the rest of its flow is status-only steps on the version in effect.

A trade instrument is agreed when it is issued, not when it is settled. So
`ISSUED` carries the marker and `SETTLED` does not, and everything between
them is a step on the version that took effect.

**`(sdm.rejected)` is only for outcomes that end a draft's workflow.** A
refusal *after* the object has taken effect is an ordinary status value with no
marker: the object stays in effect and carries that status. Documents refused
is not the instrument refused. sdm enforces this — a marked value on anything
but a draft is `sdm.ErrMarkedNotDraft` — because once the instrument exists,
other rows may already point at it and there is nothing left to withdraw.

**Data that keeps changing after the object takes effect belongs in its own
entity, keyed by the parent's id, with its own versions.** Documents submitted
during a review are the example: they change several times over the life of one
instrument, and they are not the instrument. Given their own entity, each
submission is a version of *them* — v2 takes effect, v1 is superseded — and the
parent's frozen data never needs an exception.

**A child entity with a foreign key to its parent can only be created once the
parent is effective.** The key points at the parent's current row, and that row
is written by the step that ends the parent's workflow. Proposing the child
earlier is allowed — the history table carries no foreign keys — and the step
that would put it into effect is refused by the database.

##### Worked example

| Step | Parent `Request` | Child `RequestDocuments` |
|---|---|---|
| Created by the buyer | v1 `DRAFT`, status `CREATED` | — |
| Buyer checker and issuer maker approve | v1 `DRAFT`, `BUYER_APPROVED`, then `ISSUER_MAKER_APPROVED` | — |
| Issuer checker approves, and the instrument is issued — `(sdm.effective)` | v1 **`EFFECTIVE`**, `ISSUED` | — |
| Seller uploads documents | v1 `EFFECTIVE`, `DOCS_SUBMITTED` (status only) | v1 `DRAFT`, then `EFFECTIVE` when the submit event arrives |
| Issuer asks for more documents | v1 `EFFECTIVE`, `MODIFICATION_REQUESTED` | — |
| Buyer uploads the extra documents | v1 `EFFECTIVE`, `DOCS_SUBMITTED` | v2 `DRAFT`, then `EFFECTIVE`; v1 `SUPERSEDED` |
| Seller checker rejects the documents | v1 `EFFECTIVE`, `DOCS_REJECTED` — ordinary status, **no marker** | — |
| Final approval, then settlement | v1 `EFFECTIVE`, `REDEEMABLE`, then `SETTLED` | — |

One version of the request for its whole life, and eight decisions on it. The
flow after issuance produced no versions at all, because none of it changed
what the instrument is.

And when the issuer checker refuses instead, before issuance — `ISSUER_REJECTED`
carrying `(sdm.rejected)`:

| Step | Parent `Request` |
|---|---|
| Created, buyer checker approves | v1 `DRAFT`, `BUYER_APPROVED` |
| Issuer checker refuses — `(sdm.rejected)` | v1 **`REJECTED`**, `ISSUER_REJECTED` |

There is no current row, so nothing can point at the request — and it is still
returned by `Get`, `List` and `ListWithOpen`, labelled `REJECTED`, because a
request that was refused is an outcome and not an absence. See
[Listing what is not in effect yet](#listing-what-is-not-in-effect-yet).

`exp/typed/typedtest/parentchild_test.go` is this example, run against
Postgres, including the child refused by the foreign key while the parent is
still a draft.

#### What the transaction is doing is not here

There is no `SENT`, no `PENDING`, no `FAILED`. A version is proposed and stays
a draft until a step ends its workflow, so when the transaction carrying a
change fails there is **nothing in sdm to undo** — nothing in sdm moved. The
application retries, or a later step rejects the version. Which transactions a
version went through is recorded, in `tx_hashes` and on each action, but that
is history, not state.

#### What the database enforces

Two triggers, so that none of it depends on going through the repo.

**The history guard**, on `<name>s_history`:

1. a version is born a `DRAFT` — an insert in any other status raises `SD003`;
2. `version_status` moves only along the three arrows above, or `SD003`;
3. the data of a version that has left `DRAFT` cannot change, or `SD004`.
   While a version is `EFFECTIVE` the application's own status column is still
   writable — that is the one thing a step may still write — and once a version
   is `SUPERSEDED` or `REJECTED` nothing may change but its decision trail;
4. `tx_hashes` and `actions` are append-only, or `SD006` / `SD007`: a step may
   be added, and what was recorded cannot be edited.

**The current-row check**, on `<name>s`: a row may only name a version that
exists (`SD001`) and is `EFFECTIVE` (`SD005`), and it must carry that version's
own values, every column of both tiers (`SD005`).

`ApplyStep` copies those values from the history row inside the database, so
its own write passes. Every other write fails: an `UPDATE` that edits a current
row in place leaves the row disagreeing with the version it names, and that is
the one thing this layout promises cannot happen. There is no statement, by any
route, that leaves a current row holding something other than the version it
says it holds.

#### Effective times

The step that finishes a workflow sets `effective_from` to the instant it was
given with `sdm.WithEffectiveDate(t)`, else the one the proposal asked for with
`sdm.WithEffectiveFrom(t)`, else `now()`; and closes the version it replaces at
exactly that instant. The periods abut, are half-open `[from, to)`, and an
instant is covered by exactly one version, which is what `AsOf` reads.

Both columns are `timestamptz` and the value is stored as given: nothing is
rounded to a day. So two versions taking effect on the same day hold two real
periods, and `AsOf` distinguishes them — a version that took effect at 14:00 is
not in effect at 09:00, and asking at 09:00 answers with the one before it. The
precision is a `timestamptz`'s, which is microseconds.

The applier's instant wins so that replaying a chain writes the times the
events carry rather than the moment the replay happens to run. The default is
`now()`, which is the *transaction's* timestamp rather than a fresh clock
reading, so the promotion and the supersede that closes the outgoing period
agree to the microsecond and leave no gap between the two periods.

There is no date-shaped read. `AsOf(ctx, id, on)` compares `on` as given, and
asking about a whole day means passing that day's start in the zone the day is
reckoned in — `time.Date(y, m, d, 0, 0, 0, 0, loc)`. sdm will not pick the zone
for you: which zone a civil date means is the application's business, and an
sdm that assumed UTC would be quietly wrong for everyone who does not.

#### The same event twice

`ApplyStep` can be called again with an event it has already recorded, which is
what makes replaying a stream — or bringing an organisation up from an empty
database — a straight loop rather than a loop with a "have I done this already"
query in it.

It reads the version under a row lock and asks whether the action's `TxHash` is
already in the trail. If it is, the call does nothing at all: no second
decision is appended, no date moves, no row is rewritten. If it is not — and a
step with no hash at all never is — the step is recorded.

### Repo API

Per entity, where `<pk>` is the primary key's Go type and `XStatus` the
`(sdm.app_status)` field's enum:

```go
// reads — the version in effect
Get(ctx, id <pk>) (*XCurrent, error)
GetWithOpen(ctx, id <pk>) (*XCurrent, *XVersion, error)
List(ctx, XFilter, XOrder, sdm.Page) ([]XCurrent, error)
Count(ctx, XFilter) (int64, error)

// reads — in effect or not, one row per object
ListWithOpen(ctx, XFilter, XOrder, sdm.Page) ([]XListed, error)
CountWithOpen(ctx, XFilter) (int64, error)

// writes — the API
ProposeVersion(ctx, id <pk>, pii *X, proposedShared *X,
               opts ...sdm.WriteOption) (int32, error)
UpdateDraftPII(ctx, id <pk>, version int32, pii *X) error
DiscardDraft(ctx, id <pk>, version int32) error

// writes — the applier
ApplyStep(ctx, id <pk>, version int32, status XStatus, fields *X,
          action sdm.Action, opts ...sdm.WriteOption) error

// every version
History(ctx, id <pk>) ([]XVersion, error)
GetVersion(ctx, id <pk>, version int32) (*XVersion, error)
AsOf(ctx, id <pk>, on time.Time) (*XVersion, error)

// the markers, read out loud
XStepOutcome(status XStatus) sdm.StepOutcome

Queries() *sdmdb.Queries
```

An entity with no `(sdm.pii)` field has no `pii` parameter on
`ProposeVersion` and no `UpdateDraftPII` — there is nothing only it holds. One
with no `(sdm.app_status)` field takes `sdm.StepOutcome` where `XStatus` is
above, and has no `XStepOutcome`.

`XCurrent` and `XVersion` wrap the proto message rather than restating its
fields — the typed columns *are* the message — and add the bookkeeping:
`Version` on the first; `VersionStatus`, the effective period, the source, the
proposer, `TxHashes` and the `actions` trail on the second. On a version this
organisation did not propose, the message's pii fields come back zero — the
columns are `NULL` — which is what "we do not hold this" looks like in Go.

`XFilter` has a pointer per indexed column and `XOrder` a constant per
sortable one, both closed sets the generator derives from the annotations. That
is what keeps `List` honest: a narrowed, sorted page is an index scan, and the
statement it builds can never name a column outside the set.

#### The three writes

**`ProposeVersion`** is what the API calls when a user asks for a change. It
writes a draft and nothing else: the current row is exactly what it was. The
first version of an object is 1 and is based on nothing; every later one is
numbered after the highest this organisation has allocated and based on the
version in effect. A second draft while one is open reports
`sdm.ErrDraftOpen` — finish the one that is there, or discard it.

The two halves are separate arguments on purpose. `pii` carries the values
only this organisation holds and `proposedShared` the ones everybody will see;
only the private fields are read from the first and only the shared ones from
the second, so neither can reach past its half, and the identity comes from the
`id` parameter rather than from either message. A nil `pii` writes none, which
is what an organisation recording a change it holds no private data for does.

**`UpdateDraftPII`** corrects the private tier of an open draft. The private
tier is local: it is on no chain event and no other organisation holds it, so
correcting it needs nobody's agreement and no step — and it produces no new
version. What it does need is an open draft; once a version's workflow is over
its values are what was decided on, and `sdm.ErrNotDraft` says so. It replaces
every private column, so read the draft first and send back what should stay.

**`ApplyStep`** is what the applier calls when a chain event comes back, and
the only thing that writes the current table.

On a draft it writes the application's status and any shared values the event
carries. On the version in effect it writes the status and nothing else —
`fields` must be nil, because changing data after a version has taken effect
means proposing a new version, and `sdm.ErrStepNotAllowed` says so. On a
version whose workflow is over it does nothing: `sdm.ErrFrozen`.

It always appends `action` to the version's decision trail — actor,
organisation, decision, remark, transaction and time — with the empty fields
filled in from the ctx and the clock. Then the marker on the status decides the
rest: take effect, reject, or neither.

A version this organisation has no row for is one another organisation
proposed. `ApplyStep` writes it as a draft with `source` `CHAIN` first, from
the values the step carries plus this organisation's own private values carried
forward from the version in effect, and then applies the step to it. So an
organisation can be brought up from an empty database by replaying the chain,
and a version whose very first event is the one that ends its workflow needs no
special case. A step naming an unknown version and carrying no values has
nothing to write it from: `sdm.ErrNoSuchVersion`.

**Where the status comes from is the application's business.** `ApplyStep`
takes it as an argument and never reads it out of an event, because an
application's own statuses and the chain's need not be the same set — in the
invoice-registry gateway the chain has 19 and the gateway 25 — and where they
differ only the application can say which of its own a given event means. Some
appliers take it from the event payload; others from their own record of the
request they sent, which is the outbox row they are closing out. sdm does not
need to know, and deliberately does not ask.

A decision's free-text note goes in `action.Remark`, not in a field of the
entity. That is the pattern to follow: recording a decision then never produces
a new version, because a note about a decision is not data about the object.

#### Listing what is not in effect yet

`List` reads the current table, so an object whose first version is still going
through its workflow is not in it: there is no current row yet. That is right
for "what is in effect" and wrong for most screens, so `ListWithOpen` and
`CountWithOpen` answer the other question — one row per object, whether or not
it has a version in effect:

```go
type XListed struct {
	X           *X        // the values shown
	Version     *int32    // the version in effect, nil if none is
	OpenVersion *int32    // the open draft, nil if there is none
	OpenActions []sdm.Action
	OpenRemark  *string
}
```

The values are the ones in effect where a version is, and the open draft's
where none is. Private columns come from the row either way, `NULL` where this
organisation holds none.

A version that was **rejected** is not shown. It is kept in the history — a
change that was proposed and refused is part of the record, and `History` has
it — but it is not an open draft and there is nothing in progress about it. So
an object whose only version was rejected appears in neither read, which is the
same thing as saying it has nothing in effect and nothing under way.

The filter and the order apply to the values **as shown**, whichever side a
given row's came from, so a page reads the same way throughout.
`XFilter.OpenDraft` narrows on whether there is a draft at all: `true` shows
only the work in progress, `false` only what is settled, and nil — the zero
value — shows both. Nothing is hidden by default, and `List` and `Count`
ignore the field, because no draft is visible from the current table.

##### What a with-open page costs

The read has two sources, and the shape it is assembled in is what keeps it
off the rows a page cannot contain. The candidates are a `UNION ALL` of two
narrowed reads rather than of two whole tables: the filter is pushed into both,
the current side narrowing on the current table's own indexed columns and the
draft side on the same columns of the draft. The draft side reads only `DRAFT`
rows, which `<name>s_history_one_open` is partial on, so it never touches a
version whose workflow is over. And where the page has a limit, each side is
ordered and cut to the rows the page could contain before the two are merged,
each with the primary key breaking a tie so that the two cuts and the merge
over them agree completely.

That one draft per object is unique is what makes the draft side a plain join
and a plain filter: there is nothing to choose between, so no row can be picked
by a filter that the unfiltered read would not have picked.

So a with-open page costs a page of value lookups — much like `List` — plus one
primary-key lookup for every draft open anywhere in the table. That last part
is the cost that cannot be indexed away: a draft's own row does not say whether
its object has a version in effect, and asking that in bulk means reading the
current table whole. The cost follows the size of the page and the amount of
work in progress, not the number of objects. Over 20k invoices with 300 drafts
open, a filtered lookup is ~1 ms and a first page sorted by an indexed column
~9 ms.

A page with no limit, and any page narrowing on `OpenDraft`, is read in one
pass over both sources instead — the same statement with the cuts left out,
because there is nothing to cut to in the first case and, in the second,
whether an object has a draft is not on the current row. Such a read still
narrows both sides, so it is not the scan it was.

#### Options

`sdm.WriteOption` covers the parts of a write that are neither values nor
identity:

| Option | Where it applies |
|---|---|
| `sdm.WithEffectiveFrom(t)` | `ProposeVersion` — a change agreed now and due later |
| `sdm.WithEffectiveDate(t)` | `ApplyStep` — the instant the finishing step puts the version into effect from, overriding both the above and the moment it runs |
| `sdm.WithRemark(s)` | `ProposeVersion` — the note that travels with the version itself |
| `sdm.WithTxHash(h)` | the direct writes of an unversioned entity, which have no version to hang a trail on |

Who is acting comes from the context, via `sdm.CtxWithActor` and
`sdm.CtxWithActorOrg`: `ProposeVersion` stores both in `proposed_by` and
`proposed_by_org`, and `ApplyStep` fills them in on the action where the action
did not name them.

#### An unversioned entity's repo

`option (sdm.versioned) = false` replaces the whole write half with four
verbs, and keeps the read half as it is:

```go
Get(ctx, id <pk>) (*XCurrent, error)
List(ctx, filter XFilter, order XOrder, page sdm.Page) ([]XCurrent, error)
Count(ctx, filter XFilter) (int64, error)

Insert(ctx, m *X, opts ...sdm.WriteOption) error
Update(ctx, m *X, opts ...sdm.WriteOption) error
Upsert(ctx, m *X, opts ...sdm.WriteOption) error
Delete(ctx, id <pk>) error

Queries() *sdmdb.Queries
```

There is no `ProposeVersion`, `UpdateDraftPII`, `ApplyStep`, `DiscardDraft`,
`History`, `GetVersion`, `AsOf` or `GetWithOpen`, and `XVersion` does not
exist: there are no versions to have them for. `XCurrent` loses its `Version`
field and gains `TxHash` and `Remark`, which an entity with no history row has
nowhere else to keep.

`Insert` fails if the object is there, `Update` reports `sdm.ErrNoSuchObject`
if it is not, `Upsert` does not mind either way — the conflict is taken on the
primary key alone, so a row colliding on another `UNIQUE` column is still an
error — and `Delete` reports `sdm.ErrNoSuchObject` for a row that was not
there. One table, one statement, whatever the tiers. The two options that apply
are `sdm.WithTxHash(h)` and `sdm.WithRemark(s)`, which fill in the two columns
the proto does not describe.

`(sdm.app_status)` on an unversioned entity fails generation: there is no
version for a status to finish, so nothing would read the markers.

Switching an entity between versioned and unversioned is a declarative
migration like any other: the history table, the triggers and the `version`
column are created or dropped together. Dropping them loses every version of
every object that is still there, and nothing recreates it, so that direction
is **refused** unless `sdm generate --allow-drop-history` says it is meant.

The errors are sentinels in `pkg/sdm`, matched with `errors.Is` and wrapped
around what the database said:

| Error | When |
|---|---|
| `sdm.ErrDraftOpen` | the object already has a draft going through its workflow |
| `sdm.ErrStale` | the object moved on while the draft was being decided on |
| `sdm.ErrBadTransition` | something tried to move `version_status` where it cannot go |
| `sdm.ErrFrozen` | something tried to change the data of a version that has left `DRAFT` |
| `sdm.ErrStepNotAllowed` | `ApplyStep` was given shared fields to write on a version that is already in effect |
| `sdm.ErrVersionMismatch` | a current row holds something other than the version it names, or names one that is not `EFFECTIVE` |
| `sdm.ErrNotDraft` | `UpdateDraftPII` or `DiscardDraft` found a version that is not an open draft |
| `sdm.ErrTxHashesAppendOnly`, `sdm.ErrActionsAppendOnly` | something tried to rewrite or shorten a version's trails |
| `sdm.ErrNoSuchVersion` | the named version does not exist, and the step carried nothing to write it from |
| `sdm.ErrNoSuchObject` | `Update` or `Delete` on an unversioned entity found no such row |
| `sdm.ErrBadStatus` | an outcome outside `sdm.StepOngoing`, `StepEffective`, `StepRejected` |

A missing object reports `pgx.ErrNoRows`, as in the chain layout.

#### The chain path, end to end

The three roles a product built this way has, and what each one calls:

| | What it does | What it calls |
|---|---|---|
| **The API** | writes local state when a user asks for something | `ProposeVersion`, `UpdateDraftPII` |
| **The dispatcher** | sends transactions to the chain | nothing in sdm. It reads the draft and writes its own outbox |
| **The applier** | processes chain events | `ApplyStep`, once per event |

The dispatcher is the interesting absence. It needs the draft, which it reads,
and it needs somewhere to record that a transaction is in flight, which is its
own outbox — `chain_ops`, or whatever the product calls it. sdm is not told,
because what it would do with the answer is nothing: a draft is a draft whether
a transaction is in the air or not.

So a change goes:

```
  user asks        → ProposeVersion       → DRAFT, nothing else moves
  dispatcher sends → (its own outbox)     → sdm untouched
  event comes back → ApplyStep(status, …) → the status moves; if the status is
                                            marked, the version takes effect
                                            or is rejected
  transaction fails→ (its own outbox)     → sdm untouched; the draft is still
                                            open, still the only one, still
                                            editable. Retry, or reject it with
                                            a step.
```

An applier that is catching up, or coming up from nothing, calls `ApplyStep`
for every event in order. Versions it has never seen it writes; events it has
already recorded it skips, by the transaction hash on the action. There is no
separate recovery path.

The repo runs its statements itself rather than through the methods sqlc
derives from them, because `List` appends the conditions and the `ORDER BY` its
filter and order ask for and no static statement can stand in for every
combination. The query file is emitted from the same strings all the same:
`sqlc generate` type-checks every statement in it against the schema, so a
column that does not exist fails generation rather than a request, and the
bindings stay reachable through `Queries()`.

### What is out of scope

The workflow itself: which statuses an application has, in what order they may
follow one another, how many approvals a change needs, who may approve or edit,
whether maker may be checker. sdm reads two markers off the status enum and
nothing else — it will not stop `CREATED` following `BUYER_APPROVED`, because
it has no idea whether that is wrong.

Also out of scope: **transaction state, retries and the outbox**, which belong
to the application; choosing the effective instant (a gateway typically uses the
timestamp the event carries and passes it as `sdm.WithEffectiveDate`; a future
time is possible, and nothing schedules it — the version takes effect when the
step arrives); keyset paging, which `ListWithOpen` does not do; sharing with other
organisations; and erasure.

### A worked example

`exp/typed/` is runnable: one entity of each kind, every field type that takes
its own code path, the seven scenarios of the section above asserted against a
Postgres in Docker, every rule the two triggers enforce, and the read budget
measured over 20k objects.

```bash
make exp-typed
```

See [exp/typed/README.md](exp/typed/README.md).

## Features

### Field annotations (`sdmprotos/annotations.proto`)

| Annotation | Effect |
|---|---|
| `(sdm.primary_key) = true` | Column is the PII table primary key. |
| `(sdm.auto_increment) = true` | Generates `BIGSERIAL` in SQL and `autoIncrement` GORM tag; assigned value is copied back to the model on Create. |
| `(sdm.chain_identifier_key) = true` | Field's value is used as the chain table key (defaults to the PK if absent). Lets you use an opaque `user_id` string while the PK stays a numeric `id`. |
| `(sdm.pii) = true` | Column lives in `pii_{name}s` (sensitive, single row per record). |
| `(sdm.query_index) = true` | Column lives in PII for indexed lookups (no `pii` flag needed). |
| `(sdm.hashed) = true` | Adds a `hashed_{field}` chain row containing `sha256(value)`. Combines freely with `pii`. |
| `(sdm.unique) = true` | Emits a SQL `UNIQUE` constraint **and** generates `FetchBy{Field}` / `ExistsBy{Field}` methods. |
| `(sdm.references) = "Type.field"` | Emits a foreign key. The referenced field must be `UNIQUE` or `PRIMARY KEY`. Reference fields are placed in the PII table. |
| `(sdm.json) = true` | String field stored as Postgres `JSONB`; Go side uses `datatypes.JSON`. |
| `(sdm.sql_type) = "numeric(78,0)"` | Overrides the derived column type, verbatim. Read only by `storage: typed-versioned`, where columns are real typed columns; the chain layout keeps every shared value in a `TEXT` `field_value` and ignores it. |
| `(sdm.check) = "amount >= 0"` | A `CHECK` constraint on the column. Read only by `storage: typed-versioned`. |
| `(sdm.field_group) = "money"` | Recorded in the migration state and otherwise unused today; see [Storage layouts](#storage-layouts-chain-or-typed-versioned). |
| `(sdm.app_status) = true` | Marks the enum field holding the application's own status. Read only by `storage: typed-versioned`, where the `(sdm.effective)` and `(sdm.rejected)` markers on that enum's values say which of them end a version's workflow. |

There are two **enum value** options, `(sdm.effective)` and `(sdm.rejected)`,
which only mean anything on the enum an `(sdm.app_status)` field uses; see
[Storage layouts](#storage-layouts-chain-or-typed-versioned).

And two **message** options. `option (sdm.local) = true` says the entity's rows
never leave this organisation; `option (sdm.versioned) = false` says it has no
version lifecycle. Both are read only by `storage: typed-versioned`.

**Where does each field land?**

| Annotations present | PII column | Chain column | View column |
|---|---|---|---|
| `primary_key`, `pii`, `query_index`, `references` | ✅ | — | ✅ (from PII) |
| neither of the above | — | ✅ (versioned) | ✅ (latest chain value) |
| `hashed` | (PII column also) | ✅ extra `hashed_<field>` row of `sha256(value)` | ✅ extra `Hashed<Field>` column |
| `auto_increment` on PK | ✅ as `BIGSERIAL` | — | ✅ |

Fields with no annotation default to chain-stored.

### Type handling

| Proto type | PII Go type | Chain serialization | View Go type |
|---|---|---|---|
| `string`, `int32`, `int64`, `bool` | Native | `fmt.Sprintf("%v", …)` | Native |
| `enum` | Typed enum | `fmt.Sprintf("%v", …)` (enum's registered name) | `string` (recovered to typed enum by `AsBaseModel` via `EnumType_value`) |
| `string` + `(sdm.json) = true` | `datatypes.JSON` | Raw JSON text | `datatypes.JSON` |
| `google.protobuf.Timestamp` | `time.Time` (via `.AsTime()`) | `time.RFC3339Nano` text (view casts back via `::timestamptz`) | `time.Time` |
| Nested `MessageType` | `*MessageType` (with `serializer:protojson`) | `protojson.Marshal(...)` | `*MessageType` (auto-decoded by serializer) |
| `repeated string` | `pq.StringArray` (`text[]`) | `pgArrayLiteral` → `{a,b,c}` | `pq.StringArray` (`text[]`) |
| `repeated MessageType` | `[]*MessageType` (with `serializer:protojsonArray`, stored `jsonb`) | JSON array, element-wise protojson | `[]*MessageType` (auto-decoded by serializer) |

Postgres `timestamptz` has microsecond precision (6 fractional digits) — `time.Time`
values with nanosecond precision get truncated on round-trip.

The `protojsonArray` serializer (auto-emitted in `sdm_helpers.go` when any
recorded message has a `repeated MessageType` field) handles
`[]*MessageType ↔ JSON array bytes` for both the PII column and the View
column. Empty / nil slices round-trip as the literal `[]`.

### Baked-in audit + soft-delete

Every PII table receives four columns by default:

```sql
created_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT CURRENT_TIMESTAMP,
updated_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT CURRENT_TIMESTAMP,
deleted_at TIMESTAMP WITH TIME ZONE NULL,
created_by TEXT NOT NULL DEFAULT '',
```

`created_by` is set at INSERT from the actor on the ctx (see [Actor
attribution](#actor-attribution) below) and is preserved across upserts.
There is **no** `updated_by` column — "who last updated this row" lives
per-change in `audit_pii_{name}s.changed_by` (see [PII audit log](#pii-audit-log)).
Dropping the column avoids drift between row-level state and the audit
trail and removes a redundant write on every upsert.

The generated PII and View structs carry the timestamps as `time.Time` /
`gorm.DeletedAt`. `db.Delete(&xPii)` performs soft-delete (sets
`deleted_at = NOW()`); all generated `Fetch` / `FetchBy{X}` / `Exists` /
`ExistsBy{X}` methods append an explicit `WHERE deleted_at IS NULL` filter
so soft-deleted rows stay hidden.

Hard-delete via `db.Unscoped().Delete(&xPii)` bypasses the soft-delete scope
and removes the row; chain history persists either way.

### Actor attribution

Pass the actor identifier on ctx with `sdm.CtxWithActor(ctx, actorID)`
(from `github.com/kapow-tech/sdm/pkg/sdm`) once at a request boundary
(HTTP/gRPC middleware, batch job startup, CLI entrypoint). All downstream
`Create` / `Upsert` / `Update` / `SaveAll` / `Draft*` / `Commit*` calls
inherit it — and crucially, the helper lives in a single shared package
so one context propagates across **every** generated repo, not just the
one whose package emitted it:

```go
import "github.com/kapow-tech/sdm/pkg/sdm"

ctx := sdm.CtxWithActor(ctx, "alice@example.com")
userRepo.Create(ctx, u)        // alice attributed
invoiceRepo.Create(ctx, i)     // alice attributed — same ctx, different repo
// → pii.created_by   = "alice@example.com"   (at INSERT only)
// → chain.created_by = "alice@example.com"   (every appended chain row)
// → audit.changed_by = "alice@example.com"   (every UPDATE / DELETE)
```

The actor lands in three sinks:

| Sink | When written | Notes |
|---|---|---|
| `pii_{name}s.created_by` | INSERT only | Immutable across upserts — first writer wins. |
| `chain_{name}s.created_by` | Every new chain row | Append-only — each version records who appended it. |
| `audit_pii_{name}s.changed_by` | Every UPDATE / DELETE | Written by the AFTER trigger from the `sdm.actor` Postgres session variable. |

Repos that aren't wrapped with `sdm.CtxWithActor` (bare `context.Background()`)
record `""` for all three. Direct GORM calls that bypass the generated
write methods (`db.Exec("UPDATE …")`, `db.Unscoped().Delete(...)`) still
fire the audit trigger but record `""` because they don't set the
session variable.

**How the audit trigger reads the actor.** Inside every generated write
method's transaction, the repo runs `SELECT set_config('sdm.actor', $1,
true)` (the `true` makes it `SET LOCAL` — transaction-scoped). The audit
trigger then reads `current_setting('sdm.actor', true)` and writes that
value to `audit.changed_by`. Because the session var is transaction-scoped,
two concurrent requests with different actors can't cross-contaminate each
other's audit rows.

### Chain versioning

The chain table's `(key, field_name, version)` is a composite primary key.
A `BEFORE INSERT` trigger sets `version = MAX(version) + 1` scoped to
`(key, field_name)`, so each field's history is a per-(record, field)
sequence — globally `1, 2, 3 …` per field, not a single sequence across the
whole table. Chain history is append-only and never rewritten.

**Skip-if-unchanged.** Every chain-writing method (`SaveAll(_, true)` in OFF
mode; `DraftChain` / `Create` / `Upsert` / `Update` in ON mode) first reads
the latest stored value per chain field for the key (one `SELECT DISTINCT
ON (field_name)`), then appends a new version only when the byte-form
differs. A re-save with identical data produces zero new chain rows;
partial changes bump only the affected fields. Chain is a history of
*changes*, not of saves. In chain-drafts mode the baseline is the latest
CREATED row only, so re-drafting a value identical to the last committed
state is a no-op even if intervening drafts were dropped.

Chain row timestamps (`created_at`) are stored as `TIMESTAMP WITH TIME ZONE`
so version history surfaces with the correct offset regardless of host /
server tz drift. Each chain row also carries a `created_by TEXT` column
populated from the same actor that wrote it (see [Actor
attribution](#actor-attribution)).

### Chain drafts (opt-in)

Enabled by setting `chain-drafts: true` in `sdm.cfg.yaml` (or
`--sdm_opt=chain-drafts=true` for direct `protoc-gen-sdm` usage). Stages
chain changes as drafts that callers can later commit or drop, with the
state machine enforced by a Postgres trigger.

**Schema additions** (ON mode):

```sql
-- New column on every chain_<name>s table
status TEXT NOT NULL DEFAULT 'CREATED'
  CHECK (status IN ('DRAFTED', 'CREATED', 'DROPPED'))

-- At-most-one DRAFTED row per (key, field_name) — DB-enforced
CREATE UNIQUE INDEX chain_<name>s_one_draft
  ON chain_<name>s (key, field_name)
  WHERE status = 'DRAFTED';

-- BEFORE UPDATE trigger that allows DRAFTED→CREATED, DRAFTED→DROPPED, or
-- "status unchanged"; everything else raises an exception.
```

**State machine**:

```
                  DraftChain / Create / Upsert / Update
                            │
                            ▼
                       ┌─────────┐
                       │ DRAFTED │ ◄── at-most-one per (key, field_name)
                       └────┬────┘
              CommitChain   │   DropChain
                            │
              ┌─────────────┴─────────────┐
              ▼                           ▼
        ┌─────────┐                 ┌─────────┐
        │ CREATED │  (committed     │ DROPPED │  (discarded
        └─────────┘   history)      └─────────┘   audit trail)
              │                           │
              ▼                           ▼
       visible in committed         visible in NEITHER
       view + overlay view          view (history only)
```

Other transitions raise `illegal chain status transition` (SQLSTATE 23514)
via the trigger.

**Two views** are emitted instead of one:

- `<name>s` — committed view (filters chain JOINs to `status='CREATED'`). What `Fetch(_, _, drafted=false)` reads.
- `<name>s_with_drafts` — overlay view (filters chain JOINs to `status<>'DROPPED'`, so a DRAFTED value supersedes the prior CREATED). What `Fetch(_, _, drafted=true)` reads.

Both views additionally expose `has_pending_drafts bool` — an `EXISTS` subquery against `chain_<name>s` for any DRAFTED row at this key. Surfaced on the View struct as `HasPendingDrafts`, independent of which view you queried. Use it as a signal that "this record has uncommitted changes" without paying a second round-trip.

**Repository surface** changes when ON:

| Replaces | New |
|---|---|
| `SaveAll(ctx, m, true)` | `Upsert(ctx, m)` + `CommitChain(ctx, key, txHash)` |
| `SaveAll(ctx, m, false)` | `Upsert(ctx, m)` (drafts the chain side; commit later or drop) |
| `SaveChain(ctx, m)` | `DraftChain(ctx, m)` + `CommitChain(ctx, key, txHash)` |
| — | `Update(ctx, m)` — strict UPDATE (errors with `gorm.ErrRecordNotFound` if missing) + `DraftChain` |
| — | `DropChain(ctx, key)` — promote DRAFTED → DROPPED for that key |
| `Fetch(ctx, pk)` | `Fetch(ctx, pk, drafted bool)` — `false` reads `<name>s`; `true` reads `<name>s_with_drafts` |

`Create` (PII strict INSERT) is emitted in both modes; in ON mode it also chains into `DraftChain` after the PII INSERT, all in the same transaction. `Exists` / `ExistsBy*` / `ChangeLog` / `AuditLog` are unchanged.

**Workflow**:

```go
ctx := sdm.CtxWithActor(ctx, "alice@example.com")

// 1. Create: PII committed; chain rows staged as DRAFTED.
_ = repo.Create(ctx, &invoice.Invoice{
    InvoiceId: "inv_1", SellerId: "u_1", BuyerId: "u_2",
    Amount: 10000, Tags: []string{"draft"},
})

// 2. Committed view doesn't show the chain values yet…
v, _ := repo.Fetch(ctx, "inv_1", false)
fmt.Println(v.Amount, v.HasPendingDrafts) // 0 true

// 3. …but the overlay does.
v, _ = repo.Fetch(ctx, "inv_1", true)
fmt.Println(v.Amount, v.Tags)             // 10000 [draft]

// 4. Decide: commit (with optional tx_hash) or drop.
_ = repo.CommitChain(ctx, "inv_1", "tx-abc-123")
//   …or:
// _ = repo.DropChain(ctx, "inv_1")

// 5. Committed view now reflects the change; HasPendingDrafts flips false.
v, _ = repo.Fetch(ctx, "inv_1", false)
fmt.Println(v.Amount, v.TxHash, v.HasPendingDrafts) // 10000 tx-abc-123 false
```

**Sentinel error**. `DraftChain` (and by extension `Create` / `Upsert` /
`Update` when chain-drafts is ON) returns `ErrPendingDraftExists` if any
chain field of the record already has a pending DRAFTED row. The caller's
recourse is to commit (`CommitChain`) or drop (`DropChain`) the existing
draft first.

```go
if err := repo.Upsert(ctx, inv); err != nil {
    if errors.Is(err, invoice.ErrPendingDraftExists) {
        // surface to caller — they need to resolve the pending draft
    }
    return err
}
```

**Known caveat — half-state visibility.** Because `Create` / `Upsert` /
`Update` commit the PII row immediately but stage chain rows as DRAFTED,
the committed view will show the PII columns updated and the chain
columns NULL (or stale) until `CommitChain` runs. `HasPendingDrafts`
flags this on every read; pass `drafted=true` to read the overlay. Atomic
"PII + chain commit" is on the roadmap — for now the explicit two-step
flow is the contract.

**Testing pattern**. Because the repo surface differs across modes,
existing demo tests that use `SaveAll` are tagged `//go:build !chaindrafts`
and chain-drafts tests are tagged `//go:build chaindrafts`. Run against an
ON-mode generation with `go test -tags chaindrafts ./integration/...`.

### Change log

The generated `Repo.ChangeLog(ctx, key)` returns the full per-field version
history for one record:

```go
type ChangeLogEntry struct {
    Value     string    // raw chain field_value (TEXT)
    Timestamp time.Time // chain row created_at
}
type ChangeLog map[string]map[int64]ChangeLogEntry // field_name → version → entry
```

Soft-deleted PII rows do **not** mask chain history — chain entries persist
independently. Returns `gorm.ErrRecordNotFound` when the key has no chain rows.

In chain-drafts mode the returned `ChangeLog` includes rows of every status
(DRAFTED / CREATED / DROPPED). Filter on `Value` semantics if you only want
committed history.

### PII audit log

When enabled (default), every PII table gets a sibling `audit_pii_{name}s`
table plus an `AFTER UPDATE OR DELETE` trigger that captures the row as it
existed BEFORE each change. `INSERT` is not audited — the chain table
already records the newly-introduced values.

Schema:

```sql
CREATE TABLE audit_pii_users (
  id BIGSERIAL PRIMARY KEY,
  ref_id TEXT NOT NULL,                          -- PK as text (composite PKs joined with ':')
  last_value JSONB NOT NULL,                     -- row_to_json(OLD)
  change_type TEXT NOT NULL,                     -- 'UPDATE' or 'DELETE' (TG_OP)
  changed_by TEXT NOT NULL DEFAULT '',           -- from session var sdm.actor
  changed_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT CURRENT_TIMESTAMP
);
```

**Attribution** flows through the ctx-based actor described above. The
generated `Save` / `SaveAll` methods run `SELECT set_config('sdm.actor', $1, true)`
inside the same transaction as the PII write; the trigger reads it via
`current_setting('sdm.actor', true)`. Because `SET LOCAL` (via
`set_config(..., true)`) is transaction-scoped, the attribution does not
leak between requests.

**Reading the history** — `repo.AuditLog(ctx, pk)` returns
`[]{Name}PiiAudit` in chronological order:

```go
rows, _ := userRepo.AuditLog(ctx, u.Id)
for _, r := range rows {
    fmt.Printf("%s by %s at %s: %s\n",
        r.ChangeType, r.ChangedBy, r.ChangedAt, string(r.LastValue))
}
```

GORM soft-deletes (`db.Delete(&pii)` when the struct has
`gorm.DeletedAt`) appear as `change_type = 'UPDATE'` because the underlying
SQL is `UPDATE … SET deleted_at = NOW()`. Hard deletes
(`db.Unscoped().Delete(...)`) appear as `'DELETE'`.

**Disabling audit tables** — set `create-audit-tables: false` in
`sdm.cfg.yaml` (or pass `--sdm_opt=create-audit-tables=false` when
invoking `protoc-gen-sdm` directly from buf). When off, the generator
skips:

- the `audit_pii_{name}s` table and its trigger function
- the `{Name}PiiAudit` Go struct
- the `Repo.AuditLog` method
- the `SELECT set_config('sdm.actor', …)` call inside Save/SaveAll (no
  trigger to read it)

The actor still populates `pii.created_by` and `chain.created_by`; only
the per-change history disappears. If your test suite includes audit
assertions, tag them with `//go:build !noaudit` so they're skipped by
`go test -tags noaudit` against an audit-off generation. The demo
integration suite uses this pattern — see
[sdm-example/demo/integration/audit_test.go](https://github.com/jinuthankachan/sdm-examples/blob/main/demo/integration/audit_test.go).

### View → base model

Every `{Name}View` carries an `AsBaseModel()` method that returns a fresh
`*{Name}` proto. Use it when you've fetched the view and want to mutate +
re-save without manually mapping fields. The converter handles:

- scalar fields — direct assignment
- `enum` fields — `string` → typed enum via the proto-generated `{EnumType}_value` map lookup
- `*Message` fields — direct assignment (`serializer:protojson` already decoded on read)
- `google.protobuf.Timestamp` — `time.Time` → `timestamppb.New(...)` (skipped if zero)
- `(sdm.json)=true` strings — `datatypes.JSON` → `string`
- repeated scalar — `pq.StringArray` → `[]string`
- repeated `*Message` — direct assignment (`[]*Message` already decoded by the `protojsonArray` serializer)

Audit columns (`CreatedAt` / `UpdatedAt` / `DeletedAt` / `CreatedBy` / `TxHash`)
and `hashed_*` sidecar columns have no counterpart on the base proto and
are dropped.

## Installation

```bash
go install github.com/kapow-tech/sdm/cmd/sdm@latest
```

Two more steps put the project on a clean footing:

```bash
sdm config   # writes sdm.cfg.yaml in the current directory
sdm setup    # installs protoc-gen-go, buf, protoc-gen-sdm; exports SDM protos
```

For local development against an `sdm` checkout, build directly:

```bash
cd /path/to/sdm
go install ./cmd/sdm ./cmd/protoc-gen-sdm
```

The Makefile target `make build` does the same.

## Configuration (`sdm.cfg.yaml`)

```yaml
# Version of the sdm to use
sdm: "dev"

# Where the SDM annotation protos were exported by `sdm setup` (relative to this file)
sdm-proto: "proto/"

# Protos to compile and generate from (relative to this file)
user-protos:
  - "proto/user/user.proto"
  - "proto/invoice/invoice.proto"

# Where to write generated Go files
output: "models/"

# Where to write generated SQL files (defaults to `output` when omitted)
output-sql: "models/sql/"

# Emit audit_pii_{name}s tables + AFTER UPDATE/DELETE trigger +
# {Name}PiiAudit struct + Repo.AuditLog method. Defaults to true.
# When false, the actor still flows into pii.created_by /
# chain.created_by — those columns are independent.
create-audit-tables: true

# Opt-in chain draft/commit workflow. When true the generator swaps
# SaveAll for Upsert/Update + DraftChain/CommitChain/DropChain, emits
# a status column + partial unique index + state-machine trigger on
# every chain table, emits two views (committed + with-drafts), and
# Fetch / FetchBy* gain a trailing `drafted bool` parameter. Defaults
# to false. See the "Chain drafts (opt-in)" section below.
chain-drafts: false

# Persistence layer to generate for: "gorm" (default) or "sqlc".
# With "sqlc" the generator emits a sqlc-tagged query file next to
# the DDL and a repo built on the bindings sqlc derives from them,
# instead of the GORM model + repo pair. See "Engines" above.
engine: "gorm"

# Table layout for the sqlc engine: "chain" (default) or
# "typed-versioned". "chain" keeps each shared field as a row of
# (key, field_name, field_value, version) and rebuilds the object
# through a view. "typed-versioned" gives every entity two typed tables
# instead — <name>s for the row in effect and <name>s_history for every
# version as a full typed snapshot — and a repo whose writes go through
# ProposeVersion / ApplyStep. Not compatible with chain-drafts. See
# "Storage layouts" above.
storage: "chain"

# Only read when engine is "sqlc".
sqlc:
  # Where sqlc writes its bindings (default: <output>/sdmdb)
  out: "models/sdmdb"
  # Their Go package name (default: the last element of out)
  package: "sdmdb"
  # Their import path. Derived from the nearest enclosing go.mod when
  # omitted, which is right unless the layout is unusual — a nested
  # module, or bindings vendored in from elsewhere.
  # import: "github.com/acme/app/models/sdmdb"
  # sqlc's sql_package. The generated repos are written against
  # pgx/v5 semantics, so changing this stops them compiling.
  # sql-package: "pgx/v5"

# Goose migrations written for the sqlc engine; sqlc.yaml reads them as its
# schema. Only read when engine is "sqlc".
migrations:
  # Where the migration files go (default: <output-sql>/migrations)
  dir: "models/sql/migrations"
  # per-proto (default): one migration per proto file, regenerated every run.
  # declarative: each run diffs against the last generated schema and writes
  # one new migration containing only the changes. The default under
  # storage: typed-versioned, where a field is a column on two tables.
  mode: "per-proto"
```

All paths are resolved relative to the directory containing `sdm.cfg.yaml`.
The knobs are also exposed to direct buf/protoc usage:
`--sdm_opt=create-audit-tables=false`, `--sdm_opt=chain-drafts=true`,
`--sdm_opt=engine=sqlc`, `--sdm_opt=storage=typed-versioned`,
`--sdm_opt=sqlc-import=github.com/acme/app/models/sdmdb`,
`--sdm_opt=migrations-dir=migrations`, `--sdm_opt=migrations-mode=per-proto`.
`migrations-mode=declarative` is rejected by the plugin (it needs prior state
and must not rewrite files protoc owns); use `sdm generate`.

## Usage

A complete runnable example is at
[sdm-example/demo](https://github.com/jinuthankachan/sdm-examples).

### 1. Annotate your `.proto`

```proto
syntax = "proto3";
package invoice;

import "proto/sdmprotos/annotations.proto";

option go_package = "demo/models/invoice";

message Invoice {
  string invoice_id = 1 [(sdm.primary_key) = true, (sdm.chain_identifier_key) = true];
  string seller_gst = 2 [(sdm.pii) = true, (sdm.hashed) = true];
  string buyer_gst  = 3 [(sdm.pii) = true, (sdm.hashed) = true];
  string seller_id  = 4 [(sdm.references) = "User.user_id"];
  string buyer_id   = 5 [(sdm.references) = "User.user_id"];
  int64  amount     = 6;
  string metadata   = 7 [(sdm.json) = true];
  Money  price      = 8 [(sdm.pii) = true];
  repeated string tags  = 9;
  repeated Money  items = 10;
}

message Money {
  int64  value = 1;
  string unit  = 2;
}
```

`User` lives in a sibling `user.proto`:

```proto
message User {
  int64  id      = 1 [(sdm.primary_key) = true, (sdm.auto_increment) = true];
  string user_id = 2 [(sdm.pii) = true, (sdm.chain_identifier_key) = true, (sdm.unique) = true];
  string email   = 3 [(sdm.pii) = true, (sdm.hashed) = true, (sdm.unique) = true];
  string name    = 5 [(sdm.pii) = true];
  string pan     = 6 [(sdm.unique) = true];
  string country = 7;
}
```

### 2. Generate

A minimal `sdm.cfg.yaml` (see [Configuration](#configuration-sdmcfgyaml)
for the full reference, including `create-audit-tables`):

```yaml
sdm: "dev"
sdm-proto: "proto/"
user-protos:
  - "proto/user/user.proto"
  - "proto/invoice/invoice.proto"
output: "models/"
output-sql: "models/sql/"
```

```bash
sdm generate
```

Per proto, four files are emitted:
- `{name}.pb.go` — standard protobuf code
- `{name}_sdm_model.go` — `{Name}Pii`, `{Name}Chain`, `{Name}View` structs (plus `{Name}PiiAudit` when `create-audit-tables: true`)
- `{name}_sdm_schema.sql` — `CREATE TABLE`s, the version trigger, the view (plus the audit table + trigger when enabled)
- `{name}_sdm_repo.go` — GORM repository

A single `sdm_helpers.go` per package holds `pgArrayLiteral` (for repeated
scalar fields), the `ChangeLog` / `ChangeLogEntry` types,
`ErrPendingDraftExists` (when `chain-drafts: true`), and — when nested
messages are present — the `protojson` / `protojsonArray` GORM serializers.

The actor-context helpers (`sdm.CtxWithActor` / `sdm.ActorFromContext`)
live in the shared package `github.com/kapow-tech/sdm/pkg/sdm` so a ctx
created by one helper propagates across every generated repo (not just
the package it was created in).

### 3. Use in Go

The snippet below assumes the OFF-mode API (`chain-drafts: false`, the
default). For the draft/commit workflow, see [Chain drafts](#chain-drafts-opt-in).

```go
import (
    "context"
    "github.com/kapow-tech/sdm/pkg/sdm"
    "gorm.io/driver/postgres"
    "gorm.io/gorm"
    "demo/models/invoice"
    "demo/models/user"
)

db, _ := gorm.Open(postgres.Open(dsn), &gorm.Config{})

// Attribute every downstream write to a single actor. Set once at a
// request / job boundary; all repo calls on this ctx inherit it
// (regardless of which repo's package they belong to).
ctx := sdm.CtxWithActor(context.Background(), "alice@example.com")

userRepo := user.NewUserRepo(db)
// SaveAll(_, true) upserts PII + appends a chain version per changed field.
// pii.created_by + chain.created_by are populated from the ctx actor.
_ = userRepo.SaveAll(ctx, &user.User{
    UserId: "u_001", Email: "alice@example.com", Name: "Alice", Pan: "ABCDE1234F", Country: "IN",
}, true)

repo := invoice.NewInvoiceRepo(db)
inv := &invoice.Invoice{
    InvoiceId: "inv_001",
    SellerGst: "27AAA…", BuyerGst: "29BBB…",
    SellerId:  "u_001", BuyerId: "u_002",
    Amount:    10000,
    Metadata:  `{"source":"api"}`,
    Price:     &invoice.Money{Value: 10000, Unit: "INR"},
    Tags:      []string{"urgent", "paid"},
    Items:     []*invoice.Money{{Value: 9000, Unit: "INR"}, {Value: 1000, Unit: "INR"}},
}
_ = repo.SaveAll(ctx, inv, true)

// Create is a strict INSERT on the PII row — errors on PK / unique conflict.
// Use it when you want the conflict to surface as an error rather than an upsert.
err := repo.Create(ctx, &invoice.Invoice{InvoiceId: "inv_001", /* … */})
// err is a Postgres unique-violation since inv_001 already exists.
_ = err

view, _ := repo.Fetch(ctx, "inv_001")
// view.Price is *Money, view.Items is datatypes.JSON, view.Tags is pq.StringArray.
// view.CreatedAt / view.UpdatedAt / view.DeletedAt / view.CreatedBy are populated automatically.
// (For "who last updated this row", call repo.AuditLog and read the latest row's ChangedBy.)

// AsBaseModel: convert the view back to the base proto for re-saves.
roundTrip := view.AsBaseModel()
roundTrip.Amount = 12000
_ = repo.SaveAll(ctx, roundTrip, true) // chain v2 for amount; other fields unchanged → no-op

// SaveAll(_, false): upsert PII only, leave chain alone.
_ = repo.SaveAll(ctx, roundTrip, false)

// Full per-field version history.
log, _ := repo.ChangeLog(ctx, "inv_001")
// log["amount"][1].Value == "10000"
// log["amount"][2].Value == "12000"
// log["amount"][2].Timestamp is the chain row's timestamptz created_at

// Soft-delete via GORM:
_ = db.Delete(&invoice.InvoicePii{InvoiceId: "inv_001"}).Error
// Subsequent Fetch / Exists return ErrRecordNotFound / false.
// ChangeLog still returns the chain history — soft-delete does not mask it.

// Per-change audit history (audit-on only).
audit, _ := repo.AuditLog(ctx, "inv_001")
for _, r := range audit {
    fmt.Printf("%s by %q at %s\n", r.ChangeType, r.ChangedBy, r.ChangedAt)
}
```

## CLI reference

| Command | Description |
|---|---|
| `sdm setup` | Installs `protoc-gen-go`, `buf`, `protoc-gen-sdm`; exports SDM annotation protos to a local directory. |
| `sdm config` | Writes a default `sdm.cfg.yaml`. |
| `sdm generate` | Compiles user protos and writes the generated files per message; with `engine: sqlc`, also writes the goose migrations (per-proto, or declarative per `migrations.mode`) and `sqlc.yaml`, and runs `sqlc generate`. Never runs the migrations. |
| `sdm --version` / `sdm -v` | Prints the CLI version (built into the binary at install time; `dev` for source builds). |

`sdm generate` flags:

| Flag | Default | Description |
|---|---|---|
| `--cfg` | `sdm.cfg.yaml` | Path to config file (relative paths resolve from the CWD). |
| `--proto` | (config) | Override the input proto path. |
| `--out` | (config) | Override the output directory for Go files. |
| `--engine` | (config, then `gorm`) | Generate for `gorm` or `sqlc`. Overrides the `engine` config key, so a proto set can be generated both ways without editing config. |
| `--storage` | (config, then `chain`) | Table layout for the sqlc engine: `chain` or `typed-versioned`. Overrides the `storage` config key, with the same precedence as `--engine`. |
| `--allow-drop-history` | off | Allow a declarative migration that drops an entity's history table, which switching it to `(sdm.versioned) = false` asks for. Every version of every object in it is lost and nothing recreates it, so without this the run is refused and nothing is written. |

`create-audit-tables` and `chain-drafts` are read from `sdm.cfg.yaml` only —
there is no per-invocation flag for them on the `sdm generate` side, but
`protoc-gen-sdm` accepts all of these via `--sdm_opt=key=value` when invoked
through `buf` / `protoc`.

## Generated artifacts

What follows describes the default `engine: gorm`. With `engine: sqlc` the
schema file is identical, the model and repo files are replaced, and more
artifacts appear (queries, migrations, `sqlc.yaml`, bindings) — see
[Engines](#engines-gorm-or-sqlc) for that layout. With `storage:
typed-versioned` the same four files appear with the same names and hold
something else entirely — two typed tables per entity and a repo whose writes
are propose / step — see
[Storage layouts](#storage-layouts-chain-or-typed-versioned).

Per recorded message (per `.proto` file), four Go/SQL files are emitted:

| File | Purpose |
|---|---|
| `<name>.pb.go` | Standard `protoc-gen-go` output (proto message types). |
| `<name>_sdm_model.go` | `{Name}Pii`, `{Name}Chain`, `{Name}View` GORM structs + `TableName()` overrides; `{Name}PiiAudit` (when audit on); `EnsureUnique` chain probe; `AsBaseModel` view-to-proto converter. |
| `<name>_sdm_schema.sql` | DDL: `pii_<name>s`, `chain_<name>s` (+ chain-drafts status column / partial unique index / state-machine trigger when ON), `audit_pii_<name>s` (+ AFTER trigger when audit ON), version trigger, one or two views. |
| `<name>_sdm_repo.go` | `{Name}Repo` with `NewXxxRepo` constructor + write methods (`Create` / `Upsert` / `Update` / `SaveAll` / `DraftChain` / `CommitChain` / `DropChain`) + read methods (`Fetch` / `FetchBy*` / `Exists` / `ExistsBy*` / `AuditLog` / `ChangeLog`). |

With `engine: sqlc`, these are added:

| File | Purpose |
|---|---|
| `<migrations dir>/NNNNN_<slug>.sql` | Goose migration: `-- +goose Up` creates objects, `-- +goose Down` drops them in reverse order. PL/pgSQL functions are wrapped in `-- +goose StatementBegin` / `StatementEnd`. First line is `-- Code generated by sdm. DO NOT EDIT.` |
| `<migrations dir>/sdm.migrations.state.json` | Declarative mode only: versioned snapshot of the last generated schema and last migration number. Commit it. |

One package-level file is also emitted (once per Go package, not per proto file):

| File | Purpose |
|---|---|
| `sdm_helpers.go` | `pgArrayLiteral`, `ChangeLog` / `ChangeLogEntry` types, `ErrPendingDraftExists` (chain-drafts ON), `protojson` / `protojsonArray` serializers. |

The actor-context helpers (`sdm.CtxWithActor` / `sdm.ActorFromContext`) are
**not** emitted per package — they live in the shared runtime package
`github.com/kapow-tech/sdm/pkg/sdm` so a ctx works across every generated
repo, regardless of which package the repo was generated into. That package has
no driver dependency, so it is shared by both engines.

With `engine: sqlc`, `<name>_sdm_model.go` is not emitted (sqlc derives the row
structs from the DDL) and these take its place:

| File | Purpose |
|---|---|
| `<name>_sdm_queries.sql` | One `-- name: <Func> :<kind>` block per operation: the PII insert / upsert / update / soft-delete, the view reads, the existence probes, the chain append and baseline reads, the change log, and the audit read. |
| `sdm_shared_queries.sql` | The queries that are per-sqlc-package rather than per-message — today just `SetSdmActor`. Emitted once per run, because sqlc compiles every query file into one `Queries` type. |
| `sqlc.yaml` | Written next to `sdm.cfg.yaml` and rewritten on every run, so its paths stay in step with the config. |

`<name>_sdm_repo.go` keeps the same method surface but is built on the sqlc
bindings, and `sdm_helpers.go` carries `SdmDB`, the transaction helper and the
`pgtype` codecs instead of the GORM serializers.

**Generated schema layout** (one-line reference):

- **`pii_{name}s`** — primary key, PII / query-index / FK columns, plus the
  three timestamp audit columns (`created_at`, `updated_at`, `deleted_at`,
  all `TIMESTAMP WITH TIME ZONE`) and `created_by TEXT`. Soft-deleted rows
  have non-NULL `deleted_at`. `created_by` is set at INSERT from the ctx
  actor and preserved across upserts.
- **`audit_pii_{name}s`** *(emitted when `create-audit-tables: true`)* —
  `(id, ref_id, last_value, change_type, changed_by, changed_at)`.
  Populated by the `audit_pii_{name}s_log_trigger` `AFTER UPDATE OR DELETE`
  trigger on `pii_{name}s`. `last_value` is `row_to_json(OLD)::jsonb`;
  `change_type` is the trigger's `TG_OP`; `changed_by` reads from the
  `sdm.actor` Postgres session variable (transaction-scoped via `SET LOCAL`).
- **`chain_{name}s`** — `(key, field_name, version, tx_hash, field_value, created_at, created_by)`.
  `created_at` is `TIMESTAMP WITH TIME ZONE`; `created_by TEXT` records the
  actor that appended the row. The `version` is auto-assigned per
  `(key, field_name)` by the `chain_{name}s_set_version_trigger`
  `BEFORE INSERT` trigger; field values are TEXT, with the view casting back
  to `::jsonb`, `::timestamptz`, or `text[]` where appropriate.
  *When chain-drafts is enabled*: an additional `status TEXT NOT NULL
  DEFAULT 'CREATED' CHECK (status IN ('DRAFTED', 'CREATED', 'DROPPED'))`
  column, a partial unique index `chain_{name}s_one_draft (key, field_name)
  WHERE status='DRAFTED'`, and a `BEFORE UPDATE` trigger
  `chain_{name}s_status_guard_trigger` enforcing legal transitions
  (DRAFTED → CREATED, DRAFTED → DROPPED, status unchanged).
- **`{name}s` (view)** — joins `pii_{name}s p` with one `LEFT JOIN`
  per chain-stored field (`DISTINCT ON (key, field_name) … ORDER BY
  version DESC` to pick the latest version). PII audit columns including
  `created_by` are surfaced; per-update history lives in
  `audit_pii_{name}s` (when enabled) rather than on the row.
  *When chain-drafts is enabled*: each chain-side JOIN subquery filters
  to `status='CREATED'` (committed only); a sibling view `{name}s_with_drafts`
  filters to `status<>'DROPPED'` instead (overlay). Both views expose
  `has_pending_drafts bool` via an `EXISTS` subquery, surfaced on the
  View struct as `HasPendingDrafts`.

## Repository surface (per message)

This section describes `storage: chain`, the default. The typed layout has a
different surface — `ProposeVersion` / `ApplyStep` rather than `Save`, and
`Get` / `List` rather than `Fetch` — which
[Storage layouts](#storage-layouts-chain-or-typed-versioned) sets out.

The exact method set depends on the `chain-drafts` knob — OFF mode emits
the familiar `Save` / `SaveAll` pair; ON mode emits the draft-workflow
trio (`Upsert` / `Update` / `DraftChain` / `CommitChain` / `DropChain`)
instead. Read-side methods (`Fetch`, `Exists`, `ChangeLog`, `AuditLog`)
exist in both modes; `Fetch` gains a trailing `drafted bool` parameter in
ON mode.

### Common to both modes

| Method | Notes |
|---|---|
| `Create(ctx, *T)` | **Strict INSERT** of the PII row. Returns the driver-native error on PK / unique conflict. In OFF mode does not touch the chain table; in ON mode also calls `DraftChain` in the same transaction (chain rows staged as DRAFTED). Honors `sdm.CtxWithActor` (writes `pii.created_by`). |
| `Exists(ctx, pk)` / `ExistsBy{Unique}` | Counts on the PII table with the `deleted_at IS NULL` filter. Not draft-aware — existence is answered by committed state. |
| `ChangeLog(ctx, key)` | Returns the full per-field version history as `map[field_name]map[version]{Value, Timestamp}`. Returns `gorm.ErrRecordNotFound` if no chain rows exist. |
| `AuditLog(ctx, pk)` *(audit-on only)* | Returns `[]{Name}PiiAudit` rows for one PII record, oldest first. Each row carries `LastValue` (OLD as JSONB), `ChangeType` (`'UPDATE'`/`'DELETE'`), `ChangedBy` (from the `sdm.CtxWithActor` ctx), and `ChangedAt`. Not emitted when `create-audit-tables: false`. |

### OFF mode (`chain-drafts: false`, default)

| Method | Notes |
|---|---|
| `SaveAll(ctx, *T, withChain bool)` | Upserts the PII row (`ON CONFLICT … DO UPDATE` on the chain identifier key); when `withChain=true`, also appends new chain versions for every field whose value changed (skip-if-unchanged). Honors `sdm.CtxWithActor`. |
| `Fetch(ctx, pk)` | Reads `*TView` from the view, filtered by `deleted_at IS NULL`. |
| `FetchBy{Unique}(ctx, val)` | Generated for every `(sdm.unique)` field. |

### ON mode (`chain-drafts: true`)

| Method | Notes |
|---|---|
| `Upsert(ctx, *T)` | PII upsert + `DraftChain` (chain rows staged as DRAFTED). Honors `sdm.CtxWithActor`. |
| `Update(ctx, *T)` | Strict PII UPDATE — returns `gorm.ErrRecordNotFound` when the row doesn't exist (no insert). Followed by `DraftChain`. Honors `sdm.CtxWithActor`. |
| `DraftChain(ctx, *T)` | Standalone draft entry — appends DRAFTED chain rows for fields differing from the latest CREATED. Returns `ErrPendingDraftExists` if a draft is already pending for any field of this record (resolve via `CommitChain` or `DropChain` first). Honors `sdm.CtxWithActor` (writes `chain.created_by`). |
| `CommitChain(ctx, key…, txHash string)` | Promotes every DRAFTED row for this key to CREATED in a single UPDATE, stamping `txHash` on the promoted rows (pass `""` if not applicable). Idempotent — no-op when no drafts exist. Trigger-enforced transition. |
| `DropChain(ctx, key…)` | Promotes every DRAFTED row for this key to DROPPED in a single UPDATE. Idempotent. |
| `Fetch(ctx, pk, drafted bool)` | `drafted=false` reads the committed view `<name>s`; `drafted=true` reads the overlay view `<name>s_with_drafts`. Both filtered by `deleted_at IS NULL`. View struct's `HasPendingDrafts` is populated regardless of which is queried. |
| `FetchBy{Unique}(ctx, val, drafted bool)` | Same `drafted` semantics. |

`SaveAll` and `SaveChain` are **not emitted** in ON mode — their atomic
"PII + chain commit" semantics live in `Upsert` followed by an explicit
`CommitChain`.

### View methods

| Method | Notes |
|---|---|
| `View.AsBaseModel() *T` | Converts the view row back to the base proto model (Timestamp → `timestamppb`, repeated message JSON → `[]*Message`, datatypes.JSON → string, pq.StringArray → []string). Audit columns and hashed sidecars are dropped. |
| `Chain.EnsureUnique(tx) bool` | Probe used by callers that want to enforce global uniqueness of a chain value before staging or committing it. Returns false if the query errors. |

## Migration guide

The two config knobs can be flipped at any time; the generated code is
self-contained, but **DB schema changes are not auto-migrated** — you need
to apply the diff against `<name>_sdm_schema.sql` against your live database
yourself.

### Flipping `create-audit-tables: false → true`

- New artifacts: `audit_pii_<name>s` table + `audit_pii_<name>s_log_trigger`
  + `{Name}PiiAudit` struct + `Repo.AuditLog`.
- Existing PII rows are unaffected. The trigger only fires from this point
  forward; historical mutations are not back-filled.
- Application code needs no change — `sdm.CtxWithActor(ctx, …)` was already
  populating `pii.created_by` / `chain.created_by`; turning on audit just
  adds `audit.changed_by` to the mix.

### Flipping `create-audit-tables: true → false`

- The generator stops emitting the audit table, trigger, struct, and
  `AuditLog` method.
- The existing `audit_pii_<name>s` rows stay in the DB until you drop them
  manually; the trigger function definition remains too (drop with
  `DROP FUNCTION IF EXISTS audit_pii_<name>s_log();`). The repo simply
  stops writing to / reading from it.
- Application code that calls `repo.AuditLog(...)` will fail to compile.
  Replace with calls to `repo.ChangeLog(...)` for per-field history (no
  attribution column though) or migrate to a different sink.

### Flipping `chain-drafts: false → true`

This is the bigger jump: the repo surface changes (`SaveAll` /
`SaveChain` are no longer emitted; `Upsert` / `Update` / `DraftChain` /
`CommitChain` / `DropChain` appear instead) and the view signatures gain
a `drafted bool` parameter.

DDL diff:
- Adds `status TEXT NOT NULL DEFAULT 'CREATED' CHECK …` column on each
  `chain_<name>s` table.
- Adds partial unique index `chain_<name>s_one_draft`.
- Adds state-machine trigger `chain_<name>s_status_guard`.
- Replaces single view `<name>s` with two views (`<name>s` + `<name>s_with_drafts`).

To migrate live data:
```sql
ALTER TABLE chain_<name>s
  ADD COLUMN status TEXT NOT NULL DEFAULT 'CREATED'
    CHECK (status IN ('DRAFTED', 'CREATED', 'DROPPED'));
-- index + trigger DDL: copy from the regenerated <name>_sdm_schema.sql
-- views: DROP VIEW <name>s; then run the new CREATE VIEW statements
```

Application code changes:
- `repo.SaveAll(ctx, m, true)` → `repo.Upsert(ctx, m); repo.CommitChain(ctx, key, txHash)`
- `repo.SaveAll(ctx, m, false)` → `repo.Upsert(ctx, m)` (chain stays in DRAFTED until you commit or drop)
- `repo.SaveChain(ctx, m)` → `repo.DraftChain(ctx, m); repo.CommitChain(ctx, key, txHash)`
- `repo.Fetch(ctx, pk)` → `repo.Fetch(ctx, pk, false)` (or `true` for overlay)

### Flipping `chain-drafts: true → false`

- DDL: drop the `status` column, the partial unique index, the state-machine
  trigger, and the `<name>s_with_drafts` view. Re-create `<name>s` from the
  regenerated DDL (the join semantics change — it drops the `status='CREATED'`
  filter from each chain-side JOIN).
- All in-flight DRAFTED rows will be silently promoted to CREATED when the
  column is dropped — back up the table before migrating if those rows
  represent uncommitted intent.
- Application code: revert `Upsert`/`CommitChain` calls to `SaveAll(_, true)`;
  drop `drafted` parameters from `Fetch`/`FetchBy*` calls.

### Goose migrations (sqlc engine)

With `engine: sqlc`, `sdm generate` writes the schema as
[goose](https://github.com/pressly/goose) migrations so you do not have to
hand-diff `<name>_sdm_schema.sql`. Each file has a `-- +goose Up` section and a
matching `-- +goose Down` section that drops the objects in reverse order
(views, then triggers/functions, then indexes, then the audit/chain/PII tables).
Names are goose sequential style: a 5-digit zero-padded number and a slug, e.g.
`00001_user.sql`, `00003_invoice_add_note.sql`. There are no timestamps, so
output is deterministic.

**sdm never runs migrations or connects to a database**, and goose is not a
dependency of sdm. Apply them yourself:

```bash
goose -dir gen/sql/migrations postgres "$DATABASE_URL" up
```

Choose a mode with `migrations.mode`:

- **`per-proto`** (default). One migration per proto file, regenerated as a full
  snapshot on every run. Numbers follow a topological order over
  `sdm.references` (referenced protos first), ties broken by `user-protos`
  order. Files sdm wrote earlier that are no longer in the set are removed
  ("stale cleanup"); only files matching sdm's naming pattern *and* carrying the
  sdm header line are ever deleted. Use this for fresh databases and while the
  schema is still moving.
- **`declarative`**. Terraform-style. The first run writes a baseline (one file
  per proto, same order as per-proto) and records `sdm.migrations.state.json`.
  Later runs diff the current protos and config against that state: no change
  means no file ("No schema changes; no migration written."), otherwise exactly
  one new numbered migration holds the Up and matching Down for all changes.
  Existing migration files are never rewritten or deleted. sdm refuses to run
  if a planned file already exists, or if the
  state's last number is lower than a migration already on disk (the state file
  looks out of date). Columns are changed with
  `ALTER TABLE ADD/DROP/ALTER COLUMN`; a renamed field is a drop plus an add;
  views and trigger functions that depend on changed tables are dropped and
  recreated. **Commit `sdm.migrations.state.json`** with the
  migrations: it is what the next run diffs against.

  Toggling `create-audit-tables` or `chain-drafts` is a schema change like any
  other, so in declarative mode the DDL described in the flips above is emitted
  as a new migration automatically.

Because sdm only writes SQL, destructive changes (dropping a column or table,
changing a column type or primary key, turning chain-drafts off) are still
emitted. Each carries a `WARNING:` comment in the migration and a
`warning: ...` line on the CLI. Down
restores the schema only, not data removed by Up — review the file before you
apply it.

`schema/<name>_sdm_schema.sql` is still written in both modes as a readable
current-state reference; sqlc does not read it.

## Recipes

### Idempotent saves

`SaveAll(_, true)` is already idempotent: the PII upsert is a no-op (or just
bumps `updated_at`) when nothing changed, and the chain skip-if-unchanged
guard prevents new chain versions when every field value matches the latest
stored one. Re-running an import job is safe.

### "Who last updated this row?"

Query `AuditLog` and take the latest row:

```go
rows, _ := repo.AuditLog(ctx, pk)
if len(rows) > 0 {
    last := rows[len(rows)-1]
    fmt.Printf("last updated by %s at %s (%s)\n",
        last.ChangedBy, last.ChangedAt, last.ChangeType)
}
```

There is intentionally no `pii.updated_by` column — keeping the answer in
the audit table prevents drift between row state and the trail.

### Showing pending edits in the UI

In chain-drafts mode, `View.HasPendingDrafts` is populated regardless of
which view you query, so a single committed-view read can drive both the
"current values" display and a "you have pending changes" badge:

```go
v, _ := repo.Fetch(ctx, pk, false)
if v.HasPendingDrafts {
    overlay, _ := repo.Fetch(ctx, pk, true)
    // Render v.* as the committed values + overlay.* as the pending preview.
}
```

### Per-field version diff

`ChangeLog` returns the full history. To compute a diff between two
versions of a field:

```go
log, _ := repo.ChangeLog(ctx, key)
amount := log["amount"]
prev := amount[2].Value
curr := amount[3].Value
fmt.Printf("amount: %s → %s\n", prev, curr)
```

### Round-trip mutate

```go
view, _ := repo.Fetch(ctx, pk)         // OFF mode
base := view.AsBaseModel()             // *T proto, ready to mutate
base.Country = "DE"
_ = repo.SaveAll(ctx, base, true)      // skip-if-unchanged for everything else
```

In ON mode the equivalent is `view.AsBaseModel()` → mutate → `repo.Upsert(ctx, base)`
→ `repo.CommitChain(ctx, pk, txHash)`.

### Erasing a user's PII (right-to-forget)

```go
_ = db.Unscoped().Delete(&user.UserPii{Id: u.Id}).Error
```

Hard-delete drops the PII row entirely; chain history persists (it never
held the PII, only chain-stored fields). `AuditLog` captures a
`change_type='DELETE'` row with `last_value = row_to_json(OLD)::jsonb` —
that includes the deleted PII columns. To erase the audit trail too:

```sql
DELETE FROM audit_pii_users WHERE ref_id = $1;
```

(Chain rows for that key contain no PII — `(sdm.pii)` fields are routed to
PII, not chain — so they're safe to retain.)

### Bulk import from a non-Go pipeline

Insert chain rows directly via SQL. The trigger fills in `version` and the
view picks the latest:

```sql
INSERT INTO chain_users (key, field_name, field_value, created_by)
VALUES ('u_001', 'country', 'IN', 'importer-svc');
-- version is set by chain_users_set_version_trigger
```

For chain-drafts ON the row will default to `status='CREATED'` (the column
default), so external loaders that don't know about the draft workflow
will write directly committed rows — the safer fallback.

## Testing patterns

The generated repo + GORM combo tests cleanly against a real Postgres via
[testcontainers-go](https://golang.testcontainers.org/). The demo at
[sdm-example/demo/integration](https://github.com/jinuthankachan/sdm-examples/tree/main/demo/integration)
is the canonical reference; the patterns below summarize how it's organized.

### Build tags per mode

Because the repo surface differs across config combinations, tests are
split across files using Go build tags so that one source tree can verify
all generations:

| Tag combo | Run when |
|---|---|
| (no tags) | `chain-drafts: false` + `create-audit-tables: true` (default) |
| `noaudit` | `create-audit-tables: false` (any chain-drafts) |
| `chaindrafts` | `chain-drafts: true` + `create-audit-tables: true` |
| `chaindrafts noaudit` | both off |

Tests using `SaveAll` are tagged `//go:build !chaindrafts`; tests using
`Upsert` / `CommitChain` are tagged `//go:build chaindrafts`. Audit tests
add `&& !noaudit`. Mode-agnostic helpers (TestMain, schema loading) live
in untagged setup files.

### TestMain that spins a container per package

```go
func TestMain(m *testing.M) {
    ctx := context.Background()
    container, _ := tcpostgres.Run(ctx,
        "postgres:16-alpine",
        tcpostgres.WithDatabase("test"),
        tcpostgres.WithUsername("u"),
        tcpostgres.WithPassword("p"),
        testcontainers.WithWaitStrategy(
            wait.ForLog("database system is ready").WithOccurrence(2),
        ),
    )
    defer container.Terminate(ctx)

    dsn, _ := container.ConnectionString(ctx, "sslmode=disable")
    db, _ := gorm.Open(gormpg.Open(dsn), &gorm.Config{})
    testDB = db
    applySchemaFile(db, "../models/sql/user_sdm_schema.sql")
    applySchemaFile(db, "../models/sql/invoice_sdm_schema.sql")
    os.Exit(m.Run())
}
```

### Reset between tests

A `resetTables(t)` helper truncates everything and resets BIGSERIAL
counters; call it at the top of each test. Two variants — one that also
truncates `audit_pii_*` (tagged `!noaudit`), one that doesn't.

### Audit assertions

Decode `LastValue` and assert on it:

```go
rows, _ := repo.AuditLog(ctx, u.Id)
var snap map[string]any
json.Unmarshal(rows[0].LastValue, &snap)
require.Equal(t, "alice@example.com", snap["email"])  // OLD row's value
require.Equal(t, "UPDATE", rows[0].ChangeType)
require.Equal(t, "bob", rows[0].ChangedBy)            // from sdm.CtxWithActor in the second SaveAll
```

## Operational notes

### Chain table growth

Chain is append-only. Every field change adds a row. Skip-if-unchanged
prevents no-op writes, but rows for the same `(key, field_name)` accumulate
in proportion to how often that field changes. For high-cardinality fields
(e.g., a `last_seen_at` updated per request), prefer storing on the PII
table (via `(sdm.query_index)=true`) so it lives as a normal column rather
than as a versioned chain field.

A `(key, field_name)` partial index makes "latest version" lookups fast,
but full chain scans (e.g., `ChangeLog`) scale with row count. If you
need to retain history for years, consider periodic archival to a
partitioned shadow table outside the live `chain_<name>s`.

### Transaction semantics

Every generated write method opens a single `db.Transaction(func(tx)
...)`. PII write + chain inserts + (when applicable) the `sdm.actor`
session-var install run in one transaction. The audit trigger fires from
the same transaction, so audit attribution is consistent with the
mutating write — there's no window in which `pii.updated_at` advances but
the audit row is missing.

In chain-drafts mode, `Create`/`Upsert`/`Update` commit the PII row and
stage chain rows as DRAFTED in **one** transaction; `CommitChain` is a
**second** transaction (PII is already committed at this point). If
atomicity across the PII+chain boundary matters, hold both writes inside
your own outer transaction:

```go
err := db.Transaction(func(tx *gorm.DB) error {
    r := invoice.NewInvoiceRepo(tx)            // re-wrap for the outer tx
    if err := r.Upsert(ctx, inv); err != nil { return err }
    return r.CommitChain(ctx, inv.InvoiceId, txHash)
})
```

### Read-after-write through the view

The view joins `pii_<name>s p` with subqueries against `chain_<name>s`.
Within the same transaction as a write, the view sees the new rows
immediately (Postgres MVCC). Across transactions, standard read-committed
semantics apply.

### Concurrency

The `chain_<name>s_set_version_trigger` reads `MAX(version)` under each
`INSERT` — two concurrent inserts for the same `(key, field_name)` will
race the read and one will violate the composite PK. Wrap your write
methods in a retry loop if you expect concurrent drafts for the same
field; the retry can simply re-run the same write (skip-if-unchanged
makes it idempotent).

The partial unique index on `(key, field_name) WHERE status='DRAFTED'`
prevents two concurrent `DraftChain` calls for the same field — one wins,
the other gets `ErrPendingDraftExists`.

### Postgres version

DDL relies on `CREATE OR REPLACE TRIGGER`, partial unique indexes, `JSONB`,
`row_to_json(OLD)::jsonb`, and `current_setting(name, true)`. All of
these are stable in Postgres ≥ 12. The CI demo runs against
`postgres:16-alpine`.

## Limitations and roadmap

- **Atomic PII + chain commit in chain-drafts mode**. Today
  `Create`/`Upsert`/`Update` commit the PII row and stage chain rows as
  DRAFTED in one transaction; `CommitChain` is a second transaction. The
  contract is "PII reflects immediately; chain values lag until you commit
  or drop". Wrap both calls in your own outer transaction (above) when you
  need true atomicity. Generator-side support for one-step commit is on the
  roadmap.
- **Composite primary keys** are supported, but the chain key is composed
  with `':'` as the separator (`OLD.a::text || ':' || OLD.b::text`). Don't
  use `':'` in PK values without escaping.
- **Repeated message in chain history**. Chain stores `repeated MessageType`
  as a single JSON array column; per-element diffs aren't surfaced. If you
  need element-level history, model each element as its own message.
- **`(sdm.json)=true` strings** are stored verbatim and JSON-validated by
  Postgres on cast. Malformed JSON surfaces as a Postgres error on
  `Fetch` (the view casts `field_value::jsonb`).
- **No PII-side history versioning**. PII is a single-row snapshot;
  per-change history lives in `audit_pii_*` (when enabled). There is no
  per-field version log for PII fields the way there is for chain fields.
- **`ExistsBy<X>` on chain-only fields fails**. The method probes the PII
  table, but a chain-only field (e.g., `pan` in the demo) has no PII
  column — the SQL errors. Documented in the demo as a "known SDM quirk";
  a future generator pass should route the probe to the view instead.
- **No native enum mapping in DDL**. Enum fields are stored as TEXT in PII
  / chain. `AsBaseModel` recovers the typed enum via the proto-generated
  `<EnumType>_value` map.

Under `storage: typed-versioned` the list above mostly does not apply — there
is no chain table, no view and no `audit_pii_*` — and these take its place:

- **One single-column primary key per entity**. The history table is keyed by
  `(that column, version)`, and a composite identity has nowhere to go in it.
  A composite key is reported against the proto, not generated badly.
- **`(sdm.json)` and `JSONB` do not round-trip byte for byte**. Postgres
  reparses the document and renders it in its own form. The document survives;
  the exact bytes do not. A caller that diffs those fields itself should
  compare them as JSON.
- **No per-field history**. A version is a snapshot of the whole object, so
  "when did this one field last change" is a question about consecutive
  snapshots rather than a row to look up. `(sdm.field_group)` is the first
  step towards per-group drafts; per-field history is not planned.
- **The effective time is not scheduled**. A future instant — the proposal's
  `effective_from` or the applier's `sdm.WithEffectiveDate` — is recorded and
  read by `AsOf`, but the version becomes `EFFECTIVE` when the finishing step
  arrives, not when that instant does. Nothing in sdm wakes up, and until then
  `Get` reports a version `AsOf` says is not in effect yet.
- **Nothing checks that a period runs forwards**. An event carrying an instant
  earlier than the version it supersedes took effect leaves that version with
  `effective_to` before its `effective_from`, and `AsOf` then answers for
  neither across the gap. Applying events out of order is what produces it,
  and sdm does not refuse it: there is no `CHECK`, on the grounds that a
  backdated correction is a real thing and the database cannot tell it from a
  mistake.
- **`UNIQUE` and foreign keys are checked by the finishing step, not by
  `ProposeVersion`**. They live on the current table only — the history table
  holds many versions of one object, so it cannot carry them — which means a
  clash surfaces after whatever had to agree to the version has. An advisory
  check in `ProposeVersion` (query the current table, report a typed error)
  would catch the common case, and it cannot be made authoritative: the value
  can be taken between the check and the step, by another object's draft that
  finishes first or by a plain write, so the check would be a hint and the step
  would still be the decision. Not built; the trade-off is a friendlier error
  most of the time against a guarantee that reads like one and is not.
- **An unversioned entity has no history at all**. `(sdm.versioned) = false`
  means `Delete` is a delete and `Update` overwrites: there is nothing to read
  back and no trail of who changed what. It is for the tables where that is
  the point — a cache, a device registry, a lookup list — and switching back
  does not recover what was overwritten while it was off.
- **The workflow is the application's**. sdm keeps `version_status` closed and
  its transitions enforced, freezes the data of a version that has left
  `DRAFT`, keeps both trails append-only, and allows one open draft per object.
  Which of the application's own statuses may follow which, who may set them and
  how many approvals a change needs are not sdm's to know — it reads the two
  markers and nothing else.
- **sdm does not know whether a transaction is in flight**. That is the
  outbox's, and there is no column for it here. An operator looking at a draft
  cannot tell from sdm alone whether it has been sent, so a dashboard that
  wants to show "sent, awaiting confirmation" has to join the application's own
  outbox to it.
- **Private values lost with a database do not come back from the chain**. The
  events carry the shared tier, so an organisation that replays them records
  its own old versions with `NULL` pii. Restoring them from a backup afterwards
  means writing the current row, and the current-row check refuses a row that
  does not hold the values of the version it names — so a restore of the
  private tier alone is not a supported operation under this layout. The route
  is to restore the database, not to patch a column.
- **A version's private values live wherever they were proposed**. The history
  table of an organisation that did not propose a version holds `NULL` in its
  pii columns, and nothing reconstructs them later: there is no back-fill, and
  `History` on that organisation answers with the shared half of the old
  versions. Carry-forward only reaches the versions recorded *after* this
  organisation's own current row exists.
- **`ApplyStep` trusts the event about the version number**. It writes a
  version it has not seen under the number the event gives it, and checks only
  that a draft about to take effect is still a change to the version in effect
  (`sdm.ErrStale`). It cannot tell a gap in the stream from a version it was
  never told about, so an applier that has skipped events will write them under
  the numbers it is given and the divergence shows up later as a stale draft
  rather than at the point it happened.
- **`ListWithOpen` pages by OFFSET**. Deep pages pay for the rows they skip,
  and a page boundary can shift under a concurrent write. Keyset paging is not
  built.

## Using with buf directly

```bash
go install github.com/kapow-tech/sdm/cmd/protoc-gen-sdm@latest
```

```yaml
# buf.gen.yaml
version: v1
plugins:
  - plugin: go
    out: .
    opt: paths=source_relative
  - plugin: sdm
    out: .
    opt:
      - paths=source_relative
      - create-audit-tables=true   # default; omit or set false
      - chain-drafts=false         # default; omit or set true
      - engine=gorm                # default; or sqlc
```

```bash
buf generate
```

`protoc-gen-sdm` reads its options from `--sdm_opt=key=value` (one per
line in `buf.gen.yaml` as shown above, or comma-separated when invoked
through `protoc`).

For `engine=sqlc`, add `sqlc-import` — protoc hands the plugin no project root,
so unlike `sdm generate` it cannot find your `go.mod` to derive the path:

```yaml
  - plugin: sdm
    out: .
    opt:
      - paths=source_relative
      - engine=sqlc
      - sqlc-import=github.com/acme/app/models/sdmdb
      - migrations-dir=migrations      # relative to the output root; default "migrations"
      - migrations-mode=per-proto      # default; declarative needs `sdm generate`
```

The plugin writes the per-proto goose migrations too, but it can only add files:
stale migrations are not removed. Then run `sqlc generate` yourself. The
plugin cannot run sqlc for you: protoc owns the output, so nothing has reached
disk by the time the plugin returns. `sdm generate` does not have that
constraint and runs sqlc for you.

## Project layout

```
sdm/
├── cmd/
│   ├── sdm/                 # CLI (config / setup / generate)
│   └── protoc-gen-sdm/      # protoc plugin entry point
├── pkg/
│   ├── config/              # sdm.cfg.yaml load / write
│   ├── sdm/                 # shared runtime — CtxWithActor / ActorFromContext
│   │                        #   (imported by every generated repo)
│   └── generator/           # code generator (split by artifact)
│       ├── generator.go     # entry points + Options + engine switch
│       ├── helpers.go       # sdm_helpers.go emission (GORM)
│       ├── models.go        # <name>_sdm_model.go emission (GORM)
│       ├── sql.go           # <name>_sdm_schema.sql emission (both engines)
│       ├── repo.go          # <name>_sdm_repo.go emission (GORM)
│       ├── fields.go        # per-field / per-message introspection
│       ├── sqlc_names.go    # table / view / query identifiers, shared by the halves
│       ├── sqlc_fields.go   # field partitions the queries and repo must agree on
│       ├── sqlc_types.go    # column type mapping and value conversions
│       ├── sqlc_queries.go  # <name>_sdm_queries.sql emission
│       ├── sqlc_repo.go     # <name>_sdm_repo.go emission (sqlc)
│       ├── sqlc_helpers.go  # sdm_helpers.go emission (sqlc)
│       ├── sqlc_config.go   # sqlc.yaml emission + import path derivation
│       ├── schema_model.go  # structured per-proto schema model behind sql.go
│       ├── migrations.go    # goose migration rendering, file naming, per-proto ordering
│       ├── migrations_write.go  # writers: per-proto (stale cleanup) and declarative
│       ├── migrations_state.go  # sdm.migrations.state.json load / marshal
│       └── migrations_diff.go   # declarative diff: Up/Down plan + destructive warnings
├── sdmprotos/
│   └── annotations.proto    # field option extensions
├── exp/                     # runnable sqlc pipeline experiment (own Go module)
├── buf.yaml / buf.gen.yaml  # for regenerating annotations.pb.go
├── Makefile                 # proto-gen, build
└── README.md                # this file
```

`sdm-example/demo` (a separate repository checkout) holds the end-to-end
proto + generated + tested example.

## Contributing

Local development loop:

```bash
# Rebuild the CLI + plugin
go install ./cmd/sdm ./cmd/protoc-gen-sdm

# Regenerate the SDM annotation proto (only when sdmprotos/annotations.proto changes)
make proto-gen

# Exercise the demo against the in-progress generator
cd ../sdm-example/demo
sdm generate
go test ./integration/...           # OFF + audit
go test -tags chaindrafts ./integration/...   # ON + audit
go test -tags 'chaindrafts noaudit' ./integration/...
go test -tags noaudit ./integration/...
```

The demo's integration tests are the contract for generator behavior —
adding a feature means adding tests there first, then making the
generator emit code that passes them. When changing generated code,
spot-check the demo's `models/` tree (`git diff models/`) so unintended
emission changes are visible.

## License

Apache 2.0. See [LICENSE](LICENSE) in the repository root.
