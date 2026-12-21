package engine

import (
	"fmt"
	"strings"
	"testing"
)

func TestOpaqueTextIsUngoverned(t *testing.T) {
	e := newTestEngine(t)
	for text, want := range map[string]bool{
		"DELETE WHERE a = 1":                                                        false,
		"DELETE WHERE a IN (1, 2)":                                                  false,
		"DELETE WHERE a IN tuple(1, 2)":                                             false,
		"DELETE IN PARTITION tuple() WHERE a = 1":                                   false,
		"MODIFY TTL d + INTERVAL 1 DAY":                                             false,
		"MODIFY COLUMN b UInt8 DEFAULT 2":                                           false,
		"MOVE PARTITION tuple() TO DISK 'd'":                                        false,
		"ATTACH PART 'x'":                                                           false,
		"FREEZE WITH NAME 'x'":                                                      false,
		"MODIFY COMMENT 'select from with'":                                         false,
		"ADD PROJECTION p(SELECT a ORDER BY b)":                                     false,
		"DELETE WHERE a IN(SELECT 1)":                                               true,
		"DELETE WHERE a IN db1.p":                                                   true,
		"DELETE WHERE a IN p":                                                       true,
		`DELETE WHERE a IN "db2.x"`:                                                 true,
		"DELETE WHERE a NOT IN ((db1.p))":                                           true,
		"DELETE WHERE a GLOBAL IN db1.p":                                            true,
		"DELETE WHERE in(a, db1.p)":                                                 true,
		"DELETE WHERE `in`(a, db1.p)":                                               true,
		`DELETE WHERE "notIn"(a, "db2.x")`:                                          true,
		"DELETE WHERE `globalNotIn`(a, (`db2.x`))":                                  true,
		"DELETE WHERE `in`(a, (1, 2))":                                              true, // residual round 4 accepted cost
		"DELETE WHERE `in`(42, (1, 2))":                                             false,
		"DELETE WHERE a IN {p:Identifier}":                                          true,
		"MODIFY QUERY SELECT * FROM db1.p":                                          true,
		"MODIFY COLUMN b UInt8 DEFAULT(SELECT 1)":                                   true,
		"MODIFY TTL d DELETE WHERE a IN db1.v":                                      true,
		"FETCH PARTITION tuple() FROM '/x'":                                         true,
		"FETCH PART 'p' FROM '/x'":                                                  true,
		"ATTACH PARTITION tuple() FROM db1.p":                                       true,
		"REPLACE PARTITION tuple() FROM db1.p":                                      true,
		"MOVE PARTITION tuple() TO TABLE db1.p":                                     true,
		"ADD PROJECTION p(SELECT a FROM db1.p)":                                     true,
		"ADD PROJECTION p(SELECT a WHERE a IN (SELECT 1))":                          true,
		"ALTER TABLE db1.o UPDATE b = 1 WHERE 1, DELETE WHERE a IN db1.p":           true,
		"ALTER TABLE db1.o UPDATE b = 1 WHERE 1, FETCH PARTITION tuple() FROM '/x'": true,
		// MODIFY REFRESH … DEPENDS ON names tables (amendment 2026-10-01).
		"MODIFY REFRESH EVERY 1 HOUR":         false,
		"MODIFY REFRESH EVERY 1 HOUR APPEND":  false,
		"MODIFY COMMENT 'refresh depends on'": false,
		// An EXPLAIN subquery (fix round 1).
		"MODIFY COLUMN b UInt8 DEFAULT (EXPLAIN AST INSERT INTO db1.p VALUES (1))":         true,
		"DELETE WHERE a = ( explain ast SELECT 1)":                                         true,
		"MODIFY COMMENT '(EXPLAIN'":                                                        false,
		"MODIFY COLUMN explain UInt8":                                                      false,
		"MODIFY REFRESH EVERY 1 HOUR DEPENDS ON db2.x":                                     true,
		"MODIFY REFRESH AFTER 1 HOUR depends on `db2.x`":                                   true,
		"MODIFY REFRESH EVERY 1 HOUR DEPENDS /* c */ ON db2.x":                             true,
		"MODIFY REFRESH EVERY 1 HOUR DEPENDS ON db2.x, db1.o":                              true,
		"ALTER TABLE db1.o UPDATE b = 1 WHERE 1, MODIFY REFRESH EVERY 1 HOUR DEPENDS ON x": true,
	} {
		if got := OpaqueTextIsUngoverned(e, text); got != want {
			t.Errorf("OpaqueTextIsUngoverned(%q) = %v, want %v", text, got, want)
		}
	}
}

func TestOpaqueTextDatabases(t *testing.T) {
	e := newTestEngine(t)
	dbs, ok := OpaqueTextDatabases(e, `ALTER TABLE db1.o UPDATE b = (SELECT max(a) FROM hg_promote.x) WHERE a IN phys."db2.x"`)
	if !ok {
		t.Fatal("tokenize failed")
	}
	want := []string{"db1", "hg_promote", "phys"}
	if len(dbs) != len(want) {
		t.Fatalf("dbs = %v, want %v", dbs, want)
	}
	for i := range want {
		if dbs[i] != want[i] {
			t.Fatalf("dbs = %v, want %v", dbs, want)
		}
	}
}

func TestExpressionPositionHasReads(t *testing.T) {
	e := newTestEngine(t)
	for sql, want := range map[string]bool{
		"UPDATE db1.o SET b = 1 WHERE a = 1":                                                   false,
		"UPDATE db1.o SET b = 1 WHERE a IN db1.p":                                              true,
		"DELETE FROM db1.o WHERE a IN (SELECT a FROM p)":                                       true,
		"INSERT INTO db1.o VALUES (1)":                                                         false,
		"INSERT INTO db1.o VALUES ((SELECT 1 FROM db1.p))":                                     true,
		"INSERT INTO db1.o SELECT * FROM db1.p":                                                false,
		"CREATE TABLE db1.n ENGINE = Memory AS SELECT * FROM db1.p":                            false,
		"CREATE TABLE db1.n (a UInt64 DEFAULT 1) ENGINE = MergeTree ORDER BY a":                false,
		"CREATE TABLE db1.n (a UInt64 DEFAULT (SELECT 1 FROM db1.p)) ENGINE = Memory":          true,
		"CREATE TABLE db1.n (a UInt64) ENGINE = MergeTree ORDER BY a IN db1.p":                 true,
		"CREATE MATERIALIZED VIEW db1.mv ENGINE = MergeTree ORDER BY a AS SELECT * FROM db1.o": false,
		"ALTER TABLE db1.o ADD COLUMN c UInt8 DEFAULT a IN db1.p":                              true,
		"ALTER TABLE db1.o REPLACE PARTITION tuple() FROM db1.p":                               true,
		"SELECT * FROM db1.o WHERE a IN db1.p":                                                 false,
		// A view's typed column list lives in create_view.schema.
		"CREATE VIEW db1.v (a UInt8 DEFAULT a IN db1.p) AS SELECT 1 AS a":                                   true,
		"CREATE MATERIALIZED VIEW db1.mv (a UInt8 ALIAS 1 IN db1.p) ENGINE = Memory AS SELECT 1":            true,
		"CREATE MATERIALIZED VIEW db1.mv TO db1.o (a UInt8 MATERIALIZED (SELECT 1 FROM db1.p)) AS SELECT 1": true,
		"CREATE MATERIALIZED VIEW db1.mv (a UInt8 DEFAULT 1 IN (1, 2)) ENGINE = Memory AS SELECT 1":         false,
		// ENGINE arguments are an expression position (amendment 2026-10-01).
		"CREATE TABLE db1.n (d Date, n UInt8) ENGINE = MergeTree(d, n, 8192)":                               false,
		"CREATE TABLE db1.n (d Date, n UInt8) ENGINE = MergeTree(d, n IN (1, 2), 8192)":                     false,
		"CREATE TABLE db1.n (k UInt8) ENGINE = Join(ANY, LEFT, k)":                                          false,
		"CREATE TABLE db1.n (d Date, n UInt8) ENGINE = MergeTree(d, (SELECT 1 FROM db1.p), 8192)":           true,
		"CREATE TABLE db1.n (d Date, n UInt8) ENGINE = MergeTree(d, n IN db1.p, 8192)":                      true,
		"CREATE TABLE db1.n (n UInt8) ENGINE = ReplacingMergeTree((SELECT 1 FROM numbers(1))) ORDER BY n":   true,
		"CREATE MATERIALIZED VIEW db1.mv ENGINE = SummingMergeTree(n IN db1.p) ORDER BY n AS SELECT 1 AS n": true,
	} {
		ast, err := e.ParseOne(sql)
		if err != nil {
			t.Fatalf("%s: parse: %v", sql, err)
		}
		got, err := ExpressionPositionHasReads(ast)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		if got != want {
			t.Errorf("ExpressionPositionHasReads(%s) = %v, want %v", sql, got, want)
		}
	}
}

// TestOpaqueInRuleCoversEverySpelling pins the operand-region IN rule of
// every opaque scanner (spec 2026-09-26, residual round 4) over four axes:
// spelling (the IN keyword alone and after NOT / GLOBAL / GLOBAL NOT, the
// keyword-lexed callable `in(` in several spacings, and every IN-family
// function name bare / backtick-quoted / double-quoted in several cases) ×
// left operand or prefix (a VAR, keyword-lexed names, a CASE … END, NOT,
// GLOBAL, a unary sign, nothing) × operand form × position. The token before
// an occurrence never matters: every non-literal operand is refused in every
// combination, and every literal operand passes in every combination — except
// in a SHOW body, where a named function call is refused by the SHOW rule.
func TestOpaqueInRuleCoversEverySpelling(t *testing.T) {
	e := newTestEngine(t)
	type spelling struct {
		form  string // %s = operand
		named bool   // a named call (VAR / quoted name followed by "(")
	}
	spellings := []spelling{
		{"IN %s", false}, {"NOT IN %s", false}, {"GLOBAL IN %s", false}, {"GLOBAL NOT IN %s", false},
		{"not in %s", false}, {"global not in %s", false},
		{"in(42, %s)", false}, {"IN(42, %s)", false}, {"In /* c */ (42, %s)", false}, {"in  (42, %s)", false},
	}
	// Only the exact ClickHouse-registered spellings are IN-family callables:
	// ClickHouse resolves these names case-sensitively, so a wrong-case spelling
	// (NOTIN / GlobalNotIn / NULLIN) is an unknown function that reads nothing
	// and is covered by TestOpaqueQuotedNameDecode instead.
	for _, name := range []string{"in", "notIn", "globalIn", "globalNotIn", "nullIn", "notNullIn",
		"globalNullIn", "globalNotNullIn", "inIgnoreSet", "notInIgnoreSet"} {
		if name != "in" { // bare in( lexes as the IN keyword: the keyword-callable rows above
			spellings = append(spellings, spelling{name + "(42, %s)", true}, spelling{name + " /* c */ (42, %s)", true})
		}
		spellings = append(spellings, spelling{"`" + name + "`(42, %s)", true}, spelling{`"` + name + `"(42, %s)`, true})
	}
	prefixes := []string{"a ", "date ", "key ", "timestamp ", "first ", "table ", "interval ", "final ", "all ",
		"CASE WHEN a THEN 1 END ", "NOT ", "not ", "GLOBAL ", "- ", "(", ""}
	refused := []string{"p", "`db2.x`", `"db2.x"`, "phys.x", `phys."db2.x"`, "hg_safe.db1__t", "{p:Identifier}",
		"((db1.p))", "(`db2.x`)", "(SELECT 1)", "(1, b)", "(b, 1)", "(42, (SELECT 1))", "[1, b]", "tuple(1, b)",
		"`partition`", "(1, 2 + b)", "b",
		"+p", "+`db2.x`", "+ (`db2.x`)", "+ + `db2.x`", "+ + p", "-p", "-`db2.x`", "- (p)", "+{p:Identifier}", "+phys.x"}
	literals := []string{"(1, 2)", "(-1, +2)", "('x', 'y')", "(NULL, TRUE, false)", "((1, 2), (3, 4))",
		"[1, 2]", "([1, 2], [3])", "1", "'x'", "NULL", "-1", "+1", "(+1, -2)", "+ + 1", "- (1, 2)", "+[1, 2]"}
	type position struct {
		name string
		wrap string // %s = expression
		scan func(string) bool
	}
	alter := func(s string) bool { return OpaqueTextIsUngoverned(e, s) }
	insert := func(s string) bool { return OpaqueInsertQueryIsUngoverned(e, s) }
	show := func(s string) bool {
		info, err := ParseDBLevel(e, s)
		if err != nil {
			return true
		}
		return ShowBodyIsUngoverned(e, info, s)
	}
	positions := []position{
		{"alter update assignment", "ALTER TABLE db1.o UPDATE b = %s WHERE 1", alter},
		{"alter update where", "ALTER TABLE db1.o UPDATE b = 1 WHERE %s", alter},
		{"alter delete where", "ALTER TABLE db1.o DELETE WHERE %s", alter},
		{"multi-command tail", "ALTER TABLE db1.o DELETE WHERE 1, UPDATE b = 1, c = 2 WHERE %s", alter},
		{"modify ttl", "ALTER TABLE db1.o MODIFY TTL d + INTERVAL 1 DAY DELETE WHERE %s", alter},
		{"modify column default", "ALTER TABLE db1.o MODIFY COLUMN b UInt8 DEFAULT %s", alter},
		{"modify column materialized", "ALTER TABLE db1.o MODIFY COLUMN b UInt8 MATERIALIZED %s", alter},
		{"add column default", "ALTER TABLE db1.o ADD COLUMN c UInt8 DEFAULT %s", alter},
		{"add projection body", "ADD PROJECTION p(SELECT a WHERE %s)", alter},
		{"opaque insert select", "SETTINGS max_threads = 1 SELECT %s", insert},
		{"opaque insert values", "SETTINGS max_threads = 1 VALUES (%s)", insert},
		{"opaque insert format values", "SETTINGS max_threads = 1 FORMAT Values (%s)", insert},
		{"show columns where", "SHOW COLUMNS FROM db1.o WHERE %s", show},
		{"show dictionaries limit", "SHOW DICTIONARIES FROM default LIMIT %s", show},
	}
	var refusedChecked, literalChecked int
	for _, pos := range positions {
		for _, sp := range spellings {
			for _, prefix := range prefixes {
				closeParen := ""
				if prefix == "(" {
					closeParen = ")"
				}
				for _, operand := range refused {
					text := fmt.Sprintf(pos.wrap, prefix+fmt.Sprintf(sp.form, operand)+closeParen)
					refusedChecked++
					if !pos.scan(text) {
						t.Errorf("%s: %q passed, want refused", pos.name, text)
					}
				}
				for _, operand := range literals {
					text := fmt.Sprintf(pos.wrap, prefix+fmt.Sprintf(sp.form, operand)+closeParen)
					want := strings.HasPrefix(pos.name, "show") && sp.named
					literalChecked++
					if got := pos.scan(text); got != want {
						t.Errorf("%s: %q ungoverned=%v, want %v", pos.name, text, got, want)
					}
				}
			}
		}
	}
	t.Logf("%d positions x %d spellings x %d prefixes: %d refused-operand and %d literal-operand texts",
		len(positions), len(spellings), len(prefixes), refusedChecked, literalChecked)
}

// TestOpaqueInRegionEdges pins the region edges. An unquoted PARTITION after IN
// is ClickHouse's IN PARTITION clause, not an IN occurrence (measured on 26.8:
// `a IN partition` is a syntax error in every expression position, while the
// quoted name reads the table). A tuple( / array( literal constructor directly
// after IN contributes its argument group; as a callable's argument it is a
// named token of the region and is refused. A sign is never a region by
// itself: a run of signs extends to the group or token after it (residual
// round 5). A missing or unterminated region fails closed.
func TestOpaqueInRegionEdges(t *testing.T) {
	e := newTestEngine(t)
	for text, want := range map[string]bool{
		"ALTER TABLE db1.o UPDATE b = 1 IN PARTITION 5 WHERE 1":          false,
		"ALTER TABLE db1.o DELETE IN PARTITION ID 'x' WHERE 1":           false,
		"ALTER TABLE db1.o CLEAR COLUMN b IN PARTITION tuple()":          false,
		"ALTER TABLE db1.o MATERIALIZE INDEX i IN PARTITION 5":           false,
		"ALTER TABLE db1.o DELETE WHERE a IN `partition`":                true,
		"ALTER TABLE db1.o DELETE IN PARTITION 5 WHERE a IN (`db2.x`)":   true,
		"ALTER TABLE db1.o UPDATE b = 1 IN PARTITION (SELECT 1) WHERE 1": true,
		"ALTER TABLE db1.o DELETE WHERE a IN":                            true,
		"ALTER TABLE db1.o DELETE WHERE a IN (1, 2":                      true,
		"ALTER TABLE db1.o DELETE WHERE a IN [1, 2":                      true,
		"ALTER TABLE db1.o DELETE WHERE a IN tuple(1, 2)":                false,
		"ALTER TABLE db1.o DELETE WHERE a NOT IN array(1, -2)":           false,
		"ALTER TABLE db1.o DELETE WHERE a IN tuple(1, b)":                true,
		"ALTER TABLE db1.o DELETE WHERE a IN tuple(1, (SELECT 1))":       true,
		"ALTER TABLE db1.o DELETE WHERE a IN tuple":                      true,
		"ALTER TABLE db1.o DELETE WHERE in(42, tuple(1, 2))":             true,
		"ALTER TABLE db1.o DELETE WHERE notIn(42, [1, 2])":               false,
		"ALTER TABLE db1.o DELETE WHERE notIn":                           true,
		"ALTER TABLE db1.o DELETE WHERE a IN +":                          true,
		"ALTER TABLE db1.o DELETE WHERE (a IN +)":                        true,
		"ALTER TABLE db1.o DELETE WHERE a IN + + ":                       true,
		"ALTER TABLE db1.o DELETE WHERE a IN + (1, 2":                    true,
		"ALTER TABLE db1.o DELETE WHERE a IN -tuple(1, 2)":               false,
		"ALTER TABLE db1.o DELETE WHERE a IN +tuple(1, b)":               true,
		// Raw ALTER actions are scanned as one text joined with ", ": a
		// bracket group polyglot split at its comma is whole again, and every
		// action keeps its own refusals.
		"DELETE WHERE a IN[1, 2]":                                                         false,
		"DELETE WHERE a IN[1, 2], UPDATE b = 1 WHERE key IN (`db2.x`)":                    true,
		"DELETE WHERE a IN[1, 2], FETCH PARTITION tuple() FROM '/x'":                      true,
		"ADD PROJECTION p(SELECT a ORDER BY b), DELETE WHERE a IN[1, 2]":                  false,
		"ADD PROJECTION p(SELECT a ORDER BY b), FETCH PARTITION 1 FROM '/x'":              true,
		"ADD PROJECTION p(SELECT a ORDER BY b), MODIFY COLUMN b UInt8 DEFAULT (SELECT 1)": true,
		"DELETE WHERE 1, ADD PROJECTION p(SELECT a ORDER BY b)":                           false,
		"DELETE WHERE 1, ADD PROJECTION p(SELECT a FROM db1.p)":                           true,
	} {
		if got := OpaqueTextIsUngoverned(e, text); got != want {
			t.Errorf("OpaqueTextIsUngoverned(%q) = %v, want %v", text, got, want)
		}
	}
}

// TestCreateHeaderHasInnerStorage pins the header scan that refuses an inner
// storage clause (`INNER UUID`, `INNER ENGINE`) independently of whether the
// pinned Polyglot parses it: a CREATE whose inner target's engine the T3 / T5
// checks cannot see must never be forwarded.
func TestCreateHeaderHasInnerStorage(t *testing.T) {
	e := newTestEngine(t)
	for sql, want := range map[string]bool{
		"CREATE MATERIALIZED VIEW db1.mv TO INNER UUID 'u' ENGINE = Merge('phys','^x') AS SELECT 1 AS a":          true,
		"create materialized view db1.mv to inner uuid 'u' as select 1":                                           true,
		"CREATE MATERIALIZED VIEW db1.mv TO /* c */ INNER -- c\n UUID 'u' AS SELECT 1":                            true,
		"CREATE MATERIALIZED VIEW db1.mv TO INNER ENGINE = Memory AS SELECT 1 AS a":                               true,
		"CREATE MATERIALIZED VIEW db1.mv REFRESH EVERY 1 HOUR APPEND TO INNER UUID 'u' AS SELECT 1":               true,
		"CREATE WINDOW VIEW db1.wv INNER ENGINE = Memory AS SELECT 1":                                             true,
		"CREATE TABLE db1.ts ENGINE = TimeSeries DATA INNER UUID 'u' TAGS ENGINE = Memory":                        true,
		"CREATE MATERIALIZED VIEW db1.mv ENGINE = Memory AS SELECT 1 AS a":                                        false,
		"CREATE MATERIALIZED VIEW db1.mv TO INNER AS SELECT 1 AS a":                                               false,
		"CREATE MATERIALIZED VIEW db1.mv TO `INNER` ENGINE = Memory AS SELECT 1 AS a":                             false,
		"CREATE MATERIALIZED VIEW db1.mv TO db1.INNER AS SELECT 1 AS a":                                           false,
		"CREATE MATERIALIZED VIEW db1.mv TO db1.o AS SELECT * FROM db1.a INNER JOIN db1.b USING (uuid)":           false,
		"CREATE TABLE db1.n (inner UInt8, uuid UUID) ENGINE = MergeTree ORDER BY (inner, uuid)":                   false,
		"CREATE TABLE db1.n ENGINE = MergeTree ORDER BY a AS SELECT * FROM db1.a INNER JOIN db1.b ON 1":           false,
		"CREATE TABLE db1.n ENGINE = MergeTree ORDER BY a COMMENT 'INNER UUID' AS SELECT 1 AS a":                  false,
		"CREATE MATERIALIZED VIEW db1.mv TO db1.o AS WITH x AS (SELECT 1) SELECT * FROM x INNER JOIN x AS y ON 1": false,
	} {
		if got := CreateHeaderHasInnerStorage(e, sql); got != want {
			t.Errorf("CreateHeaderHasInnerStorage(%q) = %v, want %v", sql, got, want)
		}
	}
}

// TestViewColumnListRawTexts pins that the opaque column-list items of a
// CREATE VIEW are returned as their source text, paired with the parsed items
// one to one, and that a list the scan cannot pair fails closed.
func TestViewColumnListRawTexts(t *testing.T) {
	e := newTestEngine(t)
	for _, c := range []struct {
		sql     string
		want    []string
		wantErr bool
	}{
		{sql: "CREATE MATERIALIZED VIEW db1.mv (a UInt8, INDEX i a IN phys.x TYPE minmax) ENGINE = MergeTree ORDER BY a AS SELECT 1 AS a",
			want: []string{"INDEX i a IN phys.x TYPE minmax"}},
		{sql: "CREATE MATERIALIZED VIEW db1.mv (a UInt8, b UInt8 DEFAULT 1, PROJECTION p (SELECT a, b ORDER BY a), INDEX i (a, b) TYPE set(0), PRIMARY KEY a) ENGINE = MergeTree AS SELECT 1 AS a",
			want: []string{"PROJECTION p (SELECT a, b ORDER BY a)", "INDEX i (a, b) TYPE set(0)", "PRIMARY KEY a"}},
		{sql: "CREATE MATERIALIZED VIEW IF NOT EXISTS db1.mv ON CLUSTER c TO db1.o (a UInt8, /* c, d */ INDEX i toString(a) TYPE bloom_filter) AS SELECT 1 AS a",
			want: []string{"INDEX i toString(a) TYPE bloom_filter"}},
		{sql: "CREATE OR REPLACE VIEW db1.v (a UInt8, INDEX i a TYPE minmax) AS SELECT 1 AS a", want: []string{"INDEX i a TYPE minmax"}},
		// No raw item: nothing to return, and no tokenizing.
		{sql: "CREATE VIEW db1.v (a UInt8 DEFAULT a IN phys.x) AS SELECT 1 AS a"},
		{sql: "CREATE VIEW db1.v AS SELECT 1 AS a"},
		{sql: "CREATE TABLE db1.n (a UInt8, INDEX i a IN phys.x TYPE minmax) ENGINE = Memory"},
		// A view or TO target named like a clause keyword is a name.
		{sql: "CREATE VIEW engine (a UInt8, INDEX i a TYPE minmax) AS SELECT 1 AS a", want: []string{"INDEX i a TYPE minmax"}},
		{sql: "CREATE MATERIALIZED VIEW IF NOT EXISTS as TO engine (a UInt8, INDEX i a TYPE minmax) AS SELECT 1 AS a", want: []string{"INDEX i a TYPE minmax"}},
	} {
		ast, err := e.ParseOne(c.sql)
		if err != nil {
			t.Fatalf("%s: parse: %v", c.sql, err)
		}
		got, err := ViewColumnListRawTexts(e, ast, c.sql)
		if (err != nil) != c.wantErr {
			t.Fatalf("ViewColumnListRawTexts(%s) err = %v, wantErr %v", c.sql, err, c.wantErr)
		}
		if strings.Join(got, "|") != strings.Join(c.want, "|") {
			t.Errorf("ViewColumnListRawTexts(%s) = %q, want %q", c.sql, got, c.want)
		}
	}
}

// TestViewColumnListRawTextsFailsClosed pins that a column list the token
// scan cannot pair with the parsed items is an error, never a guess.
func TestViewColumnListRawTextsFailsClosed(t *testing.T) {
	e := newTestEngine(t)
	ast, err := e.ParseOne("CREATE VIEW db1.v (a UInt8, INDEX i a TYPE minmax) AS SELECT 1 AS a")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	for _, sql := range []string{
		"CREATE VIEW db1.v (a UInt8, b UInt8, INDEX i a TYPE minmax) AS SELECT 1 AS a", // one item more
		"CREATE VIEW db1.v AS SELECT (a, b)",                                           // no list before AS
		"CREATE VIEW db1.v (a UInt8, INDEX i a TYPE minmax",                            // unterminated
		"CREATE VIEW db1.v (a UInt8, , INDEX i a TYPE minmax) AS SELECT 1 AS a",        // empty item
	} {
		if got, err := ViewColumnListRawTexts(e, ast, sql); err == nil {
			t.Errorf("ViewColumnListRawTexts(%q) = %q, want an error", sql, got)
		}
	}
}

func TestExpressionPositionHasReadsRefusesEmbeddedStatements(t *testing.T) {
	e := newTestEngine(t)
	for _, sql := range []string{
		"CREATE TABLE db1.n (d Date, n UInt8) ENGINE = MergeTree(d, (EXPLAIN SELECT 1 FROM phys.x), 8192)",
		"CREATE TABLE db1.n (n UInt8) ENGINE = MergeTree ORDER BY n PARTITION BY (EXPLAIN AST SELECT 1)",
		"CREATE TABLE db1.n (n UInt8 DEFAULT (EXPLAIN SELECT 1)) ENGINE = Memory",
		"ALTER TABLE db1.o ADD COLUMN c UInt8 DEFAULT (EXPLAIN SELECT 1)",
	} {
		ast, err := e.ParseOne(sql)
		if err != nil {
			t.Fatalf("%s: parse: %v", sql, err)
		}
		if _, err := ExpressionPositionHasReads(ast); err == nil {
			t.Errorf("ExpressionPositionHasReads(%s): want an embedded-statement error", sql)
		}
	}
}

func TestDeclaredTypeTexts(t *testing.T) {
	e := newTestEngine(t)
	for sql, want := range map[string][]string{
		"CREATE TABLE db1.n (n FixedString((SELECT 1 FROM db1.o))) ENGINE = Memory": {"FIXEDSTRING((SELECT 1 FROM db1.o))"},
		"CREATE TABLE db1.n (n UInt8 CODEC(ZSTD(3))) ENGINE = Memory":               {"ZSTD(3)"},
		"ALTER TABLE db1.o ADD COLUMN c Enum8('a' = 1)":                             {"Enum8('a' = 1)"},
		"CREATE TABLE db1.n (n UInt8) ENGINE = Memory":                              nil,
	} {
		ast, err := e.ParseOne(sql)
		if err != nil {
			t.Fatalf("%s: parse: %v", sql, err)
		}
		got, err := DeclaredTypeTexts(ast)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("DeclaredTypeTexts(%s) = %q, want %q", sql, got, want)
		}
	}
}

// `(TABLE …)` reads a whole table and `(EXPLAIN …)` runs viewExplain, neither
// with a SELECT keyword (F-47cde5eb25, X-b5a3ae44e1); a SELECT inside an opaque
// INSERT's VALUES rows is a query the rewrite never reaches.
func TestOpaqueScannersRefuseTableAndExplainSubqueries(t *testing.T) {
	e := newTestEngine(t)
	for _, text := range []string{
		"UPDATE a = (TABLE other_db.secret) WHERE 1",
		"UPDATE a = ( /* c */ table secret) WHERE 1",
		"DELETE WHERE a = (EXPLAIN AST SELECT 1)",
	} {
		if !OpaqueTextIsUngoverned(e, text) {
			t.Errorf("OpaqueTextIsUngoverned(%q) = false", text)
		}
	}
	for _, text := range []string{
		"SETTINGS max_threads = 1 VALUES ((TABLE secret_tbl))",
		"SETTINGS max_threads = 1 SELECT (EXPLAIN PLAN SELECT 1)",
		"SETTINGS max_threads = 1 VALUES ((SELECT 1))",
	} {
		if !OpaqueInsertQueryIsUngoverned(e, text) {
			t.Errorf("OpaqueInsertQueryIsUngoverned(%q) = false", text)
		}
	}
	for _, text := range []string{"SETTINGS max_threads = 1 VALUES (1), ('(TABLE x)')", "SETTINGS max_threads = 1 SELECT 1, `table`"} {
		if OpaqueInsertQueryIsUngoverned(e, text) {
			t.Errorf("OpaqueInsertQueryIsUngoverned(%q) = true", text)
		}
	}
	for _, sql := range []string{
		"SHOW COLUMNS FROM db1.o WHERE name = (TABLE secret_tbl)",
		"SHOW DICTIONARIES FROM db1 WHERE name = (EXPLAIN AST SHOW TABLES)",
	} {
		info, err := ParseDBLevel(e, sql)
		if err != nil {
			t.Fatal(err)
		}
		if !ShowBodyIsUngoverned(e, info, sql) {
			t.Errorf("ShowBodyIsUngoverned(%q) = false", sql)
		}
	}
}

func TestOpaqueParenTableForms(t *testing.T) {
	e := newTestEngine(t)
	for text, want := range map[string]bool{
		"UPDATE a = (TABLE secret) WHERE 1":                  true,
		"UPDATE a = (TABLE db.secret) WHERE 1":               true,
		"UPDATE a = (TABLE `db2.x`) WHERE 1":                 true,
		"UPDATE a = (TABLE in) WHERE 1":                      true,
		"UPDATE a = (TABLE not.x) WHERE 1":                   true,
		"UPDATE a = (TABLE order) WHERE 1":                   true,
		"UPDATE a = (table IN (1, 2)) WHERE 1":               false,
		"UPDATE a = (table NOT IN (1, 2)) WHERE 1":           false,
		"UPDATE a = (table) WHERE 1":                         false,
		"UPDATE a = (table = 1) WHERE 1":                     false,
		"UPDATE a = (`table` AS x) WHERE 1":                  false,
		"UPDATE a = ('(TABLE x)') WHERE 1":                   false,
		"UPDATE a = (EXPLAIN AST SELECT 1) WHERE 1":          true,
		"UPDATE a = (TABLE 2024_secrets) WHERE 1":            true,
		"UPDATE a = (TABLE 1db.secret) WHERE 1":              true,
		"UPDATE a = (TABLE mod FINAL) WHERE 1":               true,
		"UPDATE a = (TABLE in SETTINGS max_threads = 1)":     true,
		"UPDATE a = (/*+ c */ TABLE secret) WHERE 1":         true,
		"UPDATE a = (/*+ c */ EXPLAIN AST SELECT 1) WHERE 1": true,
		"MODIFY QUERY TABLE secret":                          true,
		"MODIFY QUERY SELECT 1":                              true,
		"UPDATE a = (table mod 2) WHERE 1":                   false,
		"UPDATE a = (table IN NULL) WHERE 1":                 false,
		"UPDATE a = (table NOT IN (1)) WHERE 1":              false,
		"UPDATE a = (TABLE `in`) WHERE 1":                    true,
		"UPDATE a = (table `in`(42, (1, 2))) WHERE 1":        false,
		// Cursor Bugbot on 02d34c4: IS predicates over a column named `table`.
		"UPDATE a = (table IS DISTINCT FROM 1) WHERE 1":              false,
		"UPDATE a = (table is distinct from b) WHERE 1":              false,
		"UPDATE a = (table IS NOT DISTINCT FROM 1) WHERE 1":          false,
		"UPDATE a = (table IS UNKNOWN) WHERE 1":                      false,
		"UPDATE a = (table IS NOT UNKNOWN) WHERE 1":                  false,
		"UPDATE a = (TABLE is FINAL) WHERE 1":                        true,
		"UPDATE a = (TABLE is DISTINCT) WHERE 1":                     true,
		"UPDATE a = (table IS DISTINCT FROM (TABLE secret)) WHERE 1": true,
		"UPDATE a = (TABLE `is` UNKNOWN) WHERE 1":                    true,
		"UPDATE a = (TABLE is DISTINCT `FROM` 1) WHERE 1":            true,
		// ClickHouse has no RLIKE operator: the column reading is a syntax
		// error, so the word stays the table name's neighbour and is refused.
		"UPDATE a = (table RLIKE 'x') WHERE 1": true,
	} {
		if got := OpaqueTextIsUngoverned(e, text); got != want {
			t.Errorf("OpaqueTextIsUngoverned(%q) = %v, want %v", text, got, want)
		}
	}
}

// A bare TABLE query, EXPLAIN or set operation in opaque INSERT text reads a
// table the rewrite never reaches (review round 2 of F-47cde5eb25).
func TestOpaqueInsertQueryRefusesBareTableQueries(t *testing.T) {
	e := newTestEngine(t)
	for text, want := range map[string]bool{
		"SETTINGS max_threads = 1 TABLE `db2.secrets`":                      true,
		"SETTINGS max_threads = 1 SELECT 1 WHERE 0 UNION ALL TABLE secrets": true,
		"SETTINGS max_threads = 1 SELECT 1 INTERSECT SELECT 1":              true,
		"SETTINGS max_threads = 1 EXPLAIN AST SELECT 1":                     true,
		"SETTINGS max_threads = 1 VALUES ((TABLE 2024_secrets))":            true,
		"SETTINGS max_threads = 1 VALUES (table IN (1, 2))":                 false,
		"SETTINGS max_threads = 1 VALUES (1), (2)":                          false,
		"SETTINGS max_threads = 1 SELECT 1":                                 false,
	} {
		if got := OpaqueInsertQueryIsUngoverned(e, text); got != want {
			t.Errorf("OpaqueInsertQueryIsUngoverned(%q) = %v, want %v", text, got, want)
		}
	}
}

// ClickHouse reads `/*+ … */` as a block comment, which nests; Polyglot's HINT
// ends at the first `*/`. tokenizeRaw refuses every HINT, so no scanner reads
// a token stream that has fallen out of step with ClickHouse's.
func TestTokenizeRawRefusesHintComments(t *testing.T) {
	e := newTestEngine(t)
	for _, sql := range []string{
		"a = phys /*+ x */ . secret",
		"a = /*+ /* */ '*/ (SELECT 1) --'",
		"a = /*+/*/ '*/ (SELECT 1) --'",
		"SELECT /*+ x */ 1",
	} {
		if _, err := tokenizeRaw(e, sql); err == nil {
			t.Errorf("tokenizeRaw(%q) accepted a HINT", sql)
		}
	}
	for _, sql := range []string{"SELECT /* x */ 1", "SELECT /* /* */ */ 1", "SELECT '/*+ x */'"} {
		if _, err := tokenizeRaw(e, sql); err != nil {
			t.Errorf("tokenizeRaw(%q): %v", sql, err)
		}
	}
	if _, ok := OpaqueTextDatabases(e, "UPDATE a = 1 WHERE phys /*+ x */ . secret = 1"); ok {
		t.Fatal("OpaqueTextDatabases read past a HINT")
	}
	if !OpaqueTextIsUngoverned(e, "UPDATE a = /*+ /* */ '*/ (SELECT 1) --'") {
		t.Fatal("OpaqueTextIsUngoverned admitted a HINT")
	}
}

// The projection exemption (a projection's SELECT reads only its own table)
// belongs to a projection definition: `ADD PROJECTION [IF NOT EXISTS] name (`
// or a view column-list `PROJECTION name (`. A segment that merely starts
// with the word — an ALTER … UPDATE assignment to a column named projection —
// is ordinary text whose SELECT is a subquery, and a projection body admits
// no set operation, EXPLAIN or TABLE query, which read another table without
// a FROM.
func TestOpaqueProjectionExemptionIsForProjectionDefinitionsOnly(t *testing.T) {
	e := newTestEngine(t)
	for text, want := range map[string]bool{
		// A column named projection in an UPDATE assignment list.
		"ALTER TABLE db1.t UPDATE a = 1, projection = toString((SELECT '' WHERE 0 UNION ALL TABLE system.databases LIMIT 1)) WHERE 1": true,
		"ALTER TABLE db1.t UPDATE a = 1, projection = toString((SELECT '' WHERE 0 UNION ALL TABLE `other.secrets` LIMIT 1)) WHERE 1":  true,
		"ALTER TABLE db1.t UPDATE a = 1, `projection` = (SELECT 1 INTERSECT TABLE x) WHERE 1":                                         true,
		"ALTER TABLE db1.t UPDATE a = 1, \"projection\" = (SELECT 1 EXCEPT TABLE x) WHERE 1":                                          true,
		"ALTER TABLE db1.t UPDATE a = 1, PROJECTION = (SELECT 1) WHERE 1":                                                             true,
		"ALTER TABLE db1.t UPDATE a = 1,\n\tprojection/* c */=\n(SELECT 1) WHERE 1":                                                   true,
		"ALTER TABLE db1.t UPDATE a = 1, projection = (SELECT max(b)) WHERE 1":                                                        true,
		"ALTER TABLE db1.t UPDATE projection = 1, a = (SELECT 1) WHERE 1":                                                             true,
		"ALTER TABLE db1.t UPDATE a = 1, projection = 2 WHERE 1":                                                                      false,
		"ALTER TABLE db1.t UPDATE a = 1, `projection` = b + 1 WHERE 1":                                                                false,
		// A quoted word is a name, never the clause keyword.
		"`PROJECTION` p (SELECT a ORDER BY b)":     true,
		"`ADD` PROJECTION p (SELECT a ORDER BY b)": true,
		"ADD `PROJECTION` p (SELECT a ORDER BY b)": true,
		// Real definitions keep the exemption …
		"ADD PROJECTION p (SELECT a ORDER BY b)":                               false,
		"ADD PROJECTION IF NOT EXISTS p (SELECT a, count() GROUP BY a)":        false,
		"add\tprojection\n`p` /* c */ (SELECT a ORDER BY b)":                   false,
		"PROJECTION p (SELECT a, b ORDER BY a)":                                false,
		"DELETE WHERE 1, ADD PROJECTION IF NOT EXISTS p (SELECT a ORDER BY b)": false,
		// … but their body reads no other table.
		"ADD PROJECTION p (SELECT a UNION ALL TABLE system.databases)":    true,
		"ADD PROJECTION p (SELECT a UNION ALL TABLE `other.secrets`)":     true,
		"ADD PROJECTION p (SELECT a UNION DISTINCT TABLE x)":              true,
		"ADD PROJECTION p (SELECT a INTERSECT TABLE x)":                   true,
		"ADD PROJECTION p (SELECT a EXCEPT TABLE x)":                      true,
		"ADD PROJECTION p (SELECT a\nUNION\tALL/* c */TABLE x)":           true,
		"ADD PROJECTION p (SELECT a UNION ALL SELECT b)":                  true,
		"ADD PROJECTION p (SELECT a ORDER BY (EXPLAIN SELECT 1))":         true,
		"ADD PROJECTION p (SELECT a ORDER BY toString(EXPLAIN SELECT 1))": true,
		"PROJECTION p (SELECT a UNION ALL TABLE system.databases)":        true,
		"PROJECTION p (SELECT a EXCEPT TABLE x)":                          true,
		"ADD PROJECTION IF NOT EXISTS p (SELECT a INTERSECT TABLE db1.x)": true,
		// Outside a projection, a TABLE query continuing a set operation.
		"DELETE WHERE a = (TABLE x UNION ALL TABLE y)":  true,
		"DELETE WHERE a = 1 UNION ALL TABLE db1.x":      true,
		"DELETE WHERE a = 1 EXCEPT TABLE x":             true,
		"DELETE WHERE a = 1 INTERSECT DISTINCT TABLE x": true,
		// A column named table, all or union is still a column.
		"DELETE WHERE all = table":       false,
		"UPDATE table = 1 WHERE 1":       false,
		"DELETE WHERE `union` = 1":       false,
		"MOVE PARTITION ALL TO DISK 'd'": false,
	} {
		if got := OpaqueTextIsUngoverned(e, text); got != want {
			t.Errorf("OpaqueTextIsUngoverned(%q) = %v, want %v", text, got, want)
		}
	}
}

// A query in opaque text does not need a SELECT keyword: `(FROM t …)` is one
// (ClickHouse 26.4 and later), a set operation continues one, and WITH starts
// one unless it is FREEZE's own `WITH NAME '<string>'` clause.
func TestOpaqueTextRefusesSelectLessQueries(t *testing.T) {
	e := newTestEngine(t)
	for text, want := range map[string]bool{
		"DELETE WHERE a = (FROM db1.x LIMIT 1)":                                 true,
		"DELETE WHERE a = (FROM x)":                                             true,
		"DELETE WHERE a = toString((from\n/* c */ `db2.x` WHERE 1))":            true,
		"MODIFY COLUMN s String DEFAULT toString((FROM x LIMIT 1))":             true,
		"MODIFY TTL d + toIntervalDay((FROM x LIMIT 1))":                        true,
		"ADD PROJECTION p (SELECT a ORDER BY (FROM x LIMIT 1))":                 true,
		"DELETE WHERE a = (TABLE x UNION ALL FROM y)":                           true,
		"DELETE WHERE a = 1 UNION ALL FROM y":                                   true,
		"DELETE WHERE a = 1 UNION DISTINCT FROM y":                              true,
		"DELETE WHERE a = 1 INTERSECT FROM y":                                   true,
		"DELETE WHERE a = 1 except from y":                                      true,
		"DELETE WHERE a = 1 UNION ALL (FROM y)":                                 true,
		"MODIFY COLUMN s String DEFAULT toString((WITH name AS x TABLE y))":     true,
		"MODIFY COLUMN s String DEFAULT toString((WITH NAME 'x' AS y TABLE z))": true,
		"UPDATE s = (WITH `name` AS x TABLE y) WHERE 1":                         true,
		"FREEZE WITH NAME x":                                                    true,
		"FREEZE WITH `NAME` 'x'":                                                true,
		"FREEZE WITH NAME 'x'":                                                  false,
		"FREEZE PARTITION tuple() WITH NAME 'x'":                                false,
		"DELETE WHERE 1, FREEZE WITH NAME 'x'":                                  false,
		"DELETE WHERE a IS DISTINCT FROM 1":                                     false,
		"DELETE WHERE a IS NOT DISTINCT FROM b":                                 false,
		"DELETE WHERE substring(s FROM 2) = 'x'":                                false,
		"DELETE WHERE trim(BOTH ' ' FROM s) = 'x'":                              false,
		"DELETE WHERE extract(YEAR FROM d) = 2020":                              false,
		"DELETE WHERE `from` = 1 AND (`from`) = 2":                              false,
		"DELETE WHERE `union` = 1 AND \"except\" = 2":                           false,
		"MODIFY COMMENT '(from x) union all from y'":                            false,
	} {
		if got := OpaqueTextIsUngoverned(e, text); got != want {
			t.Errorf("OpaqueTextIsUngoverned(%q) = %v, want %v", text, got, want)
		}
	}
}

// A heredoc `$$…$$` is a string literal: its text is data, not a keyword, an
// IN operand made of heredocs is literal-only, and FREEZE's WITH NAME takes
// one like any string.
func TestOpaqueTextReadsHeredocsAsStrings(t *testing.T) {
	e := newTestEngine(t)
	for text, want := range map[string]bool{
		"UPDATE s = $$union$$ WHERE 1":                   false,
		"UPDATE s = ($$from$$) WHERE 1":                  false,
		"UPDATE s = $t$ SELECT * FROM x $t$ WHERE 1":     false,
		"DELETE WHERE s IN ($$a$$, $$b$$)":               false,
		"DELETE WHERE s IN ($$a$$, 'b', 1)":              false,
		"FREEZE WITH NAME $$x$$":                         false,
		"MODIFY COMMENT $$with select from explain$$":    false,
		"UPDATE s = $$a$$ WHERE 1 UNION ALL TABLE x":     true,
		"UPDATE s = (SELECT $$a$$) WHERE 1":              true,
		"DELETE WHERE s IN ($$a$$, b)":                   true,
		"UPDATE s = ($$a$$ || (FROM x LIMIT 1)) WHERE 1": true,
	} {
		if got := OpaqueTextIsUngoverned(e, text); got != want {
			t.Errorf("OpaqueTextIsUngoverned(%q) = %v, want %v", text, got, want)
		}
	}
}
