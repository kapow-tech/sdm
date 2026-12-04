package generator

import "testing"

// TestCastExprThroughUTC covers the one pair of types whose cast is not
// col::type. A date and a timestamptz differ by a time zone, so casting
// between them reads the session's TimeZone — and a migration whose meaning
// depends on the setting of whoever runs it is a migration two deployments can
// apply and end up disagreeing, which is the opposite of what a bitemporal
// period is for.
func TestCastExprThroughUTC(t *testing.T) {
	for _, tc := range []struct{ from, to, want string }{
		{"DATE", "TIMESTAMPTZ", "effective_from::timestamp AT TIME ZONE 'UTC'"},
		{"date", "timestamptz", "effective_from::timestamp AT TIME ZONE 'UTC'"},
		{"DATE", "TIMESTAMP WITH TIME ZONE", "effective_from::timestamp AT TIME ZONE 'UTC'"},
		{"TIMESTAMPTZ", "DATE", "(effective_from AT TIME ZONE 'UTC')::date"},
		// Everything else keeps the plain cast, including a pair where one
		// side is a time type and the other is not.
		{"TEXT", "BIGINT", "effective_from::BIGINT"},
		{"TIMESTAMPTZ", "TEXT", "effective_from::TEXT"},
		{"SERIAL", "BIGINT", "effective_from::BIGINT"},
	} {
		if got := castExpr(tc.from, tc.to, "effective_from"); got != tc.want {
			t.Errorf("castExpr(%q, %q) = %q, want %q", tc.from, tc.to, got, tc.want)
		}
	}
}

// TestAlterColumnUsesTheUTCCast is the same thing where it matters: the
// statement the differ actually emits for the history table's period columns.
func TestAlterColumnUsesTheUTCCast(t *testing.T) {
	stmts, ok := alterColumn("invoices_history",
		ColumnDef{"effective_from", "DATE"}, ColumnDef{"effective_from", "TIMESTAMPTZ"})
	if !ok || len(stmts) != 1 {
		t.Fatalf("alterColumn = %v, %v", stmts, ok)
	}
	want := "ALTER TABLE invoices_history ALTER COLUMN effective_from TYPE TIMESTAMPTZ " +
		"USING effective_from::timestamp AT TIME ZONE 'UTC';"
	if stmts[0] != want {
		t.Errorf("got  %s\nwant %s", stmts[0], want)
	}
}
