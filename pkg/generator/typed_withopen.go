package generator

import (
	"fmt"
	"strings"

	"google.golang.org/protobuf/compiler/protogen"
)

// ListWithOpen and CountWithOpen: one row per object, whether or not it has a
// version in effect.
//
// List reads the current tables, so an object whose first version is still
// being decided on is not in it — there is no current row yet. That is right
// for "what is in effect" and wrong for a screen that has to show work in
// progress, which is most screens. GetWithOpen answers it for one object;
// these two answer it for a page.
//
// The values shown come from the current tables when a version is in effect,
// and from the object's pending history row when none is: its open proposal
// (DRAFT, IN_APPROVAL or APPROVED — at most one, which <history>_one_open
// enforces), or, for an object that never had a version in effect, its latest
// REJECTED proposal. Each row also carries the current version and the pending
// version's number, status, actions and remark, all of which may be absent.
//
// Which statuses a caller wants to see is a filter they pass, not a decision
// taken here: a screen hiding drafts, or showing only what is under review,
// sets Filter.OpenStatus.
//
// # Reading two sources without reading all of both
//
// The read has two sources — the current tables and the pending history rows —
// and the shape it is assembled in is what keeps it off the rows a page cannot
// contain:
//
//   - candidates is a UNION of two narrowed reads, not of two whole tables.
//     The filter is pushed into both: the current side narrows on the current
//     table's own indexed columns, the pending side on the same columns of the
//     history row. Either side alone is an index lookup.
//
//   - both sides look only at the statuses a proposal can be waiting in, which
//     <history>_pending_idx is partial on, so neither touches an EFFECTIVE or
//     SUPERSEDED row — and those are all but a handful of the history table.
//
//   - where a page has a limit and does not narrow on the shown proposal's
//     status, each side is ordered and cut to the rows the page could contain
//     before the two are merged. A first page is then two short indexed reads
//     and a merge of them, rather than one sort over every object.
//
// The fallback is the same statement with those cuts left out. It is correct
// either way: the merge only ever drops rows that sort after the page.

// typedWithOpenParts are the pieces of a with-open statement. ListWithOpen and
// CountWithOpen assemble them with their filter's conditions, their order and
// their limit in between, which is why they are pieces and not one string: the
// conditions have to land inside the two reads that produce the candidates,
// and the limits between each read's ORDER BY and the UNION.
//
// Every piece ends in a newline and every WHERE it opens is `WHERE true`, so
// the pieces concatenate in any combination and a condition written between
// two of them is always an AND on a line of its own.
type typedWithOpenParts struct {
	// Current opens the statement and the current side, up to its WHERE.
	Current string
	// CurrentPending is Current with the current side restricted to the
	// objects that have a pending row at all — the superset of what an
	// OpenStatus filter can match, and small enough to be worth joining
	// against.
	CurrentPending string
	// PendingHead opens the pending side, up to the WHERE of the read that
	// picks one history row per object.
	PendingHead string
	// PendingMid closes that read and opens the WHERE over the rows it picked.
	PendingMid string
	// PendingTail closes the candidates.
	PendingTail string
	// Body is the values of one page, as a subquery whose columns the filter
	// and the order can name, up to its WHERE.
	Body string
	// CountBody is the same subquery, counted.
	CountBody string
}

// typedWithOpenBuild assembles the parts into one statement, with no
// conditions and no limits on either side: the general form, which is what
// sqlc type-checks and what a read without a limit sends.
func typedWithOpenBuild(p typedWithOpenParts, body string, tail ...string) string {
	return p.Current + p.PendingHead + p.PendingMid + p.PendingTail + body +
		strings.Join(tail, "")
}

// typedWithOpenSQL builds the parts for one entity.
func typedWithOpenSQL(msg *protogen.Message, n typedNames) typedWithOpenParts {
	return typedWithOpenParts{
		Current:        typedWithOpenCurrentSide(n, false),
		CurrentPending: typedWithOpenCurrentSide(n, true),
		PendingHead:    typedWithOpenPendingHead(msg, n),
		PendingMid:     typedWithOpenPendingMid(n),
		PendingTail:    typedWithOpenPendingTail(n),
		Body:           typedWithOpenBody(msg, n),
		CountBody:      typedWithOpenCountBody(msg, n),
	}
}

// typedWithOpenCurrentSide opens the statement with the first of the two reads
// that make up the candidates: the objects that have a version in effect.
//
// restricted adds the join that keeps it to the objects with a pending row.
// That is only worth doing for a read that narrows on the shown proposal's
// status, where every answer has one: the join's inner side is the whole
// pending set, which is small, and reading it from the partial index is why
// the four statuses are written out rather than bound.
func typedWithOpenCurrentSide(n typedNames, restricted bool) string {
	w := &sqlWriter{}
	w.P("WITH candidates AS (")
	w.P("  -- The objects with a version in effect. The filter is applied here,")
	w.P("  -- against the indexed columns of the current table", plural(n.Kind.hasPrivate()), ", so this side of")
	w.P("  -- the union is an index read and not a scan. Each side is parenthesised")
	w.P("  -- because each one carries its own ORDER BY and LIMIT when the page has")
	w.P("  -- a limit to cut them to.")
	w.P("  (")
	w.P("  SELECT s.", n.PKCol, " AS ", n.PKCol)
	w.P("    FROM ", n.Table, " s")
	if n.Kind.hasPrivate() {
		w.P("    LEFT JOIN ", n.Private, " p ON p.", n.PKCol, " = s.", n.PKCol)
	}
	if restricted {
		w.P("    JOIN (")
		w.P("      SELECT DISTINCT ", n.PKCol, " FROM ", n.History)
		w.P("       WHERE status IN (", sqlList(typedPendingStatuses), ")")
		w.P("    ) hp ON hp.", n.PKCol, " = s.", n.PKCol)
	}
	w.P("   WHERE true")
	return w.String() + "\n"
}

// typedWithOpenPendingHead opens the second read: the objects that have never
// had a version in effect, each with the one history row to show it by.
//
// The status list is the partial index's own predicate, so the read never
// looks at an EFFECTIVE or SUPERSEDED row, and the ORDER BY is the index's
// column list, so picking one row per object is a scan of it rather than a
// sort.
//
// It selects the primary key and the filterable columns and nothing else. A
// history row is wide — every column of both tiers, the decision trail, the
// snapshot of a whole object — and this read sorts one row per proposal and
// then narrows and orders them. The columns it needs for that are the ones a
// caller can filter or order by; the values the page shows are read once the
// page is known, from the row the body picks up.
func typedWithOpenPendingHead(msg *protogen.Message, n typedNames) string {
	cols := []string{"h." + n.PKCol}
	for _, f := range typedFilterFields(msg) {
		if f == typedPKField(msg) {
			continue
		}
		cols = append(cols, "h."+string(f.Desc.Name()))
	}

	w := &sqlWriter{}
	w.P("  )")
	// UNION ALL rather than UNION: the second side requires the object to have
	// no current row, so no object can be on both and there is nothing to
	// deduplicate. The with-open read budget test checks that, by refusing a
	// page that holds an object twice.
	w.P("  UNION ALL")
	w.P("  -- The objects that have never had a version in effect: the proposal")
	w.P("  -- waiting on each, or the last one rejected on it. The filter is")
	w.P("  -- applied twice — once on the history rows, where an index can answer")
	w.P("  -- it, and once on the row this picked, which is the one whose values")
	w.P("  -- are shown.")
	w.P("  (")
	w.P("  SELECT o.", n.PKCol, " AS ", n.PKCol)
	w.P("    FROM (")
	w.P("      SELECT DISTINCT ON (h.", n.PKCol, ") ", strings.Join(cols, ", "))
	w.P("        FROM ", n.History, " h")
	w.P("       WHERE h.status IN (", sqlList(typedPendingStatuses), ")")
	return w.String() + "\n"
}

// typedWithOpenPendingMid closes the picking read and opens the one over its
// result, which is where this side's objects are reduced to the ones that have
// never had a version in effect.
//
// That test is here rather than inside the pick, and it is a LATERAL rather
// than a NOT EXISTS, for the same reason: both of the other shapes ask whether
// one set of rows is in another, and Postgres answers that by hashing the
// whole current table — one scan of every object, which is the thing this
// statement exists to avoid. A LATERAL asks the question the other way round,
// once per row, and the pick above has already reduced the rows to one per
// object: a page costs as many primary-key lookups as there are proposals
// waiting, and nothing at all per object in effect.
//
// It means the same thing either way: this side of the union is the objects
// with no current row. The rule that a rejected proposal is only shown while
// there is none belongs to the body, which is where an object that has both is
// decided.
func typedWithOpenPendingMid(n typedNames) string {
	w := &sqlWriter{}
	w.P("       ORDER BY h.", n.PKCol, ", (h.status = 'REJECTED'), h.version DESC")
	w.P("    ) o")
	w.P("    LEFT JOIN LATERAL (")
	w.P("      SELECT 1 AS in_effect FROM ", n.Table, " c")
	w.P("       WHERE c.", n.PKCol, " = o.", n.PKCol, " LIMIT 1")
	w.P("    ) cur ON true")
	w.P("   WHERE cur.in_effect IS NULL")
	return w.String() + "\n"
}

// typedWithOpenPendingTail closes the candidates.
func typedWithOpenPendingTail(n typedNames) string {
	w := &sqlWriter{}
	w.P("  )")
	w.P(")")
	return w.String() + "\n"
}

// typedWithOpenBody is the page itself: one row per candidate, each value
// taken from the current tables or from the pending history row.
//
// The computed values are wrapped in a subquery because a WHERE cannot name a
// column the same statement is computing. The outer query selects them by
// name under the alias v, which is what the filter and the order qualify with.
func typedWithOpenBody(msg *protogen.Message, n typedNames) string {
	w := &sqlWriter{}
	w.P("SELECT ", typedColumnList(typedWithOpenOuterColumns(msg, n)))
	w.P("  FROM (")
	for _, line := range strings.Split(typedWithOpenInner(msg, n), "\n") {
		w.P("  ", line)
	}
	w.P("  ) v")
	w.P(" WHERE true")
	return w.String() + "\n"
}

// typedWithOpenCountBody counts the same rows, through the same subquery, so a
// page and its total cannot disagree about which objects exist.
func typedWithOpenCountBody(msg *protogen.Message, n typedNames) string {
	w := &sqlWriter{}
	w.P("SELECT COUNT(*)")
	w.P("  FROM (")
	for _, line := range strings.Split(typedWithOpenInner(msg, n), "\n") {
		w.P("  ", line)
	}
	w.P("  ) v")
	w.P(" WHERE true")
	return w.String() + "\n"
}

// typedWithOpenInner is the subquery: one row per candidate object.
//
// The proposal to show with an object is looked up per object, in a LATERAL,
// rather than computed for every object in the table and joined on: the
// candidates are already a page, so this is one index lookup each. The ORDER
// BY inside it is the pending index's column list, so the lookup is a scan of
// that index stopping at the first row — the open proposal where there is one,
// and otherwise the latest rejected one.
//
// A rejected proposal is only shown while the object has no current row,
// because a rejection after a version took effect changed nothing. That is the
// condition on s, which is why the current table is joined before this one.
func typedWithOpenInner(msg *protogen.Message, n typedNames) string {
	w := &sqlWriter{}
	w.P("SELECT ", typedColumnList(typedWithOpenInnerColumns(msg, n)))
	w.P("  FROM candidates k")
	w.P("  LEFT JOIN ", n.Table, " s ON s.", n.PKCol, " = k.", n.PKCol)
	if n.Kind.hasPrivate() {
		w.P("  LEFT JOIN ", n.Private, " p ON p.", n.PKCol, " = k.", n.PKCol)
	}
	w.P("  LEFT JOIN LATERAL (")
	w.P("    SELECT h.* FROM ", n.History, " h")
	w.P("     WHERE h.", n.PKCol, " = k.", n.PKCol)
	w.P("       AND h.status IN (", sqlList(typedPendingStatuses), ")")
	w.P("       AND (h.status <> 'REJECTED' OR s.", n.PKCol, " IS NULL)")
	w.P("     ORDER BY (h.status = 'REJECTED'), h.version DESC")
	w.P("     LIMIT 1")
	w.P("  ) h ON true")
	return strings.TrimRight(w.String(), "\n")
}

// typedWithOpenValueColumns names the value columns of a with-open row, in
// proto declaration order: the primary key and then every snapshot field.
func typedWithOpenValueColumns(msg *protogen.Message) []string {
	out := []string{string(typedPKField(msg).Desc.Name())}
	for _, f := range typedSnapshotFields(msg) {
		out = append(out, string(f.Desc.Name()))
	}
	return out
}

// typedWithOpenBookkeeping names the columns after the values: which version
// is in effect, and the pending proposal's own.
var typedWithOpenBookkeeping = []string{
	"version", "open_version", "open_status", "open_actions", "open_remark",
}

// typedWithOpenInnerColumns is the subquery's select list: each value picked
// from the current tables or from the pending history row, then the
// bookkeeping.
func typedWithOpenInnerColumns(msg *protogen.Message, n typedNames) []string {
	// The current row's own presence decides where the values come from, and
	// it is read from the shared table whichever tier a column is on: a
	// private row may be missing where the shared one is not, and that means
	// "this organisation holds no private data", not "fall back to history".
	inEffect := fmt.Sprintf("s.%s IS NULL", n.PKCol)

	out := []string{fmt.Sprintf("k.%s AS %s", n.PKCol, n.PKCol)}
	for _, f := range typedSnapshotFields(msg) {
		col := string(f.Desc.Name())
		cur := "s." + col
		if typedIsPrivateField(n.Kind, f) {
			cur = "p." + col
		}
		expr := fmt.Sprintf("CASE WHEN %s THEN h.%s ELSE %s END", inEffect, col, cur)
		if typedHasSQLTypeOverride(f) {
			// Both arms are the same column of two tables, so the CASE has
			// the declared type; the cast is the one typedSelectExpr applies
			// everywhere else, so a value comes back as the proto type.
			expr = fmt.Sprintf("(%s)::%s", expr, strings.ToLower(typedBaseSQLType(f)))
		}
		out = append(out, fmt.Sprintf("%s AS %s", expr, col))
	}
	return append(out,
		"s.version AS version",
		"h.version AS open_version",
		"h.status AS open_status",
		"h.actions AS open_actions",
		"h.remark AS open_remark")
}

// typedWithOpenOuterColumns selects the subquery's columns by name, so the
// result's column names are the table's own and sqlc derives a row struct
// from it the same way it does for a plain read.
func typedWithOpenOuterColumns(msg *protogen.Message, n typedNames) []string {
	var out []string
	for _, c := range append(typedWithOpenValueColumns(msg), typedWithOpenBookkeeping...) {
		out = append(out, "v."+c)
	}
	return out
}

// buildTypedWithOpenQueries adds the two statements to the set, in the general
// form: no conditions, and no limit on either side of the union. That is the
// statement sqlc type-checks, and the one a read without a limit sends.
func buildTypedWithOpenQueries(msg *protogen.Message, n typedNames, q *typedQueries) {
	p := typedWithOpenSQL(msg, n)

	q.WithOpenList = typedQuery{
		Name: "List" + n.Model + "sWithOpen",
		Kind: "many",
		Doc: []string{
			"One page of " + n.Model + " objects, in effect or not: the values of the",
			"version in effect where there is one, and of the object's open proposal —",
			"or its latest rejected one, for an object that never had a version in",
			"effect — where there is not. One row per object either way, carrying both",
			"version numbers and the proposal's status, actions and remark.",
			"",
			"Repo.ListWithOpen builds on these pieces rather than sending this exact",
			"statement: it puts its filter's conditions inside both of the reads the",
			"candidates are made of, and, where the page has a limit to cut at, an",
			"ORDER BY and a LIMIT on each of them — so a first page is two short",
			"indexed reads merged instead of one sort over every object.",
		},
		SQL: typedWithOpenBuild(p, p.Body,
			"   ORDER BY v."+n.PKCol+"\n", " LIMIT $1 OFFSET $2;"),
	}

	q.WithOpenCount = typedQuery{
		Name: "Count" + n.Model + "sWithOpen",
		Kind: "one",
		Doc: []string{
			"How many " + n.Model + " objects a ListWithOpen with the same filter would",
			"return. It counts through the same subquery, so a page and its total",
			"cannot disagree about which objects exist.",
		},
		SQL: typedWithOpenBuild(p, p.CountBody, ";"),
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Repo
// ─────────────────────────────────────────────────────────────────────────────

// generateTypedWithOpenSQL emits the statement pieces as Go constants.
func generateTypedWithOpenSQL(g *protogen.GeneratedFile, msg *protogen.Message, n typedNames) {
	lower := lowerFirst(n.Model)
	p := typedWithOpenSQL(msg, n)

	g.P("  // The pieces ListWithOpen and CountWithOpen assemble. Each read's")
	g.P("  // conditions land inside it, and the limit that cuts it to the rows a")
	g.P("  // page could contain lands between its ORDER BY and the UNION — so the")
	g.P("  // statement is built from parts rather than appended to.")
	for _, part := range []struct {
		name, sql string
	}{
		{"WithOpenCurrentSQL", p.Current},
		{"WithOpenCurrentPendingSQL", p.CurrentPending},
		{"WithOpenPendingHeadSQL", p.PendingHead},
		{"WithOpenPendingMidSQL", p.PendingMid},
		{"WithOpenPendingTailSQL", p.PendingTail},
		{"WithOpenBodySQL", p.Body},
		{"CountWithOpenBodySQL", p.CountBody},
	} {
		g.P("  ", lower, part.name, " = ", goStringLit(part.sql))
	}
}

// generateTypedWithOpen emits the row type, its scanner and the two methods.
func generateTypedWithOpen(g *protogen.GeneratedFile, msg *protogen.Message, n typedNames, pk *protogen.Field) {
	model := n.Model
	lower := lowerFirst(model)

	// ── Row type ────────────────────────────────────────────────────────────
	g.P("// ", model, "Listed is one ", model, " as ListWithOpen shows it: the values of")
	g.P("// the version in effect, or of the proposal that is waiting where there is no")
	g.P("// version in effect yet.")
	g.P("//")
	g.P("// Which of the two it is, is what the two version numbers say. Version is set")
	g.P("// when a version is in effect and OpenVersion when a proposal is waiting;")
	g.P("// both are set for an object with a pending change, and the values shown are")
	g.P("// then the ones in effect rather than the proposed ones.")
	g.P("type ", model, "Listed struct {")
	g.P("  // ", model, " holds the values shown.")
	g.P("  ", model, " *", model)
	g.P("  // Version is the version in effect, nil for an object that has none.")
	g.P("  Version *int32")
	g.P("  // OpenVersion is the proposal shown with the object: its open one, or the")
	g.P("  // latest rejected one where the object never had a version in effect. Nil")
	g.P("  // when there is neither.")
	g.P("  OpenVersion *int32")
	g.P("  // OpenStatus is that proposal's status, empty when there is no proposal.")
	g.P("  OpenStatus sdm.ProposalStatus")
	g.P("  // OpenActions is its decision trail, and OpenRemark the note it carries.")
	g.P("  OpenActions []sdm.Action")
	g.P("  OpenRemark  *string")
	g.P("}")
	g.P()

	// ── Scanner ─────────────────────────────────────────────────────────────
	g.P("// ", lower, "ListedRow is one with-open row as it is scanned. Every column is")
	g.P("// nullable: the values come from whichever side of the read has them, and both")
	g.P("// sides are optional.")
	g.P("type ", lower, "ListedRow struct {")
	g.P("  ", typedRawFieldName(pk), " ", typedRawGoType(pk))
	for _, f := range typedSnapshotFields(msg) {
		g.P("  ", typedRawFieldName(f), " ", typedRawGoType(f))
	}
	g.P("  version     *int32")
	g.P("  openVersion *int32")
	g.P("  openStatus  *string")
	g.P("  openActions []byte")
	g.P("  openRemark  *string")
	g.P("}")
	g.P()
	g.P("// dests returns the scan destinations of ", lower, "WithOpenBodySQL's")
	g.P("// columns, in order.")
	g.P("func (r *", lower, "ListedRow) dests() []any {")
	g.P("  return []any{")
	g.P("    &r.", typedRawFieldName(pk), ",")
	for _, f := range typedSnapshotFields(msg) {
		g.P("    &r.", typedRawFieldName(f), ",")
	}
	g.P("    &r.version, &r.openVersion, &r.openStatus, &r.openActions, &r.openRemark,")
	g.P("  }")
	g.P("}")
	g.P()
	g.P("// listed rebuilds the ", model, " and its two version numbers.")
	g.P("func (r *", lower, "ListedRow) listed() (*", model, "Listed, error) {")
	g.P("  m := &", model, "{}")
	typedAssign(g, pk, "r", "m")
	for _, f := range typedSnapshotFields(msg) {
		typedAssign(g, f, "r", "m")
	}
	g.P("  actions, err := sdmTypedActions(r.openActions)")
	g.P("  if err != nil { return nil, err }")
	g.P("  status := sdm.ProposalStatus(\"\")")
	g.P("  if r.openStatus != nil { status = sdm.ProposalStatus(*r.openStatus) }")
	g.P("  return &", model, "Listed{")
	g.P("    ", model, ": m,")
	g.P("    Version:     r.version,")
	g.P("    OpenVersion: r.openVersion,")
	g.P("    OpenStatus:  status,")
	g.P("    OpenActions: actions,")
	g.P("    OpenRemark:  r.openRemark,")
	g.P("  }, nil")
	g.P("}")
	g.P()

	// ── Assembly ────────────────────────────────────────────────────────────
	g.P("// ", lower, "WithOpenCandidates writes the two reads a with-open reader takes")
	g.P("// its objects from and returns the values to bind. side is how many rows each")
	g.P("// read may return; 0 leaves both uncut, which is what a read without a limit")
	g.P("// and a read narrowing on the shown proposal's status both need.")
	g.P("func ", lower, "WithOpenCandidates(b *strings.Builder, filter ", model, "Filter, order ", model, "Order, side int32) []any {")
	g.P("  var args []any")
	g.P("  // A read that narrows on the shown proposal's status is answered only by")
	g.P("  // objects that have a proposal, so the current side is joined against")
	g.P("  // them rather than read whole. It cannot be cut to a page, though: the")
	g.P("  // status is not on the current row, so which of these objects the filter")
	g.P("  // keeps is not known until the pending rows are joined on.")
	g.P("  if len(filter.OpenStatus) > 0 {")
	g.P("    b.WriteString(", lower, "WithOpenCurrentPendingSQL)")
	g.P("  } else {")
	g.P("    b.WriteString(", lower, "WithOpenCurrentSQL)")
	g.P("  }")
	g.P("  args = filter.withOpenConditions(b, args, ", lower, "CurrentColumn)")
	g.P("  if side > 0 {")
	g.P("    ", lower, "WithOpenCut(b, order, order.By.column(), \"s.", n.PKCol, "\")")
	g.P("    args = append(args, side)")
	g.P("    fmt.Fprintf(b, \" LIMIT $%d\\n\", len(args))")
	g.P("  }")
	g.P()
	g.P("  b.WriteString(", lower, "WithOpenPendingHeadSQL)")
	g.P("  // On the history rows, where an index answers it. This can pick a")
	g.P("  // different row than the unfiltered read would — a rejected proposal")
	g.P("  // matching the filter where the open one does not — which is why the")
	g.P("  // same conditions are applied again below, to the row it picked.")
	g.P("  args = filter.withOpenConditions(b, args, ", lower, "HistoryColumn)")
	g.P("  b.WriteString(", lower, "WithOpenPendingMidSQL)")
	g.P("  args = filter.withOpenConditions(b, args, ", lower, "PendingColumn)")
	g.P("  if side > 0 {")
	g.P("    ", lower, "WithOpenCut(b, order, order.By.pendingColumn(), \"o.", n.PKCol, "\")")
	g.P("    args = append(args, side)")
	g.P("    fmt.Fprintf(b, \" LIMIT $%d\\n\", len(args))")
	g.P("  }")
	g.P("  b.WriteString(", lower, "WithOpenPendingTailSQL)")
	g.P("  return args")
	g.P("}")
	g.P()
	g.P("// ", lower, "WithOpenCut writes one side's ORDER BY. The primary key breaks a")
	g.P("// tie, in the same direction, so that the two sides and the merge over them")
	g.P("// agree on the order completely: without it, rows with equal sort keys could")
	g.P("// be cut from one side and kept by the merge, and a full page would come back")
	g.P("// short.")
	g.P("func ", lower, "WithOpenCut(b *strings.Builder, order ", model, "Order, col, pk string) {")
	g.P("  dir := \"\"")
	g.P("  if order.Desc { dir = \" DESC\" }")
	g.P("  b.WriteString(\"   ORDER BY \")")
	g.P("  b.WriteString(col)")
	g.P("  b.WriteString(dir)")
	g.P("  if col != pk {")
	g.P("    b.WriteString(\", \")")
	g.P("    b.WriteString(pk)")
	g.P("    b.WriteString(dir)")
	g.P("  }")
	g.P("}")
	g.P()

	// ── Methods ─────────────────────────────────────────────────────────────
	g.P("// ListWithOpen reads one page of ", model, " objects whether or not they have a")
	g.P("// version in effect — which List cannot do, because it reads the current")
	g.P("// table", plural(n.Kind.hasPrivate()), " and an object whose first proposal is still open has no row")
	g.P("// there yet.")
	g.P("//")
	g.P("// The values shown are the ones in effect where a version is, and the open")
	g.P("// proposal's where none is; for an object that never had a version in effect")
	g.P("// and has no open proposal, its latest rejected proposal's. The filter and")
	g.P("// the order apply to the values as shown, so a page reads the same way")
	g.P("// whichever table a given row's values came from.")
	g.P("//")
	g.P("// ", model, "Filter.OpenStatus narrows on the proposal's status, which is how a")
	g.P("// caller decides what to show: leaving it empty shows everything, and naming")
	g.P("// statuses hides the objects whose shown proposal is not one of them.")
	g.P("//")
	g.P("// A page with a limit that does not narrow on the status is read as two")
	g.P("// indexed, ordered, limited reads merged — the objects in effect and the")
	g.P("// objects that have never been — so its cost follows the size of the page and")
	g.P("// not the size of the table.")
	g.P("func (r *", model, "Repo) ListWithOpen(ctx context.Context, filter ", model, "Filter, order ", model, "Order, page sdm.Page) ([]", model, "Listed, error) {")
	g.P("  var b strings.Builder")
	g.P("  // Each side has to carry the rows this page skips as well as the ones it")
	g.P("  // shows: the merge cannot know which are which until it has both.")
	g.P("  side := int32(0)")
	g.P("  if page.Limit > 0 { side = page.Limit + page.Offset }")
	g.P("  args := ", lower, "WithOpenCandidates(&b, filter, order, side)")
	g.P("  b.WriteString(", lower, "WithOpenBodySQL)")
	g.P("  args = filter.openConditions(&b, args)")
	g.P("  ", lower, "WithOpenCut(&b, order, order.By.openColumn(), \"v.", n.PKCol, "\")")
	g.P("  if page.Limit > 0 {")
	g.P("    args = append(args, page.Limit)")
	g.P("    fmt.Fprintf(&b, \"\\n LIMIT $%d\", len(args))")
	g.P("  }")
	g.P("  if page.Offset > 0 {")
	g.P("    args = append(args, page.Offset)")
	g.P("    fmt.Fprintf(&b, \" OFFSET $%d\", len(args))")
	g.P("  }")
	g.P("  rows, err := r.db.Query(ctx, b.String(), args...)")
	g.P("  if err != nil { return nil, err }")
	g.P("  defer rows.Close()")
	g.P("  out := []", model, "Listed{}")
	g.P("  for rows.Next() {")
	g.P("    var raw ", lower, "ListedRow")
	g.P("    if err := rows.Scan(raw.dests()...); err != nil { return nil, err }")
	g.P("    one, err := raw.listed()")
	g.P("    if err != nil { return nil, err }")
	g.P("    out = append(out, *one)")
	g.P("  }")
	g.P("  return out, rows.Err()")
	g.P("}")
	g.P()
	g.P("// CountWithOpen is how many ", model, " objects a ListWithOpen with the same")
	g.P("// filter would return, ignoring the page.")
	g.P("//")
	g.P("// It cuts neither side — a count is over all of them — but the filter still")
	g.P("// narrows both, so counting a narrowed set costs what reading it costs.")
	g.P("func (r *", model, "Repo) CountWithOpen(ctx context.Context, filter ", model, "Filter) (int64, error) {")
	g.P("  var b strings.Builder")
	g.P("  args := ", lower, "WithOpenCandidates(&b, filter, ", model, "Order{}, 0)")
	g.P("  b.WriteString(", lower, "CountWithOpenBodySQL)")
	g.P("  args = filter.openConditions(&b, args)")
	g.P("  var total int64")
	g.P("  if err := r.db.QueryRow(ctx, b.String(), args...).Scan(&total); err != nil { return 0, err }")
	g.P("  return total, nil")
	g.P("}")
	g.P()
}
