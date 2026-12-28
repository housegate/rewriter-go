package handlers

import (
	"errors"
	"strings"

	"github.com/housegate/rewriter-go/internal/engine"
	"github.com/housegate/rewriter-go/internal/nameresolve"
	"github.com/housegate/rewriter-proto/gen/pb"
)

// RewriteWrite ports handleWriteQuery. Returns (resp, handled, err):
//
//	handled=true  → resp is final (Success or a reject code).
//	handled=false → not a write this phase handles; caller falls through to SELECT.
//	err != nil    → unexpected/internal engine failure → native fail-opens.
//
// sql (original source) is threaded for the INSERT payload splice (Task 9) and
// tier-C raw splice (Task 10); structured kinds ignore it.
func RewriteWrite(e engine.Engine, ast engine.AST, sql string, opts []*pb.RewriteOption) (*pb.RewriteSQLResponse, bool, error) {
	info, err := engine.InspectWrite(ast)
	if err != nil {
		return nil, false, err
	}
	sel := nameresolve.FindActive(opts)
	siDrop, err := storageIntegrityDropAllowed(e, sql, info, sel)
	if err != nil {
		return nil, false, err
	}
	if resp, rejected, err := preflightStorageIntegrityWrite(e, ast, sql, info, sel, siDrop); err != nil {
		return nil, false, err
	} else if rejected {
		return resp, true, nil
	}

	switch info.Kind {
	case engine.NodeCreateTable:
		return dispatchCreateTable(e, ast, sql, info, opts, sel)
	case engine.NodeDropTable, engine.NodeDropView, engine.NodeTruncate:
		return dispatchDropLike(e, ast, sql, info, sel, siDrop)
	case engine.NodeAlterTable:
		return dispatchAlter(e, ast, info, sel)
	case engine.NodeUpdate:
		return dispatchSingle(e, ast, info, sel, pb.StatementType_STATEMENT_TYPE_UPDATE)
	case engine.NodeDelete:
		return dispatchSingle(e, ast, info, sel, pb.StatementType_STATEMENT_TYPE_DELETE)
	case engine.NodeCreateView:
		return dispatchView(e, ast, sql, info, opts, sel)
	case engine.NodeInsert:
		return dispatchInsert(e, ast, sql, info, opts, sel)
	case engine.NodeCommand:
		// A command whose write class the two lexers read differently is
		// refused, in every mode, instead of being routed by either reading.
		if ambiguous, err := engine.CommandClassIsAmbiguous(e, ast); err != nil {
			return nil, false, err
		} else if ambiguous {
			resp := newWriteResp(pb.StatementType_STATEMENT_TYPE_UNSPECIFIED)
			rejectUnsupported(resp, engine.UnsupportedStatementMessage)
			resp.SqlAfterRewrite = sql
			return resp, true, nil
		}
		return dispatchCommand(e, ast, sql, info, sel)
	case engine.NodeRaw:
		// DDL polyglot couldn't structure (CREATE LIVE/WINDOW VIEW, ALTER
		// DATABASE, …). C++ rejects each via its structured guard; we reject by
		// inspecting the raw SQL (Task 13).
		return dispatchRawReject(e, ast)
	case engine.NodeCopy:
		// COPY … FROM/TO — C++ QueryKind::Copy reject (writes.cc).
		resp := newWriteResp(pb.StatementType_STATEMENT_TYPE_UNSPECIFIED)
		rejectUnsupported(resp, "COPY is not supported")
		return resp, true, nil
	default:
		// CREATE DATABASE / DROP DATABASE (NodeCreateDB/NodeDropDB) and anything
		// else this phase doesn't structure fall through here (handled=false) so
		// the caller routes them to RewriteDBLevel / SELECT.
		return nil, false, nil
	}
}

// storageIntegrityDropAllowed reports whether this statement takes the V2
// DROP TABLE exemption: the effective selection carries contract V2 and the
// statement is exactly `DROP TABLE [IF EXISTS] name[, name...] [SYNC]`
// (engine.PlainDropTable). ON CLUSTER, TEMPORARY, IF EMPTY, FORMAT and
// SETTINGS keep the V1 rejection; DROP VIEW, DROP DICTIONARY and TRUNCATE are
// different node kinds and never qualify.
func storageIntegrityDropAllowed(e engine.Engine, sql string, info engine.WriteInfo, sel nameresolve.Selection) (bool, error) {
	if info.Kind != engine.NodeDropTable || !nameresolve.StorageIntegrityDropContract(sel) {
		return false, nil
	}
	return engine.PlainDropTable(e, sql)
}

// preflightStorageIntegrityWrite runs before statement-specific generic guards
// (multi-DROP, cross-table ALTER, AS table-function, bare rejects). Otherwise
// those guards can return a non-Success response without the SI access marker
// Housegate needs to keep fail-closed semantics. siDrop admits authorized
// logical SI targets of a V2 plain DROP TABLE, exactly as INSERT targets are
// admitted for the signed ingress lane.
func preflightStorageIntegrityWrite(e engine.Engine, ast engine.AST, sql string, info engine.WriteInfo, sel nameresolve.Selection, siDrop bool) (*pb.RewriteSQLResponse, bool, error) {
	if sel.Mode != nameresolve.ModeDynamic {
		return nil, false, nil
	}
	// RewriteWrite is probed before the SELECT dispatcher. Never let write-side
	// namespace policy claim a read root; SELECT applies the same extractor with
	// RewriteError semantics and preserves ordinary accessed-table bookkeeping.
	switch info.Kind {
	case engine.NodeSelect, engine.NodeUnion, engine.NodeIntersect, engine.NodeExcept:
		return nil, false, nil
	}
	// reference marks tt as a table the statement only reads (a mutation
	// operand), which gets the reference message rather than the target one.
	inspectTarget := func(tt engine.TableTarget, allowLogicalTarget, reference bool) (*pb.RewriteSQLResponse, bool) {
		if tt.Table == "" {
			if tt.DB != "" && nameresolve.IsStorageIntegrityPhysicalDatabase(tt.DB, sel.Dynamic) {
				resp := newWriteResp(pb.StatementType_STATEMENT_TYPE_UNSPECIFIED)
				recordAccessedDatabase(resp, tt.DB, sel.Dynamic)
				rejectUnsupported(resp, nameresolve.StorageIntegrityPhysicalDatabaseRejectMessage(tt.DB))
				return resp, true
			}
			return nil, false
		}
		key := qualify(tt.DB, tt.Table)
		if _, ok := nameresolve.LookupStorageIntegrityPhysical(tt.DB, tt.Table, sel.Dynamic); ok {
			resp := newWriteResp(pb.StatementType_STATEMENT_TYPE_UNSPECIFIED)
			recordAccessedWrite(resp, tt, sel)
			rejectUnsupported(resp, nameresolve.StorageIntegrityPhysicalRejectMessage(key))
			return resp, true
		}
		if _, logicalKey, ok := nameresolve.LookupStorageIntegrity(tt.DB, tt.Table, sel.Dynamic); ok {
			logical, authorized := nameresolve.AuthorizeStorageIntegrityLogical(tt.DB, sel.Dynamic)
			if !authorized {
				resp := newWriteResp(pb.StatementType_STATEMENT_TYPE_UNSPECIFIED)
				recordAccessedWrite(resp, tt, sel)
				rejectInvalid(resp, nameresolve.StorageIntegrityUnauthorizedMessage(logical))
				return resp, true
			}
			if allowLogicalTarget {
				// Authorized signed ingress owns logical SI INSERT acceptance; a V2
				// plain DROP TABLE drops only the ordinary physical table.
				return nil, false
			}
			resp := newWriteResp(pb.StatementType_STATEMENT_TYPE_UNSPECIFIED)
			recordAccessedWrite(resp, tt, sel)
			if reference {
				rejectUnsupported(resp, nameresolve.StorageIntegrityReferenceRejectMessage(logicalKey))
			} else {
				rejectUnsupported(resp, nameresolve.StorageIntegrityAppendOnlyMessage(logicalKey, sel.Dynamic))
			}
			return resp, true
		}
		return nil, false
	}

	targets, err := engine.AllWriteTargets(e, ast)
	if err != nil {
		return nil, false, err
	}
	seen := map[engine.TableTarget]bool{}
	for _, tt := range targets {
		id := tt.Identity()
		if seen[id] {
			continue
		}
		seen[id] = true
		if resp, rejected := inspectTarget(tt, info.Kind == engine.NodeInsert || siDrop, false); rejected {
			return resp, true, nil
		}
	}

	// UPDATE/DELETE mutation expressions may carry SELECT subqueries even when
	// their outer write target is ordinary. Inspect the grammar surfaces in the
	// same order as ClickHouse: UPDATE assignments before predicate, DELETE
	// predicate only. Opaque ALTER mutations go through an exact sentinel probe
	// in the engine package. If that adapter cannot prove its complete surface,
	// active storage integrity must reject generically rather than return a Go
	// error that legacy callers could treat as fail-open.
	if nameresolve.StorageIntegritySurfaceActive(sel.Dynamic) {
		mutation, err := engine.CollectMutationReadSurface(e, ast, sql)
		if err != nil {
			resp := newWriteResp(pb.StatementType_STATEMENT_TYPE_UNSPECIFIED)
			rejectUnsupported(resp, "statement is not supported")
			resp.SqlAfterRewrite = sql
			return resp, true, nil
		}
		for _, reads := range []engine.MutationReadSet{mutation.Assignments, mutation.Predicate} {
			for _, read := range reads.Ordered {
				switch read.Kind {
				case engine.MutationReadTable:
					if resp, rejected := inspectTarget(read.Table, false, true); rejected {
						resp.SqlAfterRewrite = sql
						return resp, true, nil
					}
				case engine.MutationReadNamespace:
					resp := newWriteResp(pb.StatementType_STATEMENT_TYPE_UNSPECIFIED)
					if rejectStorageIntegrityNamespaces(e, resp, []engine.NamespaceRef{read.Namespace}, sel, pb.RewriteCode_UnsupportedStatement) {
						resp.SqlAfterRewrite = sql
						return resp, true, nil
					}
				}
			}
		}
	}

	// Namespace-bearing reads/writes that are not ordinary table nodes share
	// one extractor and one fail-closed policy. This covers IN <table>, local
	// catalog table functions, INSERT INTO FUNCTION, and CREATE TABLE engine
	// sources before any command-specific generic reject can erase SI metadata.
	// An identifier IN operand (spec 2026-09-26 T4) is a real table target the
	// SELECT pipeline rewrites through an ordinary TableDecision, not a
	// namespace reference. Write-dispatched statements have no equivalent
	// rewrite pass over every embedded read, so both kinds are checked here
	// (e.g. a direct `in(id, hg_safe.db1__t)` inside an INSERT … SELECT or
	// CREATE VIEW body).
	namespaceRefs, err := engine.CollectNamespaceAndInTableRefs(ast)
	if err != nil {
		return nil, false, err
	}
	namespaceResp := newWriteResp(pb.StatementType_STATEMENT_TYPE_UNSPECIFIED)
	if rejectStorageIntegrityNamespaces(e, namespaceResp, namespaceRefs, sel, pb.RewriteCode_UnsupportedStatement) {
		return namespaceResp, true, nil
	}
	// Controller ruling 1 (spec 2026-09-26 T5, Task 7): while the
	// storage-integrity surface is active, PreflightTableReferences does NOT
	// run the table-function/table-engine/table-setting allowlists (that
	// would risk pre-empting an SI-owned message this corpus pins) — run the
	// same check here instead, now that the SI namespace policy above has
	// already had first refusal.
	if nameresolve.StorageIntegritySurfaceActive(sel.Dynamic) {
		if rejected, cerr := rejectDisallowedCarriers(e, ast, namespaceResp); cerr != nil {
			return nil, false, cerr
		} else if rejected {
			return namespaceResp, true, nil
		}
		if rejected, rerr := rejectUngovernedReads(e, ast, sql, sel, namespaceResp); rerr != nil {
			return nil, false, rerr
		} else if rejected {
			namespaceResp.SqlAfterRewrite = sql
			return namespaceResp, true, nil
		}
	}

	// CREATE TABLE AS SELECT and INSERT ... SELECT embedded sources are no
	// longer preflight-rejected here (spec 2026-09-26 T4, second half): the
	// body pipeline (rewriteEmbeddedBody, dispatchInsert/dispatchCreateTable)
	// now routes them through the same SELECT pipeline as a view body, so an
	// SI source becomes the derived safe/unsafe read the FROM path emits
	// instead of a blanket reject.
	return nil, false, nil
}

func newWriteResp(stmt pb.StatementType) *pb.RewriteSQLResponse {
	return &pb.RewriteSQLResponse{
		Code: pb.RewriteCode_Success, Message: "success",
		StatementType: stmt, TableRewrites: map[string]string{},
	}
}

// rejectUnsupported/rejectInvalid set the reject code+message, but ONLY when the
// response is still Success — so the FIRST reject in a multi-slot statement wins
// and a later slot can't clobber it.
func rejectUnsupported(resp *pb.RewriteSQLResponse, msg string) {
	if resp.Code == pb.RewriteCode_Success {
		resp.Code = pb.RewriteCode_UnsupportedStatement
		resp.Message = msg
	}
}

func rejectInvalid(resp *pb.RewriteSQLResponse, msg string) {
	if resp.Code == pb.RewriteCode_Success {
		resp.Code = pb.RewriteCode_InvalidRewriteRequest
		resp.Message = msg
	}
}

// decideWriteTarget is the STRICT per-target policy (C++ rewriteOneTarget): records
// the access + table_rewrites, and on a remote/invalid hit populates resp with the
// reject code and returns ok=false so the caller short-circuits.
func decideWriteTarget(tt engine.TableTarget, kind string, sel nameresolve.Selection, resp *pb.RewriteSQLResponse) (engine.TableDecision, bool) {
	recordAccessedWrite(resp, tt, sel) // record BEFORE any reject (C++ writes.cc:118)
	// Spec G §4.4: every non-INSERT slot resolving to a storage-integrity
	// table is refused (INSERT stays on the ordinary path — the caller's
	// signed ingress owns that decision, see plan deviation D-1). Under
	// contract V2 a DROP TABLE slot also takes the ordinary path: preflight
	// has already refused every SI target of a DROP TABLE that is not plain.
	if sel.Mode == nameresolve.ModeDynamic && kind != engine.NodeInsert &&
		!(kind == engine.NodeDropTable && nameresolve.StorageIntegrityDropContract(sel)) {
		if _, key, ok := nameresolve.LookupStorageIntegrity(tt.DB, tt.Table, sel.Dynamic); ok {
			rejectUnsupported(resp, nameresolve.StorageIntegrityAppendOnlyMessage(key, sel.Dynamic))
			return engine.TableDecision{}, false
		}
	}
	o := nameresolve.Resolve(tt.DB, tt.Table, sel)
	switch o.Status {
	case nameresolve.StatusRewrite:
		recordRewrite(resp.TableRewrites, tt, o.PhysicalDB, o.NewTable)
		return engine.TableDecision{Action: engine.ActionRename, NewDB: o.PhysicalDB, NewTable: o.NewTable}, true
	case nameresolve.StatusRemote, nameresolve.StatusRemoteUnsupported:
		rejectUnsupported(resp, kind+" target maps to a remote upstream; remote() can only appear as a SELECT-side table function")
		return engine.TableDecision{}, false
	case nameresolve.StatusInvalid:
		rejectInvalid(resp, o.RejectReason)
		return engine.TableDecision{}, false
	default: // StatusPassthrough
		return engine.TableDecision{Action: engine.ActionSkip}, true
	}
}

// recordAccessedWrite appends one AccessedTable for a write target (skip Table=="").
// Appends in encounter order (no dedup/sort — writes have 1-2 targets). Mirrors C++
// recordAccessedTable; reuses nameresolve.ResolveAccessed.
func recordAccessedWrite(resp *pb.RewriteSQLResponse, tt engine.TableTarget, sel nameresolve.Selection) {
	if tt.Table == "" {
		return
	}
	a := nameresolve.ResolveAccessed(tt.DB, tt.Table, sel)
	resp.OriginalAccessedTables = append(resp.OriginalAccessedTables, &pb.AccessedTable{
		OriginalDatabase: tt.DB, OriginalTable: tt.Table,
		LogicalDatabase: a.LogicalDB, PhysicalDatabase: a.PhysicalDB, IsRemote: a.IsRemote,
		IsStorageIntegrity: a.IsStorageIntegrity,
	})
}

// applyStructuredSlots strict-decides each slot in document order (SHORT-CIRCUIT on
// the first reject, recording access/rewrites incrementally — see the finishStructured
// note below), then applies the surviving renames to the AST. Returns
// (rewrittenAST, ok): when ok==false the reject is already populated in resp and the
// returned AST is unset. err is reserved for an unexpected engine failure.
//
// It decides slots HERE (not inside the RewriteWriteTargets callback) so it can
// SHORT-CIRCUIT on the first reject — exactly like C++ handleWriteQuery, which
// returns Rejected the instant a rewriteOneTarget fails, never recording a later
// slot's access/table_rewrites. RewriteWriteTargets has no early-exit, so feeding
// it a decide callback that records side-effects would over-record on a multi-slot
// reject (e.g. CREATE TABLE db.t AS db2.src where db.t rejects must yield 1
// accessed table + 0 rewrites, not 2 + 1; likewise a rejecting view name must not
// record its MV TO target). Surviving renames are keyed by WriteRole, which is
// unique per statement (create/clone_source/view_to/drop/...).
func applyStructuredSlots(ast engine.AST, info engine.WriteInfo, sel nameresolve.Selection, resp *pb.RewriteSQLResponse) (engine.AST, bool, error) {
	decisions := make(map[engine.WriteRole]engine.TableDecision, len(info.Slots))
	for _, s := range info.Slots {
		d, ok := decideWriteTarget(s.Target, info.Kind, sel, resp)
		if !ok {
			return nil, false, nil // reject populated; stop here (C++ short-circuit)
		}
		if d.Action == engine.ActionRename {
			decisions[s.Role] = d
		}
	}
	rewritten, err := engine.RewriteWriteTargets(ast, func(s engine.WriteSlot) engine.TableDecision {
		if d, ok := decisions[s.Role]; ok {
			return d
		}
		return engine.TableDecision{Action: engine.ActionSkip}
	})
	return rewritten, err == nil, err
}

// finishStructured strict-decides each slot, rewrites, regenerates. Shared by the
// structured kinds (create_table name+clone_source, drop, alter, update, delete).
// The slot decide+apply (with its short-circuit) lives in applyStructuredSlots so
// the view handler can reuse the identical logic for its name+TO slots.
func finishStructured(e engine.Engine, ast engine.AST, info engine.WriteInfo, sel nameresolve.Selection, resp *pb.RewriteSQLResponse) (*pb.RewriteSQLResponse, bool, error) {
	rewritten, ok, err := applyStructuredSlots(ast, info, sel, resp)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return resp, true, nil // reject populated by applyStructuredSlots
	}
	out, err := e.Generate(rewritten)
	if err != nil {
		return nil, false, err
	}
	resp.SqlAfterRewrite = out
	return resp, true, nil
}

func dispatchSingle(e engine.Engine, ast engine.AST, info engine.WriteInfo, sel nameresolve.Selection, stmt pb.StatementType) (*pb.RewriteSQLResponse, bool, error) {
	return finishStructured(e, ast, info, sel, newWriteResp(stmt))
}

// dispatchCreateTable ports the plain-CREATE-TABLE half of C++ handleWriteQuery.
// It rewrites the create name + clone_source (RoleCreate/RoleCloneSource slots,
// short-circuiting on a remote/invalid reject like every other structured
// write), then — for CREATE TABLE ... AS SELECT — runs the embedded body
// through the same SELECT pipeline a view body uses (rewriteEmbeddedBody),
// merging its bookkeeping into resp before regenerating (spec 2026-09-26 T4,
// second half). `EMPTY AS SELECT` reaches this handler without its EMPTY
// keyword (doRewrite strips it and puts it back), so its body is rewritten too.
func dispatchCreateTable(e engine.Engine, ast engine.AST, sql string, info engine.WriteInfo, opts []*pb.RewriteOption, sel nameresolve.Selection) (*pb.RewriteSQLResponse, bool, error) {
	resp := newWriteResp(pb.StatementType_STATEMENT_TYPE_CREATE_TABLE)
	if info.AsTableFunction {
		rejectUnsupported(resp, "CREATE TABLE AS table_function(...) is not supported")
		return resp, true, nil
	}
	if info.IsDictionary {
		// CREATE DICTIONARY folds into a create_table node (table_modifier ==
		// "DICTIONARY"); C++ rejects via ASTCreateQuery::is_dictionary (writes.cc:270).
		rejectUnsupported(resp, "CREATE DICTIONARY is not supported")
		return resp, true, nil
	}
	if sel.Mode == nameresolve.ModeDynamic && engine.CreateHeaderHasInnerStorage(e, sql) {
		// Spec 2026-09-26 §5: a TimeSeries DATA / TAGS / METRICS INNER UUID
		// target names an inner table's engine the T3 / T5 checks cannot see.
		rejectUnsupported(resp, engine.UnsupportedStatementMessage)
		resp.SqlAfterRewrite = sql
		return resp, true, nil
	}
	if rejected, err := rejectStatementLevelWith(ast, sql, resp); err != nil || rejected {
		return resp, rejected, err
	}
	rewritten, ok, err := applyStructuredSlots(ast, info, sel, resp)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return resp, true, nil // reject populated by applyStructuredSlots
	}
	rewritten, ok, err = rewriteEmbeddedBody(e, rewritten, sql, opts, engine.ExtractCreateSelectBody, engine.SetCreateSelectBody, resp, sel, false)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return resp, true, nil
	}
	out, err := e.Generate(rewritten)
	if err != nil {
		return nil, false, err
	}
	resp.SqlAfterRewrite = out
	return resp, true, nil
}

func dispatchDropLike(e engine.Engine, ast engine.AST, sql string, info engine.WriteInfo, sel nameresolve.Selection, siDrop bool) (*pb.RewriteSQLResponse, bool, error) {
	stmt := pb.StatementType_STATEMENT_TYPE_DROP_TABLE
	switch info.Kind {
	case engine.NodeDropView:
		stmt = pb.StatementType_STATEMENT_TYPE_DROP_VIEW
	case engine.NodeTruncate:
		stmt = pb.StatementType_STATEMENT_TYPE_TRUNCATE_TABLE
	}
	resp := newWriteResp(stmt)
	// TRUNCATE non-table reject (Task 13). Polyglot flattens TRUNCATE VIEW / ALL
	// TABLES FROM / DATABASE into a `truncate` node that LOSES the real object
	// (VIEW/ALL mis-parse as the table name, target stays "Table"; only DATABASE
	// flips target to "Database"). So we reject on EITHER signal: a non-"Table"
	// target (covers DATABASE) OR a raw-SQL object keyword that is not TABLE
	// (covers VIEW/ALL/DICTIONARY). Mirrors C++ writes.cc:387-412 which rejects
	// DROP/TRUNCATE on DICTIONARY, TRUNCATE on VIEW, and TRUNCATE DATABASE / ALL.
	if info.Kind == engine.NodeTruncate {
		if (info.TruncateTarget != "" && info.TruncateTarget != "Table") || !truncateObjectIsTable(sql) {
			rejectUnsupported(resp, "TRUNCATE VIEW / DATABASE / ALL TABLES FROM is not supported; only TRUNCATE TABLE is allowed")
			return resp, true, nil
		}
	}
	// Contract V2 accepts a plain multi-table DROP TABLE, whose targets may mix
	// storage-integrity and ordinary tables; everything else stays rejected.
	if info.Multi && !siDrop {
		rejectUnsupported(resp, "multi-table DROP/TRUNCATE is not supported")
		return resp, true, nil
	}
	return finishStructured(e, ast, info, sel, resp)
}

// truncateObjectIsTable reports whether the object keyword in a raw TRUNCATE
// statement is TABLE (the only accepted form). It keyword-scans the SQL: find the
// "TRUNCATE" token, skip an optional "TEMPORARY", and the next token is the object
// keyword — true ONLY when it equals "TABLE". This is needed because polyglot's
// `truncate` AST mis-parses VIEW/ALL as the table name (the structured `target`
// stays "Table"), so the raw text is the only faithful discriminator for those.
// A bare `TRUNCATE db.t` (no object keyword — ClickHouse allows implicit TABLE) is
// NOT emitted by polyglot for this phase; defensively, an absent/unknown next
// token is treated as not-TABLE so the caller rejects rather than corrupts.
func truncateObjectIsTable(sql string) bool {
	fields := strings.Fields(strings.ToUpper(sql))
	for i, f := range fields {
		if f != "TRUNCATE" {
			continue
		}
		j := i + 1
		if j < len(fields) && fields[j] == "TEMPORARY" {
			j++
		}
		return j < len(fields) && fields[j] == "TABLE"
	}
	return false
}

func dispatchAlter(e engine.Engine, ast engine.AST, info engine.WriteInfo, sel nameresolve.Selection) (*pb.RewriteSQLResponse, bool, error) {
	resp := newWriteResp(pb.StatementType_STATEMENT_TYPE_ALTER_TABLE)
	if info.CrossTable {
		rejectUnsupported(resp, alterCrossTableMessage)
		return resp, true, nil
	}
	return finishStructured(e, ast, info, sel, resp)
}

// dispatchView ports C++ handleViewCreate. It rewrites three things, in order:
//  1. the view name (RoleCreate slot);
//  2. a materialized view's TO target (RoleViewTo slot), when present;
//  3. the view body SELECT, via the full Phase-1 pipeline (rewriteSelectCore),
//     merging the body's table_rewrites/accessed/failed-CTE bookkeeping into resp.
//
// Steps 1+2 go through applyStructuredSlots so a rejecting view name SHORT-CIRCUITS
// before the TO target's access is recorded and before the body is touched —
// matching C++, which returns Rejected the instant the name rewrite fails
// (writes.cc:205-229). LIVE/WINDOW views are not modeled here (the C++ caller
// rejects them upstream; Polyglot surfaces no such body for this phase).
func dispatchView(e engine.Engine, ast engine.AST, sql string, info engine.WriteInfo, opts []*pb.RewriteOption, sel nameresolve.Selection) (*pb.RewriteSQLResponse, bool, error) {
	stmt := pb.StatementType_STATEMENT_TYPE_CREATE_VIEW
	if info.Materialized {
		stmt = pb.StatementType_STATEMENT_TYPE_CREATE_MATERIALIZED_VIEW
	}
	resp := newWriteResp(stmt)
	if sel.Mode == nameresolve.ModeDynamic && engine.CreateViewHasRefresh(e, sql) {
		// Spec 2026-09-26 R12: the generator drops REFRESH … [APPEND] TO.
		rejectUnsupported(resp, engine.UnsupportedStatementMessage)
		resp.SqlAfterRewrite = sql
		return resp, true, nil
	}
	if sel.Mode == nameresolve.ModeDynamic && engine.CreateHeaderHasInnerStorage(e, sql) {
		// Spec 2026-09-26 §5: TO INNER [UUID] names an inner table's engine
		// the T3 / T5 checks cannot see.
		rejectUnsupported(resp, engine.UnsupportedStatementMessage)
		resp.SqlAfterRewrite = sql
		return resp, true, nil
	}

	// 1+2. View name + MV TO target — strict, short-circuiting (C++ writes.cc:205-229).
	rewritten, ok, err := applyStructuredSlots(ast, info, sel, resp)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return resp, true, nil // reject populated; TO target/body NOT processed
	}

	// 3. Body SELECT — full Phase-1 pipeline; merge its bookkeeping into resp
	//    (C++ rewriteEmbeddedViewBody, writes.cc:231-247).
	if info.HasViewBody {
		body, has, err := engine.ExtractViewBody(rewritten)
		if err != nil {
			return nil, false, err
		}
		if has {
			newBody, bodyResp, err := rewriteSelectCore(e, body, opts, sql)
			if err != nil {
				return nil, false, err
			}
			mergeViewBody(resp, bodyResp)
			if rejectStorageIntegrityBodyReads(resp, bodyResp, sel) {
				return resp, true, nil
			}
			if bodyResp.Code != pb.RewriteCode_Success {
				resp.Code, resp.Message = bodyResp.Code, bodyResp.Message
				clearOnUnresolved(resp)
				return resp, true, nil
			}
			if rewritten, err = engine.SetViewBody(rewritten, newBody); err != nil {
				return nil, false, err
			}
		}
	}

	out, err := e.Generate(rewritten)
	if err != nil {
		return nil, false, err
	}
	resp.SqlAfterRewrite = out
	return resp, true, nil
}

// dispatchInsert ports C++ handleWriteQuery's INSERT block (writes.cc:503-537).
// It rejects the two unrewriteable forms first — INSERT INTO FUNCTION(...) and a
// missing target table — then rewrites the SINGLE insert target via the shared
// applyStructuredSlots (which records access + table_rewrites and short-circuits
// on a remote/invalid reject). The embedded SELECT of an INSERT…SELECT is then
// routed through the same pipeline a view body uses (rewriteEmbeddedBody), so its
// FROM/IN sources are rewritten and reported — merging into resp before the
// insert.table slot's bookkeeping — and an SI source becomes the derived
// safe/unsafe read instead of forwarding a raw physical name (spec 2026-09-26
// T4, second half). A VALUES insert or a FORMAT data clause has no read body
// (isReadBody), so the step is a no-op for those. GenerateInsert regenerates the
// prelude and, for a FORMAT data clause, splices the original inline payload
// back verbatim (a plain VALUES / INSERT…SELECT has no payload tail and just
// round-trips through Generate).
func dispatchInsert(e engine.Engine, ast engine.AST, sql string, info engine.WriteInfo, opts []*pb.RewriteOption, sel nameresolve.Selection) (*pb.RewriteSQLResponse, bool, error) {
	resp := newWriteResp(pb.StatementType_STATEMENT_TYPE_INSERT)
	if sel.Mode == nameresolve.ModeDynamic && engine.InsertFromInfile(e, sql) {
		// Spec 2026-09-26 R12: polyglot reads FROM INFILE as a table source.
		rejectUnsupported(resp, engine.UnsupportedStatementMessage)
		resp.SqlAfterRewrite = sql
		return resp, true, nil
	}
	if info.AsTableFunction {
		rejectUnsupported(resp, "INSERT INTO FUNCTION(...) is not supported")
		return resp, true, nil
	}
	if info.MissingTable {
		rejectUnsupported(resp, "INSERT target table is missing")
		return resp, true, nil
	}
	if rejected, err := rejectStatementLevelWith(ast, sql, resp); err != nil || rejected {
		return resp, rejected, err
	}
	rewritten, ok, err := applyStructuredSlots(ast, info, sel, resp)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return resp, true, nil // reject populated by applyStructuredSlots
	}
	rewritten, ok, err = rewriteEmbeddedBody(e, rewritten, sql, opts, engine.ExtractInsertBody, engine.SetInsertBody, resp,
		sel, insertTargetIsStorageIntegrity(info, sel))
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return resp, true, nil
	}
	out, err := engine.GenerateInsert(e, sql, rewritten)
	if err != nil {
		return nil, false, err
	}
	resp.SqlAfterRewrite = out
	return resp, true, nil
}

// rejectStatementLevelWith refuses, in every mode, an INSERT or CREATE TABLE
// with a WITH clause ahead of the statement keyword
// (engine.StatementLevelWith): no pipeline rewrites or reports that clause's
// reads, so forwarding it would run them as written.
func rejectStatementLevelWith(ast engine.AST, sql string, resp *pb.RewriteSQLResponse) (bool, error) {
	with, err := engine.StatementLevelWith(ast)
	if err != nil || !with {
		return false, err
	}
	rejectUnsupported(resp, engine.UnsupportedStatementMessage)
	resp.SqlAfterRewrite = sql
	return true, nil
}

// rewriteEmbeddedBody runs the SELECT pipeline over an INSERT … SELECT or
// CREATE TABLE … AS SELECT body and merges its bookkeeping after the
// statement's own targets (spec 2026-09-26 T4). Mirrors dispatchView's body
// step; an SI source becomes the derived read the FROM path emits. extract
// returning has=false (VALUES / FORMAT / plain CREATE TABLE)
// is a no-op: the caller's `rewritten` AST is returned unchanged with ok=true
// so it continues to Generate normally. A body rejection (bodyResp.Code !=
// Success) is reported via resp and ok=false so the caller stops and returns
// resp as-is — but the CODE is forced to UnsupportedStatement (controller
// ruling, cross-engine parity): the corpus convention is RewriteError for
// SELECT-family statements and UnsupportedStatement for write statements, the
// C++ engine's embedded-body path passes UnsupportedStatement explicitly, and
// this statement is a write (INSERT/CREATE TABLE), not a SELECT, even though
// its embedded body's rejection was classified by the SELECT pipeline. Only
// the code changes; the SELECT pipeline's message text is kept verbatim.
// dispatchView's OWN body-rejection code path (its bodyResp.Code assignment,
// a few lines above dispatchView's call site) is untouched by this helper.
// refuseSIReads (an INSERT into an Active target) refuses a body that reads
// an Active table, as a view body is refused, ahead of the body's own code.
func rewriteEmbeddedBody(e engine.Engine, rewritten engine.AST, sql string, opts []*pb.RewriteOption,
	extract func(engine.AST) (engine.AST, bool, error), set func(engine.AST, engine.AST) (engine.AST, error),
	resp *pb.RewriteSQLResponse, sel nameresolve.Selection, refuseSIReads bool) (engine.AST, bool, error) {
	body, has, err := extract(rewritten)
	if err != nil || !has {
		return rewritten, err == nil, err
	}
	newBody, bodyResp, err := rewriteSelectCore(e, body, opts, sql)
	if err != nil {
		return nil, false, err
	}
	mergeViewBody(resp, bodyResp)
	if refuseSIReads && rejectStorageIntegrityBodyReads(resp, bodyResp, sel) {
		return nil, false, nil
	}
	if bodyResp.Code != pb.RewriteCode_Success {
		resp.Code, resp.Message = pb.RewriteCode_UnsupportedStatement, bodyResp.Message
		clearOnUnresolved(resp)
		return nil, false, nil
	}
	out, err := set(rewritten, newBody)
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}

// rejectStorageIntegrityBodyReads refuses a write whose embedded body reads an
// authorized logical storage-integrity table where the derived safe/unsafe
// read is not admitted: a view / materialized-view body, and the INSERT …
// SELECT body of an Active target (spec 2026-09-26 §7 "Sources": the signed
// lane admits only a client payload, so an Active source stays a refusal for
// an SI target). The write message names the first such source; the caller
// has already merged the body's bookkeeping after its own targets.
func rejectStorageIntegrityBodyReads(resp, bodyResp *pb.RewriteSQLResponse, sel nameresolve.Selection) bool {
	if sel.Mode != nameresolve.ModeDynamic {
		return false
	}
	for _, accessed := range bodyResp.GetOriginalAccessedTables() {
		_, key, ok := nameresolve.LookupStorageIntegrity(accessed.GetOriginalDatabase(), accessed.GetOriginalTable(), sel.Dynamic)
		if !ok {
			continue
		}
		if _, authorized := nameresolve.AuthorizeStorageIntegrityLogical(accessed.GetOriginalDatabase(), sel.Dynamic); authorized {
			rejectUnsupported(resp, nameresolve.StorageIntegrityReferenceRejectMessage(key))
			return true
		}
	}
	return false
}

// insertTargetIsStorageIntegrity reports whether an INSERT's target is a
// logical storage-integrity table of a dynamic request. The SI write preflight
// has already refused an unauthorized one, so a hit is an Active target the
// signed lane owns.
func insertTargetIsStorageIntegrity(info engine.WriteInfo, sel nameresolve.Selection) bool {
	if sel.Mode != nameresolve.ModeDynamic {
		return false
	}
	for _, slot := range info.Slots {
		if _, _, ok := nameresolve.LookupStorageIntegrity(slot.Target.DB, slot.Target.Table, sel.Dynamic); ok {
			return true
		}
	}
	return false
}

// mergeViewBody folds the body SELECT's bookkeeping into the view response: the
// body's table_rewrites are added, and its accessed/failed-CTE lists are appended
// AFTER the view's own slots (so accessed order is name/TO first, then body —
// matching the write-slots-then-body order C++ produces).
func mergeViewBody(dst, body *pb.RewriteSQLResponse) {
	for k, v := range body.GetTableRewrites() {
		dst.TableRewrites[k] = v
	}
	dst.OriginalAccessedTables = append(dst.OriginalAccessedTables, body.GetOriginalAccessedTables()...)
	dst.FailedCteAliases = append(dst.FailedCteAliases, body.GetFailedCteAliases()...)
}

// dispatchCommand routes a tier-C `command` node by its sub-classification
// (CommandSub, set by InspectWrite). The table-bearing forms (RENAME/EXCHANGE/
// ALTER…UPDATE) go to the raw byte-span splice path; the bare rejects
// (OPTIMIZE/UNDROP/MOVE/BACKUP/RESTORE/KILL/…) reject as UnsupportedStatement
// (C++ writes.cc:590-621); everything else (USE/SHOW/GRANT/REVOKE/EXISTS) is not a
// write this phase handles → handled=false, caller falls through to SELECT.
func dispatchCommand(e engine.Engine, ast engine.AST, sql string, info engine.WriteInfo, sel nameresolve.Selection) (*pb.RewriteSQLResponse, bool, error) {
	switch info.Sub {
	case engine.CmdRename, engine.CmdExchange, engine.CmdAlterUpdate:
		return dispatchRawTables(e, ast, sql, info, sel)
	case engine.CmdBareReject:
		resp := newWriteResp(pb.StatementType_STATEMENT_TYPE_UNSPECIFIED)
		targets, _, err := engine.RawTableRefs(e, ast)
		if err != nil {
			return nil, false, err
		}
		for _, tt := range targets {
			recordAccessedWrite(resp, tt, sel)
		}
		msg := engine.UnsupportedStatementMessage
		if sel.Mode == nameresolve.ModeDynamic && nameresolve.StorageIntegritySurfaceActive(sel.Dynamic) {
			// An unmodelled class under the SI surface gets the SI catch-all
			// (spec 2026-09-26 R8), like SYSTEM / CHECK; an SI object it names
			// was already refused by the SI write preflight.
			msg = nameresolve.StorageIntegrityUnmodelledMessage
		}
		rejectUnsupported(resp, msg)
		return resp, true, nil
	default: // CmdNone: USE/SHOW/GRANT/REVOKE/EXISTS — not a write this phase handles
		return nil, false, nil
	}
}

const alterCrossTableMessage = "ALTER TABLE with cross-table reference (ATTACH/REPLACE/FETCH PARTITION FROM, MOVE PARTITION TO TABLE) is not supported"

// dispatchRawTables ports the C++ RENAME/EXCHANGE block (writes.cc:563-587) plus
// ALTER…UPDATE, all of which parse to an opaque command node with NO structured
// table refs. It reads the table refs out of the raw SQL (RawTableRefs), strict-
// decides EACH in document order — recording accessed + table_rewrites and short-
// circuiting on the first reject (mirrors rewriteRenameSide→rewriteOneTarget) — and
// then splices the surviving renames back into the original byte spans. Splice map
// values are pre-QUOTED via QuoteQualified so a dotted dynamic name re-parses as a
// single identifier (the table_rewrites map, by contrast, keeps UNQUOTED names —
// decideWriteTarget records those). RENAME and EXCHANGE both surface as
// STATEMENT_TYPE_RENAME_TABLE (writes.cc:585); ALTER…UPDATE as ALTER_TABLE.
func dispatchRawTables(e engine.Engine, ast engine.AST, sql string, info engine.WriteInfo, sel nameresolve.Selection) (*pb.RewriteSQLResponse, bool, error) {
	stmt := pb.StatementType_STATEMENT_TYPE_RENAME_TABLE
	kind := "RENAME TABLE"
	switch info.Sub {
	case engine.CmdExchange:
		kind = "EXCHANGE TABLES" // statement type stays RENAME_TABLE (C++ writes.cc:585)
	case engine.CmdAlterUpdate:
		stmt, kind = pb.StatementType_STATEMENT_TYPE_ALTER_TABLE, "ALTER TABLE"
	}
	resp := newWriteResp(stmt)

	if info.Sub == engine.CmdAlterUpdate {
		// As dispatchAlter refuses it on a structured ALTER, in every mode.
		crossTable, err := engine.RawAlterIsCrossTable(e, ast)
		if err != nil {
			return nil, false, err
		}
		if crossTable {
			rejectUnsupported(resp, alterCrossTableMessage)
			resp.SqlAfterRewrite = sql
			return resp, true, nil
		}
	}
	targets, _, err := engine.RawTableRefs(e, ast)
	if err != nil && !errors.Is(err, engine.ErrRawTargetUnparsed) {
		return nil, false, err
	}
	// Defence in depth (round 3 N1): a RENAME / EXCHANGE / ALTER … UPDATE with no
	// table target is a command whose TABLE keyword the scanner could not find
	// (e.g. a lexer divergence the tokenizer did not already refuse). Refuse it
	// rather than forward a command with nothing decided. So is one whose
	// table positions do not parse as complete source / destination pairs
	// (ErrRawTargetUnparsed): a single-sided RENAME rewrote only the
	// destination and moved another database's table into the caller's
	// (F-db7fb7f050).
	if err != nil || len(targets) == 0 || (info.Sub != engine.CmdAlterUpdate && len(targets)%2 != 0) {
		rejectUnsupported(resp, engine.UnsupportedStatementMessage)
		resp.SqlAfterRewrite = sql
		return resp, true, nil
	}
	// Strict-decide each target IN ORDER (records accessed + table_rewrites, short-
	// circuits on the first reject — mirrors C++ rewriteRenameSide→rewriteOneTarget).
	// Build the splice map of the original (database, table) identity →
	// QUOTED new qualified name. It is keyed by identity, not by the written
	// "db.table", so a quoted `db1.o` and a qualified db1.o each keep their own
	// physical name.
	// Every target gets an entry: its quoted new name, or "" to keep it as
	// written. SpliceRawTables reads the same command text and refuses a span
	// that has no entry, so no target reaches ClickHouse undecided.
	decisions := map[engine.TableTarget]string{}
	for _, tt := range targets {
		d, ok := decideWriteTarget(tt, kind, sel, resp)
		if !ok {
			return resp, true, nil // reject populated
		}
		if d.Action == engine.ActionRename {
			decisions[tt.Identity()] = engine.QuoteQualified(d.NewDB, d.NewTable)
		} else if _, seen := decisions[tt.Identity()]; !seen {
			decisions[tt.Identity()] = ""
		}
	}
	out, err := engine.SpliceRawTables(e, ast, decisions)
	if errors.Is(err, engine.ErrRawTargetUndecided) || errors.Is(err, engine.ErrRawTargetUnparsed) {
		rejectUnsupported(resp, engine.UnsupportedStatementMessage)
		resp.SqlAfterRewrite = sql
		return resp, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	resp.SqlAfterRewrite = out
	return resp, true, nil
}

// dispatchRawReject inspects a `raw` node — DDL polyglot could not structure —
// and rejects ONLY the forms C++ writes.cc rejects via a structured guard,
// passing EVERYTHING ELSE through (handled=false) so native regenerates it to
// Success, matching C++.
//
// C++-rejected raw forms:
//   - CREATE LIVE VIEW / CREATE WINDOW VIEW → writes.cc:266-268
//   - ALTER DATABASE / ALTER LIVE VIEW (ASTAlterQuery with alter_object != TABLE)
//     → writes.cc:481-483 ("only ALTER TABLE is supported")
//
// Pass-through raw forms (a SEPARATE ClickHouse AST type writes.cc never matches
// → fall through to SELECT → Success): ACCESS-ENTITY DDL that polyglot routes to
// a raw node — ALTER ROLE / ALTER QUOTA / ALTER ROW POLICY / ALTER SETTINGS
// PROFILE / ALTER NAMED COLLECTION, and CREATE ROLE / CREATE QUOTA / CREATE ROW
// POLICY / CREATE SETTINGS PROFILE / CREATE NAMED COLLECTION (all probe-verified
// to land in `raw`). These round-trip cleanly through engine.Generate, so the
// pass-through regenerates the statement intact. Hence the ALTER case is
// CONSERVATIVE: it rejects raw ALTER only when the object is clearly DATABASE or
// LIVE VIEW; any other raw ALTER (i.e. access-entity) passes through.
//
// On a reject the StatementType is UNSPECIFIED — C++ sets no stmt type on these.
func dispatchRawReject(e engine.Engine, ast engine.AST) (*pb.RewriteSQLResponse, bool, error) {
	raw, err := engine.RawSQL(ast)
	if err != nil {
		return nil, false, err
	}
	u := strings.ToUpper(strings.TrimSpace(raw))
	switch {
	case strings.HasPrefix(u, "CREATE LIVE VIEW"), strings.HasPrefix(u, "CREATE WINDOW VIEW"),
		strings.HasPrefix(u, "CREATE OR REPLACE LIVE VIEW"), strings.HasPrefix(u, "CREATE OR REPLACE WINDOW VIEW"):
		resp := newWriteResp(pb.StatementType_STATEMENT_TYPE_UNSPECIFIED)
		rejectUnsupported(resp, "CREATE LIVE VIEW / WINDOW VIEW is not supported")
		return resp, true, nil
	case strings.HasPrefix(u, "ALTER ") && rawAlterIsNonTableDDL(u):
		resp := newWriteResp(pb.StatementType_STATEMENT_TYPE_UNSPECIFIED)
		rejectUnsupported(resp, "only ALTER TABLE is supported")
		return resp, true, nil
	default:
		// Access-entity DDL (ALTER/CREATE ROLE/QUOTA/ROW POLICY/…) and any other
		// raw form C++ doesn't reject: pass through → native regenerates → Success.
		return nil, false, nil
	}
}

// rawAlterIsNonTableDDL reports whether an uppercased raw ALTER statement targets
// DATABASE or a LIVE VIEW — the only raw ALTER objects C++ writes.cc rejects
// (ASTAlterQuery with alter_object == DATABASE, plus the live-view variant).
// Access-entity ALTERs (ALTER ROLE / QUOTA / ROW POLICY / SETTINGS PROFILE /
// NAMED COLLECTION) deliberately do NOT match, so they pass through. Matched on
// the object keyword right after ALTER (with an optional LIVE before VIEW).
func rawAlterIsNonTableDDL(u string) bool {
	fields := strings.Fields(u)
	if len(fields) < 2 || fields[0] != "ALTER" {
		return false
	}
	switch fields[1] {
	case "DATABASE":
		return true
	case "LIVE": // ALTER LIVE VIEW …
		return len(fields) >= 3 && fields[2] == "VIEW"
	default:
		return false
	}
}
