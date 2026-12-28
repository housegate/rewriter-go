package handlers

import (
	"sort"
	"strings"

	"github.com/housegate/rewriter-go/internal/engine"
	"github.com/housegate/rewriter-go/internal/nameresolve"
	"github.com/housegate/rewriter-proto/gen/pb"
)

// RewriteDBLevel ports the database-level handlers (USE / SHOW TABLES / SHOW
// DATABASES / CREATE DATABASE / DROP DATABASE). Returns (resp, handled, err) with
// the same contract as RewriteWrite. native.go calls it after RewriteWrite and
// before the SELECT/pass-through fallback.
//
// CREATE DATABASE / DROP DATABASE are validated against database_map and rewritten
// to a synthetic debug SELECT (the proxy does its own database bookkeeping; we
// never ship the DDL to the physical ClickHouse). Everything else this handler
// doesn't recognize falls through (handled=false) so the caller routes it onward
// (native wires RewriteDBLevel after RewriteWrite in Task 7).
func RewriteDBLevel(e engine.Engine, ast engine.AST, sql string, opts []*pb.RewriteOption) (*pb.RewriteSQLResponse, bool, error) {
	kind, err := engine.NodeKind(ast)
	if err != nil {
		return nil, false, err
	}
	dyn := nameresolve.FindDynamicArgs(opts)

	switch kind {
	case engine.NodeCreateDB:
		return dispatchCreateDatabase(e, ast, dyn)
	case engine.NodeDropDB:
		return dispatchDropDatabase(e, ast, dyn)
	case engine.NodeCommand:
		info, perr := engine.ParseDBLevel(e, sql)
		if perr != nil {
			return nil, false, perr
		}
		if info.Kind == engine.DBUse {
			return dispatchUse(e, ast, sql, info, dyn)
		}
		if info.Kind == engine.DBShow {
			if info.ShowWhat == "DATABASES" {
				return dispatchShowDatabases(e, ast, sql, info, dyn)
			}
			if info.ShowWhat == "CREATE" {
				// SHOW CREATE {TABLE|DATABASE|VIEW|...} is NOT an ASTShowTablesQuery in
				// ClickHouse — don't let dispatchShowTables mis-stamp it SHOW_TABLES.
				// Defer so native routes it to RewriteExistsShowCreate (Phase 4), which
				// classifies it as SHOW_CREATE_TABLE and rewrites the single target.
				return nil, false, nil
			}
			return dispatchShowTables(e, ast, sql, info, dyn)
		}
	}
	return nil, false, nil // not handled yet → caller falls through
}

func newDBResp(stmt pb.StatementType) *pb.RewriteSQLResponse {
	return &pb.RewriteSQLResponse{
		Code: pb.RewriteCode_Success, Message: "success",
		StatementType: stmt, DatabaseRewrites: map[string]string{},
	}
}

func rejectDBInvalid(resp *pb.RewriteSQLResponse, msg string) {
	resp.Code, resp.Message = pb.RewriteCode_InvalidRewriteRequest, msg
}

func rejectDBUnsupported(resp *pb.RewriteSQLResponse, msg string) {
	resp.Code, resp.Message = pb.RewriteCode_UnsupportedStatement, msg
}

// recordDatabaseRewrite appends {origin → new} to database_rewrites (no-op when
// origin is empty or unchanged). Mirrors C++ recordDatabaseRewrite
// (name_rewrite.cc:349). Shared by USE / SHOW.
func recordDatabaseRewrite(resp *pb.RewriteSQLResponse, origin, newDB string) {
	if origin == "" || origin == newDB {
		return
	}
	if resp.DatabaseRewrites == nil {
		resp.DatabaseRewrites = map[string]string{}
	}
	resp.DatabaseRewrites[origin] = newDB
}

// recordAccessedDatabase appends one db-level AccessedTable (original_table="").
// physical = ResolvePhysicalDatabase(target) when resolvable, else "". Mirrors C++
// recordAccessedDatabase (name_rewrite.h:254-276).
func recordAccessedDatabase(resp *pb.RewriteSQLResponse, target string, dyn *pb.RewriteTableDynamicArgs) {
	phys := ""
	logical := target
	isSI := false
	if dyn != nil {
		if nameresolve.IsStorageIntegrityPhysicalDatabase(target, dyn) {
			phys, logical, isSI = target, "", true
		} else if p, ok := nameresolve.ResolvePhysicalDatabase(target, dyn); ok {
			phys = p
		}
	}
	resp.OriginalAccessedTables = append(resp.OriginalAccessedTables, &pb.AccessedTable{
		OriginalDatabase: target, OriginalTable: "",
		LogicalDatabase: logical, PhysicalDatabase: phys, IsRemote: false,
		IsStorageIntegrity: isSI,
	})
}

// dispatchCreateDatabase ports the C++ CREATE DATABASE branch (writes.cc:277-345).
// CREATE DATABASE is never shipped to the physical ClickHouse — the proxy does its
// own database bookkeeping. We validate the request against database_map /
// known_physical_databases and rewrite to a debug `SELECT '<canonical DDL>' AS
// cdstmt` so the user's intent lands in query_log. recordAccessedDatabase runs
// BEFORE validation so a rejected request still surfaces the target. The debug
// literal embeds Generate(ast) (canonical formatAst), NOT the raw sql.
func dispatchCreateDatabase(e engine.Engine, ast engine.AST, dyn *pb.RewriteTableDynamicArgs) (*pb.RewriteSQLResponse, bool, error) {
	resp := newDBResp(pb.StatementType_STATEMENT_TYPE_CREATE_DATABASE)
	target, ifNotExists, _, err := engine.DatabaseTarget(ast)
	if err != nil {
		return nil, false, err
	}
	if dyn == nil {
		rejectDBUnsupported(resp, "CREATE DATABASE requires a TableNameRewrite/dynamic_args option to validate against")
		return resp, true, nil
	}
	recordAccessedDatabase(resp, target, dyn) // before validation
	if nameresolve.IsStorageIntegrityPhysicalDatabase(target, dyn) {
		rejectDBUnsupported(resp, nameresolve.StorageIntegrityPhysicalDatabaseRejectMessage(target))
		return resp, true, nil
	}
	if phys, hit := dyn.GetDatabaseMap()[target]; hit && !ifNotExists {
		rejectDBInvalid(resp, "CREATE DATABASE target '"+target+"' already exists (mapped to physical '"+phys+"'); use IF NOT EXISTS to suppress this error")
		return resp, true, nil
	}
	if phys := dyn.GetUpstreamPhysicalDatabaseInContext(); phys != "" {
		known := false
		for _, p := range dyn.GetKnownPhysicalDatabases() {
			if p == phys {
				known = true
				break
			}
		}
		if !known {
			rejectDBInvalid(resp, "CREATE DATABASE: upstream_physical_database_in_context '"+phys+"' is not in known_physical_databases")
			return resp, true, nil
		}
	}
	gen, gerr := e.Generate(ast)
	if gerr != nil {
		return nil, false, gerr
	}
	resp.SqlAfterRewrite = "SELECT '" + escapeSQLLiteral(gen) + "' AS cdstmt"
	return resp, true, nil
}

// dispatchDropDatabase ports the C++ DROP DATABASE branch (writes.cc:403-463).
// Symmetric to CREATE: never emitted against the physical CH (a logical DB shares
// its physical with siblings via prefix-sharing; a CH-level DROP DATABASE would
// nuke unrelated tenants). On a database_map hit it records the logical→physical
// rewrite so an external GC can reclaim the prefixed tables asynchronously; a miss
// without IF EXISTS rejects (we don't manage that logical DB). The result is a
// debug `SELECT '<canonical DDL>' AS ddstmt`.
func dispatchDropDatabase(e engine.Engine, ast engine.AST, dyn *pb.RewriteTableDynamicArgs) (*pb.RewriteSQLResponse, bool, error) {
	resp := newDBResp(pb.StatementType_STATEMENT_TYPE_DROP_DATABASE)
	target, _, ifExists, err := engine.DatabaseTarget(ast)
	if err != nil {
		return nil, false, err
	}
	if dyn == nil {
		rejectDBUnsupported(resp, "DROP DATABASE requires a TableNameRewrite/dynamic_args option to validate against")
		return resp, true, nil
	}
	recordAccessedDatabase(resp, target, dyn)
	if nameresolve.IsStorageIntegrityPhysicalDatabase(target, dyn) {
		rejectDBUnsupported(resp, nameresolve.StorageIntegrityPhysicalDatabaseRejectMessage(target))
		return resp, true, nil
	}
	if phys, hit := dyn.GetDatabaseMap()[target]; !hit {
		if !ifExists {
			rejectDBInvalid(resp, "DROP DATABASE target '"+target+"' is not in database_map; use IF EXISTS to suppress this error")
			return resp, true, nil
		}
	} else {
		recordDatabaseRewrite(resp, target, phys)
	}
	gen, gerr := e.Generate(ast)
	if gerr != nil {
		return nil, false, gerr
	}
	resp.SqlAfterRewrite = "SELECT '" + escapeSQLLiteral(gen) + "' AS ddstmt"
	return resp, true, nil
}

// passthroughDB regenerates the original AST (canonical form) for a db-level
// passthrough; on a generate hiccup it echoes the original sql.
func passthroughDB(e engine.Engine, ast engine.AST, sql string, resp *pb.RewriteSQLResponse) (*pb.RewriteSQLResponse, bool, error) {
	if gen, gerr := e.Generate(ast); gerr == nil && gen != "" {
		resp.SqlAfterRewrite = gen
	} else {
		resp.SqlAfterRewrite = sql
	}
	return resp, true, nil
}

// passthroughOriginalDB preserves syntax that the formatter may normalize away.
func passthroughOriginalDB(sql string, resp *pb.RewriteSQLResponse) (*pb.RewriteSQLResponse, bool, error) {
	resp.SqlAfterRewrite = sql
	return resp, true, nil
}

// dispatchUse ports use.cc handleUseQuery. No dynamic_args → passthrough.
// Unresolvable physical → InvalidRewriteRequest. Logical mapped to a remote
// upstream → UnsupportedStatement (USE has no remote analog). physical != origin
// → `USE <physical>` + recordDatabaseRewrite(origin→physical). Else passthrough.
func dispatchUse(e engine.Engine, ast engine.AST, sql string, info engine.DBLevelInfo, dyn *pb.RewriteTableDynamicArgs) (*pb.RewriteSQLResponse, bool, error) {
	resp := newDBResp(pb.StatementType_STATEMENT_TYPE_USE)
	origin := info.DB
	if info.Trailing {
		// The rewritten `USE <physical>` would drop the rest, and a
		// passthrough would forward it unread.
		rejectDBUnsupported(resp, engine.UnsupportedStatementMessage)
		return resp, true, nil
	}
	if dyn == nil {
		// No TableNameRewrite / dynamic_args in the request → passthrough.
		return passthroughDB(e, ast, sql, resp)
	}
	if nameresolve.IsStorageIntegrityPhysicalDatabase(origin, dyn) {
		recordAccessedDatabase(resp, origin, dyn)
		rejectDBUnsupported(resp, nameresolve.StorageIntegrityPhysicalDatabaseRejectMessage(origin))
		return resp, true, nil
	}
	// Defensive: PreflightTableReferences (spec 2026-09-26 T3, Task 4) already
	// rejects a protected USE target before RewriteDBLevel ever runs. This only
	// matters for a caller that invokes RewriteDBLevel directly.
	if nameresolve.ProtectedDatabase(origin, dyn) {
		recordAccessedDatabase(resp, origin, dyn)
		rejectDBInvalid(resp, nameresolve.ProtectedDatabaseRejectMessage(origin))
		return resp, true, nil
	}
	physical, ok := nameresolve.ResolvePhysicalDatabase(origin, dyn)
	if !ok {
		rejectDBInvalid(resp, "USE target '"+origin+"' is not in database_map and not a known physical database; user does not have this database")
		return resp, true, nil
	}
	if nameresolve.IsLogicalRemoteMapped(origin, dyn) {
		// USE has no remote analog — rewriting to `USE <local physical>` would
		// silently misroute every subsequent unqualified query to the local
		// physical instead of the remote cluster. Reject.
		rejectDBUnsupported(resp, "USE target '"+origin+"' is mapped to a remote upstream via dynamic_args.logical_database_to_remote_upstream_index; USE has no remote analog")
		return resp, true, nil
	}
	if physical != origin {
		resp.SqlAfterRewrite = "USE " + physical
		recordDatabaseRewrite(resp, origin, physical)
		return resp, true, nil
	}
	return passthroughDB(e, ast, sql, resp)
}

// showClass is the Spec N D2 positive classification of a SHOW kind.
type showClass int

const (
	showUnknown       showClass = iota // in no list -> fall through to the Spec I D1 catch-all under SI
	showRewritten                      // TABLES: the synthetic system.tables enumeration
	showTargetBearing                  // names a database and/or a table: gate before passing through
	showTargetLess                     // names no database and no table (Spec N section 2 allowlist)
)

// showKindClass classifies a SHOW kind positively. The previous rule was
// negative ("anything that is not TABLES has no target"), so every SHOW variant
// ClickHouse adds landed in the target-less bucket by default and
// SHOW COLUMNS / INDEX / INDEXES / KEYS reached ClickHouse addressing the
// protocol-owned namespaces. The target-less list is an explicit allowlist:
// adding to it requires proving in review that the kind names no database and
// no table. An unrecognized kind is showUnknown, which fails closed under an
// active storage-integrity contract.
//
// DATABASES and CREATE never reach here: RewriteDBLevel routes them to
// dispatchShowDatabases and to the SHOW CREATE handler before this point.
func showKindClass(kind string) showClass {
	switch kind {
	case "TABLES":
		return showRewritten
	case "DICTIONARIES", "COLUMNS", "FIELDS", "INDEX", "INDEXES", "INDICES", "KEYS":
		return showTargetBearing
	case "CLUSTER", "CLUSTERS", "SETTINGS", "MERGES", "CACHES", "PROCESSLIST",
		"FUNCTIONS", "GRANTS", "USERS", "ROLES", "ROW", "QUOTA", "QUOTAS",
		"PROFILES", "POLICIES", "ACCESS", "ENGINES", "FILESYSTEM":
		return showTargetLess
	default:
		return showUnknown
	}
}

// rejectShowSystemTable refuses a SHOW form that reads a system table
// outside the allowlist (spec 2026-09-26 §5, "The system database"). It runs
// after the form's SI namespace check and its body check, so an SI message
// and the body refusal keep precedence. Nothing is recorded as accessed: the
// caller named no table.
func rejectShowSystemTable(sql string, resp *pb.RewriteSQLResponse, table string) (*pb.RewriteSQLResponse, bool, error) {
	resp.StatementType = pb.StatementType_STATEMENT_TYPE_UNSPECIFIED
	resp.SqlAfterRewrite = sql
	rejectDBUnsupported(resp, nameresolve.SystemTableRefusedMessage(table))
	return resp, true, nil
}

// recordAccessedStorageIntegrityPhysicalTable records one reserved-namespace
// table access. It mirrors recordAccessedDatabase's storage-integrity branch
// (physical = the reserved database itself, no logical name) with the table
// filled in, so the reserved (database, table) pair surfaces exactly as it does
// for the table-function namespace surfaces.
func recordAccessedStorageIntegrityPhysicalTable(resp *pb.RewriteSQLResponse, db, table string) {
	resp.OriginalAccessedTables = append(resp.OriginalAccessedTables, &pb.AccessedTable{
		OriginalDatabase: db, OriginalTable: table,
		PhysicalDatabase: db, IsStorageIntegrity: true,
	})
}

// dispatchShowTables ports show_tables.cc handleShowTablesQuery. Only SHOW TABLES
// proper is rewritten into a synthetic system.tables enumeration; SHOW CLUSTERS/
// DICTIONARIES/SETTINGS/MERGES/CACHES (and a no-dynamic request) pass through.
// Before that pass-through, SHOW DICTIONARIES' explicit or contextual database
// is checked against protocol-owned SI namespaces: unlike the other variants,
// ClickHouse evaluates this SHOW family inside a user-selected database.
// The FROM clause (logical db) wins over upstream_logical_database_in_context; an
// unresolvable physical or a dangling remote-upstream key is InvalidRewriteRequest.
// A remote-mapped logical routes the enumeration through remote(...), but the
// (database, prefix) filter still uses the database_map physical name.
func dispatchShowTables(e engine.Engine, ast engine.AST, sql string, info engine.DBLevelInfo, dyn *pb.RewriteTableDynamicArgs) (*pb.RewriteSQLResponse, bool, error) {
	resp := newDBResp(pb.StatementType_STATEMENT_TYPE_SHOW_TABLES)
	if dyn == nil {
		if info.ShowWhat == "DICTIONARIES" && (info.ShowFull || info.ShowTemporary) {
			return passthroughOriginalDB(sql, resp)
		}
		return passthroughDB(e, ast, sql, resp)
	}
	switch showKindClass(info.ShowWhat) {
	case showTargetBearing:
		if rejectShowTargetStorageIntegrityNamespace(resp, sql, info, dyn) {
			return resp, true, nil
		}
		if r, rejected := showBodyRejection(e, info, sql, dyn, resp); rejected {
			return r, true, nil
		}
		if table, refused, _ := systemTableShowRefusal(info); refused {
			return rejectShowSystemTable(sql, resp, table)
		}
		if info.ShowTableMultiPart {
			// SHOW COLUMNS / INDEX FROM a.b.c: ClickHouse reads database a,
			// table c (engine.DBLevelInfo.ShowTableMultiPart). The echo path
			// below would forward it unmapped and unreported, so it is refused
			// fail-closed; a refused system table in it was already named by
			// the system-table check (spec 2026-09-26 §5, "The system
			// database").
			resp.StatementType = pb.StatementType_STATEMENT_TYPE_UNSPECIFIED
			resp.SqlAfterRewrite = sql
			rejectDBUnsupported(resp, engine.UnsupportedStatementMessage)
			return resp, true, nil
		}
		if info.ShowWhat == "DICTIONARIES" && (info.ShowFull || info.ShowTemporary) {
			return passthroughOriginalDB(sql, resp)
		}
		if info.ShowWhat != "DICTIONARIES" &&
			(!info.HasTableClause || !info.ShowTableResolved || (info.HasDBClause && !info.DBResolved)) {
			// SHOW COLUMNS / INDEX with no table clause at all, or whose
			// table or database does not reduce to a name (`FROM db.1`,
			// `FROM 't'`, `FROM t FROM 'db'`): the echo path below is for a
			// resolved system-database target only, so a target policy
			// could not read is refused, fail closed.
			resp.StatementType = pb.StatementType_STATEMENT_TYPE_UNSPECIFIED
			resp.SqlAfterRewrite = sql
			rejectDBUnsupported(resp, engine.UnsupportedStatementMessage)
			return resp, true, nil
		}
		if info.HasTableClause && info.ShowTableResolved && info.ShowWhat != "DICTIONARIES" &&
			(!info.HasDBClause || (info.DBResolved && !nameresolve.IsMetadataDatabase(info.DB))) {
			// Spec 2026-09-26 R7, amended 2026-11-07: the table resolves as an
			// EXISTS target. An unqualified one (dotted or not) resolves in the
			// session's logical database; an explicit database (`FROM db.t` or
			// `FROM t {FROM|IN} db`) is mapped the same way. Passed through,
			// ClickHouse would read the name as a physical database (another
			// tenant's, or `default`).
			return dispatchShowTableTarget(e, sql, info, dyn, resp)
		}
		if info.HasTableClause {
			// A system-database target the system-table allowlist admitted (an
			// information_schema one was refused by the preflight scan): echo
			// the original text. Polyglot's Generate happens to round-trip
			// this family byte-for-byte today, but ClickHouse's own
			// ASTShowColumnsQuery / ASTShowIndexesQuery formatter does not, so
			// echoing is what keeps the two engines equal on every spelling
			// rather than only on the canonical ones the corpus pins.
			return passthroughOriginalDB(sql, resp)
		}
		return passthroughDB(e, ast, sql, resp)
	case showTargetLess:
		if r, rejected := showBodyRejection(e, info, sql, dyn, resp); rejected {
			return r, true, nil
		}
		if table, refused, _ := systemTableShowRefusal(info); refused {
			return rejectShowSystemTable(sql, resp, table)
		}
		return passthroughDB(e, ast, sql, resp)
	case showUnknown:
		if !nameresolve.StorageIntegritySurfaceActive(dyn) && engine.ShowBodyIsUngoverned(e, info, sql) {
			return rejectShowBody(sql, resp)
		}
		if nameresolve.StorageIntegritySurfaceActive(dyn) {
			// Fall through unhandled: native.go's pass-through tail is the Spec I
			// D1 catch-all and answers with the generic unmodelled-statement
			// refusal. Re-stating that message here would duplicate the single
			// source of it.
			return nil, false, nil
		}
		// With the surface inactive a SHOW kind the SI surface does not model
		// passes only when it reads an allowed system table (CHANGED SETTINGS,
		// SETTING, PRIVILEGES); CURRENT / ENABLED ROLES and CURRENT QUOTA are
		// refused with the table they read, and a kind in neither list reads
		// an unknown system table and is refused (spec 2026-09-26 §5, "The
		// system database").
		switch table, refused, unknown := systemTableShowRefusal(info); {
		case refused:
			return rejectShowSystemTable(sql, resp, table)
		case unknown:
			resp.StatementType = pb.StatementType_STATEMENT_TYPE_UNSPECIFIED
			resp.SqlAfterRewrite = sql
			rejectDBUnsupported(resp, engine.UnsupportedStatementMessage)
			return resp, true, nil
		}
		return passthroughDB(e, ast, sql, resp)
	}
	// showRewritten (SHOW TABLES) falls through to the synthetic enumeration.
	logical, present, resolved := showDatabaseTarget(info, dyn.GetUpstreamLogicalDatabaseInContext())
	if !resolved && info.HasDBClause {
		if nameresolve.StorageIntegritySurfaceActive(dyn) {
			rejectUnresolvedShowDatabase(resp, sql, info.ShowWhat)
		} else {
			rejectDBInvalid(resp, "SHOW TABLES target database is not statically resolvable")
		}
		return resp, true, nil
	}
	if !present {
		rejectDBInvalid(resp, "SHOW TABLES has no FROM clause and no upstream_logical_database_in_context is set; caller must send `USE <db>` or use `SHOW TABLES FROM <db>`")
		return resp, true, nil
	}
	if info.HasDBClause {
		if dot := strings.IndexByte(logical, '.'); dot >= 0 {
			logical = logical[:dot]
		}
	}
	if nameresolve.IsStorageIntegrityPhysicalDatabase(logical, dyn) {
		recordAccessedDatabase(resp, logical, dyn)
		rejectDBUnsupported(resp, nameresolve.StorageIntegrityPhysicalDatabaseRejectMessage(logical))
		return resp, true, nil
	}
	physical, ok := nameresolve.ResolvePhysicalDatabase(logical, dyn)
	if !ok {
		rejectDBInvalid(resp, "SHOW TABLES target logical database '"+logical+"' is not in database_map and not a known physical database; user does not have this database")
		return resp, true, nil
	}
	// The synthetic enumeration models SHOW [FULL] TABLES [{FROM|IN} <db>]
	// [[NOT] {LIKE|ILIKE} '<pattern>'] [LIMIT <n>]. A WHERE / FORMAT /
	// SETTINGS / INTO OUTFILE clause, a LIMIT that is not a plain decimal, an
	// empty or non-string pattern and the EXTENDED / TEMPORARY variants are
	// refused rather than dropped (mid-statement drop gate). TEMPORARY lists
	// the session's temporary tables, which no database filter covers.
	if (info.Trailing && info.TrailingLimit == "") || info.ShowExtended || info.ShowTemporary {
		rejectDBUnsupported(resp, engine.UnsupportedStatementMessage)
		return resp, true, nil
	}
	likeClause := ""
	if info.HasLike {
		pattern, ok := engine.DecodeStringLiteral(info.LikeRaw)
		if !ok || pattern == "" {
			rejectDBUnsupported(resp, engine.UnsupportedStatementMessage)
			return resp, true, nil
		}
		op := "LIKE"
		if info.LikeCaseInsensitive {
			op = "ILIKE"
		}
		if info.LikeNot {
			op = "NOT " + op
		}
		// The value ClickHouse decodes, re-escaped (as rewriter-grpc does with
		// ASTShowTablesQuery::like): `\_` survives as a literal underscore.
		likeClause = " WHERE name " + op + " '" + escapeSQLLiteral(pattern) + "'"
	}
	source := "system.tables"
	if key, ok := dyn.GetLogicalDatabaseToRemoteUpstreamIndex()[logical]; ok {
		up, ok := dyn.GetRemoteUpstreams()[key]
		if !ok {
			rejectDBInvalid(resp, "SHOW TABLES target logical database '"+logical+"' is mapped to remote upstream key '"+key+"' but that key is not in remote_upstreams")
			return resp, true, nil
		}
		source = "remote('" + escapeSQLLiteral(up.GetAddr()) + "', system, tables, '" + escapeSQLLiteral(up.GetUser()) + "', '" + escapeSQLLiteral(up.GetPassword()) + "')"
	}
	prefix := nameresolve.BuildDynamicTablePrefix(logical, dyn)
	ep := escapeSQLLiteral(prefix)
	ephys := escapeSQLLiteral(physical)
	columns, extra := "name", ""
	if info.ShowFull {
		// ClickHouse answers SHOW FULL TABLES with (name, engine).
		columns, extra = "name, engine", ", engine"
	}
	listing := "SELECT multiIf(startsWith(name, '" + ep + "'), substring(name, length('" + ep + "') + 1), name) AS name" + extra +
		" FROM (SELECT " + columns + " FROM " + source + " WHERE database = '" + ephys + "' AND startsWith(name, '" + ep + "'))"
	if !info.ShowFull && likeClause == "" && info.TrailingLimit == "" {
		resp.SqlAfterRewrite = listing
	} else {
		// The pattern and the limit apply to the logical name, after the
		// prefix is stripped, ordered by name as ClickHouse's own SHOW TABLES
		// is; an outer query keeps the filter off the stripped alias.
		resp.SqlAfterRewrite = "SELECT " + columns + " FROM (" + listing + ")" + likeClause + " ORDER BY name"
		if info.TrailingLimit != "" {
			resp.SqlAfterRewrite += " LIMIT " + info.TrailingLimit
		}
	}
	recordDatabaseRewrite(resp, logical, physical)
	return resp, true, nil
}

// rejectShowTargetStorageIntegrityNamespace closes the pass-through hole for
// every target-bearing SHOW variant. An explicit FROM/IN target wins over the
// logical session context. Physical safe/unsafe databases and logical databases
// owning an SI table are protocol-owned at database scope, so both are rejected
// with one database-shaped SI access event. Logical authorization is checked
// before the supported-but-forbidden response, matching all other indirect SI
// namespace surfaces.
//
// The COLUMNS/INDEX family additionally names a table, so a resolved table
// under a reserved physical database is rejected as the pair -- HouseGate's
// SI-flag path then sees the object rather than only its database. DICTIONARIES
// has no table clause, so that branch is inert for it and its existing corpus
// cases do not move.
func rejectShowTargetStorageIntegrityNamespace(resp *pb.RewriteSQLResponse, sql string, info engine.DBLevelInfo, dyn *pb.RewriteTableDynamicArgs) bool {
	if !nameresolve.StorageIntegritySurfaceActive(dyn) {
		return false
	}
	// A bare SHOW executes in the configured physical context. Guard reserved
	// physical databases before consulting the logical context; an explicit
	// FROM/IN target remains authoritative over both context fields.
	if !info.HasDBClause {
		physical := dyn.GetUpstreamPhysicalDatabaseInContext()
		if nameresolve.IsStorageIntegrityPhysicalDatabase(physical, dyn) {
			recordAccessedDatabase(resp, physical, dyn)
			resp.StatementType = pb.StatementType_STATEMENT_TYPE_UNSPECIFIED
			resp.SqlAfterRewrite = sql
			rejectDBUnsupported(resp, nameresolve.StorageIntegrityPhysicalDatabaseRejectMessage(physical))
			return true
		}
	}
	target, present, resolved := showDatabaseTarget(info, dyn.GetUpstreamLogicalDatabaseInContext())
	if !present {
		return false
	}
	if !resolved {
		rejectUnresolvedShowDatabase(resp, sql, info.ShowWhat)
		return true
	}
	if nameresolve.IsStorageIntegrityPhysicalDatabase(target, dyn) {
		resp.StatementType = pb.StatementType_STATEMENT_TYPE_UNSPECIFIED
		resp.SqlAfterRewrite = sql
		if info.HasTableClause && info.ShowTableResolved {
			recordAccessedStorageIntegrityPhysicalTable(resp, target, info.ShowTable)
			rejectDBUnsupported(resp, nameresolve.StorageIntegrityPhysicalRejectMessage(qualify(target, info.ShowTable)))
			return true
		}
		recordAccessedDatabase(resp, target, dyn)
		rejectDBUnsupported(resp, nameresolve.StorageIntegrityPhysicalDatabaseRejectMessage(target))
		return true
	}
	if !nameresolve.IsStorageIntegrityLogicalDatabase(target, dyn) {
		return false
	}
	logical, authorized := nameresolve.AuthorizeStorageIntegrityLogical(target, dyn)
	recordAccessedStorageIntegrityLogicalDatabaseUnique(resp, target, dyn)
	resp.StatementType = pb.StatementType_STATEMENT_TYPE_UNSPECIFIED
	resp.SqlAfterRewrite = sql
	if !authorized {
		rejectDBInvalid(resp, nameresolve.StorageIntegrityUnauthorizedMessage(logical))
		return true
	}
	rejectDBUnsupported(resp, nameresolve.StorageIntegrityLogicalDatabaseRejectMessage(logical))
	return true
}

// showDatabaseTarget distinguishes an absent FROM/IN clause from an explicit
// target that the parser cannot reduce to a static identifier. ParseDBLevel and
// the upstream context both supply semantic database names, so neither is
// decoded again here.
func showDatabaseTarget(info engine.DBLevelInfo, logicalContext string) (target string, present, resolved bool) {
	if info.HasDBClause {
		if !info.DBResolved || info.DB == "" {
			return "", true, false
		}
		return info.DB, true, true
	}
	if logicalContext == "" {
		return "", false, false
	}
	return logicalContext, true, true
}

func rejectUnresolvedShowDatabase(resp *pb.RewriteSQLResponse, sql, showWhat string) {
	resp.StatementType = pb.StatementType_STATEMENT_TYPE_UNSPECIFIED
	resp.SqlAfterRewrite = sql
	rejectDBUnsupported(resp, "storage-integrity SHOW "+showWhat+" database is not statically resolvable")
}

// dispatchShowDatabases ports show_databases.cc handleShowDatabasesQuery. With no
// dynamic_args it passes through. Otherwise it enumerates the LOGICAL database
// names from database_map (sorted by logical name, since protobuf map order is
// unspecified) as a UNION ALL of synthetic `SELECT '<logical>' AS name` rows.
// Trust anchor: an entry is surfaced only when its physical DB is declared in
// known_physical_databases — otherwise it is skipped (no subquery, no
// database_rewrites entry), and physical names never leak to the caller. When no
// entry survives, an empty-body sentinel (a SELECT of the empty string with
// WHERE 0) is used. An optional outer LIKE/ILIKE clause filters the logical names.
func dispatchShowDatabases(e engine.Engine, ast engine.AST, sql string, info engine.DBLevelInfo, dyn *pb.RewriteTableDynamicArgs) (*pb.RewriteSQLResponse, bool, error) {
	resp := newDBResp(pb.StatementType_STATEMENT_TYPE_SHOW_DATABASES)
	if dyn == nil {
		return passthroughDB(e, ast, sql, resp)
	}
	if info.Trailing || info.HasDBClause || info.ShowExtended || info.ShowFull || info.ShowTemporary ||
		(info.HasLike && !strings.HasPrefix(info.LikeRaw, "'")) {
		// The synthetic list models only an optional LIKE clause over a
		// single-quoted pattern (mid-statement drop gate): LIMIT / FORMAT /
		// SETTINGS / WHERE would be dropped, and ClickHouse rejects FROM / IN
		// for SHOW DATABASES, so the rewrite must not make it valid.
		rejectDBUnsupported(resp, engine.UnsupportedStatementMessage)
		return resp, true, nil
	}
	// Sort database_map by logical (protobuf map order is unspecified).
	type ent struct{ logical, physical string }
	var entries []ent
	for l, p := range dyn.GetDatabaseMap() {
		entries = append(entries, ent{l, p})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].logical < entries[j].logical })

	known := map[string]bool{}
	for _, p := range dyn.GetKnownPhysicalDatabases() {
		known[p] = true
	}
	var subqueries []string
	for _, en := range entries {
		if !known[en.physical] {
			continue // trust anchor: physical must be declared known
		}
		subqueries = append(subqueries, "SELECT '"+escapeSQLLiteral(en.logical)+"' AS name")
		recordDatabaseRewrite(resp, en.logical, en.physical)
	}
	body := "SELECT '' AS name WHERE 0"
	if len(subqueries) > 0 {
		body = strings.Join(subqueries, " UNION ALL ")
	}
	resp.SqlAfterRewrite = "SELECT name FROM (" + body + ")" + buildLikeClause(info) + " ORDER BY name"
	return resp, true, nil
}

// buildLikeClause renders " WHERE name <op> '<pat>'" or "" when no LIKE. Mirrors
// the C++ buildLikeClause (show_databases.cc:20-29).
func buildLikeClause(info engine.DBLevelInfo) string {
	if !info.HasLike {
		return ""
	}
	op := "LIKE"
	if info.LikeCaseInsensitive {
		op = "ILIKE"
	}
	if info.LikeNot {
		op = "NOT " + op
	}
	// The raw lexeme, not the decoded value: ClickHouse reads `\_` and `\%` in a
	// LIKE pattern as a literal underscore / percent, and re-escaping the
	// decoded text would turn them into wildcards. The caller guarantees the
	// lexeme is a single-quoted string literal.
	return " WHERE name " + op + " " + info.LikeRaw
}

// escapeSQLLiteral makes s safe to embed inside a single-quoted ClickHouse
// string literal. ClickHouse honours BOTH ” and \' as an escaped quote inside
// a single-quoted literal, so a value ending in a backslash would otherwise
// escape the closing quote and swallow whatever follows. Backslashes are
// therefore doubled BEFORE quotes are doubled (Spec I D4).
func escapeSQLLiteral(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), "'", "''")
}

// dispatchShowTableTarget resolves the table of a SHOW COLUMNS / INDEX family
// statement (unqualified, or with the database the statement names) through
// decideWriteTarget, like EXISTS / SHOW CREATE / DESCRIBE, and splices the
// qualified physical name into the original text in place of the table and
// database clauses.
func dispatchShowTableTarget(e engine.Engine, sql string, info engine.DBLevelInfo, dyn *pb.RewriteTableDynamicArgs, resp *pb.RewriteSQLResponse) (*pb.RewriteSQLResponse, bool, error) {
	sel := nameresolve.Selection{Mode: nameresolve.ModeDynamic, Dynamic: dyn}
	if resp.TableRewrites == nil {
		resp.TableRewrites = map[string]string{}
	}
	tt := engine.TableTarget{Table: info.ShowTable}
	if info.HasDBClause {
		tt.DB = info.DB
	}
	d, ok := decideWriteTarget(tt, "SHOW "+info.ShowWhat, sel, resp)
	if !ok {
		alignUnmappedLogicalMessage(resp, "SHOW COLUMNS")
		resp.SqlAfterRewrite = sql
		return resp, true, nil
	}
	if d.Action != engine.ActionRename {
		return passthroughOriginalDB(sql, resp)
	}
	out, err := engine.SpliceShowTable(e, sql, engine.QuoteQualified(d.NewDB, d.NewTable))
	if err != nil {
		return nil, false, err
	}
	resp.SqlAfterRewrite = out
	return resp, true, nil
}

// rejectShowBody refuses a verbatim-forwarded SHOW statement whose trailing
// clauses carry SQL that could read a table (spec 2026-09-26 R7): the
// statement is forwarded as written, so nothing there would be rewritten.
func rejectShowBody(sql string, resp *pb.RewriteSQLResponse) (*pb.RewriteSQLResponse, bool, error) {
	resp.StatementType = pb.StatementType_STATEMENT_TYPE_UNSPECIFIED
	resp.SqlAfterRewrite = sql
	rejectDBUnsupported(resp, engine.UnsupportedStatementMessage)
	return resp, true, nil
}

// showBodyRejection refuses a verbatim-forwarded SHOW statement whose trailing
// clauses name a storage-integrity physical or reserved database while the SI
// surface is active (T3 defers those names to the SI handlers, which never see
// the SHOW body), with the SI physical-name message; then one whose trailing
// clauses carry SQL that could read a table.
func showBodyRejection(e engine.Engine, info engine.DBLevelInfo, sql string, dyn *pb.RewriteTableDynamicArgs, resp *pb.RewriteSQLResponse) (*pb.RewriteSQLResponse, bool) {
	if nameresolve.StorageIntegritySurfaceActive(dyn) {
		for _, tt := range engine.ShowBodyQualifiedNames(e, info, sql) {
			if nameresolve.IsStorageIntegrityPhysicalDatabase(tt.DB, dyn) {
				recordAccessedStorageIntegrityPhysicalTable(resp, tt.DB, tt.Table)
				resp.StatementType = pb.StatementType_STATEMENT_TYPE_UNSPECIFIED
				resp.SqlAfterRewrite = sql
				rejectDBUnsupported(resp, nameresolve.StorageIntegrityPhysicalRejectMessage(qualify(tt.DB, tt.Table)))
				return resp, true
			}
		}
	}
	if engine.ShowBodyIsUngoverned(e, info, sql) {
		r, _, _ := rejectShowBody(sql, resp)
		return r, true
	}
	return nil, false
}
