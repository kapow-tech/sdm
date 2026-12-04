package generator

import (
	"fmt"
	"strings"

	"google.golang.org/protobuf/compiler/protogen"
)

// The statement set of the typed-versioned storage mode, and the
// <prefix>_sdm_queries.sql file rendered from it.
//
// Unlike the chain layout, the repo here executes these statements itself
// rather than calling methods sqlc derived from them: List takes a filter, an
// order and a page, and expressing that as static SQL would mean a query per
// combination of column and direction. The query file is emitted all the same,
// from the very same strings, because `sqlc generate` reads it and type-checks
// every statement against the schema — a column that does not exist, or a
// parameter bound to the wrong type, fails generation instead of the first
// request. The bindings it produces stay reachable through Repo.Queries().

// typedQuery is one statement: the sqlc tag it is written under, the SQL, and
// the doc comment that goes with it in both outputs.
type typedQuery struct {
	// Name is the sqlc `-- name:` tag, e.g. GetInvoice.
	Name string
	// Kind is the sqlc result kind: one, many, exec or execrows.
	Kind string
	// Doc explains the statement. Rendered as SQL comments in the query file
	// and as the Go doc of the constant holding it.
	Doc []string
	// SQL is the statement, ending in a semicolon.
	SQL string
}

// GoConst is the name of the Go constant the repo holds this statement in.
func (q typedQuery) GoConst() string { return lowerFirst(q.Name) + "SQL" }

// typedQueries is one entity's statement set, in a fixed order so the query
// file and the repo agree.
type typedQueries struct {
	// Versioned mirrors typedNames.Versioned: it says which half of this
	// struct is populated, because an unversioned entity has no lifecycle
	// statements and a versioned one is never written directly.
	Versioned   bool
	Get         typedQuery
	GetRejected typedQuery
	List        typedQuery
	Count       typedQuery
	ListAll     typedQuery
	CountAll    typedQuery
	WithOpen    typedQuery

	// The lifecycle. A version is proposed as a draft, steps are recorded
	// against it as its workflow runs, and the step that ends the workflow
	// either puts it into effect or rejects it.
	GetVersion     typedQuery
	CurrentVersion typedQuery
	Lock           typedQuery
	InsertDraft    typedQuery
	AdoptDraft     typedQuery
	Probe          typedQuery
	UpdateDraftPii *typedQuery // nil unless the entity has a private tier
	StepDraft      typedQuery
	StepDraftData  typedQuery
	StepEffective  typedQuery
	Promote        typedQuery
	Supersede      typedQuery
	Reject         typedQuery
	UpsertCurrent  typedQuery
	DiscardDraft   typedQuery

	History       typedQuery
	AsOf          typedQuery
	WithOpenList  typedQuery
	WithOpenCount typedQuery

	// The direct write path of an unversioned entity, which has no lifecycle
	// to go through.
	InsertRow typedQuery
	UpdateRow typedQuery
	UpsertRow typedQuery
	DeleteRow typedQuery
}

// All returns the statements in emission order.
func (q typedQueries) All() []typedQuery {
	if !q.Versioned {
		return []typedQuery{q.Get, q.List, q.Count,
			q.InsertRow, q.UpdateRow, q.UpsertRow, q.DeleteRow}
	}
	out := []typedQuery{q.Get, q.GetRejected, q.List, q.Count,
		q.ListAll, q.CountAll, q.WithOpen,
		q.GetVersion, q.CurrentVersion, q.Lock, q.InsertDraft, q.AdoptDraft,
		q.Probe}
	if q.UpdateDraftPii != nil {
		out = append(out, *q.UpdateDraftPii)
	}
	out = append(out, q.StepDraft, q.StepDraftData, q.StepEffective,
		q.Promote, q.Supersede, q.Reject, q.UpsertCurrent, q.DiscardDraft)
	return append(out, q.History, q.AsOf, q.WithOpenList, q.WithOpenCount)
}

// ─────────────────────────────────────────────────────────────────────────────
// Column lists
// ─────────────────────────────────────────────────────────────────────────────

// typedCurrentColumns lists the select expressions of a current row, in proto
// declaration order, followed by the version it holds. Every builder and the
// repo's scanner read this one function, so a column's position is the same
// everywhere.
//
// One table, both tiers: a private column is on the current row like any
// other, NULL where this organisation does not hold it.
func typedCurrentColumns(msg *protogen.Message, n typedNames, alias string) []string {
	out := []string{typedSelectExpr(typedPKField(msg), alias)}
	for _, f := range typedSnapshotFields(msg) {
		out = append(out, typedSelectExpr(f, alias))
	}
	q := func(c string) string {
		if alias == "" {
			return c
		}
		return alias + "." + c
	}
	if n.Versioned {
		// A row read straight from the current table is the version in
		// effect, by definition. The label is a constant here and a CASE in
		// the two-source reads, where the row may instead be the last version
		// rejected on an object that never took effect.
		return append(out, q("version"), "'EFFECTIVE'::text AS version_status")
	}
	// An unversioned row names no history version, so what it knows about
	// where it came from is on the row itself.
	return append(out, q("tx_hash"), q("remark"))
}

// typedHistoryColumns lists the select expressions of a history row: the
// object's identity, which version it is and what it was based on, the full
// typed snapshot of both tiers, then the version's own lifecycle and trail.
//
// outPrefix renames every output column. GetWithOpen selects a current row and
// a draft side by side, and the two share most of their column names;
// renaming one side keeps the result's column names distinct, which is what
// sqlc needs to derive a row struct from it.
func typedHistoryColumns(msg *protogen.Message, n typedNames, alias, outPrefix string) []string {
	q := func(c string) string {
		ref := c
		if alias != "" {
			ref = alias + "." + c
		}
		if outPrefix == "" {
			return ref
		}
		return ref + " AS " + outPrefix + c
	}
	out := []string{q(n.PKCol), q("version"), q("base_version")}
	for _, f := range typedSnapshotFields(msg) {
		col := string(f.Desc.Name())
		if outPrefix == "" {
			out = append(out, typedSelectExpr(f, alias))
			continue
		}
		// typedSelectExpr already names its output after the column, so the
		// prefixed form is built here rather than by wrapping it.
		ref := col
		if alias != "" {
			ref = alias + "." + col
		}
		if typedHasSQLTypeOverride(f) {
			ref += "::" + strings.ToLower(typedBaseSQLType(f))
		}
		out = append(out, ref+" AS "+outPrefix+col)
	}
	return append(out,
		q("version_status"), q("effective_from"), q("effective_to"), q("source"),
		q("tx_hashes"), q("proposed_by"), q("proposed_by_org"), q("proposed_at"),
		q("actions"), q("remark"))
}

// typedColumnList renders a select list indented under a SELECT.
func typedColumnList(cols []string) string {
	return strings.Join(cols, ",\n       ")
}

// tierPhrase says what a current row holds, which depends on whether the
// entity has a private tier alongside the shared one.
func tierPhrase(n typedNames) string {
	if n.Kind.hasPrivate() {
		return "the typed values of both tiers"
	}
	return "its typed values"
}

// piiPhrase says whether the snapshot a statement writes covers both tiers.
func piiPhrase(n typedNames) string {
	if n.Kind.hasPrivate() {
		return " of both tiers"
	}
	return ""
}

// typedCurrentSelect renders the SELECT list and FROM of a current-row read,
// with no WHERE, no ORDER BY and no semicolon. Get and List are this plus
// their own tail, and Repo.List appends the conditions and the ORDER BY its
// filter and order ask for to this very string — which is why a narrowed page
// returns the same columns as an unnarrowed one.
func typedCurrentSelect(msg *protogen.Message, n typedNames) string {
	w := &sqlWriter{}
	w.P("SELECT ", typedColumnList(typedCurrentColumns(msg, n, "s")))
	w.P("  FROM ", n.Table, " s")
	return w.String()
}

// typedCountSelect is typedCurrentSelect reduced to a count.
func typedCountSelect(n typedNames) string {
	w := &sqlWriter{}
	w.P("SELECT COUNT(*)")
	w.P("  FROM ", n.Table, " s")
	return w.String()
}

// ─────────────────────────────────────────────────────────────────────────────
// Statement set
// ─────────────────────────────────────────────────────────────────────────────

// buildTypedQueries assembles one entity's statements.
func buildTypedQueries(msg *protogen.Message, n typedNames) typedQueries {
	pk := typedPKField(msg)
	snap := typedSnapshotFields(msg)
	pii := typedPiiSnapshotFields(msg)
	data := typedStepFields(msg)
	app := typedAppStatusField(msg)

	q := typedQueries{Versioned: n.Versioned}

	// ── Get ───────────────────────────────────────────────────────────────
	{
		w := &sqlWriter{}
		w.P(typedCurrentSelect(msg, n))
		w.P(" WHERE s.", n.PKCol, " = $1;")
		q.Get = typedQuery{
			Name: "Get" + n.Model,
			Kind: "one",
			Doc: []string{
				"Reads the version of one " + n.Model + " that is in effect: " + tierPhrase(n) + ",",
				"which version they are, and the label EFFECTIVE, which is what a row of",
				"this table always is.",
			},
			SQL: w.String(),
		}
	}

	// ── List ──────────────────────────────────────────────────────────────
	{
		w := &sqlWriter{}
		w.P(typedCurrentSelect(msg, n))
		w.P(" ORDER BY s.", n.PKCol)
		w.P(" LIMIT $1 OFFSET $2;")
		q.List = typedQuery{
			Name: "List" + n.Model + "s",
			Kind: "many",
			Doc: []string{
				"One page of the " + n.Model + " rows in effect, ordered by primary key.",
				"Repo.List builds on this statement, appending the conditions and the",
				"ORDER BY its filter and order ask for; the column list is the same, so",
				"what a page returns does not depend on how it was narrowed.",
			},
			SQL: w.String(),
		}
	}

	// ── Count ─────────────────────────────────────────────────────────────
	{
		w := &sqlWriter{}
		w.P(typedCountSelect(n), ";")
		q.Count = typedQuery{
			Name: "Count" + n.Model + "s",
			Kind: "one",
			Doc: []string{
				"How many " + n.Model + " objects have a version in effect. Repo.Count",
				"narrows it with the same conditions List would apply, so a page and its",
				"total agree.",
			},
			SQL: w.String(),
		}
	}

	if !n.Versioned {
		// No lifecycle: the rest of the versioned set has nothing to read or
		// write, and the direct writes take its place.
		buildTypedPlainWrites(msg, n, pk, &q)
		return q
	}

	// ── GetWithOpen ───────────────────────────────────────────────────────
	// Anchored on the requested key rather than on the current table: an
	// object whose first version is still going through its workflow has a
	// draft and no current row, and that is exactly the case a caller needs
	// to see.
	{
		cur := typedCurrentColumns(msg, n, "s")
		hist := typedHistoryColumns(msg, n, "h", "open_")
		w := &sqlWriter{}
		w.P("SELECT ", typedColumnList(append(cur, hist...)))
		w.P("  FROM (SELECT $1::", strings.ToLower(typedColumnType(pk)), " AS id) k")
		w.P("  LEFT JOIN ", n.Table, " s ON s.", n.PKCol, " = k.id")
		w.P(typedPendingLateral(n, "k.id"), ";")
		q.WithOpen = typedQuery{
			Name: "Get" + n.Model + "WithOpen",
			Kind: "one",
			Doc: []string{
				"The version in effect together with the pending row, if there is one:",
				"the draft going through its workflow, or the last version rejected on an",
				"object that never took effect.",
				"",
				"Both sides are optional. An object whose first version is still being",
				"decided on has a pending row and no current row; one nobody is changing",
				"has a current row and nothing pending. A version rejected on top of one",
				"that is in effect is not pending — what the object is is the version in",
				"effect, and the refusal is in its history.",
			},
			SQL: w.String(),
		}
	}

	// ── GetRejected ───────────────────────────────────────────────────────
	// The fallback behind Get, for an object that never took effect. Its
	// column list is the current row's, with the label REJECTED in place of
	// the constant, so one scanner reads either.
	{
		cols := []string{typedSelectExpr(pk, "h")}
		for _, f := range typedSnapshotFields(msg) {
			cols = append(cols, typedSelectExpr(f, "h"))
		}
		cols = append(cols, "h.version", "'REJECTED'::text AS version_status")

		w := &sqlWriter{}
		w.P("SELECT ", typedColumnList(cols))
		w.P("  FROM ", n.History, " h")
		w.P(" WHERE h.", n.PKCol, " = $1")
		w.P("   AND h.version_status = 'REJECTED'")
		w.P("   AND NOT EXISTS (")
		w.P("     SELECT 1 FROM ", n.Table, " c WHERE c.", n.PKCol, " = h.", n.PKCol, ")")
		w.P("   AND NOT EXISTS (")
		w.P("     SELECT 1 FROM ", n.History, " d")
		w.P("      WHERE d.", n.PKCol, " = h.", n.PKCol, " AND d.version_status = 'DRAFT')")
		w.P(" ORDER BY h.version DESC")
		w.P(" LIMIT 1;")
		q.GetRejected = typedQuery{
			Name: "Get" + n.Model + "Rejected",
			Kind: "one",
			Doc: []string{
				"The last version rejected on " + article(n.Model) + " " + n.Model + " that has nothing in",
				"effect and nothing under way — the one row Get falls back to, so that an",
				"object whose only version was refused is an answer rather than a",
				"missing row.",
				"",
				"Both NOT EXISTS clauses matter. With a current row the object is what",
				"took effect and a refusal on top of it is history; with a draft it is",
				"still being decided on, and a refused earlier version is not what the",
				"object is either.",
			},
			SQL: w.String(),
		}
	}

	// ── GetVersion ────────────────────────────────────────────────────────
	{
		w := &sqlWriter{}
		w.P("SELECT ", typedColumnList(typedHistoryColumns(msg, n, "h", "")))
		w.P("  FROM ", n.History, " h")
		w.P(" WHERE h.", n.PKCol, " = $1 AND h.version = $2;")
		q.GetVersion = typedQuery{
			Name: "Get" + n.Model + "Version",
			Kind: "one",
			Doc:  []string{"One named version of one " + n.Model + ", whatever its status."},
			SQL:  w.String(),
		}
	}

	// ── CurrentVersion ────────────────────────────────────────────────────
	{
		w := &sqlWriter{}
		w.P("SELECT version FROM ", n.Table)
		w.P(" WHERE ", n.PKCol, " = $1")
		w.P("   FOR UPDATE;")
		q.CurrentVersion = typedQuery{
			Name: "Get" + n.Model + "CurrentVersion",
			Kind: "one",
			Doc: []string{
				"Which version of one " + n.Model + " is in effect, under a row lock. It is",
				"what a new draft is numbered after and what a finishing step checks a",
				"draft's base_version against, and the lock is what stops two steps",
				"deciding that at the same time. No row means the object has no version in",
				"effect yet.",
			},
			SQL: w.String(),
		}
	}

	// ── Lock ──────────────────────────────────────────────────────────────
	{
		w := &sqlWriter{}
		w.P("SELECT version FROM ", n.History)
		w.P(" WHERE ", n.PKCol, " = $1")
		w.P(" ORDER BY version DESC")
		w.P(" LIMIT 1")
		w.P("   FOR UPDATE;")
		q.Lock = typedQuery{
			Name: "Lock" + n.Model + "Versions",
			Kind: "one",
			Doc: []string{
				"Takes a row lock on the newest version of one " + n.Model + " and returns",
				"its number. ProposeVersion runs this before it allocates the next one, so",
				"two proposals cannot read the same highest version and compute the same",
				"successor. An object with no history yet locks nothing — there is no row",
				"to lock — and there " + n.OpenIndex() + " is what serialises the writers:",
				"the one that loses sees an open draft.",
			},
			SQL: w.String(),
		}
	}

	// ── InsertDraft ───────────────────────────────────────────────────────
	// This organisation's own proposal, written by the API: it holds every
	// value, the private tier included, because it is the one making the
	// change. source is USER and the trail starts empty — nothing has
	// happened to the version yet.
	{
		cols := []string{n.PKCol, "version", "base_version"}
		vals := []string{"$1", "$2", "$3"}
		arg := 3
		for _, f := range snap {
			arg++
			cols = append(cols, string(f.Desc.Name()))
			vals = append(vals, typedBindExpr(f, arg))
		}
		for _, c := range []string{"effective_from", "proposed_by", "proposed_by_org", "remark"} {
			arg++
			cols = append(cols, c)
			vals = append(vals, fmt.Sprintf("$%d", arg))
		}
		cols = append(cols, "version_status", "source", "proposed_at")
		vals = append(vals, "'DRAFT'", "'USER'", "NOW()")

		w := &sqlWriter{}
		w.P("INSERT INTO ", n.History, " (")
		w.P("  ", strings.Join(cols, ", "))
		w.P(") VALUES (")
		w.P("  ", strings.Join(vals, ", "))
		w.P(")")
		w.P("RETURNING version;")
		q.InsertDraft = typedQuery{
			Name: "Insert" + n.Model + "Draft",
			Kind: "one",
			Doc: []string{
				"Writes a proposal of this organisation's own into the history table: the",
				"full typed snapshot" + piiPhrase(n) + ", plus who proposed it and what it",
				"was based on. It is a DRAFT and nothing else — " + n.GuardFn() + " refuses",
				"a version inserted in any other status — so nothing about the object in",
				"effect changes until a step says the workflow is over.",
			},
			SQL: w.String(),
		}
	}

	// ── AdoptDraft ────────────────────────────────────────────────────────
	// A version this organisation has no row for, arriving from the chain.
	// The shared values come from the event; the private ones are carried
	// forward from the current row, which is where this organisation's own
	// private values are if it holds any — and NULL, through the outer join,
	// if it does not.
	{
		cols := []string{n.PKCol, "version", "base_version"}
		vals := []string{"k.id", "$2", "$3"}
		arg := 3
		for _, f := range pii {
			col := string(f.Desc.Name())
			cols = append(cols, col)
			vals = append(vals, "c."+col)
		}
		for _, f := range data {
			arg++
			cols = append(cols, string(f.Desc.Name()))
			vals = append(vals, typedBindExpr(f, arg))
		}
		if app != nil {
			arg++
			cols = append(cols, string(app.Desc.Name()))
			vals = append(vals, typedBindExpr(app, arg))
		}
		cols = append(cols, "version_status", "source", "proposed_at")
		vals = append(vals, "'DRAFT'", "'CHAIN'", "NOW()")

		w := &sqlWriter{}
		w.P("INSERT INTO ", n.History, " (")
		w.P("  ", strings.Join(cols, ", "))
		w.P(")")
		w.P("SELECT ", strings.Join(vals, ", "))
		w.P("  FROM (SELECT $1::", strings.ToLower(typedColumnType(pk)), " AS id) k")
		w.P("  LEFT JOIN ", n.Table, " c ON c.", n.PKCol, " = k.id")
		w.P("RETURNING version;")
		q.AdoptDraft = typedQuery{
			Name: "Adopt" + n.Model + "Draft",
			Kind: "one",
			Doc: []string{
				"Writes a version this organisation has no row for, from a chain step that",
				"names it. Another organisation proposed it, so the shared values are the",
				"ones the step carries and source is CHAIN.",
			},
			SQL: w.String(),
		}
		if len(pii) > 0 {
			q.AdoptDraft.Doc = append(q.AdoptDraft.Doc, "",
				"The private tier is carried forward from the current row — this",
				"organisation's own values for the version in effect, which the new version",
				"is a change to. Where there is no current row, or this organisation holds",
				"no private values for the object, the outer join leaves them NULL, which",
				"is how a history row records not holding them.")
		}
	}

	// ── Probe ─────────────────────────────────────────────────────────────
	{
		w := &sqlWriter{}
		w.P("SELECT h.version_status, h.base_version, h.effective_from,")
		w.P("       EXISTS (")
		w.P("         SELECT 1 FROM jsonb_array_elements(h.actions) a")
		w.P("          WHERE decode(a->>'tx_hash', 'base64') = $3::bytea")
		w.P("       ) AS replay")
		w.P("  FROM ", n.History, " h")
		w.P(" WHERE h.", n.PKCol, " = $1 AND h.version = $2")
		w.P("   FOR UPDATE;")
		q.Probe = typedQuery{
			Name: "Probe" + n.Model + "Version",
			Kind: "one",
			Doc: []string{
				"What this organisation holds for one version of " + article(n.Model) + " " + n.Model + ",",
				"under a row lock: where the version stands, what it was based on, when it",
				"took effect, and whether the transaction now being recorded is already in",
				"its trail.",
				"",
				"That last column is what makes ApplyStep safe to call twice. A chain event",
				"can arrive again — a replayed stream, a retried handler — and the second",
				"call has to do nothing rather than append a second decision. The trail is",
				"where the hashes are, so the trail is what is asked.",
				"",
				"No row at all means this organisation has never seen the version: another",
				"organisation proposed it, and Adopt" + n.Model + "Draft is what writes it.",
			},
			SQL: w.String(),
		}
	}

	// ── UpdateDraftPii ────────────────────────────────────────────────────
	if len(pii) > 0 {
		var sets []string
		arg := 2
		for _, f := range pii {
			arg++
			sets = append(sets, fmt.Sprintf("%s = %s", f.Desc.Name(), typedBindExpr(f, arg)))
		}
		w := &sqlWriter{}
		w.P("UPDATE ", n.History)
		w.P("   SET ", strings.Join(sets, ",\n       "))
		w.P(" WHERE ", n.PKCol, " = $1")
		w.P("   AND version = $2")
		w.P("   AND version_status = 'DRAFT';")
		stmt := typedQuery{
			Name: "Update" + n.Model + "DraftPii",
			Kind: "execrows",
			Doc: []string{
				"Changes the private values of an open draft, and only of an open draft.",
				"The private tier is local to this organisation: it is on no chain event",
				"and no other organisation holds it, so correcting it is not a change",
				"anyone else has to agree to. Affects no rows when the version is not a",
				"DRAFT, which is what tells the caller to propose a new version instead.",
			},
			SQL: w.String(),
		}
		q.UpdateDraftPii = &stmt
	}

	// ── Steps ─────────────────────────────────────────────────────────────
	// One statement per shape a step can have. The data columns are written
	// or they are not — there is no "leave this one alone" value to pass,
	// since NULL is a value a column may legitimately take.
	stepSet := func(withData bool, firstArg int) ([]string, int) {
		arg := firstArg
		var sets []string
		if app != nil {
			sets = append(sets, fmt.Sprintf("%s = %s", app.Desc.Name(), typedBindExpr(app, arg)))
			arg++
		}
		if withData {
			for _, f := range data {
				sets = append(sets, fmt.Sprintf("%s = %s", f.Desc.Name(), typedBindExpr(f, arg)))
				arg++
			}
		}
		sets = append(sets, fmt.Sprintf("actions = actions || $%d::jsonb", arg))
		arg++
		sets = append(sets, fmt.Sprintf(
			"tx_hashes = CASE WHEN $%d::bytea IS NULL THEN tx_hashes ELSE tx_hashes || $%d::bytea END", arg, arg))
		return sets, arg
	}

	{
		sets, _ := stepSet(false, 3)
		w := &sqlWriter{}
		w.P("UPDATE ", n.History)
		w.P("   SET ", strings.Join(sets, ",\n       "))
		w.P(" WHERE ", n.PKCol, " = $1")
		w.P("   AND version = $2")
		w.P("   AND version_status = 'DRAFT';")
		q.StepDraft = typedQuery{
			Name: "Step" + n.Model + "Draft",
			Kind: "execrows",
			Doc: []string{
				"Records a step on a draft that carries no new values: the application's",
				"own status, the decision, and the transaction it was made in.",
			},
			SQL: w.String(),
		}
	}

	{
		sets, _ := stepSet(true, 3)
		w := &sqlWriter{}
		w.P("UPDATE ", n.History)
		w.P("   SET ", strings.Join(sets, ",\n       "))
		w.P(" WHERE ", n.PKCol, " = $1")
		w.P("   AND version = $2")
		w.P("   AND version_status = 'DRAFT';")
		q.StepDraftData = typedQuery{
			Name: "Step" + n.Model + "DraftData",
			Kind: "execrows",
			Doc: []string{
				"The same, for a step that carries shared values as well. A draft is the",
				"one place they can change: once a version has taken effect its data is",
				"what took effect, and " + n.GuardFn() + " refuses to edit it.",
			},
			SQL: w.String(),
		}
	}

	{
		arg := 3
		var sets []string
		if app != nil {
			sets = append(sets, fmt.Sprintf("%s = %s", app.Desc.Name(), typedBindExpr(app, arg)))
			arg++
		}
		sets = append(sets, fmt.Sprintf("actions = actions || $%d::jsonb", arg))
		arg++
		sets = append(sets, fmt.Sprintf(
			"tx_hashes = CASE WHEN $%d::bytea IS NULL THEN tx_hashes ELSE tx_hashes || $%d::bytea END", arg, arg))
		w := &sqlWriter{}
		w.P("UPDATE ", n.History)
		w.P("   SET ", strings.Join(sets, ",\n       "))
		w.P(" WHERE ", n.PKCol, " = $1")
		w.P("   AND version = $2")
		w.P("   AND version_status = 'EFFECTIVE';")
		q.StepEffective = typedQuery{
			Name: "Step" + n.Model + "Effective",
			Kind: "execrows",
			Doc: []string{
				"Records a step on the version in effect. Only the application's own",
				"status and the trail may change here: what the object is doing moves on",
				"without the object's data changing, and changing the data means proposing",
				"a new version.",
			},
			SQL: w.String(),
		}
	}

	// ── Promote ───────────────────────────────────────────────────────────
	{
		w := &sqlWriter{}
		w.P("UPDATE ", n.History)
		w.P("   SET version_status = 'EFFECTIVE',")
		w.P("       effective_from = COALESCE($3::timestamptz, effective_from, now())")
		w.P(" WHERE ", n.PKCol, " = $1")
		w.P("   AND version = $2")
		w.P("   AND version_status = 'DRAFT'")
		w.P("RETURNING effective_from;")
		q.Promote = typedQuery{
			Name: "Promote" + n.Model + "Version",
			Kind: "one",
			Doc: []string{
				"Takes a draft into effect, and returns the instant it takes effect from:",
				"the one the step named, else the one the proposal asked for, else now. It",
				"is stored as given — nothing is rounded to a day — so two versions taking",
				"effect on the same day hold two real periods.",
				"",
				"The applier's own instant wins so that replaying a chain writes the times",
				"the events carry rather than the moment the replay happens to run, which",
				"is what lets two organisations that have seen the same events hold the",
				"same periods. now() is the transaction's timestamp, so the promotion and",
				"the supersede that closes the outgoing period read the identical instant.",
				"",
				"Returning it is what the next statement needs: the version this one",
				"replaces is closed exactly where this one opens.",
			},
			SQL: w.String(),
		}
	}

	// ── Supersede ─────────────────────────────────────────────────────────
	{
		w := &sqlWriter{}
		w.P("UPDATE ", n.History)
		w.P("   SET version_status = 'SUPERSEDED', effective_to = $3")
		w.P(" WHERE ", n.PKCol, " = $1")
		w.P("   AND version_status = 'EFFECTIVE'")
		w.P("   AND version <> $2;")
		q.Supersede = typedQuery{
			Name: "Supersede" + n.Model + "Version",
			Kind: "execrows",
			Doc: []string{
				"Retires the version that was in effect, closing its period where the new",
				"one opens — the instant the statement above returned, not a second clock",
				"reading. The periods are half-open, so an instant is covered by exactly",
				"one version and AsOf has exactly one answer. Affects no rows for the",
				"first version of an object, which replaces nothing.",
			},
			SQL: w.String(),
		}
	}

	// ── Reject ────────────────────────────────────────────────────────────
	{
		w := &sqlWriter{}
		w.P("UPDATE ", n.History)
		w.P("   SET version_status = 'REJECTED'")
		w.P(" WHERE ", n.PKCol, " = $1")
		w.P("   AND version = $2")
		w.P("   AND version_status = 'DRAFT';")
		q.Reject = typedQuery{
			Name: "Reject" + n.Model + "Version",
			Kind: "execrows",
			Doc: []string{
				"Ends a draft's workflow without it taking effect. The current row is not",
				"touched: nothing about the object in effect changes, because this version",
				"never was in effect. The version is kept — a change that was proposed and",
				"refused is part of the record — and the next proposal gets the next",
				"number.",
			},
			SQL: w.String(),
		}
	}

	// ── UpsertCurrent ─────────────────────────────────────────────────────
	// The values are copied from the history row inside the database rather
	// than sent back down, so the current row cannot disagree with the
	// version it names — and <table>_check_version, which compares the two,
	// could refuse it if it did.
	{
		cols := []string{n.PKCol}
		for _, f := range snap {
			cols = append(cols, string(f.Desc.Name()))
		}
		cols = append(cols, "version")
		sel := make([]string, len(cols))
		for i, c := range cols {
			sel[i] = "h." + c
		}
		var sets []string
		for _, c := range cols[1:] {
			sets = append(sets, fmt.Sprintf("%s = EXCLUDED.%s", c, c))
		}

		w := &sqlWriter{}
		w.P("INSERT INTO ", n.Table, " (")
		w.P("  ", strings.Join(cols, ", "))
		w.P(")")
		w.P("SELECT ", strings.Join(sel, ", "))
		w.P("  FROM ", n.History, " h")
		w.P(" WHERE h.", n.PKCol, " = $1 AND h.version = $2")
		w.P("   AND h.version_status = 'EFFECTIVE'")
		w.P("    ON CONFLICT (", n.PKCol, ") DO UPDATE SET")
		w.P("       ", strings.Join(sets, ",\n       "), ";")
		q.UpsertCurrent = typedQuery{
			Name: "Upsert" + n.Model + "Current",
			Kind: "execrows",
			Doc: []string{
				"Writes the current row from the version in effect — every column of",
				"both tiers and the version number, copied from the history row inside the",
				"database. The conflict target is the primary key, so the first version of",
				"an object inserts and every later one updates.",
				"",
				"This is the only write to " + n.Table + " sdm generates. It affects no rows",
				"unless the version it names is EFFECTIVE, and " + n.CheckFn() + " refuses",
				"any row that does not hold that version's own values, so the current table",
				"cannot drift from the history it is derived from.",
			},
			SQL: w.String(),
		}
	}

	// ── DiscardDraft ──────────────────────────────────────────────────────
	{
		w := &sqlWriter{}
		w.P("DELETE FROM ", n.History)
		w.P(" WHERE ", n.PKCol, " = $1")
		w.P("   AND version = $2")
		w.P("   AND version_status = 'DRAFT';")
		q.DiscardDraft = typedQuery{
			Name: "Discard" + n.Model + "Draft",
			Kind: "execrows",
			Doc: []string{
				"Deletes an abandoned draft, and only a draft. A draft that is thrown away",
				"should not hold the version number it was given — the next proposal takes",
				"it instead, so the numbers this organisation allocates stay the ones the",
				"chain will carry. Every version whose workflow ended is kept.",
			},
			SQL: w.String(),
		}
	}

	// ── History ───────────────────────────────────────────────────────────
	{
		w := &sqlWriter{}
		w.P("SELECT ", typedColumnList(typedHistoryColumns(msg, n, "h", "")))
		w.P("  FROM ", n.History, " h")
		w.P(" WHERE h.", n.PKCol, " = $1")
		w.P(" ORDER BY h.version;")
		q.History = typedQuery{
			Name: "List" + n.Model + "History",
			Kind: "many",
			Doc: []string{
				"Every version of one " + n.Model + ", oldest first: the ones that were",
				"rejected as well as the ones that took effect. Nothing is ever deleted",
				"from this table except a draft nobody finished.",
			},
			SQL: w.String(),
		}
	}

	buildTypedWithOpenQueries(msg, n, &q)

	// ── AsOf ──────────────────────────────────────────────────────────────
	// Periods are half-open — [effective_from, effective_to) — because a
	// version taking effect sets the outgoing one's effective_to to where the
	// incoming one starts. So an instant is covered by exactly one version.
	//
	// The bound is a timestamptz and is compared as given: there is no date
	// overload, because interpreting a civil date would mean choosing a time
	// zone, and which zone a date means is the application's business. A
	// caller asking by day passes the start of that day in the zone it means.
	{
		w := &sqlWriter{}
		w.P("SELECT ", typedColumnList(typedHistoryColumns(msg, n, "h", "")))
		w.P("  FROM ", n.History, " h")
		w.P(" WHERE h.", n.PKCol, " = $1")
		w.P("   AND h.version_status IN ('EFFECTIVE', 'SUPERSEDED')")
		w.P("   AND h.effective_from <= $2")
		w.P("   AND (h.effective_to IS NULL OR h.effective_to > $2)")
		w.P(" ORDER BY h.version DESC")
		w.P(" LIMIT 1;")
		q.AsOf = typedQuery{
			Name: "Get" + n.Model + "AsOf",
			Kind: "one",
			Doc: []string{
				"The version of one " + n.Model + " that was in effect at a given instant.",
				"Only a version that took effect has a period, so drafts and rejected",
				"versions are not candidates. The periods abut and do not overlap, so an",
				"instant before the first version returns nothing and any later one",
				"returns exactly one row.",
			},
			SQL: w.String(),
		}
	}

	return q
}

// ─────────────────────────────────────────────────────────────────────────────
// Query file
// ─────────────────────────────────────────────────────────────────────────────

// generateTypedQueries emits <prefix>_sdm_queries.sql for the typed-versioned
// storage mode.
func generateTypedQueries(gen *protogen.Plugin, file *protogen.File, opts Options) {
	msgs := typedFileMessages(file)
	if len(msgs) == 0 {
		return
	}

	g := gen.NewGeneratedFile(file.GeneratedFilenamePrefix+"_sdm_queries.sql", "")

	// A block comment, not `--` lines: sqlc folds every line comment above a
	// `-- name:` tag into the doc comment of the method it generates, so a
	// header written with `--` would reappear above the first query in Go.
	g.P("/* Code generated by sdm. DO NOT EDIT.")
	g.P()
	g.P("   sqlc query set for ", file.Desc.Path(), " — storage typed-versioned.")
	g.P()
	g.P("   These are the statements the generated repo runs. It executes them itself")
	g.P("   rather than through the methods sqlc derives from them, because List")
	g.P("   appends the conditions and the ORDER BY its filter and order ask for and no")
	g.P("   static statement can stand in for every combination. The file is emitted")
	g.P("   from the same strings all the same: `sqlc generate` type-checks every")
	g.P("   statement here against the schema, so a column that does not exist fails")
	g.P("   generation rather than a request, and the bindings it produces stay")
	g.P("   reachable through Repo.Queries(). */")
	g.P()

	for _, msg := range msgs {
		n := newTypedNames(msg)
		if typedPKField(msg) == nil {
			continue
		}

		// Spread over two lines on purpose: sqlc folds a single-line comment
		// into the doc of the query that follows whatever its delimiters, but
		// skips a multi-line block.
		g.P("/*")
		g.P("   ─────────────────────────────── ", n.Model, " (", n.Kind, ") ───────────────────────────────")
		g.P("*/")
		g.P()

		for _, q := range buildTypedQueries(msg, n).All() {
			g.P("-- name: ", q.Name, " :", q.Kind)
			for _, line := range q.Doc {
				if line == "" {
					// A blank doc line is a bare "--": "-- " would leave
					// trailing whitespace in the generated file.
					g.P("--")
					continue
				}
				g.P("-- ", line)
			}
			g.P(q.SQL)
			g.P()
		}
	}
}
