package rewriter

import (
	"testing"

	"github.com/housegate/rewriter-go/internal/engine"
	"github.com/housegate/rewriter-proto/gen/pb"
)

// The statements in this file carry a read, a target or a setting in a
// position no rewrite pipeline reaches. Each must be refused with the input
// echoed, never answered Success with that part forwarded as written.

func refusedVerbatim(t *testing.T, e engine.Engine, mode string, opts []*pb.RewriteOption, sql string) {
	t.Helper()
	resp, err := doRewrite(e, sql, opts)
	if err != nil {
		t.Errorf("%s: %q: doRewrite: %v", mode, sql, err)
		return
	}
	if resp.GetCode() == pb.RewriteCode_Success {
		t.Errorf("%s: %q: got Success %q, want a refusal", mode, sql, resp.GetSqlAfterRewrite())
		return
	}
	if resp.GetSqlAfterRewrite() != sql {
		t.Errorf("%s: %q: a refusal echoes the input, got %q", mode, sql, resp.GetSqlAfterRewrite())
	}
}

func acceptedAs(t *testing.T, e engine.Engine, mode string, opts []*pb.RewriteOption, sql, want string) {
	t.Helper()
	resp, err := doRewrite(e, sql, opts)
	if err != nil {
		t.Errorf("%s: %q: doRewrite: %v", mode, sql, err)
		return
	}
	if resp.GetCode() != pb.RewriteCode_Success {
		t.Errorf("%s: %q: got %s (%s), want Success", mode, sql, resp.GetCode(), resp.GetMessage())
		return
	}
	if want != "" && resp.GetSqlAfterRewrite() != want {
		t.Errorf("%s: %q: sql = %q, want %q", mode, sql, resp.GetSqlAfterRewrite(), want)
	}
}

func staticTableMapOpts(m map[string]string) []*pb.RewriteOption {
	return []*pb.RewriteOption{{Op: pb.RewriteOp_TableNameRewrite, Value: &pb.RewriteOption_TableNameArgs{
		TableNameArgs: &pb.RewriteTableNameArgs{StaticArgs: &pb.RewriteTableStaticArgs{TableMap: m}}}}}
}

// An ALTER … UPDATE assignment to a column named projection is not a
// projection definition: its subquery is a read the rewriter cannot govern.
// A projection definition's own body reads no other table either.
func TestTableRef_ProjectionExemptionCannotCarryAnotherTablesRead(t *testing.T) {
	e := newEngine(t)
	for _, si := range []bool{false, true} {
		mode := map[bool]string{false: "dynamic", true: "dynamic+si"}[si]
		for _, sql := range []string{
			"ALTER TABLE db1.o UPDATE a = 1, projection = toString((SELECT '' WHERE 0 UNION ALL TABLE system.databases LIMIT 1)) WHERE 1",
			"ALTER TABLE db1.o UPDATE a = 1, projection = toString((SELECT '' WHERE 0 UNION ALL TABLE `db2.secrets` LIMIT 1)) WHERE 1",
			"ALTER TABLE db1.o UPDATE a = 1, `projection` = toString((SELECT '' WHERE 0 INTERSECT TABLE `db2.secrets`)) WHERE 1",
			"ALTER TABLE db1.o UPDATE a = 1, \"projection\" = toString((SELECT '' WHERE 0 EXCEPT TABLE `db2.secrets`)) WHERE 1",
			"ALTER TABLE db1.o UPDATE a = 1,\n\tPROJECTION /* c */ =\ntoString((SELECT '' UNION ALL TABLE system.tables LIMIT 1)) WHERE 1",
			"ALTER TABLE db1.o UPDATE a = 1, projection = (SELECT max(a)) WHERE 1",
			"ALTER TABLE db1.o UPDATE projection = (SELECT 1 UNION ALL TABLE system.databases LIMIT 1) WHERE 1",
			"ALTER TABLE db1.o ADD PROJECTION p (SELECT a UNION ALL TABLE system.databases)",
			"ALTER TABLE db1.o ADD PROJECTION p (SELECT a INTERSECT TABLE `db2.secrets`)",
			"ALTER TABLE db1.o ADD PROJECTION IF NOT EXISTS p (SELECT a EXCEPT TABLE `db2.secrets`)",
			"ALTER TABLE db1.o ADD PROJECTION p (SELECT a\nUNION\tALL /* c */ TABLE `db2.secrets`)",
			"CREATE MATERIALIZED VIEW db1.mv (a UInt8, PROJECTION p (SELECT a UNION ALL TABLE system.databases)) ENGINE = MergeTree ORDER BY a AS SELECT 1 AS a",
		} {
			refusedVerbatim(t, e, mode, tablerefOpts(si), sql)
		}
		acceptedAs(t, e, mode, tablerefOpts(si), "ALTER TABLE db1.o UPDATE a = 1, projection = 2 WHERE 1",
			"ALTER TABLE phys.`db1.o` UPDATE a = 1, projection = 2 WHERE 1")
		acceptedAs(t, e, mode, tablerefOpts(si), "ALTER TABLE db1.o ADD PROJECTION p (SELECT a ORDER BY b)", "")
		acceptedAs(t, e, mode, tablerefOpts(si), "ALTER TABLE db1.o ADD PROJECTION IF NOT EXISTS p (SELECT a, count() GROUP BY a)", "")
		acceptedAs(t, e, mode, tablerefOpts(si),
			"CREATE MATERIALIZED VIEW db1.mv (a UInt8, PROJECTION p (SELECT a ORDER BY a)) ENGINE = MergeTree ORDER BY a AS SELECT 1 AS a", "")
	}
}
