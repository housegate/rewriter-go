package rewriter

import (
	"strings"
	"testing"

	"github.com/housegate/rewriter-proto/gen/pb"
)

// Regressions from an independent review of the 2026-12-11 audit fixes. Each
// statement would otherwise reach ClickHouse with a table read no rewrite
// decided, so each must be refused (or, where noted, rewritten into the
// caller's own namespace). The refusal echoes the input.
func TestReviewRound2_RefusedOrRewritten(t *testing.T) {
	e := newEngine(t)
	type c struct {
		name string
		sql  string
		// unrewritten is a fragment that must not survive in a Success
		// answer: the operand or target the rewrite failed to decide.
		unrewritten string
	}
	const xc = " FROM (SELECT 1 AS secret) AS other_phys CROSS JOIN (SELECT 'guess' AS x) WHERE x IN c"
	cases := []c{
		// 1. A nested `expr AS c` shadows an enclosing WITH binding of c.
		{"1 paren alias", "WITH 1 AS c SELECT (other_phys.secret AS c), x" + xc, "x IN c"},
		{"1 call alias", "WITH 1 AS c SELECT identity(other_phys.secret AS c), x" + xc, "x IN c"},
		{"1 array alias", "WITH 1 AS c SELECT [other_phys.secret AS c], x" + xc, "x IN c"},
		{"1 where alias", "WITH 1 AS c SELECT x FROM (SELECT 1 AS secret) AS other_phys CROSS JOIN (SELECT 'guess' AS x) WHERE isNotNull(other_phys.secret AS c) AND x IN c", "x IN c"},
		{"1 with value alias", "WITH 1 AS c, identity(other_phys.secret AS c) AS d SELECT x" + xc, "x IN c"},
		{"1 cte shadowed", "WITH c AS (SELECT 1) SELECT identity(other_phys.secret AS c), x" + xc, "x IN c"},
		// 2. In a stored view a projection alias binds nothing and shadows a
		// WITH literal of its name.
		{"2 stored view", "CREATE VIEW db1.v AS WITH 1 AS `db2.my-t` SELECT a, toUInt64(1) AS `db2.my-t` FROM db1.o WHERE a IN `db2.my-t`", `a IN "db2.my-t"`},
		// 6. A bare TABLE query in a UNION arm of opaque INSERT text, and
		// MODIFY QUERY TABLE.
		{"6 insert union table", "INSERT INTO db1.o (a) SETTINGS max_threads = 1 SELECT 1 WHERE 0 UNION ALL TABLE `db2.secrets`", "`db2.secrets`"},
		{"6 insert table", "INSERT INTO db1.o (a) SETTINGS max_threads = 1 TABLE `db2.secrets`", "`db2.secrets`"},
		{"6 modify query table", "ALTER TABLE db1.mv MODIFY QUERY TABLE `db2.secrets`", `"db2.secrets"`},
		// 7. `/*+ … */` is a comment to ClickHouse, a HINT token to Polyglot.
		{"7 hint before TABLE", "ALTER TABLE db1.o UPDATE a = (/*+ x */ TABLE `db2.secrets`) WHERE 1", "`db2.secrets`"},
		{"7 hint before EXPLAIN", "ALTER TABLE db1.o UPDATE a = (/*+ x */ EXPLAIN AST SHOW TABLES) WHERE 1", "EXPLAIN"},
		{"7 hint inside qualifier", "ALTER TABLE db1.o UPDATE a = 1 WHERE phys /*+ x */ . secret = 1", "phys /*+ x */ . secret"},
		{"7 hint inside SI qualifier", "ALTER TABLE db1.o UPDATE a = 1 WHERE hg_safe /*+ x */ . order = 1", "hg_safe /*+ x */ . order"},
		// 8. Leading-digit names and operator-named tables after `(TABLE`.
		{"8 leading digit", "INSERT INTO db1.o (a) SETTINGS max_threads = 1 VALUES ((TABLE 2024_secrets))", "2024_secrets"},
		{"8 operator name FINAL", "ALTER TABLE db1.o UPDATE a = (TABLE mod FINAL) WHERE 1", "TABLE mod"},
		{"8 operator name SETTINGS", "ALTER TABLE db1.o UPDATE a = (TABLE in SETTINGS max_threads = 1) WHERE 1", "TABLE in"},
		// 9. A flattened `t.{p:Identifier}` column binds any column, _database
		// included, at execution time.
		{"9 flattened identifier column", "SELECT t.{p:Identifier} FROM db1.o AS t", "{p: Identifier}"},
		// 10. A tagged heredoc argument names a protected database.
		{"10 tagged heredoc", "DESCRIBE TABLE url($t$phys.secret$t$, 'CSV')", "phys.secret"},
		// 11. ALTER TABLE IF EXISTS: IF is not the target.
		{"11 if exists foreign", "ALTER TABLE IF EXISTS default.order UPDATE a = 1 WHERE 1", "default.order"},
	}
	for _, tc := range cases {
		for _, si := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{false: "/si off", true: "/si v2"}[si], func(t *testing.T) {
				resp, err := doRewrite(e, tc.sql, tablerefOpts(si))
				if err != nil {
					t.Fatalf("doRewrite: %v", err)
				}
				if resp.GetCode() != pb.RewriteCode_Success {
					if resp.GetSqlAfterRewrite() != tc.sql {
						t.Fatalf("refusal did not echo the input: %s", resp.GetSqlAfterRewrite())
					}
					return
				}
				if strings.Contains(resp.GetSqlAfterRewrite(), tc.unrewritten) {
					t.Fatalf("forwarded %q undecided: %s", tc.unrewritten, resp.GetSqlAfterRewrite())
				}
			})
		}
	}
}

// ALTER TABLE IF EXISTS keeps its real target (11).
func TestReviewRound2_AlterIfExistsTarget(t *testing.T) {
	runTablerefCases(t, []tablerefCase{
		{name: "if exists own table", sql: "ALTER TABLE IF EXISTS db1.o UPDATE a = 1 WHERE 1",
			wantCode: pb.RewriteCode_Success, wantSQL: "ALTER TABLE IF EXISTS phys.`db1.o` UPDATE a = 1 WHERE 1",
			wantAcc: []string{"db1.o"}},
		{name: "plain own table", sql: "ALTER TABLE db1.o UPDATE a = 1 WHERE 1",
			wantCode: pb.RewriteCode_Success, wantSQL: "ALTER TABLE phys.`db1.o` UPDATE a = 1 WHERE 1",
			wantAcc: []string{"db1.o"}},
	})
}
