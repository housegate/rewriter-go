package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// normalizeSQL parses and regenerates sql through the engine, yielding the
// engine's canonical rendering. Two SQL strings are semantically equal iff their
// normalized forms match.
func normalizeSQL(t *testing.T, e Engine, sql string) string {
	t.Helper()
	ast, err := e.ParseOne(sql)
	if err != nil {
		t.Fatalf("parse %q: %v", sql, err)
	}
	out, err := e.Generate(ast)
	if err != nil {
		t.Fatalf("gen %q: %v", sql, err)
	}
	return out
}

// sqlEq reports whether a and b are semantically equal after normalization.
func sqlEq(t *testing.T, e Engine, a, b string) bool {
	t.Helper()
	na := normalizeSQL(t, e, a)
	nb := normalizeSQL(t, e, b)
	return na == nb
}

// inspectSQL parses sql and runs InspectWrite, failing the test (not panicking)
// on either error — the standard pattern for the engine-integration tests here.
func inspectSQL(t *testing.T, e Engine, sql string) WriteInfo {
	t.Helper()
	ast, err := e.ParseOne(sql)
	if err != nil {
		t.Fatalf("parse %q: %v", sql, err)
	}
	info, err := InspectWrite(ast)
	if err != nil {
		t.Fatalf("InspectWrite %q: %v", sql, err)
	}
	return info
}

func TestExistenceClause(t *testing.T) {
	e := newTestEngine(t)
	cases := []struct {
		sql          string
		wantIfNot    bool
		wantIfExists bool
	}{
		{"CREATE TABLE IF NOT EXISTS db.t (x Int32) ENGINE = Memory", true, false},
		{"CREATE TABLE db.t (x Int32) ENGINE = Memory", false, false},
		{"CREATE DATABASE IF NOT EXISTS db", true, false},
		{"CREATE VIEW IF NOT EXISTS db.v AS SELECT 1", true, false},
		{"DROP TABLE IF EXISTS db.t", false, true},
		{"DROP TABLE db.t", false, false},
		{"DROP VIEW IF EXISTS db.v", false, true},
		{"DROP DATABASE IF EXISTS db", false, true},
		{"TRUNCATE TABLE IF EXISTS db.t", false, true},
		// Raw/command nodes polyglot doesn't structure — recovered from raw text.
		{"CREATE LIVE VIEW IF NOT EXISTS db.lv AS SELECT 1", true, false},
		{"DROP DICTIONARY IF EXISTS db.d", false, true},
		{"DETACH TABLE IF EXISTS db.t", false, true},
		{"SELECT 1", false, false}, // non-DDL → neither
	}
	for _, c := range cases {
		t.Run(c.sql, func(t *testing.T) {
			ast, err := e.ParseOne(c.sql)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			inx, ix, err := ExistenceClause(ast)
			if err != nil {
				t.Fatalf("ExistenceClause: %v", err)
			}
			if inx != c.wantIfNot || ix != c.wantIfExists {
				t.Errorf("ExistenceClause = (ifNotExists=%v, ifExists=%v), want (%v, %v)", inx, ix, c.wantIfNot, c.wantIfExists)
			}
		})
	}
}

func TestInspectWrite_simpleTargets(t *testing.T) {
	e := newTestEngine(t)
	cases := []struct {
		name     string
		sql      string
		kind     string
		role     WriteRole
		db       string
		table    string
		ifExists bool
	}{
		{"drop_table", "DROP TABLE db.t", NodeDropTable, RoleDrop, "db", "t", false},
		{"drop_table_ife", "DROP TABLE IF EXISTS db.t", NodeDropTable, RoleDrop, "db", "t", true},
		{"drop_view", "DROP VIEW db.v", NodeDropView, RoleDrop, "db", "v", false},
		{"truncate", "TRUNCATE TABLE db.t", NodeTruncate, RoleTruncate, "db", "t", false},
		{"update", "UPDATE db.t SET x=1 WHERE y=2", NodeUpdate, RoleUpdate, "db", "t", false},
		{"delete", "DELETE FROM db.t WHERE x=1", NodeDelete, RoleDelete, "db", "t", false},
		{"drop_table_unqualified", "DROP TABLE t", NodeDropTable, RoleDrop, "", "t", false},
		{"drop_table_ife_unqualified", "DROP TABLE IF EXISTS t", NodeDropTable, RoleDrop, "", "t", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ast, err := e.ParseOne(tc.sql)
			if err != nil {
				t.Fatalf("parse %q: %v", tc.sql, err)
			}
			info, err := InspectWrite(ast)
			if err != nil {
				t.Fatalf("InspectWrite: %v", err)
			}
			if info.Kind != tc.kind {
				t.Errorf("Kind = %q, want %q", info.Kind, tc.kind)
			}
			if len(info.Slots) != 1 {
				t.Fatalf("len(Slots) = %d, want 1: %+v", len(info.Slots), info.Slots)
			}
			s := info.Slots[0]
			if s.Role != tc.role {
				t.Errorf("Slot.Role = %q, want %q", s.Role, tc.role)
			}
			if s.Target.DB != tc.db {
				t.Errorf("Slot.Target.DB = %q, want %q", s.Target.DB, tc.db)
			}
			if s.Target.Table != tc.table {
				t.Errorf("Slot.Target.Table = %q, want %q", s.Target.Table, tc.table)
			}
			if info.IfExists != tc.ifExists {
				t.Errorf("IfExists = %v, want %v", info.IfExists, tc.ifExists)
			}
		})
	}
}

func TestInspectWrite_dropMultiTable(t *testing.T) {
	e := newTestEngine(t)
	ast, err := e.ParseOne("DROP TABLE db.a, db.b")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	info, err := InspectWrite(ast)
	if err != nil {
		t.Fatalf("InspectWrite: %v", err)
	}
	if !info.Multi {
		t.Errorf("Multi = false, want true for multi-table DROP")
	}
	// writeSlots visits every name, one role per position. Only the V2
	// storage-integrity DROP path rewrites a multi-table DROP; every other
	// path still rejects it before rewriting.
	if len(info.Slots) != 2 || info.Slots[0].Role != RoleDrop || info.Slots[1].Role != "drop#1" {
		t.Errorf("Slots = %+v, want roles drop, drop#1", info.Slots)
	}
}

func TestRewriteWriteTargets_rename(t *testing.T) {
	e := newTestEngine(t)
	ast, err := e.ParseOne("DROP TABLE db.t")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	out, err := RewriteWriteTargets(ast, func(WriteSlot) TableDecision {
		return TableDecision{Action: ActionRename, NewDB: "phys", NewTable: "t_renamed"}
	})
	if err != nil {
		t.Fatalf("RewriteWriteTargets: %v", err)
	}
	got, err := e.Generate(out)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if !sqlEq(t, e, got, "DROP TABLE phys.t_renamed") {
		t.Errorf("got %q, want semantically DROP TABLE phys.t_renamed", got)
	}
}

func TestRewriteWriteTargets_renameKeepsDBWhenNewDBEmpty(t *testing.T) {
	e := newTestEngine(t)
	ast, err := e.ParseOne("DROP TABLE db.t")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	out, err := RewriteWriteTargets(ast, func(WriteSlot) TableDecision {
		return TableDecision{Action: ActionRename, NewTable: "t2"}
	})
	if err != nil {
		t.Fatalf("RewriteWriteTargets: %v", err)
	}
	got, err := e.Generate(out)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if !sqlEq(t, e, got, "DROP TABLE db.t2") {
		t.Errorf("got %q, want semantically DROP TABLE db.t2 (schema preserved)", got)
	}
}

// --- Task 3: create_table ---

func TestInspectWrite_createTable(t *testing.T) {
	e := newTestEngine(t)
	info := inspectSQL(t, e, "CREATE TABLE db.t (x Int32) ENGINE=Memory")
	if info.Kind != NodeCreateTable || len(info.Slots) != 1 || info.Slots[0].Role != RoleCreate {
		t.Fatalf("got %+v", info)
	}
	if info.Slots[0].Target.DB != "db" || info.Slots[0].Target.Table != "t" {
		t.Errorf("target=%+v", info.Slots[0].Target)
	}
}

func TestInspectWrite_createTableAs(t *testing.T) {
	e := newTestEngine(t)
	info := inspectSQL(t, e, "CREATE TABLE db.t AS db2.src")
	if len(info.Slots) != 2 {
		t.Fatalf("slots=%d want 2 (%+v)", len(info.Slots), info.Slots)
	}
	if info.Slots[0].Role != RoleCreate || info.Slots[1].Role != RoleCloneSource {
		t.Errorf("roles=%s,%s", info.Slots[0].Role, info.Slots[1].Role)
	}
	if info.Slots[1].Target.DB != "db2" || info.Slots[1].Target.Table != "src" {
		t.Errorf("clone=%+v", info.Slots[1].Target)
	}
}

func TestInspectWrite_createTableIfNotExists(t *testing.T) {
	e := newTestEngine(t)
	info := inspectSQL(t, e, "CREATE TABLE IF NOT EXISTS db.t (x Int32) ENGINE=Memory")
	if !info.IfNotExists {
		t.Errorf("IfNotExists=false want true")
	}
}

// TestInspectWrite_createTableAsFunction pins the EMPIRICAL shape of
// `CREATE TABLE x AS table_function(...)`. The Phase-2 plan ASSUMED a
// top-level `create_table.as_table_function` key (mirroring the C++ DB AST
// field `ASTCreateQuery::as_table_function`, writes.cc:346). Polyglot does NOT
// expose that: it reuses the `clone_source` slot but with an EMPTY name and a
// nested `identifier_func.function`. So AsTableFunction is detected by the
// presence of `clone_source.identifier_func`, not a dedicated key.
func TestInspectWrite_createTableAsFunction(t *testing.T) {
	e := newTestEngine(t)
	for _, sql := range []string{
		"CREATE TABLE db.t AS remote('h', d, tbl)",
		"CREATE TABLE db.t AS numbers(10)",
	} {
		ast, err := e.ParseOne(sql)
		if err != nil {
			t.Fatalf("parse %q: %v", sql, err)
		}
		info, err := InspectWrite(ast)
		if err != nil {
			t.Fatalf("InspectWrite %q: %v", sql, err)
		}
		if !info.AsTableFunction {
			t.Errorf("%q: AsTableFunction=false want true", sql)
		}
		// The clone_source slot (the function node, empty name) must be dropped:
		// only the real RoleCreate target remains.
		if len(info.Slots) != 1 || info.Slots[0].Role != RoleCreate {
			t.Errorf("%q: slots=%+v want exactly 1 RoleCreate", sql, info.Slots)
		}
	}
}

// TestInspectWrite_createTableAsPlainTableNotFunction guards the boundary: a
// plain `AS db2.src` clone source must NOT be flagged AsTableFunction (only the
// identifier_func form is a table function).
func TestInspectWrite_createTableAsPlainTableNotFunction(t *testing.T) {
	e := newTestEngine(t)
	info := inspectSQL(t, e, "CREATE TABLE db.t AS db2.src")
	if info.AsTableFunction {
		t.Errorf("plain AS db2.src flagged AsTableFunction")
	}
}

func TestRewriteWriteTargets_createTableAs(t *testing.T) {
	e := newTestEngine(t)
	ast, _ := e.ParseOne("CREATE TABLE db.t AS db2.src")
	out, _ := RewriteWriteTargets(ast, func(s WriteSlot) TableDecision {
		switch s.Role {
		case RoleCreate:
			return TableDecision{Action: ActionRename, NewDB: "p1", NewTable: "t2"}
		case RoleCloneSource:
			return TableDecision{Action: ActionRename, NewDB: "p2", NewTable: "src2"}
		}
		return TableDecision{Action: ActionSkip}
	})
	got, _ := e.Generate(out)
	if !sqlEq(t, e, got, "CREATE TABLE p1.t2 AS p2.src2") {
		t.Errorf("got %q", got)
	}
}

// --- Task 3: alter_table ---

func TestInspectWrite_alterTable(t *testing.T) {
	e := newTestEngine(t)
	info := inspectSQL(t, e, "ALTER TABLE db.t ADD COLUMN y Int32")
	if info.Kind != NodeAlterTable || len(info.Slots) != 1 || info.Slots[0].Role != RoleAlter {
		t.Fatalf("got %+v", info)
	}
	if info.CrossTable {
		t.Errorf("plain ALTER ADD flagged CrossTable")
	}
}

func TestInspectWrite_alterTableIfExists(t *testing.T) {
	e := newTestEngine(t)
	info := inspectSQL(t, e, "ALTER TABLE IF EXISTS db.t ADD COLUMN y Int32")
	if !info.IfExists {
		t.Errorf("IfExists=false want true")
	}
}

func TestInspectWrite_alterCrossTable(t *testing.T) {
	e := newTestEngine(t)
	info := inspectSQL(t, e, "ALTER TABLE db.t ATTACH PARTITION 1 FROM db.src")
	if !info.CrossTable {
		t.Errorf("ATTACH ... FROM not flagged CrossTable")
	}
}

// TestInspectWrite_alterCrossTableStructured covers REPLACE PARTITION ... FROM,
// which Polyglot models as a STRUCTURED action ({"ReplacePartition":{"source":
// {"table":...}}}) rather than a Raw SQL action. The C++ reference
// (alterHasCrossTableRef, writes.cc:160-168) flags this via the structured
// from_table field and the dedicated test rejects it
// (rewriter_test.cc:2389). Go must catch the structured form too, not just Raw.
func TestInspectWrite_alterCrossTableStructured(t *testing.T) {
	e := newTestEngine(t)
	info := inspectSQL(t, e, "ALTER TABLE db.t REPLACE PARTITION 1 FROM db.src")
	if !info.CrossTable {
		t.Errorf("REPLACE PARTITION ... FROM (structured) not flagged CrossTable")
	}
}

// TestInspectWrite_alterCrossTableMoveToTable covers MOVE PARTITION ... TO TABLE
// (a Raw action carrying " TO TABLE ").
func TestInspectWrite_alterCrossTableMoveToTable(t *testing.T) {
	e := newTestEngine(t)
	info := inspectSQL(t, e, "ALTER TABLE db.t MOVE PARTITION 1 TO TABLE db.dst")
	if !info.CrossTable {
		t.Errorf("MOVE PARTITION ... TO TABLE not flagged CrossTable")
	}
}

// TestInspectWrite_alterCrossTableGranularity guards both directions of the Raw
// keyword scan against the bugs found in review: the singular PART forms
// (ATTACH PART ... FROM, MOVE PART ... TO TABLE) ARE cross-table (C++ sets
// from_table/to_table for PART and PARTITION alike), while FETCH PARTITION ...
// FROM '<zk-path>' and MOVE PARTITION ... TO DISK/VOLUME are NOT (FETCH's FROM is
// a ZooKeeper path C++ accepts; TO DISK/VOLUME is single-table).
func TestInspectWrite_alterCrossTableGranularity(t *testing.T) {
	e := newTestEngine(t)
	cases := []struct {
		sql  string
		want bool
	}{
		{"ALTER TABLE db.t ATTACH PART '1' FROM db.src", true},        // singular PART, was false-negative
		{"ALTER TABLE db.t MOVE PART '1' TO TABLE db.dst", true},      // singular PART, was false-negative
		{"ALTER TABLE db.t FETCH PARTITION 1 FROM '/zk/path'", false}, // ZK path FROM, was false-positive
		{"ALTER TABLE db.t MOVE PARTITION 1 TO VOLUME 'v'", false},    // single-table
		{"ALTER TABLE db.t MOVE PARTITION 1 TO DISK 'd'", false},      // single-table
		{"ALTER TABLE db.t ADD COLUMN y Int32", false},                // plain
	}
	for _, c := range cases {
		ast, err := e.ParseOne(c.sql)
		if err != nil {
			t.Fatalf("parse %q: %v", c.sql, err)
		}
		info, err := InspectWrite(ast)
		if err != nil {
			t.Fatalf("InspectWrite %q: %v", c.sql, err)
		}
		if info.CrossTable != c.want {
			t.Errorf("%q: CrossTable=%v want %v", c.sql, info.CrossTable, c.want)
		}
	}
}

// --- Task 4: create_view (name + MV TO target + body extract/set) ---

func TestInspectWrite_createView(t *testing.T) {
	e := newTestEngine(t)
	info := inspectSQL(t, e, "CREATE VIEW db.v AS SELECT * FROM db.s")
	if info.Kind != NodeCreateView || !info.IsView || info.Materialized {
		t.Fatalf("got %+v", info)
	}
	if len(info.Slots) != 1 || info.Slots[0].Role != RoleCreate {
		t.Fatalf("slots=%+v", info.Slots)
	}
	if info.Slots[0].Target.DB != "db" || info.Slots[0].Target.Table != "v" {
		t.Errorf("create target=%+v", info.Slots[0].Target)
	}
	if !info.HasViewBody {
		t.Errorf("HasViewBody=false want true")
	}
}

func TestInspectWrite_createMVTo(t *testing.T) {
	e := newTestEngine(t)
	info := inspectSQL(t, e, "CREATE MATERIALIZED VIEW db.mv TO db.dst AS SELECT * FROM db.s")
	if !info.Materialized {
		t.Fatalf("Materialized=false")
	}
	if !info.IsView {
		t.Errorf("IsView=false want true")
	}
	if len(info.Slots) != 2 || info.Slots[1].Role != RoleViewTo ||
		info.Slots[1].Target.DB != "db" || info.Slots[1].Target.Table != "dst" {
		t.Fatalf("slots=%+v", info.Slots)
	}
}

func TestInspectWrite_createViewIfNotExists(t *testing.T) {
	e := newTestEngine(t)
	info := inspectSQL(t, e, "CREATE VIEW IF NOT EXISTS db.v AS SELECT * FROM db.s")
	if !info.IfNotExists {
		t.Errorf("IfNotExists=false want true")
	}
}

func TestViewBody_extractRewriteSet(t *testing.T) {
	e := newTestEngine(t)
	ast, err := e.ParseOne("CREATE VIEW db.v AS SELECT * FROM db.s")
	if err != nil {
		t.Fatal(err)
	}
	body, ok, err := ExtractViewBody(ast)
	if err != nil || !ok {
		t.Fatalf("extract: ok=%v err=%v", ok, err)
	}
	// body is a {"select":...} AST: CollectSelectTables sees db.s.
	tts, err := CollectSelectTables(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(tts) != 1 || tts[0].Table != "s" {
		t.Fatalf("body tables=%+v", tts)
	}
	body2, err := RewriteSelectTables(body, func(tt TableTarget) TableDecision {
		return TableDecision{Action: ActionRename, NewDB: "phys", NewTable: "s2"}
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := SetViewBody(ast, body2)
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.Generate(out)
	if err != nil {
		t.Fatal(err)
	}
	// DEVIATION FROM PLAN STRING: the plan asserted
	//   "CREATE VIEW db.v AS SELECT * FROM phys.s2"
	// but RewriteSelectTables (the Phase-1 SELECT layer) intentionally adds a
	// back-alias of the ORIGINAL qualified name on every rename, so unqualified
	// column refs in the body still resolve to the renamed table. See
	// TestRewriteSelectTables_renameAndSetDB (nodes_test.go), which pins
	//   SELECT a FROM phys.t_x "db.t" ...
	// That alias is semantically load-bearing (sqlEq treats it as distinct from the
	// alias-free form), so the faithful expectation is the back-aliased SQL below.
	// This is NOT introduced by ExtractViewBody/SetViewBody — the body splice is
	// lossless (see TestViewBody_roundTripNoChange); the alias comes from the
	// SELECT rewrite the body went through.
	if !sqlEq(t, e, got, `CREATE VIEW db.v AS SELECT * FROM phys.s2 "db.s"`) {
		t.Errorf("got %q", got)
	}
}

// TestViewBody_roundTripNoChange confirms extract -> (no change) -> SetViewBody ->
// Generate is semantically identical to the original: the {"select":...} body
// splices back without loss.
func TestViewBody_roundTripNoChange(t *testing.T) {
	e := newTestEngine(t)
	const src = "CREATE VIEW db.v AS SELECT * FROM db.s"
	ast, err := e.ParseOne(src)
	if err != nil {
		t.Fatal(err)
	}
	body, ok, err := ExtractViewBody(ast)
	if err != nil || !ok {
		t.Fatalf("extract: ok=%v err=%v", ok, err)
	}
	out, err := SetViewBody(ast, body)
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.Generate(out)
	if err != nil {
		t.Fatal(err)
	}
	if !sqlEq(t, e, got, src) {
		t.Errorf("round-trip got %q want semantically %q", got, src)
	}
}

// TestViewBody_materializedRewrite confirms SetViewBody reattaches correctly for a
// MATERIALIZED VIEW with a TO target: the body SELECT is rewritten while the
// create name and TO target are untouched by the body splice.
func TestViewBody_materializedRewrite(t *testing.T) {
	e := newTestEngine(t)
	ast, err := e.ParseOne("CREATE MATERIALIZED VIEW db.mv TO db.dst AS SELECT * FROM db.s")
	if err != nil {
		t.Fatal(err)
	}
	body, ok, err := ExtractViewBody(ast)
	if err != nil || !ok {
		t.Fatalf("extract: ok=%v err=%v", ok, err)
	}
	body2, err := RewriteSelectTables(body, func(tt TableTarget) TableDecision {
		return TableDecision{Action: ActionRename, NewDB: "phys", NewTable: "s2"}
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := SetViewBody(ast, body2)
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.Generate(out)
	if err != nil {
		t.Fatal(err)
	}
	// Back-alias on the body's renamed table, as in TestViewBody_extractRewriteSet
	// (the Phase-1 SELECT rewrite contract). The create name (db.mv) and TO target
	// (db.dst) are untouched by the body splice — confirming SetViewBody reattaches
	// the rewritten body to a MATERIALIZED VIEW without disturbing its other slots.
	if !sqlEq(t, e, got, `CREATE MATERIALIZED VIEW db.mv TO db.dst AS SELECT * FROM phys.s2 "db.s"`) {
		t.Errorf("got %q", got)
	}
}

// TestSetViewBody_nonViewRejected confirms SetViewBody guards its kind: calling it
// on a non-create_view AST is an error, not a silent splice.
func TestSetViewBody_nonViewRejected(t *testing.T) {
	e := newTestEngine(t)
	ast, err := e.ParseOne("DROP TABLE db.t")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SetViewBody(ast, AST(`{"select":{}}`)); err == nil {
		t.Errorf("SetViewBody on non-view kind: err=nil want error")
	}
}

// --- Task 6: INSERT … SELECT / CTAS embedded body extraction (spec T4, second half) ---
//
// ExtractInsertBody/SetInsertBody and ExtractCreateSelectBody/SetCreateSelectBody
// are the same contract as ExtractViewBody/SetViewBody, keyed on insert.query and
// create_table.as_select respectively (measured shapes, Step 1).

func TestInsertBody_extractRewriteSet(t *testing.T) {
	e := newTestEngine(t)
	ast, err := e.ParseOne("INSERT INTO db.t SELECT * FROM db.s")
	if err != nil {
		t.Fatal(err)
	}
	body, ok, err := ExtractInsertBody(ast)
	if err != nil || !ok {
		t.Fatalf("extract: ok=%v err=%v", ok, err)
	}
	tts, err := CollectSelectTables(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(tts) != 1 || tts[0].Table != "s" {
		t.Fatalf("body tables=%+v", tts)
	}
	body2, err := RewriteSelectTables(body, func(tt TableTarget) TableDecision {
		return TableDecision{Action: ActionRename, NewDB: "phys", NewTable: "s2"}
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := SetInsertBody(ast, body2)
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.Generate(out)
	if err != nil {
		t.Fatal(err)
	}
	// Back-alias on the renamed source, same Phase-1 SELECT-rewrite contract as
	// TestViewBody_extractRewriteSet.
	if !sqlEq(t, e, got, `INSERT INTO db.t SELECT * FROM phys.s2 "db.s"`) {
		t.Errorf("got %q", got)
	}
}

// TestInsertBody_roundTripNoChange confirms extract -> (no change) -> SetInsertBody
// -> Generate is semantically identical to the original: the {"select":...} body
// splices back without loss.
func TestInsertBody_roundTripNoChange(t *testing.T) {
	e := newTestEngine(t)
	const src = "INSERT INTO db.t SELECT * FROM db.s"
	ast, err := e.ParseOne(src)
	if err != nil {
		t.Fatal(err)
	}
	body, ok, err := ExtractInsertBody(ast)
	if err != nil || !ok {
		t.Fatalf("extract: ok=%v err=%v", ok, err)
	}
	out, err := SetInsertBody(ast, body)
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.Generate(out)
	if err != nil {
		t.Fatal(err)
	}
	if !sqlEq(t, e, got, src) {
		t.Errorf("round-trip got %q want semantically %q", got, src)
	}
}

// TestInsertBody_extractRewriteSet_paren pins the fix-round-1 finding: a
// PARENTHESIZED INSERT ... SELECT body (`INSERT INTO t (SELECT ...)`) is
// polyglot's {"subquery":{"this":{"select":...}, ...}} wrapper around the
// same read body (verified via probe), not a bare {"select":...} — so
// isReadBody would see only "subquery" and reject it as not-a-read-body
// without subqueryShells peeling it first. Confirms the body is still
// extracted, rewritten and reported, and the parenthesization survives
// Set/Generate.
func TestInsertBody_extractRewriteSet_paren(t *testing.T) {
	e := newTestEngine(t)
	ast, err := e.ParseOne("INSERT INTO db.t (SELECT * FROM db.s)")
	if err != nil {
		t.Fatal(err)
	}
	body, ok, err := ExtractInsertBody(ast)
	if err != nil || !ok {
		t.Fatalf("extract: ok=%v err=%v", ok, err)
	}
	tts, err := CollectSelectTables(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(tts) != 1 || tts[0].Table != "s" {
		t.Fatalf("body tables=%+v (paren wrapper not peeled)", tts)
	}
	body2, err := RewriteSelectTables(body, func(tt TableTarget) TableDecision {
		return TableDecision{Action: ActionRename, NewDB: "phys", NewTable: "s2"}
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := SetInsertBody(ast, body2)
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.Generate(out)
	if err != nil {
		t.Fatal(err)
	}
	// INSERT's paren wrapper round-trips stably (unlike CTAS's, see
	// TestCreateSelectBody_extractRewriteSet's note) — sqlEq is safe here.
	if !sqlEq(t, e, got, `INSERT INTO db.t (SELECT * FROM phys.s2 "db.s")`) {
		t.Errorf("got %q", got)
	}
}

// TestInsertBody_roundTripNoChange_paren confirms extract -> (no change) ->
// SetInsertBody -> Generate keeps the parenthesization exactly, for a
// parenthesized INSERT ... SELECT body.
func TestInsertBody_roundTripNoChange_paren(t *testing.T) {
	e := newTestEngine(t)
	const src = "INSERT INTO db.t (SELECT * FROM db.s)"
	ast, err := e.ParseOne(src)
	if err != nil {
		t.Fatal(err)
	}
	body, ok, err := ExtractInsertBody(ast)
	if err != nil || !ok {
		t.Fatalf("extract: ok=%v err=%v", ok, err)
	}
	out, err := SetInsertBody(ast, body)
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.Generate(out)
	if err != nil {
		t.Fatal(err)
	}
	if !sqlEq(t, e, got, src) {
		t.Errorf("round-trip got %q want semantically %q", got, src)
	}
}

// TestExtractInsertBody_valuesAndFormatNotOk pins the Step-1 measured shapes
// that are NOT a read body: a VALUES insert (insert.query is absent/nil) and a
// FORMAT data clause (insert.query is a {"command":{"this":"FORMAT ..."}} node,
// not a SELECT) both return ok=false — there is no embedded source to rewrite.
func TestExtractInsertBody_valuesAndFormatNotOk(t *testing.T) {
	e := newTestEngine(t)
	for _, sql := range []string{
		"INSERT INTO db.t (x) VALUES (1)",
		"INSERT INTO db.t FORMAT CSV\n1,2",
	} {
		ast, err := e.ParseOne(sql)
		if err != nil {
			t.Fatalf("%s: parse: %v", sql, err)
		}
		if _, ok, err := ExtractInsertBody(ast); err != nil || ok {
			t.Errorf("%s: ExtractInsertBody ok=%v err=%v, want ok=false err=nil", sql, ok, err)
		}
	}
}

// TestSetInsertBody_nonInsertRejected confirms SetInsertBody guards its kind:
// calling it on a non-insert AST is an error, not a silent splice.
func TestSetInsertBody_nonInsertRejected(t *testing.T) {
	e := newTestEngine(t)
	ast, err := e.ParseOne("DROP TABLE db.t")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SetInsertBody(ast, AST(`{"select":{}}`)); err == nil {
		t.Errorf("SetInsertBody on non-insert kind: err=nil want error")
	}
}

func TestCreateSelectBody_extractRewriteSet(t *testing.T) {
	e := newTestEngine(t)
	ast, err := e.ParseOne("CREATE TABLE db.n ENGINE = Memory AS SELECT * FROM db.s")
	if err != nil {
		t.Fatal(err)
	}
	body, ok, err := ExtractCreateSelectBody(ast)
	if err != nil || !ok {
		t.Fatalf("extract: ok=%v err=%v", ok, err)
	}
	tts, err := CollectSelectTables(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(tts) != 1 || tts[0].Table != "s" {
		t.Fatalf("body tables=%+v", tts)
	}
	body2, err := RewriteSelectTables(body, func(tt TableTarget) TableDecision {
		return TableDecision{Action: ActionRename, NewDB: "phys", NewTable: "s2"}
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := SetCreateSelectBody(ast, body2)
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.Generate(out)
	if err != nil {
		t.Fatal(err)
	}
	// Exact match, not sqlEq: the generator wraps a CTAS body in parens on every
	// Generate call (AS (SELECT ...)), which is NOT idempotent under a second
	// parse+generate round trip (it double-wraps), so sqlEq's two-sided
	// normalization would compare an extra paren layer against none. Comparing
	// this single Generate() call's exact output sidesteps that and matches how
	// native_tableref_test.go pins CTAS wantSQL (exact, not sqlEq).
	if want := `CREATE TABLE db.n ENGINE=Memory AS (SELECT * FROM phys.s2 "db.s")`; got != want {
		t.Errorf("got %q want %q", got, want)
	}
}

// TestCreateSelectBody_roundTripNoChange confirms extract -> (no change) ->
// SetCreateSelectBody -> Generate is semantically identical to the original
// (modulo the generator's unconditional AS (...) wrapping around a CTAS body —
// see the exact-match note in TestCreateSelectBody_extractRewriteSet).
func TestCreateSelectBody_roundTripNoChange(t *testing.T) {
	e := newTestEngine(t)
	const src = "CREATE TABLE db.n ENGINE = Memory AS SELECT * FROM db.s"
	ast, err := e.ParseOne(src)
	if err != nil {
		t.Fatal(err)
	}
	body, ok, err := ExtractCreateSelectBody(ast)
	if err != nil || !ok {
		t.Fatalf("extract: ok=%v err=%v", ok, err)
	}
	out, err := SetCreateSelectBody(ast, body)
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.Generate(out)
	if err != nil {
		t.Fatal(err)
	}
	if want := `CREATE TABLE db.n ENGINE=Memory AS (SELECT * FROM db.s)`; got != want {
		t.Errorf("round-trip got %q want %q", got, want)
	}
}

// TestCreateSelectBody_extractRewriteSet_paren pins the fix-round-1 finding: a
// PARENTHESIZED CTAS body (`AS (SELECT ...)`) is polyglot's
// {"subquery":{"this":{"select":...}, ...}} wrapper around the same read body
// (verified via probe), not a bare {"select":...}. Confirms the body is still
// extracted, rewritten and reported, and the parenthesization survives
// Set/Generate — with the generator's own unconditional extra paren layer on
// top (see the exact-match note above): a singly-parenthesized original
// therefore renders with TWO paren layers, matching a plain parse+Generate
// round trip of the same original SQL with no rewriting at all (verified via
// probe: `AS (SELECT ...)` alone round-trips to `AS ((SELECT ...))`).
func TestCreateSelectBody_extractRewriteSet_paren(t *testing.T) {
	e := newTestEngine(t)
	ast, err := e.ParseOne("CREATE TABLE db.n ENGINE = Memory AS (SELECT * FROM db.s)")
	if err != nil {
		t.Fatal(err)
	}
	body, ok, err := ExtractCreateSelectBody(ast)
	if err != nil || !ok {
		t.Fatalf("extract: ok=%v err=%v", ok, err)
	}
	tts, err := CollectSelectTables(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(tts) != 1 || tts[0].Table != "s" {
		t.Fatalf("body tables=%+v (paren wrapper not peeled)", tts)
	}
	body2, err := RewriteSelectTables(body, func(tt TableTarget) TableDecision {
		return TableDecision{Action: ActionRename, NewDB: "phys", NewTable: "s2"}
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := SetCreateSelectBody(ast, body2)
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.Generate(out)
	if err != nil {
		t.Fatal(err)
	}
	if want := `CREATE TABLE db.n ENGINE=Memory AS ((SELECT * FROM phys.s2 "db.s"))`; got != want {
		t.Errorf("got %q want %q", got, want)
	}
}

// TestCreateSelectBody_roundTripNoChange_paren confirms extract -> (no
// change) -> SetCreateSelectBody -> Generate for a parenthesized CTAS body
// matches a plain parse+Generate round trip with no rewriting (both add the
// generator's unconditional extra paren layer).
func TestCreateSelectBody_roundTripNoChange_paren(t *testing.T) {
	e := newTestEngine(t)
	const src = "CREATE TABLE db.n ENGINE = Memory AS (SELECT * FROM db.s)"
	ast, err := e.ParseOne(src)
	if err != nil {
		t.Fatal(err)
	}
	body, ok, err := ExtractCreateSelectBody(ast)
	if err != nil || !ok {
		t.Fatalf("extract: ok=%v err=%v", ok, err)
	}
	out, err := SetCreateSelectBody(ast, body)
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.Generate(out)
	if err != nil {
		t.Fatal(err)
	}
	if want := `CREATE TABLE db.n ENGINE=Memory AS ((SELECT * FROM db.s))`; got != want {
		t.Errorf("round-trip got %q want %q", got, want)
	}
}

// TestCreateSelectBody_extractRewriteSet_doubleParen pins subqueryShells'
// RECURSIVE peel: `AS ((SELECT ...))` nests polyglot's subquery wrapper
// around itself (verified via probe: {"subquery":{"this":{"subquery":
// {"this":{"select":...}, ...}}, ...}}). A single-level peel would leave the
// inner shell in place and isReadBody would still see "subquery", not
// "select". Confirms two levels of parenthesization survive Set/Generate.
func TestCreateSelectBody_extractRewriteSet_doubleParen(t *testing.T) {
	e := newTestEngine(t)
	ast, err := e.ParseOne("CREATE TABLE db.n ENGINE = Memory AS ((SELECT * FROM db.s))")
	if err != nil {
		t.Fatal(err)
	}
	body, ok, err := ExtractCreateSelectBody(ast)
	if err != nil || !ok {
		t.Fatalf("extract: ok=%v err=%v", ok, err)
	}
	tts, err := CollectSelectTables(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(tts) != 1 || tts[0].Table != "s" {
		t.Fatalf("body tables=%+v (nested paren wrapper not fully peeled)", tts)
	}
	body2, err := RewriteSelectTables(body, func(tt TableTarget) TableDecision {
		return TableDecision{Action: ActionRename, NewDB: "phys", NewTable: "s2"}
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := SetCreateSelectBody(ast, body2)
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.Generate(out)
	if err != nil {
		t.Fatal(err)
	}
	if want := `CREATE TABLE db.n ENGINE=Memory AS (((SELECT * FROM phys.s2 "db.s")))`; got != want {
		t.Errorf("got %q want %q", got, want)
	}
}

// TestExtractCreateSelectBody_emptyDropsBody pins the Step-1 measured shape: a
// plain CREATE TABLE (no AS SELECT at all) and `EMPTY AS SELECT` (polyglot
// drops the body entirely) both leave create_table.as_select absent, so there
// is nothing to rewrite or report.
func TestExtractCreateSelectBody_emptyDropsBody(t *testing.T) {
	e := newTestEngine(t)
	for _, sql := range []string{
		"CREATE TABLE db.n (a UInt64) ENGINE = Memory",
		"CREATE TABLE db.n ENGINE = Memory EMPTY AS SELECT * FROM db.s",
	} {
		ast, err := e.ParseOne(sql)
		if err != nil {
			t.Fatalf("%s: parse: %v", sql, err)
		}
		if _, ok, err := ExtractCreateSelectBody(ast); err != nil || ok {
			t.Errorf("%s: ExtractCreateSelectBody ok=%v err=%v, want ok=false err=nil", sql, ok, err)
		}
	}
}

// TestSetCreateSelectBody_nonCreateTableRejected confirms SetCreateSelectBody
// guards its kind: calling it on a non-create_table AST is an error, not a
// silent splice.
func TestSetCreateSelectBody_nonCreateTableRejected(t *testing.T) {
	e := newTestEngine(t)
	ast, err := e.ParseOne("DROP TABLE db.t")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SetCreateSelectBody(ast, AST(`{"select":{}}`)); err == nil {
		t.Errorf("SetCreateSelectBody on non-create_table kind: err=nil want error")
	}
}

// --- Task 5: insert (target flags + FORMAT-payload-preserving GenerateInsert) ---

func TestInspectWrite_insert(t *testing.T) {
	e := newTestEngine(t)
	info := inspectSQL(t, e, "INSERT INTO db.t (x) VALUES (1)")
	if info.Kind != NodeInsert || len(info.Slots) != 1 || info.Slots[0].Role != RoleInsert {
		t.Fatalf("got %+v", info)
	}
	if info.Slots[0].Target.DB != "db" || info.Slots[0].Target.Table != "t" {
		t.Errorf("target=%+v", info.Slots[0].Target)
	}
	if info.AsTableFunction || info.MissingTable {
		t.Errorf("plain INSERT flagged AsTableFunction=%v MissingTable=%v", info.AsTableFunction, info.MissingTable)
	}
}

// TestInspectWrite_insertFunctionRejectFlags pins the EMPIRICAL shape of
// `INSERT INTO FUNCTION remote(...)`. The Phase-2 plan ASSUMED a top-level
// `insert.table_function` key (mirroring the C++ guard insert_query->table_function,
// writes.cc:504). Polyglot does NOT expose that key. The real shape (verified):
//   - body["function_target"] is populated (a {"function":{…}} object), AND
//   - body["table"] is STILL present but carries an EMPTY name ("name":"").
//
// So AsTableFunction is detected by the presence of `function_target`, and the
// empty-named table means the table-absence MissingTable check does NOT double-fire
// (table IS a map). The handler (Task 6) rejects on AsTableFunction first.
func TestInspectWrite_insertFunctionRejectFlags(t *testing.T) {
	e := newTestEngine(t)
	info := inspectSQL(t, e, "INSERT INTO FUNCTION remote('h', db, t) VALUES (1)")
	if !info.AsTableFunction {
		t.Errorf("INSERT INTO FUNCTION: AsTableFunction=false")
	}
}

func TestGenerateInsert_valuesKept(t *testing.T) {
	e := newTestEngine(t)
	orig := "INSERT INTO db.t (x, y) VALUES (1, 'a'), (2, 'b')"
	ast, err := e.ParseOne(orig)
	if err != nil {
		t.Fatal(err)
	}
	rw, err := RewriteWriteTargets(ast, func(s WriteSlot) TableDecision {
		return TableDecision{Action: ActionRename, NewDB: "phys", NewTable: "t2"}
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := GenerateInsert(e, orig, rw)
	if err != nil {
		t.Fatal(err)
	}
	if !sqlEq(t, e, got, "INSERT INTO phys.t2 (x, y) VALUES (1, 'a'), (2, 'b')") {
		t.Errorf("got %q", got)
	}
}

// TestGenerateInsert_valuesSingleRow is the minimal rename: a single-row VALUES
// insert has no FORMAT token, so GenerateInsert returns Generate()'s output with
// no splice.
func TestGenerateInsert_valuesSingleRow(t *testing.T) {
	e := newTestEngine(t)
	orig := "INSERT INTO db.t (x) VALUES (1)"
	ast, err := e.ParseOne(orig)
	if err != nil {
		t.Fatal(err)
	}
	rw, err := RewriteWriteTargets(ast, func(s WriteSlot) TableDecision {
		return TableDecision{Action: ActionRename, NewTable: "t"} // keep DB
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := GenerateInsert(e, orig, rw)
	if err != nil {
		t.Fatal(err)
	}
	if !sqlEq(t, e, got, "INSERT INTO phys.t (x) VALUES (1)") && !sqlEq(t, e, got, "INSERT INTO db.t (x) VALUES (1)") {
		t.Errorf("got %q", got)
	}
}

func TestGenerateInsert_formatPayloadPreserved(t *testing.T) {
	e := newTestEngine(t)
	orig := "INSERT INTO db.t FORMAT JSONEachRow {\"x\":1}\n{\"x\":2}"
	ast, err := e.ParseOne(orig)
	if err != nil {
		t.Fatal(err)
	}
	rw, err := RewriteWriteTargets(ast, func(s WriteSlot) TableDecision {
		return TableDecision{Action: ActionRename, NewDB: "phys", NewTable: "t2"}
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := GenerateInsert(e, orig, rw)
	if err != nil {
		t.Fatal(err)
	}
	wantPrefix := "INSERT INTO phys.t2 FORMAT JSONEachRow"
	wantTail := "{\"x\":1}\n{\"x\":2}"
	if !strings.HasPrefix(got, wantPrefix) || !strings.Contains(got, wantTail) {
		t.Errorf("got %q\n want prefix %q + tail %q", got, wantPrefix, wantTail)
	}
}

// TestGenerateInsert_formatCSV covers a FORMAT payload whose tail begins with a
// newline (CSV rows). The splice boundary is the format-name token's byte end, so
// the leading "\n" before the first CSV row is preserved.
func TestGenerateInsert_formatCSV(t *testing.T) {
	e := newTestEngine(t)
	orig := "INSERT INTO db.t FORMAT CSV\n1,2\n3,4"
	ast, err := e.ParseOne(orig)
	if err != nil {
		t.Fatal(err)
	}
	rw, err := RewriteWriteTargets(ast, func(s WriteSlot) TableDecision {
		return TableDecision{Action: ActionRename, NewDB: "phys", NewTable: "t2"}
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := GenerateInsert(e, orig, rw)
	if err != nil {
		t.Fatal(err)
	}
	wantPrefix := "INSERT INTO phys.t2 FORMAT CSV"
	wantTail := "\n1,2\n3,4"
	if !strings.HasPrefix(got, wantPrefix) || !strings.Contains(got, wantTail) {
		t.Errorf("got %q\n want prefix %q + tail %q", got, wantPrefix, wantTail)
	}
}

// TestInsertFormatTail_noFormatNoSplice confirms a VALUES insert (no FORMAT token)
// yields ok=false, so GenerateInsert returns the plain Generate() output unspliced.
func TestInsertFormatTail_noFormatNoSplice(t *testing.T) {
	e := newTestEngine(t)
	tail, ok, err := insertFormatTail(e, "INSERT INTO db.t (x) VALUES (1)")
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Errorf("VALUES insert: ok=true tail=%q want ok=false (no FORMAT clause)", tail)
	}
}

func TestTokenStream_ZeroWidthEOFSpan(t *testing.T) {
	stream := newTokenStream("SELECT '中'")
	end := stream.characters()
	startByte, endByte, ok := stream.byteRange(end, end)
	if !ok {
		t.Fatal("zero-width EOF span rejected")
	}
	if startByte != len(stream.sql) || endByte != len(stream.sql) {
		t.Fatalf("EOF byte range = [%d,%d), want [%d,%d)", startByte, endByte, len(stream.sql), len(stream.sql))
	}
}

// TestGenerateInsert_formatAsIdentifierNotSpliced guards the parity bug found in
// review: `FORMAT` used as a column identifier (here a column named FORMAT in the
// embedded SELECT) tokenizes as token_type=="FORMAT", but it is NOT a FORMAT data
// clause. The AST gate (insert.query is a select, not a {"command":"FORMAT …"})
// must suppress the splice so the SQL is not corrupted by a spurious tail.
func TestGenerateInsert_formatAsIdentifierNotSpliced(t *testing.T) {
	e := newTestEngine(t)
	orig := "INSERT INTO db.t (x) SELECT FORMAT FROM db.s"
	ast, err := e.ParseOne(orig)
	if err != nil {
		t.Fatal(err)
	}
	rw, err := RewriteWriteTargets(ast, func(s WriteSlot) TableDecision {
		return TableDecision{Action: ActionRename, NewDB: "phys", NewTable: "t2"}
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := GenerateInsert(e, orig, rw)
	if err != nil {
		t.Fatal(err)
	}
	// Only the INSERT target is rewritten; the embedded SELECT (FORMAT column,
	// db.s source) is untouched and NO payload tail is appended.
	if !sqlEq(t, e, got, "INSERT INTO phys.t2 (x) SELECT FORMAT FROM db.s") {
		t.Errorf("FORMAT-as-identifier corrupted: got %q", got)
	}
}

// TestInsertHasFormatClause_gate directly pins the AST gate across forms.
func TestInsertHasFormatClause_gate(t *testing.T) {
	e := newTestEngine(t)
	cases := []struct {
		sql  string
		want bool
	}{
		{"INSERT INTO db.t FORMAT JSONEachRow {\"x\":1}", true},
		{"INSERT INTO db.t FORMAT CSV\n1,2", true},
		{"INSERT INTO db.t (x) VALUES (1)", false},
		{"INSERT INTO db.t SELECT * FROM db.s", false},
		{"INSERT INTO db.t (x) SELECT FORMAT FROM db.s", false},
	}
	for _, c := range cases {
		ast, err := e.ParseOne(c.sql)
		if err != nil {
			t.Fatalf("parse %q: %v", c.sql, err)
		}
		if got := insertHasFormatClause(ast); got != c.want {
			t.Errorf("%q: insertHasFormatClause=%v want %v", c.sql, got, c.want)
		}
	}
}

// ---- Task 6: tier-C raw-SQL command sub-classification + table-span splice ----

func TestInspectWrite_commandSubKinds(t *testing.T) {
	e := newTestEngine(t)
	cases := []struct {
		sql string
		sub CommandSub
	}{
		{"RENAME TABLE db.a TO db.b", CmdRename},
		{"RENAME TABLE db.a TO db.b, db.c TO db.d", CmdRename},
		{"EXCHANGE TABLES db.a AND db.b", CmdExchange},
		{"ALTER TABLE db.t UPDATE x = 1 WHERE y = 2", CmdAlterUpdate},
		{"OPTIMIZE TABLE db.t", CmdBareReject},
		{"ATTACH TABLE db.t", CmdBareReject},
		{"ATTACH GRANT SELECT ON db.t TO user", CmdNone},
		{"USE db", CmdNone},
		{"EXISTS TABLE db.t", CmdNone},
	}
	for _, c := range cases {
		info := inspectSQL(t, e, c.sql)
		if info.Kind != NodeCommand || info.Sub != c.sub {
			t.Errorf("%q sub=%q want %q (kind=%q)", c.sql, info.Sub, c.sub, info.Kind)
		}
	}
}

func TestClassifyWriteCommand(t *testing.T) {
	cases := []struct {
		sql string
		sub CommandSub
	}{
		{"RENAME TABLE db.a TO db.b", CmdRename},
		{"  rename table db.a to db.b ", CmdRename},
		{"EXCHANGE TABLES db.a AND db.b", CmdExchange},
		{"ALTER TABLE db.t UPDATE x = 1 WHERE y = 2", CmdAlterUpdate},
		// ALTER TABLE ADD/DROP/MODIFY parse to a STRUCTURED alter_table node, never
		// a command, so classifyWriteCommand never actually sees this string in
		// production. With the over-rejection fix the broad "ALTER " reject is gone,
		// so a stray non-UPDATE ALTER TABLE string falls to the CmdNone default
		// (pass-through) rather than CmdBareReject. The real ADD-COLUMN path is
		// covered by the structured alter_table handler + corpus, not here.
		{"ALTER TABLE db.t ADD COLUMN x Int32", CmdNone},
		{"OPTIMIZE TABLE db.t", CmdBareReject},
		{"ATTACH TABLE db.t", CmdBareReject},
		{"UNDROP TABLE db.t", CmdBareReject},
		{"MOVE db.t TO SHARD '...'", CmdBareReject},
		{"BACKUP TABLE db.t TO Disk('d','f')", CmdBareReject},
		{"RESTORE TABLE db.t FROM Disk('d','f')", CmdBareReject},
		{"KILL QUERY WHERE 1", CmdBareReject},
		{"USE db", CmdNone},
		{"SHOW TABLES", CmdNone},
		{"GRANT SELECT ON db.t TO user", CmdNone},
		{"EXISTS TABLE db.t", CmdNone},
		{"SHOW CREATE TABLE db.t", CmdNone},
	}
	for _, c := range cases {
		if got := classifyWriteCommand(c.sql); got != c.sub {
			t.Errorf("classifyWriteCommand(%q)=%q want %q", c.sql, got, c.sub)
		}
	}
}

// TestClassifyWriteCommand_rejectsDDL covers the command-node DDL forms that
// polyglot flattens into {"command":{"this":…}} which C++ writes.cc rejects as
// UnsupportedStatement — but ONLY table/dictionary/database DDL: DETACH
// (table/view), DROP DICTIONARY, RENAME DATABASE/DICTIONARY, EXCHANGE
// DICTIONARIES, OPTIMIZE-family. These must classify as CmdBareReject.
//
// ACCESS-ENTITY DDL (USER/ROLE/QUOTA/ROW POLICY/SETTINGS PROFILE/NAMED
// COLLECTION) is a SEPARATE ClickHouse AST type that writes.cc does NOT match —
// it falls through to the SELECT handler → Success. So command-node access-entity
// forms (ALTER USER, DROP USER/ROLE/QUOTA/NAMED COLLECTION, …) must classify as
// CmdNone (pass-through), NOT a reject. (ALTER ROLE/QUOTA + CREATE ROLE/QUOTA land
// in a `raw` node, not `command`, so they are covered by the handler's
// dispatchRawReject pass-through, not here — verified via probe.)
func TestClassifyWriteCommand_rejectsDDL(t *testing.T) {
	cases := []struct {
		sql string
		sub CommandSub
	}{
		// command-node DDL rejects — table/dictionary/database only (writes.cc):
		{"DETACH TABLE db.t", CmdBareReject},
		{"ATTACH TABLE db.t", CmdBareReject},
		{"DETACH VIEW db.v", CmdBareReject},
		{"DETACH DATABASE db", CmdBareReject},
		{"ATTACH DATABASE db FROM '/var/lib/clickhouse/data/'", CmdBareReject},
		{"ATTACH GRANT SELECT ON db.t TO user", CmdNone},
		{"DROP DICTIONARY db.d", CmdBareReject}, // command-node DROP = DICTIONARY only
		{"RENAME DATABASE db1 TO db2", CmdBareReject},
		{"RENAME DICTIONARY db.d1 TO db.d2", CmdBareReject},
		{"EXCHANGE DICTIONARIES db.d1 AND db.d2", CmdBareReject},
		// access-entity command-node forms must PASS THROUGH (C++ Success), NOT reject:
		{"ALTER USER u IDENTIFIED BY 'p'", CmdNone},
		{"ALTER USER u SETTINGS x = 1", CmdNone},
		{"DROP USER u", CmdNone},
		{"DROP ROLE r", CmdNone},
		{"DROP QUOTA q", CmdNone},
		{"DROP ROW POLICY p ON db.t", CmdNone},
		{"DROP SETTINGS PROFILE sp", CmdNone},
		{"DROP NAMED COLLECTION n", CmdNone},
		// accepted table forms must NOT regress to a reject:
		{"RENAME TABLE db.a TO db.b", CmdRename},
		{"EXCHANGE TABLES db.a AND db.b", CmdExchange},
		{"ALTER TABLE db.t UPDATE x = 1 WHERE y = 2", CmdAlterUpdate},
		// Phase-3/4 pass-throughs must STILL hit CmdNone (no reject prefix):
		{"USE db", CmdNone},
		{"SHOW TABLES", CmdNone},
		{"SHOW CREATE TABLE db.t", CmdNone},
		{"GRANT SELECT ON db.t TO user", CmdNone},
		{"REVOKE SELECT ON db.t FROM user", CmdNone},
		{"EXISTS TABLE db.t", CmdNone},
	}
	for _, c := range cases {
		if got := classifyWriteCommand(c.sql); got != c.sub {
			t.Errorf("classifyWriteCommand(%q)=%q want %q", c.sql, got, c.sub)
		}
	}
}

func TestAllWriteTargets_tableFunctionsAndDatabaseDDL(t *testing.T) {
	e := newTestEngine(t)
	for _, tc := range []struct {
		sql  string
		want []TableTarget
	}{
		{`INSERT INTO FUNCTION remote('h', 'hg_unsafe', 'db1__t') SELECT 1`, []TableTarget{{DB: "hg_unsafe", Table: "db1__t"}}},
		{`INSERT INTO FUNCTION cluster('c', 'hg_safe.db1__t') SELECT 1`, []TableTarget{{DB: "hg_safe", Table: "db1__t"}}},
		{`CREATE TABLE other.x AS merge('hg_safe', 'db1__t')`, []TableTarget{{DB: "other", Table: "x"}, {DB: "hg_safe", Table: "db1__t"}}},
		{`CREATE DATABASE hg_safe`, []TableTarget{{DB: "hg_safe"}}},
		{`DROP DATABASE hg_unsafe`, []TableTarget{{DB: "hg_unsafe"}}},
		{`RENAME DATABASE hg_safe TO other`, []TableTarget{{DB: "hg_safe"}, {DB: "other"}}},
		{`ATTACH DATABASE hg_safe FROM '/var/lib/clickhouse/data/'`, []TableTarget{{DB: "hg_safe"}}},
		{`DETACH DATABASE hg_unsafe`, []TableTarget{{DB: "hg_unsafe"}}},
	} {
		ast, err := e.ParseOne(tc.sql)
		if err != nil {
			t.Fatalf("parse %q: %v", tc.sql, err)
		}
		got, err := AllWriteTargets(e, ast)
		if err != nil {
			t.Fatalf("targets %q: %v", tc.sql, err)
		}
		if len(got) != len(tc.want) {
			t.Fatalf("%q: got %+v want %+v ast=%s", tc.sql, got, tc.want, ast)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("%q target[%d]=%+v want %+v", tc.sql, i, got[i], tc.want[i])
			}
		}
	}
}

func TestAllWriteTargets_crossAlterSkipsDecoyFromTokens(t *testing.T) {
	e := newTestEngine(t)
	for _, sql := range []string{
		`ALTER TABLE other.u ATTACH PARTITION 'FROM' FROM hg_safe.db1__t`,
		`ALTER TABLE other.u ATTACH PARTITION 1 /* FROM decoy */ FROM db1.t`,
	} {
		ast, err := e.ParseOne(sql)
		if err != nil {
			t.Fatalf("parse %q: %v", sql, err)
		}
		got, err := AllWriteTargets(e, ast)
		if err != nil {
			t.Fatalf("targets %q: %v", sql, err)
		}
		last := got[len(got)-1]
		if last.Table != "db1__t" && last.Table != "t" {
			t.Fatalf("%q: got %+v, want real trailing FROM target", sql, got)
		}
	}
}

// TestInspectWrite_truncateTarget pins the truncate `target` discriminator
// (verified via probe): TRUNCATE TABLE → "Table", TRUNCATE DATABASE → "Database".
func TestInspectWrite_truncateTarget(t *testing.T) {
	e := newTestEngine(t)
	cases := []struct {
		sql    string
		target string
	}{
		{"TRUNCATE TABLE db.t", "Table"},
		{"TRUNCATE DATABASE db", "Database"},
	}
	for _, c := range cases {
		info := inspectSQL(t, e, c.sql)
		if info.TruncateTarget != c.target {
			t.Errorf("%q: TruncateTarget=%q want %q", c.sql, info.TruncateTarget, c.target)
		}
	}
}

// TestInspectWrite_createDictionary pins the CREATE DICTIONARY discriminator
// (verified via probe, exact field+value): create_table.table_modifier=="DICTIONARY".
func TestInspectWrite_createDictionary(t *testing.T) {
	e := newTestEngine(t)
	info := inspectSQL(t, e, "CREATE DICTIONARY db.d (id UInt64) PRIMARY KEY id SOURCE(NULL()) LAYOUT(FLAT()) LIFETIME(0)")
	if info.Kind != NodeCreateTable {
		t.Fatalf("kind=%q want create_table", info.Kind)
	}
	if !info.IsDictionary {
		t.Errorf("IsDictionary=false want true")
	}
}

// TestInspectWrite_createTableNotDictionary guards the boundary: a plain
// CREATE TABLE must NOT be flagged IsDictionary.
func TestInspectWrite_createTableNotDictionary(t *testing.T) {
	e := newTestEngine(t)
	info := inspectSQL(t, e, "CREATE TABLE db.t (x Int32) ENGINE = Memory")
	if info.IsDictionary {
		t.Errorf("plain CREATE TABLE flagged IsDictionary")
	}
}

func TestRawTableRefs_rename(t *testing.T) {
	e := newTestEngine(t)
	ast, err := e.ParseOne("RENAME TABLE db.a TO db.b, c TO d")
	if err != nil {
		t.Fatal(err)
	}
	got, sub, err := RawTableRefs(e, ast)
	if err != nil {
		t.Fatal(err)
	}
	if sub != CmdRename {
		t.Errorf("sub=%q", sub)
	}
	want := []TableTarget{{DB: "db", Table: "a"}, {DB: "db", Table: "b"}, {Table: "c"}, {Table: "d"}}
	if len(got) != len(want) {
		t.Fatalf("refs=%+v want %+v", got, want)
	}
	for i := range want {
		if got[i].DB != want[i].DB || got[i].Table != want[i].Table {
			t.Errorf("refs[%d]=%+v want %+v", i, got[i], want[i])
		}
	}
}

func TestRawTableRefs_alterUpdateSingleTarget(t *testing.T) {
	e := newTestEngine(t)
	ast, err := e.ParseOne("ALTER TABLE db.t UPDATE x = 1 WHERE y = 2")
	if err != nil {
		t.Fatal(err)
	}
	got, sub, err := RawTableRefs(e, ast)
	if err != nil {
		t.Fatal(err)
	}
	if sub != CmdAlterUpdate {
		t.Errorf("sub=%q", sub)
	}
	// Only the single name-run after TABLE is a table ref; x/y are columns and
	// must NOT be picked up.
	if len(got) != 1 || got[0].DB != "db" || got[0].Table != "t" {
		t.Errorf("refs=%+v want [{db t}]", got)
	}
}

func TestRawTableRefs_nonWriteCommand(t *testing.T) {
	e := newTestEngine(t)
	ast, err := e.ParseOne("USE db")
	if err != nil {
		t.Fatal(err)
	}
	got, sub, err := RawTableRefs(e, ast)
	if err != nil {
		t.Fatal(err)
	}
	if sub != CmdNone || got != nil {
		t.Errorf("USE db: refs=%+v sub=%q want nil/CmdNone", got, sub)
	}
}

func TestSpliceRawTables_rename(t *testing.T) {
	e := newTestEngine(t)
	orig := "RENAME TABLE db.a TO db.b"
	out, err := SpliceRawTables(e, mustParseOne(t, e, orig), map[TableTarget]string{{DB: "db", Table: "a"}: "phys.a1", {DB: "db", Table: "b"}: "phys.b1"})
	if err != nil {
		t.Fatal(err)
	}
	if !sqlEq(t, e, out, "RENAME TABLE phys.a1 TO phys.b1") {
		t.Errorf("got %q", out)
	}
}

func TestSpliceRawTables_alterUpdate(t *testing.T) {
	e := newTestEngine(t)
	orig := "ALTER TABLE db.t UPDATE x = 1 WHERE y = 2"
	out, err := SpliceRawTables(e, mustParseOne(t, e, orig), map[TableTarget]string{{DB: "db", Table: "t"}: "phys.t1"})
	if err != nil {
		t.Fatal(err)
	}
	if !sqlEq(t, e, out, "ALTER TABLE phys.t1 UPDATE x = 1 WHERE y = 2") {
		t.Errorf("got %q", out)
	}
}

func TestSpliceRawTables_exchange(t *testing.T) {
	e := newTestEngine(t)
	orig := "EXCHANGE TABLES db.a AND db.b"
	out, err := SpliceRawTables(e, mustParseOne(t, e, orig), map[TableTarget]string{{DB: "db", Table: "a"}: "p.a", {DB: "db", Table: "b"}: "p.b"})
	if err != nil {
		t.Fatal(err)
	}
	if !sqlEq(t, e, out, "EXCHANGE TABLES p.a AND p.b") {
		t.Errorf("got %q", out)
	}
}

func TestSpliceRawTables_undecidedTargetRefused(t *testing.T) {
	// Every table-name span must carry a decision: a span the caller did not
	// decide is refused rather than forwarded unchecked (round 2, F1). "" keeps a
	// decided span as written.
	e := newTestEngine(t)
	orig := "RENAME TABLE db.a TO db.b"
	if _, err := SpliceRawTables(e, mustParseOne(t, e, orig), map[TableTarget]string{{DB: "db", Table: "a"}: "phys.a1"}); !errors.Is(err, ErrRawTargetUndecided) {
		t.Fatalf("err = %v, want ErrRawTargetUndecided", err)
	}
	out, err := SpliceRawTables(e, mustParseOne(t, e, orig), map[TableTarget]string{{DB: "db", Table: "a"}: "phys.a1", {DB: "db", Table: "b"}: ""})
	if err != nil {
		t.Fatal(err)
	}
	if out != "RENAME TABLE phys.a1 TO db.b" {
		t.Errorf("got %q", out)
	}
}

func mustParseOne(t *testing.T, e Engine, sql string) AST {
	t.Helper()
	ast, err := e.ParseOne(sql)
	if err != nil {
		t.Fatalf("parse %q: %v", sql, err)
	}
	return ast
}

func TestSpliceRawTables_bareNameKey(t *testing.T) {
	// Unqualified names key by bare table name.
	e := newTestEngine(t)
	orig := "RENAME TABLE a TO b"
	out, err := SpliceRawTables(e, mustParseOne(t, e, orig), map[TableTarget]string{{Table: "a"}: "phys.a1", {Table: "b"}: "phys.b1"})
	if err != nil {
		t.Fatal(err)
	}
	if !sqlEq(t, e, out, "RENAME TABLE phys.a1 TO phys.b1") {
		t.Errorf("got %q", out)
	}
}

func TestSpliceRawTables_quotedSourceKeyMatches(t *testing.T) {
	// The tokenizer strips backticks from QUOTED_IDENTIFIER text, so a
	// backtick-quoted source name keys by its UNQUOTED identifier text.
	e := newTestEngine(t)
	orig := "RENAME TABLE `db`.`weird.name` TO plain"
	out, err := SpliceRawTables(e, mustParseOne(t, e, orig), map[TableTarget]string{
		{DB: "db", Table: "weird.name"}: QuoteQualified("phys", "x"),
		{Table: "plain"}:                QuoteQualified("phys", "y"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !sqlEq(t, e, out, "RENAME TABLE phys.x TO phys.y") {
		t.Errorf("got %q", out)
	}
}

func TestSpliceRawTables_quotedTwinIsItsOwnKey(t *testing.T) {
	// `db.a` is one table named "db.a" (DB "", Table "db.a"); db.a is table a
	// of db. Both write "db.a", so the map must be keyed by identity for each
	// side to keep its own physical name.
	e := newTestEngine(t)
	orig := "EXCHANGE TABLES `db.a` AND db.a"
	out, err := SpliceRawTables(e, mustParseOne(t, e, orig), map[TableTarget]string{
		{Table: "db.a"}:        QuoteQualified("phys", "db.db.a"),
		{DB: "db", Table: "a"}: QuoteQualified("phys", "db.a"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if out != "EXCHANGE TABLES phys.`db.db.a` AND phys.`db.a`" {
		t.Errorf("got %q", out)
	}
}

func TestTableTargetIdentityDropsAlias(t *testing.T) {
	got := TableTarget{DB: "db", Table: "a", Alias: "x"}.Identity()
	if got != (TableTarget{DB: "db", Table: "a"}) {
		t.Errorf("Identity() = %+v", got)
	}
	if (TableTarget{Table: "db.a"}).Identity() == (TableTarget{DB: "db", Table: "a"}).Identity() {
		t.Error("the quoted twin and the qualified name share an identity")
	}
}

func TestQuoteQualified(t *testing.T) {
	cases := []struct {
		db, table, want string
	}{
		{"", "t", "t"},
		{"db", "t", "db.t"},
		{"", "tenant1.a", "`tenant1.a`"},                // dotted single name must quote
		{"testnet", "tenant1.a", "testnet.`tenant1.a`"}, // db plain, table dotted
		{"a-b", "t", "`a-b`.t"},                         // hyphen forces quoting
		{"", "1x", "`1x`"},                              // leading digit forces quoting
	}
	for _, c := range cases {
		if got := QuoteQualified(c.db, c.table); got != c.want {
			t.Errorf("QuoteQualified(%q,%q)=%q want %q", c.db, c.table, got, c.want)
		}
	}
}

func TestSpliceRawTables_dottedDynamicNameQuoted(t *testing.T) {
	// A dynamic rename produces a dotted table name that MUST splice as a quoted
	// single identifier, else it re-parses as a 3-part name.
	//
	// Faithful-behavior note (verified empirically): the source is
	// `RENAME TABLE db.a TO db.b`, which has exactly TWO table refs (a, b) — one
	// rename pair. After rewriting both to dotted dynamic names the statement is
	// still one rename pair, so RawTableRefs returns 2 refs (NOT 4). The
	// load-bearing assertion is that each rewritten dotted name survives as a
	// SINGLE quoted identifier: QuoteQualified("testnet","tenant1.a") splices as
	// `testnet.`tenant1.a``, which re-tokenizes with the backtick-quoted run as one
	// QUOTED_IDENTIFIER → Table=="tenant1.a" (with backticks stripped), DB=="testnet".
	// Were it spliced unquoted (`testnet.tenant1.a`) it would mis-parse as a 3-part
	// name and refs[0].Table would collapse to "tenant1".
	e := newTestEngine(t)
	orig := "RENAME TABLE db.a TO db.b"
	out, err := SpliceRawTables(e, mustParseOne(t, e, orig), map[TableTarget]string{
		{DB: "db", Table: "a"}: QuoteQualified("testnet", "tenant1.a"),
		{DB: "db", Table: "b"}: QuoteQualified("testnet", "tenant1.b"),
	})
	if err != nil {
		t.Fatal(err)
	}
	// Re-parse: the rewritten names must survive as single identifiers, not split.
	reparsed, perr := e.ParseOne(out)
	if perr != nil {
		t.Fatalf("re-parse %q: %v", out, perr)
	}
	refs, sub, err := RawTableRefs(e, reparsed)
	if err != nil {
		t.Fatal(err)
	}
	if sub != CmdRename {
		t.Errorf("sub=%q want %q", sub, CmdRename)
	}
	if len(refs) != 2 ||
		refs[0].DB != "testnet" || refs[0].Table != "tenant1.a" ||
		refs[1].DB != "testnet" || refs[1].Table != "tenant1.b" {
		t.Errorf("dotted dynamic name not preserved as single identifier: out=%q refs=%+v", out, refs)
	}
}

// The command verbs are matched on lexical tokens: a comment or any
// whitespace between two keywords is not part of either, so it cannot turn a
// table write into an unclassified statement that static mode forwards as
// written. A word inside a string, a quoted identifier or a comment is not a
// keyword.
func TestClassifyWriteCommand_keywordsAreLexicalTokens(t *testing.T) {
	cases := []struct {
		sql string
		sub CommandSub
	}{
		{"RENAME/*x*/TABLE db1.t1 TO db1.t2", CmdRename},
		{"RENAME\tTABLE db1.t1 TO db1.t2", CmdRename},
		{"RENAME\n-- c\nTABLE db1.t1 TO db1.t2", CmdRename},
		{"rename /* a */ /* b */ table db1.t1 to db1.t2", CmdRename},
		{"RENAME /* TABLE */ DATABASE a TO b", CmdBareReject},
		{"RENAME/**/DICTIONARY db.d1 TO db.d2", CmdBareReject},
		{"EXCHANGE/*x*/TABLES db1.t1 AND db1.t2", CmdExchange},
		{"EXCHANGE\r\nTABLES db1.t1 AND db1.t2", CmdExchange},
		{"EXCHANGE /* TABLES */ DICTIONARIES db.d1 AND db.d2", CmdBareReject},
		{"ALTER /* x */ TABLE db1.t1 UPDATE a = 1 WHERE 1", CmdAlterUpdate},
		{"ALTER\tTABLE db1.t1 /*c*/UPDATE/*c*/ a = 1 WHERE 1", CmdAlterUpdate},
		{"ALTER TABLE db1.t1\nUPDATE\na = 1 WHERE 1", CmdAlterUpdate},
		{"DETACH /* x */ TABLE db1.t1", CmdBareReject},
		{"DETACH\nVIEW db1.v", CmdBareReject},
		{"DETACH/**/TEMPORARY/**/TABLE t", CmdBareReject},
		{"DETACH -- c\nMATERIALIZED\tVIEW db1.v", CmdBareReject},
		{"DETACH /* x */ DATABASE db", CmdBareReject},
		{"DETACH\tDICTIONARY db.d", CmdBareReject},
		{"ATTACH /* x */ TABLE db1.t1", CmdBareReject},
		{"ATTACH/**/DATABASE db", CmdBareReject},
		{"DROP /* x */ DICTIONARY db1.d", CmdBareReject},
		{"DROP\nDICTIONARY db1.d", CmdBareReject},
		{"OPTIMIZE/**/TABLE db1.t", CmdBareReject},
		// Not a keyword: inside a comment, a string or a quoted identifier.
		{"ATTACH /* TABLE */ GRANT SELECT ON db.t TO u", CmdNone},
		{"DROP /* DICTIONARY */ USER u", CmdNone},
		{"ALTER USER `UPDATE` IDENTIFIED BY 'TABLE'", CmdNone},
		{"SHOW CREATE /* RENAME TABLE */ TABLE db.t", CmdNone},
	}
	for _, c := range cases {
		if got := classifyWriteCommand(c.sql); got != c.sub {
			t.Errorf("classifyWriteCommand(%q)=%q want %q", c.sql, got, c.sub)
		}
	}
}

// The cross-table partition actions are recognised whatever separates their
// words; the single-table forms and FETCH (a Keeper path) stay accepted.
func TestRawActionIsCrossTable_wordSeparators(t *testing.T) {
	for sql, want := range map[string]bool{
		"ATTACH PARTITION 'p' FROM other_db.secret":          true,
		"ATTACH PARTITION 'p'\nFROM other_db.secret":         true,
		"ATTACH\tPARTITION 'p'\tFROM\tother_db.secret":       true,
		"ATTACH PARTITION 'p'/* c */FROM/* c */other.s":      true,
		"attach part 'x' from other_db.secret":               true,
		"REPLACE PARTITION 'p'\r\nFROM other_db.secret":      true,
		"REPLACE/**/PARTITION 'p' FROM other_db.secret":      true,
		"MOVE PARTITION 'p' TO TABLE other_db.target":        true,
		"MOVE PARTITION 'p' TO\tTABLE other_db.target":       true,
		"MOVE PARTITION 'p' TO\n/* c */\nTABLE other.target": true,
		"MOVE\nPART 'x' TO -- c\nTABLE other_db.target":      true,
		"ATTACH PARTITION 'p'":                               false,
		"ATTACH PART 'x'":                                    false,
		"MOVE PARTITION 'p' TO DISK 'd'":                     false,
		"MOVE PARTITION 'p' TO VOLUME 'v'":                   false,
		"MOVE PARTITION 'to table x' TO DISK 'd'":            false,
		"FETCH PARTITION 'p' FROM '/zk/path'":                false,
		"DROP PARTITION 'p'":                                 false,
		"MODIFY COMMENT 'attach partition from x'":           false,
	} {
		if got := rawActionIsCrossTable(sql); got != want {
			t.Errorf("rawActionIsCrossTable(%q) = %v, want %v", sql, got, want)
		}
	}
}

// `//` starts a line comment like `--`, and a “…” or ‘…’ Unicode-quoted body
// is verbatim (a backslash does not escape its closing quote): neither may
// hide the keyword that follows. A word that only appears inside a comment or
// a string does not classify the statement.
func TestClassifyWriteCommand_slashCommentsAndUnicodeQuotes(t *testing.T) {
	cases := []struct {
		sql string
		sub CommandSub
	}{
		{"DETACH//\nTABLE db.x", CmdBareReject},
		{"DETACH // it's\nTABLE db.x", CmdBareReject},
		{"DETACH // \"\nVIEW db.x", CmdBareReject},
		{"ATTACH//\nTABLE db.x", CmdBareReject},
		{"DROP//\nDICTIONARY db.d", CmdBareReject},
		{"DROP // USER\r\nDICTIONARY db.d", CmdBareReject},
		{"ALTER//\nTABLE db.x UPDATE a = 1 WHERE 1", CmdAlterUpdate},
		{"ALTER TABLE db.x // c\nUPDATE a = 1 WHERE 1", CmdAlterUpdate},
		{"RENAME//\nTABLE db.x TO db.z", CmdRename},
		{"RENAME // DATABASE\nTABLE db.x TO db.z", CmdRename},
		{"EXCHANGE//\nTABLES db.x AND db.z", CmdExchange},
		{"OPTIMIZE//\nTABLE db.x", CmdBareReject},
		{"ALTER TABLE “x\\” UPDATE/*c*/a = 1 WHERE 1", CmdAlterUpdate},
		{"ALTER TABLE “x\\”\nUPDATE a = 1 WHERE 1", CmdAlterUpdate},
		{"ALTER TABLE “a””b” UPDATE a = 1 WHERE 1", CmdAlterUpdate},
		{"ALTER TABLE t COMMENT COLUMN c ‘a\\’, UPDATE/**/a = 1 WHERE 1", CmdAlterUpdate},
		// UPDATE only inside a comment, a string or a quoted name.
		{"ALTER TABLE db.x /* UPDATE */ DELETE WHERE 1", CmdNone},
		{"ALTER TABLE db.x // UPDATE\nDELETE WHERE 1", CmdNone},
		{"ALTER TABLE db.x MODIFY COMMENT 'please UPDATE me'", CmdNone},
		{"ALTER TABLE db.x MODIFY COMMENT ‘please UPDATE me’", CmdNone},
		{"ALTER TABLE “ UPDATE ” DELETE WHERE 1", CmdNone},
		{"ALTER TABLE ` UPDATE ` DELETE WHERE 1", CmdNone},
	}
	for _, c := range cases {
		if got := classifyWriteCommand(c.sql); got != c.sub {
			t.Errorf("classifyWriteCommand(%q)=%q want %q", c.sql, got, c.sub)
		}
	}
}

// The statement scanner reads what ClickHouse's lexer reads: a line comment
// ends at the next line feed only (a carriage return is inside it), `$` is a
// word character, a heredoc needs its closing tag, a word may start with a
// digit, and the Unicode code points ClickHouse skips as whitespace separate
// words. None of them may hide, or invent, the keyword that classifies the
// statement.
func TestClassifyWriteCommand_scannerMatchesClickHouseLexer(t *testing.T) {
	cases := []struct {
		sql string
		sub CommandSub
	}{
		// A carriage return does not end a line comment.
		{"ALTER TABLE db.x --\r '\nUPDATE a = 1 WHERE 1", CmdAlterUpdate},
		{"ALTER TABLE db.x //\r '\nUPDATE a = 1 WHERE 1", CmdAlterUpdate},
		{"ALTER TABLE db.x #\r '\nUPDATE a = 1 WHERE 1", CmdAlterUpdate},
		{"DETACH --\r USER\nTABLE db.x", CmdBareReject},
		{"ATTACH --\r '\nTABLE db.x", CmdBareReject},
		{"DROP --\r USER\nDICTIONARY db.d", CmdBareReject},
		{"RENAME --\r '\nTABLE db.x TO db.z", CmdRename},
		{"RENAME --\r DATABASE\r\nTABLE db.x TO db.z", CmdRename},
		{"DETACH -- TABLE\r\nUSER u", CmdNone},
		// `$` is a word character; a heredoc needs its closing tag.
		{"ALTER TABLE db.x CLEAR COLUMN IF EXISTS c$$, UPDATE a = 1 WHERE 1", CmdAlterUpdate},
		{"ALTER TABLE db.x ON CLUSTER cl$$ UPDATE a = 1 WHERE 1", CmdAlterUpdate},
		{"ALTER TABLE db.x ON CLUSTER $a$ UPDATE a = 1 WHERE 1", CmdAlterUpdate},
		{"ALTER TABLE db.x$$ UPDATE a = 1 WHERE 1", CmdAlterUpdate},
		{"ALTER TABLE db.x ON CLUSTER $$ UPDATE a = 1 WHERE 1", CmdAlterUpdate},
		{"ALTER TABLE db.x MODIFY COMMENT $$ UPDATE $$", CmdNone},
		{"ALTER TABLE db.x MODIFY COMMENT $t1$ UPDATE $t$ $t1$", CmdNone},
		{"ALTER TABLE db.x MODIFY COMMENT $t$ x $t$, UPDATE a = 1 WHERE 1", CmdAlterUpdate},
		{"ALTER TABLE db.x MODIFY COMMENT $t$UPDATE", CmdNone},
		{"ALTER TABLE db.x MODIFY COMMENT a$UPDATE", CmdNone},
		// A word that starts with a digit is one token.
		{"ALTER TABLE db.x MODIFY COMMENT 1UPDATE", CmdNone},
		{"ALTER TABLE 1x UPDATE a = 1 WHERE 1", CmdAlterUpdate},
		// ClickHouse's Unicode whitespace separates words.
		{"ALTER\u200bTABLE db.x UPDATE a = 1 WHERE 1", CmdAlterUpdate},
		{"DETACH\u00a0TABLE db.x", CmdBareReject},
		{"DETACH\u2060TABLE db.x", CmdBareReject},
		{"DETACH\u180eTABLE db.x", CmdBareReject},
		{"DROP\u200d\u3000DICTIONARY db.d", CmdBareReject},
		{"\ufeffRENAME\u2028TABLE db.x TO db.z", CmdRename},
	}
	for _, c := range cases {
		if got := classifyWriteCommand(c.sql); got != c.sub {
			t.Errorf("classifyWriteCommand(%q)=%q want %q", c.sql, got, c.sub)
		}
	}
}

// A command the statement scanner and the engine tokenizer classify
// differently is reported, so the handler refuses it instead of routing it by
// either reading.
func TestCommandClassIsAmbiguous(t *testing.T) {
	e := newTestEngine(t)
	command := func(text string) AST {
		b, err := json.Marshal(map[string]any{NodeCommand: map[string]any{"this": text}})
		if err != nil {
			t.Fatal(err)
		}
		return AST(b)
	}
	for text, want := range map[string]bool{
		// The tokenizer splits a hex number from the word glued to it; the
		// scanner, like ClickHouse, reads one token.
		"ALTER TABLE db.x MODIFY COMMENT 0x1FUPDATE":                       true,
		"RENAME TABLE db.x TO db.z":                                        false,
		"RENAME/*x*/TABLE db.x TO db.z":                                    false,
		"RENAME --\r '\nTABLE db.x TO db.z":                                false,
		"EXCHANGE TABLES db.x AND db.z":                                    false,
		"ALTER TABLE db.x UPDATE a = 1 WHERE 1":                            false,
		"ALTER TABLE “x\\” UPDATE a = 1 WHERE 1":                           false,
		"ALTER TABLE db.x$$ UPDATE a = 1 WHERE 1":                          false,
		"ALTER\u200bTABLE db.x UPDATE a = 1 WHERE 1":                       false,
		"ALTER TABLE db.x UPDATE a = $$UPDATE$$ WHERE 'UPDATE' = `UPDATE`": false,
		"DETACH TABLE db.x":                                                false,
		"DROP DICTIONARY db.d":                                             false,
		"DROP USER u":                                                      false,
		"SHOW TABLES":                                                      false,
		"GRANT SELECT ON db.t TO u":                                        false,
	} {
		got, err := CommandClassIsAmbiguous(e, command(text))
		if err != nil || got != want {
			t.Errorf("CommandClassIsAmbiguous(%q) = %v, %v; want %v", text, got, err, want)
		}
	}
	if got, err := CommandClassIsAmbiguous(e, AST(`{"select":{}}`)); err != nil || got {
		t.Errorf("a statement that is not a command: %v, %v", got, err)
	}
}

// Heredoc detection indexes the statement's `$tag$` spellings once, so a
// statement full of unclosed, distinct tags costs one pass, not one search of
// the rest of the statement per tag. The bound is on the bytes the index
// visits, and the index must agree with a search of the rest of the text.
func TestDollarTagsAreIndexedOnce(t *testing.T) {
	var b strings.Builder
	b.WriteString("ALTER TABLE db1.t UPDATE x = 1 WHERE ")
	for i := 0; i < 8000; i++ {
		fmt.Fprintf(&b, "$a%d$ ", i)
	}
	sql := b.String()
	var d dollarTags
	for i := 0; i < len(sql); i++ {
		if sql[i] == '$' && d.end(sql, i) != i {
			t.Fatalf("offset %d: an unclosed tag opened a heredoc", i)
		}
	}
	if d.steps > 2*len(sql) {
		t.Errorf("indexing %d bytes visited %d, want at most %d", len(sql), d.steps, 2*len(sql))
	}
	if got := classifyWriteCommand(sql); got != CmdAlterUpdate {
		t.Errorf("classifyWriteCommand = %q, want %q", got, CmdAlterUpdate)
	}

	// The reference: the first occurrence of the same tag after the opening one.
	naive := func(sql string, start int) int {
		j := start + 1
		for j < len(sql) && sql[j] != '$' && isOpaqueSQLWordPart(sql[j]) {
			j++
		}
		if j >= len(sql) || sql[j] != '$' {
			return start
		}
		tag := sql[start : j+1]
		at := strings.Index(sql[j+1:], tag)
		if at < 0 {
			return start
		}
		return j + 1 + at + len(tag)
	}
	for _, sql := range []string{
		"", "$", "$$", "$$$", "$$$$", "$$ x $$", "$a$ x $a$", "$a$ x $b$ y $a$ z $b$", "$a$b$ x $a$b$", "$a$a$",
		"a$$ x $$ y $$", "$a $a$ x $a$", "$1$ $1$ $1$", "$_$$_$", "$a$$a$$a$", "x $é$ y $é$", "$a$ $$ $a$ $$",
	} {
		var d dollarTags
		for i := 0; i < len(sql); i++ {
			if sql[i] != '$' {
				continue
			}
			if got, want := d.end(sql, i), naive(sql, i); got != want {
				t.Errorf("%q at %d: end = %d, want %d", sql, i, got, want)
			}
		}
	}
}
