package generator

import (
	"fmt"
	"strings"

	"google.golang.org/protobuf/compiler/protogen"
)

// ListWithOpen and CountWithOpen: one row per object, whether or not it has a
// version in effect.
//
// List reads the current table, so an object whose first version is still
// going through its workflow is not in it — there is no current row yet. That
// is right for "what is in effect" and wrong for a screen that has to show
// work in progress, which is most screens. GetWithOpen answers it for one
// object; these two answer it for a page.
//
// The values shown come from the current row where a version is in effect, and
// from the open draft where none is. Each row also carries the version in
// effect and the draft's number, decision trail and remark, all of which may
// be absent.
//
// A version that was rejected is not shown. It is kept in the history — a
// change that was proposed and refused is part of the record — but it is not
// an open draft and there is nothing in progress about it. An object whose
// only version was rejected therefore appears in neither read, which is the
// same thing as saying it has nothing in effect and nothing under way.
//
// # Reading two sources without reading all of both
//
// The read has two sources — the current table and the open drafts — and the
// shape it is assembled in is what keeps it off the rows a page cannot
// contain:
//
//   - candidates is a UNION ALL of two narrowed reads, not of two whole
//     tables. The filter is pushed into both: the current side narrows on the
//     current table's own indexed columns, the draft side on the same columns
//     of the draft. Either side alone is an index read.
//
//   - the draft side reads only DRAFT rows, which <history>_one_open is
//     partial on, so it never touches a version whose workflow is over — and
//     those are all but a handful of the history table.
//
//   - where a page has a limit and does not narrow on whether there is a
//     draft, each side is ordered and cut to the rows the page could contain
//     before the two are merged. A first page is then two short indexed reads
//     and a merge of them, rather than one sort over every object.
//
// That one draft per object is unique — <history>_one_open enforces it — is
// what makes the draft side a plain join and a plain filter. There is no
// choosing between candidate rows, so no row can be picked by a filter that
// the unfiltered read would not have picked.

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
	// CurrentDrafted is Current with the current side restricted to the
	// objects that have an open draft — what a read showing only work in
	// progress is answered from, and small enough to be worth joining
	// against.
	CurrentDrafted string
	// DraftHead opens the draft side, up to its WHERE.
	DraftHead string
	// DraftTail closes the candidates.
	DraftTail string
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
	return p.Current + p.DraftHead + p.DraftTail + body + strings.Join(tail, "")
}

// typedWithOpenSQL builds the parts for one entity.
func typedWithOpenSQL(msg *protogen.Message, n typedNames) typedWithOpenParts {
	return typedWithOpenParts{
		Current:        typedWithOpenCurrentSide(n, false),
		CurrentDrafted: typedWithOpenCurrentSide(n, true),
		DraftHead:      typedWithOpenDraftHead(msg, n),
		DraftTail:      typedWithOpenDraftTail(),
		Body:           typedWithOpenBody(msg, n),
		CountBody:      typedWithOpenCountBody(msg, n),
	}
}

// typedWithOpenCurrentSide opens the statement with the first of the two reads
// that make up the candidates: the objects that have a version in effect.
//
// drafted adds the join that keeps it to the objects with an open draft. That
// is only worth doing for a read showing nothing else, where every answer has
// one: the join's inner side is every draft there is, which is small.
func typedWithOpenCurrentSide(n typedNames, drafted bool) string {
	w := &sqlWriter{}
	w.P("WITH candidates AS (")
	w.P("  -- The objects with a version in effect. The filter is applied here,")
	w.P("  -- against the current table's own indexed columns, so this side of the")
	w.P("  -- union is an index read and not a scan. Each side is parenthesised")
	w.P("  -- because each one carries its own ORDER BY and LIMIT when the page has")
	w.P("  -- a limit to cut them to.")
	w.P("  (")
	w.P("  SELECT s.", n.PKCol, " AS ", n.PKCol)
	w.P("    FROM ", n.Table, " s")
	if drafted {
		w.P("    JOIN ", n.History, " d")
		w.P("      ON d.", n.PKCol, " = s.", n.PKCol, " AND d.version_status = 'DRAFT'")
	}
	w.P("   WHERE true")
	return w.String() + "\n"
}

// typedWithOpenDraftHead opens the second read: the objects that have never
// had a version in effect, each shown by the draft that is still going through
// its workflow.
//
// The status is written out rather than bound, so <history>_one_open answers
// the read: a unique partial index on exactly these rows.
//
// The test for "has no current row" is a LATERAL rather than a NOT EXISTS,
// because both of the other shapes ask whether one set of rows is in another
// and Postgres answers that by hashing the whole current table — one scan of
// every object, which is the thing this statement exists to avoid. A LATERAL
// asks the question once per draft instead, so a page costs as many
// primary-key lookups as there are drafts, and nothing per object in effect.
func typedWithOpenDraftHead(msg *protogen.Message, n typedNames) string {
	w := &sqlWriter{}
	w.P("  )")
	// UNION ALL rather than UNION: the second side requires the object to have
	// no current row, so no object can be on both and there is nothing to
	// deduplicate. The with-open read budget test checks that, by refusing a
	// page that holds an object twice.
	w.P("  UNION ALL")
	w.P("  -- The objects that have never had a version in effect, shown by the")
	w.P("  -- draft that is still going through its workflow. One draft per object,")
	w.P("  -- so the filter here needs no more care than the filter above: there is")
	w.P("  -- nothing to choose between.")
	w.P("  (")
	w.P("  SELECT d.", n.PKCol, " AS ", n.PKCol)
	w.P("    FROM ", n.History, " d")
	w.P("    LEFT JOIN LATERAL (")
	w.P("      SELECT 1 AS in_effect FROM ", n.Table, " c")
	w.P("       WHERE c.", n.PKCol, " = d.", n.PKCol, " LIMIT 1")
	w.P("    ) cur ON true")
	w.P("   WHERE d.version_status = 'DRAFT'")
	w.P("     AND cur.in_effect IS NULL")
	return w.String() + "\n"
}

// typedWithOpenDraftTail closes the candidates.
func typedWithOpenDraftTail() string {
	w := &sqlWriter{}
	w.P("  )")
	w.P(")")
	return w.String() + "\n"
}

// typedWithOpenBody is the page itself: one row per candidate, each value
// taken from the current row or from the open draft.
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
// The draft is joined on by status alone, with no ordering and no lateral:
// <history>_one_open makes it unique per object, so this join matches at most
// one row.
func typedWithOpenInner(msg *protogen.Message, n typedNames) string {
	w := &sqlWriter{}
	w.P("SELECT ", typedColumnList(typedWithOpenInnerColumns(msg, n)))
	w.P("  FROM candidates k")
	w.P("  LEFT JOIN ", n.Table, " s ON s.", n.PKCol, " = k.", n.PKCol)
	w.P("  LEFT JOIN ", n.History, " h")
	w.P("         ON h.", n.PKCol, " = k.", n.PKCol, " AND h.version_status = 'DRAFT'")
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
// is in effect, and the open draft's own.
var typedWithOpenBookkeeping = []string{
	"version", "open_version", "open_actions", "open_remark",
}

// typedWithOpenInnerColumns is the subquery's select list: each value picked
// from the current row or from the open draft, then the bookkeeping.
func typedWithOpenInnerColumns(msg *protogen.Message, n typedNames) []string {
	// The current row's own presence decides where the values come from. A
	// CASE and not a COALESCE: a column may legitimately be NULL in the row
	// that is in effect, and falling through to the draft there would show a
	// value nobody has agreed to.
	inEffect := fmt.Sprintf("s.%s IS NULL", n.PKCol)

	out := []string{fmt.Sprintf("k.%s AS %s", n.PKCol, n.PKCol)}
	for _, f := range typedSnapshotFields(msg) {
		col := string(f.Desc.Name())
		expr := fmt.Sprintf("CASE WHEN %s THEN h.%s ELSE s.%s END", inEffect, col, col)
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
			"version in effect where there is one, and of the open draft where there is",
			"not. One row per object either way, carrying both version numbers and the",
			"draft's decision trail and remark.",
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
		{"WithOpenCurrentDraftedSQL", p.CurrentDrafted},
		{"WithOpenDraftHeadSQL", p.DraftHead},
		{"WithOpenDraftTailSQL", p.DraftTail},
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
	g.P("// the version in effect, or of the draft that is going through its workflow")
	g.P("// where there is no version in effect yet.")
	g.P("//")
	g.P("// Which of the two it is, is what the two version numbers say. Version is set")
	g.P("// when a version is in effect and OpenVersion when a draft is open; both are")
	g.P("// set for an object with a change under way, and the values shown are then")
	g.P("// the ones in effect rather than the proposed ones.")
	g.P("type ", model, "Listed struct {")
	g.P("  // ", model, " holds the values shown.")
	g.P("  ", model, " *", model)
	g.P("  // Version is the version in effect, nil for an object that has none.")
	g.P("  Version *int32")
	g.P("  // OpenVersion is the draft going through its workflow, nil where there is")
	g.P("  // none. A version that was rejected is not one: it is kept in the history")
	g.P("  // and nothing about it is open.")
	g.P("  OpenVersion *int32")
	g.P("  // OpenActions is the draft's decision trail, and OpenRemark the note it")
	g.P("  // carries. A decision's own note is on its action, not here.")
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
	g.P("    &r.version, &r.openVersion, &r.openActions, &r.openRemark,")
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
	g.P("  return &", model, "Listed{")
	g.P("    ", model, ": m,")
	g.P("    Version:     r.version,")
	g.P("    OpenVersion: r.openVersion,")
	g.P("    OpenActions: actions,")
	g.P("    OpenRemark:  r.openRemark,")
	g.P("  }, nil")
	g.P("}")
	g.P()

	// ── Assembly ────────────────────────────────────────────────────────────
	g.P("// ", lower, "WithOpenCandidates writes the two reads a with-open reader takes")
	g.P("// its objects from and returns the values to bind. side is how many rows each")
	g.P("// read may return; 0 leaves both uncut, which is what a read without a limit")
	g.P("// and a read narrowing on whether there is a draft both need.")
	g.P("func ", lower, "WithOpenCandidates(b *strings.Builder, filter ", model, "Filter, order ", model, "Order, side int32) []any {")
	g.P("  var args []any")
	g.P("  // A read showing only the objects with a draft is answered entirely by")
	g.P("  // objects that have one, so the current side is joined against the drafts")
	g.P("  // rather than read whole. It cannot be cut to a page, though: whether an")
	g.P("  // object has a draft is not on the current row, so which of these objects")
	g.P("  // the filter keeps is not known until the drafts are joined on.")
	g.P("  if filter.OpenDraft != nil && *filter.OpenDraft {")
	g.P("    b.WriteString(", lower, "WithOpenCurrentDraftedSQL)")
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
	g.P("  b.WriteString(", lower, "WithOpenDraftHeadSQL)")
	g.P("  args = filter.withOpenConditions(b, args, ", lower, "DraftColumn)")
	g.P("  if side > 0 {")
	g.P("    ", lower, "WithOpenCut(b, order, order.By.draftColumn(), \"d.", n.PKCol, "\")")
	g.P("    args = append(args, side)")
	g.P("    fmt.Fprintf(b, \" LIMIT $%d\\n\", len(args))")
	g.P("  }")
	g.P("  b.WriteString(", lower, "WithOpenDraftTailSQL)")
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
	g.P("// table and an object whose first version is still going through its workflow")
	g.P("// has no row there yet.")
	g.P("//")
	g.P("// The values shown are the ones in effect where a version is, and the open")
	g.P("// draft's where none is. An object whose only version was rejected is in")
	g.P("// neither: nothing is in effect and nothing is under way. The filter and the")
	g.P("// order apply to the values as shown, so a page reads the same way whichever")
	g.P("// side a given row's values came from.")
	g.P("//")
	g.P("// ", model, "Filter.OpenDraft narrows on whether there is a draft at all,")
	g.P("// which is how a caller shows only the work in progress, or only what is")
	g.P("// settled.")
	g.P("//")
	g.P("// A page with a limit that does not narrow on that is read as two indexed,")
	g.P("// ordered, limited reads merged — the objects in effect and the objects that")
	g.P("// have never been — so its cost follows the size of the page and the number")
	g.P("// of drafts, not the size of the table.")
	g.P("func (r *", model, "Repo) ListWithOpen(ctx context.Context, filter ", model, "Filter, order ", model, "Order, page sdm.Page) ([]", model, "Listed, error) {")
	g.P("  var b strings.Builder")
	g.P("  // Each side has to carry the rows this page skips as well as the ones it")
	g.P("  // shows: the merge cannot know which are which until it has both.")
	g.P("  side := int32(0)")
	g.P("  if page.Limit > 0 && filter.OpenDraft == nil { side = page.Limit + page.Offset }")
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
