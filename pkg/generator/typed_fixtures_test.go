package generator

// The proto set the typed-versioned tests generate from. Between them the
// three files cover every shape the layout treats differently: an entity with
// both tiers, one with shared fields only, a local one, the annotations that
// are new in this mode, and a foreign key from one file into another.

// typedOrgProto is the referenced entity: shared fields only, so no private
// tier, plus a type override and a CHECK.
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
