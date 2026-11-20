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
	Get        typedQuery
	List       typedQuery
	Count      typedQuery
	WithOpen   typedQuery
	GetVersion typedQuery
	Insert     typedQuery
	Lock       typedQuery
	Match      typedQuery
	SetStatus  typedQuery
	Apply      typedQuery
	ApplyPriv  *typedQuery // nil unless the entity has a private tier
	History    typedQuery
	AsOf       typedQuery
}

// All returns the statements in emission order.
func (q typedQueries) All() []typedQuery {
	out := []typedQuery{q.Get, q.List, q.Count, q.WithOpen, q.GetVersion,
		q.Insert, q.Lock, q.Match, q.SetStatus, q.Apply}
	if q.ApplyPriv != nil {
		out = append(out, *q.ApplyPriv)
	}
	return append(out, q.History, q.AsOf)
}

// ─────────────────────────────────────────────────────────────────────────────
// Column lists
// ─────────────────────────────────────────────────────────────────────────────

// typedCurrentColumns lists the select expressions of a current row, in proto
// declaration order, followed by the version bookkeeping. Every builder and
// the repo's scanner read this one function, so a column's position is the
// same everywhere.
//
// sharedAlias and privateAlias qualify the two current tables. Pass an empty
// privateAlias for an entity that has no private tier.
func typedCurrentColumns(msg *protogen.Message, n typedNames, sharedAlias, privateAlias string) []string {
	pk := typedPKField(msg)
	out := []string{typedSelectExpr(pk, sharedAlias)}
	for _, f := range typedSnapshotFields(msg) {
		alias := sharedAlias
		if typedIsPrivateField(n.Kind, f) {
			alias = privateAlias
		}
		out = append(out, typedSelectExpr(f, alias))
	}
	q := func(c string) string {
		if sharedAlias == "" {
			return c
		}
		return sharedAlias + "." + c
	}
	return append(out, q("version"), q("tx_hash"), q("remark"))
}

// typedHistoryColumns lists the select expressions of a history row: the
// object's identity, which version it is and what it was based on, the full
// typed snapshot, then the proposal's own bookkeeping.
//
// outPrefix renames every output column. GetWithOpen selects a current row and
// a history row side by side, and the two share several column names (the
// primary key, version, tx_hash, remark); renaming one side keeps the result's
// column names distinct, which is what sqlc needs to derive a row struct from
// it.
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
		q("status"), q("effective_from"), q("effective_to"), q("source"),
		q("tx_hash"), q("proposed_by"), q("proposed_by_org"), q("proposed_at"),
		q("actions"), q("remark"))
}

// typedFromClause is the current-row FROM: the shared table, left-joined to
// the private tier when there is one. A LEFT JOIN rather than an inner one
// because the private row is written on its own schedule and may not be there.
func typedFromClause(n typedNames) []string {
	out := []string{fmt.Sprintf("FROM %s s", n.Table)}
	if n.Kind.hasPrivate() {
		out = append(out, fmt.Sprintf("LEFT JOIN %s p ON p.%s = s.%s", n.Private, n.PKCol, n.PKCol))
	}
	return out
}

// typedColumnList renders a select list indented under a SELECT.
func typedColumnList(cols []string) string {
	return strings.Join(cols, ",\n       ")
}

// tierPhrase says what a current row holds, which depends on whether the
// entity has a private tier to read alongside the shared one.
func tierPhrase(n typedNames) string {
	if n.Kind.hasPrivate() {
		return "the typed snapshot of both tiers"
	}
	return "its typed values"
}

// typedCurrentSelect renders the SELECT list and FROM of a current-row read,
// with no WHERE, no ORDER BY and no semicolon. Get and List are this plus
// their own tail, and Repo.List appends the conditions and the ORDER BY its
// filter and order ask for to this very string — which is why a narrowed page
// returns the same columns, read from the same tables, as an unnarrowed one.
func typedCurrentSelect(msg *protogen.Message, n typedNames) string {
	privAlias := ""
	if n.Kind.hasPrivate() {
		privAlias = "p"
	}
	w := &sqlWriter{}
	w.P("SELECT ", typedColumnList(typedCurrentColumns(msg, n, "s", privAlias)))
	for _, l := range typedFromClause(n) {
		w.P("  ", l)
	}
	return w.String()
}

// typedCountSelect is typedCurrentSelect reduced to a count. It keeps the join
// to the private tier so a filter on a private column can be counted with the
// same conditions it was listed with.
func typedCountSelect(n typedNames) string {
	w := &sqlWriter{}
	w.P("SELECT COUNT(*)")
	for _, l := range typedFromClause(n) {
		w.P("  ", l)
	}
	return w.String()
}

// ─────────────────────────────────────────────────────────────────────────────
// Statement set
// ─────────────────────────────────────────────────────────────────────────────

// buildTypedQueries assembles one entity's statements.
func buildTypedQueries(msg *protogen.Message, n typedNames) typedQueries {
	pk := typedPKField(msg)
	privAlias := ""
	if n.Kind.hasPrivate() {
		privAlias = "p"
	}
	snap := typedSnapshotFields(msg)

	var q typedQueries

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
				"the version number it holds, and the transaction and remark that",
				"produced it.",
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
				"ORDER BY its filter and order ask for; the column list and the join are",
				"the same, so what a page returns does not depend on how it was narrowed.",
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
				"How many " + n.Model + " objects exist. Repo.Count narrows it with the",
				"same conditions List would apply, so a page and its total agree.",
			},
			SQL: w.String(),
		}
	}

	// ── GetWithOpen ───────────────────────────────────────────────────────
	// Anchored on the requested key rather than on the current table: an
	// object whose first version is still a draft has a proposal and no
	// current row, and that is exactly the case a caller needs to see.
	{
		openCur := typedCurrentColumns(msg, n, "s", privAlias)
		hist := typedHistoryColumns(msg, n, "h", "open_")
		w := &sqlWriter{}
		w.P("SELECT ", typedColumnList(append(openCur, hist...)))
		w.P("  FROM (SELECT $1::", strings.ToLower(typedColumnType(pk)), " AS id) k")
		w.P("  LEFT JOIN ", n.Table, " s ON s.", n.PKCol, " = k.id")
		if n.Kind.hasPrivate() {
			w.P("  LEFT JOIN ", n.Private, " p ON p.", n.PKCol, " = k.id")
		}
		w.P("  LEFT JOIN ", n.History, " h ON h.", n.PKCol, " = k.id")
		w.P("       AND h.status IN (", sqlList(typedOpenStatuses), ");")
		q.WithOpen = typedQuery{
			Name: "Get" + n.Model + "WithOpen",
			Kind: "one",
			Doc: []string{
				"The version in effect together with the open proposal, if there is one.",
				"Both sides are optional: an object whose first version is still a draft",
				"has a proposal and no current row, and an object nobody is editing has a",
				"current row and no proposal. At most one proposal can be open, which is",
				"what " + n.OpenIndex() + " enforces.",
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

	// ── InsertVersion ─────────────────────────────────────────────────────
	// The one write that creates a history row. Propose uses it for a
	// proposal of this organisation's own, ApplyFromChain for a change that
	// arrives already decided from another one.
	{
		cols := []string{n.PKCol, "version", "base_version"}
		vals := []string{"$1", "$2", "$3"}
		arg := 3
		for _, f := range snap {
			arg++
			cols = append(cols, string(f.Desc.Name()))
			vals = append(vals, typedBindExpr(f, arg))
		}
		for _, c := range []string{"status", "effective_from", "source", "tx_hash",
			"proposed_by", "proposed_by_org", "remark"} {
			arg++
			cols = append(cols, c)
			vals = append(vals, fmt.Sprintf("$%d", arg))
		}
		cols = append(cols, "proposed_at")
		vals = append(vals, "NOW()")

		w := &sqlWriter{}
		w.P("INSERT INTO ", n.History, " (")
		w.P("  ", strings.Join(cols, ", "))
		w.P(") VALUES (")
		w.P("  ", strings.Join(vals, ", "))
		w.P(")")
		w.P("RETURNING version;")
		q.Insert = typedQuery{
			Name: "Insert" + n.Model + "Version",
			Kind: "one",
			Doc: []string{
				"Writes one version of " + article(n.Model) + " " + n.Model + " into the history table: the",
				"full typed snapshot plus who proposed it and what it was based on. The",
				"status arrives as a parameter, and " + n.GuardFn() + " rejects the two",
				"values only the database may assign. actions starts empty and SetStatus",
				"appends to it.",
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
				"its number. Propose runs this before it allocates the next version, so",
				"two proposals cannot read the same highest version and compute the same",
				"successor. An object with no history yet locks nothing — there is no row",
				"to lock — and there " + n.OpenIndex() + " is what serialises the writers:",
				"the one that loses sees an open proposal.",
			},
			SQL: w.String(),
		}
	}

	// ── Match ─────────────────────────────────────────────────────────────
	// Whether the values in effect are already the ones being offered, asked
	// in the database rather than in Go. It has to be asked there: a value
	// Postgres normalises does not come back as the bytes that went in — a
	// JSONB document is reparsed and re-rendered, a numeric drops its leading
	// zeros, a char(n) is padded — so comparing what was read against what is
	// about to be written would call an unchanged object changed.
	{
		var conds []string
		arg := 1
		for _, f := range snap {
			arg++
			conds = append(conds, fmt.Sprintf("%s IS NOT DISTINCT FROM %s",
				typedQualifiedColumn(n, f), typedBindExpr(f, arg)))
		}
		matches := "TRUE"
		if len(conds) > 0 {
			matches = strings.Join(conds, "\n        AND ")
		}
		w := &sqlWriter{}
		w.P("SELECT s.version,")
		w.P("       (", matches, ") AS matches")
		for _, l := range typedFromClause(n) {
			w.P("  ", l)
		}
		w.P(" WHERE s.", n.PKCol, " = $1;")
		q.Match = typedQuery{
			Name: "Match" + n.Model + "Current",
			Kind: "one",
			Doc: []string{
				"The version of one " + n.Model + " in effect, and whether its values are",
				"already the ones supplied. ApplyFromChain asks this to tell a replayed",
				"chain change from a real one: equal values mean there is nothing to",
				"record, and different ones mean the version in effect is what the new",
				"one is based on. No row means the object has no version in effect yet.",
			},
			SQL: w.String(),
		}
	}

	// ── SetStatus ─────────────────────────────────────────────────────────
	// The WHERE narrows to the statuses the application owns, so this
	// statement can never move a version out of EFFECTIVE or SUPERSEDED,
	// whatever it is asked to set.
	{
		w := &sqlWriter{}
		w.P("UPDATE ", n.History)
		w.P("   SET status = $3,")
		w.P("       actions = actions || $4::jsonb")
		w.P(" WHERE ", n.PKCol, " = $1")
		w.P("   AND version = $2")
		w.P("   AND status IN (", sqlList(typedAppStatuses), ");")
		q.SetStatus = typedQuery{
			Name: "Set" + n.Model + "Status",
			Kind: "execrows",
			Doc: []string{
				"Moves one version between the statuses the application owns and appends",
				"the decision to actions. Which transitions are legal, who may make them",
				"and how many approvals a change needs are the application's to decide;",
				"the database only keeps the set of values closed and refuses to touch a",
				"version it has already applied.",
			},
			SQL: w.String(),
		}
	}

	// ── Apply ─────────────────────────────────────────────────────────────
	// The snapshot is copied inside the database rather than sent back down,
	// so the current row cannot disagree with the version it claims to hold,
	// and applying is one statement per current table.
	q.Apply = typedApplyQuery(msg, n, false)
	if n.Kind.hasPrivate() {
		p := typedApplyQuery(msg, n, true)
		q.ApplyPriv = &p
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
				"Every version of one " + n.Model + ", oldest first: the proposals that",
				"were rejected and the drafts that were abandoned as well as the ones that",
				"took effect. Nothing is ever deleted from this table.",
			},
			SQL: w.String(),
		}
	}

	// ── AsOf ──────────────────────────────────────────────────────────────
	// Periods are half-open — [effective_from, effective_to) — because
	// applying a version sets the outgoing one's effective_to to where the
	// incoming one starts. So a date is covered by exactly one version.
	{
		w := &sqlWriter{}
		w.P("SELECT ", typedColumnList(typedHistoryColumns(msg, n, "h", "")))
		w.P("  FROM ", n.History, " h")
		w.P(" WHERE h.", n.PKCol, " = $1")
		w.P("   AND h.status IN ('EFFECTIVE', 'SUPERSEDED')")
		w.P("   AND h.effective_from <= $2")
		w.P("   AND (h.effective_to IS NULL OR h.effective_to > $2)")
		w.P(" ORDER BY h.version DESC")
		w.P(" LIMIT 1;")
		q.AsOf = typedQuery{
			Name: "Get" + n.Model + "AsOf",
			Kind: "one",
			Doc: []string{
				"The version of one " + n.Model + " that was in effect on a given date.",
				"Only applied versions have a period, so drafts and rejected proposals are",
				"not candidates. The periods abut and do not overlap, so a date before the",
				"first version returns nothing and any later date returns exactly one row.",
			},
			SQL: w.String(),
		}
	}

	return q
}

// typedApplyQuery builds the statement that writes an approved snapshot into
// one current table. The upsert's conflict target is the primary key, so the
// first version of an object inserts and every later one updates;
// <table>_apply_version does the promotion from the trigger either way.
func typedApplyQuery(msg *protogen.Message, n typedNames, private bool) typedQuery {
	table, name := n.Table, "Apply"+n.Model
	tier := "shared"
	if private {
		table, name = n.Private, "Apply"+n.Model+"Private"
		tier = "private"
	}

	cols := []string{n.PKCol}
	for _, f := range typedTierFields(msg, private) {
		cols = append(cols, string(f.Desc.Name()))
	}
	cols = append(cols, "version")
	if !private {
		cols = append(cols, "tx_hash", "remark")
	}

	sel := make([]string, len(cols))
	for i, c := range cols {
		sel[i] = "h." + c
	}
	// The primary key is the conflict target, so it is not in the update set.
	var sets []string
	for _, c := range cols[1:] {
		sets = append(sets, fmt.Sprintf("%s = EXCLUDED.%s", c, c))
	}

	w := &sqlWriter{}
	w.P("INSERT INTO ", table, " (")
	w.P("  ", strings.Join(cols, ", "))
	w.P(")")
	w.P("SELECT ", strings.Join(sel, ", "))
	w.P("  FROM ", n.History, " h")
	w.P(" WHERE h.", n.PKCol, " = $1 AND h.version = $2")
	w.P("    ON CONFLICT (", n.PKCol, ") DO UPDATE SET")
	w.P("       ", strings.Join(sets, ",\n       "), ";")

	return typedQuery{
		Name: name,
		Kind: "execrows",
		Doc: []string{
			"Writes the " + tier + " tier of one approved version into " + table + ".",
			"The values are copied from the history row inside the database, so the",
			"current row holds exactly what was approved; " + n.ApplyFn() + " then",
			"checks that the version may take effect and marks it EFFECTIVE, retiring",
			"the one it replaces. Affects no rows when that version does not exist.",
		},
		SQL: w.String(),
	}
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
				g.P("-- ", line)
			}
			g.P(q.SQL)
			g.P()
		}
	}
}
