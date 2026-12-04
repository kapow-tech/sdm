package generator

// The proto set the typed-versioned tests generate from. Between them the
// three files cover every shape the layout treats differently: an entity with
// both tiers, one with shared fields only, a local one, the annotations that
// are new in this mode, and a foreign key from one file into another.

// typedOrgProto holds the referenced entity — shared fields only, so no
// private tier, plus a type override and a CHECK — and the two unversioned
// entities: one with a private tier, one local. Between them and the other two
// files the fixtures cover all four combinations of
// (sdm.local) x (sdm.versioned).
const typedOrgProto = `syntax = "proto3";
package org;

import "sdmprotos/annotations.proto";

option go_package = "example.com/app/org";

message Organisation {
  string org_id  = 1 [(sdm.primary_key) = true];
  string name    = 2 [(sdm.unique) = true];
  string country = 3 [(sdm.sql_type) = "char(2)", (sdm.check) = "country = upper(country)"];
  bool   active  = 4;
}

// Ledger is unversioned with a private tier: two current tables, no history,
// no triggers, and a foreign key from an unversioned entity into a versioned
// one.
message Ledger {
  option (sdm.versioned) = false;

  string ledger_id   = 1 [(sdm.primary_key) = true];
  string account_ref = 2 [(sdm.pii) = true, (sdm.query_index) = true];
  string org_id      = 3 [(sdm.references) = "Organisation.org_id", (sdm.query_index) = true];
  string label       = 4 [(sdm.unique) = true];
  string currency    = 5 [(sdm.sql_type) = "char(3)", (sdm.check) = "currency = upper(currency)"];
  int64  balance     = 6 [(sdm.check) = "balance >= 0"];
  optional string note = 7;
}

// Device is unversioned and local: one table, and (sdm.pii) has no tier to
// hide from, so owner is an ordinary column on it.
message Device {
  option (sdm.local) = true;
  option (sdm.versioned) = false;

  string device_id    = 1 [(sdm.primary_key) = true];
  string owner        = 2 [(sdm.pii) = true];
  string label        = 3 [(sdm.unique) = true];
  int64  last_seen_ms = 4 [(sdm.query_index) = true];
}
`

// typedInvoiceProto is the entity with both tiers, and carries one field of
// every kind that takes its own code path: an optional scalar, an optional
// timestamp, bytes, an enum, a repeated scalar, a nested message, a repeated
// message and an (sdm.json) string. It also declares an enum it never stores.
const typedInvoiceProto = `syntax = "proto3";
package billing;

import "google/protobuf/timestamp.proto";
import "sdmprotos/annotations.proto";

option go_package = "example.com/app/billing";

message Money {
  string amount   = 1;
  string currency = 2;
}

message Invoice {
  // ApprovalStage is the application's approval ladder: declared here, stored
  // nowhere. sdm emits the Go enum and nothing in the database.
  enum ApprovalStage {
    APPROVAL_STAGE_UNSPECIFIED = 0;
    MAKER = 1;
    CHECKER = 2;
    APPROVER = 3;
  }

  enum Kind {
    KIND_UNSPECIFIED = 0;
    GOODS = 1;
    SERVICES = 2;
  }

  // Status is the application's own status — what an invoice is doing, as the
  // application understands it. sdm neither defines these values nor enforces
  // an order between them; what it reads is the two markers, which say which
  // of them end a version's workflow.
  //
  // The field is called status. That name is free because sdm's own lifecycle
  // column is version_status.
  enum Status {
    STATUS_UNSPECIFIED = 0;
    CREATED = 1;
    SELLER_APPROVED = 2;
    BUYER_APPROVED = 3 [(sdm.effective) = true];
    REFUSED = 4 [(sdm.rejected) = true];
  }

  string invoice_id = 1 [(sdm.primary_key) = true];

  string seller_gst = 2 [(sdm.pii) = true, (sdm.query_index) = true];
  string buyer_name = 3 [(sdm.pii) = true];

  string org_id     = 4 [(sdm.references) = "Organisation.org_id", (sdm.query_index) = true];
  string amount     = 5 [(sdm.sql_type) = "numeric(78,0)", (sdm.field_group) = "money"];
  string currency   = 6 [(sdm.sql_type) = "char(3)", (sdm.check) = "currency = upper(currency)", (sdm.field_group) = "money"];
  int64  line_count = 7 [(sdm.check) = "line_count >= 0"];
  optional string note = 8;
  bool   disputed   = 9;
  bytes  doc_hash   = 10;
  google.protobuf.Timestamp issued_at = 11 [(sdm.query_index) = true];
  optional google.protobuf.Timestamp settled_at = 12;
  repeated string tags = 13;
  Kind   kind       = 14;
  optional Money total = 15;
  repeated Money lines = 16;
  string metadata   = 17 [(sdm.json) = true];
  Status status     = 18 [(sdm.app_status) = true];
}

// Mandate is versioned and points at an unversioned entity: the foreign key
// the other way round from Ledger's.
message Mandate {
  // Marked the other way round from Invoice.Status: here the value that ends a
  // workflow successfully is not the last one declared, and there are two ways
  // for it to end badly.
  enum State {
    STATE_UNSPECIFIED = 0;
    REQUESTED = 1;
    ACTIVE = 2 [(sdm.effective) = true];
    DECLINED = 3 [(sdm.rejected) = true];
    WITHDRAWN = 4 [(sdm.rejected) = true];
  }

  string mandate_id  = 1 [(sdm.primary_key) = true];
  string ledger_id   = 2 [(sdm.references) = "Ledger.ledger_id"];
  string status_note = 3;
  optional string holder = 4 [(sdm.pii) = true];
  State  state       = 5 [(sdm.app_status) = true];
}
`

// typedReminderProto is the local entity, with an optional int32 and an
// optional (sdm.json) string.
const typedReminderProto = `syntax = "proto3";
package reminder;

import "google/protobuf/timestamp.proto";
import "sdmprotos/annotations.proto";

option go_package = "example.com/app/reminder";

message Reminder {
  option (sdm.local) = true;

  string reminder_id = 1 [(sdm.primary_key) = true];
  string invoice_id  = 2 [(sdm.references) = "Invoice.invoice_id", (sdm.query_index) = true];
  string body        = 3;
  optional int32 priority = 4;
  google.protobuf.Timestamp due_at = 5 [(sdm.query_index) = true];
  optional string payload = 6 [(sdm.json) = true];
}
`

// typedSources returns the typed fixture set keyed by import path.
func typedSources() map[string]string {
	return map[string]string{
		"org/org.proto":           typedOrgProto,
		"billing/billing.proto":   typedInvoiceProto,
		"reminder/reminder.proto": typedReminderProto,
	}
}

// typedOrder is the order the fixtures are generated in: the referenced entity
// first, so the foreign keys have something to point at.
func typedOrder() []string {
	return []string{"org/org.proto", "billing/billing.proto", "reminder/reminder.proto"}
}

// typedOptions are the generator options the typed fixtures are built with.
func typedOptions() Options {
	return Options{
		Engine:     EngineSqlc,
		Storage:    StorageTypedVersioned,
		SqlcImport: "example.com/app/sdmdb",
	}
}
