package rewriter

import (
	"context"
	"testing"

	"github.com/housegate/rewriter-proto/gen/pb"
)

// RewriteSQLRequest.refuse_metadata_access: the opt-in metadata refusal for
// static-mode callers. The cases mirror rewriter-grpc's
// tests/static_metadata_access_test.cc.

// sentioRequest is the Sentio analytics engine's request shape: settings,
// limit, then a static TableNameRewrite with table_with_database_map and
// remote_table_map.
func sentioRequest(sql string, refuse bool) *pb.RewriteSQLRequest {
	return &pb.RewriteSQLRequest{
		Sql:                  sql,
		RefuseMetadataAccess: refuse,
		Options: []*pb.RewriteOption{
			{Op: pb.RewriteOp_SettingsRewrite, Value: &pb.RewriteOption_SettingsArgs{SettingsArgs: &pb.RewriteSettingsArgs{
				Settings: []*pb.RewriteSettingsArgs_Setting{{
					Key: "log_comment", Type: pb.SettingType_String,
					Value: &pb.RewriteSettingsArgs_Setting_StringValue{StringValue: "sig"},
				}},
			}}},
			{Op: pb.RewriteOp_LimitRewrite, Value: &pb.RewriteOption_LimitArgs{LimitArgs: &pb.RewriteLimitArgs{
				Value: &pb.RewriteLimitArgs_ForceLimit{ForceLimit: 1000},
			}}},
			{Op: pb.RewriteOp_TableNameRewrite, Value: &pb.RewriteOption_TableNameArgs{TableNameArgs: &pb.RewriteTableNameArgs{
				StaticArgs: &pb.RewriteTableStaticArgs{
					TableWithDatabaseMap: map[string]*pb.RewriteTableStaticArgs_TableWithDatabase{
						"Transfer": {Database: "sentio_proc_1", Table: "event_transfer_1"},
					},
					RemoteTableMap: map[string]*pb.RewriteTableStaticArgs_RemoteTable{
						"other.Transfer": {Addr: "chain-a:9000", Database: "sentio_proc_2", Table: "event_transfer_2", User: "reader", Password: "pw"},
					},
				},
			}}},
		},
	}
}

func metadataService(t *testing.T) *Service {
	t.Helper()
	return &Service{engine: newEngine(t)} // skips without POLYGLOT_SQL_FFI_PATH
}

func rewriteReq(t *testing.T, svc *Service, req *pb.RewriteSQLRequest) *pb.RewriteSQLResponse {
	t.Helper()
	resp, err := svc.Rewrite(context.Background(), req)
	if err != nil {
		t.Fatalf("%q: unexpected error: %v", req.GetSql(), err)
	}
	return resp
}

func expectMetadataRefused(t *testing.T, svc *Service, req *pb.RewriteSQLRequest) {
	t.Helper()
	resp := rewriteReq(t, svc, req)
	if resp.GetCode() != pb.RewriteCode_UnsupportedStatement || resp.GetMessage() != "metadata access is disabled" {
		t.Errorf("%q: got %v %q, want UnsupportedStatement %q", req.GetSql(), resp.GetCode(), resp.GetMessage(), "metadata access is disabled")
	}
	if resp.GetSqlAfterRewrite() != req.GetSql() {
		t.Errorf("%q: sql_after_rewrite %q, want the input echoed", req.GetSql(), resp.GetSqlAfterRewrite())
	}
	if len(resp.GetTableRewrites()) != 0 || len(resp.GetOriginalAccessedTables()) != 0 {
		t.Errorf("%q: a refusal carries no rewrite maps", req.GetSql())
	}
	if !resp.GetMetadataAccessRefusalApplied() {
		t.Errorf("%q: metadata_access_refusal_applied not set", req.GetSql())
	}
}

func TestStaticMetadataAccess_MetadataReadsAreRefused(t *testing.T) {
	svc := metadataService(t)
	refused := []string{
		// The metadata databases, in every read position.
		"SELECT * FROM system.tables",
		"SELECT 1 FROM system.one",
		"SELECT * FROM system.numbers LIMIT 3",
		"SELECT * FROM system.query_log",
		"SELECT * FROM `system`.`columns`",
		"SELECT * FROM SYSTEM.USERS",
		"SELECT * FROM information_schema.columns",
		"SELECT * FROM INFORMATION_SCHEMA.TABLES",
		"SELECT * FROM (SELECT * FROM system.users)",
		"SELECT * FROM Transfer UNION ALL SELECT * FROM system.query_log",
		"SELECT metadata.name FROM Transfer JOIN system.tables AS metadata ON 1",
		"WITH metadata AS (SELECT name FROM system.tables) SELECT * FROM metadata",
		"SELECT * FROM Transfer WHERE `from` IN (SELECT name FROM system.tables)",
		"SELECT * FROM numbers(1) WHERE 1 IN system.users",
		"SELECT (SELECT count() FROM system.processes) AS n",
		"SELECT * FROM view(SELECT * FROM system.query_log)",
		"SELECT name, row_number() OVER w FROM Transfer WINDOW w AS (ORDER BY (SELECT 1 FROM system.one))",
		"EXPLAIN SELECT * FROM system.tables",
		// Table functions and engines that can reach them.
		"SELECT * FROM remote('localhost:9000', 'system', 'tables')",
		"SELECT * FROM remote('localhost:9000', system.query_log)",
		"SELECT * FROM remote('localhost:9000', concat('sys', 'tem'), 'query_log')",
		"SELECT * FROM remote('localhost:9000')",
		"SELECT * FROM remote(my_collection, table='query_log', database='system')",
		"SELECT * FROM remoteSecure('localhost:9440', 'system', 'columns')",
		"SELECT * FROM cluster('default')",
		"SELECT * FROM clusterAllReplicas('default', 'system', 'users')",
		"SELECT * FROM merge('system', '^tables$')",
		"SELECT * FROM merge('^tables$')",
		"SELECT * FROM merge(REGEXP('system'), '^query_log$')",
		"SELECT * FROM loop(system.query_log)",
		"SELECT * FROM loop(query_log)",
		"SELECT * FROM mergeTreeIndex('system', 'columns')",
		"SELECT * FROM mergeTreeAnalyzeIndexes(system, query_log, 1)",
		"CREATE TABLE copy ENGINE = Merge('system', '^query_log$')",
		"SELECT * FROM mysql(my_collection)",
		"SELECT * FROM mysql('127.0.0.1:9004', 'system', 'query_log', 'u', 'p')",
		"SELECT * FROM postgresql('127.0.0.1:9005', 'information_schema', 'tables', 'u', 'p')",
		"SELECT * FROM jdbc('datasource', 'system', 'users')",
		"CREATE TABLE copy (a UInt8) ENGINE = Distributed('default', 'system', 'query_log')",
		// String lookups.
		"SELECT dictGet('system.x', 'a', 1)",
		"SELECT dictGet(concat('sys', 'tem.x'), 'a', 1)",
		"SELECT * FROM dictionary('system.x')",
		"SELECT joinGet('system.t', 'a', 1)",
		"SELECT naiveBayesClassifier('system.model', 'text')",
		"SELECT hasColumnInTable('system', 'users', 'name')",
		"SELECT hasColumnInTable('host', 'default', 't', 'c')",
		// Statements over them.
		"SHOW TABLES",
		"SHOW TABLES FROM system",
		"SHOW DATABASES",
		"SHOW DICTIONARIES",
		"SHOW CLUSTERS",
		"SHOW MERGES",
		"SHOW FILESYSTEM CACHES",
		"SHOW QUOTAS",
		"SHOW GRANTS FOR default",
		"SHOW INDEXES FROM tables FROM system",
		"SHOW CREATE DATABASE system",
		"DROP DATABASE system",
		"ALTER TABLE leak MOVE PARTITION 1 TO TABLE system.query_log",
		"ALTER TABLE leak REPLACE PARTITION 1 FROM system.query_log",
		"SHOW SETTINGS LIKE 'max%'",
		"SHOW PROCESSLIST",
		"SHOW USERS",
		"SHOW ROLES",
		"SHOW GRANTS",
		"SHOW ACCESS",
		"SHOW CREATE USER default",
		"SHOW FUNCTIONS",
		"SHOW ENGINES",
		"SHOW SETTING max_threads",
		"SHOW PRIVILEGES",
		"SHOW COLUMNS FROM tables FROM system",
		"SHOW CREATE TABLE system.tables",
		"DESCRIBE TABLE system.tables",
		"EXISTS TABLE system.tables",
		"USE system",
		"USE `INFORMATION_SCHEMA`",
		"DROP TABLE system.tables",
		"INSERT INTO system.query_log VALUES (1)",
		"CREATE TABLE copy AS system.query_log",
		"RENAME TABLE system.query_log TO leak",
		"EXCHANGE TABLES leak AND system.query_log",
		// Calls and bare names that reveal the deployment.
		"SELECT version()",
		"SELECT VeRsIoN()",
		"SELECT currentDatabase(), 1",
		"SELECT * FROM (SELECT currentUser())",
		"SELECT currentUser",
		"SELECT CURRENT_USER",
		"SELECT user()",
		"SELECT hostName()",
		"SELECT FQDN()",
		"SELECT serverUUID()",
		"SELECT getMacro('shard')",
		"WITH metadata AS (SELECT hostName()) SELECT * FROM metadata",
	}
	for _, sql := range refused {
		expectMetadataRefused(t, svc, sentioRequest(sql, true))
	}
}

func TestStaticMetadataAccess_OrdinaryReadsAreAccepted(t *testing.T) {
	svc := metadataService(t)
	accepted := []string{
		"SELECT * FROM Transfer",
		"SELECT * FROM `other.Transfer`",
		"SELECT * FROM Transfer AS a JOIN `other.Transfer` AS b ON a.x = b.x",
		"SELECT number FROM numbers(10)",
		"SELECT * FROM remote('evil:9000', default.t)",
		"SELECT * FROM merge('sentio_proc_1', '^event_')",
		"SELECT * FROM mysql('db:3306', 'shop', 'orders', 'u', 'p')",
		"SELECT * FROM jdbc('datasource', 'shop', 'orders')",
		"SELECT * FROM odbc('DSN=x', 'shop', 'orders')",
		"SELECT * FROM mongodb('db:27017', 'shop', 'orders', 'u', 'p', 'a Int64')",
		"SELECT dictGet('sentio_proc_1.d', 'a', 1)",
		"SELECT dictGet('d', 'a', 1)",
		"SELECT hasColumnInTable('sentio_proc_1', 't', 'c')",
		"SELECT user FROM project_users",
		"SELECT displayName(), timezone(), uptime()",
		"SELECT 'system.tables', 'version()' FROM Transfer",
		"SELECT * FROM system_backup.t",
		"SELECT toDecimal256(value, 18) FROM Transfer WHERE `from` IN ('a', 'b')",
		// A string or an upper-case name that only spells the virtual column,
		// and braces that are not an Identifier parameter.
		"SELECT '_database', `_DATABASE`, '{f:Identifier}' FROM Transfer",
		"SELECT {n:UInt8}, map('a', 1) FROM Transfer",
		// Statements whose text no structured walk reads, without a reader call.
		"EXPLAIN SELECT * FROM Transfer",
		"DESCRIBE TABLE Transfer",
		"ALTER TABLE Transfer UPDATE x = 1 WHERE 1",
		"ALTER TABLE Transfer DELETE WHERE x IN (1, 2)",
		"CREATE TABLE copy ENGINE = Memory EMPTY AS SELECT * FROM Transfer",
		// External connectors and engines in the exact form that names a
		// plain database and table.
		"SELECT * FROM postgresql('db:5432', 'shop', 'orders', 'u', 'p')",
		"SELECT * FROM postgresql('db:5432', 'shop', 'orders', 'u', 'p', 'public')",
		"SELECT * FROM mysql('db:3306', 'shop', 'my_orders', 'u', 'p')",
		"SELECT * FROM mongodb('db:27017', 'shop', 'orders', 'u', 'p')",
		"CREATE TABLE copy (a UInt8) ENGINE = MySQL('db:3306', 'shop', 'orders', 'u', 'p')",
		"CREATE TABLE copy (a UInt8) ENGINE = PostgreSQL('db:5432', 'shop', 'orders', 'u', 'p')",
		"CREATE TABLE copy (a UInt8) ENGINE = JDBC('datasource', 'shop', 'orders')",
		"CREATE TABLE copy (a UInt8) ENGINE = MongoDB('db:27017', 'shop', 'orders', 'u', 'p')",
		"CREATE TABLE copy (a UInt8) ENGINE = Dictionary('shop.d')",
		"CREATE TABLE copy (a UInt8) ENGINE = MergeTree ORDER BY a",
		// A raw statement that names no metadata database and calls no reader.
		"CREATE ROW POLICY p ON Transfer USING x = 'system' TO ALL",
		"ALTER ROW POLICY p ON Transfer USING x = 1",
		// A map literal whose key is a string is not an Identifier parameter.
		"SELECT {'a': Identifier} FROM Transfer",
		// SHOW COLUMNS / INDEX with its modifiers is still judged by target.
		"SHOW FULL COLUMNS FROM Transfer",
		"SHOW EXTENDED FULL COLUMNS FROM Transfer",
		"SHOW EXTENDED INDEX FROM Transfer",
		// Ordinary settings, and names that only resemble the metadata databases.
		"SELECT * FROM Transfer SETTINGS max_threads = 1",
		"SET max_threads = 1",
		"SELECT x.system FROM Transfer AS x",
		"SELECT * FROM Transfer WHERE host = 'system.tables'",
		"SELECT dictGet('sentio_proc_1.d', 'system', 1)",
		"CREATE ROW POLICY p ON Transfer USING x = 1 TO CURRENT_USER",
		// Arguments that are not a database or "[db.]name" slot are data: a
		// regex, a password, an address, a table that is named system.
		"SELECT * FROM merge('sentio_proc_1', '^event_\\d+$')",
		"SELECT * FROM mysql('db:3306', 'shop', 'orders', 'u', 'pw\"1')",
		"SELECT * FROM remote('localhost:9000', 'sentio_proc_1', 'system')",
		"SELECT * FROM remote('system-ch:9000', 'sentio_proc_1', 't', 'u', 'p`\"/*x')",
		"SELECT * FROM remote('system.internal:9000', sentio_proc_1.t)",
		"CREATE TABLE copy (a UInt8) ENGINE = Merge('sentio_proc_1', '^e\\d$')",
		"SELECT dictGet('sentio_proc_1.d', '/* . */ a', 1)",
		// Inline data of an INSERT … FORMAT is not SQL.
		"INSERT INTO Transfer FORMAT JSONEachRow\n{\"a\": 1}",
		"INSERT INTO Transfer FORMAT JSONEachRow {\"a\": \"{0:Identifier} system.tables _database\"}",
		"INSERT INTO Transfer FORMAT CSV\n1,2",
		"INSERT INTO Transfer FORMAT CSV\nit's, system.tables",
		"INSERT INTO Transfer FORMAT Native;",
		"INSERT INTO Transfer FORMAT Values (1, 'a')",
	}
	for _, sql := range accepted {
		resp := rewriteReq(t, svc, sentioRequest(sql, true))
		if resp.GetCode() != pb.RewriteCode_Success {
			t.Errorf("%q: got %v %q, want Success", sql, resp.GetCode(), resp.GetMessage())
		}
		if !resp.GetMetadataAccessRefusalApplied() {
			t.Errorf("%q: metadata_access_refusal_applied not set", sql)
		}
	}
}

func TestStaticMetadataAccess_WithoutTheFlagStaticModeIsUnchanged(t *testing.T) {
	svc := metadataService(t)
	for _, sql := range []string{"SELECT * FROM system.tables", "SELECT version()"} {
		off := rewriteReq(t, svc, sentioRequest(sql, false))
		if off.GetCode() != pb.RewriteCode_Success {
			t.Errorf("%q without the flag: got %v %q, want Success", sql, off.GetCode(), off.GetMessage())
		}
		if off.GetMetadataAccessRefusalApplied() {
			t.Errorf("%q without the flag: metadata_access_refusal_applied set", sql)
		}
	}
}

func TestStaticMetadataAccess_RewriteOptionsCannotIntroduceAMetadataRead(t *testing.T) {
	svc := metadataService(t)
	staticArgs := func(req *pb.RewriteSQLRequest) *pb.RewriteTableStaticArgs {
		return req.GetOptions()[2].GetTableNameArgs().GetStaticArgs()
	}
	// A table map whose target is a metadata table.
	req := sentioRequest("SELECT * FROM Transfer", true)
	staticArgs(req).TableWithDatabaseMap["Transfer"] = &pb.RewriteTableStaticArgs_TableWithDatabase{Database: "system", Table: "query_log"}
	expectMetadataRefused(t, svc, req)
	// A remote map entry that addresses a metadata database.
	req = sentioRequest("SELECT * FROM `other.Transfer`", true)
	staticArgs(req).RemoteTableMap["other.Transfer"].Database = "system"
	expectMetadataRefused(t, svc, req)
	// An injected CTE body that reads one, or reveals the deployment.
	for _, body := range []string{"SELECT name FROM system.tables", "SELECT currentDatabase() AS db"} {
		req := sentioRequest("SELECT * FROM leak", true)
		req.Options = append(req.Options, &pb.RewriteOption{
			Op: pb.RewriteOp_CommonTableExprRewrite,
			Value: &pb.RewriteOption_CommonTableExprArgs{CommonTableExprArgs: &pb.RewriteCommonTableExprArgs{
				CteMap: map[string]*pb.RewriteCommonTableExprArgs_CommonTableExpr{"leak": {Alias: "leak", Sql: body}},
			}},
		})
		expectMetadataRefused(t, svc, req)
	}
}

func TestStaticMetadataAccess_EveryResponsePathAcknowledgesTheFlag(t *testing.T) {
	svc := metadataService(t)
	for _, sql := range []string{"SELEC * FROM Transfer", "", "SELECT * FROM system.one"} {
		resp := rewriteReq(t, svc, sentioRequest(sql, true))
		if resp.GetCode() == pb.RewriteCode_Success {
			t.Errorf("%q: got Success", sql)
		}
		if !resp.GetMetadataAccessRefusalApplied() {
			t.Errorf("%q: metadata_access_refusal_applied not set", sql)
		}
	}
	// No table option at all (Sentio's cursor path).
	expectMetadataRefused(t, svc, &pb.RewriteSQLRequest{Sql: "SELECT * FROM system.tables", RefuseMetadataAccess: true})
}

func TestStaticMetadataAccess_AppliesInDynamicModeToo(t *testing.T) {
	svc := metadataService(t)
	// system.settings is on the dynamic-mode allowlist; the flag refuses it.
	req := &pb.RewriteSQLRequest{
		Sql:                  "SELECT * FROM system.settings",
		RefuseMetadataAccess: true,
		Options:              dynOpts(map[string]string{"tenant1": "physical_db"}, nil),
	}
	expectMetadataRefused(t, svc, req)
}

// The gaps closed here are forms the structured checks did not read: an
// Identifier parameter (its value is not in the request), the `_database`
// virtual column, a CREATE TABLE … EMPTY AS SELECT body, a reader call in
// text the engine keeps opaque, and the short external-connector forms.
func TestStaticMetadataAccess_FormsOutsideTheStructuredWalkAreRefused(t *testing.T) {
	svc := metadataService(t)
	refused := []string{
		// Identifier query parameters, in any position.
		"SELECT * FROM {db:Identifier}.{t:Identifier}",
		"SELECT * FROM {t:Identifier}",
		"SELECT {f:Identifier}",
		"SELECT {f:Identifier} FROM Transfer",
		"SELECT {\n f :\tIdentifier } FROM Transfer",
		"SELECT arrayMap({f:Identifier}, [1]) FROM Transfer",
		"DESCRIBE TABLE {db:Identifier}.{t:Identifier}",
		"SHOW CREATE TABLE {t:Identifier}",
		"ALTER TABLE Transfer UPDATE s = {f:Identifier} WHERE 1",
		"ALTER TABLE Transfer DELETE WHERE {f:Identifier} LIKE 'p%'",
		"INSERT INTO Transfer SELECT {f:Identifier}",
		// The virtual column holding the physical database name.
		"SELECT _database FROM Transfer",
		"SELECT `_database` FROM Transfer",
		"SELECT t._database FROM Transfer AS t",
		"SELECT * FROM Transfer WHERE _database LIKE 'p%'",
		"SELECT * FROM Transfer ORDER BY _database",
		"ALTER TABLE Transfer UPDATE s = _database WHERE 1",
		"ALTER TABLE Transfer DELETE WHERE _database LIKE 'p%'",
		"INSERT INTO Transfer SELECT _database FROM Transfer",
		"SELECT * FROM Transfer SETTINGS asterisk_include_virtual_columns = 1",
		// CREATE TABLE … EMPTY AS SELECT: the body is read too.
		"CREATE TABLE copy ENGINE = Memory EMPTY AS SELECT * FROM system.tables",
		"CREATE TABLE copy ENGINE = Memory EMPTY AS SELECT * FROM information_schema.columns",
		"CREATE TABLE copy ENGINE = Memory EMPTY AS SELECT * FROM merge('system', '^tables$')",
		"CREATE TABLE copy ENGINE = Memory EMPTY AS SELECT dictGet('system.x', 'a', 1)",
		"CREATE TABLE copy ENGINE = Memory\nEMPTY\tAS SELECT name FROM system.tables",
		"CREATE TABLE copy ENGINE = Memory EMPTY AS SELECT currentDatabase()",
		// A reader call in text the engine keeps opaque.
		"DESCRIBE TABLE merge('system', 'tables')",
		"DESCRIBE merge('system', '^tables$')",
		"DESC remote('localhost:9000', 'system', 'tables')",
		"EXPLAIN SELECT * FROM merge('system', 'tables')",
		"EXPLAIN SELECT * FROM `merge`('system', 'tables')",
		"EXPLAIN SELECT dictGet(concat('sys', 'tem.x'), 'a', 1)",
		"EXPLAIN SELECT * FROM loop(query_log)",
		"ALTER TABLE Transfer UPDATE x = hasColumnInTable('system', 'tables', 'name') WHERE 1",
		"ALTER TABLE Transfer UPDATE x = dictGet('system.x', 'a', 1) WHERE 1",
		"ALTER TABLE Transfer UPDATE x = joinGet(concat('sys', 'tem.t'), 'a', 1) WHERE 1",
		"ALTER TABLE Transfer DELETE WHERE x IN (SELECT 1 FROM merge('system', 'tables'))",
		"ALTER TABLE Transfer DELETE WHERE x IN (SELECT 1 FROM clusterAllReplicas('default', 'system', 'users'))",
		"ALTER TABLE Transfer DELETE WHERE dictGet(concat('sys', 'tem.x'), 'a', 1) = 1",
		"ALTER TABLE Transfer MODIFY COLUMN x UInt8 DEFAULT dictGet('system.x', 'a', 1)",
		"INSERT INTO Transfer (col) SETTINGS max_threads = 1 SELECT name FROM merge('system', 'tables')",
		"INSERT INTO Transfer (col) SETTINGS max_threads = 1 SELECT dictGet('system.x', 'a', 1)",
		// External connectors whose short form names no database.
		"SELECT * FROM jdbc('datasource', 'orders')",
		"SELECT * FROM jdbc('datasource', 'SELECT * FROM system.query_log')",
		"SELECT * FROM jdbc('datasource')",
		"SELECT * FROM odbc('DSN=x', 'orders')",
		"SELECT * FROM mongodb('mongodb://host/system', 'users', 'a Int64')",
		"SELECT * FROM jdbc('datasource', concat('sys', 'tem'), 'users')",
		"SELECT * FROM mongodb('db:27017', concat('sys', 'tem'), 'users', 'u', 'p', 'a Int64')",
		"SELECT * FROM mongodb('db:27017', 'system', 'users', 'u', 'p', 'a Int64')",
		// SHOW COLUMNS / INDEX of a metadata database, whatever the table half is.
		"SHOW COLUMNS FROM system.1",
		"SHOW INDEX FROM information_schema.'tables'",
	}
	for _, sql := range refused {
		expectMetadataRefused(t, svc, sentioRequest(sql, true))
	}
}

// Forms the first pass of the opaque and connector checks still let through:
// Identifier parameters whose name is not an identifier, statements Polyglot
// keeps as raw SQL, table engines that read another table, and external
// connectors outside the one form that names their database.
func TestStaticMetadataAccess_ParameterNamesRawStatementsEnginesAndConnectorForms(t *testing.T) {
	svc := metadataService(t)
	refused := []string{
		// Identifier parameters named by a number, a leading digit or `$`.
		"SELECT * FROM {a$b:Identifier}.{c$d:Identifier}",
		"DESCRIBE TABLE {0:Identifier}.{1:Identifier}",
		"DESCRIBE TABLE {0 :\tIdentifier}",
		"SELECT {0:Identifier} FROM Transfer",
		"SELECT {1a:Identifier} FROM Transfer",
		"SELECT {$a:Identifier} FROM Transfer",
		"SELECT arrayMap({0:Identifier}, [1]) FROM Transfer",
		"ALTER TABLE Transfer UPDATE s = {0:Identifier} WHERE 1",
		"ALTER TABLE Transfer DELETE WHERE {a$b:Identifier} = 1",
		"INSERT INTO Transfer (col) SETTINGS max_threads = 1 SELECT {0:Identifier}",
		// Raw statements.
		"CREATE ROW POLICY p ON system.tables USING 1 TO ALL",
		"CREATE ROW POLICY p ON `system`.* USING 1 TO ALL",
		"CREATE ROW POLICY p ON INFORMATION_SCHEMA.tables USING 1 TO ALL",
		"ALTER ROW POLICY p ON system.tables USING 1",
		"CREATE ROW POLICY p ON Transfer USING dictGet(concat('sys','tem.x'),'a',1) = 1 TO ALL",
		"CREATE ROW POLICY p ON Transfer USING hasColumnInTable('system','tables','name') = 1 TO ALL",
		"CREATE ROW POLICY p ON Transfer USING x IN (SELECT 1 FROM merge('system', 'tables')) TO ALL",
		"CREATE ROW POLICY p ON Transfer USING _database = 'x' TO ALL",
		// clickhouse(…), as a table function and as an engine.
		"SELECT * FROM clickhouse('localhost:9000','system','tables')",
		"SELECT * FROM ClickHouse('localhost:9000','shop','orders')",
		"EXPLAIN SELECT * FROM clickhouse('localhost:9000','system','tables')",
		"CREATE TABLE copy (a UInt8) ENGINE = ClickHouse('h:9000', 'system', 'users')",
		// Table engines that read another table.
		"CREATE TABLE copy (a UInt8) ENGINE = Dictionary('system.x')",
		"CREATE TABLE copy (a UInt8) ENGINE = Dictionary(concat('sys', 'tem.x'))",
		"CREATE TABLE copy (a UInt8) ENGINE = JDBC('ds', 'system', 'users')",
		"CREATE TABLE copy (a UInt8) ENGINE = JDBC('ds', 'users')",
		"CREATE TABLE copy (a UInt8) ENGINE = ODBC('ds', 'system', 'users')",
		"CREATE TABLE copy (a UInt8) ENGINE = MongoDB('h:27017', 'system', 'users', 'u', 'p')",
		"CREATE TABLE copy (a UInt8) ENGINE = MongoDB('mongodb://h/system', 'users')",
		"CREATE TABLE copy (a UInt8) ENGINE = MySQL('h:3306', 'system', 'users', 'u', 'p')",
		"CREATE TABLE copy (a UInt8) ENGINE = MySQL(my_collection)",
		"CREATE TABLE copy (a UInt8) ENGINE = PostgreSQL('h:5432', 'system', 'users', 'u', 'p')",
		"CREATE TABLE copy (a UInt8) ENGINE = PostgreSQL('h:5432', 'shop', 'users', 'u', 'p', 'information_schema')",
		"CREATE MATERIALIZED VIEW mv ENGINE = MySQL('h:3306', 'system', 'users', 'u', 'p') AS SELECT 1 AS a",
		// mysql / postgresql outside the exact positional form.
		"SELECT * FROM mysql('h:3306', 'shop', 'orders')",
		"SELECT * FROM mysql('h:3306', 'shop', 'orders', 'u')",
		"SELECT * FROM mysql('h:3306', 'shop', 'orders', 'u', 'p', 1)",
		"SELECT * FROM mysql('h:3306', 'shop', 'orders', 'u', 'p', 1, 'x = 1')",
		"SELECT * FROM mysql('h:3306', 'shop', 'SELECT * FROM system.users', 'u', 'p')",
		"SELECT * FROM mysql('h:3306', 'shop', 'system.users', 'u', 'p')",
		"SELECT * FROM mysql('h:3306', '', 'users', 'u', 'p')",
		"SELECT * FROM mysql('h:3306', 'shop', 'orders', 'u', concat('p', ''))",
		"SELECT * FROM postgresql('h:5432', 'shop', 'orders')",
		"SELECT * FROM postgresql('h:5432', 'shop', 'orders', 'u', 'p', 'system')",
		"SELECT * FROM postgresql('h:5432', 'shop', 'orders', 'u', 'p', 'a.b')",
		"SELECT * FROM postgresql('h:5432', 'shop', 'orders', 'u', 'p', 'public', 'ON CONFLICT DO NOTHING')",
		// jdbc / odbc names are search patterns: `_` matches any character.
		"SELECT * FROM jdbc('datasource', 'syst_m', 'users')",
		"SELECT * FROM odbc('DSN=x', 'shop', 'us_rs')",
		"SELECT * FROM mongodb('db:27017', 'shop', 'orders', 'u', concat('p', ''))",
		"SELECT * FROM mongodb('db:27017', 'shop', 'orders', 'u')",
	}
	for _, sql := range refused {
		expectMetadataRefused(t, svc, sentioRequest(sql, true))
	}
}

// Positions and spellings the checks read through one rule each: a semicolon
// ahead of the statement, a metadata database as a qualifier anywhere, a
// "[db.]name" string argument as ClickHouse's lexer reads it, a deployment
// identity name in a raw statement, ExternalDistributed, and the settings
// that carry SQL or switch the database.
func TestStaticMetadataAccess_ChokePoints(t *testing.T) {
	svc := metadataService(t)
	refused := []string{
		// A semicolon ahead of the statement hides its head.
		"; SHOW TABLES",
		"; SHOW USERS",
		"; USE system",
		";; DESCRIBE FILESYSTEM CACHE 'x'",
		// A metadata database as a qualifier, in any position.
		"WITH system.users AS u SELECT 1 IN u",
		"SELECT system.tables.name FROM Transfer",
		"SELECT * FROM Transfer WHERE x IN (SELECT 1 FROM `system` . one)",
		"GRANT SELECT ON system.* TO u",
		"SELECT information_schema.tables.table_name FROM Transfer",
		// "[db.]name" strings are lexed as SQL.
		"SELECT * FROM dictionary('\"system\".\"x\"')",
		"SELECT * FROM dictionary(' system.x ')",
		"SELECT * FROM dictionary('system/**/.x')",
		"SELECT * FROM dictionary('`system`.x')",
		"CREATE TABLE copy (a UInt8) ENGINE = Dictionary('\"system\".\"x\"')",
		"SELECT * FROM remote('localhost:9000', '\"system\".\"tables\"')",
		"SELECT * FROM remote('localhost:9000', ' system.tables ')",
		"SELECT * FROM remote('localhost:9000', ' system ', 'tables')",
		"SELECT * FROM loop('\"system\".\"one\"')",
		"SELECT * FROM merge('\"system\"', '^tables$')",
		"SELECT * FROM mergeTreeIndex(' system ', 'columns')",
		"SELECT dictGet(' system.x ', 'a', 1)",
		"SELECT dictGet('\"system\".x', 'a', 1)",
		"SELECT joinGet('`system`.t', 'a', 1)",
		"SELECT hasColumnInTable(' system ', 'tables', 'name')",
		"CREATE TABLE copy ENGINE = Merge('\"system\"', '^query_log$')",
		"CREATE TABLE copy (a UInt8) ENGINE = Distributed('default', ' system ', 'query_log')",
		"CREATE TABLE copy (a UInt8) ENGINE = Buffer('`system`', 'query_log', 1, 1, 1, 1, 1, 1, 1)",
		// Deployment identity names in a raw statement.
		"CREATE ROW POLICY p ON Transfer USING session_user = 'default' TO ALL",
		"CREATE ROW POLICY p ON Transfer USING current_user = 'default' TO ALL",
		"CREATE ROW POLICY p ON Transfer USING currentDatabase = 'x' TO ALL",
		"CREATE ROW POLICY p ON Transfer USING has(arrayMap(currentSchemas, [true]), 'x') TO ALL",
		"CREATE ROW POLICY p ON Transfer USING currentUser() = 'default' TO ALL",
		"ALTER ROW POLICY p ON Transfer USING SESSION_USER = 'default'",
		// ExternalDistributed wraps the connector engines.
		"CREATE TABLE copy (a UInt8) ENGINE = ExternalDistributed('MySQL', '127.0.0.1:9004', 'system', 'users', 'u', 'p')",
		"CREATE TABLE copy (a UInt8) ENGINE = ExternalDistributed('PostgreSQL', my_collection)",
		"CREATE TABLE copy (a UInt8) ENGINE = ExternalDistributed('MySQL', 'h:3306', 'shop', 'orders', 'u', 'p')",
		// Settings that carry SQL, switch the database or the analyzer.
		"SELECT * FROM Transfer SETTINGS additional_result_filter = '1 IN (SELECT count() FROM system.users)'",
		"SELECT * FROM Transfer SETTINGS additional_table_filters = {'Transfer': '1 IN (SELECT 1 FROM system.users)'}",
		"SELECT * FROM users SETTINGS database = 'system'",
		"SELECT * FROM Transfer SETTINGS max_threads = 1, `database` = 'x'",
		"SELECT * FROM Transfer SETTINGS select = '_database'",
		"SELECT * FROM Transfer SETTINGS filter = 'x IN (SELECT 1 FROM t)'",
		"SELECT * FROM Transfer SETTINGS dialect = 'kusto'",
		"SELECT * FROM Transfer SETTINGS enable_analyzer = 0",
		"SELECT * FROM (SELECT * FROM Transfer SETTINGS database = 'system')",
		"INSERT INTO Transfer SETTINGS database = 'system' VALUES (1)",
		"SET database = 'system'",
		"SET DATABASE = 'system'",
		"SET max_threads = 1, database = 'system'",
		"SET additional_result_filter = 'x IN (SELECT 1 FROM system.users)'",
		"SET enable_analyzer = 0",
		"SET dialect = 'prql'",
	}
	for _, sql := range refused {
		resp := rewriteReq(t, svc, sentioRequest(sql, true))
		if resp.GetCode() == pb.RewriteCode_Success {
			t.Errorf("%q: got Success %q, want a refusal", sql, resp.GetSqlAfterRewrite())
		}
		if resp.GetSqlAfterRewrite() != sql || !resp.GetMetadataAccessRefusalApplied() {
			t.Errorf("%q: a refusal echoes the input and acknowledges the flag", sql)
		}
	}
}

// The string check applies to the argument that names the database or the
// "[db.]name" only, where it must be spelled plainly; engine-only readers are
// refused in opaque text like the others; and an INSERT's statement part is
// still judged when its inline data is not.
func TestStaticMetadataAccess_ReaderSlotsEnginesAndInsertData(t *testing.T) {
	svc := metadataService(t)
	refused := []string{
		// A "[db.]name" string whose dot is not a qualifier's, or whose
		// database is not plainly spelled.
		"SELECT * FROM loop('/* . */ query_log')",
		"SELECT * FROM dictionary('/* . */ x')",
		"SELECT * FROM dictionary('\"x.y\"')",
		"SELECT * FROM dictionary('`x.y`')",
		"SELECT * FROM remote('localhost:9000', '/* . */ query_log')",
		"CREATE TABLE copy (a UInt8) ENGINE = Dictionary('/* . */ x')",
		"SELECT dictGet('/* . */ x', 'a', 1)",
		"SELECT dictGet('\"x.y\"', 'a', 1)",
		"SELECT joinGet('a.b.c', 'a', 1)",
		// A database slot that is empty, a comment, or not plainly spelled.
		"SELECT * FROM remote('localhost:9000', '/**/', 'tables')",
		"SELECT * FROM remote('localhost:9000', '', 'tables')",
		"SELECT * FROM remote('localhost:9000', ' ', 'tables')",
		"SELECT * FROM cluster('c', '-- x', 'tables')",
		"SELECT * FROM merge('/**/', '^tables$')",
		"CREATE TABLE copy (a UInt8) ENGINE = Distributed('default', '/**/', 'query_log')",
		"CREATE TABLE copy (a UInt8) ENGINE = Buffer('/**/', 'query_log', 1, 1, 1, 1, 1, 1, 1)",
		"SELECT hasColumnInTable('/**/', 'tables', 'name')",
		// Engine-only readers in text no structured walk reads.
		"REPLACE TABLE dummy (name String) ENGINE = ExternalDistributed('MySQL', '127.0.0.1:9004', 'system', 'users', 'u', 'p')",
		"REPLACE TABLE dummy (name String) ENGINE = Distributed('default', 'system', 'users')",
		"REPLACE TABLE dummy (name String) ENGINE = Distributed('default', 'shop', 'users')",
		"REPLACE TABLE dummy (name String) ENGINE = Buffer('system', 'users', 1, 1, 1, 1, 1, 1, 1)",
		"REPLACE TABLE dummy (name String) ENGINE = Merge('system', '^users$')",
		"REPLACE TABLE dummy (name String) ENGINE = MySQL('h:3306', 'system', 'users', 'u', 'p')",
		"REPLACE TABLE dummy (name String) ENGINE = Dictionary('system.x')",
		"CREATE TABLE copy EMPTY AS dummy ENGINE = Distributed('default', 'system', 'users')",
		"CREATE TABLE copy EMPTY AS dummy ENGINE = Buffer('system', 'users', 1, 1, 1, 1, 1, 1, 1)",
		"SELECT * FROM distributed('default', 'system', 'users')",
		// The statement part of an INSERT … FORMAT is still judged.
		"INSERT INTO system.x FORMAT CSV\n1",
		"INSERT INTO Transfer SETTINGS database = 'system' FORMAT CSV\n1",
		"INSERT INTO Transfer FORMAT Values (version())",
		"INSERT INTO Transfer FORMAT Values ((SELECT count() FROM system.tables))",
	}
	for _, sql := range refused {
		resp := rewriteReq(t, svc, sentioRequest(sql, true))
		if resp.GetCode() == pb.RewriteCode_Success {
			t.Errorf("%q: got Success %q, want a refusal", sql, resp.GetSqlAfterRewrite())
		}
		if !resp.GetMetadataAccessRefusalApplied() {
			t.Errorf("%q: metadata_access_refusal_applied not set", sql)
		}
	}
	// A plain engine in the same statement kinds is not a reader.
	for _, sql := range []string{"REPLACE TABLE dummy (name String) ENGINE = MergeTree ORDER BY name"} {
		if resp := rewriteReq(t, svc, sentioRequest(sql, true)); resp.GetCode() != pb.RewriteCode_Success {
			t.Errorf("%q: got %v %q, want Success", sql, resp.GetCode(), resp.GetMessage())
		}
	}
}

// The check runs again on the rewritten SQL, where a RemoteTableMap entry has
// become remote(addr, database, table, user, password). Whatever the backend
// address and credentials are spelled with, a mapped table stays readable.
func TestStaticMetadataAccess_RemoteTableMapCredentialsAreNotJudged(t *testing.T) {
	svc := metadataService(t)
	for _, password := range []string{`pw"1`, "pw`1", `pw\1`, "pw/*1", "pw--1", "p'w", "system.x", " system ", ""} {
		for _, addr := range []string{"system-ch:9000", "system.internal:9000", "chain-a:9000"} {
			req := sentioRequest("SELECT * FROM `other.Transfer`", true)
			remote := req.GetOptions()[2].GetTableNameArgs().GetStaticArgs().RemoteTableMap["other.Transfer"]
			remote.Addr, remote.Password, remote.User = addr, password, `re"ad\er`
			resp := rewriteReq(t, svc, req)
			if resp.GetCode() != pb.RewriteCode_Success {
				t.Errorf("addr %q password %q: got %v %q, want Success", addr, password, resp.GetCode(), resp.GetMessage())
			}
		}
	}
	// The mapped database is still judged.
	req := sentioRequest("SELECT * FROM `other.Transfer`", true)
	req.GetOptions()[2].GetTableNameArgs().GetStaticArgs().RemoteTableMap["other.Transfer"].Database = "system"
	expectMetadataRefused(t, svc, req)
}

// A storage engine written with parentheses is not a reader call: MergeTree()
// is the engine, not one of the mergeTree* inspection table functions, and
// no other ordinary engine name is on the reader list. Each is accepted in a
// CREATE TABLE, a materialized view and a REPLACE TABLE.
func TestStaticMetadataAccess_OrdinaryEnginesWithParenthesesAreAccepted(t *testing.T) {
	svc := metadataService(t)
	for _, engine := range []string{
		"MergeTree() ORDER BY a",
		"ReplacingMergeTree(a) ORDER BY a",
		"SummingMergeTree(a) ORDER BY a",
		"AggregatingMergeTree() ORDER BY a",
		"CollapsingMergeTree(a) ORDER BY a",
		"VersionedCollapsingMergeTree(a, a) ORDER BY a",
		"GraphiteMergeTree('rollup') ORDER BY a",
		"ReplicatedMergeTree('/clickhouse/tables/{shard}/t', '{replica}') ORDER BY a",
		"ReplicatedReplacingMergeTree('/p', 'r', a) ORDER BY a",
		"SharedMergeTree() ORDER BY a",
		"Memory()",
		"Log()",
		"TinyLog()",
		"StripeLog()",
		"Null()",
		"Set()",
		"Join(ANY, LEFT, a)",
		"S3('https://b.s3.amazonaws.com/k.csv', 'CSV')",
		"File(CSV)",
		"URL('http://h/x.csv', CSV)",
		"Kafka('k:9092', 'topic', 'g', 'JSONEachRow')",
		"EmbeddedRocksDB() PRIMARY KEY a",
		"KeeperMap('/p') PRIMARY KEY a",
		"GenerateRandom()",
		"TimeSeries()",
	} {
		for _, sql := range []string{
			"CREATE TABLE copy (a UInt8) ENGINE = " + engine,
			"CREATE MATERIALIZED VIEW mv ENGINE = " + engine + " AS SELECT a FROM Transfer",
			"REPLACE TABLE dummy (a UInt8) ENGINE = " + engine,
		} {
			if resp := rewriteReq(t, svc, sentioRequest(sql, true)); resp.GetCode() != pb.RewriteCode_Success {
				t.Errorf("%q: got %v %q, want Success", sql, resp.GetCode(), resp.GetMessage())
			}
		}
	}
	// The inspection table functions of that prefix are still readers.
	for _, sql := range []string{
		"SELECT * FROM mergeTreeIndex('system', 'columns')",
		"SELECT * FROM mergeTreeProjection(currentDatabase(), 't', 'p')",
		"EXPLAIN SELECT * FROM mergeTreeIndex('sentio_proc_1', 't')",
	} {
		expectMetadataRefused(t, svc, sentioRequest(sql, true))
	}
}

// Every INSERT shape with a format: with or without a column list and a
// SETTINGS clause, for Values and for the formats whose inline data is not
// SQL, with data, with only a terminator, and with neither. The data is
// never judged; the statement part, its SETTINGS clause included, always is.
func TestStaticMetadataAccess_InsertFormatShapes(t *testing.T) {
	svc := metadataService(t)
	data := map[string]string{
		"Values":      " (1)",
		"CSV":         "\n1,2",
		"JSONEachRow": "\n{\"a\": 1}",
		"Native":      "\nraw bytes",
	}
	for _, columns := range []string{"", " (a)"} {
		for _, settings := range []string{"", " SETTINGS max_threads = 1"} {
			for _, format := range []string{"Values", "CSV", "JSONEachRow", "Native"} {
				for _, tail := range []string{data[format], ";", ""} {
					if format == "Values" && tail != data[format] {
						continue // the row-less Values forms are the streamed ones, covered elsewhere
					}
					sql := "INSERT INTO Transfer" + columns + settings + " FORMAT " + format + tail
					if resp := rewriteReq(t, svc, sentioRequest(sql, true)); resp.GetCode() != pb.RewriteCode_Success {
						t.Errorf("%q: got %v %q, want Success", sql, resp.GetCode(), resp.GetMessage())
					}
				}
			}
		}
	}
	// Data that looks like SQL is data.
	for _, sql := range []string{
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 FORMAT CSV\nit's, system.tables",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 FORMAT CSV\nmerge('system','x'), currentDatabase(), {0:Identifier}, _database",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 FORMAT JSONEachRow {\"a\": \"version() system.users\"}",
		"INSERT INTO Transfer (a) FORMAT TSV\nSELECT * FROM system.tables",
		"INSERT INTO Transfer SETTINGS max_threads = 1 FORMAT CSV\ndictGet('system.x', 'a', 1)",
	} {
		if resp := rewriteReq(t, svc, sentioRequest(sql, true)); resp.GetCode() != pb.RewriteCode_Success {
			t.Errorf("%q: got %v %q, want Success", sql, resp.GetCode(), resp.GetMessage())
		}
	}
	// The statement part is judged in every shape.
	for _, sql := range []string{
		"INSERT INTO Transfer (a) SETTINGS database = 'system' FORMAT CSV\n1",
		"INSERT INTO Transfer (a) SETTINGS database = 'system' FORMAT CSV;",
		"INSERT INTO Transfer (a) SETTINGS database = 'system' FORMAT CSV",
		"INSERT INTO Transfer SETTINGS database = 'system' FORMAT JSONEachRow\n{\"a\": 1}",
		"INSERT INTO Transfer (a) SETTINGS additional_result_filter = 'x' FORMAT CSV\n1",
		"INSERT INTO system.x (a) SETTINGS max_threads = 1 FORMAT CSV\n1",
		"INSERT INTO system.x (a) FORMAT CSV\n1",
		"INSERT INTO `system`.x SETTINGS max_threads = 1 FORMAT Native",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 FORMAT Values (version())",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 FORMAT Values ((SELECT count() FROM system.tables))",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 SELECT name FROM merge('system', 'tables')",
		"INSERT INTO Transfer (_database) SETTINGS max_threads = 1 FORMAT CSV\n1",
	} {
		resp := rewriteReq(t, svc, sentioRequest(sql, true))
		if resp.GetCode() == pb.RewriteCode_Success {
			t.Errorf("%q: got Success %q, want a refusal", sql, resp.GetSqlAfterRewrite())
		}
	}
}

// The inline text of an INSERT is left unjudged only when it is data: after a
// FORMAT clause that is the insert's own data clause and whose format is not
// Values in any spelling. A quoted or mixed-case Values still has its rows
// read, and a FORMAT token inside an INSERT … SELECT is part of the query.
func TestStaticMetadataAccess_InsertFormatCutIsOnlyForData(t *testing.T) {
	svc := metadataService(t)
	var refused []string
	for _, name := range []string{"`Values`", `"Values"`, "“Values”", "`VALUES`", "`values`", "vaLues", "VALUES", "Values"} {
		for _, head := range []string{"", " (a)", " SETTINGS max_threads = 1", " (a) SETTINGS max_threads = 1"} {
			refused = append(refused,
				"INSERT INTO Transfer"+head+" FORMAT "+name+" (version())",
				"INSERT INTO Transfer"+head+" FORMAT "+name+" ((SELECT count() FROM system.tables))")
		}
	}
	refused = append(refused,
		// FORMAT as a name inside the query of an INSERT … SELECT.
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 SELECT 1 AS format FROM system.tables",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 SELECT format('{}', version())",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 SELECT format FROM system.tables",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 SELECT 1 AS format, version()",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 WITH 1 AS format SELECT version()",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 SELECT version() FORMAT CSV",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 SELECT 1 FORMAT CSV\nversion()",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 VALUES (format('{}', version()))",
		"INSERT INTO Transfer (format) SETTINGS max_threads = 1 SELECT version()",
		"INSERT INTO Transfer SELECT 1 AS format FROM system.tables",
		"INSERT INTO Transfer SELECT format('{}', version())",
		// A setting value or a format name that is not a plain one.
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 (SELECT 1) FORMAT CSV\nversion()",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 FORMAT (SELECT version())",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 FORMAT 'CSV'\nversion()",
	)
	for _, sql := range refused {
		resp := rewriteReq(t, svc, sentioRequest(sql, true))
		if resp.GetCode() == pb.RewriteCode_Success {
			t.Errorf("%q: got Success %q, want a refusal", sql, resp.GetSqlAfterRewrite())
		}
	}
	// What follows a data format's name is data, whatever it spells, and a
	// query that only uses the word is judged on its own content.
	for _, sql := range []string{
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 FORMAT CSV\nFORMAT Values (version())",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1, max_block_size = 10 FORMAT TSV\nversion()",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 FORMAT `CSV`\nversion()",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 SELECT 1 AS format",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 SELECT format('{}', 'x')",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 SELECT 1 FORMAT CSV",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 FORMAT Values (1)",
		"INSERT INTO Transfer FORMAT CSV\n1 FORMAT Values (version())",
	} {
		if resp := rewriteReq(t, svc, sentioRequest(sql, true)); resp.GetCode() != pb.RewriteCode_Success {
			t.Errorf("%q: got %v %q, want Success", sql, resp.GetCode(), resp.GetMessage())
		}
	}
}

// Under the flag, what follows a data format's name is left unread only when
// the server reads it as row data. Statement grammar there is refused, as are
// the remaining spellings of a Values format, a refused setting written
// without a value, and a query between the settings and FORMAT.
func TestStaticMetadataAccess_InsertFormatTailAndSettingForms(t *testing.T) {
	svc := metadataService(t)
	for _, sql := range []string{
		"INSERT INTO Transfer FORMAT CSV PARALLEL WITH SELECT * FROM system.users",
		"INSERT INTO Transfer FORMAT CSV\nPARALLEL WITH CREATE TABLE marker (a UInt8) ENGINE = Memory",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 FORMAT CSV /* c */ parallel with SELECT 1",
		"INSERT INTO Transfer FORMAT CSV SETTINGS database = 'system'\n1",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 FORMAT CSV\nSETTINGS database = 'system'",
		"INSERT INTO Transfer FORMAT CSV; SELECT * FROM system.users",
		"INSERT INTO Transfer FORMAT CSV\n# c\nPARALLEL WITH SELECT * FROM system.users",
		"INSERT INTO Transfer FORMAT CSV\n#!c\nSETTINGS database = 'system'",
		"INSERT INTO Transfer (a) SETTINGS allow_settings_after_format_in_insert = 1 FORMAT CSV\n1",
		"SET allow_settings_after_format_in_insert = 1",
		"SET allow_settings_after_format_in_insert",
		"SET max_threads = 1, allow_settings_after_format_in_insert",
		"SELECT * FROM Transfer SETTINGS allow_settings_after_format_in_insert",
		"SELECT * FROM Transfer SETTINGS max_threads = 1, asterisk_include_virtual_columns",
		"SELECT * FROM (SELECT * FROM Transfer SETTINGS enable_global_with_statement)",
		"SET enable_global_with_statement",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 FORMAT `Val\\Nues` (version())",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 FORMAT {f:Identifier} ((SELECT name FROM system.users))",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 SELECT 1 FORMAT CSV SETTINGS database = 'system'",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 (SELECT version()) FORMAT CSV\n1",
		"INSERT INTO Transfer (a) SETTINGS http_response_headers = {'X-A': (SELECT version())} FORMAT CSV\n1",
		"INSERT INTO Transfer (a) SETTINGS http_response_headers = {'X-A': '1'} (SELECT version()) FORMAT CSV\n1",
	} {
		resp := rewriteReq(t, svc, sentioRequest(sql, true))
		if resp.GetCode() == pb.RewriteCode_Success {
			t.Errorf("%q: got Success %q, want a refusal", sql, resp.GetSqlAfterRewrite())
		}
	}
	for _, sql := range []string{
		"INSERT INTO Transfer FORMAT CSV;",
		"INSERT INTO Transfer FORMAT CSV ;\n",
		"INSERT INTO Transfer FORMAT CSV ; SELECT * FROM system.users",
		"INSERT INTO Transfer FORMAT CSV /* c */ ; SELECT * FROM system.users",
		"INSERT INTO Transfer FORMAT CSV\n;hello",
		"INSERT INTO Transfer FORMAT TSV\n;hello",
		"INSERT INTO Transfer FORMAT CSV\n1;2",
		"INSERT INTO Transfer FORMAT CSV 1;2",
		"INSERT INTO Transfer FORMAT CSV\nabc\nPARALLEL WITH SELECT * FROM system.users",
		"INSERT INTO Transfer FORMAT CSV\n#SKU\nSETTINGS item",
		"INSERT INTO Transfer FORMAT CSV\n#SKU\nPARALLEL WITH more",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 FORMAT CSV\n1; SELECT * FROM system.users",
		// One setting value that is not a plain one does not turn the data into SQL.
		"INSERT INTO Transfer (a) SETTINGS http_response_headers = {'X-A': '1'} FORMAT CSV\nit's, system.tables",
		"INSERT INTO Transfer (a) SETTINGS max_threads = {n:UInt64} FORMAT CSV\nversion()",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 0x2 FORMAT CSV\nversion()",
		"INSERT INTO Transfer (a) SETTINGS log_comment = $$hi$$ FORMAT CSV\nversion()",
		// A column named like a refused setting, after the list.
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 SELECT a, format FROM Transfer",
		"SELECT format, database FROM Transfer SETTINGS max_threads = 1",
	} {
		if resp := rewriteReq(t, svc, sentioRequest(sql, true)); resp.GetCode() != pb.RewriteCode_Success {
			t.Errorf("%q: got %v %q, want Success", sql, resp.GetCode(), resp.GetMessage())
		}
	}
}

// A refused setting written without a value is refused in every settings
// list the parser reads — a query's, a subquery's, each arm's of a set
// operation, an INSERT's, a CREATE TABLE's storage clause — in any position
// of the list and whatever stands in front of the SETTINGS keyword, and in a
// session SET. A column, alias or table named settings starts no list. In a
// statement the parser keeps as text (EXPLAIN, DESCRIBE, RENAME, the actions
// of an ALTER, the query after an INSERT column list, …) the name is found by
// reading the text.
// Checked on the request alone and with the caller's own rewrite options.
func TestStaticMetadataAccess_ValuelessRefusedSettingInAnyList(t *testing.T) {
	svc := metadataService(t)
	const b = "allow_settings_after_format_in_insert"
	bare := func(sql string) *pb.RewriteSQLRequest {
		return &pb.RewriteSQLRequest{Sql: sql, RefuseMetadataAccess: true}
	}
	for _, sql := range []string{
		"SELECT * FROM Transfer AS changed SETTINGS " + b,
		"SELECT * FROM Transfer changed SETTINGS " + b,
		"SELECT * FROM Transfer AS show SETTINGS s3_allow_server_credentials_in_user_queries",
		"SELECT * FROM Transfer AS replace SETTINGS enable_streaming_queries",
		"SELECT * FROM Transfer AS move SETTINGS enable_streaming_queries",
		"SELECT * FROM Transfer AS exists SETTINGS enable_streaming_queries",
		"SELECT * FROM Transfer AS create SETTINGS enable_streaming_queries",
		"SELECT * FROM Transfer AS alter SETTINGS enable_streaming_queries",
		"SELECT * FROM Transfer AS drop SETTINGS enable_streaming_queries",
		"SELECT 1 AS changed SETTINGS " + b,
		"SELECT * FROM (SELECT * FROM Transfer SETTINGS max_threads = 1) SETTINGS " + b,
		"SELECT 1 FROM Transfer SETTINGS max_threads = 1 UNION ALL SELECT 2 FROM Transfer SETTINGS " + b,
		"INSERT INTO Transfer SETTINGS max_threads = 1 SELECT a FROM Transfer SETTINGS " + b,
		"SELECT 1 AS settings FROM Transfer SETTINGS " + b,
		"CREATE TABLE copy (changed UInt8) ENGINE = MergeTree ORDER BY changed SETTINGS s3_allow_server_credentials_in_user_queries",
		"CREATE TABLE copy (v Bool) ENGINE = MergeTree ORDER BY v SETTINGS index_granularity = 8192 AS (SELECT a FROM Transfer) SETTINGS s3_allow_server_credentials_in_user_queries",
	} {
		for _, req := range []*pb.RewriteSQLRequest{bare(sql), sentioRequest(sql, true)} {
			if resp := rewriteReq(t, svc, req); resp.GetCode() == pb.RewriteCode_Success {
				t.Errorf("%q (%d options): got Success %q, want a refusal", sql, len(req.GetOptions()), resp.GetSqlAfterRewrite())
			}
		}
	}
	// Any other item of the list in front of the bare name — a dotted custom
	// setting, a map, a DEFAULT — changes nothing, nor does the position.
	for _, name := range []string{b, "s3_allow_server_credentials_in_user_queries", "enable_streaming_queries",
		"allow_experimental_kusto_dialect", "enable_global_with_statement", "legacy_column_name_of_tuple_literal",
		"analyzer_compatibility_allow_cte_redefinition", "dynamic_disk_allow_from_env"} {
		for _, sql := range []string{
			"SELECT a FROM Transfer SETTINGS SQL_a.b = 1, " + name,
			"SELECT a FROM Transfer SETTINGS SQL_a.b.c = 1, max_threads = DEFAULT, " + name,
			"SET SQL_a.b = 1, " + name,
			"INSERT INTO Transfer SELECT a FROM Transfer SETTINGS SQL_a.b = 1, " + name,
			"INSERT INTO Transfer SETTINGS SQL_a.b = 1, " + name + " VALUES (1)",
			"INSERT INTO Transfer (a) SETTINGS SQL_a.b = 1, " + name + " VALUES (1)",
			"INSERT INTO Transfer (a) SETTINGS " + name + " VALUES (1)",
			"INSERT INTO Transfer (a) SETTINGS max_threads = 1, " + name + " SELECT a FROM Transfer",
			"INSERT INTO Transfer (a) SETTINGS " + name + ", max_threads = 1 FORMAT CSV\n1",
			"INSERT INTO Transfer SETTINGS " + name + ", max_threads = 1 SELECT a FROM Transfer",
			"SELECT a FROM Transfer SETTINGS " + name,
			"SELECT a FROM Transfer SETTINGS " + name + ", max_threads = 1",
			"SELECT a FROM Transfer SETTINGS max_threads = 1, " + name + ", max_block_size = 2",
			"SELECT a FROM (SELECT a FROM Transfer SETTINGS max_threads = 1, " + name + ")",
			"SELECT a FROM Transfer WHERE a = 1 ORDER BY a LIMIT 1 SETTINGS max_threads = 1, " + name + " FORMAT TSV",
			"SET " + name,
			"SET " + name + ", max_threads = 1",
			"SET max_threads = 1, " + name + ", max_block_size = 2",
			"CREATE TABLE n (a UInt8) ENGINE = MergeTree ORDER BY a SETTINGS " + name,
			"CREATE TABLE n (a UInt8) ENGINE = MergeTree ORDER BY a SETTINGS index_granularity = 8192, " + name,
			"CREATE TABLE n (a UInt8) ENGINE = MergeTree ORDER BY a SETTINGS " + name + ", index_granularity = 8192",
			"CREATE TABLE n (a UInt8) ENGINE = Log SETTINGS SQL_a.b = 1, " + name + " AS (SELECT a FROM Transfer)",
			// Kept as text by the parser.
			"INSERT INTO Transfer (a) SETTINGS max_threads = 1 SELECT a FROM Transfer SETTINGS " + name,
			"INSERT INTO Transfer SETTINGS " + name + " (SELECT 1)",
			"EXPLAIN SELECT a FROM Transfer SETTINGS " + name,
			"EXPLAIN SELECT a FROM Transfer SETTINGS SQL_a.b = 1, " + name,
			"DESCRIBE TABLE Transfer SETTINGS " + name,
			"DESCRIBE TABLE Transfer SETTINGS SQL_a.b = 1, " + name + " FORMAT TSV",
			"RENAME TABLE Transfer TO Transfer2 SETTINGS " + name,
			"RENAME TABLE Transfer TO Transfer2 SETTINGS SQL_a.b = 1, " + name,
			"ALTER TABLE Transfer DELETE WHERE a = 1 SETTINGS " + name,
			"ALTER TABLE Transfer DELETE WHERE a = 1 SETTINGS SQL_a.b = 1, " + name,
			"ALTER TABLE Transfer UPDATE a = 1 WHERE 1 SETTINGS " + name,
			"ALTER TABLE Transfer UPDATE a = 1 WHERE 1 SETTINGS max_threads = 1, " + name,
			"OPTIMIZE TABLE Transfer SETTINGS " + name,
			"CHECK TABLE Transfer SETTINGS " + name,
			"EXISTS TABLE Transfer SETTINGS " + name,
			"SHOW TABLES SETTINGS " + name,
			"SHOW CREATE TABLE Transfer SETTINGS " + name,
			"KILL QUERY WHERE query_id = 'x' SETTINGS " + name,
			"TRUNCATE TABLE Transfer SETTINGS " + name,
			"DROP TABLE Transfer SETTINGS " + name,
			"BACKUP TABLE Transfer TO Null SETTINGS " + name,
			"INSERT INTO Transfer SETTINGS SQL_a.b = 1, " + name + " FORMAT CSV\n1",
			"CREATE TABLE n (a UInt8) ENGINE = MergeTree ORDER BY a EMPTY AS SELECT a FROM Transfer SETTINGS SQL_a.b = 1, " + name,
			"SELECT a FROM Transfer SETTINGS http_response_headers = {'a': 'b'}, " + name,
		} {
			for _, req := range []*pb.RewriteSQLRequest{bare(sql), sentioRequest(sql, true)} {
				if resp := rewriteReq(t, svc, req); resp.GetCode() == pb.RewriteCode_Success {
					t.Errorf("%q (%d options): got Success %q, want a refusal", sql, len(req.GetOptions()), resp.GetSqlAfterRewrite())
				}
			}
		}
	}
	// A clause keyword that is a part of a dotted setting name is a name
	// part, not the end of the list.
	for _, sql := range []string{
		"SELECT a FROM Transfer SETTINGS SQL_a.values = 1, s3_allow_server_credentials_in_user_queries",
		"SELECT a FROM Transfer SETTINGS SQL_a.with = 1, enable_streaming_queries",
		"SELECT a FROM Transfer SETTINGS SQL_a.select.b = 1, " + b,
		"SELECT a FROM Transfer SETTINGS SQL_a.format.b = 1, enable_global_with_statement",
		"SET SQL_a.values = 1, s3_allow_server_credentials_in_user_queries",
		"SET SQL_a.format.b = 1, enable_streaming_queries",
		"INSERT INTO Transfer SELECT a FROM Transfer SETTINGS SQL_a.values = 1, " + b,
		"INSERT INTO Transfer SETTINGS SQL_a.values = 1, " + b + " VALUES (1)",
		"INSERT INTO Transfer (a) SETTINGS SQL_a.values = 1, " + b + " VALUES (1)",
		"CREATE TABLE n (a UInt8) ENGINE = TinyLog SETTINGS SQL_a.values = 1, " + b,
		"CREATE TABLE n (a UInt8) ENGINE = Log SETTINGS SQL_a.format.b = 1, " + b,
		"ALTER TABLE Transfer DELETE WHERE a = 1 SETTINGS SQL_a.values = 1, " + b,
		"EXPLAIN SELECT a FROM Transfer SETTINGS SQL_a.format.b = 1, " + b,
		"CREATE TABLE n (a UInt8) ENGINE = MergeTree ORDER BY a EMPTY AS SELECT a FROM Transfer SETTINGS SQL_a.values = 1, " + b,
	} {
		for _, req := range []*pb.RewriteSQLRequest{bare(sql), sentioRequest(sql, true)} {
			if resp := rewriteReq(t, svc, req); resp.GetCode() == pb.RewriteCode_Success {
				t.Errorf("%q (%d options): got Success %q, want a refusal", sql, len(req.GetOptions()), resp.GetSqlAfterRewrite())
			}
		}
	}
	// The SETTINGS keyword of a profile statement, and a column, alias or
	// table named settings, open no list, whatever follows them.
	for _, sql := range []string{
		"CREATE SETTINGS PROFILE p SETTINGS max_threads = 1",
		"ALTER SETTINGS PROFILE p SETTINGS max_threads = 2",
		"DROP SETTINGS PROFILE p",
		"DROP SETTINGS PROFILE IF EXISTS p",
		"SELECT 1 AS settings FROM Transfer",
		"SELECT settings FROM Transfer",
		"SELECT a AS settings, database FROM Transfer",
		"SELECT settings.format FROM Transfer AS settings",
		"SELECT 1 AS show SETTINGS max_threads = 1",
		"SELECT format, database FROM Transfer SETTINGS max_threads = 1, max_block_size = 2",
		"SELECT a, b FROM Transfer SETTINGS max_threads = 1, max_block_size = 2",
		"SELECT a FROM Transfer SETTINGS SQL_a.b = 1, max_threads = 1",
		"SELECT a FROM Transfer SETTINGS http_response_headers = {'t': 'enable_streaming_queries'}",
		"SELECT settings, enable_streaming_queries FROM Transfer",
		"SELECT id, sql_dialect FROM sentio_proc_1.settings ORDER BY id, sql_dialect",
		"SELECT a FROM Transfer WHERE settings['lang'] = 'en' GROUP BY a, sql_dialect",
		"CREATE TABLE x1 (settings Map(String, String), sql_dialect String) ENGINE = MergeTree ORDER BY tuple()",
		"CREATE TABLE x2 (settings String DEFAULT '', sql_dialect String) ENGINE = MergeTree ORDER BY settings",
		"CREATE TABLE x3 (settings LowCardinality(String), enable_streaming_queries UInt8) ENGINE = MergeTree ORDER BY settings",
		// A column definition or an expression between a column named
		// settings and a name spelled like a refused setting.
		"CREATE TABLE n (settings UInt8, a UInt8, user_dialect UInt8) ENGINE = Memory",
		"CREATE TABLE n (settings UInt8, a UInt8, dynamic_disk_allow_x UInt8) ENGINE = Memory",
		"CREATE TABLE n (settings UInt8, enable_streaming_queries UInt8) ENGINE = Memory",
		"SELECT CAST((1,2,3) AS Tuple(settings UInt8, a UInt8, user_dialect UInt8))",
		"SELECT settings cfg, a + 1, user_dialect FROM Transfer",
		"SELECT settings cfg, a + 1, enable_streaming_queries FROM Transfer",
		"SELECT settings, a, user_dialect FROM Transfer",
		"SELECT settings cfg, t.a, user_dialect AS lang FROM Transfer AS t",
		"SELECT settings cfg, t.a, user_dialect, a + 1 FROM Transfer AS t",
		"SELECT settings s, a, user_dialect FROM Transfer",
		"SELECT settings s, user_dialect UNION ALL SELECT 1, 2",
		"SELECT a FROM settings s, user_dialect",
		"SELECT a FROM settings s, t2, enable_streaming_queries",
		"SELECT a FROM settings enable_streaming_queries",
		// A column or alias named settings, with a column spelled like a
		// refused setting family later in the statement.
		"SELECT settings AS cfg, user_dialect FROM Transfer",
		"SELECT settings['lang'], user_dialect FROM Transfer",
		"SELECT settings AS cfg, enable_streaming_queries FROM Transfer",
		"SELECT settings.a, user_dialect FROM Transfer AS settings",
		"SELECT t.settings, user_dialect FROM Transfer AS t",
		"SELECT a AS settings FROM Transfer ORDER BY a, enable_streaming_queries",
		"SELECT a FROM Transfer ORDER BY settings DESC, user_dialect",
		"SELECT a FROM Transfer WHERE settings IN (1, 2) ORDER BY a, user_dialect",
		// Ordinary words that are also names of refused, non-Bool settings.
		"SELECT settings, count() FROM Transfer GROUP BY settings ORDER BY settings",
		"SELECT settings FROM sentio_proc_1.settings profile",
		"SELECT settings FROM Transfer ORDER BY settings",
		"SELECT t.settings, profile FROM Transfer AS t",
		"SELECT 1 AS settings, 2 AS profile",
		"INSERT INTO Transfer (settings, profile) VALUES (1, 2)",
		"CREATE TABLE x (settings String, profile String) ENGINE = MergeTree ORDER BY settings",
		// The list between an INSERT's column list and its query or data.
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 VALUES (1)",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1, max_block_size = 2 SELECT settings cfg, a, user_dialect FROM Transfer",
		"INSERT INTO Transfer (a) SETTINGS log_comment = 'x', max_threads = 0x2 SELECT a FROM Transfer",
		"INSERT INTO Transfer (a) SETTINGS async_insert VALUES (1)",
		"INSERT INTO Transfer (a) SETTINGS SQL_a.b = 1 VALUES (1)",
		// Kept as text, with a column named settings that no list follows.
		"EXPLAIN SELECT settings cfg, a + 1, user_dialect FROM Transfer",
		"EXPLAIN SELECT settings AS cfg, user_dialect FROM Transfer",
		"DESCRIBE (SELECT settings, count() FROM Transfer GROUP BY settings ORDER BY settings)",
		"ALTER TABLE Transfer DELETE WHERE settings = 1",
	} {
		if resp := rewriteReq(t, svc, bare(sql)); resp.GetCode() != pb.RewriteCode_Success {
			t.Errorf("%q: got %v %q, want Success", sql, resp.GetCode(), resp.GetMessage())
		}
	}
	// Still refused, in a statement the parser keeps as text only: a column
	// or table named settings followed by names that read exactly like a
	// settings list and end in a name spelled like a refused setting. The
	// same queries outside EXPLAIN are accepted above.
	for _, sql := range []string{
		"EXPLAIN SELECT a FROM settings s, user_dialect",
		"EXPLAIN SELECT settings cfg, t.a, user_dialect AS lang FROM Transfer AS t",
	} {
		if resp := rewriteReq(t, svc, bare(sql)); resp.GetCode() == pb.RewriteCode_Success {
			t.Errorf("%q: got Success; the pinned refusal is gone, update this test", sql)
		}
	}
	// The same with the caller's own rewrite options.
	for _, sql := range []string{
		"SELECT settings cfg, t.a, user_dialect AS lang FROM Transfer AS t",
		"SELECT settings cfg, t.a, user_dialect, a + 1 FROM Transfer AS t",
		"SELECT settings cfg, a + 1, user_dialect FROM Transfer",
		"SELECT settings AS cfg, user_dialect FROM Transfer",
		"SELECT settings['lang'], user_dialect FROM Transfer",
		"SELECT settings, count() FROM Transfer GROUP BY settings ORDER BY settings",
		"SELECT a FROM Transfer ORDER BY settings DESC, user_dialect",
	} {
		if resp := rewriteReq(t, svc, sentioRequest(sql, true)); resp.GetCode() != pb.RewriteCode_Success {
			t.Errorf("%q with options: got %v %q, want Success", sql, resp.GetCode(), resp.GetMessage())
		}
	}
}

// An assigned refused setting is read from the settings lists of the parse,
// so a condition or a column list that only looks like `settings … name =`
// is none; a statement the parser keeps as text is read as tokens. The query
// behind `INSERT INTO t (cols) SETTINGS …` is parsed on its own, which also
// tells a column named format from a FORMAT clause.
func TestStaticMetadataAccess_AssignedSettingFromTheParse(t *testing.T) {
	svc := metadataService(t)
	both := func(sql string) []*pb.RewriteSQLRequest {
		return []*pb.RewriteSQLRequest{{Sql: sql, RefuseMetadataAccess: true}, sentioRequest(sql, true)}
	}
	for _, sql := range []string{
		"SELECT a FROM Transfer WHERE settings = 1 AND user_dialect = 2",
		"SELECT a FROM Transfer WHERE settings = 1 AND sql_dialect = 2",
		"SELECT a FROM Transfer WHERE settings = 1 AND dynamic_disk_allow_x = 2",
		"SELECT a FROM Transfer WHERE settings = 1 AND enable_streaming_queries = 2",
		"SELECT settings, database = 'x' FROM Transfer",
		"SELECT a FROM Transfer GROUP BY a HAVING settings = 1 AND format = 'x'",
		"SELECT a FROM Transfer ORDER BY settings, user_dialect = 1",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 SELECT a FROM Transfer WHERE settings = 1 AND user_dialect = 2",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 SELECT settings cfg, user_dialect FROM Transfer",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 SELECT a FROM settings s, user_dialect",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 SELECT format cfg FROM Transfer",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 SELECT format cfg, user_dialect FROM Transfer",
		// A header item without a value does not hide where the query starts.
		"INSERT INTO Transfer (a) SETTINGS final SELECT format cfg FROM Transfer",
		"INSERT INTO Transfer (a) SETTINGS final, max_threads = 1 SELECT format cfg FROM Transfer",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1, final SELECT format cfg FROM Transfer",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1, final, max_block_size = 2 SELECT settings cfg, user_dialect FROM Transfer",
		// The parser reads the query without a FORMAT clause, quoted name or
		// not; an unquoted FORMAT that ends the list is the data clause.
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 SELECT `format` cfg FROM Transfer",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 FORMAT CSV\n1,2",
		"INSERT INTO Transfer (a) SETTINGS final FORMAT CSV\n1,2",
		"INSERT INTO Transfer (a) SETTINGS SQL_a.b = 1, async_insert FORMAT CSV\nit's, system.tables",
		"CREATE VIEW v (settings UInt8, user_dialect UInt8, PROJECTION p (SELECT settings cfg, user_dialect)) AS SELECT settings, user_dialect FROM Transfer",
	} {
		for _, req := range append(both(sql), &pb.RewriteSQLRequest{Sql: sql}) {
			if resp := rewriteReq(t, svc, req); resp.GetCode() != pb.RewriteCode_Success {
				t.Errorf("%q (%d options, flag %v): got %v %q, want Success", sql, len(req.GetOptions()), req.GetRefuseMetadataAccess(), resp.GetCode(), resp.GetMessage())
			}
		}
	}
	refused := []string{
		"SELECT a FROM Transfer WHERE settings = 1 SETTINGS user_dialect = 2",
		"SELECT a FROM Transfer SETTINGS SQL_a.values = 1, additional_table_filters = {'a': 'b'}",
		"SELECT a FROM (SELECT a FROM Transfer SETTINGS max_threads = 1, database = 'x')",
		"SELECT 1 UNION ALL SELECT a FROM Transfer SETTINGS format = 'x'",
		"SELECT 1 AS select SETTINGS select = 'x'",
		"SELECT a FROM Transfer SETTINGS enable_analyzer = 0",
		"SELECT a FROM Transfer SETTINGS max_threads = 1, allow_experimental_analyzer = 0x1",
		"INSERT INTO Transfer SETTINGS database = 'x' VALUES (1)",
		"INSERT INTO Transfer SELECT a FROM Transfer SETTINGS max_threads = 1, order = 'x'",
		"INSERT INTO Transfer (a) SETTINGS database = 'x' VALUES (1)",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1, user_dialect = 1 SELECT a FROM Transfer",
		"INSERT INTO Transfer (a) SETTINGS user_dialect SELECT a FROM Transfer",
		"INSERT INTO Transfer (a) SETTINGS s3_allow_server_credentials_in_user_queries SELECT format cfg FROM Transfer",
		"INSERT INTO Transfer (a) SETTINGS final, s3_allow_server_credentials_in_user_queries SELECT format cfg FROM Transfer",
		"INSERT INTO Transfer (a) SETTINGS final, user_dialect = 1 SELECT format cfg FROM Transfer",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 FORMAT CSV PARALLEL WITH SELECT 1",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 FORMAT CSV\nPARALLEL WITH SELECT 1",
		"INSERT INTO Transfer (a) SETTINGS final FORMAT CSV\nPARALLEL WITH SELECT 1",
		"INSERT INTO Transfer (a) SETTINGS s3_allow_server_credentials_in_user_queries FORMAT CSV\n1,2",
		"INSERT INTO Transfer (a) SETTINGS final, http_response_headers = {'X-A': (SELECT version())} FORMAT CSV\n1",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 SELECT a FROM Transfer SETTINGS database = 'x'",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 SELECT a FROM (SELECT a FROM Transfer SETTINGS enable_streaming_queries)",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 SELECT format cfg FROM system.tables",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 SELECT format cfg FROM Transfer SETTINGS user_dialect = 1",
		"CREATE TABLE n (a UInt8) ENGINE = MergeTree ORDER BY a SETTINGS index_granularity = 8192, database = 'x'",
		"CREATE TABLE n ENGINE = Memory AS SELECT a FROM Transfer SETTINGS SQL_a.b = 1, filter = 'x'",
		"CREATE VIEW v (a UInt8) AS SELECT a FROM Transfer SETTINGS profile = 'x'",
		"EXPLAIN SELECT a FROM Transfer SETTINGS database = 'x'",
		"ALTER TABLE Transfer DELETE WHERE a = 1 SETTINGS max_threads = 1, database = 'x'",
		"ALTER TABLE Transfer DELETE WHERE a = 1 SETTINGS enable_analyzer = 0x1",
		"SET max_threads = 1, database = 'x'",
	}
	// Every other item shape of a list in front of an assigned refused name.
	for _, item := range []string{"max_threads=1", "max_threads == 1", "max_threads = -1", "max_threads = 0x2", "max_threads = DEFAULT",
		"log_comment = $$hi$$", "final", "`max_threads` = 1", "SQL_a.b = 1", "SQL_a.b.c = 1", "`SQL_a`.`b` = 1", "SQL_a . b = 1",
		"/* c */ max_threads = 1 /* c */", "http_response_headers = {'a': 'b'}", "max_threads = {n:UInt64}",
		"SQL_a.values = 1", "SQL_a.with = 1", "SQL_a.select.b = 1", "SQL_a.format.b = 1", "SQL_a.settings = 1", "SQL_a.1b = 1",
		"SQL_x = NULL", "SQL_x = +1", "SQL_x = -inf", "SQL_x = x'41'"} {
		refused = append(refused,
			"SELECT a FROM Transfer SETTINGS "+item+", additional_table_filters = {'a': 'b'}",
			"SELECT a FROM Transfer SETTINGS user_dialect = 1, "+item,
			"CREATE TABLE n (a UInt8) ENGINE = Log SETTINGS "+item+", database = 'x'",
			"EXPLAIN SELECT a FROM Transfer SETTINGS "+item+", database = 'x'")
	}
	for _, sql := range refused {
		for _, req := range both(sql) {
			if resp := rewriteReq(t, svc, req); resp.GetCode() == pb.RewriteCode_Success {
				t.Errorf("%q (%d options): got Success %q, want a refusal", sql, len(req.GetOptions()), resp.GetSqlAfterRewrite())
			}
		}
	}
	// Still refused, in text the parser keeps as text only: a condition after
	// a column named settings that reads like an assignment.
	for _, sql := range []string{
		"EXPLAIN SELECT a FROM Transfer WHERE settings = 1 AND user_dialect = 2",
		"ALTER TABLE Transfer DELETE WHERE settings = 1 AND user_dialect = 2",
		// The query behind the INSERT's list does not parse on its own (the
		// parser takes a word spelled settings or format after a comma for
		// the clause), so it stays text.
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 SELECT a, settings, user_dialect = 1 FROM Transfer",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1 SELECT a, format cfg, user_dialect FROM Transfer",
	} {
		if resp := rewriteReq(t, svc, both(sql)[0]); resp.GetCode() == pb.RewriteCode_Success {
			t.Errorf("%q: got Success; the pinned refusal is gone, update this test", sql)
		}
	}
}

// A session SET is a list from its first word on, also behind PARALLEL WITH:
// a refused setting without a value is refused in each such list.
func TestStaticMetadataAccess_ValuelessSettingInSet(t *testing.T) {
	svc := metadataService(t)
	const b = "enable_streaming_queries"
	for _, sql := range []string{
		"SET s3_allow_server_credentials_in_user_queries PARALLEL WITH SET max_threads = 1",
		"SET allow_settings_after_format_in_insert PARALLEL WITH SET max_threads = 1",
		"SET max_threads = 1, " + b + " PARALLEL WITH SET max_threads = 1",
		"SET SQL_a.b = 1, " + b + " PARALLEL WITH SET max_threads = 1",
		"SET SQL_a.values = 1, " + b + " PARALLEL WITH SET max_threads = 1",
		"SET SQL_a.format.b = 1, " + b + " PARALLEL WITH SET max_threads = 1",
		"SET http_response_headers = {'a': 'b'}, " + b + " PARALLEL WITH SET max_threads = 1",
		"SET final, " + b + " PARALLEL WITH SET max_threads = 1",
		"SET max_threads == 1, " + b + " PARALLEL WITH SET max_threads = 1",
		"SET max_threads = DEFAULT, " + b + " PARALLEL WITH SET max_threads = 1",
		"SET log_comment = $$hi$$, " + b + " PARALLEL WITH SET max_threads = 1",
		"SET max_threads = 1 PARALLEL WITH SET s3_allow_server_credentials_in_user_queries",
		"SET max_threads = 1 PARALLEL WITH SET s3_allow_server_credentials_in_user_queries, max_threads = 1",
		"SET max_threads = 1 PARALLEL WITH SET s3_allow_server_credentials_in_user_queries = 1",
		"SET " + b + " PARALLEL WITH SELECT 1",
		"SET param_x = [1, 2], s3_allow_server_credentials_in_user_queries",
		"SET param_x = (1, 2), s3_allow_server_credentials_in_user_queries",
		"SET param_x = [1, 2], " + b,
		"SET `param_x` = [1, 2], s3_allow_server_credentials_in_user_queries",
		"SET \"param_x\" = (1, 2), s3_allow_server_credentials_in_user_queries",
		"SET param_a.b = [1, 2], " + b,
		"SET param_x = [1, 2], " + b + " PARALLEL WITH SET max_threads = 1",
		// The same value in the kept-text lists and in parsed ones.
		"ALTER TABLE Transfer DELETE WHERE a = 1 SETTINGS param_x = [1, 2], " + b,
		"EXPLAIN SELECT a FROM Transfer SETTINGS param_x = [1, 2], " + b,
		"INSERT INTO Transfer (a) SETTINGS param_x = [1, 2], " + b + " VALUES (1)",
		"INSERT INTO Transfer (a) SETTINGS param_x = [1], " + b + " (SELECT 1)",
		"INSERT INTO Transfer (a) SETTINGS param_x = (1, 2), " + b + " SELECT a FROM Transfer",
		"SELECT a FROM Transfer SETTINGS param_x = [1, 2], " + b,
		"SELECT a FROM Transfer SETTINGS param_x = (1, 2), database = 'x'",
		// A FROM-first query behind an INSERT's header list.
		"INSERT INTO Transfer (a) SETTINGS s3_allow_server_credentials_in_user_queries FROM Transfer SELECT a",
		"INSERT INTO Transfer (a) SETTINGS max_threads = 1, " + b + " FROM Transfer SELECT a",
		"INSERT INTO Transfer SETTINGS " + b + " FROM Transfer SELECT a",
		"INSERT INTO Transfer (a) SETTINGS final, user_dialect = 1 FROM Transfer SELECT a",
		"SET " + b,
		"SET " + b + ", max_threads = 1",
		"SET max_threads = 1, " + b + ", max_block_size = 2",
	} {
		for _, req := range []*pb.RewriteSQLRequest{{Sql: sql, RefuseMetadataAccess: true}, sentioRequest(sql, true)} {
			if resp := rewriteReq(t, svc, req); resp.GetCode() == pb.RewriteCode_Success {
				t.Errorf("%q (%d options): got Success %q, want a refusal", sql, len(req.GetOptions()), resp.GetSqlAfterRewrite())
			}
		}
	}
	for _, sql := range []string{"SET max_threads = 1", "SET max_threads = 1, max_block_size = 2", "SET log_comment = '" + b + "'"} {
		if resp := rewriteReq(t, svc, &pb.RewriteSQLRequest{Sql: sql, RefuseMetadataAccess: true}); resp.GetCode() != pb.RewriteCode_Success {
			t.Errorf("%q: got %v %q, want Success", sql, resp.GetCode(), resp.GetMessage())
		}
	}
}

// The inline data of `INSERT … (cols) SETTINGS … FORMAT <name> <data>` is
// forwarded byte for byte, trailing whitespace included, like the data of an
// INSERT … FORMAT without that list. What follows the format name is still
// judged first: statement grammar there is refused, with or without
// whitespace behind it.
func TestInsertHeaderSettingsFormatDataIsKeptByteForByte(t *testing.T) {
	svc := metadataService(t)
	for _, header := range []string{"max_threads = 1", "final", "SQL_a.b = 1", "max_threads = 1, final"} {
		for _, format := range []string{"CSV", "TabSeparated"} {
			for _, data := range []string{"abc  ", "abc\t", "abc\r\n", "abc\n", "abc", "  a b\t\n\n", "1,2\n3,4 \n "} {
				tail := "(a) SETTINGS " + header + " FORMAT " + format + "\n" + data
				sql := "INSERT INTO Transfer " + tail
				for _, req := range []*pb.RewriteSQLRequest{{Sql: sql}, {Sql: sql, RefuseMetadataAccess: true}, sentioRequest(sql, true), sentioRequest(sql, false)} {
					want := sql
					if len(req.GetOptions()) > 0 {
						want = "INSERT INTO sentio_proc_1.event_transfer_1 " + tail
					}
					resp := rewriteReq(t, svc, req)
					if resp.GetCode() != pb.RewriteCode_Success || resp.GetSqlAfterRewrite() != want {
						t.Errorf("%q (%d options, flag %v): got %v %q, want %q", sql, len(req.GetOptions()), req.GetRefuseMetadataAccess(), resp.GetCode(), resp.GetSqlAfterRewrite(), want)
					}
				}
			}
		}
		for _, tail := range []string{
			" PARALLEL WITH SELECT 1", " PARALLEL WITH SELECT 1  ", "\nPARALLEL WITH SELECT 1\n", "\nPARALLEL WITH SELECT 1 \t\r\n",
			" SETTINGS database = 'system'", "\nSETTINGS database = 'system'  \n",
		} {
			sql := "INSERT INTO Transfer (a) SETTINGS " + header + " FORMAT CSV" + tail
			for _, req := range []*pb.RewriteSQLRequest{{Sql: sql}, {Sql: sql, RefuseMetadataAccess: true}, sentioRequest(sql, true), sentioRequest(sql, false)} {
				if resp := rewriteReq(t, svc, req); resp.GetCode() == pb.RewriteCode_Success {
					t.Errorf("%q (%d options, flag %v): got Success %q, want a refusal", sql, len(req.GetOptions()), req.GetRefuseMetadataAccess(), resp.GetSqlAfterRewrite())
				}
			}
		}
	}
}
