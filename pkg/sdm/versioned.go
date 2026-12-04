package sdm

import (
	"context"
	"errors"
	"time"
)

// The vocabulary of the typed-versioned storage mode, shared by every repo
// sdm generates for it. It lives here rather than in the generated helpers for
// the same reason the actor context key does: a value an application passes in
// one package has to be the same value the repo in another package compares
// against, and errors.Is has to work across packages.

// VersionStatus is where one version of an object stands in its own
// lifecycle — not where the transaction that carries it stands, and not what
// the application thinks the object is doing.
//
// Those are three different things, and sdm only owns this one. The
// application's own status is an ordinary enum column on the entity, marked
// with (sdm.app_status). Whether a transaction is in flight, sent or failed is
// the application's outbox's business: sdm has no column for it and makes no
// assumption about it.
type VersionStatus string

// The four statuses a version can have.
const (
	// StatusDraft is a version going through its workflow. It is not in force,
	// its data may still change, and at most one version per object may be in
	// this status at a time.
	StatusDraft VersionStatus = "DRAFT"
	// StatusEffective is the version in force: its workflow finished with a
	// value marked (sdm.effective). There is at most one per object, and it is
	// the version the current row holds.
	//
	// It says the workflow is done, not that the chain has confirmed
	// anything — confirmation is what made the applier write the step that
	// finished it.
	StatusEffective VersionStatus = "EFFECTIVE"
	// StatusSuperseded is a version that was in force until a newer one took
	// effect. Its effective_to is where the newer one starts.
	StatusSuperseded VersionStatus = "SUPERSEDED"
	// StatusRejected is a version whose workflow ended without it taking
	// effect. It is kept: a proposal that was made and refused is part of the
	// record.
	StatusRejected VersionStatus = "REJECTED"
)

// Valid reports whether s is one of the four statuses the history table's
// CHECK constraint permits.
func (s VersionStatus) Valid() bool {
	switch s {
	case StatusDraft, StatusEffective, StatusSuperseded, StatusRejected:
		return true
	}
	return false
}

// Settled reports whether a version's workflow is over. A settled version's
// data can no longer change; only its decision trail grows.
func (s VersionStatus) Settled() bool {
	return s == StatusSuperseded || s == StatusRejected
}

// StepOutcome is what a step does to a version's own lifecycle, for an entity
// that has no (sdm.app_status) field to read it from.
//
// An entity that has one does not use this: its ApplyStep takes a value of
// that enum, and the (sdm.effective) and (sdm.rejected) markers on the value
// say the same thing. This is the same choice, made explicitly, for an entity
// whose workflow is not modelled as a status column.
type StepOutcome string

// The three things a step can do to a version.
const (
	// StepOngoing leaves the version where it is. The step is recorded and
	// the draft stays open.
	StepOngoing StepOutcome = "ONGOING"
	// StepEffective finishes the workflow: the draft takes effect, the version
	// it replaces is superseded, and the current row is written from it.
	StepEffective StepOutcome = "EFFECTIVE"
	// StepRejected ends the workflow without the version taking effect. The
	// current row is left alone.
	StepRejected StepOutcome = "REJECTED"
)

// Valid reports whether o is one of the three outcomes.
func (o StepOutcome) Valid() bool {
	switch o {
	case StepOngoing, StepEffective, StepRejected:
		return true
	}
	return false
}

// Action is one entry in a version's actions list: who did what to the
// version, when, and in which chain transaction. ApplyStep appends exactly one
// per call, so the list is the version's decision trail.
//
// What the decisions mean, who may make them and how many are needed is the
// application's to define — sdm only stores them.
//
// A decision's free-text note belongs in Remark here, not in a field of the
// entity. Recording a decision then never produces a new version: the entity's
// data is what a version is, and a note about a decision is not data about the
// object.
type Action struct {
	Actor    string `json:"actor,omitempty"`
	ActorOrg string `json:"actor_org,omitempty"`
	Decision string `json:"decision,omitempty"`
	Remark   string `json:"remark,omitempty"`
	// TxHash is the chain transaction this step was made in. ApplyStep is
	// idempotent on it: a second call carrying a hash the version's trail
	// already holds does nothing at all, which is what makes replaying an
	// event stream safe.
	TxHash []byte    `json:"tx_hash,omitempty"`
	At     time.Time `json:"at"`
}

// Page is one page of a List result. A zero Limit means "no limit".
type Page struct {
	Limit  int32
	Offset int32
}

// WriteOptions carries the parts of a write that are neither the values nor
// the identity. Set them with the With* options.
type WriteOptions struct {
	// EffectiveFrom is the instant a proposed version should take effect from,
	// for a change agreed now and due later. Left unset, the step that
	// finishes the workflow makes the version effective from the moment it
	// runs. Nothing schedules a future time: the version becomes EFFECTIVE
	// when the step says so, and effective_from is what AsOf reads.
	EffectiveFrom *time.Time
	// Remark is the note that travels with the version itself. A note about a
	// decision belongs on the Action instead.
	Remark *string
	// EffectiveDate is the instant the step that finishes a workflow puts the
	// version into effect from, overriding both the time the proposal asked
	// for and the moment the step runs. Set it with WithEffectiveDate.
	//
	// It is what makes applying deterministic: an applier replaying the chain
	// writes the time the event carries rather than the moment it happens to
	// catch up, so two organisations that have seen the same events hold the
	// same periods.
	EffectiveDate *time.Time
	// TxHash is the chain transaction a row came from, for the direct writes
	// of an unversioned entity — (sdm.versioned) = false — which have no
	// version to hang a transaction trail on and store it on the row itself.
	// The versioned path ignores it: there, a transaction is recorded against
	// a version by the Action that ApplyStep appends.
	TxHash []byte
}

// WriteOption configures one write.
type WriteOption func(*WriteOptions)

// WithEffectiveFrom sets the instant the proposed version takes effect from.
// It is stored as given: pass the start of a day to mean a whole day, in
// whichever zone that day belongs to.
func WithEffectiveFrom(t time.Time) WriteOption {
	return func(o *WriteOptions) { o.EffectiveFrom = &t }
}

// WithEffectiveDate sets the instant a finishing step puts the version into
// effect from. It is stored exactly as given — nothing is rounded to a day —
// and the version it replaces is closed at that same instant, so the two
// periods abut and AsOf still has exactly one answer.
//
// A timestamptz keeps microseconds, so a t carrying nanoseconds reads back
// truncated to the microsecond. Nothing else about it is altered.
//
// To mean a whole day, pass that day's start in the zone the day is reckoned
// in: time.Date(y, m, d, 0, 0, 0, 0, loc). sdm will not choose the zone for
// you, because which zone a civil date means belongs to the application.
//
// Without it: the version's own effective_from, or now where the proposal
// named none.
func WithEffectiveDate(t time.Time) WriteOption {
	return func(o *WriteOptions) { o.EffectiveDate = &t }
}

// WithRemark sets the remark stored with the version itself, or, for an
// unversioned entity, on the row.
func WithRemark(s string) WriteOption {
	return func(o *WriteOptions) { o.Remark = &s }
}

// WithTxHash sets the chain transaction an unversioned entity's row came from.
// It applies to Insert, Update and Upsert — the writes of an entity declared
// (sdm.versioned) = false — and is ignored everywhere else.
func WithTxHash(h []byte) WriteOption {
	return func(o *WriteOptions) { o.TxHash = h }
}

// ApplyWriteOptions folds a list of options into a WriteOptions. Called by the
// generated repos.
func ApplyWriteOptions(opts []WriteOption) WriteOptions {
	var o WriteOptions
	for _, fn := range opts {
		if fn != nil {
			fn(&o)
		}
	}
	return o
}

// The errors the typed-versioned repos return. Match them with errors.Is: the
// returned error wraps one of these around the message the database produced,
// so a caller can branch on the kind and still log what happened.
var (
	// ErrDraftOpen means the object already has a draft going through its
	// workflow. One at a time: the way forward is to finish the one that is
	// there — a step that takes it effective or rejects it — or to discard it.
	// It is also what a race between two first proposals reports to the loser.
	ErrDraftOpen = errors.New("sdm: the object already has an open draft")

	// ErrStale means the object moved on while the draft was going through its
	// workflow: the version in effect is no longer the one the draft was based
	// on, so taking it effective would silently discard what happened in
	// between. Reread the object and propose again from where it now is.
	ErrStale = errors.New("sdm: the draft was based on a version that is no longer in effect")

	// ErrBadTransition means something tried to move a version's
	// version_status somewhere it cannot go. Only three moves exist: a draft
	// takes effect, a draft is rejected, and the version in effect is
	// superseded. A version is also always born a DRAFT.
	ErrBadTransition = errors.New("sdm: not an allowed version_status transition")

	// ErrFrozen means something tried to change the data of a version that is
	// no longer a draft. Once a version's workflow is over, what it holds is
	// what was decided on: changing the object means proposing a new version.
	//
	// The application's own status column is exempt while the version is in
	// effect — that is the one thing a step may still write — and nothing but
	// the decision trail may change on a superseded or rejected version.
	ErrFrozen = errors.New("sdm: the data of a version that has left DRAFT cannot change")

	// ErrVersionMismatch means a current row was written holding values that
	// are not those of the version it names, or naming a version that is not
	// EFFECTIVE. ApplyStep writes the current row from the version, so this
	// points at a write that did not go through it.
	ErrVersionMismatch = errors.New("sdm: the current row disagrees with the history version it holds")

	// ErrNotDraft means a draft-only write found a version that is not a
	// draft: UpdateDraftPII, which may only touch an open draft, or
	// DiscardDraft, which may only drop one.
	ErrNotDraft = errors.New("sdm: only an open DRAFT can be changed or discarded")

	// ErrStepNotAllowed means ApplyStep was given shared fields to write on a
	// version that is already in effect. A step on an effective version may
	// write the application's own status and nothing else: changing data after
	// a version has taken effect means proposing a new version.
	ErrStepNotAllowed = errors.New("sdm: a step on an EFFECTIVE version may not change data")

	// ErrMarkedNotDraft means a status marked (sdm.effective) or
	// (sdm.rejected) was written on a version that is not a draft.
	//
	// Those markers end a workflow, and a version has one workflow. Once it
	// has taken effect there is nothing left to end: a value that would reject
	// it cannot — the object exists, and other rows may already point at it —
	// and a value that would take it effective has nothing to do. What a step
	// on the version in effect may write is an unmarked status, which is how
	// the rest of a business flow is recorded.
	//
	// Nothing is written when this is returned. Replaying an event that was
	// already recorded is still a no-op, decided by its transaction hash
	// before this is checked.
	ErrMarkedNotDraft = errors.New("sdm: a status that ends a workflow can only be written on a DRAFT")

	// ErrActionsAppendOnly means something tried to rewrite or shorten a
	// version's decision trail. A step may be appended; what was recorded
	// cannot be edited after the fact. The same holds for tx_hashes.
	ErrActionsAppendOnly = errors.New("sdm: a version's actions is append-only")

	// ErrTxHashesAppendOnly means something tried to rewrite or shorten a
	// version's tx_hashes.
	ErrTxHashesAppendOnly = errors.New("sdm: a version's tx_hashes is append-only")

	// ErrNoSuchVersion means the named version of the object does not exist.
	ErrNoSuchVersion = errors.New("sdm: no such version")

	// ErrNoSuchObject means a direct write of an unversioned entity found
	// nothing to write to: Update or Delete named a row that is not there.
	// Insert reports a unique violation instead, because the row being there
	// already is the opposite problem.
	ErrNoSuchObject = errors.New("sdm: no such object")

	// ErrBadStatus means a status or an outcome was passed that is not one of
	// the values sdm knows.
	ErrBadStatus = errors.New("sdm: status not allowed here")
)

// actorOrgKey is the context key carrying the actor's organisation, which the
// typed-versioned repos store in proposed_by_org and in each action. Separate
// from actorKey so an application that only tracks people keeps working.
type actorOrgKey struct{}

// CtxWithActorOrg returns a derived context carrying the organisation the
// actor belongs to. The generated ProposeVersion stores it in
// proposed_by_org, and ApplyStep fills it in on the action it appends where
// the action did not name one, so a decision trail says which organisation
// each step came from.
//
// Pair it with CtxWithActor:
//
//	ctx = sdm.CtxWithActorOrg(sdm.CtxWithActor(ctx, "alice"), "acme")
func CtxWithActorOrg(ctx context.Context, org string) context.Context {
	return context.WithValue(ctx, actorOrgKey{}, org)
}

// ActorOrgFromContext extracts the organisation installed by CtxWithActorOrg,
// or "" if absent.
func ActorOrgFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(actorOrgKey{}).(string); ok {
		return v
	}
	return ""
}
