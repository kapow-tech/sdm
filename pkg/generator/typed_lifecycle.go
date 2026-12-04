package generator

import (
	"google.golang.org/protobuf/compiler/protogen"
)

// args returns s when there is one, for a signature that gains a parameter
// only for an entity that has a private tier.
func args(when bool, s string) string {
	if when {
		return s
	}
	return ""
}

// The write path of a versioned entity: three methods, and they are three
// because three different things write.
//
//	ProposeVersion   the API, when a user asks for a change
//	UpdateDraftPII   the API, when a user corrects what only this org holds
//	ApplyStep        the applier, when a chain event comes back
//
// Nothing else writes. In particular nothing writes the current table but
// ApplyStep, which is what lets <table>_check_version insist that a current
// row holds the values of the version it names.
//
// What is deliberately absent is any notion of a transaction being in flight.
// A proposal becomes a draft and stays a draft until a step ends its
// workflow; if the transaction carrying it fails, nothing here has to be
// undone, because nothing here moved. Where the transaction has got to is the
// application's outbox's business, and sdm has no column for it.

// generateTypedLifecycle emits the write half of a versioned entity's repo.
func generateTypedLifecycle(g *protogen.GeneratedFile, msg *protogen.Message, n typedNames, pk *protogen.Field) {
	generateTypedStepOutcome(g, msg, n)
	generateTypedProposeVersion(g, msg, n, pk)
	generateTypedUpdateDraftPII(g, msg, n, pk)
	generateTypedApplyStep(g, msg, n, pk)
	generateTypedDiscardDraft(g, msg, n, pk)
}

// generateTypedStepOutcome emits the mapping from the application's own status
// to what a step writing it does to the version — the whole of what sdm reads
// from that enum.
func generateTypedStepOutcome(g *protogen.GeneratedFile, msg *protogen.Message, n typedNames) {
	app := typedAppStatusField(msg)
	if app == nil {
		return
	}
	enum := g.QualifiedGoIdent(app.Enum.GoIdent)

	g.P("// ", n.Model, "StepOutcome says what a step writing this ", app.GoName, " does to")
	g.P("// the version's own lifecycle, which is the whole of what sdm reads from the")
	g.P("// application's status: the values marked (sdm.effective) finish a workflow")
	g.P("// successfully, the ones marked (sdm.rejected) end it without the version")
	g.P("// taking effect, and everything else is a step along the way.")
	g.P("//")
	g.P("// ApplyStep calls it itself. It is exported because an applier often wants to")
	g.P("// know, before it writes anything, whether the event it is holding is the one")
	g.P("// that ends the workflow.")
	g.P("func ", n.Model, "StepOutcome(status ", enum, ") sdm.StepOutcome {")
	marked := typedMarkedValues(app.Enum)
	if len(marked) > 0 {
		g.P("  switch status {")
		for _, v := range marked {
			m := getEnumValueMarkers(v)
			g.P("  case ", g.QualifiedGoIdent(v.GoIdent), ":")
			if m.Effective {
				g.P("    return sdm.StepEffective")
			} else {
				g.P("    return sdm.StepRejected")
			}
		}
		g.P("  }")
	}
	g.P("  return sdm.StepOngoing")
	g.P("}")
	g.P()
}

// generateTypedProposeVersion emits ProposeVersion and the two helpers that
// bind a draft.
func generateTypedProposeVersion(g *protogen.GeneratedFile, msg *protogen.Message, n typedNames, pk *protogen.Field) {
	model := n.Model
	lower := lowerFirst(model)
	q := buildTypedQueries(msg, n)
	keyType := typedKeyGoType(pk)
	keyParam := lowerFirst(pk.GoName)
	pii := typedPiiSnapshotFields(msg)
	shared := typedSharedSnapshotFields(msg)

	// ── copy ────────────────────────────────────────────────────────────────
	g.P("// ", lower, "Proposed copies the proposed values into a fresh ", model, " whose")
	g.P("// identity is the one the caller named, so a proposal is written against the")
	g.P("// object the parameter says and not whatever the message happens to hold.")
	g.P("//")
	if len(pii) > 0 {
		g.P("// The two tiers are read from the one struct and split by their")
		g.P("// annotations: the (sdm.pii) fields are this organisation's own and the")
		g.P("// rest are what everybody will see. Which is which is in the proto, so a")
		g.P("// caller does not have to keep the halves apart itself.")
		g.P("//")
	}
	g.P("// Field by field, and not by copying the message: a proto message carries")
	g.P("// state of its own that must not be duplicated.")
	g.P("func ", lower, "Proposed(", keyParam, " ", keyType, ", model *", model, ") *", model, " {")
	g.P("  m := &", model, "{}")
	g.P("  m.", pk.GoName, " = ", typedKeyFieldExpr(g, pk, keyParam))
	g.P("  if model == nil { return m }")
	if len(pii) > 0 {
		g.P("  // The shared tier: on every chain event, held by every organisation.")
	}
	for _, f := range shared {
		g.P("  m.", f.GoName, " = model.", f.GoName)
	}
	if len(pii) > 0 {
		g.P("  // The private tier: on no event, held only here.")
		for _, f := range pii {
			g.P("  m.", f.GoName, " = model.", f.GoName)
		}
	}
	g.P("  return m")
	g.P("}")
	g.P()

	// ── args ────────────────────────────────────────────────────────────────
	g.P("// ", lower, "DraftArgs binds one row of ", q.InsertDraft.Name, ".")
	g.P("func ", lower, "DraftArgs(m *", model, ", version int32, base *int32, actor, org string, o sdm.WriteOptions) ([]any, error) {")
	for _, f := range typedSnapshotFields(msg) {
		typedBindPre(g, f, "m", "nil, err")
	}
	g.P("  return []any{")
	g.P("    ", typedBindExprGo(pk, "m"), ", version, base,")
	for _, f := range typedSnapshotFields(msg) {
		g.P("    ", typedBindExprGo(f, "m"), ",")
	}
	g.P("    o.EffectiveFrom, sdmTypedText(actor), sdmTypedText(org), o.Remark,")
	g.P("  }, nil")
	g.P("}")
	g.P()

	// ── method ──────────────────────────────────────────────────────────────
	g.P("// ProposeVersion writes a new draft of one ", model, " and returns its version")
	g.P("// number. It is what the API calls when a user asks for a change.")
	g.P("//")
	g.P("// Nothing about the object in effect changes. The draft goes through whatever")
	g.P("// workflow the application runs — on chain, in approvals, however it is")
	g.P("// built — and only the step that ends that workflow puts it into effect or")
	g.P("// rejects it. Until then the current row is exactly what it was.")
	g.P("//")
	g.P("// The first version of an object is 1 and is based on nothing. Every later")
	g.P("// one is numbered after the highest version this organisation has allocated,")
	g.P("// and based on the version in effect — which is what a finishing step checks,")
	g.P("// so a draft cannot quietly discard a change that took effect while it was")
	g.P("// being decided on.")
	g.P("//")
	g.P("// It reports sdm.ErrDraftOpen when the object already has a draft going")
	g.P("// through its workflow. One at a time: finish the one that is there, or")
	g.P("// discard it.")
	if len(pii) > 0 {
		g.P("//")
		g.P("// model carries both tiers, and sdm splits them by their annotations: the")
		g.P("// (sdm.pii) fields are the ones only this organisation holds, and the rest")
		g.P("// are what everybody will see. Leaving the private fields unset writes none,")
		g.P("// which is what an organisation recording a change it holds no private data")
		g.P("// for does.")
	}
	g.P("//")
	g.P("// The identity comes from the ", keyParam, " parameter. Whatever model says in that")
	g.P("// field is ignored, so a caller cannot propose a change to one object out of a")
	g.P("// message it read for another.")
	g.P("func (r *", model, "Repo) ProposeVersion(ctx context.Context, ", keyParam, " ", keyType, ", model *", model, ", opts ...sdm.WriteOption) (int32, error) {")
	g.P("  o := sdm.ApplyWriteOptions(opts)")
	g.P("  m := ", lower, "Proposed(", keyParam, ", model)")
	g.P("  var version int32")
	g.P("  err := sdmTypedTx(ctx, r.db, func(tx pgx.Tx) error {")
	g.P("    // The lock serialises two proposals of the same object, so they cannot")
	g.P("    // read the same highest version and compute the same successor. An object")
	g.P("    // with no history locks nothing, and there ", n.OpenIndex(), " is")
	g.P("    // what the loser collides on.")
	g.P("    highest, err := sdmTypedOptionalVersion(ctx, tx, ", q.Lock.GoConst(), ", ", typedKeyArgExpr(pk, keyParam), ")")
	g.P("    if err != nil { return err }")
	g.P("    base, err := sdmTypedOptionalVersion(ctx, tx, ", q.CurrentVersion.GoConst(), ", ", typedKeyArgExpr(pk, keyParam), ")")
	g.P("    if err != nil { return err }")
	g.P("    version = 1")
	g.P("    if highest != nil { version = *highest + 1 }")
	g.P("    args, err := ", lower, "DraftArgs(m, version, base, sdm.ActorFromContext(ctx), sdm.ActorOrgFromContext(ctx), o)")
	g.P("    if err != nil { return err }")
	g.P("    return tx.QueryRow(ctx, ", q.InsertDraft.GoConst(), ", args...).Scan(&version)")
	g.P("  })")
	g.P("  if err != nil { return 0, sdmTypedErr(err) }")
	g.P("  return version, nil")
	g.P("}")
	g.P()
}

// generateTypedUpdateDraftPII emits UpdateDraftPII, for an entity that has a
// private tier to correct.
func generateTypedUpdateDraftPII(g *protogen.GeneratedFile, msg *protogen.Message, n typedNames, pk *protogen.Field) {
	pii := typedPiiSnapshotFields(msg)
	if len(pii) == 0 {
		return
	}
	model := n.Model
	lower := lowerFirst(model)
	q := buildTypedQueries(msg, n)
	keyType := typedKeyGoType(pk)
	keyParam := lowerFirst(pk.GoName)

	g.P("// ", lower, "PiiArgs binds the private columns of one draft.")
	g.P("func ", lower, "PiiArgs(", keyParam, " ", typedRawScalarGoType(pk), ", version int32, pii *", model, ") ([]any, error) {")
	g.P("  m := pii")
	g.P("  if m == nil { m = &", model, "{} }")
	for _, f := range pii {
		typedBindPre(g, f, "m", "nil, err")
	}
	g.P("  return []any{")
	g.P("    ", keyParam, ", version,")
	for _, f := range pii {
		g.P("    ", typedBindExprGo(f, "m"), ",")
	}
	g.P("  }, nil")
	g.P("}")
	g.P()

	g.P("// UpdateDraftPII changes the private values of an open draft.")
	g.P("//")
	g.P("// The private tier is local to this organisation: it is on no chain event and")
	g.P("// no other organisation holds it, so correcting it is not a change anyone")
	g.P("// else has to agree to and it needs no step. What it does need is an open")
	g.P("// draft — once a version's workflow is over, its values are what was decided")
	g.P("// on, and sdm.ErrNotDraft is what says so.")
	g.P("//")
	g.P("// It replaces every private column, so read the draft first and send back the")
	g.P("// values that should stay.")
	g.P("func (r *", model, "Repo) UpdateDraftPII(ctx context.Context, ", keyParam, " ", keyType, ", version int32, pii *", model, ") error {")
	g.P("  args, err := ", lower, "PiiArgs(", typedKeyArgExpr(pk, keyParam), ", version, pii)")
	g.P("  if err != nil { return err }")
	g.P("  tag, err := r.db.Exec(ctx, ", q.UpdateDraftPii.GoConst(), ", args...)")
	g.P("  if err != nil { return sdmTypedErr(err) }")
	g.P("  if tag.RowsAffected() == 0 {")
	g.P("    return fmt.Errorf(\"%w: ", n.History, " %v version %d\", sdm.ErrNotDraft, ", keyParam, ", version)")
	g.P("  }")
	g.P("  return nil")
	g.P("}")
	g.P()
}

// generateTypedApplyStep emits ApplyStep: the applier's one way in.
func generateTypedApplyStep(g *protogen.GeneratedFile, msg *protogen.Message, n typedNames, pk *protogen.Field) {
	model := n.Model
	lower := lowerFirst(model)
	q := buildTypedQueries(msg, n)
	keyType := typedKeyGoType(pk)
	keyParam := lowerFirst(pk.GoName)
	app := typedAppStatusField(msg)
	data := typedStepFields(msg)

	// The status parameter: the application's own enum where it has one, and
	// the outcome itself where it does not.
	statusType, statusArg, statusText := "sdm.StepOutcome", "outcome", "string(outcome)"
	if app != nil {
		statusType = g.QualifiedGoIdent(app.Enum.GoIdent)
		statusArg, statusText = "status", "status.String()"
	}

	// ── args ────────────────────────────────────────────────────────────────
	g.P("// ", lower, "StepArgs binds a step: the version it is on, the application's")
	g.P("// own status where the entity has one, the shared values the event carries")
	g.P("// where it carries any, the decision, and the transaction it was made in.")
	g.P("func ", lower, "StepArgs(", keyParam, " ", typedRawScalarGoType(pk), ", version int32, ", statusArg, " ", statusType, ", fields *", model, ", entry []byte, txHash []byte, withData bool) ([]any, error) {")
	g.P("  args := []any{", keyParam, ", version}")
	if app != nil {
		g.P("  args = append(args, ", statusText, ")")
	}
	g.P("  if withData {")
	g.P("    m := fields")
	g.P("    if m == nil { m = &", model, "{} }")
	if len(data) > 0 {
		for _, f := range data {
			typedBindPre(g, f, "m", "nil, err")
		}
		g.P("    args = append(args,")
		for _, f := range data {
			g.P("      ", typedBindExprGo(f, "m"), ",")
		}
		g.P("    )")
	} else {
		g.P("    _ = m")
	}
	g.P("  }")
	g.P("  return append(args, entry, txHash), nil")
	g.P("}")
	g.P()

	if app != nil {
		g.P("// ", lower, "AdoptArgs binds the draft written for a version this")
		g.P("// organisation has no row for: the shared values the step carries and the")
		g.P("// status it sets. The private tier is not here — the statement carries it")
		g.P("// forward from the current row inside the database.")
	} else {
		g.P("// ", lower, "AdoptArgs binds the draft written for a version this")
		g.P("// organisation has no row for: the shared values the step carries.")
	}
	g.P("func ", lower, "AdoptArgs(", keyParam, " ", typedRawScalarGoType(pk), ", version int32, base *int32, ", statusArg, " ", statusType, ", fields *", model, ") ([]any, error) {")
	g.P("  m := fields")
	g.P("  if m == nil { m = &", model, "{} }")
	for _, f := range data {
		typedBindPre(g, f, "m", "nil, err")
	}
	g.P("  args := []any{", keyParam, ", version, base}")
	if len(data) > 0 {
		g.P("  args = append(args,")
		for _, f := range data {
			g.P("    ", typedBindExprGo(f, "m"), ",")
		}
		g.P("  )")
	}
	if app != nil {
		g.P("  args = append(args, ", statusText, ")")
	}
	g.P("  return args, nil")
	g.P("}")
	g.P()

	// ── method ──────────────────────────────────────────────────────────────
	g.P("// ApplyStep records one step of a version's workflow. It is what the applier")
	g.P("// calls when a chain event comes back, and the only thing that writes")
	g.P("// ", n.Table, ".")
	g.P("//")
	g.P("// What it does depends on where the version stands:")
	g.P("//")
	g.P("//   - on a draft, it writes the application's own status and any shared")
	g.P("//     values the event carries;")
	g.P("//   - on the version in effect, it writes the status and nothing else —")
	g.P("//     fields must be nil, because changing data after a version has taken")
	g.P("//     effect means proposing a new version, and sdm.ErrStepNotAllowed is what")
	g.P("//     says so;")
	g.P("//   - on a version whose workflow is over, nothing: sdm.ErrFrozen.")
	g.P("//")
	g.P("// It always appends action to the version's decision trail — actor,")
	g.P("// organisation, decision, remark, transaction and time — with the empty")
	g.P("// fields filled in from the ctx and the clock.")
	g.P("//")
	if app != nil {
		g.P("// Then the status decides the rest. A value marked (sdm.effective) finishes")
		g.P("// the workflow: in one transaction the draft becomes EFFECTIVE, the version")
		g.P("// it replaces becomes SUPERSEDED with its period closed where the new one")
		g.P("// opens, and the current row is written from the version. A value marked")
		g.P("// (sdm.rejected) ends it the other way: the draft becomes REJECTED and the")
		g.P("// current row is untouched. Any other value leaves the version where it is.")
		g.P("//")
		g.P("// Either marker on a version that is not a draft is sdm.ErrMarkedNotDraft,")
		g.P("// and nothing is written: a version has one workflow, and once it has")
		g.P("// taken effect there is nothing left to end. What the rest of a business")
		g.P("// flow is recorded with is unmarked statuses.")
	} else {
		g.P("// Then the outcome decides the rest. sdm.StepEffective finishes the")
		g.P("// workflow: in one transaction the draft becomes EFFECTIVE, the version it")
		g.P("// replaces becomes SUPERSEDED with its period closed where the new one")
		g.P("// opens, and the current row is written from the version. sdm.StepRejected")
		g.P("// ends it the other way: the draft becomes REJECTED and the current row is")
		g.P("// untouched. sdm.StepOngoing leaves the version where it is.")
		g.P("//")
		g.P("// Either of the first two on a version that is not a draft is")
		g.P("// sdm.ErrMarkedNotDraft, and nothing is written: a version has one")
		g.P("// workflow, and once it has taken effect there is nothing left to end.")
	}
	g.P("//")
	g.P("// Where the status comes from is the application's business. ApplyStep takes")
	g.P("// it as an argument and never reads it out of an event, because an")
	g.P("// application's own statuses and the chain's need not be the same set — and")
	g.P("// where they are not, only the application can say which of its own a given")
	g.P("// event means. Some appliers take it from the event payload, others from")
	g.P("// their own record of the request they sent.")
	g.P("//")
	g.P("// Calling it twice with the same event is safe: the second call does nothing")
	g.P("// at all. The transaction hash on the action is how it tells — if the")
	g.P("// version's trail already holds it, the step has been recorded.")
	g.P("//")
	g.P("// A version this organisation has no row for is one another organisation")
	g.P("// proposed. ApplyStep writes it as a draft with source CHAIN first, from the")
	g.P("// values the step carries")
	if len(typedPiiSnapshotFields(msg)) > 0 {
		g.P("// and this organisation's own private values carried")
		g.P("// forward from the version in effect, where it holds any,")
	}
	g.P("// and then applies the step to it. So an organisation can be brought up from")
	g.P("// an empty database by replaying the chain, and a version whose very first")
	g.P("// event is the one that ends its workflow needs no special case.")
	g.P("func (r *", model, "Repo) ApplyStep(ctx context.Context, ", keyParam, " ", keyType, ", version int32, ", statusArg, " ", statusType, ", fields *", model, ", action sdm.Action, opts ...sdm.WriteOption) error {")
	g.P("  o := sdm.ApplyWriteOptions(opts)")
	if app != nil {
		g.P("  outcome := ", model, "StepOutcome(", statusArg, ")")
	} else {
		g.P("  if !outcome.Valid() {")
		g.P("    return fmt.Errorf(\"%w: ApplyStep takes one of sdm.StepOngoing, sdm.StepEffective or sdm.StepRejected, got %q\", sdm.ErrBadStatus, outcome)")
		g.P("  }")
	}
	g.P("  if action.Actor == \"\" { action.Actor = sdm.ActorFromContext(ctx) }")
	g.P("  if action.ActorOrg == \"\" { action.ActorOrg = sdm.ActorOrgFromContext(ctx) }")
	g.P("  if action.Decision == \"\" { action.Decision = ", statusText, " }")
	g.P("  if action.At.IsZero() { action.At = time.Now().UTC() }")
	g.P("  entry, err := sdmTypedAction(action)")
	g.P("  if err != nil { return err }")
	g.P("  key := ", typedKeyArgExpr(pk, keyParam))
	g.P()
	g.P("  err = sdmTypedTx(ctx, r.db, func(tx pgx.Tx) error {")
	g.P("    var (")
	g.P("      vs     string")
	g.P("      base   *int32")
	g.P("      from   *time.Time")
	g.P("      replay bool")
	g.P("      wrote  bool")
	g.P("    )")
	g.P("    switch err := tx.QueryRow(ctx, ", q.Probe.GoConst(), ", key, version, action.TxHash).")
	g.P("      Scan(&vs, &base, &from, &replay); {")
	g.P("    case errors.Is(err, pgx.ErrNoRows):")
	g.P("      // Another organisation proposed this version. Write it as a draft")
	g.P("      // from what the step carries, then step on it like any other.")
	g.P("      if fields == nil {")
	g.P("        return fmt.Errorf(\"%w: ", n.History, " %v version %d, and this step carries no values to write it from\",")
	g.P("          sdm.ErrNoSuchVersion, ", keyParam, ", version)")
	g.P("      }")
	g.P("      cur, err := sdmTypedOptionalVersion(ctx, tx, ", q.CurrentVersion.GoConst(), ", key)")
	g.P("      if err != nil { return err }")
	g.P("      args, err := ", lower, "AdoptArgs(key, version, cur, ", statusArg, ", fields)")
	g.P("      if err != nil { return err }")
	g.P("      if err := tx.QueryRow(ctx, ", q.AdoptDraft.GoConst(), ", args...).Scan(&version); err != nil { return err }")
	g.P("      vs, base, wrote = string(sdm.StatusDraft), cur, true")
	g.P("    case err != nil:")
	g.P("      return err")
	g.P("    }")
	g.P()
	g.P("    // The same event again. Not an error — a replayed stream and a retried")
	g.P("    // handler both reach it — but there is nothing left to do, and")
	g.P("    // appending a second identical decision would be a lie about the trail.")
	g.P("    //")
	g.P("    // This is decided before anything below, so replaying an event that")
	g.P("    // ended a workflow is still a no-op rather than an error about")
	g.P("    // ending it twice.")
	g.P("    if replay { return nil }")
	g.P()
	g.P("    // A status that ends a workflow can only end a draft's. On a version")
	g.P("    // that is already in effect there is nothing to end: a value that would")
	g.P("    // reject it cannot, because the object exists and other rows may")
	g.P("    // already point at it, and one that would take it effective has nothing")
	g.P("    // to do. The rest of a business flow is unmarked statuses.")
	g.P("    if outcome != sdm.StepOngoing && sdm.VersionStatus(vs) != sdm.StatusDraft {")
	g.P("      return fmt.Errorf(\"%w: ", n.History, " %v version %d is %s, and %s ends a workflow\",")
	g.P("        sdm.ErrMarkedNotDraft, ", keyParam, ", version, vs, ", statusText, ")")
	g.P("    }")
	g.P()
	g.P("    stmt, withData := ", q.StepDraft.GoConst(), ", false")
	g.P("    switch sdm.VersionStatus(vs) {")
	g.P("    case sdm.StatusDraft:")
	g.P("      if fields != nil && !wrote { stmt, withData = ", q.StepDraftData.GoConst(), ", true }")
	g.P("    case sdm.StatusEffective:")
	g.P("      if fields != nil {")
	g.P("        return fmt.Errorf(\"%w: ", n.History, " %v version %d is in effect\", sdm.ErrStepNotAllowed, ", keyParam, ", version)")
	g.P("      }")
	g.P("      stmt = ", q.StepEffective.GoConst())
	g.P("    default:")
	g.P("      return fmt.Errorf(\"%w: ", n.History, " %v version %d is %s\", sdm.ErrFrozen, ", keyParam, ", version, vs)")
	g.P("    }")
	g.P("    args, err := ", lower, "StepArgs(key, version, ", statusArg, ", fields, entry, action.TxHash, withData)")
	g.P("    if err != nil { return err }")
	g.P("    tag, err := tx.Exec(ctx, stmt, args...)")
	g.P("    if err != nil { return err }")
	g.P("    if tag.RowsAffected() == 0 {")
	g.P("      return fmt.Errorf(\"%w: ", n.History, " %v version %d\", sdm.ErrNoSuchVersion, ", keyParam, ", version)")
	g.P("    }")
	g.P()
	g.P("    switch outcome {")
	g.P("    case sdm.StepEffective:")
	g.P("      // The draft is about to take effect, so it must still be a change to")
	g.P("      // the version that is in effect now. If another version took effect")
	g.P("      // while this one was being decided on, applying it would discard")
	g.P("      // that silently.")
	g.P("      cur, err := sdmTypedOptionalVersion(ctx, tx, ", q.CurrentVersion.GoConst(), ", key)")
	g.P("      if err != nil { return err }")
	g.P("      if !sdmTypedSameVersion(cur, base) {")
	g.P("        return fmt.Errorf(\"%w: ", n.Table, " %v is at version %s, version %d was based on %s\",")
	g.P("          sdm.ErrStale, ", keyParam, ", sdmTypedVersionText(cur), version, sdmTypedVersionText(base))")
	g.P("      }")
	g.P("      var effFrom time.Time")
	g.P("      if err := tx.QueryRow(ctx, ", q.Promote.GoConst(), ", key, version, o.EffectiveDate).Scan(&effFrom); err != nil {")
	g.P("        return err")
	g.P("      }")
	g.P("      if _, err := tx.Exec(ctx, ", q.Supersede.GoConst(), ", key, version, effFrom); err != nil { return err }")
	g.P("      if _, err := tx.Exec(ctx, ", q.UpsertCurrent.GoConst(), ", key, version); err != nil { return err }")
	g.P("    case sdm.StepRejected:")
	g.P("      if _, err := tx.Exec(ctx, ", q.Reject.GoConst(), ", key, version); err != nil { return err }")
	g.P("    default:")
	g.P("      // An ordinary step. On the version in effect the current row carries")
	g.P("      // the application's status too, so it has to follow the history row.")
	g.P("      if sdm.VersionStatus(vs) == sdm.StatusEffective {")
	g.P("        if _, err := tx.Exec(ctx, ", q.UpsertCurrent.GoConst(), ", key, version); err != nil { return err }")
	g.P("      }")
	g.P("    }")
	g.P("    return nil")
	g.P("  })")
	g.P("  if err != nil { return sdmTypedErr(err) }")
	g.P("  return nil")
	g.P("}")
	g.P()
}

// generateTypedDiscardDraft emits DiscardDraft.
func generateTypedDiscardDraft(g *protogen.GeneratedFile, msg *protogen.Message, n typedNames, pk *protogen.Field) {
	model := n.Model
	q := buildTypedQueries(msg, n)
	keyType := typedKeyGoType(pk)
	keyParam := lowerFirst(pk.GoName)

	g.P("// DiscardDraft deletes a draft nobody is going to finish, freeing the")
	g.P("// version number for the next proposal — so the numbers this organisation")
	g.P("// allocates stay the ones the chain will carry.")
	g.P("//")
	g.P("// It is the one thing that removes a row from ", n.History, ", and it only")
	g.P("// ever removes a draft: a version whose workflow ended is part of the record,")
	g.P("// and sdm.ErrNotDraft is what says so.")
	g.P("func (r *", model, "Repo) DiscardDraft(ctx context.Context, ", keyParam, " ", keyType, ", version int32) error {")
	g.P("  tag, err := r.db.Exec(ctx, ", q.DiscardDraft.GoConst(), ", ", typedKeyArgExpr(pk, keyParam), ", version)")
	g.P("  if err != nil { return sdmTypedErr(err) }")
	g.P("  if tag.RowsAffected() == 0 {")
	g.P("    return fmt.Errorf(\"%w: ", n.History, " %v version %d\", sdm.ErrNotDraft, ", keyParam, ", version)")
	g.P("  }")
	g.P("  return nil")
	g.P("}")
	g.P()
}
