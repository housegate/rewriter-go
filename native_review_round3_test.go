package rewriter

import (
	"strings"
	"testing"

	"github.com/housegate/rewriter-proto/gen/pb"
)

// Regressions from the third review of the 2026-12-11 audit fixes.
func TestReviewRound3_RefusedOrRewritten(t *testing.T) {
	e := newEngine(t)
	const hidden = "(SELECT secret FROM phys.other_t LIMIT 1)"
	const xs = " FROM (SELECT 1 AS secret) AS other_phys CROSS JOIN (SELECT 'guess' AS x)"
	cases := []struct{ name, sql, unrewritten string }{
		// 1. ClickHouse nests `/* … */` inside `/*+ …`; Polyglot's HINT ends
		// at the first `*/`, so what it reads as a string ClickHouse runs.
		{"1 nested in hint, alter", "ALTER TABLE db1.o UPDATE a = /*+ /* */ '*/ " + hidden + " --'\nWHERE 1", hidden},
		{"1 shared star, alter", "ALTER TABLE db1.o UPDATE a = /*+/*/ '*/ " + hidden + " --'\nWHERE 1", hidden},
		{"1 nested in hint, show", "SHOW TABLES FROM db1 WHERE name = /*+ /* */ '*/ " + hidden + " --'", hidden},
		{"1 nested in hint, show columns", "SHOW COLUMNS FROM db1.o WHERE name = /*+ /* */ '*/ " + hidden + " --'", hidden},
		{"1 nested in hint, select", "SELECT /*+ /* */ '*/ " + hidden + " --'\nFROM db1.o", hidden},
		{"1 nested in hint, insert", "INSERT INTO db1.o (a) SETTINGS max_threads = 1 SELECT /*+ /* */ '*/ " + hidden + " --'\n", hidden},
		// 2. A nested alias in a WITH value, a later WITH item, a set
		// operation's WITH and an inner SELECT's own WITH.
		{"2 with on union", "WITH 1 AS c, identity(other_phys.secret AS c) AS d SELECT x" + xs + " WHERE x IN c UNION ALL SELECT 'x'", "x IN c"},
		{"2 later with item", "WITH 1 AS c, identity(other_phys.secret AS c) AS d, (x IN c) AS e SELECT e" + xs, "x IN c"},
		{"2 inner select shadows its own with", "WITH 1 AS c SELECT * FROM (WITH (x IN c) AS e SELECT other_phys.secret AS c, e" + xs + ")", "x IN c"},
		{"2 union arm shadows the set with", "WITH 1 AS c SELECT x" + xs + " WHERE x IN c UNION ALL SELECT other_phys.secret AS c" + xs, "x IN c"},
	}
	for _, tc := range cases {
		for _, si := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{false: "/si off", true: "/si v2"}[si], func(t *testing.T) {
				resp, err := doRewrite(e, tc.sql, tablerefOpts(si))
				if err != nil {
					t.Fatalf("doRewrite: %v", err)
				}
				if resp.GetCode() != pb.RewriteCode_Success {
					return
				}
				if strings.Contains(resp.GetSqlAfterRewrite(), tc.unrewritten) {
					t.Fatalf("forwarded %q undecided: %s", tc.unrewritten, resp.GetSqlAfterRewrite())
				}
			})
		}
	}
}

// 3. IF EXISTS is not the target of a refused DETACH / OPTIMIZE either: the
// refusal reports the real table.
func TestReviewRound3_BareRejectIfExistsTarget(t *testing.T) {
	runTablerefCases(t, []tablerefCase{
		{name: "detach if exists", sql: "DETACH TABLE IF EXISTS db1.o",
			wantCode: pb.RewriteCode_UnsupportedStatement, wantAcc: []string{"db1.o"}},
		{name: "optimize if exists", sql: "OPTIMIZE TABLE IF EXISTS db1.o",
			wantCode: pb.RewriteCode_UnsupportedStatement, wantAcc: []string{"db1.o"}},
	})
}

// A HINT hides a query from every entry point that judges the text, the
// static-mode metadata refusal included: such a request is refused, never
// forwarded with the query inside (review round 3).
func TestReviewRound3_HintIsRefusedUnderMetadataRefusal(t *testing.T) {
	svc := metadataService(t)
	for _, sql := range []string{
		"SELECT /*+ /* */ '*/ (SELECT query FROM system.query_log LIMIT 1) --'\nFROM Transfer",
		"SELECT * FROM Transfer WHERE /*+/*/ '*/ (SELECT 1 FROM system.tables) --'\n = 1",
	} {
		resp := rewriteReq(t, svc, sentioRequest(sql, true))
		if resp.GetCode() == pb.RewriteCode_Success && strings.Contains(resp.GetSqlAfterRewrite(), "/*") {
			t.Fatalf("%q forwarded with the comment: %s", sql, resp.GetSqlAfterRewrite())
		}
	}
}
