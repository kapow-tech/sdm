package generator

import (
	"fmt"
	"strings"

	"google.golang.org/protobuf/compiler/protogen"
)

// The direct write path of an unversioned entity — (sdm.versioned) = false.
//
// Everything that makes the typed-versioned layout what it is lives in the
// history table and the two triggers, and an unversioned entity has neither:
// its current table(s) are the whole of it, written by the statements below.
// What it keeps is the typing — the column types, the CHECKs, the NOT NULLs,
// the UNIQUEs, the foreign keys and the indexes are the same ones a versioned
// entity's current table gets, derived from the same annotations.
//
// So the read half is shared with the versioned path (Get, List, Count are
// built once, from the same column list), and only the writes differ: four
// verbs instead of propose / approve / apply, one statement per current table
// per verb.

// typedPlainVerb is one of the four direct writes, used to keep the statement,
// its doc and the repo method describing the same thing.
type typedPlainVerb struct {
	Name string // Insert, Update, Upsert, Delete
	Kind string // the sqlc result kind
}

// buildTypedPlainWrites fills in the direct-write statements of an unversioned
// entity: Insert, Update, Upsert and Delete, once for the shared table and
// once for the private tier when there is one.
//
// The private statements are separate rather than one statement writing both
// tables, for the same reason the versioned path applies the two tiers
// separately: the private tier has its own table because it is written, read
// and dropped on its own terms, and the repo runs the pair in one transaction.
func buildTypedPlainWrites(msg *protogen.Message, n typedNames, pk *protogen.Field, q *typedQueries) {
	q.InsertRow = typedPlainInsert(msg, n, pk, false)
	q.UpdateRow = typedPlainUpdate(msg, n, pk, false)
	q.UpsertRow = typedPlainUpsert(msg, n, pk, false)
	q.DeleteRow = typedPlainDelete(n, pk, false)
	if !n.Kind.hasPrivate() {
		return
	}
	ins := typedPlainInsert(msg, n, pk, true)
	upd := typedPlainUpdate(msg, n, pk, true)
	ups := typedPlainUpsert(msg, n, pk, true)
	del := typedPlainDelete(n, pk, true)
	q.InsertPriv, q.UpdatePriv, q.UpsertPriv, q.DeletePriv = &ins, &upd, &ups, &del
}

// typedPlainTable names the table one of these statements writes and how it is
// described in a doc comment.
func typedPlainTable(n typedNames, private bool) (table, what string) {
	if private {
		return n.Private, "the (sdm.pii) tier of one " + n.Model
	}
	if n.Kind.hasPrivate() {
		return n.Table, "the shared tier of one " + n.Model
	}
	return n.Table, "one " + n.Model
}

// typedPlainColumns lists the columns one current table is written with, in
// the order the repo binds them: the primary key first, then this tier's
// fields in proto declaration order, then tx_hash and remark on the shared
// table. The private tier has neither — they describe where the row came from,
// which is a property of the object and not of the tier.
func typedPlainColumns(msg *protogen.Message, n typedNames, pk *protogen.Field, private bool) []string {
	cols := []string{string(pk.Desc.Name())}
	for _, f := range typedTierFields(msg, private) {
		cols = append(cols, string(f.Desc.Name()))
	}
	if !private {
		cols = append(cols, "tx_hash", "remark")
	}
	return cols
}

// typedPlainBinds renders the VALUES list matching typedPlainColumns. A field
// with an (sdm.sql_type) override is cast, exactly as the versioned INSERT
// casts it, so char(3) and numeric(78,0) columns take the proto type's value.
func typedPlainBinds(msg *protogen.Message, n typedNames, pk *protogen.Field, private bool) []string {
	binds := []string{typedBindExpr(pk, 1)}
	arg := 1
	for _, f := range typedTierFields(msg, private) {
		arg++
		binds = append(binds, typedBindExpr(f, arg))
	}
	if !private {
		binds = append(binds, fmt.Sprintf("$%d", arg+1), fmt.Sprintf("$%d", arg+2))
	}
	return binds
}

func typedPlainInsert(msg *protogen.Message, n typedNames, pk *protogen.Field, private bool) typedQuery {
	table, what := typedPlainTable(n, private)
	cols := typedPlainColumns(msg, n, pk, private)
	w := &sqlWriter{}
	w.P("INSERT INTO ", table, " (")
	w.P("  ", strings.Join(cols, ", "))
	w.P(") VALUES (")
	w.P("  ", strings.Join(typedPlainBinds(msg, n, pk, private), ", "))
	w.P(");")
	return typedQuery{
		Name: "Insert" + typedPlainSuffix(n, private),
		Kind: "exec",
		Doc: []string{
			"Writes " + what + ". The object must not exist: a second insert of the",
			"same primary key is a unique violation, which is what tells a caller",
			"that it does — Upsert is the one that does not mind.",
		},
		SQL: w.String(),
	}
}

func typedPlainUpdate(msg *protogen.Message, n typedNames, pk *protogen.Field, private bool) typedQuery {
	table, what := typedPlainTable(n, private)
	cols := typedPlainColumns(msg, n, pk, private)
	binds := typedPlainBinds(msg, n, pk, private)
	w := &sqlWriter{}
	w.P("UPDATE ", table, " SET")
	sets := make([]string, 0, len(cols)-1)
	for i := 1; i < len(cols); i++ {
		sets = append(sets, cols[i]+" = "+binds[i])
	}
	w.P("       ", strings.Join(sets, ",\n       "))
	w.P(" WHERE ", n.PKCol, " = ", binds[0], ";")
	return typedQuery{
		Name: "Update" + typedPlainSuffix(n, private),
		Kind: "execrows",
		Doc: []string{
			"Replaces the values of " + what + ", which has to exist: it affects no",
			"rows otherwise, and the repo reports that as sdm.ErrNoSuchObject rather",
			"than silently writing nothing.",
		},
		SQL: w.String(),
	}
}

func typedPlainUpsert(msg *protogen.Message, n typedNames, pk *protogen.Field, private bool) typedQuery {
	table, what := typedPlainTable(n, private)
	cols := typedPlainColumns(msg, n, pk, private)
	binds := typedPlainBinds(msg, n, pk, private)
	w := &sqlWriter{}
	w.P("INSERT INTO ", table, " (")
	w.P("  ", strings.Join(cols, ", "))
	w.P(") VALUES (")
	w.P("  ", strings.Join(binds, ", "))
	w.P(")")
	w.P("    ON CONFLICT (", n.PKCol, ") DO UPDATE SET")
	sets := make([]string, 0, len(cols)-1)
	for i := 1; i < len(cols); i++ {
		sets = append(sets, cols[i]+" = EXCLUDED."+cols[i])
	}
	w.P("       ", strings.Join(sets, ",\n       "), ";")
	return typedQuery{
		Name: "Upsert" + typedPlainSuffix(n, private),
		Kind: "exec",
		Doc: []string{
			"Writes " + what + " whether or not it is there already: insert when it",
			"is not, replace its values when it is. The conflict is taken on the",
			"primary key only, so a row that collides on another UNIQUE column is",
			"still an error — that is a different object with the same value in it.",
		},
		SQL: w.String(),
	}
}

func typedPlainDelete(n typedNames, pk *protogen.Field, private bool) typedQuery {
	table, what := typedPlainTable(n, private)
	w := &sqlWriter{}
	w.P("DELETE FROM ", table)
	w.P(" WHERE ", n.PKCol, " = ", typedBindExpr(pk, 1), ";")
	doc := []string{
		"Deletes " + what + ". Gone is gone: an unversioned entity keeps no history,",
		"so nothing here can be read back afterwards.",
	}
	if private {
		doc = append(doc,
			"",
			"The repo deletes this tier first and does not mind finding no row: the",
			"object's existence is the shared row, and this one may already have been",
			"dropped on its own.")
	}
	return typedQuery{
		Name: "Delete" + typedPlainSuffix(n, private),
		Kind: "execrows",
		Doc:  doc,
		SQL:  w.String(),
	}
}

// typedPlainSuffix is the statement-name suffix identifying the table: Account
// or AccountPrivate.
func typedPlainSuffix(n typedNames, private bool) string {
	if private {
		return n.Model + "Private"
	}
	return n.Model
}

// ─────────────────────────────────────────────────────────────────────────────
// Repo
// ─────────────────────────────────────────────────────────────────────────────

// generateTypedPlainWrites emits the write half of an unversioned entity's
// repo: Insert, Update, Upsert and Delete. The read half — Get, List, Count —
// is emitted by the shared path, because it is the same code reading the same
// current tables.
func generateTypedPlainWrites(g *protogen.GeneratedFile, msg *protogen.Message, n typedNames, pk *protogen.Field) {
	model := n.Model
	q := buildTypedQueries(msg, n)
	keyType := typedKeyGoType(pk)
	keyParam := lowerFirst(pk.GoName)

	// One helper per verb, so the four methods below are each a few lines and
	// the two-table case is written once.
	g.P("// ", lowerFirst(model), "WriteArgs binds one current row of ", n.Table, ": the")
	g.P("// primary key, this tier's values, then the transaction and remark the")
	g.P("// caller gave with sdm.WithTxHash and sdm.WithRemark.")
	g.P("func ", lowerFirst(model), "WriteArgs(m *", model, ", o sdm.ProposeOptions) ([]any, error) {")
	for _, f := range typedTierFields(msg, false) {
		typedBindPre(g, f, "m", "nil, err")
	}
	g.P("  return []any{")
	g.P("    ", typedBindExprGo(pk, "m"), ",")
	for _, f := range typedTierFields(msg, false) {
		g.P("    ", typedBindExprGo(f, "m"), ",")
	}
	g.P("    o.TxHash, o.Remark,")
	g.P("  }, nil")
	g.P("}")
	g.P()
	if n.Kind.hasPrivate() {
		g.P("// ", lowerFirst(model), "PrivateWriteArgs binds one row of ", n.Private, ".")
		g.P("func ", lowerFirst(model), "PrivateWriteArgs(m *", model, ") ([]any, error) {")
		for _, f := range typedTierFields(msg, true) {
			typedBindPre(g, f, "m", "nil, err")
		}
		g.P("  return []any{")
		g.P("    ", typedBindExprGo(pk, "m"), ",")
		for _, f := range typedTierFields(msg, true) {
			g.P("    ", typedBindExprGo(f, "m"), ",")
		}
		g.P("  }, nil")
		g.P("}")
		g.P()
	}

	// ── Insert ──────────────────────────────────────────────────────────────
	g.P("// Insert writes a new ", model, ". ", typedPlainTables(n))
	g.P("//")
	g.P("// It fails if the object is already there, or if any of its columns refuse")
	g.P("// the value: the CHECKs, NOT NULLs, UNIQUEs and foreign keys of the current")
	g.P("// table", plural(n.Kind.hasPrivate()), " are the whole of what guards ", article(model), " ", model, " — there is no")
	g.P("// proposal for anyone to reject first, because ", model, " is")
	g.P("// (sdm.versioned) = false.")
	g.P("//")
	g.P("// sdm.WithTxHash(h) and sdm.WithRemark(s) record where the row came from.")
	g.P("// Nothing else in sdm.ProposeOptions applies here: the others describe a")
	g.P("// version, and this entity has none.")
	g.P("func (r *", model, "Repo) Insert(ctx context.Context, m *", model, ", opts ...sdm.ProposeOption) error {")
	generateTypedPlainBody(g, n, pk, q.InsertRow, q.InsertPriv, false)
	g.P("}")
	g.P()

	// ── Update ──────────────────────────────────────────────────────────────
	g.P("// Update replaces the values of one ", model, " that exists, reporting")
	g.P("// sdm.ErrNoSuchObject when it does not.")
	if n.Kind.hasPrivate() {
		g.P("//")
		g.P("// The shared row is what says the object exists, so that is the row count")
		g.P("// it reports on; the private row is written with it and a missing one is")
		g.P("// not an error here. Insert and Upsert write both, so the pair only comes")
		g.P("// apart if something dropped one tier on its own.")
	}
	g.P("func (r *", model, "Repo) Update(ctx context.Context, m *", model, ", opts ...sdm.ProposeOption) error {")
	generateTypedPlainBody(g, n, pk, q.UpdateRow, q.UpdatePriv, true)
	g.P("}")
	g.P()

	// ── Upsert ──────────────────────────────────────────────────────────────
	g.P("// Upsert writes one ", model, " whether or not it is there already. The")
	g.P("// conflict is taken on the primary key alone: a row that collides on another")
	g.P("// UNIQUE column is a different object holding that value, and that is still")
	g.P("// an error.")
	g.P("func (r *", model, "Repo) Upsert(ctx context.Context, m *", model, ", opts ...sdm.ProposeOption) error {")
	generateTypedPlainBody(g, n, pk, q.UpsertRow, q.UpsertPriv, false)
	g.P("}")
	g.P()

	// ── Delete ──────────────────────────────────────────────────────────────
	g.P("// Delete removes one ", model, ", reporting sdm.ErrNoSuchObject when there was")
	g.P("// nothing to remove. ", model, " keeps no history, so the row is gone: that is")
	g.P("// what (sdm.versioned) = false buys and costs.")
	g.P("func (r *", model, "Repo) Delete(ctx context.Context, ", keyParam, " ", keyType, ") error {")
	if n.Kind.hasPrivate() {
		g.P("  var affected int64")
		g.P("  err := sdmTypedTx(ctx, r.db, func(tx pgx.Tx) error {")
		g.P("    if _, err := tx.Exec(ctx, ", q.DeletePriv.GoConst(), ", ", typedKeyArgExpr(pk, keyParam), "); err != nil { return err }")
		g.P("    tag, err := tx.Exec(ctx, ", q.DeleteRow.GoConst(), ", ", typedKeyArgExpr(pk, keyParam), ")")
		g.P("    if err != nil { return err }")
		g.P("    affected = tag.RowsAffected()")
		g.P("    return nil")
		g.P("  })")
		g.P("  if err != nil { return sdmTypedErr(err) }")
	} else {
		g.P("  tag, err := r.db.Exec(ctx, ", q.DeleteRow.GoConst(), ", ", typedKeyArgExpr(pk, keyParam), ")")
		g.P("  if err != nil { return sdmTypedErr(err) }")
		g.P("  affected := tag.RowsAffected()")
	}
	g.P("  if affected == 0 {")
	g.P("    return fmt.Errorf(\"%w: ", n.Table, " %v\", sdm.ErrNoSuchObject, ", keyParam, ")")
	g.P("  }")
	g.P("  return nil")
	g.P("}")
	g.P()
}

// generateTypedPlainBody emits the body shared by Insert, Update and Upsert:
// bind the row, run the shared statement and the private one in the same
// transaction, and report a missing object when checkRows asks for it.
func generateTypedPlainBody(g *protogen.GeneratedFile, n typedNames, pk *protogen.Field, shared typedQuery, priv *typedQuery, checkRows bool) {
	model := n.Model
	lower := lowerFirst(model)
	g.P("  o := sdm.ApplyProposeOptions(opts)")
	g.P("  args, err := ", lower, "WriteArgs(m, o)")
	g.P("  if err != nil { return err }")
	if priv != nil {
		g.P("  privArgs, err := ", lower, "PrivateWriteArgs(m)")
		g.P("  if err != nil { return err }")
	}
	if checkRows {
		g.P("  var affected int64")
	}
	if priv != nil {
		g.P("  if err := sdmTypedTx(ctx, r.db, func(tx pgx.Tx) error {")
		if checkRows {
			g.P("    tag, err := tx.Exec(ctx, ", shared.GoConst(), ", args...)")
			g.P("    if err != nil { return err }")
			g.P("    affected = tag.RowsAffected()")
		} else {
			g.P("    if _, err := tx.Exec(ctx, ", shared.GoConst(), ", args...); err != nil { return err }")
		}
		if checkRows {
			// err is already in scope from the shared statement above.
			g.P("    _, err = tx.Exec(ctx, ", priv.GoConst(), ", privArgs...)")
		} else {
			g.P("    _, err := tx.Exec(ctx, ", priv.GoConst(), ", privArgs...)")
		}
		g.P("    return err")
		g.P("  }); err != nil { return sdmTypedErr(err) }")
	} else {
		if checkRows {
			g.P("  tag, err := r.db.Exec(ctx, ", shared.GoConst(), ", args...)")
			g.P("  if err != nil { return sdmTypedErr(err) }")
			g.P("  affected = tag.RowsAffected()")
		} else {
			g.P("  if _, err := r.db.Exec(ctx, ", shared.GoConst(), ", args...); err != nil { return sdmTypedErr(err) }")
		}
	}
	if checkRows {
		g.P("  if affected == 0 {")
		g.P("    return fmt.Errorf(\"%w: ", n.Table, " %v\", sdm.ErrNoSuchObject, ", typedBindExprGo(pk, "m"), ")")
		g.P("  }")
	}
	g.P("  return nil")
}

// typedPlainTables says which tables one of these writes touches, for the doc
// comment.
func typedPlainTables(n typedNames) string {
	if n.Kind.hasPrivate() {
		return "Both current tables are written in one transaction."
	}
	return "One statement, one table."
}
