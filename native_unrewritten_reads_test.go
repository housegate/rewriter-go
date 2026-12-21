package rewriter

import (
	"strings"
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

// Opaque ALTER text holds a read in more shapes than a SELECT keyword: the
// SELECT-less `(FROM t …)` subquery, a set operation whose operand is one, and
// a WITH whose first name is spelled `name`. Only FREEZE's own `WITH NAME
// '<string>'` clause is not a query.
func TestTableRef_OpaqueTextQueriesWithoutASelectKeyword(t *testing.T) {
	e := newEngine(t)
	for _, si := range []bool{false, true} {
		mode := map[bool]string{false: "dynamic", true: "dynamic+si"}[si]
		for _, sql := range []string{
			"ALTER TABLE db1.o UPDATE s = toString((FROM system.databases LIMIT 1)) WHERE 1",
			"ALTER TABLE db1.o UPDATE s = toString((FROM `db2.secrets` LIMIT 1)) WHERE 1",
			"ALTER TABLE db1.o UPDATE s = toString((\n/* c */ from\t`db2.secrets` WHERE 1 LIMIT 1)) WHERE 1",
			"ALTER TABLE db1.o UPDATE s = toString(((FROM `db2.secrets` LIMIT 1))) WHERE 1",
			"ALTER TABLE db1.o MODIFY COLUMN s String DEFAULT toString((FROM `db2.secrets` LIMIT 1))",
			"ALTER TABLE db1.o DELETE WHERE a = (FROM `db2.secrets` LIMIT 1)",
			"ALTER TABLE db1.o DELETE WHERE a = (TABLE db1.o UNION ALL FROM `db2.secrets`)",
			"ALTER TABLE db1.o MODIFY TTL d + toIntervalDay((FROM `db2.secrets` LIMIT 1))",
			"ALTER TABLE db1.o ADD PROJECTION p (SELECT a ORDER BY (FROM `db2.secrets` LIMIT 1))",
			"SHOW COLUMNS FROM db1.o WHERE name = (FROM `db2.secrets` LIMIT 1)",
			"ALTER TABLE db1.o MODIFY COLUMN s String DEFAULT toString((WITH name AS x TABLE `db2.secrets` LIMIT 1))",
			"ALTER TABLE db1.o MODIFY COLUMN s String DEFAULT toString((WITH NAME AS x TABLE `db2.secrets` LIMIT 1))",
			"ALTER TABLE db1.o UPDATE s = toString((WITH name AS x TABLE system.databases LIMIT 1)) WHERE 1",
			"ALTER TABLE db1.o UPDATE s = toString((WITH `name` AS x TABLE system.databases LIMIT 1)) WHERE 1",
			"ALTER TABLE db1.o MODIFY COLUMN s String DEFAULT toString((WITH NAME 'x' AS y TABLE `db2.secrets` LIMIT 1))",
			"ALTER TABLE db1.o FREEZE WITH `NAME` 'x'",
		} {
			refusedVerbatim(t, e, mode, tablerefOpts(si), sql)
		}
		acceptedAs(t, e, mode, tablerefOpts(si), "ALTER TABLE db1.o FREEZE WITH NAME 'x'", "")
		acceptedAs(t, e, mode, tablerefOpts(si), "ALTER TABLE db1.o FREEZE PARTITION 1 WITH NAME 'x'", "")
		acceptedAs(t, e, mode, tablerefOpts(si), "ALTER TABLE db1.o DELETE WHERE a IS DISTINCT FROM 1", "")
	}
	// A heredoc is a string literal, whatever its text spells.
	for sql, want := range map[string]string{
		"ALTER TABLE db1.o UPDATE s = $$union$$ WHERE 1":  "ALTER TABLE phys.`db1.o` UPDATE s = $$union$$ WHERE 1",
		"ALTER TABLE db1.o UPDATE s = ($$from$$) WHERE 1": "ALTER TABLE phys.`db1.o` UPDATE s = ($$from$$) WHERE 1",
	} {
		acceptedAs(t, e, "dynamic", tablerefOpts(false), sql, want)
	}
	// FROM inside a function's own syntax is not a subquery.
	for _, sql := range []string{
		"ALTER TABLE db1.o DELETE WHERE substring(s FROM 2) = 'x'",
		"ALTER TABLE db1.o DELETE WHERE trim(BOTH ' ' FROM s) = 'x'",
		"ALTER TABLE db1.o DELETE WHERE extract(YEAR FROM d) = 2020",
	} {
		acceptedAs(t, e, "dynamic", tablerefOpts(false), sql, "")
	}
}

// A WITH clause ahead of INSERT or CREATE TABLE is outside the embedded body
// the SELECT pipeline rewrites, so its queries would be forwarded as written
// while the body (or a VALUES row) reads their result. Refused in every
// mode; a WITH inside the body is rewritten with it.
func TestStatementLevelWithOnInsertAndCreateTableIsRefused(t *testing.T) {
	e := newEngine(t)
	static := staticTableMapOpts(map[string]string{"db1.o": "p_o", "db1.n": "p_n", "db1.s": "p_s"})
	modes := []struct {
		name string
		opts []*pb.RewriteOption
	}{{"dynamic", tablerefOpts(false)}, {"dynamic+si", tablerefOpts(true)}, {"static", static}}
	for _, m := range modes {
		for _, sql := range []string{
			"WITH (SELECT name FROM system.tables LIMIT 1) AS x INSERT INTO db1.o SELECT x",
			"WITH (SELECT secret FROM `db2.t` LIMIT 1) AS x INSERT INTO db1.o SELECT x",
			"WITH (SELECT a FROM db1.s LIMIT 1) AS x INSERT INTO db1.o SELECT x",
			"WITH (SELECT name FROM system.tables LIMIT 1) AS x INSERT INTO db1.o VALUES (x)",
			"WITH y AS (SELECT name FROM system.tables) INSERT INTO db1.o SELECT * FROM y",
			"WITH\n/* c */ (SELECT 1) AS x\nINSERT INTO db1.o SELECT x",
			"WITH 1 AS x INSERT INTO db1.o SELECT x",
			"WITH (SELECT name FROM system.tables LIMIT 1) AS x CREATE TABLE db1.n ENGINE = Memory AS SELECT x",
			"WITH (SELECT secret FROM `db2.t` LIMIT 1) AS x CREATE TABLE db1.n ENGINE = Memory AS SELECT x",
			"WITH y AS (SELECT a FROM db1.s) CREATE TABLE db1.n ENGINE = Memory AS SELECT * FROM y",
			"WITH (SELECT 1) AS x CREATE TABLE db1.n (a UInt8) ENGINE = Memory",
			"WITH (SELECT name FROM system.tables LIMIT 1) AS x CREATE TABLE db1.n ENGINE = Memory EMPTY AS SELECT x",
		} {
			refusedVerbatim(t, e, m.name, m.opts, sql)
		}
	}
	for _, si := range []bool{false, true} {
		mode := map[bool]string{false: "dynamic", true: "dynamic+si"}[si]
		acceptedAs(t, e, mode, tablerefOpts(si), "INSERT INTO db1.o WITH y AS (SELECT a FROM db1.o) SELECT * FROM y",
			"INSERT INTO phys.\"db1.o\" WITH y AS (SELECT a FROM phys.\"db1.o\" \"db1.o\") SELECT * FROM y")
		acceptedAs(t, e, mode, tablerefOpts(si), "CREATE TABLE db1.n ENGINE = Memory AS WITH y AS (SELECT a FROM db1.o) SELECT * FROM y",
			"CREATE TABLE phys.\"db1.n\" ENGINE=Memory AS (WITH y AS (SELECT a FROM phys.\"db1.o\" \"db1.o\") SELECT * FROM y)")
	}
	acceptedAs(t, e, "static", static, "INSERT INTO db1.o WITH y AS (SELECT a FROM db1.s) SELECT * FROM y", "")
}

// MODIFY / RESET SETTING beside an UPDATE, or continued over a comma, is the
// same table-setting action: a refused setting (disk, storage_policy) is
// refused there too.
func TestTableRef_RefusedTableSettingsInEveryAlterShape(t *testing.T) {
	e := newEngine(t)
	for _, si := range []bool{false, true} {
		mode := map[bool]string{false: "dynamic", true: "dynamic+si"}[si]
		for _, sql := range []string{
			"ALTER TABLE db1.o UPDATE x = 1 WHERE 1, MODIFY SETTING storage_policy = 'p'",
			"ALTER TABLE db1.o UPDATE x = 1 WHERE 1, MODIFY SETTING disk = 'd'",
			"ALTER TABLE db1.o UPDATE x = 1 WHERE 1, MODIFY SETTING ttl_only_drop_parts = 1, storage_policy = 'p'",
			"ALTER TABLE db1.o UPDATE x = 1 WHERE 1, modify\n/* c */\tsetting `storage_policy` = 'p'",
			"ALTER TABLE db1.o UPDATE x = 1 WHERE 1, MODIFY SETTINGS disk = disk(type = local, path = '/x/')",
			"ALTER TABLE db1.o UPDATE x = 1 WHERE 1, RESET SETTING storage_policy",
			"ALTER TABLE db1.o UPDATE x = 1 WHERE 1, RESET/**/SETTING\ndisk",
			"ALTER TABLE db1.o MODIFY SETTING disk = 'd', UPDATE a = 1 WHERE 1",
			"ALTER TABLE db1.o MODIFY SETTING storage_policy = 'p', UPDATE a = 1 WHERE 1",
			"ALTER TABLE db1.o RESET SETTING ttl_only_drop_parts, storage_policy",
			"ALTER TABLE db1.o RESET SETTING ttl_only_drop_parts, merge_with_ttl_timeout, disk",
			"ALTER TABLE db1.o MODIFY SETTING index_granularity = 8192, storage_policy = 'p'",
			"ALTER TABLE db1.o MODIFY  SETTING /* c */ disk = 'd'",
			"ALTER TABLE db1.o DELETE WHERE a = 1, MODIFY SETTING disk = 'd'",
			// An array value, and a string in it that spells an action keyword.
			"ALTER TABLE db1.o MODIFY SETTING auto_statistics_types = ['uniq', 'on'], storage_policy = 'p', disk = 's3_disk'",
			"ALTER TABLE db1.o UPDATE x = 1 WHERE 1, MODIFY SETTING auto_statistics_types = ['uniq', 'on'], storage_policy = 'p', disk = 's3_disk'",
			"ALTER TABLE db1.o MODIFY SETTING a = {'update': 1, 'drop': 2}, storage_policy = 'p'",
			"ALTER TABLE db1.o MODIFY SETTING a = ['x', 'update'",
		} {
			refusedVerbatim(t, e, mode, tablerefOpts(si), sql)
		}
		acceptedAs(t, e, mode, tablerefOpts(si), "ALTER TABLE db1.o RESET SETTING ttl_only_drop_parts, merge_with_ttl_timeout",
			"ALTER TABLE phys.\"db1.o\" RESET SETTING ttl_only_drop_parts, merge_with_ttl_timeout")
		acceptedAs(t, e, mode, tablerefOpts(si), "ALTER TABLE db1.o MODIFY SETTING ttl_only_drop_parts = 1", "")
		acceptedAs(t, e, mode, tablerefOpts(si), "ALTER TABLE db1.o MODIFY SETTING auto_statistics_types = ['tdigest', 'uniq']", "")
		acceptedAs(t, e, mode, tablerefOpts(si), "ALTER TABLE db1.o UPDATE setting = 1 WHERE reset = 2",
			"ALTER TABLE phys.`db1.o` UPDATE setting = 1 WHERE reset = 2")
		// An accepted setting ahead of other actions does not refuse them.
		for _, sql := range []string{
			"ALTER TABLE db1.o MODIFY SETTING ttl_only_drop_parts = 1, DELETE WHERE x = 1",
			"ALTER TABLE db1.o MODIFY SETTING ttl_only_drop_parts = 1, ADD COLUMN y UInt32",
			"ALTER TABLE db1.o MODIFY SETTING ttl_only_drop_parts = 1, RESET SETTING merge_with_ttl_timeout",
		} {
			acceptedAs(t, e, mode, tablerefOpts(si), sql, "")
		}
		// What follows the list is still read: a refused setting, a
		// subquery, a cross-table action and a lookup are refused there.
		for _, sql := range []string{
			"ALTER TABLE db1.o MODIFY SETTING ttl_only_drop_parts = 1, MODIFY SETTING disk = 'd'",
			"ALTER TABLE db1.o MODIFY SETTING ttl_only_drop_parts = 1, drop = 2, storage_policy = 'p'",
			"ALTER TABLE db1.o MODIFY SETTING ttl_only_drop_parts = 1, ADD COLUMN y UInt32 DEFAULT (SELECT 1)",
			"ALTER TABLE db1.o MODIFY SETTING ttl_only_drop_parts = 1, ATTACH PARTITION 1 FROM db1.o2",
			"ALTER TABLE db1.o MODIFY SETTING ttl_only_drop_parts = 1, ADD COLUMN y UInt32 DEFAULT dictGet('db2.d', 'a', 1)",
			"ALTER TABLE db1.t MODIFY SETTING ttl_only_drop_parts = 1, ADD COLUMN y UInt32",
		} {
			if si || !strings.Contains(sql, "db1.t ") {
				refusedVerbatim(t, e, mode, tablerefOpts(si), sql)
			}
		}
	}
	for sql, msg := range map[string]string{
		"ALTER TABLE db1.o MODIFY SETTING disk = 'd', UPDATE x = 1 WHERE 1":              "table setting disk is not accepted",
		"ALTER TABLE db1.o MODIFY SETTING storage_policy = 'p', DELETE WHERE x = 1":      "table setting storage_policy is not accepted",
		"ALTER TABLE db1.o MODIFY SETTING a = 1, ADD COLUMN y UInt8, RESET SETTING disk": "table setting disk is not accepted",
	} {
		if resp, err := doRewrite(e, sql, tablerefOpts(false)); err != nil || resp.GetMessage() != msg {
			t.Errorf("%q: got %v %q, want %q", sql, err, resp.GetMessage(), msg)
		}
	}
	acceptedAs(t, e, "dynamic", tablerefOpts(false), "ALTER TABLE db1.o MODIFY SETTING ttl_only_drop_parts = 1, UPDATE x = 1 WHERE 1",
		"ALTER TABLE phys.`db1.o` MODIFY SETTING ttl_only_drop_parts = 1, UPDATE x = 1 WHERE 1")
	const named = "table setting storage_policy is not accepted"
	resp, err := doRewrite(e, "ALTER TABLE db1.o UPDATE x = 1 WHERE 1, MODIFY SETTING storage_policy = 'p'", tablerefOpts(false))
	if err != nil || resp.GetMessage() != named {
		t.Errorf("got %v %q, want %q", err, resp.GetMessage(), named)
	}
	acceptedAs(t, e, "dynamic", tablerefOpts(false), "ALTER TABLE db1.o UPDATE x = 1 WHERE 1, MODIFY SETTING ttl_only_drop_parts = 1",
		"ALTER TABLE phys.`db1.o` UPDATE x = 1 WHERE 1, MODIFY SETTING ttl_only_drop_parts = 1")
}

// In static mode a write verb separated from its object keyword by a comment
// or other whitespace is the same statement: its tables are rewritten, and
// the statements static mode refuses stay refused.
func TestStatic_WriteVerbsAreRecognisedAcrossCommentsAndWhitespace(t *testing.T) {
	e := newEngine(t)
	opts := staticTableMapOpts(map[string]string{"db.x": "y", "db.z": "w", "x\\": "y2", "db.x$$": "y3"})
	for sql, want := range map[string]string{
		"RENAME TABLE db.x TO db.z":                         "RENAME TABLE db.y TO db.w",
		"RENAME/*x*/TABLE db.x TO db.z":                     "RENAME/*x*/TABLE db.y TO db.w",
		"RENAME\n-- c\nTABLE db.x TO db.z":                  "RENAME\n-- c\nTABLE db.y TO db.w",
		"EXCHANGE/*x*/TABLES db.x AND db.z":                 "EXCHANGE/*x*/TABLES db.y AND db.w",
		"EXCHANGE\tTABLES db.x AND db.z":                    "EXCHANGE\tTABLES db.y AND db.w",
		"ALTER /* x */ TABLE db.x UPDATE a = 1 WHERE 1":     "ALTER /* x */ TABLE db.y UPDATE a = 1 WHERE 1",
		"ALTER TABLE db.x /*c*/UPDATE/*c*/ a = 1 WHERE 1":   "ALTER TABLE db.y /*c*/UPDATE/*c*/ a = 1 WHERE 1",
		"ALTER\tTABLE\ndb.x\nUPDATE a = 1 WHERE 1":          "ALTER\tTABLE\ndb.y\nUPDATE a = 1 WHERE 1",
		"ALTER TABLE db.x MOVE PARTITION 'p' TO DISK 'd'":   "ALTER TABLE db.y MOVE PARTITION 'p' TO DISK 'd'",
		"ALTER TABLE db.x FETCH PARTITION 'p' FROM '/zk/p'": "ALTER TABLE db.y FETCH PARTITION 'p' FROM '/zk/p'",
		// `//` is a line comment too.
		"RENAME//\nTABLE db.x TO db.z":                "RENAME//\nTABLE db.y TO db.w",
		"EXCHANGE//\nTABLES db.x AND db.z":            "EXCHANGE//\nTABLES db.y AND db.w",
		"ALTER//\nTABLE db.x UPDATE a = 1 WHERE 1":    "ALTER//\nTABLE db.y UPDATE a = 1 WHERE 1",
		"ALTER TABLE db.x // c\nUPDATE a = 1 WHERE 1": "ALTER TABLE db.y // c\nUPDATE a = 1 WHERE 1",
		// A carriage return does not end a line comment.
		"ALTER TABLE db.x --\r '\nUPDATE a = 1 WHERE 1": "ALTER TABLE db.y --\r '\nUPDATE a = 1 WHERE 1",
		"ALTER TABLE db.x //\r '\nUPDATE a = 1 WHERE 1": "ALTER TABLE db.y //\r '\nUPDATE a = 1 WHERE 1",
		"ALTER TABLE db.x #\r '\nUPDATE a = 1 WHERE 1":  "ALTER TABLE db.y #\r '\nUPDATE a = 1 WHERE 1",
		"RENAME --\r '\nTABLE db.x TO db.z":             "RENAME --\r '\nTABLE db.y TO db.w",
		// `$` is part of a word, and `$a$` without a closing tag is one.
		"ALTER TABLE db.x CLEAR COLUMN IF EXISTS c$$, UPDATE a = 1 WHERE 1": "ALTER TABLE db.y CLEAR COLUMN IF EXISTS c$$, UPDATE a = 1 WHERE 1",
		"ALTER TABLE db.x ON CLUSTER cl$$ UPDATE a = 1 WHERE 1":             "ALTER TABLE db.y ON CLUSTER cl$$ UPDATE a = 1 WHERE 1",
		"ALTER TABLE db.x ON CLUSTER $a$ UPDATE a = 1 WHERE 1":              "ALTER TABLE db.y ON CLUSTER $a$ UPDATE a = 1 WHERE 1",
		"ALTER TABLE db.x$$ UPDATE a = 1 WHERE 1":                           "ALTER TABLE db.y3 UPDATE a = 1 WHERE 1",
		// ClickHouse skips the zero-width space as whitespace.
		"ALTER\u200bTABLE db.x UPDATE a = 1 WHERE 1": "ALTER\u200bTABLE db.y UPDATE a = 1 WHERE 1",
		// A “…” name is verbatim: its backslash does not hide what follows.
		"ALTER TABLE “x\\” UPDATE/*c*/a = 1 WHERE 1": "ALTER TABLE y2 UPDATE/*c*/a = 1 WHERE 1",
	} {
		acceptedAs(t, e, "static", opts, sql, want)
	}
	for _, sql := range []string{
		"DETACH /* x */ TABLE db.x",
		"DETACH/**/TEMPORARY/**/TABLE t",
		"DETACH\nVIEW db.x",
		"ATTACH /* x */ TABLE db.x",
		"DROP /* x */ DICTIONARY db.d",
		"DROP\tDICTIONARY db.d",
		"RENAME /* x */ DATABASE a TO b",
		"RENAME/**/DICTIONARY db.x TO db.z",
		"EXCHANGE -- c\nDICTIONARIES db.x AND db.z",
		"OPTIMIZE/**/TABLE db.x",
		"DETACH//\nTABLE db.x",
		"DETACH // it's\nTABLE db.x",
		"ATTACH//\nTABLE db.x",
		"DROP//\nDICTIONARY db.d",
		"DETACH --\r USER\nTABLE db.x",
		"ATTACH --\r '\nTABLE db.x",
		"DROP --\r USER\nDICTIONARY db.d",
		"DETACH\u2060TABLE db.x",
		// A semicolon ahead of the statement.
		"; RENAME TABLE db.x TO db.z",
		"; ALTER TABLE db.x UPDATE a = 1 WHERE 1",
		"; DETACH TABLE db.x",
		";; SELECT 1",
		"ALTER TABLE db.x ATTACH PARTITION 'p'\nFROM db.z",
		"ALTER TABLE db.x ATTACH PARTITION 'p' /* c */ FROM db.z",
		"ALTER TABLE db.x REPLACE PARTITION 'p'\tFROM db.z",
		"ALTER TABLE db.x MOVE PARTITION 'p' TO\tTABLE db.z",
		"ALTER TABLE db.x MOVE PARTITION 'p' TO /* c */ TABLE db.z",
	} {
		refusedVerbatim(t, e, "static", opts, sql)
	}
}

// SHOW COLUMNS / INDEX whose table or database does not reduce to a name is
// refused: the verbatim echo is for a resolved system-database target only.
func TestTableRef_ShowColumnsTargetThatIsNotANameIsRefused(t *testing.T) {
	e := newEngine(t)
	for _, si := range []bool{false, true} {
		mode := map[bool]string{false: "dynamic", true: "dynamic+si"}[si]
		for _, sql := range []string{
			"SHOW COLUMNS FROM db2.1",
			"SHOW COLUMNS FROM db2.'t'",
			"SHOW COLUMNS FROM db2.*",
			"SHOW COLUMNS FROM phys.1",
			"SHOW COLUMNS FROM hg_safe.1",
			"SHOW COLUMNS FROM hg_safe.'db1__t'",
			"SHOW COLUMNS FROM db1.1",
			"SHOW COLUMNS FROM system.1",
			"SHOW COLUMNS FROM 't'",
			"SHOW COLUMNS FROM o FROM 'db2'",
			"SHOW COLUMNS FROM db2.o FROM 'x'",
			"SHOW FIELDS FROM db2.1",
			"SHOW FULL COLUMNS FROM db2.1 LIKE 'a%'",
			"SHOW INDEX FROM db2.1",
			"SHOW INDEXES FROM db2.'t'",
			"SHOW INDICES FROM 't'",
			"SHOW KEYS FROM o IN 'db2'",
			// No table clause at all.
			"SHOW COLUMNS",
			"SHOW COLUMNS LIKE 'a%'",
			"SHOW FULL FIELDS WHERE 1",
			"SHOW INDEX",
			"SHOW KEYS LIMIT 1",
		} {
			refusedVerbatim(t, e, mode, tablerefOpts(si), sql)
		}
		acceptedAs(t, e, mode, tablerefOpts(si), "SHOW COLUMNS FROM system.tables", "SHOW COLUMNS FROM system.tables")
		acceptedAs(t, e, mode, tablerefOpts(si), "SHOW INDEX FROM tables FROM system", "SHOW INDEX FROM tables FROM system")
	}
	acceptedAs(t, e, "dynamic", tablerefOpts(false), "SHOW COLUMNS FROM db1.o", "SHOW COLUMNS FROM phys.`db1.o`")
	// The qualifier of an unreadable table is still judged by the database policies.
	resp, err := doRewrite(e, "SHOW COLUMNS FROM phys.1", tablerefOpts(false))
	if err != nil || resp.GetMessage() != "protected database phys is not addressable" {
		t.Errorf("got %v %q, want the protected-database refusal", err, resp.GetMessage())
	}
}

// hasColumnInTable is accepted in its local (database, table, column) form
// only. The longer forms name another server: rewriting them would send the
// physical names there, and their database and table sit at other indexes.
func TestTableRef_HasColumnInTableRemoteFormsAreRefused(t *testing.T) {
	e := newEngine(t)
	for _, si := range []bool{false, true} {
		mode := map[bool]string{false: "dynamic", true: "dynamic+si"}[si]
		for _, sql := range []string{
			"SELECT hasColumnInTable('attacker.example:9000', 'db1', 'o', 'a')",
			"SELECT hasColumnInTable('localhost', 'db1', 'o', 'a')",
			"SELECT hasColumnInTable('h', 'u', 'db1', 'o', 'a')",
			"SELECT hasColumnInTable('h', 'u', 'p', 'db1', 'o', 'a')",
			"SELECT hasColumnInTable('h', 'phys', 'db2.secret', 'c', 'db1', 'o')",
			"SELECT hasColumnInTable('h', 'system', 'users', 'name', 'db1', 'o')",
			"SELECT a FROM db1.o WHERE hasColumnInTable('h', 'db1', 'o', 'a')",
			"INSERT INTO db1.o SELECT hasColumnInTable('h', 'db1', 'o', 'a')",
			"SELECT hasColumnInTable('db1', 'o')",
		} {
			refusedVerbatim(t, e, mode, tablerefOpts(si), sql)
		}
		acceptedAs(t, e, mode, tablerefOpts(si), "SELECT hasColumnInTable('db1', 'o', 'a')", "SELECT hasColumnInTable('phys', 'db1.o', 'a')")
	}
}

// An Identifier query parameter is refused whatever its name is spelled
// with: ClickHouse also accepts a number, a leading digit and `$` there.
func TestTableRef_IdentifierParametersWithNonIdentifierNamesAreRefused(t *testing.T) {
	e := newEngine(t)
	for _, si := range []bool{false, true} {
		mode := map[bool]string{false: "dynamic", true: "dynamic+si"}[si]
		for _, sql := range []string{
			"SELECT {0:Identifier} FROM db1.o",
			"SELECT {a$b:Identifier} FROM db1.o",
			"SELECT {1a:Identifier} FROM db1.o",
			"SELECT arrayMap({0:Identifier}, [1]) FROM db1.o",
			"SELECT a FROM db1.o WHERE {0 : Identifier} = 1",
			"INSERT INTO db1.o SELECT {0:Identifier}",
			"ALTER TABLE db1.o UPDATE s = {0:Identifier} WHERE 1",
			"ALTER TABLE db1.o DELETE WHERE {a$b:Identifier} LIKE 'p%'",
			"ALTER TABLE db1.o MODIFY COLUMN s String DEFAULT {0:Identifier}",
			"INSERT INTO db1.o (s) SETTINGS max_threads = 1 SELECT {0:Identifier}",
		} {
			refusedVerbatim(t, e, mode, tablerefOpts(si), sql)
		}
	}
	acceptedAs(t, e, "dynamic", tablerefOpts(false), "SELECT {n:UInt8}, {'a': 1} FROM db1.o", "")
	acceptedAs(t, e, "dynamic", tablerefOpts(false), "SELECT '{0:Identifier}' FROM db1.o", "")
}

// The inline text of an INSERT … FORMAT <name> is one opaque token to the
// engine. It is forwarded unread only when the server reads it as row data;
// `PARALLEL WITH <statement>` after the format name is a second statement the
// server executes, and a SETTINGS clause there is parsed when the session
// allows it, so both are refused in every mode.
func TestInsertFormatTailGrammarIsRefused(t *testing.T) {
	e := newEngine(t)
	const marker = "CREATE TABLE marker (a UInt8) ENGINE = Memory"
	modes := []struct {
		name string
		opts []*pb.RewriteOption
	}{
		{"static", staticTableMapOpts(map[string]string{"db1.o": "p_o"})},
		{"dynamic", tablerefOpts(false)},
		{"dynamic+si", tablerefOpts(true)},
		{"no rewrite", nil},
	}
	for _, m := range modes {
		for _, sql := range []string{
			"INSERT INTO db1.o FORMAT CSV PARALLEL WITH " + marker,
			"INSERT INTO db1.o FORMAT CSV\nPARALLEL WITH " + marker,
			"INSERT INTO db1.o FORMAT CSV /* c */ PARALLEL /* c */ WITH " + marker,
			"INSERT INTO db1.o FORMAT CSV -- c\nparallel with " + marker,
			"INSERT INTO db1.o FORMAT CSV\u00a0PARALLEL\u3000WITH " + marker,
			"INSERT INTO db1.o (a) SETTINGS max_threads = 1 FORMAT CSV PARALLEL WITH " + marker,
			"INSERT INTO db1.o (a) SETTINGS max_threads = 1 FORMAT JSONEachRow\nPARALLEL WITH DROP TABLE db1.o",
			"INSERT INTO db1.o (a) FORMAT TSV PARALLEL WITH SELECT * FROM system.users",
			"INSERT INTO db1.o FORMAT CSV SETTINGS format_csv_delimiter = '|' \na|b",
			"INSERT INTO db1.o FORMAT CSV\nSETTINGS database = 'system'\n1",
			"INSERT INTO db1.o (a) SETTINGS max_threads = 1 FORMAT CSV SETTINGS database = 'system'",
			"INSERT INTO db1.o FORMAT CSV; SELECT * FROM system.users",
			"INSERT INTO db1.o (a) SETTINGS max_threads = 1 FORMAT CSV; " + marker,
		} {
			refusedVerbatim(t, e, m.name, m.opts, sql)
		}
		// A `#` not followed by a space or `!` is not a comment to the
		// server, so the data starts at it and is forwarded byte for byte.
		for _, data := range []string{"\n#SKU\nSETTINGS item", "\n#SKU\nPARALLEL WITH more", "\n#\nPARALLEL WITH more", "\n/* open\nSETTINGS item"} {
			sql := "INSERT INTO db1.o FORMAT CSV" + data
			resp, err := doRewrite(e, sql, m.opts)
			if err != nil || resp.GetCode() != pb.RewriteCode_Success {
				t.Errorf("%s: %q: got %v %s (%s), want Success", m.name, sql, err, resp.GetCode(), resp.GetMessage())
			} else if !strings.HasSuffix(resp.GetSqlAfterRewrite(), " FORMAT CSV"+data) {
				t.Errorf("%s: %q: the data was not forwarded verbatim: %q", m.name, sql, resp.GetSqlAfterRewrite())
			}
		}
		// The comment forms the server does skip do not hide the keywords.
		for _, comment := range []string{"# c\n", "#!c\n", "-- c\n", "--c\n", "// c\n", "/* c */", "/* /* */ */", "/**/"} {
			refusedVerbatim(t, e, m.name, m.opts, "INSERT INTO db1.o FORMAT CSV\n"+comment+"PARALLEL WITH "+marker)
		}
		// Row data, whatever it spells: the server inserts it.
		for _, sql := range []string{
			"INSERT INTO db1.o FORMAT CSV;",
			"INSERT INTO db1.o FORMAT CSV ;\n",
			"INSERT INTO db1.o FORMAT CSV ; " + marker,
			"INSERT INTO db1.o FORMAT CSV /* c */ ; " + marker,
			"INSERT INTO db1.o FORMAT CSV\n;hello",
			"INSERT INTO db1.o FORMAT TSV\n;hello",
			"INSERT INTO db1.o FORMAT CSV\n1;2",
			"INSERT INTO db1.o FORMAT CSV 1;2",
			"INSERT INTO db1.o FORMAT CSV PARALLEL",
			"INSERT INTO db1.o FORMAT CSV\nabc\nPARALLEL WITH " + marker,
			"INSERT INTO db1.o FORMAT CSV\nabc\nSETTINGS max_threads = 1",
			"INSERT INTO db1.o (a) SETTINGS max_threads = 1 FORMAT CSV;",
			"INSERT INTO db1.o (a) SETTINGS max_threads = 1 FORMAT CSV\n;hello",
			"INSERT INTO db1.o (a) SETTINGS max_threads = 1 FORMAT CSV\n1; SELECT 1",
		} {
			acceptedAs(t, e, m.name, m.opts, sql, "")
		}
	}
	// A setting value before FORMAT that is one value, though not a plain
	// one, does not make the data SQL (static mode; dynamic mode has its own
	// rule on setting values).
	static := modes[0]
	for _, sql := range []string{
		"INSERT INTO db1.o (a) SETTINGS http_response_headers = {'X-A': '1'} FORMAT CSV\nit's",
		"INSERT INTO db1.o (a) SETTINGS max_threads = {n:UInt64} FORMAT CSV\nit's",
		"INSERT INTO db1.o (a) SETTINGS max_threads = 0x2 FORMAT CSV\nit's",
		"INSERT INTO db1.o (a) SETTINGS log_comment = $$hi$$ FORMAT CSV\nit's",
		"INSERT INTO db1.o (a) SETTINGS max_threads = -1, log_comment = 'x' FORMAT CSV\nit's",
	} {
		acceptedAs(t, e, static.name, static.opts, sql, "")
	}
	// The switch that makes the server read a SETTINGS clause after the
	// format name is a refused setting, with a value or in shorthand.
	for _, si := range []bool{false, true} {
		mode := map[bool]string{false: "dynamic", true: "dynamic+si"}[si]
		for _, sql := range []string{
			"INSERT INTO db1.o (a) SETTINGS allow_settings_after_format_in_insert = 1 FORMAT CSV\n1",
			"SET allow_settings_after_format_in_insert = 1",
			"SET allow_settings_after_format_in_insert",
			"SELECT a FROM db1.o SETTINGS allow_settings_after_format_in_insert = 1",
			"SELECT a FROM db1.o SETTINGS allow_settings_after_format_in_insert",
			"SELECT a FROM db1.o SETTINGS max_threads = 1, enable_global_with_statement",
		} {
			refusedVerbatim(t, e, mode, tablerefOpts(si), sql)
		}
	}
}

// In dynamic mode a refused setting without a value is named by the setting
// refusal in whichever list of the parsed statement it stands and in any
// position of it; in a statement the parser keeps as text it is refused with
// the statement. A column, alias or table named settings starts no list, and
// the SHOW SETTINGS forms are unaffected.
func TestTableRef_ValuelessRefusedSettingInAnyList(t *testing.T) {
	e := newEngine(t)
	const s3 = "s3_allow_server_credentials_in_user_queries"
	for _, si := range []bool{false, true} {
		mode := map[bool]string{false: "dynamic", true: "dynamic+si"}[si]
		for _, sql := range []string{
			"CREATE TABLE db1.n (changed UInt8) ENGINE = MergeTree ORDER BY changed SETTINGS " + s3,
			"CREATE TABLE db1.n (v Bool) ENGINE = MergeTree ORDER BY v SETTINGS index_granularity = 8192 AS (SELECT a FROM db1.o) SETTINGS " + s3,
			"SELECT a FROM db1.o AS changed SETTINGS " + s3,
			"SELECT a FROM db1.o AS show SETTINGS " + s3,
			"SELECT a FROM (SELECT a FROM db1.o SETTINGS max_threads = 1) SETTINGS " + s3,
			"SELECT a FROM db1.o SETTINGS max_threads = 1 UNION ALL SELECT a FROM db1.o SETTINGS " + s3,
			"SELECT 1 AS settings FROM db1.o SETTINGS " + s3,
			// A dotted custom setting in front does not hide it.
			"CREATE TABLE db1.n (a UInt8) ENGINE = Log SETTINGS SQL_a.b = 1, " + s3,
			"CREATE TABLE db1.n (a UInt8) ENGINE = TinyLog SETTINGS SQL_a.b = 1, " + s3,
			"CREATE TABLE db1.n (a UInt8) ENGINE = StripeLog SETTINGS SQL_a.b.c = 1, " + s3,
			"CREATE TABLE db1.n (a UInt8) ENGINE = Log SETTINGS SQL_a.b = 1, " + s3 + " AS (SELECT a FROM db1.o)",
			"SELECT a FROM db1.o SETTINGS SQL_a.b = 1, " + s3,
			// A clause keyword as a part of the dotted name.
			"CREATE TABLE db1.n (a UInt8) ENGINE = TinyLog SETTINGS SQL_a.values = 1, " + s3,
			"CREATE TABLE db1.n (a UInt8) ENGINE = Log SETTINGS SQL_a.format.b = 1, " + s3,
			"CREATE TABLE db1.n (a UInt8) ENGINE = StripeLog SETTINGS SQL_a.union.b = 1, " + s3,
			"SELECT a FROM db1.o SETTINGS SQL_a.with = 1, " + s3,
			// Any position of the list, and each kind of list.
			"SELECT a FROM db1.o SETTINGS " + s3,
			"SELECT a FROM db1.o SETTINGS " + s3 + ", max_threads = 1",
			"SELECT a FROM db1.o SETTINGS max_threads = 1, " + s3 + ", max_block_size = 2",
			"SELECT a FROM db1.o WHERE a = 1 ORDER BY a SETTINGS max_threads = 1, " + s3,
			"SELECT a FROM (SELECT a FROM db1.o SETTINGS max_threads = 1, " + s3 + ")",
			"INSERT INTO db1.o SELECT a FROM db1.o SETTINGS max_threads = 1, " + s3,
			"INSERT INTO db1.o SETTINGS " + s3 + " VALUES (1)",
			"INSERT INTO db1.o SETTINGS max_threads = 1, " + s3 + " SELECT a FROM db1.o",
			"CREATE TABLE db1.n (a UInt8) ENGINE = MergeTree ORDER BY a SETTINGS " + s3 + ", index_granularity = 8192",
			"CREATE TABLE db1.n (a UInt8) ENGINE = MergeTree ORDER BY a SETTINGS index_granularity = 8192, " + s3 + ", index_granularity_bytes = 0",
		} {
			resp, err := doRewrite(e, sql, tablerefOpts(si))
			if err != nil || resp.GetCode() == pb.RewriteCode_Success {
				t.Errorf("%s: %q: got %v %s, want a refusal", mode, sql, err, resp.GetCode())
			} else if want := "table setting " + s3 + " is not accepted"; resp.GetMessage() != want {
				t.Errorf("%s: %q: message %q, want %q", mode, sql, resp.GetMessage(), want)
			}
		}
		// Kept as text by the parser: refused with the statement.
		for _, sql := range []string{
			"INSERT INTO db1.o (a) SETTINGS " + s3 + " VALUES (1)",
			"INSERT INTO db1.o (a) SETTINGS SQL_a.values = 1, " + s3 + " VALUES (1)",
			"INSERT INTO db1.o (a) SETTINGS " + s3 + " SELECT format cfg",
			"INSERT INTO db1.o (a) SETTINGS final, " + s3 + " SELECT format cfg",
			"SET " + s3,
			"SET max_threads = 1, " + s3,
			"SET " + s3 + " PARALLEL WITH SET max_threads = 1",
			"SET max_threads = 1, " + s3 + " PARALLEL WITH SET max_threads = 1",
			"SET SQL_a.values = 1, " + s3 + " PARALLEL WITH SET max_threads = 1",
			"SET max_threads = 1 PARALLEL WITH SET " + s3,
			"SET max_threads = 1 PARALLEL WITH SET " + s3 + ", max_threads = 1",
			"SET " + s3 + " PARALLEL WITH SELECT 1",
			"SET param_x = [1, 2], " + s3,
			"SET param_x = (1, 2), " + s3 + " PARALLEL WITH SET max_threads = 1",
			"INSERT INTO db1.o (a) SETTINGS param_x = [1, 2], " + s3 + " VALUES (1)",
			"INSERT INTO db1.o (a) SETTINGS " + s3 + " FROM db1.o SELECT a",
			"EXPLAIN SELECT a FROM db1.o SETTINGS max_threads = 1, " + s3,
			"ALTER TABLE db1.o DELETE WHERE a = 1 SETTINGS max_threads = 1, " + s3,
		} {
			if resp, err := doRewrite(e, sql, tablerefOpts(si)); err != nil || resp.GetCode() == pb.RewriteCode_Success {
				t.Errorf("%s: %q: got %v %s, want a refusal", mode, sql, err, resp.GetCode())
			}
		}
		acceptedAs(t, e, mode, tablerefOpts(si), "SELECT a AS settings, database FROM db1.o", "")
		// Ordinary words that are also names of refused, non-Bool settings.
		for _, sql := range []string{
			"SELECT id, sql_dialect FROM db1.settings ORDER BY id, sql_dialect",
			"SELECT a FROM db1.o WHERE settings['lang'] = 'en' GROUP BY a, sql_dialect",
			"CREATE TABLE db1.x1 (settings Map(String, String), sql_dialect String) ENGINE = MergeTree ORDER BY tuple()",
			"CREATE TABLE db1.x2 (settings String DEFAULT '', sql_dialect String) ENGINE = MergeTree ORDER BY settings",
			"CREATE TABLE db1.x3 (settings LowCardinality(String), enable_streaming_queries UInt8) ENGINE = MergeTree ORDER BY settings",
			"CREATE TABLE db1.n (settings UInt8, a UInt8, user_dialect UInt8) ENGINE = Memory",
			"CREATE TABLE db1.n (settings UInt8, a UInt8, dynamic_disk_allow_x UInt8) ENGINE = Memory",
			"CREATE TABLE db1.n (settings UInt8, enable_streaming_queries UInt8) ENGINE = Memory",
			"SELECT CAST((1,2,3) AS Tuple(settings UInt8, a UInt8, user_dialect UInt8))",
			"SELECT settings cfg, a + 1, user_dialect FROM db1.o",
			"SELECT settings cfg, a + 1, enable_streaming_queries FROM db1.o",
			"SELECT settings, a, user_dialect FROM db1.o",
			"SELECT settings cfg, t.a, user_dialect AS lang FROM db1.o AS t",
			"SELECT settings cfg, t.a, user_dialect, a + 1 FROM db1.o AS t",
			"SELECT settings s, a, user_dialect FROM db1.o",
			"SELECT settings s, user_dialect FROM db1.o UNION ALL SELECT 1, 2",
			"SELECT a FROM db1.settings s, db1.user_dialect",
			"SELECT a FROM db1.settings AS s, db1.t2, db1.enable_streaming_queries",
			"SELECT a FROM db1.settings enable_streaming_queries",
			"SELECT settings AS cfg, user_dialect FROM db1.o",
			"SELECT settings['lang'], user_dialect FROM db1.o",
			"SELECT settings AS cfg, enable_streaming_queries FROM db1.o",
			"SELECT t.settings, user_dialect FROM db1.o AS t",
			"SELECT a AS settings FROM db1.o ORDER BY a, enable_streaming_queries",
			"SELECT a FROM db1.o ORDER BY settings DESC, user_dialect",
			"SELECT a FROM db1.o WHERE settings IN (1, 2) ORDER BY a, user_dialect",
			"SELECT settings, count() FROM db1.o GROUP BY settings ORDER BY settings",
			"SELECT settings FROM db1.settings profile",
			"SELECT settings FROM db1.o ORDER BY settings",
			"SELECT t.settings, profile FROM db1.o AS t",
			"SELECT 1 AS settings, 2 AS profile",
			"INSERT INTO db1.o (settings, profile) VALUES (1, 2)",
			"CREATE TABLE db1.x (settings String, profile String) ENGINE = MergeTree ORDER BY settings",
		} {
			acceptedAs(t, e, mode, tablerefOpts(si), sql, "")
		}
		acceptedAs(t, e, mode, tablerefOpts(si), "SELECT a FROM db1.o AS show SETTINGS max_threads = 1", "")
	}
	for _, sql := range []string{"SHOW SETTINGS LIKE 'max%'", "SHOW CHANGED SETTINGS", "SHOW CHANGED SETTINGS LIKE 'a%'"} {
		acceptedAs(t, e, "dynamic", tablerefOpts(false), sql, "")
	}
	// Static mode and no rewrite at all do not apply the setting rules.
	for _, opts := range [][]*pb.RewriteOption{staticTableMapOpts(map[string]string{"db1.o": "p_o"}), nil} {
		for _, sql := range []string{
			"CREATE TABLE db1.n (settings UInt8, a UInt8, user_dialect UInt8) ENGINE = Memory",
			"SELECT CAST((1,2,3) AS Tuple(settings UInt8, a UInt8, user_dialect UInt8))",
			"SELECT settings cfg, a + 1, user_dialect FROM db1.o",
			"SELECT settings cfg, t.a, user_dialect AS lang FROM db1.o AS t",
			"SELECT settings cfg, t.a, user_dialect, a + 1 FROM db1.o AS t",
		} {
			acceptedAs(t, e, "static or no rewrite", opts, sql, "")
		}
	}
}
