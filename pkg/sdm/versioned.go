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
	Actor    string    `json:"actor,omitempty"`
	ActorOrg string    `json:"actor_org,omitempty"`
	Decision string    `json:"decision,omitempty"`
	Remark   string    `json:"remark,omitempty"`
	At       time.Time `json:"at"`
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
	// effective_from is what AsOf reads.
	EffectiveFrom *time.Time
	// Remark is the note that travels with the version and ends up on the
	// current row once the version is in effect.
	Remark *string
}

// ProposeOption configures one proposal.
type ProposeOption func(*ProposeOptions)

// WithEffectiveFrom sets the date the proposed version takes effect from.
func WithEffectiveFrom(d time.Time) ProposeOption {
	return func(o *ProposeOptions) { o.EffectiveFrom = &d }
}

// WithRemark sets the remark stored with the proposed version.
func WithRemark(s string) ProposeOption {
	return func(o *ProposeOptions) { o.Remark = &s }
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

	// ErrNoSuchVersion means the named version of the object does not exist.
	ErrNoSuchVersion = errors.New("sdm: no such version")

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
