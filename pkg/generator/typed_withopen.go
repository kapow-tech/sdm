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

// typedWithOpenSelect renders the SELECT and FROM of a with-open read, with no
// WHERE, no ORDER BY and no semicolon — the same contract as
// typedCurrentSelect, so Repo.ListWithOpen appends its filter's conditions and
// its order to this very string.
//
// The computed values are wrapped in a subquery because a WHERE cannot name a
// column the same statement is computing. The outer query selects them by
// name under the alias v, which is what the filter and the order qualify
// with.
func typedWithOpenSelect(msg *protogen.Message, n typedNames) string {
	w := &sqlWriter{}
	w.P(typedWithOpenCTEs(n))
	w.P("SELECT ", typedColumnList(typedWithOpenOuterColumns(msg, n)))
	w.P("  FROM (")
	for _, line := range strings.Split(typedWithOpenBody(msg, n), "\n") {
		w.P("  ", line)
	}
	w.P("  ) v")
	return w.String()
}

// typedWithOpenCountSelect counts the same rows, through the same subquery, so
// a page and its total cannot disagree about which objects exist.
func typedWithOpenCountSelect(msg *protogen.Message, n typedNames) string {
	w := &sqlWriter{}
	w.P(typedWithOpenCTEs(n))
	w.P("SELECT COUNT(*)")
	w.P("  FROM (")
	for _, line := range strings.Split(typedWithOpenBody(msg, n), "\n") {
		w.P("  ", line)
	}
	w.P("  ) v")
	return w.String()
}

// typedWithOpenCTEs builds the WITH clause: the pending row per object and the
// set of objects. It is at the top level rather than inside the subquery
// because sqlc's analyser does not resolve a CTE declared in one, although
// Postgres does.
func typedWithOpenCTEs(n typedNames) string {
	w := &sqlWriter{}
	w.P("WITH pending AS (")
	w.P("  -- The proposal to show with an object: the open one, or the latest")
	w.P("  -- rejected one for an object that never had a version in effect. The")
	w.P("  -- ORDER BY puts the open row first, so DISTINCT ON takes it when there")
	w.P("  -- is one; a rejected row is only a candidate while there is no current")
	w.P("  -- row, because a rejection after a version took effect changed nothing.")
	w.P("  SELECT DISTINCT ON (h.", n.PKCol, ") h.*")
	w.P("    FROM ", n.History, " h")
	w.P("    LEFT JOIN ", n.Table, " c ON c.", n.PKCol, " = h.", n.PKCol)
	w.P("   WHERE h.status IN (", sqlList(typedOpenStatuses), ")")
	w.P("      OR (h.status = 'REJECTED' AND c.", n.PKCol, " IS NULL)")
	w.P("   ORDER BY h.", n.PKCol, ", (h.status = 'REJECTED'), h.version DESC")
	w.P("),")
	w.P("objects AS (")
	w.P("  SELECT ", n.PKCol, " FROM ", n.Table)
	w.P("  UNION")
	w.P("  SELECT ", n.PKCol, " FROM pending")
	w.P(")")
	return strings.TrimRight(w.String(), "\n")
}

// typedWithOpenBody is the subquery itself: one row per object, each value
// taken from the current tables or from the pending history row.
func typedWithOpenBody(msg *protogen.Message, n typedNames) string {
	w := &sqlWriter{}
	w.P("SELECT ", typedColumnList(typedWithOpenInnerColumns(msg, n)))
	w.P("  FROM objects k")
	w.P("  LEFT JOIN ", n.Table, " s ON s.", n.PKCol, " = k.", n.PKCol)
	if n.Kind.hasPrivate() {
		w.P("  LEFT JOIN ", n.Private, " p ON p.", n.PKCol, " = k.", n.PKCol)
	}
	w.P("  LEFT JOIN pending h ON h.", n.PKCol, " = k.", n.PKCol)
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
	pk := typedPKField(msg)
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
	_ = pk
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

// buildTypedWithOpenQueries adds the two statements to the set.
func buildTypedWithOpenQueries(msg *protogen.Message, n typedNames, q *typedQueries) {
	w := &sqlWriter{}
	w.P(typedWithOpenSelect(msg, n))
	w.P(" ORDER BY v.", n.PKCol)
	w.P(" LIMIT $1 OFFSET $2;")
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
			"Repo.ListWithOpen builds on this statement, appending the conditions and",
			"the ORDER BY its filter and order ask for. The filter narrows the values",
			"as shown, whichever table they came from, and can select on the",
			"proposal's status — that is how a caller hides drafts or shows only what",
			"is under review.",
		},
		SQL: w.String(),
	}

	w = &sqlWriter{}
	w.P(typedWithOpenCountSelect(msg, n), ";")
	q.WithOpenCount = typedQuery{
		Name: "Count" + n.Model + "sWithOpen",
		Kind: "one",
		Doc: []string{
			"How many " + n.Model + " objects a ListWithOpen with the same filter would",
			"return. It counts through the same subquery, so a page and its total",
			"cannot disagree about which objects exist.",
		},
		SQL: w.String(),
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Repo
// ─────────────────────────────────────────────────────────────────────────────

// generateTypedWithOpen emits the row type, its scanner and the two methods.
func generateTypedWithOpen(g *protogen.GeneratedFile, msg *protogen.Message, n typedNames, pk *protogen.Field) {
	model := n.Model
	lower := lowerFirst(model)
	q := buildTypedQueries(msg, n)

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
	g.P("// dests returns the scan destinations of ", lower, "WithOpenSelectSQL's")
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
	g.P("func (r *", model, "Repo) ListWithOpen(ctx context.Context, filter ", model, "Filter, order ", model, "Order, page sdm.Page) ([]", model, "Listed, error) {")
	g.P("  var b strings.Builder")
	g.P("  b.WriteString(", lower, "WithOpenSelectSQL)")
	g.P("  args := filter.openConditions(&b)")
	g.P("  b.WriteString(\"\\n ORDER BY \")")
	g.P("  b.WriteString(order.By.openColumn())")
	g.P("  if order.Desc { b.WriteString(\" DESC\") }")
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
	g.P("func (r *", model, "Repo) CountWithOpen(ctx context.Context, filter ", model, "Filter) (int64, error) {")
	g.P("  var b strings.Builder")
	g.P("  b.WriteString(", lower, "CountWithOpenSelectSQL)")
	g.P("  args := filter.openConditions(&b)")
	g.P("  var total int64")
	g.P("  if err := r.db.QueryRow(ctx, b.String(), args...).Scan(&total); err != nil { return 0, err }")
	g.P("  return total, nil")
	g.P("}")
	g.P()
	_ = q
}
