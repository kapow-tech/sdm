package generator

import (
	"strings"

	"google.golang.org/protobuf/compiler/protogen"
)

// This file is the single source of truth for every identifier shared between
// the two halves of the sqlc engine: the `-- name:` tags written into
// <prefix>_sdm_queries.sql (sqlc_queries.go) and the Go call sites that invoke
// the methods sqlc derives from those tags (sqlc_repo.go). Both halves call
// these helpers, so a rename can't desynchronise the SQL from the Go that
// calls it.

// sqlcNames bundles the per-message table, view and query identifiers.
type sqlcNames struct {
	Model      string // User
	Lower      string // user
	PiiTable   string // pii_users
	ChainTable string // chain_users
	AuditTable string // audit_pii_users
	View       string // users
	DraftView  string // users_with_drafts
}

func newSqlcNames(msg *protogen.Message) sqlcNames {
	model := msg.GoIdent.GoName
	lower := strings.ToLower(model)
	return sqlcNames{
		Model:      model,
		Lower:      lower,
		PiiTable:   "pii_" + lower + "s",
		ChainTable: "chain_" + lower + "s",
		AuditTable: "audit_pii_" + lower + "s",
		View:       lower + "s",
		DraftView:  lower + "s_with_drafts",
	}
}

// ── Query names ─────────────────────────────────────────────────────────────
// Each returns the exact string used after `-- name:`; sqlc turns it into a
// method of the same name on *Queries, a <Name>Params struct when the query
// takes more than one parameter, and a <Name>Row struct when the result shape
// doesn't match a single table or view.

func (n sqlcNames) QCreatePii() string     { return "Create" + n.Model + "Pii" }
func (n sqlcNames) QUpsertPii() string     { return "Upsert" + n.Model + "Pii" }
func (n sqlcNames) QUpdatePii() string     { return "Update" + n.Model + "Pii" }
func (n sqlcNames) QSoftDeletePii() string { return "SoftDelete" + n.Model + "Pii" }
func (n sqlcNames) QGetPii() string        { return "Get" + n.Model + "Pii" }

func (n sqlcNames) QGetView() string           { return "Get" + n.Model }
func (n sqlcNames) QGetViewWithDrafts() string { return "Get" + n.Model + "WithDrafts" }

// QGetViewBy / QListViewBy are the per-field lookups. `field` is the proto
// field's Go name, so FetchByEmail reads GetUserByEmail.
func (n sqlcNames) QGetViewBy(field string) string { return "Get" + n.Model + "By" + field }
func (n sqlcNames) QGetViewByWithDrafts(field string) string {
	return "Get" + n.Model + "By" + field + "WithDrafts"
}
func (n sqlcNames) QListViewBy(field string) string { return "List" + n.Model + "sBy" + field }
func (n sqlcNames) QListViewByWithDrafts(field string) string {
	return "List" + n.Model + "sBy" + field + "WithDrafts"
}

func (n sqlcNames) QExists() string               { return "Exists" + n.Model }
func (n sqlcNames) QExistsBy(field string) string { return "Exists" + n.Model + "By" + field }

func (n sqlcNames) QInsertChain() string      { return "Insert" + n.Model + "Chain" }
func (n sqlcNames) QInsertChainDraft() string { return "Insert" + n.Model + "ChainDraft" }
func (n sqlcNames) QListLatestChain() string  { return "List" + n.Model + "LatestChainValues" }
func (n sqlcNames) QListLatestCommitted() string {
	return "List" + n.Model + "LatestCommittedChainValues"
}
func (n sqlcNames) QCommitChain() string   { return "Commit" + n.Model + "Chain" }
func (n sqlcNames) QDropChain() string     { return "Drop" + n.Model + "Chain" }
func (n sqlcNames) QListChangeLog() string { return "List" + n.Model + "ChangeLog" }
func (n sqlcNames) QCountChainValue() string {
	return "Count" + n.Model + "ChainFieldValue"
}
func (n sqlcNames) QListAudit() string { return "List" + n.Model + "Audit" }

// QSetSdmActor is package-scoped rather than per-message: one query, emitted
// once into the shared query file, installs the transaction-local `sdm.actor`
// session variable that the audit trigger reads.
const QSetSdmActor = "SetSdmActor"

// ── sqlc-derived Go identifiers ─────────────────────────────────────────────
// sqlc names the struct for a table or view after the singularised, camel-cased
// relation name; these helpers reproduce that so the repo can declare the types
// it receives. Only the regular plural-"s" relations SDM itself emits are
// covered — SDM always appends "s", so stripping it is exact.

// SqlcStruct converts a relation name sdm emitted into the Go struct name sqlc
// generates for it: pii_users → PiiUser, chain_users → ChainUser, users → User,
// users_with_drafts → UsersWithDraft (sqlc singularises only the final word).
func SqlcStruct(relation string) string {
	parts := strings.Split(relation, "_")
	last := len(parts) - 1
	parts[last] = singularise(parts[last])
	for i, p := range parts {
		parts[i] = camel(p)
	}
	return strings.Join(parts, "")
}

// singularise drops a trailing "s" — sufficient because every relation name
// SDM generates is formed by appending "s" to a lower-cased message name.
func singularise(word string) string {
	if strings.HasSuffix(word, "s") && len(word) > 1 {
		return word[:len(word)-1]
	}
	return word
}

func camel(word string) string {
	if word == "" {
		return ""
	}
	return strings.ToUpper(word[:1]) + word[1:]
}
