package generator

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// DeclarativePlan is the result of planning one declarative run.
type DeclarativePlan struct {
	// Files are the migrations to write: none when nothing changed, the
	// baseline set on the first run, otherwise exactly one new file.
	Files []MigrationFile
	// State is the snapshot to store after writing Files. When nothing changed
	// it equals the previous state.
	State MigrationsState
	// Warnings describe destructive changes, one per affected object.
	Warnings []string
	// HistoryDrops names the history tables this plan drops, one per entity
	// that went from versioned to unversioned. It is the one destructive
	// change the generator refuses by default: every other warning is about
	// a column or a table the proto stopped describing, while this one throws
	// away every version of an object that is still there. The caller decides
	// — sdm generate --allow-drop-history is the yes.
	HistoryDrops []string
}

// migStep is one reversible unit of a migration. Up runs the up statements in
// order; Down runs the down statements of all steps in reverse step order.
type migStep struct {
	up, down []string
	proto    string
}

type objRef struct {
	proto int
	obj   SchemaObject
}

type primaryChange struct {
	proto string
	slug  string
}

func objKey(o SchemaObject) string { return string(o.Kind) + "\x00" + o.Name }

// historyDrops names the history tables that exist in prev and not in current
// — an entity that was versioned and is now (sdm.versioned) = false.
//
// It reads the recorded entities rather than looking for dropped tables whose
// name ends in _history: the state says which table was an entity's history
// table, so an ordinary table a proto happens to call that is not mistaken for
// one.
func historyDrops(prev, current []ProtoSchema) []string {
	kept := map[string]string{}
	for _, s := range current {
		for _, e := range s.Entities {
			kept[e.Message] = e.History
		}
	}
	var out []string
	for _, s := range prev {
		for _, e := range s.Entities {
			if e.History == "" {
				continue
			}
			if now, ok := kept[e.Message]; ok && now == "" {
				out = append(out, e.History)
			}
		}
	}
	sort.Strings(out)
	return out
}

// PlanDeclarativeMigrations diffs the previous state against the current
// schemas. It does no I/O and is deterministic.
//
// Constraint naming: table constraints are emitted unnamed, so Postgres names
// them by default: <table>_pkey, <table>_<cols joined by _>_key and
// <table>_<cols joined by _>_fkey. Drops use
// ALTER TABLE ... DROP CONSTRAINT IF EXISTS with that derived name (names
// longer than 63 bytes are truncated by Postgres and are not handled).
func PlanDeclarativeMigrations(prev *MigrationsState, current []ProtoSchema) (DeclarativePlan, error) {
	if prev == nil {
		files := RenderPerProtoMigrations(current)
		return DeclarativePlan{
			Files: files,
			State: MigrationsState{Version: MigrationsStateVersion, LastNumber: len(files), Protos: current},
		}, nil
	}

	p := &planner{
		prev: prev.Protos, cur: current,
		prevMap: map[string]objRef{}, curMap: map[string]objRef{},
		touchedTables: map[string]bool{},
		drop:          map[string]bool{},
		create:        map[string]bool{},
	}
	if err := p.plan(); err != nil {
		return DeclarativePlan{}, err
	}
	if len(p.steps) == 0 {
		// Nothing to migrate, but the state still records what the generator
		// was told, and some of that has no effect on the schema — a field
		// group, say. Keeping the migration number and refreshing the protos
		// writes that down without inventing a migration for it. The state
		// file is only rewritten when its bytes change, so a run that truly
		// changed nothing touches nothing.
		return DeclarativePlan{State: MigrationsState{
			Version:    MigrationsStateVersion,
			LastNumber: prev.LastNumber,
			Protos:     current,
		}}, nil
	}

	var up, down []string
	touched := map[string]bool{}
	for _, s := range p.steps {
		up = append(up, s.up...)
		touched[s.proto] = true
	}
	for i := len(p.steps) - 1; i >= 0; i-- {
		down = append(down, p.steps[i].down...)
	}
	var notes []string
	for _, w := range p.warnings {
		notes = append(notes, "WARNING: "+w)
	}
	if len(p.warnings) > 0 {
		notes = append(notes, "Down restores the schema only, not data removed by the Up section.")
	}
	n := prev.LastNumber + 1
	return DeclarativePlan{
		Files: []MigrationFile{{
			Name:    MigrationFileName(n, p.slug(touched)),
			Content: RenderGooseMigration(up, down, notes),
		}},
		State:        MigrationsState{Version: MigrationsStateVersion, LastNumber: n, Protos: current},
		Warnings:     p.warnings,
		HistoryDrops: historyDrops(prev.Protos, current),
	}, nil
}

type planner struct {
	prev, cur         []ProtoSchema
	prevRefs, curRefs []objRef
	prevMap, curMap   map[string]objRef
	touchedTables     map[string]bool
	drop              map[string]bool // objects dropped in the first phase
	create            map[string]bool // objects created in the last phase
	steps             []migStep
	warnings          []string
	primaries         []primaryChange
	addedProtos       map[string]bool
	removedProtos     map[string]bool
}

func (p *planner) plan() error {
	for i, s := range p.prev {
		for _, o := range s.Objects {
			r := objRef{i, o}
			p.prevRefs = append(p.prevRefs, r)
			p.prevMap[objKey(o)] = r
		}
	}
	for i, s := range p.cur {
		for _, o := range s.Objects {
			r := objRef{i, o}
			p.curRefs = append(p.curRefs, r)
			p.curMap[objKey(o)] = r
		}
	}
	prevNames, curNames := map[string]bool{}, map[string]bool{}
	for _, s := range p.prev {
		prevNames[s.Name] = true
	}
	for _, s := range p.cur {
		curNames[s.Name] = true
	}
	p.addedProtos, p.removedProtos = map[string]bool{}, map[string]bool{}
	for _, s := range p.cur {
		if !prevNames[s.Name] {
			p.addedProtos[s.Name] = true
			p.primaries = append(p.primaries, primaryChange{s.Name, "add_" + s.Name})
		}
	}
	for _, s := range p.prev {
		if !curNames[s.Name] {
			p.removedProtos[s.Name] = true
			p.primaries = append(p.primaries, primaryChange{s.Name, "drop_" + s.Name})
		}
	}

	// Tables that are added, removed or altered.
	for _, r := range p.prevRefs {
		if r.obj.Kind != KindTable {
			continue
		}
		c, ok := p.curMap[objKey(r.obj)]
		if !ok || !sameTable(r.obj, c.obj) {
			p.touchedTables[r.obj.Name] = true
		}
	}
	for _, r := range p.curRefs {
		if r.obj.Kind == KindTable {
			if _, ok := p.prevMap[objKey(r.obj)]; !ok {
				p.touchedTables[r.obj.Name] = true
			}
		}
	}
	var touchedNames []string
	for n := range p.touchedTables {
		touchedNames = append(touchedNames, n)
	}
	sort.Strings(touchedNames)
	mentions := func(text string) bool {
		for _, n := range touchedNames {
			if regexp.MustCompile(`\b` + regexp.QuoteMeta(n) + `\b`).MatchString(text) {
				return true
			}
		}
		return false
	}

	// Decide which non-table objects are dropped, and which are (re)created.
	for _, kind := range []SchemaObjectKind{KindFunction, KindView, KindIndex, KindTrigger} {
		for _, r := range p.prevRefs {
			if r.obj.Kind != kind {
				continue
			}
			k := objKey(r.obj)
			c, ok := p.curMap[k]
			switch {
			case !ok:
				p.drop[k] = true
			case c.obj.Create != r.obj.Create:
				p.drop[k], p.create[k] = true, true
			case kind == KindFunction || kind == KindView:
				if mentions(c.obj.Create) {
					p.drop[k], p.create[k] = true, true
				}
			case kind == KindTrigger:
				if p.touchedTables[c.obj.Table] || p.usesDroppedFunction(c.obj) {
					p.drop[k], p.create[k] = true, true
				}
			}
		}
	}
	for _, r := range p.curRefs {
		if r.obj.Kind != KindTable {
			if _, ok := p.prevMap[objKey(r.obj)]; !ok {
				p.create[objKey(r.obj)] = true
			}
		}
	}

	// Phase 1: drops, in reverse create order.
	for _, kinds := range [][]SchemaObjectKind{{KindView}, {KindTrigger}, {KindFunction}, {KindIndex}} {
		for i := len(p.prevRefs) - 1; i >= 0; i-- {
			r := p.prevRefs[i]
			if r.obj.Kind == kinds[0] && p.drop[objKey(r.obj)] {
				p.add(p.prev[r.proto].Name, []string{r.obj.Drop}, []string{r.obj.Create})
			}
		}
	}

	if err := p.tables(); err != nil {
		return err
	}

	// Last phase: creates, in create order.
	for _, kind := range []SchemaObjectKind{KindIndex, KindFunction, KindTrigger, KindView} {
		for _, r := range p.curRefs {
			if r.obj.Kind == kind && p.create[objKey(r.obj)] {
				p.add(p.cur[r.proto].Name, []string{r.obj.Create}, []string{r.obj.Drop})
			}
		}
	}
	return nil
}

// usesDroppedFunction reports whether trigger t executes a function that is
// dropped (and so must be dropped before it).
func (p *planner) usesDroppedFunction(t SchemaObject) bool {
	for k, r := range p.prevMap {
		if r.obj.Kind == KindFunction && p.drop[k] && strings.Contains(t.Create, "FUNCTION "+r.obj.Name+"(") {
			return true
		}
	}
	return false
}

func (p *planner) add(proto string, up, down []string) {
	p.steps = append(p.steps, migStep{up: up, down: down, proto: proto})
}

func (p *planner) warn(format string, args ...any) {
	p.warnings = append(p.warnings, fmt.Sprintf(format, args...))
}

func sameTable(a, b SchemaObject) bool {
	if len(a.Columns) != len(b.Columns) || len(a.Constraints) != len(b.Constraints) {
		return false
	}
	bc := map[string]string{}
	for _, c := range b.Columns {
		bc[c.Name] = c.Definition
	}
	for _, c := range a.Columns {
		if d, ok := bc[c.Name]; !ok || d != c.Definition {
			return false
		}
	}
	bs := map[string]bool{}
	for _, c := range b.Constraints {
		bs[c] = true
	}
	for _, c := range a.Constraints {
		if !bs[c] {
			return false
		}
	}
	return true
}

type tableChange struct {
	proto          string
	prev, cur      SchemaObject
	dropCons       []string
	addCons        []string
	dropCols       []ColumnDef
	addCols        []ColumnDef
	altered        [][2]ColumnDef // prev, cur
	pkChanged      bool
	constraintsAlt bool
}

func (p *planner) tables() error {
	var changes []tableChange
	// Plan the changes of tables present in both.
	for _, r := range p.curRefs {
		if r.obj.Kind != KindTable {
			continue
		}
		pr, ok := p.prevMap[objKey(r.obj)]
		if !ok || sameTable(pr.obj, r.obj) {
			continue
		}
		tc := tableChange{proto: p.cur[r.proto].Name, prev: pr.obj, cur: r.obj}
		prevCols, curCols := map[string]ColumnDef{}, map[string]ColumnDef{}
		for _, c := range pr.obj.Columns {
			prevCols[c.Name] = c
		}
		for _, c := range r.obj.Columns {
			curCols[c.Name] = c
		}
		for _, c := range pr.obj.Columns {
			if _, ok := curCols[c.Name]; !ok {
				tc.dropCols = append(tc.dropCols, c)
			}
		}
		for _, c := range r.obj.Columns {
			pc, ok := prevCols[c.Name]
			switch {
			case !ok:
				tc.addCols = append(tc.addCols, c)
			case pc.Definition != c.Definition:
				tc.altered = append(tc.altered, [2]ColumnDef{pc, c})
			}
		}
		prevCons, curCons := stringSet(pr.obj.Constraints), stringSet(r.obj.Constraints)
		for _, c := range pr.obj.Constraints {
			if !curCons[c] {
				tc.dropCons = append(tc.dropCons, c)
				tc.constraintsAlt = true
				if strings.HasPrefix(c, "PRIMARY KEY") {
					tc.pkChanged = true
				}
			}
		}
		for _, c := range r.obj.Constraints {
			if !prevCons[c] {
				tc.addCons = append(tc.addCons, c)
				tc.constraintsAlt = true
				if strings.HasPrefix(c, "PRIMARY KEY") {
					tc.pkChanged = true
				}
			}
		}
		changes = append(changes, tc)
	}

	// T1: drop changed constraints.
	for _, tc := range changes {
		for _, c := range tc.dropCons {
			name, err := constraintName(tc.cur.Name, c)
			if err != nil {
				return err
			}
			p.add(tc.proto,
				[]string{fmt.Sprintf("ALTER TABLE %s DROP CONSTRAINT IF EXISTS %s;", tc.cur.Name, name)},
				[]string{fmt.Sprintf("ALTER TABLE %s ADD %s;", tc.cur.Name, c)})
		}
	}
	// T2: drop removed tables, dependents first.
	for i := len(p.prevRefs) - 1; i >= 0; i-- {
		r := p.prevRefs[i]
		if r.obj.Kind != KindTable {
			continue
		}
		if _, ok := p.curMap[objKey(r.obj)]; ok {
			continue
		}
		name := p.prev[r.proto].Name
		p.add(name, []string{r.obj.Drop}, []string{r.obj.Create})
		p.warn("dropping table %s: all its rows are lost", r.obj.Name)
		if !p.removedProtos[name] {
			p.primaries = append(p.primaries, primaryChange{name, "drop_" + r.obj.Name})
		}
	}
	// T3: drop columns.
	for _, tc := range changes {
		for _, c := range tc.dropCols {
			p.add(tc.proto,
				[]string{fmt.Sprintf("ALTER TABLE %s DROP COLUMN %s;", tc.cur.Name, c.Name)},
				[]string{fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s;", tc.cur.Name, c.Name, c.Definition)})
			if c.Name == "status" && strings.HasPrefix(tc.cur.Name, "chain_") {
				p.warn("chain-drafts turned off: dropping column %s.status; DRAFTED rows become CREATED and the draft state is lost", tc.cur.Name)
			} else {
				p.warn("dropping column %s.%s: its data is lost", tc.cur.Name, c.Name)
			}
			p.primaries = append(p.primaries, primaryChange{tc.proto, "drop_" + c.Name})
		}
	}
	// T4: create new tables, referenced first.
	for _, r := range p.curRefs {
		if r.obj.Kind != KindTable {
			continue
		}
		if _, ok := p.prevMap[objKey(r.obj)]; ok {
			continue
		}
		name := p.cur[r.proto].Name
		p.add(name, []string{r.obj.Create}, []string{r.obj.Drop})
		if !p.addedProtos[name] {
			p.primaries = append(p.primaries, primaryChange{name, "add_" + r.obj.Name})
		}
	}
	// T5: add and alter columns.
	for _, tc := range changes {
		t := tc.cur.Name
		for _, c := range tc.addCols {
			p.add(tc.proto,
				[]string{fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s;", t, c.Name, c.Definition)},
				[]string{fmt.Sprintf("ALTER TABLE %s DROP COLUMN %s;", t, c.Name)})
			p.primaries = append(p.primaries, primaryChange{tc.proto, "add_" + c.Name})
		}
		for _, pair := range tc.altered {
			from, to := pair[0], pair[1]
			up, ok := alterColumn(t, from, to)
			if !ok {
				// Not expressible as ALTER COLUMN (e.g. a CHECK changed):
				// replace the column.
				p.add(tc.proto,
					[]string{
						fmt.Sprintf("ALTER TABLE %s DROP COLUMN %s;", t, from.Name),
						fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s;", t, to.Name, to.Definition),
					},
					[]string{
						fmt.Sprintf("ALTER TABLE %s DROP COLUMN %s;", t, to.Name),
						fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s;", t, from.Name, from.Definition),
					})
				p.warn("replacing column %s.%s (definition changed beyond type/null/default): its data is lost", t, from.Name)
			} else {
				down, _ := alterColumn(t, to, from)
				p.add(tc.proto, up, down)
				ft, _, _, _ := parseColumnDef(from.Definition)
				tt, _, _, _ := parseColumnDef(to.Definition)
				if !strings.EqualFold(ft, tt) {
					p.warn("changing type of column %s.%s from %s to %s: values are cast with USING and the cast may fail or lose data", t, from.Name, ft, tt)
				}
			}
			p.primaries = append(p.primaries, primaryChange{tc.proto, "alter_" + from.Name})
		}
		if tc.constraintsAlt {
			p.primaries = append(p.primaries, primaryChange{tc.proto, "alter_" + t})
		}
		if tc.pkChanged {
			p.warn("changing the primary key of %s: rewrites the table's primary key index and may fail on existing data", t)
		}
	}
	// T6: add constraints.
	for _, tc := range changes {
		for _, c := range tc.addCons {
			name, err := constraintName(tc.cur.Name, c)
			if err != nil {
				return err
			}
			p.add(tc.proto,
				[]string{fmt.Sprintf("ALTER TABLE %s ADD %s;", tc.cur.Name, c)},
				[]string{fmt.Sprintf("ALTER TABLE %s DROP CONSTRAINT IF EXISTS %s;", tc.cur.Name, name)})
		}
	}
	return nil
}

func stringSet(in []string) map[string]bool {
	m := map[string]bool{}
	for _, s := range in {
		m[s] = true
	}
	return m
}

var constraintRe = regexp.MustCompile(`^(PRIMARY KEY|UNIQUE|FOREIGN KEY) \(([^)]*)\)`)

// constraintName derives the Postgres default name of an unnamed constraint.
func constraintName(table, c string) (string, error) {
	m := constraintRe.FindStringSubmatch(c)
	if m == nil {
		return "", fmt.Errorf("table %s: unsupported constraint %q", table, c)
	}
	var cols []string
	for _, col := range strings.Split(m[2], ",") {
		cols = append(cols, strings.TrimSpace(col))
	}
	switch m[1] {
	case "PRIMARY KEY":
		return table + "_pkey", nil
	case "UNIQUE":
		return table + "_" + strings.Join(cols, "_") + "_key", nil
	default:
		return table + "_" + strings.Join(cols, "_") + "_fkey", nil
	}
}

var columnKeywords = []string{"NOT NULL", "NULL", "DEFAULT", "CHECK", "PRIMARY KEY", "UNIQUE", "REFERENCES", "CONSTRAINT", "GENERATED"}

// parseColumnDef splits a column definition into its type, NOT NULL flag,
// default expression and the remaining clauses (CHECK, PRIMARY KEY, ...).
func parseColumnDef(def string) (typ string, notNull bool, deflt string, rest string) {
	up := strings.ToUpper(def)
	type seg struct {
		kw         string
		start, end int
	}
	var segs []seg
	depth, inQuote := 0, false
	for i := 0; i < len(def); i++ {
		ch := def[i]
		switch {
		case ch == '\'':
			inQuote = !inQuote
			continue
		case inQuote:
			continue
		case ch == '(':
			depth++
			continue
		case ch == ')':
			depth--
			continue
		}
		if depth != 0 || (i > 0 && def[i-1] != ' ') {
			continue
		}
		for _, kw := range columnKeywords {
			if strings.HasPrefix(up[i:], kw) && (i+len(kw) == len(def) || def[i+len(kw)] == ' ') {
				segs = append(segs, seg{kw, i, i + len(kw)})
				i += len(kw) - 1
				break
			}
		}
	}
	if len(segs) == 0 {
		return strings.TrimSpace(def), false, "", ""
	}
	typ = strings.TrimSpace(def[:segs[0].start])
	var restParts []string
	for i, s := range segs {
		end := len(def)
		if i+1 < len(segs) {
			end = segs[i+1].start
		}
		body := strings.TrimSpace(def[s.end:end])
		switch s.kw {
		case "NOT NULL":
			notNull = true
		case "NULL":
		case "DEFAULT":
			deflt = body
		default:
			restParts = append(restParts, strings.TrimSpace(def[s.start:end]))
		}
	}
	return typ, notNull, deflt, strings.Join(restParts, " ")
}

func plainType(t string) string {
	switch strings.ToUpper(t) {
	case "BIGSERIAL":
		return "BIGINT"
	case "SERIAL":
		return "INTEGER"
	case "SMALLSERIAL":
		return "SMALLINT"
	}
	return t
}

// alterColumn returns the statements turning column from into to. ok is false
// when the difference cannot be expressed with ALTER COLUMN.
func alterColumn(table string, from, to ColumnDef) (stmts []string, ok bool) {
	ft, fnn, fd, fr := parseColumnDef(from.Definition)
	tt, tnn, td, tr := parseColumnDef(to.Definition)
	if fr != tr {
		return nil, false
	}
	col := to.Name
	if !strings.EqualFold(ft, tt) {
		nt := plainType(tt)
		stmts = append(stmts, fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s TYPE %s USING %s;", table, col, nt, castExpr(ft, tt, col)))
	}
	if fd != td {
		if td == "" {
			stmts = append(stmts, fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s DROP DEFAULT;", table, col))
		} else {
			stmts = append(stmts, fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s SET DEFAULT %s;", table, col, td))
		}
	}
	if fnn != tnn {
		if tnn {
			stmts = append(stmts, fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s SET NOT NULL;", table, col))
		} else {
			stmts = append(stmts, fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s DROP NOT NULL;", table, col))
		}
	}
	return stmts, len(stmts) > 0
}

// castExpr is the USING expression that turns a value of type from into one of
// type to. A plain col::to is right for almost everything, and wrong for one
// pair: a date and a timestamptz differ by a time zone, and casting between
// them reads the session's TimeZone, so the same migration run against two
// deployments would write different instants. Those two go through UTC
// explicitly — the zone a bitemporal period is recorded in — which makes the
// statement mean the same thing wherever it runs, and makes the down migration
// the exact inverse of the up as far as a day boundary allows. Going back to a
// date is lossy whatever expression does it: the time of day is gone.
func castExpr(from, to, col string) string {
	f, t := normalizeTimeType(from), normalizeTimeType(to)
	switch {
	case f == "DATE" && t == "TIMESTAMPTZ":
		return fmt.Sprintf("%s::timestamp AT TIME ZONE 'UTC'", col)
	case f == "TIMESTAMPTZ" && t == "DATE":
		return fmt.Sprintf("(%s AT TIME ZONE 'UTC')::date", col)
	}
	return fmt.Sprintf("%s::%s", col, plainType(to))
}

// normalizeTimeType folds the spellings Postgres accepts for the two types
// castExpr cares about onto one name each, so a column written either way is
// recognised.
func normalizeTimeType(t string) string {
	switch strings.ToUpper(strings.Join(strings.Fields(plainType(t)), " ")) {
	case "DATE":
		return "DATE"
	case "TIMESTAMPTZ", "TIMESTAMP WITH TIME ZONE":
		return "TIMESTAMPTZ"
	}
	return ""
}

var slugCleanRe = regexp.MustCompile(`[^a-z0-9_]+`)

func cleanSlug(s string) string {
	s = slugCleanRe.ReplaceAllString(strings.ToLower(s), "_")
	s = strings.Trim(s, "_")
	if len(s) > 40 {
		s = strings.TrimRight(s[:40], "_")
	}
	if s == "" {
		return "schema_update"
	}
	return s
}

// slug names the migration: <proto>_<change> for one obvious change in one
// proto, <proto>_update for several changes in one proto, otherwise
// schema_update.
func (p *planner) slug(touched map[string]bool) string {
	var protos []string
	for n := range touched {
		protos = append(protos, n)
	}
	sort.Strings(protos)
	if len(protos) != 1 {
		return "schema_update"
	}
	proto := protos[0]
	if len(p.primaries) == 1 && p.primaries[0].proto == proto {
		s := p.primaries[0].slug
		if p.addedProtos[proto] || p.removedProtos[proto] {
			return cleanSlug(s)
		}
		return cleanSlug(proto + "_" + s)
	}
	return cleanSlug(proto + "_update")
}
