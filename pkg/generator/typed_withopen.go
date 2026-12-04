package generator

import (
	"fmt"
	"strings"

	"google.golang.org/protobuf/compiler/protogen"
)

// The reads that answer about an object with nothing in effect.
//
// The current table holds one row per object that has a version in effect, so
// a read of it alone cannot see an object whose first version is still going
// through its workflow, nor one whose only version was refused. Both are
// things a screen has to show, so every list read here has two sources: the
// current table, and the one history row an object is shown by when it has
// nothing in effect.
//
// # The pending row
//
// That row is: **the draft if there is one, else the last version rejected on
// the object**. One definition, used by every read, and it decides what an
// object looks like when the current table has nothing for it:
//
//	a current row          → the values in effect, version_status EFFECTIVE
//	no current row, draft  → the draft's values, version_status DRAFT
//	no current row, refused→ the rejected version's values, status REJECTED
//
// A rejected version counts only while the object has nothing in effect. Once
// a version is in effect, a later version rejected on top of it is not shown:
// what the object is is the version in effect, and the refusal is in its
// history. `<history>_one_open` makes the draft unique, so the pick is
// unambiguous whenever a draft exists.
//
// # Which objects each read shows
//
// Both reads take the current rows and add objects that have none:
//
//	List / Count              the ones whose pending row is REJECTED — so an
//	                          object that never took effect is visible rather
//	                          than missing, labelled REJECTED
//	ListWithOpen / CountWithOpen  all of them, with the pending row's number,
//	                          status, trail and remark alongside
//
// `Filter.IncludeRejected = false` drops the rejected ones from either, which
// for List means the plain single-table read it was before.
//
// # Reading two sources without reading all of both
//
//   - the candidates are a `UNION ALL` of two narrowed reads, not of two whole
//     tables. The current side narrows on the current table's own indexed
//     columns; the pending side narrows the row it picked.
//
//   - the pending side looks only at DRAFT and REJECTED rows, which
//     `<history>_pending_idx` is partial on and ordered for, so the pick is a
//     scan of that index and never touches a version whose outcome is already
//     in the current table.
//
//   - where a page has a limit, each side is ordered and cut to the rows the
//     page could contain before the two are merged, with the primary key
//     breaking a tie on both sides and on the merge.
//
// The filter is applied to the row the pick returned, not to the rows it chose
// between. Narrowing first would be an index lookup rather than a scan, and it
// would be wrong: it could pick a rejection where the unfiltered read picks the
// draft, and then a page would hold a row that is not the one the object is
// shown by. So the pending side's cost follows the work in progress — drafts
// plus objects that were refused — and not the size of the table.

// typedCandidateParts are the pieces every two-source read shares: the two
// narrowed reads that say which objects a page is about. Only the body differs
// between List and ListWithOpen, because only what they return differs.
//
// Every piece ends in a newline and every WHERE it opens is already open, so
// the pieces concatenate in any combination and a condition written between
// two of them is always an AND on a line of its own.
type typedCandidateParts struct {
	// Current opens the statement and the current side, up to its WHERE.
	Current string
	// CurrentDrafted is Current with the current side restricted to the
	// objects that have a draft — what a read showing only work in progress
	// is answered from, and small enough to be worth joining against.
	CurrentDrafted string
	// Pending opens the pending side, up to its WHERE. The three variants are
	// the same read with the pick restricted to the statuses that reader
	// wants.
	Pending         string
	PendingDraft    string
	PendingRejected string
	// Tail closes the candidates.
	Tail string
}

// typedTwoSourceSQL builds the shared candidate pieces for one entity.
func typedTwoSourceSQL(msg *protogen.Message, n typedNames) typedCandidateParts {
	return typedCandidateParts{
		Current:         typedCandidateCurrent(n, false),
		CurrentDrafted:  typedCandidateCurrent(n, true),
		Pending:         typedCandidatePending(msg, n, ""),
		PendingDraft:    typedCandidatePending(msg, n, "DRAFT"),
		PendingRejected: typedCandidatePending(msg, n, "REJECTED"),
		Tail:            typedCandidateTail(),
	}
}

// typedCandidateCurrent opens the statement with the first of the two reads:
// the objects that have a version in effect.
//
// drafted adds the join that keeps it to the objects with a draft. That is
// only worth doing for a read showing nothing else, where every answer has
// one: the join's inner side is every draft there is, which is small.
func typedCandidateCurrent(n typedNames, drafted bool) string {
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

// typedCandidatePending opens the second read: the objects that have no
// version in effect, each shown by its pending row.
//
// only narrows which objects it is about, and it does so by narrowing the scan
// rather than the result — which is only sound because each variant's
// condition is equivalent to one on the row the pick returns:
//
//	""         every object with a pending row. The pick is the draft before a
//	           rejection, which is the definition.
//	"DRAFT"    the objects whose pending row is their draft. An object has at
//	           most one, so having a draft and being shown by it are the same
//	           thing.
//	"REJECTED" the objects whose pending row is a rejection — which is a
//	           rejection and no draft, so the draft is tested for here.
//
// Narrowing the scan matters: the rejected variant is what List adds to the
// current table, and it reads the rejections rather than every pending row.
//
// The tests for "has no current row" and "has no draft" are LATERALs rather
// than NOT EXISTS clauses, because both of the other shapes ask whether one
// set of rows is in another and Postgres answers that by hashing the whole
// current table — one scan of every object, which is the thing this statement
// exists to avoid. A LATERAL asks the question once per pending row instead.
func typedCandidatePending(msg *protogen.Message, n typedNames, only string) string {
	cols := []string{"h." + n.PKCol, "h.version_status"}
	for _, f := range typedFilterFields(msg) {
		if f == typedPKField(msg) {
			continue
		}
		cols = append(cols, "h."+string(f.Desc.Name()))
	}
	statuses := sqlList(typedPendingStatuses)
	order := "h." + n.PKCol + ", (h.version_status = 'REJECTED'), h.version DESC"
	if only != "" {
		statuses = "'" + only + "'"
		order = "h." + n.PKCol + ", h.version DESC"
	}

	w := &sqlWriter{}
	w.P("  )")
	// UNION ALL rather than UNION: the second side requires the object to have
	// no current row, so no object can be on both and there is nothing to
	// deduplicate. The read budget test checks that, by refusing a page that
	// holds an object twice.
	w.P("  UNION ALL")
	w.P("  -- The objects with nothing in effect, each shown by its pending row:")
	w.P("  -- its draft, or the last version rejected on it. The pick selects the")
	w.P("  -- primary key and the filterable columns and nothing else — a history")
	w.P("  -- row is wide, and the values a page shows are read once the page is")
	w.P("  -- known.")
	w.P("  (")
	w.P("  SELECT p.", n.PKCol, " AS ", n.PKCol)
	w.P("    FROM (")
	w.P("      SELECT DISTINCT ON (h.", n.PKCol, ") ", strings.Join(cols, ", "))
	w.P("        FROM ", n.History, " h")
	w.P("       WHERE h.version_status IN (", statuses, ")")
	w.P("       ORDER BY ", order)
	w.P("    ) p")
	w.P("    LEFT JOIN LATERAL (")
	w.P("      SELECT 1 AS in_effect FROM ", n.Table, " c")
	w.P("       WHERE c.", n.PKCol, " = p.", n.PKCol, " LIMIT 1")
	w.P("    ) cur ON true")
	if only == "REJECTED" {
		w.P("    LEFT JOIN LATERAL (")
		w.P("      SELECT 1 AS drafted FROM ", n.History, " d")
		w.P("       WHERE d.", n.PKCol, " = p.", n.PKCol, " AND d.version_status = 'DRAFT' LIMIT 1")
		w.P("    ) dr ON true")
	}
	w.P("   WHERE cur.in_effect IS NULL")
	if only == "REJECTED" {
		w.P("     AND dr.drafted IS NULL")
	}
	return w.String() + "\n"
}

// typedCandidateTail closes the candidates.
func typedCandidateTail() string {
	w := &sqlWriter{}
	w.P("  )")
	w.P(")")
	return w.String() + "\n"
}

// typedPendingLateral is the body's lookup of the pending row, per object.
//
// It is a LATERAL rather than a join against the pick above because the
// candidates are already a page: this is one index lookup each, and the ORDER
// BY is the pending index's column list, so the lookup stops at the first row.
//
// A rejected version is only shown while the object has nothing in effect,
// which is the condition on s — and the reason the current table is joined
// before this one.
func typedPendingLateral(n typedNames, keyRef string) string {
	w := &sqlWriter{}
	w.P("  LEFT JOIN LATERAL (")
	w.P("    SELECT h.* FROM ", n.History, " h")
	w.P("     WHERE h.", n.PKCol, " = ", keyRef)
	w.P("       AND h.version_status IN (", sqlList(typedPendingStatuses), ")")
	w.P("       AND (h.version_status <> 'REJECTED' OR s.", n.PKCol, " IS NULL)")
	w.P("     ORDER BY (h.version_status = 'REJECTED'), h.version DESC")
	w.P("     LIMIT 1")
	w.P("  ) h ON true")
	return strings.TrimRight(w.String(), "\n")
}

// typedShownValueColumns picks each value from the current row or from the
// pending row, in proto declaration order.
//
// A CASE and not a COALESCE: a column may legitimately be NULL in the row that
// is in effect, and falling through to the pending row there would show a
// value that is not the one in effect.
func typedShownValueColumns(msg *protogen.Message, n typedNames) []string {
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
	return out
}

// typedShownStatusColumn labels the row a read is showing: EFFECTIVE where it
// came from the current table, and the pending row's own status — DRAFT or
// REJECTED — where it did not. It is what lets a caller tell an object that
// never took effect from one that did.
func typedShownStatusColumn(n typedNames) string {
	return fmt.Sprintf(
		"CASE WHEN s.%s IS NULL THEN h.version_status ELSE 'EFFECTIVE' END AS version_status",
		n.PKCol)
}

// typedListBody is List's and Count's body: one row per candidate, shaped
// exactly like a plain current-row read so one scanner reads both.
func typedListBody(msg *protogen.Message, n typedNames, count bool) string {
	cols := append(typedShownValueColumns(msg, n),
		fmt.Sprintf("COALESCE(s.version, h.version) AS version"),
		typedShownStatusColumn(n))

	inner := &sqlWriter{}
	inner.P("SELECT ", typedColumnList(cols))
	inner.P("  FROM candidates k")
	inner.P("  LEFT JOIN ", n.Table, " s ON s.", n.PKCol, " = k.", n.PKCol)
	inner.P(typedPendingLateral(n, "k."+n.PKCol))

	w := &sqlWriter{}
	if count {
		w.P("SELECT COUNT(*)")
	} else {
		var outer []string
		for _, c := range append(typedWithOpenValueColumns(msg), "version", "version_status") {
			outer = append(outer, "v."+c)
		}
		w.P("SELECT ", typedColumnList(outer))
	}
	w.P("  FROM (")
	for _, line := range strings.Split(strings.TrimRight(inner.String(), "\n"), "\n") {
		w.P("  ", line)
	}
	w.P("  ) v")
	w.P(" WHERE true")
	return w.String() + "\n"
}

// typedWithOpenBody is ListWithOpen's and CountWithOpen's body: the same row,
// plus which version is in effect and what the pending row is.
func typedWithOpenBody(msg *protogen.Message, n typedNames, count bool) string {
	cols := append(typedShownValueColumns(msg, n),
		"s.version AS version",
		typedShownStatusColumn(n),
		"h.version AS open_version",
		"h.version_status AS open_status",
		"h.actions AS open_actions",
		"h.remark AS open_remark")

	inner := &sqlWriter{}
	inner.P("SELECT ", typedColumnList(cols))
	inner.P("  FROM candidates k")
	inner.P("  LEFT JOIN ", n.Table, " s ON s.", n.PKCol, " = k.", n.PKCol)
	inner.P(typedPendingLateral(n, "k."+n.PKCol))

	w := &sqlWriter{}
	if count {
		w.P("SELECT COUNT(*)")
	} else {
		var outer []string
		for _, c := range append(typedWithOpenValueColumns(msg), typedWithOpenBookkeeping...) {
			outer = append(outer, "v."+c)
		}
		w.P("SELECT ", typedColumnList(outer))
	}
	w.P("  FROM (")
	for _, line := range strings.Split(strings.TrimRight(inner.String(), "\n"), "\n") {
		w.P("  ", line)
	}
	w.P("  ) v")
	w.P(" WHERE true")
	return w.String() + "\n"
}

// typedWithOpenValueColumns names the value columns of a shown row, in proto
// declaration order: the primary key and then every snapshot field.
func typedWithOpenValueColumns(msg *protogen.Message) []string {
	out := []string{string(typedPKField(msg).Desc.Name())}
	for _, f := range typedSnapshotFields(msg) {
		out = append(out, string(f.Desc.Name()))
	}
	return out
}

// typedWithOpenBookkeeping names the columns after the values: which version
// is in effect, what the shown row is, and the pending row's own.
var typedWithOpenBookkeeping = []string{
	"version", "version_status",
	"open_version", "open_status", "open_actions", "open_remark",
}

// buildTypedWithOpenQueries adds the four two-source statements to the set, in
// the general form: no conditions, and no limit on either side of the union.
// That is what sqlc type-checks, and what a read without a limit sends.
func buildTypedWithOpenQueries(msg *protogen.Message, n typedNames, q *typedQueries) {
	p := typedTwoSourceSQL(msg, n)
	general := func(pending, body string, tail ...string) string {
		return p.Current + pending + p.Tail + body + strings.Join(tail, "")
	}

	q.ListAll = typedQuery{
		Name: "List" + n.Model + "sIncludingRejected",
		Kind: "many",
		Doc: []string{
			"One page of " + n.Model + " objects as they stand: the version in effect",
			"where there is one, and the last version rejected on the object where the",
			"object never had one. version_status says which it is.",
			"",
			"This is what List sends unless the filter asks it not to. An object whose",
			"only version was refused is a real answer to \"what is there\" — leaving it",
			"out would make it indistinguishable from an object that does not exist —",
			"and Filter.IncludeRejected = false is how a caller asks for only what took",
			"effect, which is then the plain single-table read.",
			"",
			"Repo.List builds on these pieces rather than sending this exact statement:",
			"it puts its filter's conditions inside both of the reads the candidates are",
			"made of, and, where the page has a limit to cut at, an ORDER BY and a LIMIT",
			"on each of them.",
		},
		SQL: general(p.PendingRejected, typedListBody(msg, n, false),
			"   ORDER BY v."+n.PKCol+"\n", " LIMIT $1 OFFSET $2;"),
	}

	q.CountAll = typedQuery{
		Name: "Count" + n.Model + "sIncludingRejected",
		Kind: "one",
		Doc: []string{
			"How many " + n.Model + " objects a List with the same filter would return.",
			"It counts through the same subquery, so a page and its total cannot",
			"disagree about which objects exist.",
		},
		SQL: general(p.PendingRejected, typedListBody(msg, n, true), ";"),
	}

	q.WithOpenList = typedQuery{
		Name: "List" + n.Model + "sWithOpen",
		Kind: "many",
		Doc: []string{
			"One page of " + n.Model + " objects, in effect or not: the values of the",
			"version in effect where there is one, and of the pending row where there is",
			"not — the draft, or the last version rejected on the object. One row per",
			"object either way, carrying both version numbers, what the shown row is,",
			"and the pending row's status, decision trail and remark.",
			"",
			"Repo.ListWithOpen builds on these pieces rather than sending this exact",
			"statement, the same way Repo.List does.",
		},
		SQL: general(p.Pending, typedWithOpenBody(msg, n, false),
			"   ORDER BY v."+n.PKCol+"\n", " LIMIT $1 OFFSET $2;"),
	}

	q.WithOpenCount = typedQuery{
		Name: "Count" + n.Model + "sWithOpen",
		Kind: "one",
		Doc: []string{
			"How many " + n.Model + " objects a ListWithOpen with the same filter would",
			"return, ignoring the page.",
		},
		SQL: general(p.Pending, typedWithOpenBody(msg, n, true), ";"),
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Repo
// ─────────────────────────────────────────────────────────────────────────────

// generateTypedWithOpenSQL emits the statement pieces as Go constants.
func generateTypedWithOpenSQL(g *protogen.GeneratedFile, msg *protogen.Message, n typedNames) {
	lower := lowerFirst(n.Model)
	p := typedTwoSourceSQL(msg, n)

	g.P("  // The pieces the two-source reads assemble. Each read's conditions land")
	g.P("  // inside it, and the limit that cuts it to the rows a page could contain")
	g.P("  // lands between its ORDER BY and the UNION — so the statement is built")
	g.P("  // from parts rather than appended to. The candidate sides are shared:")
	g.P("  // List and ListWithOpen differ in which objects they take and in what")
	g.P("  // they return, not in how they find them.")
	for _, part := range []struct {
		name, sql string
	}{
		{"CandidateCurrentSQL", p.Current},
		{"CandidateCurrentDraftedSQL", p.CurrentDrafted},
		{"CandidatePendingSQL", p.Pending},
		{"CandidatePendingDraftSQL", p.PendingDraft},
		{"CandidatePendingRejectedSQL", p.PendingRejected},
		{"CandidateTailSQL", p.Tail},
		{"ListBodySQL", typedListBody(msg, n, false)},
		{"ListCountBodySQL", typedListBody(msg, n, true)},
		{"WithOpenBodySQL", typedWithOpenBody(msg, n, false)},
		{"CountWithOpenBodySQL", typedWithOpenBody(msg, n, true)},
	} {
		g.P("  ", lower, part.name, " = ", goStringLit(part.sql))
	}
}

// generateTypedWithOpen emits the row type, its scanner, the shared assembly
// and the two with-open methods.
func generateTypedWithOpen(g *protogen.GeneratedFile, msg *protogen.Message, n typedNames, pk *protogen.Field) {
	model := n.Model
	lower := lowerFirst(model)

	// ── Row type ────────────────────────────────────────────────────────────
	g.P("// ", model, "Listed is one ", model, " as ListWithOpen shows it: the values of")
	g.P("// the version in effect, or of the pending row where there is no version in")
	g.P("// effect — the draft going through its workflow, or the last version rejected")
	g.P("// on the object.")
	g.P("//")
	g.P("// VersionStatus says which of the three it is, and the two version numbers")
	g.P("// say the rest. Version is set when a version is in effect and OpenVersion")
	g.P("// when there is a pending row; both are set for an object in effect with a")
	g.P("// change under way, and the values shown are then the ones in effect.")
	g.P("type ", model, "Listed struct {")
	g.P("  // ", model, " holds the values shown.")
	g.P("  ", model, " *", model)
	g.P("  // VersionStatus is what the shown values are: EFFECTIVE, DRAFT or")
	g.P("  // REJECTED.")
	g.P("  VersionStatus sdm.VersionStatus")
	g.P("  // Version is the version in effect, nil for an object that has none.")
	g.P("  Version *int32")
	g.P("  // OpenVersion is the pending row: the draft, or the last version rejected")
	g.P("  // on an object that never took effect. Nil where there is neither, and nil")
	g.P("  // for a version rejected on top of one that is in effect — what the object")
	g.P("  // is is the version in effect, and the refusal is in its history.")
	g.P("  OpenVersion *int32")
	g.P("  // OpenStatus is that row's own status, DRAFT or REJECTED, empty when")
	g.P("  // there is no pending row.")
	g.P("  OpenStatus sdm.VersionStatus")
	g.P("  // OpenActions is its decision trail, and OpenRemark the note it carries.")
	g.P("  // A decision's own note is on its action, not here.")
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
	g.P("  version       *int32")
	g.P("  versionStatus *string")
	g.P("  openVersion   *int32")
	g.P("  openStatus    *string")
	g.P("  openActions   []byte")
	g.P("  openRemark    *string")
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
	g.P("    &r.version, &r.versionStatus,")
	g.P("    &r.openVersion, &r.openStatus, &r.openActions, &r.openRemark,")
	g.P("  }")
	g.P("}")
	g.P()
	g.P("// listed rebuilds the ", model, " and its bookkeeping.")
	g.P("func (r *", lower, "ListedRow) listed() (*", model, "Listed, error) {")
	g.P("  m := &", model, "{}")
	typedAssign(g, pk, "r", "m")
	for _, f := range typedSnapshotFields(msg) {
		typedAssign(g, f, "r", "m")
	}
	g.P("  actions, err := sdmTypedActions(r.openActions)")
	g.P("  if err != nil { return nil, err }")
	g.P("  return &", model, "Listed{")
	g.P("    ", model, ":  m,")
	g.P("    VersionStatus: sdmTypedStatus(r.versionStatus),")
	g.P("    Version:       r.version,")
	g.P("    OpenVersion:   r.openVersion,")
	g.P("    OpenStatus:    sdmTypedStatus(r.openStatus),")
	g.P("    OpenActions:   actions,")
	g.P("    OpenRemark:    r.openRemark,")
	g.P("  }, nil")
	g.P("}")
	g.P()

	// ── Assembly ────────────────────────────────────────────────────────────
	g.P("// ", lower, "Candidates writes the two reads a two-source reader takes its")
	g.P("// objects from and returns the values to bind.")
	g.P("//")
	g.P("// withOpen is true for ListWithOpen, which takes every object with a pending")
	g.P("// row, and false for List, which takes only the ones whose pending row is a")
	g.P("// rejection — a draft is work in progress, and what List answers is what is")
	g.P("// there. side is how many rows each read may return; 0 leaves both uncut.")
	g.P("func ", lower, "Candidates(b *strings.Builder, filter ", model, "Filter, order ", model, "Order, withOpen bool, side int32) []any {")
	g.P("  var args []any")
	g.P("  // A read showing only the objects with a draft is answered entirely by")
	g.P("  // objects that have one, so the current side is joined against the drafts")
	g.P("  // rather than read whole. It cannot be cut to a page, though: whether an")
	g.P("  // object has a draft is not on the current row, so which of these objects")
	g.P("  // the filter keeps is not known until the pending rows are joined on.")
	g.P("  if withOpen && filter.OpenDraft != nil && *filter.OpenDraft {")
	g.P("    b.WriteString(", lower, "CandidateCurrentDraftedSQL)")
	g.P("  } else {")
	g.P("    b.WriteString(", lower, "CandidateCurrentSQL)")
	g.P("  }")
	g.P("  args = filter.withOpenConditions(b, args, ", lower, "CurrentColumn)")
	g.P("  if side > 0 {")
	g.P("    ", lower, "Cut(b, order, order.By.column(), \"s.", n.PKCol, "\")")
	g.P("    args = append(args, side)")
	g.P("    fmt.Fprintf(b, \" LIMIT $%d\\n\", len(args))")
	g.P("  }")
	g.P()
	g.P("  // The pending side, with the pick narrowed to the statuses this reader")
	g.P("  // shows. That is a condition on the row the pick returned, which is why")
	g.P("  // it can be applied at all.")
	g.P("  switch {")
	g.P("  case !withOpen:")
	g.P("    b.WriteString(", lower, "CandidatePendingRejectedSQL)")
	g.P("  case filter.IncludeRejected != nil && !*filter.IncludeRejected:")
	g.P("    b.WriteString(", lower, "CandidatePendingDraftSQL)")
	g.P("  default:")
	g.P("    b.WriteString(", lower, "CandidatePendingSQL)")
	g.P("  }")
	g.P("  args = filter.withOpenConditions(b, args, ", lower, "PendingColumn)")
	g.P("  if side > 0 {")
	g.P("    ", lower, "Cut(b, order, order.By.pendingColumn(), \"p.", n.PKCol, "\")")
	g.P("    args = append(args, side)")
	g.P("    fmt.Fprintf(b, \" LIMIT $%d\\n\", len(args))")
	g.P("  }")
	g.P("  b.WriteString(", lower, "CandidateTailSQL)")
	g.P("  return args")
	g.P("}")
	g.P()
	g.P("// ", lower, "Cut writes one side's ORDER BY. The primary key breaks a tie, in")
	g.P("// the same direction, so that the two sides and the merge over them agree on")
	g.P("// the order completely: without it, rows with equal sort keys could be cut")
	g.P("// from one side and kept by the merge, and a full page would come back short.")
	g.P("func ", lower, "Cut(b *strings.Builder, order ", model, "Order, col, pk string) {")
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
	g.P("// ", lower, "Page writes the ORDER BY, LIMIT and OFFSET of a two-source read's")
	g.P("// outer query onto b.")
	g.P("func ", lower, "Page(b *strings.Builder, args []any, order ", model, "Order, page sdm.Page) []any {")
	g.P("  ", lower, "Cut(b, order, order.By.openColumn(), \"v.", n.PKCol, "\")")
	g.P("  if page.Limit > 0 {")
	g.P("    args = append(args, page.Limit)")
	g.P("    fmt.Fprintf(b, \"\\n LIMIT $%d\", len(args))")
	g.P("  }")
	g.P("  if page.Offset > 0 {")
	g.P("    args = append(args, page.Offset)")
	g.P("    fmt.Fprintf(b, \" OFFSET $%d\", len(args))")
	g.P("  }")
	g.P("  return args")
	g.P("}")
	g.P()

	// ── Methods ─────────────────────────────────────────────────────────────
	g.P("// ListWithOpen reads one page of ", model, " objects whether or not they have a")
	g.P("// version in effect, with the pending row alongside: the draft going through")
	g.P("// its workflow, or the last version rejected on an object that never took")
	g.P("// effect.")
	g.P("//")
	g.P("// The values shown are the ones in effect where a version is and the pending")
	g.P("// row's where none is, and ", model, "Listed.VersionStatus says which. The")
	g.P("// filter and the order apply to the values as shown, so a page reads the same")
	g.P("// way whichever side a given row's values came from.")
	g.P("//")
	g.P("// ", model, "Filter.OpenDraft narrows on whether there is a draft, which is how")
	g.P("// a caller shows only the work in progress; IncludeRejected = false leaves out")
	g.P("// the objects that never took effect.")
	g.P("//")
	g.P("// A page with a limit that narrows on neither is read as two indexed, ordered,")
	g.P("// limited reads merged, so its cost follows the size of the page and the")
	g.P("// amount of work in progress, not the size of the table.")
	g.P("func (r *", model, "Repo) ListWithOpen(ctx context.Context, filter ", model, "Filter, order ", model, "Order, page sdm.Page) ([]", model, "Listed, error) {")
	g.P("  var b strings.Builder")
	g.P("  // Each side has to carry the rows this page skips as well as the ones it")
	g.P("  // shows: the merge cannot know which are which until it has both.")
	g.P("  side := int32(0)")
	g.P("  if page.Limit > 0 && filter.OpenDraft == nil { side = page.Limit + page.Offset }")
	g.P("  args := ", lower, "Candidates(&b, filter, order, true, side)")
	g.P("  b.WriteString(", lower, "WithOpenBodySQL)")
	g.P("  args = filter.openConditions(&b, args, true)")
	g.P("  args = ", lower, "Page(&b, args, order, page)")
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
	g.P("  args := ", lower, "Candidates(&b, filter, ", model, "Order{}, true, 0)")
	g.P("  b.WriteString(", lower, "CountWithOpenBodySQL)")
	g.P("  args = filter.openConditions(&b, args, true)")
	g.P("  var total int64")
	g.P("  if err := r.db.QueryRow(ctx, b.String(), args...).Scan(&total); err != nil { return 0, err }")
	g.P("  return total, nil")
	g.P("}")
	g.P()
}
