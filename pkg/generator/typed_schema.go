package generator

import (
	"fmt"
	"strings"

	"google.golang.org/protobuf/compiler/protogen"
)

// The DDL of the typed-versioned storage mode. Built as SchemaObjects, exactly
// like the chain layout in sql.go, so the schema file, the per-proto
// migrations and the declarative diff all read from one description of the
// database and a new field reaches the current table and the history table in
// the same migration.
//
// Two tables per versioned entity:
//
//	<name>s          one denormalized row per object: the values of the version
//	                 in effect, both tiers together, plus which version it is
//	<name>s_history  one row per version: the same columns, plus the version's
//	                 own lifecycle and the trail of what was done to it
//
// An unversioned entity ((sdm.versioned) = false) is that shape with the
// lifecycle removed: the current table without its version column, the same
// column and index annotations on it, and nothing else.
//
// The current table is derived data. Only the generated ApplyStep writes it,
// and a trigger refuses any row that does not hold the values of the version
// it names.

// typedStatuses is the version_status set the history table's CHECK constraint
// permits.
//
// Four, and they are about the version and nothing else. How far a transaction
// has got belongs to the application's outbox, which sdm knows nothing about;
// what the application thinks the object is doing belongs to its own
// (sdm.app_status) column.
var typedStatuses = []string{"DRAFT", "EFFECTIVE", "SUPERSEDED", "REJECTED"}

// typedPendingStatuses are the two statuses a version can be in while the
// object has nothing in effect: DRAFT, and REJECTED for the version that was
// the last thing to happen to an object that never took effect.
//
// They are what the pending pick looks at — the draft first, else the latest
// rejection — and the predicate of the partial index that makes that pick an
// index read rather than a scan of the whole history.
var typedPendingStatuses = []string{"DRAFT", "REJECTED"}

// typedTransitions are the only version_status changes the guard permits, as
// (from, to) pairs. Everything else — including every move out of SUPERSEDED
// or REJECTED — is refused.
var typedTransitions = [][2]string{
	{"DRAFT", "EFFECTIVE"},
	{"DRAFT", "REJECTED"},
	{"EFFECTIVE", "SUPERSEDED"},
}

// SQLSTATEs the generated triggers raise. The repo maps each one onto a
// sentinel error, so a caller distinguishes "no such version" from "the data
// is frozen" without matching on a message.
const (
	typedErrcodeNoVersion  = "SD001" // no history row for this (id, version)
	typedErrcodeStale      = "SD002" // the object moved on since base_version
	typedErrcodeTransition = "SD003" // not an allowed version_status change
	typedErrcodeFrozen     = "SD004" // data edited after the workflow ended
	typedErrcodeMismatch   = "SD005" // current row differs from its version
	typedErrcodeTxHashes   = "SD006" // tx_hashes rewritten rather than appended
	typedErrcodeActions    = "SD007" // actions rewritten rather than appended
)

// sqlList renders a SQL string list for an IN predicate.
func sqlList(vals []string) string {
	quoted := make([]string, len(vals))
	for i, v := range vals {
		quoted[i] = "'" + v + "'"
	}
	return strings.Join(quoted, ", ")
}

// buildTypedMessageObjects builds the DDL of one entity under the
// typed-versioned storage mode.
func buildTypedMessageObjects(msg *protogen.Message, opts Options) []SchemaObject {
	n := newTypedNames(msg)
	pk := typedPKField(msg)
	if pk == nil {
		// ValidateTypedStorage reports this; emitting nothing keeps the
		// generator from panicking when a caller skipped validation.
		return nil
	}

	var objs []SchemaObject

	// ── Current table ─────────────────────────────────────────────────────
	objs = append(objs, typedCurrentTable(msg, n, pk))

	// ── History table ─────────────────────────────────────────────────────
	if n.Versioned {
		objs = append(objs, typedHistoryTable(msg, n, pk))
	}

	// ── Indexes ───────────────────────────────────────────────────────────
	// Every column the filter offers gets one, on the current table:
	// (sdm.query_index) because that is what it asks for, and
	// (sdm.references) because Postgres does not index a foreign key and the
	// filter offers the column all the same. A column carrying both yields
	// one index, not two — seen is what keeps the second from being emitted
	// under the same name.
	//
	// (sdm.unique) needs none: its UNIQUE constraint is an index already.
	seen := map[string]bool{}
	for _, field := range msg.Fields {
		o := getFieldOptions(field)
		if !o.QueryIndex && o.References == "" {
			continue
		}
		if field == pk {
			// Already indexed, by being the primary key.
			continue
		}
		col := string(field.Desc.Name())
		name := fmt.Sprintf("%s_%s_idx", n.Table, col)
		if seen[name] {
			continue
		}
		seen[name] = true
		w := &sqlWriter{}
		w.P("CREATE INDEX IF NOT EXISTS ", name, " ON ", n.Table, " (", col, ");")
		objs = append(objs, indexObject(name, n.Table, w.String()))
	}

	if !n.Versioned {
		// No lifecycle: no draft to keep one of, no periods to look up by
		// date, and nothing for a trigger to defend. The current table is
		// written directly, with its own constraints doing the work.
		return objs
	}

	// One open draft per object. The repo turns the resulting unique
	// violation into ErrDraftOpen, and every read of the open draft is a
	// lookup on this index.
	w := &sqlWriter{}
	w.P("CREATE UNIQUE INDEX IF NOT EXISTS ", n.OpenIndex())
	w.P("  ON ", n.History, " (", n.PKCol, ")")
	w.P("  WHERE version_status = 'DRAFT';")
	objs = append(objs, indexObject(n.OpenIndex(), n.History, w.String()))

	// Backs AsOf: the version whose effective period covers an instant.
	w = &sqlWriter{}
	w.P("CREATE INDEX IF NOT EXISTS ", n.AsOfIndex())
	w.P("  ON ", n.History, " (", n.PKCol, ", effective_from DESC)")
	w.P("  WHERE version_status IN ('EFFECTIVE', 'SUPERSEDED');")
	objs = append(objs, indexObject(n.AsOfIndex(), n.History, w.String()))

	// Backs the pending row: the one version a read shows an object by when it
	// has nothing in effect. The column list is the order the pick is made in
	// — the draft before a rejection, the latest rejection first — so the pick
	// is a scan of this index and not a sort, and the predicate keeps it off
	// every version whose outcome is already in the current table.
	//
	// There are no per-column indexes beside it. The pick is made before the
	// filter is applied, on purpose: narrowing first could pick a rejection
	// where the unfiltered read would have picked the draft, and then a page
	// would hold a row that is not the one the object is shown by. So the
	// filter is applied to the row that was picked, and the set it runs over
	// is the work in progress — bounded by that, not by the size of the table.
	w = &sqlWriter{}
	w.P("CREATE INDEX IF NOT EXISTS ", n.PendingIndex())
	w.P("  ON ", n.History, " (", n.PKCol, ", (version_status = 'REJECTED'), version DESC)")
	w.P("  WHERE version_status IN (", sqlList(typedPendingStatuses), ");")
	objs = append(objs, indexObject(n.PendingIndex(), n.History, w.String()))

	// And the rejections on their own, for the pick List adds to the current
	// table. Its predicate is the narrower one on purpose: a read looking only
	// for refusals has to seek them, not filter a wider set, or it ends up
	// scanning every version there is.
	w = &sqlWriter{}
	w.P("CREATE INDEX IF NOT EXISTS ", n.RejectedIndex())
	w.P("  ON ", n.History, " (", n.PKCol, ", version DESC)")
	w.P("  WHERE version_status = 'REJECTED';")
	objs = append(objs, indexObject(n.RejectedIndex(), n.History, w.String()))

	// ── Triggers ──────────────────────────────────────────────────────────
	objs = append(objs, typedGuardFunction(msg, n, pk))
	w = &sqlWriter{}
	w.P("DROP TRIGGER IF EXISTS ", n.GuardTrigger(), " ON ", n.History, ";")
	w.P("CREATE TRIGGER ", n.GuardTrigger())
	w.P("BEFORE INSERT OR UPDATE ON ", n.History)
	w.P("FOR EACH ROW EXECUTE FUNCTION ", n.GuardFn(), "();")
	objs = append(objs, triggerObject(n.GuardTrigger(), n.History, w.String()))

	objs = append(objs, typedCheckFunction(msg, n))
	w = &sqlWriter{}
	w.P("DROP TRIGGER IF EXISTS ", n.CheckTrigger(), " ON ", n.Table, ";")
	w.P("CREATE TRIGGER ", n.CheckTrigger())
	w.P("BEFORE INSERT OR UPDATE ON ", n.Table)
	w.P("FOR EACH ROW EXECUTE FUNCTION ", n.CheckFn(), "();")
	objs = append(objs, triggerObject(n.CheckTrigger(), n.Table, w.String()))

	return objs
}

// indexObject wraps an index's CREATE in a SchemaObject.
func indexObject(name, table, create string) SchemaObject {
	return SchemaObject{
		Kind:   KindIndex,
		Name:   name,
		Table:  table,
		Create: create,
		Drop:   "DROP INDEX IF EXISTS " + name + ";",
	}
}

// typedCurrentTable builds <name>s: one denormalized row per object, holding
// the values of the version in effect and saying which version that is.
//
// Both tiers are here. An (sdm.pii) column is nullable whatever the field
// says, because an organisation that does not hold a version's private values
// has nothing to put there — the same reason it is nullable in the history
// table. The shared columns keep their declared nullability.
//
// A versioned entity's row has no tx_hash and no remark. The version number
// names the history row, and that row holds the transactions the version went
// through and whatever note travelled with it; copying either here would be
// two places to disagree.
//
// An unversioned entity's table is this with tx_hash and remark in place of
// the version column: there is no history row for it to name, so what a plain
// row knows about where it came from has to be on the row.
func typedCurrentTable(msg *protogen.Message, n typedNames, pk *protogen.Field) SchemaObject {
	cols := []ColumnDef{typedColumnDef(pk, false)}
	for _, f := range typedSnapshotFields(msg) {
		cols = append(cols, typedColumnDef(f, typedIsPrivateField(n.Kind, f)))
	}
	if n.Versioned {
		cols = append(cols, ColumnDef{"version", "INTEGER NOT NULL"})
	} else {
		// An unversioned entity has no history row to hold these, so they
		// stay on the row: a plain table may still be written from a chain
		// transaction, and the note that came with it is worth keeping next
		// to the values it changed.
		cols = append(cols,
			ColumnDef{"tx_hash", "BYTEA"},
			ColumnDef{"remark", "TEXT"},
		)
	}

	constraints := []string{fmt.Sprintf("PRIMARY KEY (%s)", n.PKCol)}
	for _, f := range msg.Fields {
		o := getFieldOptions(f)
		col := string(f.Desc.Name())
		// The primary key needs no UNIQUE of its own, but it may well carry a
		// foreign key: a child entity keyed by its parent's id is how "one of
		// these per parent" is said, and the key being the reference is the
		// whole point of it.
		if o.Unique && f != pk {
			constraints = append(constraints, fmt.Sprintf("UNIQUE (%s)", col))
		}
		if o.References != "" {
			refTable, refCol := typedParseReference(o.References)
			constraints = append(constraints,
				fmt.Sprintf("FOREIGN KEY (%s) REFERENCES %s(%s)", col, refTable, refCol))
		}
	}
	return tableObject(n.Table, cols, constraints, false)
}

// typedHistoryTable builds <name>s_history: one row per version, holding the
// full typed snapshot of both tiers plus the version's own lifecycle.
//
// Every (sdm.pii) column is nullable here whatever the field says. Workflows
// run on chain and every organisation records every step, but only the
// organisation that proposed a version holds its private values: NULL is how
// the others record not holding them.
//
// No uniqueness or foreign-key constraints are placed on the snapshot: the
// table holds many versions of the same object, and a version that was
// rejected must be storable whatever it says.
func typedHistoryTable(msg *protogen.Message, n typedNames, pk *protogen.Field) SchemaObject {
	cols := []ColumnDef{
		typedColumnDef(pk, false),
		{"version", "INTEGER NOT NULL"},
		// NULL for the first version of an object: it was based on nothing.
		{"base_version", "INTEGER"},
	}
	for _, f := range typedSnapshotFields(msg) {
		cols = append(cols, typedColumnDef(f, typedIsPrivateField(n.Kind, f)))
	}
	cols = append(cols,
		ColumnDef{"version_status", fmt.Sprintf("TEXT NOT NULL DEFAULT 'DRAFT' CHECK (version_status IN (%s))", sqlList(typedStatuses))},
		// The period is an instant, not a day. A version that takes effect at
		// 14:00 is not in effect at 09:00, and AsOf answers that exactly; two
		// versions taking effect on the same day both hold a real period.
		ColumnDef{"effective_from", "TIMESTAMPTZ"},
		ColumnDef{"effective_to", "TIMESTAMPTZ"},
		ColumnDef{"source", "TEXT CHECK (source IN ('USER', 'CHAIN'))"},
		// Every transaction that moved this version along, oldest first. The
		// guard allows appending to it and nothing else.
		ColumnDef{"tx_hashes", "BYTEA[] NOT NULL DEFAULT '{}'"},
		ColumnDef{"proposed_by", "TEXT"},
		ColumnDef{"proposed_by_org", "TEXT"},
		ColumnDef{"proposed_at", "TIMESTAMPTZ"},
		// Appended to by ApplyStep, one entry per step: {actor, actor_org,
		// decision, remark, tx_hash, at}. A decision's note lives here, so
		// recording a decision never produces a new version.
		ColumnDef{"actions", "JSONB NOT NULL DEFAULT '[]'"},
		ColumnDef{"remark", "TEXT"},
	)
	return tableObject(n.History, cols,
		[]string{fmt.Sprintf("PRIMARY KEY (%s, version)", n.PKCol)}, false)
}

// typedGuardFunction builds the BEFORE INSERT OR UPDATE trigger function on
// the history table. It is the half of the lifecycle the database owns, and it
// enforces four things:
//
//  1. a version is born a DRAFT;
//  2. version_status moves only where it may — a draft takes effect, a draft
//     is rejected, the version in effect is superseded;
//  3. the data of a version that has left DRAFT cannot change. While a version
//     is EFFECTIVE the application's own status column is still writable,
//     because a step may record what the object is doing now; once the version
//     is SUPERSEDED or REJECTED nothing may change but the decision trail;
//  4. tx_hashes and actions are append-only, so how a version was decided
//     cannot be edited after the fact.
func typedGuardFunction(msg *protogen.Message, n typedNames, pk *protogen.Field) SchemaObject {
	// Frozen once the workflow has ended: the object's identity, what the
	// version was based on, and every data column. The application's own
	// status is not here — point 3 above — and neither is the bookkeeping the
	// transitions themselves write.
	frozen := []string{n.PKCol, "version", "base_version"}
	for _, f := range typedDataFields(msg) {
		frozen = append(frozen, string(f.Desc.Name()))
	}
	frozen = append(frozen, "effective_from", "source",
		"proposed_by", "proposed_by_org", "proposed_at", "remark")

	// Frozen on a settled version: everything the row has except the trail.
	settled := append([]string{}, frozen...)
	if app := typedAppStatusField(msg); app != nil {
		settled = append(settled, string(app.Desc.Name()))
	}
	settled = append(settled, "effective_to", "tx_hashes")

	tuple := func(cols []string, alias string) string {
		parts := make([]string, len(cols))
		for i, c := range cols {
			parts[i] = alias + "." + c
		}
		return strings.Join(parts, ", ")
	}

	var pairs []string
	for _, t := range typedTransitions {
		pairs = append(pairs, fmt.Sprintf("('%s', '%s')", t[0], t[1]))
	}

	w := &sqlWriter{}
	w.P("CREATE OR REPLACE FUNCTION ", n.GuardFn(), "()")
	w.P("RETURNS TRIGGER AS $$")
	w.P("BEGIN")
	w.P("  -- A version is born a draft. There is no way to insert one that is")
	w.P("  -- already in effect: taking effect is a step, and a step is recorded.")
	w.P("  IF TG_OP = 'INSERT' THEN")
	w.P("    IF NEW.version_status <> 'DRAFT' THEN")
	w.P("      RAISE EXCEPTION 'sdm: ", n.History, " % version % cannot be inserted as %: a version is born a DRAFT', NEW.", n.PKCol, ", NEW.version, NEW.version_status")
	w.P("        USING ERRCODE = '", typedErrcodeTransition, "';")
	w.P("    END IF;")
	w.P("    RETURN NEW;")
	w.P("  END IF;")
	w.P("")
	w.P("  -- tx_hashes records the chain transactions this version went through,")
	w.P("  -- in order. A step may be appended; nothing may rewrite or drop one.")
	w.P("  IF NEW.tx_hashes[1:COALESCE(array_length(OLD.tx_hashes, 1), 0)]")
	w.P("     IS DISTINCT FROM OLD.tx_hashes THEN")
	w.P("    RAISE EXCEPTION 'sdm: ", n.History, ".tx_hashes is append-only: % cannot become %', OLD.tx_hashes, NEW.tx_hashes")
	w.P("      USING ERRCODE = '", typedErrcodeTxHashes, "';")
	w.P("  END IF;")
	w.P("")
	w.P("  -- And the decision trail the same way: a step is appended, and what")
	w.P("  -- was recorded stays recorded.")
	w.P("  IF (SELECT COALESCE(jsonb_agg(e ORDER BY i), '[]'::jsonb)")
	w.P("        FROM jsonb_array_elements(NEW.actions) WITH ORDINALITY t(e, i)")
	w.P("       WHERE i <= jsonb_array_length(OLD.actions))")
	w.P("     IS DISTINCT FROM OLD.actions THEN")
	w.P("    RAISE EXCEPTION 'sdm: ", n.History, ".actions is append-only for % version %', OLD.", n.PKCol, ", OLD.version")
	w.P("      USING ERRCODE = '", typedErrcodeActions, "';")
	w.P("  END IF;")
	w.P("")
	w.P("  -- Where a version may go: a draft takes effect or is rejected, and")
	w.P("  -- the version in effect is superseded by a newer one. Nothing else,")
	w.P("  -- and nothing at all out of SUPERSEDED or REJECTED.")
	w.P("  IF NEW.version_status IS DISTINCT FROM OLD.version_status")
	w.P("     AND (OLD.version_status, NEW.version_status) NOT IN (", strings.Join(pairs, ", "), ") THEN")
	w.P("    RAISE EXCEPTION 'sdm: ", n.History, " % version % cannot go from % to %', OLD.", n.PKCol, ", OLD.version, OLD.version_status, NEW.version_status")
	w.P("      USING ERRCODE = '", typedErrcodeTransition, "';")
	w.P("  END IF;")
	w.P("")
	w.P("  -- A draft is editable: that is what a draft is for.")
	w.P("  IF OLD.version_status = 'DRAFT' THEN")
	w.P("    RETURN NEW;")
	w.P("  END IF;")
	w.P("")
	w.P("  IF OLD.version_status = 'EFFECTIVE' THEN")
	w.P("    -- In effect: the application's own status may still be written, and")
	w.P("    -- effective_to is set when a newer version supersedes this one.")
	w.P("    -- The data is what took effect.")
	w.P("    IF (", tuple(frozen, "NEW"), ")")
	w.P("       IS DISTINCT FROM")
	w.P("       (", tuple(frozen, "OLD"), ") THEN")
	w.P("      RAISE EXCEPTION 'sdm: ", n.History, " % version % is in effect: its data cannot change, propose a new version instead', OLD.", n.PKCol, ", OLD.version")
	w.P("        USING ERRCODE = '", typedErrcodeFrozen, "';")
	w.P("    END IF;")
	w.P("    IF NEW.effective_to IS DISTINCT FROM OLD.effective_to")
	w.P("       AND NEW.version_status <> 'SUPERSEDED' THEN")
	w.P("      RAISE EXCEPTION 'sdm: ", n.History, " % version % closes its period when it is superseded, not before', OLD.", n.PKCol, ", OLD.version")
	w.P("        USING ERRCODE = '", typedErrcodeFrozen, "';")
	w.P("    END IF;")
	w.P("    RETURN NEW;")
	w.P("  END IF;")
	w.P("")
	w.P("  -- Settled — SUPERSEDED or REJECTED. The workflow is over and the")
	w.P("  -- version is part of the record: only the trail still grows.")
	w.P("  IF (", tuple(settled, "NEW"), ")")
	w.P("     IS DISTINCT FROM")
	w.P("     (", tuple(settled, "OLD"), ") THEN")
	w.P("    RAISE EXCEPTION 'sdm: ", n.History, " % version % is %: nothing but its actions can change', OLD.", n.PKCol, ", OLD.version, OLD.version_status")
	w.P("      USING ERRCODE = '", typedErrcodeFrozen, "';")
	w.P("  END IF;")
	w.P("")
	w.P("  RETURN NEW;")
	w.P("END;")
	w.P("$$ LANGUAGE plpgsql;")
	return functionObject(n.GuardFn(), w.String())
}

// typedCheckFunction builds the BEFORE INSERT OR UPDATE trigger function on
// the current table: the drift check.
//
// The current table is derived data — one denormalized row holding the values
// of the version in effect — and this is what makes "holding" true rather than
// hoped for. A row may only name a version that exists and is EFFECTIVE, and
// it must carry that version's own values, every column of both tiers.
//
// So ApplyStep's own write passes, and a write by anything else does not: an
// UPDATE that edits a current row in place leaves the row disagreeing with the
// version it names, and that is the one thing this layout promises cannot
// happen.
func typedCheckFunction(msg *protogen.Message, n typedNames) SchemaObject {
	snap := typedTriggerTuple(typedSnapshotFields(msg))

	w := &sqlWriter{}
	w.P("CREATE OR REPLACE FUNCTION ", n.CheckFn(), "()")
	w.P("RETURNS TRIGGER AS $$")
	w.P("DECLARE")
	w.P("  h ", n.History, ";")
	w.P("BEGIN")
	w.P("  SELECT * INTO h FROM ", n.History)
	w.P("   WHERE ", n.PKCol, " = NEW.", n.PKCol, " AND version = NEW.version;")
	w.P("  IF NOT FOUND THEN")
	w.P("    RAISE EXCEPTION 'sdm: no ", n.History, " row for % version %', NEW.", n.PKCol, ", NEW.version")
	w.P("      USING ERRCODE = '", typedErrcodeNoVersion, "';")
	w.P("  END IF;")
	w.P("")
	w.P("  IF h.version_status <> 'EFFECTIVE' THEN")
	w.P("    RAISE EXCEPTION 'sdm: ", n.Table, " % cannot hold version %: it is %, not the version in effect', NEW.", n.PKCol, ", NEW.version, h.version_status")
	w.P("      USING ERRCODE = '", typedErrcodeMismatch, "';")
	w.P("  END IF;")
	w.P("")
	w.P("  IF (", snap("NEW"), ")")
	w.P("     IS DISTINCT FROM")
	w.P("     (", snap("h"), ") THEN")
	w.P("    RAISE EXCEPTION 'sdm: ", n.Table, " % must hold the values of version %, which is in effect: change it by proposing a new version', NEW.", n.PKCol, ", NEW.version")
	w.P("      USING ERRCODE = '", typedErrcodeMismatch, "';")
	w.P("  END IF;")
	w.P("")
	w.P("  RETURN NEW;")
	w.P("END;")
	w.P("$$ LANGUAGE plpgsql;")
	return functionObject(n.CheckFn(), w.String())
}

// typedTriggerTuple returns a function rendering one record of these fields
// qualified by a plpgsql alias — (NEW.a, NEW.b) against (h.a, h.b) — for the
// IS DISTINCT FROM comparisons the triggers make. An empty field list yields
// NULL, which is distinct from nothing, so the comparison is trivially false
// and an entity with no columns of that tier is not special-cased.
func typedTriggerTuple(fields []*protogen.Field) func(alias string) string {
	return func(alias string) string {
		if len(fields) == 0 {
			return "NULL"
		}
		parts := make([]string, len(fields))
		for i, f := range fields {
			parts[i] = alias + "." + string(f.Desc.Name())
		}
		return strings.Join(parts, ", ")
	}
}

// typedParseReference splits a "Message.field" (sdm.references) annotation into
// the current table and column a foreign key points at. Unlike the chain
// layout's parseReference it targets <name>s, because the typed layout has no
// pii_ prefix.
func typedParseReference(ref string) (table, column string) {
	parts := strings.SplitN(ref, ".", 2)
	if len(parts) != 2 {
		return "", ""
	}
	return strings.ToLower(parts[0]) + "s", parts[1]
}
