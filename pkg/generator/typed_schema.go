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
// Every versioned entity produces the same shape — current table(s), history
// table, indexes, two trigger functions — so a migration looks the same
// whether the entity has a private tier or not. An unversioned entity
// ((sdm.versioned) = false) is that shape with the lifecycle removed: the
// current table(s) without their version column, the same column and index
// annotations on them, and nothing else.

// typedStatuses is the status set the history table's CHECK constraint
// permits. The first four are the application's to set; the last two are the
// database's, assigned when a version is applied.
var typedStatuses = []string{"DRAFT", "IN_APPROVAL", "APPROVED", "REJECTED", "EFFECTIVE", "SUPERSEDED"}

// typedOpenStatuses are the statuses that make a proposal open: at most one
// version per object may be in one of them.
var typedOpenStatuses = []string{"DRAFT", "IN_APPROVAL", "APPROVED"}

// typedAppStatuses are the statuses the application may set through SetStatus.
var typedAppStatuses = []string{"DRAFT", "IN_APPROVAL", "APPROVED", "REJECTED"}

// typedPendingStatuses are the statuses a version can be waiting in: open, or
// rejected and so the last thing that happened to an object that never had a
// version in effect. They are what ListWithOpen looks at, and the predicate of
// the partial indexes that make it an index read rather than a scan of the
// whole history.
var typedPendingStatuses = []string{"DRAFT", "IN_APPROVAL", "APPROVED", "REJECTED"}

// SQLSTATEs the generated triggers raise. The repo maps each one onto a
// sentinel error, so a caller distinguishes "not approved" from "stale"
// without matching on a message.
const (
	typedErrcodeNotApproved    = "SD001" // no APPROVED history row for this version
	typedErrcodeStale          = "SD002" // the object moved on since base_version
	typedErrcodeReservedStatus = "SD003" // EFFECTIVE / SUPERSEDED set by the application
	typedErrcodeFrozen         = "SD004" // snapshot edited after leaving DRAFT
	typedErrcodeMismatch       = "SD005" // current row's tx_hash / remark differ from history
	typedErrcodeTxHashes       = "SD006" // tx_hashes rewritten rather than appended to
)

// typedLastTxHash is the current row's tx_hash: the last transaction recorded
// against the version in effect. A version goes through several transactions
// on chain — proposed, approved by each organisation that has to — and
// tx_hashes keeps all of them in order, so "the transaction that produced this
// row" is the last one. An empty array yields NULL, which is what a version
// that never went on chain has.
func typedLastTxHash(alias string) string {
	ref := "tx_hashes"
	if alias != "" {
		ref = alias + ".tx_hashes"
	}
	return fmt.Sprintf("%s[array_length(%s, 1)]", ref, ref)
}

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

	// ── Current table(s) ──────────────────────────────────────────────────
	// One row per object: the typed snapshot of the version in effect, plus
	// which version that is and where it came from.
	objs = append(objs, typedCurrentTable(msg, n, pk, false))
	if n.Kind.hasPrivate() {
		// No foreign key to the shared table on purpose: the private tier is
		// written before the chain confirms the shared one, and has to survive
		// a rebuild of the shared table.
		objs = append(objs, typedCurrentTable(msg, n, pk, true))
	}

	// ── History table ─────────────────────────────────────────────────────
	if n.Versioned {
		objs = append(objs, typedHistoryTable(msg, n, pk))
	}

	// ── Indexes ───────────────────────────────────────────────────────────
	// Every column the filter offers gets one, on the table the value is
	// read from: (sdm.query_index) because that is what it asks for, and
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
		table := n.Table
		if typedIsPrivateField(n.Kind, field) {
			table = n.Private
		}
		col := string(field.Desc.Name())
		name := fmt.Sprintf("%s_%s_idx", table, col)
		if seen[name] {
			continue
		}
		seen[name] = true
		w := &sqlWriter{}
		w.P("CREATE INDEX IF NOT EXISTS ", name, " ON ", table, " (", col, ");")
		objs = append(objs, indexObject(name, table, w.String()))
	}

	if !n.Versioned {
		// No lifecycle: no proposal to keep one of, no periods to look up by
		// date, and nothing for a trigger to defend. The current table(s) are
		// written directly, with their own constraints doing the work.
		return objs
	}

	// One open proposal per object. The repo turns the resulting unique
	// violation into ErrOpenProposal.
	w := &sqlWriter{}
	w.P("CREATE UNIQUE INDEX IF NOT EXISTS ", n.OpenIndex())
	w.P("  ON ", n.History, " (", n.PKCol, ")")
	w.P("  WHERE status IN (", sqlList(typedOpenStatuses), ");")
	objs = append(objs, indexObject(n.OpenIndex(), n.History, w.String()))

	// Backs AsOf: the version whose effective period covers a date.
	w = &sqlWriter{}
	w.P("CREATE INDEX IF NOT EXISTS ", n.AsOfIndex())
	w.P("  ON ", n.History, " (", n.PKCol, ", effective_from DESC)")
	w.P("  WHERE status IN ('EFFECTIVE', 'SUPERSEDED');")
	objs = append(objs, indexObject(n.AsOfIndex(), n.History, w.String()))

	// Backs ListWithOpen's pending row. The column list is the order its
	// DISTINCT ON needs — the open proposal before a rejected one, the
	// highest version first — so the pick is an index scan and not a sort,
	// and the partial predicate keeps it off the EFFECTIVE and SUPERSEDED
	// rows, which are all but a handful of the table.
	w = &sqlWriter{}
	w.P("CREATE INDEX IF NOT EXISTS ", n.PendingIndex())
	w.P("  ON ", n.History, " (", n.PKCol, ", (status = 'REJECTED'), version DESC)")
	w.P("  WHERE status IN (", sqlList(typedPendingStatuses), ");")
	objs = append(objs, indexObject(n.PendingIndex(), n.History, w.String()))

	// One per filterable column, for the history side of a with-open read:
	// the same narrowing the current table's own index answers, over the
	// proposals of the objects that have no current row. Partial on the same
	// four statuses, for the same reason.
	for _, field := range typedFilterFields(msg) {
		if field == pk {
			continue
		}
		col := string(field.Desc.Name())
		name := fmt.Sprintf("%s_%s_idx", n.History, col)
		w = &sqlWriter{}
		w.P("CREATE INDEX IF NOT EXISTS ", name)
		w.P("  ON ", n.History, " (", col, ")")
		w.P("  WHERE status IN (", sqlList(typedPendingStatuses), ");")
		objs = append(objs, indexObject(name, n.History, w.String()))
	}

	// ── Triggers ──────────────────────────────────────────────────────────
	objs = append(objs, typedGuardFunction(msg, n, pk))
	w = &sqlWriter{}
	w.P("DROP TRIGGER IF EXISTS ", n.GuardTrigger(), " ON ", n.History, ";")
	w.P("CREATE TRIGGER ", n.GuardTrigger())
	w.P("BEFORE INSERT OR UPDATE ON ", n.History)
	w.P("FOR EACH ROW EXECUTE FUNCTION ", n.GuardFn(), "();")
	objs = append(objs, triggerObject(n.GuardTrigger(), n.History, w.String()))

	objs = append(objs, typedApplyFunction(msg, n))
	w = &sqlWriter{}
	w.P("DROP TRIGGER IF EXISTS ", n.ApplyTrigger(), " ON ", n.Table, ";")
	w.P("CREATE TRIGGER ", n.ApplyTrigger())
	w.P("BEFORE INSERT OR UPDATE ON ", n.Table)
	w.P("FOR EACH ROW EXECUTE FUNCTION ", n.ApplyFn(), "();")
	objs = append(objs, triggerObject(n.ApplyTrigger(), n.Table, w.String()))

	if n.Kind.hasPrivate() {
		// The same function on both current tables. It is idempotent per
		// version, so whichever table is written first does the promotion and
		// the second one finds it done.
		w = &sqlWriter{}
		w.P("DROP TRIGGER IF EXISTS ", n.PrivateApplyTrigger(), " ON ", n.Private, ";")
		w.P("CREATE TRIGGER ", n.PrivateApplyTrigger())
		w.P("BEFORE INSERT OR UPDATE ON ", n.Private)
		w.P("FOR EACH ROW EXECUTE FUNCTION ", n.ApplyFn(), "();")
		objs = append(objs, triggerObject(n.PrivateApplyTrigger(), n.Private, w.String()))
	}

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

// typedCurrentTable builds <name>s or <name>s_private.
//
// <name>s carries the version bookkeeping every caller reads with the row:
// version (which history version this row holds), tx_hash (the transaction
// that produced it, NULL for a local entity or a change not made on chain) and
// remark (the remark of the version in effect). <name>s_private carries
// version only — the rest describes the object, not the tier.
//
// An unversioned entity's tables are these minus the version column: there is
// no history row for it to name. tx_hash and remark stay, because a plain
// table may still be written from a chain transaction and the note that came
// with it is worth keeping next to the row.
func typedCurrentTable(msg *protogen.Message, n typedNames, pk *protogen.Field, private bool) SchemaObject {
	cols := []ColumnDef{typedColumnDef(pk, false)}
	fields := typedTierFields(msg, private)
	for _, f := range fields {
		cols = append(cols, typedColumnDef(f, false))
	}
	if n.Versioned {
		cols = append(cols, ColumnDef{"version", "INTEGER NOT NULL"})
	}
	table := n.Table
	if private {
		table = n.Private
	} else {
		cols = append(cols,
			ColumnDef{"tx_hash", "BYTEA"},
			ColumnDef{"remark", "TEXT"},
		)
	}

	constraints := []string{fmt.Sprintf("PRIMARY KEY (%s)", n.PKCol)}
	for _, f := range fields {
		o := getFieldOptions(f)
		col := string(f.Desc.Name())
		if o.Unique {
			constraints = append(constraints, fmt.Sprintf("UNIQUE (%s)", col))
		}
		if o.References != "" {
			refTable, refCol := typedParseReference(o.References)
			constraints = append(constraints,
				fmt.Sprintf("FOREIGN KEY (%s) REFERENCES %s(%s)", col, refTable, refCol))
		}
	}
	return tableObject(table, cols, constraints, false)
}

// typedHistoryTable builds <name>s_history: one row per version, holding the
// full typed snapshot of both tiers plus the proposal's own bookkeeping.
//
// A shared column keeps its declared nullability, so a NOT NULL field has to
// be supplied by the proposal that carries it. Every (sdm.pii) column is
// nullable here whatever the field says, because approvals happen on chain and
// every organisation records every step: only the organisation that proposed a
// version holds its private values, and NULL is how the others record not
// holding them. <name>s_private keeps its NOT NULL — it is only written where
// the private values exist.
//
// No uniqueness or foreign-key constraints are placed on the snapshot: the
// table holds many versions of the same object, and a rejected proposal must
// be storable whatever it says.
func typedHistoryTable(msg *protogen.Message, n typedNames, pk *protogen.Field) SchemaObject {
	cols := []ColumnDef{
		typedColumnDef(pk, false),
		{"version", "INTEGER NOT NULL"},
		// NULL for the first version of an object: it was based on nothing.
		{"base_version", "INTEGER"},
	}
	for _, f := range typedSnapshotFields(msg) {
		// A private column is nullable regardless of the field's own
		// nullability: an organisation that holds no private data for this
		// version has nothing to put there.
		cols = append(cols, typedColumnDef(f, typedIsPrivateField(n.Kind, f)))
	}
	cols = append(cols,
		ColumnDef{"status", fmt.Sprintf("TEXT NOT NULL CHECK (status IN (%s))", sqlList(typedStatuses))},
		ColumnDef{"effective_from", "DATE"},
		ColumnDef{"effective_to", "DATE"},
		ColumnDef{"source", "TEXT CHECK (source IN ('USER', 'CHAIN'))"},
		// Every transaction that moved this version along, oldest first. The
		// guard trigger allows appending to it and nothing else.
		ColumnDef{"tx_hashes", "BYTEA[] NOT NULL DEFAULT '{}'"},
		ColumnDef{"proposed_by", "TEXT"},
		ColumnDef{"proposed_by_org", "TEXT"},
		ColumnDef{"proposed_at", "TIMESTAMPTZ"},
		// Appended to by the application through SetStatus: a list of
		// {actor, actor_org, decision, remark, at}.
		ColumnDef{"actions", "JSONB NOT NULL DEFAULT '[]'"},
		ColumnDef{"remark", "TEXT"},
	)
	return tableObject(n.History, cols,
		[]string{fmt.Sprintf("PRIMARY KEY (%s, version)", n.PKCol)}, false)
}

// typedGuardFunction builds the BEFORE INSERT OR UPDATE trigger function on
// the history table. It enforces the two things the application must not do:
// set a status the database owns, and edit a snapshot that has left DRAFT.
func typedGuardFunction(msg *protogen.Message, n typedNames, pk *protogen.Field) SchemaObject {
	// The frozen tuple: the object's identity, what it was based on, its
	// version, and every snapshot column. Everything else on the row —
	// status, the effective dates, source, tx_hashes, the proposer columns,
	// actions and remark — is bookkeeping the approval flow still writes as a
	// version moves through it.
	var frozen []string
	frozen = append(frozen, n.PKCol, "version", "base_version")
	for _, f := range typedSnapshotFields(msg) {
		frozen = append(frozen, string(f.Desc.Name()))
	}
	newTuple := make([]string, len(frozen))
	oldTuple := make([]string, len(frozen))
	for i, c := range frozen {
		newTuple[i] = "NEW." + c
		oldTuple[i] = "OLD." + c
	}

	w := &sqlWriter{}
	w.P("CREATE OR REPLACE FUNCTION ", n.GuardFn(), "()")
	w.P("RETURNS TRIGGER AS $$")
	w.P("BEGIN")
	w.P("  IF TG_OP = 'INSERT' THEN")
	w.P("    IF NEW.status IN ('EFFECTIVE', 'SUPERSEDED') THEN")
	w.P("      RAISE EXCEPTION 'sdm: ", n.History, ".status % is set by the database when a version is applied, not by the application', NEW.status")
	w.P("        USING ERRCODE = '", typedErrcodeReservedStatus, "';")
	w.P("    END IF;")
	w.P("    RETURN NEW;")
	w.P("  END IF;")
	w.P("")
	w.P("  -- ", n.ApplyFn(), " sets sdm.promoting for the duration of the")
	w.P("  -- promotion it performs; nothing else may move a row into either of")
	w.P("  -- the two statuses the database owns.")
	w.P("  IF NEW.status IS DISTINCT FROM OLD.status")
	w.P("     AND NEW.status IN ('EFFECTIVE', 'SUPERSEDED')")
	w.P("     AND COALESCE(current_setting('sdm.promoting', true), '') <> '1' THEN")
	w.P("    RAISE EXCEPTION 'sdm: ", n.History, ".status % is set by the database when a version is applied, not by the application', NEW.status")
	w.P("      USING ERRCODE = '", typedErrcodeReservedStatus, "';")
	w.P("  END IF;")
	w.P("")
	w.P("  -- tx_hashes records the chain transactions this version went through,")
	w.P("  -- in order. A step may be appended; nothing may rewrite or drop one,")
	w.P("  -- so the trail of how a version was approved cannot be edited after")
	w.P("  -- the fact.")
	w.P("  IF NEW.tx_hashes[1:COALESCE(array_length(OLD.tx_hashes, 1), 0)]")
	w.P("     IS DISTINCT FROM OLD.tx_hashes THEN")
	w.P("    RAISE EXCEPTION 'sdm: ", n.History, ".tx_hashes is append-only: % cannot become %', OLD.tx_hashes, NEW.tx_hashes")
	w.P("      USING ERRCODE = '", typedErrcodeTxHashes, "';")
	w.P("  END IF;")
	w.P("")
	w.P("  -- A draft is editable; once it is in approval or beyond, the values")
	w.P("  -- under review are what everyone approved or rejected.")
	w.P("  IF OLD.status <> 'DRAFT'")
	w.P("     AND (", strings.Join(newTuple, ", "), ")")
	w.P("         IS DISTINCT FROM")
	w.P("         (", strings.Join(oldTuple, ", "), ") THEN")
	w.P("    RAISE EXCEPTION 'sdm: the snapshot of ", n.History, " % version % cannot change once it leaves DRAFT', OLD.", n.PKCol, ", OLD.version")
	w.P("      USING ERRCODE = '", typedErrcodeFrozen, "';")
	w.P("  END IF;")
	w.P("")
	w.P("  RETURN NEW;")
	w.P("END;")
	w.P("$$ LANGUAGE plpgsql;")
	return functionObject(n.GuardFn(), w.String())
}

// typedApplyFunction builds the BEFORE INSERT OR UPDATE trigger function on
// the current table(s): the half of the state machine the database owns.
//
// Writing a current row with version N means "N is now the version in effect".
// The function checks that this is true and then makes it so:
//
//  1. history row (id, N) must exist and be APPROVED;
//  2. the object's current version must equal N's base_version — otherwise the
//     proposal was written against a version that has since been replaced;
//  3. N becomes EFFECTIVE, from the date the applier set for the transaction
//     with sdm.WithEffectiveDate, else its own effective_from, else today;
//  4. the version that was EFFECTIVE becomes SUPERSEDED, with effective_to set
//     to where N starts, so the periods abut and AsOf has exactly one answer;
//  5. on the shared table, remark must match history row N and tx_hash must be
//     the last entry of its tx_hashes — Apply copies both from it, so a row
//     that disagrees was written by hand.
//
// Steps 2 to 4 happen once per version even when the entity has two current
// tables: the second write finds N already EFFECTIVE and takes the shortcut
// below instead.
//
// The shortcut is not a way past the checks. A write naming a version that is
// already EFFECTIVE has to carry that version's values — the columns of the
// table being written, compared against the history snapshot — or it raises
// SD005. So the private row of the apply that is in progress passes, and a
// replayed apply of a version already in effect passes, while an UPDATE that
// edits a current row in place does not: the row and the version it names
// would no longer agree, and the whole point of the layout is that they
// always do.
func typedApplyFunction(msg *protogen.Message, n typedNames) SchemaObject {
	w := &sqlWriter{}
	w.P("CREATE OR REPLACE FUNCTION ", n.ApplyFn(), "()")
	w.P("RETURNS TRIGGER AS $$")
	w.P("DECLARE")
	w.P("  h            ", n.History, ";")
	w.P("  cur_version  INTEGER;")
	w.P("  eff_from     DATE;")
	w.P("BEGIN")
	w.P("  SELECT * INTO h FROM ", n.History)
	w.P("   WHERE ", n.PKCol, " = NEW.", n.PKCol, " AND version = NEW.version")
	w.P("   FOR UPDATE;")
	w.P("  IF NOT FOUND THEN")
	w.P("    RAISE EXCEPTION 'sdm: no ", n.History, " row for % version %', NEW.", n.PKCol, ", NEW.version")
	w.P("      USING ERRCODE = '", typedErrcodeNotApproved, "';")
	w.P("  END IF;")
	w.P("")
	w.P("  -- Apply copies these from the history row, so a disagreement means")
	w.P("  -- the current row was written by something else. tx_hash is the last")
	w.P("  -- transaction recorded against the version: a version goes through")
	w.P("  -- several on chain, and the current row carries the one that finished")
	w.P("  -- it.")
	w.P("  IF TG_TABLE_NAME = '", n.Table, "' THEN")
	w.P("    IF NEW.tx_hash IS DISTINCT FROM ", typedLastTxHash("h"), " OR NEW.remark IS DISTINCT FROM h.remark THEN")
	w.P("      RAISE EXCEPTION 'sdm: ", n.Table, ".tx_hash must be the last entry of ", n.History, ".tx_hashes, and remark must match, for % version %', NEW.", n.PKCol, ", NEW.version")
	w.P("        USING ERRCODE = '", typedErrcodeMismatch, "';")
	w.P("    END IF;")
	w.P("  END IF;")
	w.P("")
	// The already-promoted path. The write is allowed through only if it
	// carries the snapshot of the version it names, which is what makes a
	// hand edit of a current row impossible and a replayed apply harmless.
	sharedTuple := typedTriggerTuple(typedTierFields(msg, false))
	w.P("  -- Already promoted: either the other current table of this entity is")
	w.P("  -- being written for the same version in the same transaction, or an")
	w.P("  -- apply is being replayed. Allowed, but only with this version's own")
	w.P("  -- values: a current row may never drift from the version it names, so")
	w.P("  -- an in-place edit that keeps the version number is refused here.")
	w.P("  IF h.status = 'EFFECTIVE' THEN")
	w.P("    IF TG_TABLE_NAME = '", n.Table, "' THEN")
	w.P("      IF (", sharedTuple("NEW"), ")")
	w.P("         IS DISTINCT FROM")
	w.P("         (", sharedTuple("h"), ") THEN")
	w.P("        RAISE EXCEPTION 'sdm: ", n.Table, " % holds version %, which is in effect: its values cannot be changed without proposing a new version', NEW.", n.PKCol, ", NEW.version")
	w.P("          USING ERRCODE = '", typedErrcodeMismatch, "';")
	w.P("      END IF;")
	if n.Kind.hasPrivate() {
		pii := typedTierFields(msg, true)
		privTuple := typedTriggerTuple(pii)
		var allNull []string
		for _, f := range pii {
			allNull = append(allNull, "h."+string(f.Desc.Name())+" IS NULL")
		}
		w.P("    ELSE")
		w.P("      -- The history row is the authority on this version's private values")
		w.P("      -- only where it holds them. All-NULL means this organisation did not")
		w.P("      -- hold them when the version was recorded, so it has no opinion about")
		w.P("      -- what the private row should contain and a row restored from a backup")
		w.P("      -- is allowed in.")
		w.P("      IF NOT (", strings.Join(allNull, " AND "), ")")
		w.P("         AND (", privTuple("NEW"), ")")
		w.P("         IS DISTINCT FROM")
		w.P("         (", privTuple("h"), ") THEN")
		w.P("        RAISE EXCEPTION 'sdm: ", n.Private, " % holds version %, which is in effect: its values cannot be changed without proposing a new version', NEW.", n.PKCol, ", NEW.version")
		w.P("          USING ERRCODE = '", typedErrcodeMismatch, "';")
		w.P("      END IF;")
	}
	w.P("    END IF;")
	w.P("    RETURN NEW;")
	w.P("  END IF;")
	w.P("")
	w.P("  IF h.status <> 'APPROVED' THEN")
	w.P("    RAISE EXCEPTION 'sdm: ", n.History, " % version % is %, not APPROVED', NEW.", n.PKCol, ", NEW.version, h.status")
	w.P("      USING ERRCODE = '", typedErrcodeNotApproved, "';")
	w.P("  END IF;")
	w.P("")
	w.P("  -- The current version is read from the shared table whichever table")
	w.P("  -- is being written, and read rather than taken from OLD: an")
	w.P("  -- INSERT ... ON CONFLICT DO UPDATE fires this trigger on its INSERT")
	w.P("  -- pass too, where OLD does not exist although the row does.")
	w.P("  SELECT version INTO cur_version FROM ", n.Table)
	w.P("   WHERE ", n.PKCol, " = NEW.", n.PKCol, " FOR UPDATE;")
	w.P("  IF cur_version IS DISTINCT FROM h.base_version THEN")
	w.P("    RAISE EXCEPTION 'sdm: stale proposal: ", n.Table, " % is at version %, version % was based on %', NEW.", n.PKCol, ", cur_version, NEW.version, h.base_version")
	w.P("      USING ERRCODE = '", typedErrcodeStale, "';")
	w.P("  END IF;")
	w.P("")
	w.P("  -- The date the version takes effect from: the applier's own, where it")
	w.P("  -- set one for this transaction with sdm.WithEffectiveDate; otherwise")
	w.P("  -- the date the proposal asked for, otherwise today. The applier's wins")
	w.P("  -- so that replaying a chain writes the dates the events carry rather")
	w.P("  -- than the day the replay happens to run on.")
	w.P("  eff_from := COALESCE(")
	w.P("    NULLIF(current_setting('sdm.effective_date', true), '')::DATE,")
	w.P("    h.effective_from,")
	w.P("    CURRENT_DATE);")
	w.P("")
	w.P("  PERFORM set_config('sdm.promoting', '1', true);")
	w.P("  UPDATE ", n.History, " SET status = 'SUPERSEDED', effective_to = eff_from")
	w.P("   WHERE ", n.PKCol, " = NEW.", n.PKCol, " AND status = 'EFFECTIVE' AND version <> NEW.version;")
	w.P("  UPDATE ", n.History, " SET status = 'EFFECTIVE', effective_from = eff_from")
	w.P("   WHERE ", n.PKCol, " = NEW.", n.PKCol, " AND version = NEW.version;")
	w.P("  PERFORM set_config('sdm.promoting', '', true);")
	w.P("")
	w.P("  RETURN NEW;")
	w.P("END;")
	w.P("$$ LANGUAGE plpgsql;")
	return functionObject(n.ApplyFn(), w.String())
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
