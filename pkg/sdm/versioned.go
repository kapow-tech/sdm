package sdm

import (
	"context"
	"errors"
	"time"
)

// The vocabulary of the typed-versioned storage mode, shared by every repo
// sdm generates for it. It lives here rather than in the generated helpers for
// the same reason the actor context key does: a status an application sets in
// one package has to be the same value the repo in another package compares
// against, and errors.Is has to work across packages.

// ProposalStatus is the status of one version of an object.
//
// The application owns the first four and moves between them as its approval
// flow requires; the database only keeps the set closed. The last two are the
// database's: it assigns them when a version is applied, and rejects an
// application that tries to set them.
type ProposalStatus string

// The statuses of a version.
const (
	// StatusDraft is an editable proposal: its snapshot may still change.
	StatusDraft ProposalStatus = "DRAFT"
	// StatusInApproval is a proposal under review. From here on the snapshot
	// is frozen — what was submitted is what is being decided on.
	StatusInApproval ProposalStatus = "IN_APPROVAL"
	// StatusApproved is a proposal cleared to take effect. Apply is what makes
	// it do so.
	StatusApproved ProposalStatus = "APPROVED"
	// StatusRejected is a proposal that will not take effect. It is kept.
	StatusRejected ProposalStatus = "REJECTED"
	// StatusEffective is the version in effect. Set by the database when a
	// version is applied; there is at most one per object.
	StatusEffective ProposalStatus = "EFFECTIVE"
	// StatusSuperseded is a version that was in effect and has been replaced.
	// Set by the database, with effective_to closing its period.
	StatusSuperseded ProposalStatus = "SUPERSEDED"
)

// IsOpen reports whether a version is an open proposal: at most one version
// per object may be open at a time.
func (s ProposalStatus) IsOpen() bool {
	return s == StatusDraft || s == StatusInApproval || s == StatusApproved
}

// IsApplicationOwned reports whether the application may set this status. The
// two it may not are assigned by the database when a version is applied.
func (s ProposalStatus) IsApplicationOwned() bool {
	switch s {
	case StatusDraft, StatusInApproval, StatusApproved, StatusRejected:
		return true
	}
	return false
}

// IsChainRecordable reports whether RecordFromChain may record this status.
// Approvals happen on chain, so what arrives from it is a proposal under
// review, one that was approved, or one that was rejected. DRAFT never does:
// a draft is the one state that stays inside the organisation that wrote it.
// EFFECTIVE and SUPERSEDED never do either — those are the database's, set
// when a version is applied.
func (s ProposalStatus) IsChainRecordable() bool {
	switch s {
	case StatusInApproval, StatusApproved, StatusRejected:
		return true
	}
	return false
}

// Valid reports whether s is one of the six statuses the history table's CHECK
// constraint permits.
func (s ProposalStatus) Valid() bool {
	return s.IsApplicationOwned() || s == StatusEffective || s == StatusSuperseded
}

// Action is one entry in a version's actions list: who did what to the
// proposal, and when. The generated SetStatus appends one per call, so the
// list is the decision trail of the version.
//
// What the decisions mean, who may make them and how many are needed is the
// application's to define — sdm only stores them.
type Action struct {
	Actor    string `json:"actor,omitempty"`
	ActorOrg string `json:"actor_org,omitempty"`
	Decision string `json:"decision,omitempty"`
	Remark   string `json:"remark,omitempty"`
	// TxHash is the chain transaction this decision was made in, for a
	// decision that was. The version's tx_hashes holds the same hashes in
	// order; this says which action each one belongs to.
	TxHash []byte    `json:"tx_hash,omitempty"`
	At     time.Time `json:"at"`
}

// Page is one page of a List result. A zero Limit means "no limit".
type Page struct {
	Limit  int32
	Offset int32
}

// ProposeOptions carries the parts of a proposal that are not the snapshot,
// the base version or the status. Set them with the With* options.
type ProposeOptions struct {
	// EffectiveFrom is the date the version should take effect from, for a
	// change agreed now and due later. Left unset, applying the version makes
	// it effective from the day it is applied. Nothing schedules a future
	// date: the version becomes EFFECTIVE when Apply runs, and
	// effective_from is what AsOf reads. Applying with WithEffectiveDate
	// overrides it.
	EffectiveFrom *time.Time
	// Remark is the note that travels with the version and ends up on the
	// current row once the version is in effect.
	Remark *string
	// ApplyIfApproved makes RecordFromChain apply the version, in the same
	// transaction, when the status it recorded is APPROVED. Without it
	// recording and applying are separate: the gateway records every chain
	// step and decides for itself when the organisation wants the version in
	// effect. Propose ignores it — a proposal is never applied by writing it.
	ApplyIfApproved bool
	// EffectiveDate is the date the applier puts the version into effect
	// from, overriding both the effective_from the proposal carries and the
	// date the apply happens on. Set it with WithEffectiveDate. Propose
	// ignores it: the date a proposer asks for is EffectiveFrom, and this is
	// the date the version is actually given when it goes into effect.
	EffectiveDate *time.Time
	// TxHash is the chain transaction a row came from, for the direct writes
	// of an unversioned entity — (sdm.versioned) = false — which have no
	// version to hang a transaction trail on and store it on the row itself.
	// Set it with WithTxHash. The versioned path ignores it: there, a
	// transaction is recorded against a version by RecordFromChain and the
	// current row's tx_hash is copied from it by Apply.
	TxHash []byte
}

// ProposeOption configures one proposal.
type ProposeOption func(*ProposeOptions)

// WithEffectiveFrom sets the date the proposed version takes effect from.
func WithEffectiveFrom(d time.Time) ProposeOption {
	return func(o *ProposeOptions) { o.EffectiveFrom = &d }
}

// ApplyIfApproved makes RecordFromChain put the version into effect, in the
// transaction it recorded it in, when the status it recorded is APPROVED.
func ApplyIfApproved() ProposeOption {
	return func(o *ProposeOptions) { o.ApplyIfApproved = true }
}

// WithEffectiveDate sets the date an apply puts the version into effect from —
// the date part of d, read in UTC. The version becomes EFFECTIVE from that
// date and the version it replaces is closed there, so the two periods still
// abut and AsOf still has exactly one answer.
//
// It overrides what the proposal asked for with WithEffectiveFrom, and it
// overrides the date the apply runs on, which is what makes applying
// deterministic: an applier replaying the chain writes the date the event
// carries rather than the day it happens to catch up, so two organisations
// that have seen the same chain hold the same periods.
//
// Without it nothing changes: the version's own effective_from, or the current
// date where the proposal named none.
func WithEffectiveDate(d time.Time) ProposeOption {
	return func(o *ProposeOptions) {
		d = d.UTC()
		day := time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, time.UTC)
		o.EffectiveDate = &day
	}
}

// WithRemark sets the remark stored with the proposed version, or, for an
// unversioned entity, on the row itself.
func WithRemark(s string) ProposeOption {
	return func(o *ProposeOptions) { o.Remark = &s }
}

// WithTxHash sets the chain transaction an unversioned entity's row came from.
// It applies to Insert, Update and Upsert — the writes of an entity declared
// (sdm.versioned) = false — and is ignored everywhere else, because a
// versioned row's tx_hash is copied from the version it holds.
func WithTxHash(h []byte) ProposeOption {
	return func(o *ProposeOptions) { o.TxHash = h }
}

// ApplyProposeOptions folds a list of options into a ProposeOptions. Called by
// the generated repos.
func ApplyProposeOptions(opts []ProposeOption) ProposeOptions {
	var o ProposeOptions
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
	// ErrOpenProposal means the object already has a proposal that is open —
	// DRAFT, IN_APPROVAL or APPROVED. Only one may be open at a time, so the
	// way forward is to apply, reject or finish the one that is there. It is
	// also what a race between two first proposals reports to the loser.
	ErrOpenProposal = errors.New("sdm: the object already has an open proposal")

	// ErrNotApproved means Apply was asked to put a version into effect that
	// is not APPROVED — it may still be in approval, it may have been
	// rejected, or it may not exist.
	ErrNotApproved = errors.New("sdm: the version is not APPROVED")

	// ErrStale means the object moved on after the proposal was written: the
	// version in effect is no longer the one the proposal was based on, so
	// applying it would silently discard whatever happened in between. Reread
	// the object and propose again from where it now is.
	ErrStale = errors.New("sdm: the proposal was based on a version that is no longer in effect")

	// ErrReservedStatus means something tried to set EFFECTIVE or SUPERSEDED
	// directly. The database assigns those when a version is applied.
	ErrReservedStatus = errors.New("sdm: EFFECTIVE and SUPERSEDED are set by the database, not by the application")

	// ErrSnapshotFrozen means something tried to change the values of a
	// version that has left DRAFT. A proposal under review, approved or
	// applied holds what was decided on.
	ErrSnapshotFrozen = errors.New("sdm: the snapshot of a version that has left DRAFT cannot change")

	// ErrVersionMismatch means a current row was written with a tx_hash or a
	// remark that does not match the history version it claims to hold. Apply
	// copies both from the history row, so this points at a write that did
	// not go through it.
	ErrVersionMismatch = errors.New("sdm: the current row disagrees with the history version it holds")

	// ErrChainMismatch means a chain step names a version this organisation
	// already holds, but with different shared values. The snapshot of a
	// version is what was proposed; a step that disagrees about it is not a
	// step on the same version, and recording it would quietly rewrite what
	// is under approval. Either the event is for another object, or the two
	// organisations are not looking at the same proposal.
	ErrChainMismatch = errors.New("sdm: the chain step's shared values differ from the recorded version's")

	// ErrVersionDrift means the version number on a chain event is not the one
	// this organisation would allocate next — it has a version the chain does
	// not, or it is missing one the chain has. Recording it anyway would leave
	// the history tables of two organisations disagreeing about what version a
	// change is, so the applier has to catch up or be repaired first.
	ErrVersionDrift = errors.New("sdm: the chain event's version is not the next one here")

	// ErrNotDraft means DiscardDraft was asked to drop a version that is not a
	// DRAFT. Every other version is kept: a proposal that was submitted, even
	// one that was rejected, is part of the record.
	ErrNotDraft = errors.New("sdm: only a DRAFT can be discarded")

	// ErrTxHashesAppendOnly means something tried to rewrite or shorten a
	// version's tx_hashes. A chain step may be appended; the trail of how a
	// version was approved cannot be edited after the fact.
	ErrTxHashesAppendOnly = errors.New("sdm: a version's tx_hashes is append-only")

	// ErrNoSuchVersion means the named version of the object does not exist.
	ErrNoSuchVersion = errors.New("sdm: no such version")

	// ErrNoSuchObject means a direct write of an unversioned entity found
	// nothing to write to: Update or Delete named a row that is not there.
	// Insert reports a unique violation instead, because the row being there
	// already is the opposite problem.
	ErrNoSuchObject = errors.New("sdm: no such object")

	// ErrNotOpen means SetStatus found nothing to change: either the version
	// does not exist, or it has already been applied and its status is the
	// database's to set.
	ErrNotOpen = errors.New("sdm: no open version to change the status of")

	// ErrBadStatus means a status was passed where it is not allowed — a
	// status outside the set, or one of the database's own where the
	// application's was expected.
	ErrBadStatus = errors.New("sdm: status not allowed here")
)

// actorOrgKey is the context key carrying the actor's organisation, which the
// typed-versioned repos store in proposed_by_org and in each action. Separate
// from actorKey so an application that only tracks people keeps working.
type actorOrgKey struct{}

// CtxWithActorOrg returns a derived context carrying the organisation the
// actor belongs to. The generated Propose stores it in proposed_by_org, and
// SetStatus puts it on the action it appends, so a decision trail says which
// organisation each decision came from.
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
