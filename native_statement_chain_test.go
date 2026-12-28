package rewriter

import (
	"strings"
	"testing"

	"github.com/housegate/rewriter-go/internal/engine"
	"github.com/housegate/rewriter-proto/gen/pb"
)

func chainModes() map[string][]*pb.RewriteOption {
	return map[string][]*pb.RewriteOption{
		"no options": nil,
		"static":     {tableRewriteStatic()},
		"dynamic": {tableRewriteDynamic(&pb.RewriteTableDynamicArgs{
			DatabaseMap: map[string]string{"db1": "phys1"}, Delim: "_",
			KnownPhysicalDatabases:           []string{"db2"},
			UpstreamLogicalDatabaseInContext: "db1",
		})},
		"storage integrity": {tableRewriteDynamic(&pb.RewriteTableDynamicArgs{
			DatabaseMap: map[string]string{"db1": "phys1"}, Delim: "_",
			KnownPhysicalDatabases:           []string{"db2"},
			UpstreamLogicalDatabaseInContext: "db1",
			StorageIntegrity: &pb.StorageIntegrityArgs{
				ContractVersion: pb.StorageIntegrityContractVersion_STORAGE_INTEGRITY_CONTRACT_V2,
			},
		})},
	}
}

// `<statement> PARALLEL WITH <statement>` runs both statements, and no handler
// reads the second one, so it is refused in every mode whatever the first
// statement is.
func TestStatementChainIsRefused(t *testing.T) {
	svc := metadataService(t)
	const second = " PARALLEL WITH DROP TABLE other.victim"
	for mode, opts := range chainModes() {
		for _, first := range []string{
			"SHOW ENGINES", "SHOW FUNCTIONS", "SHOW SETTINGS", "SHOW COLUMNS FROM db1.t", "SHOW CREATE TABLE db1.t",
			"DESCRIBE numbers(1)", "DESCRIBE TABLE db1.t", "DESCRIBE system.one", "EXISTS TABLE db1.t",
			"USE db1", "USE db2",
			"RENAME TABLE db1.a TO db1.b", "RENAME TABLE db1.a TO db1.b SETTINGS max_threads = 1",
			"EXCHANGE TABLES db1.a AND db1.b SETTINGS max_threads = 1",
			"ALTER TABLE db1.t UPDATE a = 1 WHERE 1", "ALTER TABLE db1.t DELETE WHERE a = 1",
			"ALTER TABLE db1.t MODIFY SETTING index_granularity = 1", "ALTER TABLE db1.t FREEZE",
			"CREATE TABLE db1.t (a UInt8) ENGINE = Memory", "CREATE TABLE db1.t ENGINE = Memory AS SELECT 1 AS a",
			"CREATE VIEW db1.v AS SELECT 1", "DROP TABLE db1.t", "TRUNCATE TABLE db1.t",
			"INSERT INTO db1.t SELECT 1", "INSERT INTO db1.t VALUES (1)", "SELECT 1", "SELECT * FROM db1.t",
			"SET max_threads = 1", "GRANT SELECT ON db1.t TO u",
			"INSERT INTO parallel WITH 1 AS x SELECT x", "INSERT INTO db1.parallel SELECT 1", "INSERT INTO db1.parallel",
		} {
			for _, sep := range []string{second, "\n/* c */ parallel -- c\n with DROP TABLE other.victim"} {
				for _, refuse := range []bool{false, true} {
					resp := rewriteReq(t, svc, &pb.RewriteSQLRequest{Sql: first + sep, Options: opts, RefuseMetadataAccess: refuse})
					if resp.GetCode() == pb.RewriteCode_Success {
						t.Errorf("%s (refuse metadata access %v): %q was forwarded as %q", mode, refuse, first+sep, resp.GetSqlAfterRewrite())
					}
				}
			}
		}
	}
}

// A name or an alias spelled parallel before a WITH modifier of its own SELECT
// is not a chain, and neither is a quoted name or a string.
func TestParallelNameIsNotAChain(t *testing.T) {
	svc := metadataService(t)
	for _, sql := range []string{
		"SELECT a, count() FROM db1.parallel GROUP BY a WITH TOTALS",
		"SELECT count() FROM db1.parallel WITH TOTALS",
		"SELECT a AS parallel FROM db1.t ORDER BY parallel WITH FILL",
		"SELECT 'PARALLEL WITH DROP TABLE t'",
		"SHOW TABLES LIKE 'PARALLEL WITH'",
		"RENAME TABLE db1.parallel TO db1.`with`",
		"RENAME TABLE db1.a TO db1.b SETTINGS max_threads = 1;",
		"USE db1", "USE db1;", "USE db2",
		"INSERT INTO parallel WITH 1 AS x SELECT x", "INSERT INTO db1.parallel WITH 1 AS x SELECT x",
		"INSERT INTO TABLE db1.parallel WITH 1 AS x SELECT x", "INSERT INTO TABLE parallel WITH 1 AS x SELECT x",
		"DESCRIBE numbers(1)", "DESCRIBE numbers(1);", "DESCRIBE numbers(1) SETTINGS max_threads = 1", "DESCRIBE numbers(1) FORMAT TSV",
		"DESCRIBE numbers(1) FORMAT Null", "DESCRIBE numbers(1) FORMAT Values", "DESCRIBE numbers(1) SETTINGS max_threads = 1 FORMAT `Null`;",
	} {
		resp := rewriteReq(t, svc, &pb.RewriteSQLRequest{Sql: sql, Options: chainModes()["dynamic"]})
		if resp.GetCode() != pb.RewriteCode_Success {
			t.Errorf("%q: %v %s", sql, resp.GetCode(), resp.GetMessage())
		}
	}
}

// An ALTER … UPDATE stays opaque text, so the actions beside the UPDATE are
// held to the same cross-table rule as a structured ALTER, in static mode too.
func TestAlterUpdateCrossTableActionIsRefused(t *testing.T) {
	svc := metadataService(t)
	for mode, opts := range chainModes() {
		for _, action := range []string{
			"ATTACH PARTITION '1' FROM other.victim", "REPLACE PARTITION '1' FROM other.victim",
			"ATTACH PART 'p' FROM other.victim", "MOVE PARTITION '1' TO TABLE other.victim",
			"MOVE\n/* c */PARTITION '1' TO\tTABLE other.victim", "FETCH PARTITION '1' FROM '/clickhouse/x'",
			"ATTACH PARTITION {'a': 1, 'b': 2} FROM other.victim", "REPLACE PARTITION {'a': 1, 'b': 2} FROM other.victim",
		} {
			for _, sql := range []string{
				"ALTER TABLE db1.t UPDATE a = 1 WHERE 0, " + action,
				"ALTER TABLE db1.t " + action + ", UPDATE a = 1 WHERE 0",
			} {
				resp := rewriteReq(t, svc, &pb.RewriteSQLRequest{Sql: sql, Options: opts})
				if resp.GetCode() == pb.RewriteCode_Success {
					t.Errorf("%s: %q was forwarded as %q", mode, sql, resp.GetSqlAfterRewrite())
				}
			}
		}
	}
	const plain = "ALTER TABLE db1.t UPDATE a = 1 WHERE b IN (1, 2)"
	for mode, opts := range chainModes() {
		if resp := rewriteReq(t, svc, &pb.RewriteSQLRequest{Sql: plain, Options: opts}); resp.GetCode() != pb.RewriteCode_Success {
			t.Errorf("%s: %q: %v %s", mode, plain, resp.GetCode(), resp.GetMessage())
		}
	}
}

// `/*/` opens a comment and does not close it.
func TestUnclosedCommentInFormatTail(t *testing.T) {
	svc := metadataService(t)
	for mode, opts := range chainModes() {
		for _, tail := range []string{"/*/", " /*/ ", "/*/*/", "/*", "/**/", "/***/"} {
			sql := "INSERT INTO db1.o SELECT 1 FORMAT JSON " + tail
			_, _ = svc.Rewrite(t.Context(), &pb.RewriteSQLRequest{Sql: sql, Options: opts})
			_ = mode // the statement must not panic; its code is the other gates' business
		}
	}
}

func cteOption(bodies map[string]string) *pb.RewriteOption {
	m := map[string]*pb.RewriteCommonTableExprArgs_CommonTableExpr{}
	for alias, sql := range bodies {
		m[alias] = &pb.RewriteCommonTableExprArgs_CommonTableExpr{Alias: alias, Sql: sql}
	}
	return &pb.RewriteOption{Op: pb.RewriteOp_CommonTableExprRewrite,
		Value: &pb.RewriteOption_CommonTableExprArgs{CommonTableExprArgs: &pb.RewriteCommonTableExprArgs{CteMap: m}}}
}

// A CommonTableExprRewrite body passes the statement's own checks before it is
// injected; without them the option was a way around each.
func TestInjectedCTEBodyIsChecked(t *testing.T) {
	svc := metadataService(t)
	const sql = "SELECT * FROM c"
	for _, mode := range []string{"dynamic", "storage integrity"} {
		opts := chainModes()[mode]
		for _, body := range []string{
			"SELECT * FROM system.processes", "SELECT * FROM phys1.`db3.t`",
			"SELECT * FROM remote('h:9000', 'db3', 't')", "SELECT dictGet('db3.d', 'a', 1)",
			"SELECT 1 SETTINGS additional_result_filter = '1'", "SELECT currentDatabase()", "SELECT session_user",
			"SELECT _database FROM db1.t", "SELECT {f:Identifier}", "SELECT 1 IN (SELECT 1 FROM other.t)",
			"DROP TABLE db1.t",
		} {
			resp := rewriteReq(t, svc, &pb.RewriteSQLRequest{Sql: sql, Options: append([]*pb.RewriteOption{cteOption(map[string]string{"c": body})}, opts...)})
			if resp.GetCode() == pb.RewriteCode_Success {
				t.Errorf("%s: body %q was forwarded as %q", mode, body, resp.GetSqlAfterRewrite())
			}
			if resp.GetSqlAfterRewrite() != sql {
				t.Errorf("%s: body %q: the refusal echoes %q, want the statement", mode, body, resp.GetSqlAfterRewrite())
			}
		}
		// A body that is not one whole statement is a failed alias.
		for _, body := range []string{"SELECT 1 DISTINCT DISTINCT", "SELECT 1 PARALLEL WITH DROP TABLE t", "SELECT (1"} {
			resp := rewriteReq(t, svc, &pb.RewriteSQLRequest{Sql: "SELECT 1", Options: append([]*pb.RewriteOption{cteOption(map[string]string{"c": body})}, opts...)})
			if got := resp.GetFailedCteAliases(); len(got) != 1 || got[0] != "c" {
				t.Errorf("%s: body %q: failed aliases %v, want [c]", mode, body, got)
			}
		}
		// Referenced, a body the parser read only in part refuses the statement:
		// ClickHouse accepts the first one, and without the CTE the name would
		// read a table.
		for _, body := range []string{"SELECT 1 AS a ORDER BY a LIMIT 1 WITH TIES", "SELECT 1 DISTINCT DISTINCT"} {
			for _, stmt := range []string{sql, "INSERT INTO db1.dst SELECT a FROM c"} {
				resp := rewriteReq(t, svc, &pb.RewriteSQLRequest{Sql: stmt, Options: append([]*pb.RewriteOption{cteOption(map[string]string{"c": body})}, opts...)})
				if resp.GetCode() == pb.RewriteCode_Success || resp.GetSqlAfterRewrite() != stmt {
					t.Errorf("%s: %q with body %q: %v %q", mode, stmt, body, resp.GetCode(), resp.GetSqlAfterRewrite())
				}
			}
		}
		for body, want := range map[string]string{
			"(SELECT 1 AS a)":                                    "WITH c AS",
			"((SELECT 1 AS a))":                                  "WITH c AS",
			"SELECT a FROM db1.t":                                "phys1",
			"SELECT 1 AS a UNION ALL SELECT 2":                   "UNION ALL",
			"WITH d AS (SELECT 1 AS a) SELECT a FROM d":          "WITH d AS",
			"SELECT * FROM numbers(10) SETTINGS max_threads = 1": "numbers(10)",
		} {
			resp := rewriteReq(t, svc, &pb.RewriteSQLRequest{Sql: sql, Options: append([]*pb.RewriteOption{cteOption(map[string]string{"c": body})}, opts...)})
			if resp.GetCode() != pb.RewriteCode_Success || !containsFold(resp.GetSqlAfterRewrite(), want) {
				t.Errorf("%s: body %q: %v %s %q", mode, body, resp.GetCode(), resp.GetMessage(), resp.GetSqlAfterRewrite())
			}
		}
	}
}

// A clause the storage-integrity rewrite cannot carry is refused in an injected
// body as it is in the statement.
func TestInjectedCTEBodyKeepsStorageIntegrityClauseRules(t *testing.T) {
	svc := metadataService(t)
	opts := []*pb.RewriteOption{
		cteOption(map[string]string{"c": "SELECT a FROM db1.t PREWHERE 1", "d": "SELECT a FROM db1.t", "o": "SELECT a FROM db1.o PREWHERE 1"}),
		tableRewriteDynamic(tablerefDynamic(true)),
	}
	for sql, ok := range map[string]bool{
		"SELECT * FROM c": false, "INSERT INTO db1.o SELECT * FROM c": false,
		"SELECT * FROM d": true, "SELECT * FROM o": true, "SELECT 1": true,
	} {
		resp := rewriteReq(t, svc, &pb.RewriteSQLRequest{Sql: sql, Options: opts})
		if (resp.GetCode() == pb.RewriteCode_Success) != ok {
			t.Errorf("%q: %v %s %q", sql, resp.GetCode(), resp.GetMessage(), resp.GetSqlAfterRewrite())
		}
	}
}

// The parser bounds nesting that needs no bracket itself. This pins that a
// deep chain of each form answers, an error included, instead of overflowing
// the native stack, which Go cannot recover.
func TestDeepBracketFreeNestingAnswers(t *testing.T) {
	e := newEngine(t)
	const n = 20000
	for name, sql := range deepBracketFree(n) {
		if ast, err := e.ParseOne(sql); err == nil {
			_, _ = e.Generate(ast)
			_ = engine.CheckParsedInFull(e, sql, ast)
		}
		t.Log(name)
	}
}

func deepBracketFree(n int) map[string]string {
	r := func(s string) string { return strings.Repeat(s, n) }
	return map[string]string{
		"not":       "SELECT " + r("NOT ") + "1",
		"minus":     "SELECT " + r("- ") + "1",
		"plus":      "SELECT " + r("+ ") + "1",
		"case then": "SELECT " + r("CASE WHEN 1 THEN ") + "1" + r(" END"),
		"case when": "SELECT " + r("CASE WHEN ") + "1" + r(" THEN 1 END"),
		"lambda":    "SELECT f(" + r("x -> ") + "1)",
		"interval":  "SELECT " + r("INTERVAL ") + "1 DAY",
		"cast":      "SELECT 1" + r("::Int8"),
		"add":       "SELECT 1" + r(" + 1"),
		"union":     "SELECT 1" + r(" UNION ALL SELECT 1"),
		"with":      r("WITH 1 AS x ") + "SELECT 1",
	}
}

func containsFold(s, sub string) bool {
	return strings.Contains(strings.ToLower(s), strings.ToLower(sub))
}

// Only a name that reads the option's alias is refused for a body the parser
// read in part: a CTE of the statement's own shadows it.
func TestPartialCTEBodyShadowedByStatementCTE(t *testing.T) {
	svc := metadataService(t)
	for mode, extra := range chainModes() {
		opts := append([]*pb.RewriteOption{cteOption(map[string]string{"c": "SELECT a FROM db1.t ORDER BY a LIMIT 1 WITH TIES"})}, extra...)
		for sql, ok := range map[string]bool{
			"WITH c AS (SELECT 1 AS a) SELECT a FROM c":                      true,
			"SELECT a FROM (WITH c AS (SELECT 1 AS a) SELECT a FROM c) AS s": true,
			"SELECT 1 AS c":       true,
			"SELECT a FROM db1.c": true,
			"SELECT a FROM (WITH c AS (SELECT 1 AS a) SELECT a FROM c) AS s, c": false,
			"SELECT a FROM c":                       false,
			"SELECT 1 WHERE 1 IN (SELECT a FROM c)": false,
			"SELECT 1 WHERE 1 IN c":                 false,
			"SELECT 1 UNION ALL SELECT a FROM c":    false,
		} {
			resp := rewriteReq(t, svc, &pb.RewriteSQLRequest{Sql: sql, Options: opts})
			if got := resp.GetCode() == pb.RewriteCode_Success; got != ok {
				t.Errorf("%s: %q: %v %s %q", mode, sql, resp.GetCode(), resp.GetMessage(), resp.GetSqlAfterRewrite())
			}
		}
	}
}

func TestFailedCTEAliasesAreSortedOnRefusal(t *testing.T) {
	resp := rewriteReq(t, metadataService(t), &pb.RewriteSQLRequest{Sql: "SELECT a FROM c", Options: []*pb.RewriteOption{
		cteOption(map[string]string{"z": "SELECT 1 +"}),
		cteOption(map[string]string{"c": "SELECT 1 AS a ORDER BY a LIMIT 1 WITH TIES"}),
	}})
	if got := strings.Join(resp.GetFailedCteAliases(), ","); resp.GetCode() != pb.RewriteCode_UnsupportedStatement || got != "c,z" {
		t.Errorf("%v failed=%q", resp.GetCode(), got)
	}
}
