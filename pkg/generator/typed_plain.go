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
// its current table is the whole of it, written by the statements below. What
// it keeps is the typing — the column types, the CHECKs, the NOT NULLs, the
// UNIQUEs, the foreign keys and the indexes are the same ones a versioned
// entity's current table gets, derived from the same annotations.
//
// So the read half is shared with the versioned path (Get, List and Count are
// built once, from the same column list), and only the writes differ: four
// verbs instead of a workflow, one statement each.
//
// (sdm.pii) makes no difference here. There is one table either way, the
// private columns are columns of it, and an entity with no versions has no
// chain step for them to be kept off.

// buildTypedPlainWrites fills in the direct-write statements of an unversioned
// entity: Insert, Update, Upsert and Delete.
func buildTypedPlainWrites(msg *protogen.Message, n typedNames, pk *protogen.Field, q *typedQueries) {
	q.InsertRow = typedPlainInsert(msg, n, pk)
	q.UpdateRow = typedPlainUpdate(msg, n, pk)
	q.UpsertRow = typedPlainUpsert(msg, n, pk)
	q.DeleteRow = typedPlainDelete(n, pk)
}

// typedPlainColumns lists the columns the current table is written with, in
// the order the repo binds them: the primary key first, then every field in
// proto declaration order, then tx_hash and remark — where the row came from,
// which an unversioned entity has no history row to record.
func typedPlainColumns(msg *protogen.Message, pk *protogen.Field) []string {
	cols := []string{string(pk.Desc.Name())}
	for _, f := range typedSnapshotFields(msg) {
		cols = append(cols, string(f.Desc.Name()))
	}
	return append(cols, "tx_hash", "remark")
}

// typedPlainBinds renders the VALUES list matching typedPlainColumns. A field
// with an (sdm.sql_type) override is cast, exactly as the versioned INSERT
// casts it, so char(3) and numeric(78,0) columns take the proto type's value.
func typedPlainBinds(msg *protogen.Message, pk *protogen.Field) []string {
	binds := []string{typedBindExpr(pk, 1)}
	arg := 1
	for _, f := range typedSnapshotFields(msg) {
		arg++
		binds = append(binds, typedBindExpr(f, arg))
	}
	return append(binds, fmt.Sprintf("$%d", arg+1), fmt.Sprintf("$%d", arg+2))
}

func typedPlainInsert(msg *protogen.Message, n typedNames, pk *protogen.Field) typedQuery {
	cols := typedPlainColumns(msg, pk)
	w := &sqlWriter{}
	w.P("INSERT INTO ", n.Table, " (")
	w.P("  ", strings.Join(cols, ", "))
	w.P(") VALUES (")
	w.P("  ", strings.Join(typedPlainBinds(msg, pk), ", "))
	w.P(");")
	return typedQuery{
		Name: "Insert" + n.Model,
		Kind: "exec",
		Doc: []string{
			"Writes one " + n.Model + ". The object must not exist: a second insert of",
			"the same primary key is a unique violation, which is what tells a caller",
			"that it does — Upsert is the one that does not mind.",
		},
		SQL: w.String(),
	}
}

func typedPlainUpdate(msg *protogen.Message, n typedNames, pk *protogen.Field) typedQuery {
	cols := typedPlainColumns(msg, pk)
	binds := typedPlainBinds(msg, pk)
	w := &sqlWriter{}
	w.P("UPDATE ", n.Table, " SET")
	sets := make([]string, 0, len(cols)-1)
	for i := 1; i < len(cols); i++ {
		sets = append(sets, cols[i]+" = "+binds[i])
	}
	w.P("       ", strings.Join(sets, ",\n       "))
	w.P(" WHERE ", n.PKCol, " = ", binds[0], ";")
	return typedQuery{
		Name: "Update" + n.Model,
		Kind: "execrows",
		Doc: []string{
			"Replaces the values of one " + n.Model + ", which has to exist: it affects",
			"no rows otherwise, and the repo reports that as sdm.ErrNoSuchObject rather",
			"than silently writing nothing.",
		},
		SQL: w.String(),
	}
}

func typedPlainUpsert(msg *protogen.Message, n typedNames, pk *protogen.Field) typedQuery {
	cols := typedPlainColumns(msg, pk)
	binds := typedPlainBinds(msg, pk)
	w := &sqlWriter{}
	w.P("INSERT INTO ", n.Table, " (")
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
		Name: "Upsert" + n.Model,
		Kind: "exec",
		Doc: []string{
			"Writes one " + n.Model + " whether or not it is there already: insert when",
			"it is not, replace its values when it is. The conflict is taken on the",
			"primary key only, so a row that collides on another UNIQUE column is",
			"still an error — that is a different object with the same value in it.",
		},
		SQL: w.String(),
	}
}

func typedPlainDelete(n typedNames, pk *protogen.Field) typedQuery {
	w := &sqlWriter{}
	w.P("DELETE FROM ", n.Table)
	w.P(" WHERE ", n.PKCol, " = ", typedBindExpr(pk, 1), ";")
	return typedQuery{
		Name: "Delete" + n.Model,
		Kind: "execrows",
		Doc: []string{
			"Deletes one " + n.Model + ". Gone is gone: an unversioned entity keeps no",
			"history, so nothing here can be read back afterwards.",
		},
		SQL: w.String(),
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Repo
// ─────────────────────────────────────────────────────────────────────────────

// generateTypedPlainWrites emits the write half of an unversioned entity's
// repo: Insert, Update, Upsert and Delete. The read half — Get, List, Count —
// is emitted by the shared path, because it is the same code reading the same
// current table.
func generateTypedPlainWrites(g *protogen.GeneratedFile, msg *protogen.Message, n typedNames, pk *protogen.Field) {
	model := n.Model
	lower := lowerFirst(model)
	q := buildTypedQueries(msg, n)
	keyType := typedKeyGoType(pk)
	keyParam := lowerFirst(pk.GoName)

	g.P("// ", lower, "WriteArgs binds one row of ", n.Table, ": the primary key,")
	g.P("// every value, then the transaction and remark the caller gave with")
	g.P("// sdm.WithTxHash and sdm.WithRemark.")
	g.P("func ", lower, "WriteArgs(m *", model, ", o sdm.WriteOptions) ([]any, error) {")
	for _, f := range typedSnapshotFields(msg) {
		typedBindPre(g, f, "m", "nil, err")
	}
	g.P("  return []any{")
	g.P("    ", typedBindExprGo(pk, "m"), ",")
	for _, f := range typedSnapshotFields(msg) {
		g.P("    ", typedBindExprGo(f, "m"), ",")
	}
	g.P("    o.TxHash, o.Remark,")
	g.P("  }, nil")
	g.P("}")
	g.P()

	// ── Insert ──────────────────────────────────────────────────────────────
	g.P("// Insert writes a new ", model, ": one statement, one table.")
	g.P("//")
	g.P("// It fails if the object is already there, or if any of its columns refuse")
	g.P("// the value: the CHECKs, NOT NULLs, UNIQUEs and foreign keys of the current")
	g.P("// table are the whole of what guards ", article(model), " ", model, " — there is no draft for")
	g.P("// anyone to decide on first, because ", model, " is (sdm.versioned) = false.")
	g.P("//")
	g.P("// sdm.WithTxHash(h) and sdm.WithRemark(s) record where the row came from.")
	g.P("// Nothing else in sdm.WriteOptions applies here: the others describe a")
	g.P("// version, and this entity has none.")
	g.P("func (r *", model, "Repo) Insert(ctx context.Context, m *", model, ", opts ...sdm.WriteOption) error {")
	generateTypedPlainBody(g, n, pk, q.InsertRow, false)
	g.P("}")
	g.P()

	// ── Update ──────────────────────────────────────────────────────────────
	g.P("// Update replaces the values of one ", model, " that exists, reporting")
	g.P("// sdm.ErrNoSuchObject when it does not.")
	g.P("func (r *", model, "Repo) Update(ctx context.Context, m *", model, ", opts ...sdm.WriteOption) error {")
	generateTypedPlainBody(g, n, pk, q.UpdateRow, true)
	g.P("}")
	g.P()

	// ── Upsert ──────────────────────────────────────────────────────────────
	g.P("// Upsert writes one ", model, " whether or not it is there already. The")
	g.P("// conflict is taken on the primary key alone: a row that collides on another")
	g.P("// UNIQUE column is a different object holding that value, and that is still")
	g.P("// an error.")
	g.P("func (r *", model, "Repo) Upsert(ctx context.Context, m *", model, ", opts ...sdm.WriteOption) error {")
	generateTypedPlainBody(g, n, pk, q.UpsertRow, false)
	g.P("}")
	g.P()

	// ── Delete ──────────────────────────────────────────────────────────────
	g.P("// Delete removes one ", model, ", reporting sdm.ErrNoSuchObject when there was")
	g.P("// nothing to remove. ", model, " keeps no history, so the row is gone: that is")
	g.P("// what (sdm.versioned) = false buys and costs.")
	g.P("func (r *", model, "Repo) Delete(ctx context.Context, ", keyParam, " ", keyType, ") error {")
	g.P("  tag, err := r.db.Exec(ctx, ", q.DeleteRow.GoConst(), ", ", typedKeyArgExpr(pk, keyParam), ")")
	g.P("  if err != nil { return sdmTypedErr(err) }")
	g.P("  if tag.RowsAffected() == 0 {")
	g.P("    return fmt.Errorf(\"%w: ", n.Table, " %v\", sdm.ErrNoSuchObject, ", keyParam, ")")
	g.P("  }")
	g.P("  return nil")
	g.P("}")
	g.P()
}

// generateTypedPlainBody emits the body shared by Insert, Update and Upsert:
// bind the row, run the statement, and report a missing object when checkRows
// asks for it.
func generateTypedPlainBody(g *protogen.GeneratedFile, n typedNames, pk *protogen.Field, stmt typedQuery, checkRows bool) {
	g.P("  o := sdm.ApplyWriteOptions(opts)")
	g.P("  args, err := ", lowerFirst(n.Model), "WriteArgs(m, o)")
	g.P("  if err != nil { return err }")
	if checkRows {
		g.P("  tag, err := r.db.Exec(ctx, ", stmt.GoConst(), ", args...)")
		g.P("  if err != nil { return sdmTypedErr(err) }")
		g.P("  if tag.RowsAffected() == 0 {")
		g.P("    return fmt.Errorf(\"%w: ", n.Table, " %v\", sdm.ErrNoSuchObject, ", typedBindExprGo(pk, "m"), ")")
		g.P("  }")
	} else {
		g.P("  if _, err := r.db.Exec(ctx, ", stmt.GoConst(), ", args...); err != nil { return sdmTypedErr(err) }")
	}
	g.P("  return nil")
}
