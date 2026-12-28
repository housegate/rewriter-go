package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// WriteRole identifies the function a table reference plays inside a write
// statement (the kind tells you the statement; the role tells you which slot
// within it). Both InspectWrite and RewriteWriteTargets visit slots by role.
type WriteRole string

const (
	RoleCreate      WriteRole = "create"       // CREATE TABLE/VIEW target
	RoleCloneSource WriteRole = "clone_source" // CREATE TABLE ... CLONE <src>
	RoleViewTo      WriteRole = "view_to"      // CREATE MATERIALIZED VIEW ... TO <tbl>
	RoleDrop        WriteRole = "drop"         // DROP TABLE/VIEW target
	RoleTruncate    WriteRole = "truncate"     // TRUNCATE TABLE target
	RoleAlter       WriteRole = "alter"        // ALTER TABLE target
	RoleInsert      WriteRole = "insert"       // INSERT INTO target
	RoleUpdate      WriteRole = "update"       // UPDATE target
	RoleDelete      WriteRole = "delete"       // DELETE FROM target
)

// dropRole names the i-th target of a DROP TABLE. The first keeps RoleDrop so
// single-target callers are unchanged; later targets get "drop#<i>" because
// RewriteWriteTargets keys its decisions by role.
func dropRole(i int) WriteRole {
	if i == 0 {
		return RoleDrop
	}
	return WriteRole(fmt.Sprintf("%s#%d", RoleDrop, i))
}

// WriteSlot is one rewriteable table reference inside a write statement.
type WriteSlot struct {
	Role   WriteRole
	Target TableTarget
}

// CommandSub sub-classifies a `command` node (filled by later tasks; defined
// here so the shared WriteInfo struct is stable across the write task series).
type CommandSub string

const (
	CmdNone        CommandSub = ""
	CmdRename      CommandSub = "rename"
	CmdExchange    CommandSub = "exchange"
	CmdAlterUpdate CommandSub = "alter_update"
	CmdBareReject  CommandSub = "bare_reject"
)

// WriteInfo is the read view of a write statement. Task 2 fills the simple
// single-target kinds (Kind, Slots, IfExists, Multi, Materialized). The remaining
// fields are populated by later tasks (3-6) — notably IfNotExists by Task 3
// (create_table) / Task 4 (create_view); they are declared now so those tasks
// extend this type without redeclaring it.
type WriteInfo struct {
	Kind        string      // node-kind token (NodeDropTable, NodeUpdate, ...)
	Slots       []WriteSlot // every rewriteable table ref, in document order
	IfExists    bool        // IF EXISTS present
	IfNotExists bool        // IF NOT EXISTS present

	Multi           bool // DROP TABLE with >1 name
	CrossTable      bool // statement spans multiple physical tables (later tasks)
	Materialized    bool // MATERIALIZED view
	AsTableFunction bool // CREATE ... AS <table function> (later tasks)
	MissingTable    bool // expected table ref absent (later tasks)
	IsView          bool // CREATE/DROP VIEW (later tasks)
	HasViewBody     bool // view definition carries a SELECT body (later tasks)

	// Task 13 reject-guard parity discriminators.
	TruncateTarget string // truncate node `target` ("Table"/"Database"); "" when not a truncate
	IsDictionary   bool   // CREATE DICTIONARY (create_table.table_modifier == "DICTIONARY")

	Sub        CommandSub    // command sub-classification (later tasks)
	RawTargets []TableTarget // raw targets parsed from a command's SQL (later tasks)

	ParameterTarget bool // a write slot or MV TO target holds an Identifier parameter (spec T2)
}

// setTableRef sets a table node's name (always) and schema (only when newDB is
// non-empty, so an empty newDB preserves the existing schema). Unlike SELECT
// rewriting, writes never add a back-alias to the rewritten table.
func setTableRef(tbl map[string]any, newDB, newTable string) {
	tbl["name"] = ident(newTable)
	if newDB != "" {
		tbl["schema"] = ident(newDB)
	}
}

// writeSlots is the single visitor driving BOTH read (InspectWrite) and mutate
// (RewriteWriteTargets) paths. For the given node kind it locates each
// table-ref node in document order and calls visit(role, tbl). visit may mutate
// tbl in place (Go maps are references). Kinds not handled here yield no slots.
func writeSlots(kind string, body map[string]any, visit func(role WriteRole, tbl map[string]any)) {
	tblOf := func(v any) (map[string]any, bool) { m, ok := v.(map[string]any); return m, ok }
	switch kind {
	case NodeDropTable:
		// One slot per name, in document order. A multi-table DROP is rewritten
		// only on the V2 storage-integrity path; every other path rejects it
		// before rewriting.
		if names, ok := body["names"].([]any); ok {
			for i, name := range names {
				if tbl, ok := tblOf(name); ok {
					visit(dropRole(i), tbl)
				}
			}
		}
	case NodeDropView:
		if tbl, ok := tblOf(body["name"]); ok {
			visit(RoleDrop, tbl)
		}
	case NodeTruncate:
		if tbl, ok := tblOf(body["table"]); ok {
			visit(RoleTruncate, tbl)
		}
	case NodeUpdate:
		if tbl, ok := tblOf(body["table"]); ok {
			visit(RoleUpdate, tbl)
		}
	case NodeDelete:
		if tbl, ok := tblOf(body["table"]); ok {
			visit(RoleDelete, tbl)
		}
	case NodeCreateTable:
		if tbl, ok := tblOf(body["name"]); ok {
			visit(RoleCreate, tbl)
		}
		if tbl, ok := tblOf(body["clone_source"]); ok {
			visit(RoleCloneSource, tbl)
		}
	case NodeAlterTable:
		if tbl, ok := tblOf(body["name"]); ok {
			visit(RoleAlter, tbl)
		}
	case NodeInsert:
		if tbl, ok := tblOf(body["table"]); ok {
			visit(RoleInsert, tbl)
		}
	case NodeCreateView:
		if tbl, ok := tblOf(body["name"]); ok {
			visit(RoleCreate, tbl)
		}
		if tbl, ok := tblOf(body["to_table"]); ok {
			visit(RoleViewTo, tbl)
		}
	}
}

// bodyOf decodes a write AST into its kind (the single top-level key), the body
// object under that key, and the root map (for re-encoding after mutation).
func bodyOf(ast AST) (kind string, body map[string]any, root map[string]any, err error) {
	if err = json.Unmarshal(ast, &root); err != nil {
		return "", nil, nil, fmt.Errorf("engine: decode write: %w", err)
	}
	if len(root) != 1 {
		return "", nil, nil, fmt.Errorf("engine: expected one top-level key, got %d", len(root))
	}
	for k, v := range root {
		kind = k
		body, _ = v.(map[string]any)
	}
	return kind, body, root, nil
}

// ExistenceClause reads the AST's IF [NOT] EXISTS clause and reports which form
// is present. IfNotExists is set for the CREATE family (CREATE TABLE / DATABASE /
// VIEW carrying `if_not_exists`); IfExists for the DROP/TRUNCATE family (DROP
// TABLE / VIEW / DATABASE and TRUNCATE carrying `if_exists`). Any other kind (and
// a kind without the flag) yields (false, false, nil). This mirrors the flags
// WriteInfo.IfExists/IfNotExists and DatabaseTarget already read, surfaced as a
// single AST-driven helper so native.go can stamp existence_clause on EVERY
// response (it must survive rejects — the proto contract requires it accurate on a
// non-Success response; only a SyntaxError, which never parses, leaves it
// UNSPECIFIED).
func ExistenceClause(ast AST) (ifNotExists, ifExists bool, err error) {
	kind, body, _, err := bodyOf(ast)
	if err != nil {
		return false, false, err
	}
	if body == nil {
		return false, false, nil
	}
	switch kind {
	case NodeCreateTable, NodeCreateDB, NodeCreateView:
		inx, _ := body["if_not_exists"].(bool)
		return inx, false, nil
	case NodeDropTable, NodeDropView, NodeDropDB, NodeTruncate:
		ix, _ := body["if_exists"].(bool)
		return false, ix, nil
	case NodeRaw, NodeCommand:
		// Exotic DDL polyglot routes to raw/command nodes (CREATE LIVE/WINDOW VIEW,
		// DROP DICTIONARY, DETACH, ...). The C++ stamps existence_clause from the
		// parsed ASTCreateQuery/ASTDropQuery before any handler, so it survives the
		// eventual reject — recover it from the raw text.
		var raw string
		if kind == NodeRaw {
			raw, _ = RawSQL(ast)
		} else {
			raw, _ = CommandSQL(ast)
		}
		return existenceFromRawSQL(raw)
	default:
		return false, false, nil
	}
}

// existenceFromRawSQL recovers IF [NOT] EXISTS from a raw/command DDL string for
// the statements polyglot doesn't structure: a leading CREATE carries IF NOT
// EXISTS; a leading DROP / TRUNCATE / DETACH (all ASTDropQuery in ClickHouse)
// carries IF EXISTS. Other leading keywords (USE/GRANT/SHOW/...) have neither.
func existenceFromRawSQL(sql string) (ifNotExists, ifExists bool, _ error) {
	u := strings.ToUpper(sql)
	fields := strings.Fields(u)
	if len(fields) == 0 {
		return false, false, nil
	}
	switch fields[0] {
	case "CREATE":
		return strings.Contains(u, "IF NOT EXISTS"), false, nil
	case "DROP", "TRUNCATE", "DETACH":
		return false, strings.Contains(u, "IF EXISTS"), nil
	default:
		return false, false, nil
	}
}

// InspectWrite returns the read view of a write statement. Task 2 fills the
// simple single-target kinds' flags and slots; later tasks extend the switch.
func InspectWrite(ast AST) (WriteInfo, error) {
	kind, body, _, err := bodyOf(ast)
	if err != nil {
		return WriteInfo{}, err
	}
	info := WriteInfo{Kind: kind}
	if body == nil {
		return info, nil
	}
	switch kind {
	case NodeDropTable:
		if names, ok := body["names"].([]any); ok && len(names) > 1 {
			info.Multi = true
		}
		info.IfExists, _ = body["if_exists"].(bool)
	case NodeDropView:
		info.IfExists, _ = body["if_exists"].(bool)
		info.Materialized, _ = body["materialized"].(bool)
	case NodeTruncate:
		info.IfExists, _ = body["if_exists"].(bool)
		// `target` discriminates TRUNCATE TABLE ("Table") from TRUNCATE DATABASE
		// ("Database"). VERIFIED via probe. Note: TRUNCATE VIEW / TRUNCATE ALL
		// TABLES FROM both still carry target=="Table" (polyglot mis-parses the
		// keyword as the table name and LOSES the real object), so the handler
		// must additionally scan the raw SQL — target alone catches only DATABASE.
		info.TruncateTarget, _ = body["target"].(string)
	case NodeCreateTable:
		info.IfNotExists, _ = body["if_not_exists"].(bool)
		// CREATE DICTIONARY folds into a create_table node discriminated by
		// table_modifier=="DICTIONARY" (VERIFIED via probe — exact field+value).
		// C++ guards on ASTCreateQuery::is_dictionary (writes.cc:270-272).
		tm, _ := body["table_modifier"].(string)
		info.IsDictionary = tm == "DICTIONARY"
		// `CREATE TABLE x AS table_function(...)`. The Phase-2 plan assumed a
		// top-level `as_table_function` key (mirroring the C++ DB AST field
		// ASTCreateQuery::as_table_function, writes.cc:346). Polyglot does NOT
		// expose that key; instead it reuses the `clone_source` slot but with an
		// empty name and a nested `identifier_func.function` (verified for
		// `AS remote(...)` and `AS numbers(...)`). So the table-function form is
		// `clone_source` present AND carrying `identifier_func`. A plain
		// `AS db2.src` clone source has no `identifier_func` and is left as a
		// rewriteable RoleCloneSource slot instead.
		info.AsTableFunction = cloneSourceIsTableFunction(body)
	case NodeAlterTable:
		info.IfExists, _ = body["if_exists"].(bool)
		info.CrossTable = alterHasCrossTableRef(body)
	case NodeInsert:
		// `INSERT INTO FUNCTION remote(...)`. The C++ guard is
		// insert_query->table_function (writes.cc:504). The Phase-2 plan assumed a
		// top-level `insert.table_function` key; Polyglot does NOT expose that.
		// VERIFIED shape: the function lives under `function_target`
		// ({"function":{…}}), and `table` is STILL present but with an EMPTY name
		// ("name":""). So AsTableFunction keys off `function_target`. Because the
		// empty-named table is a present map, the table-absence MissingTable check
		// below does NOT double-fire on the FUNCTION form — but if it ever did, the
		// handler (Task 6) rejects AsTableFunction first, surfacing the FUNCTION
		// message ahead of any missing-table message.
		if body["function_target"] != nil {
			info.AsTableFunction = true
		}
		// MissingTable guards an INSERT whose target table node is absent
		// altogether. No INSERT shape Polyglot emits drops `table` (plain, VALUES,
		// SELECT, FORMAT, and INTO FUNCTION all carry a `table` map — FUNCTION just
		// empty-names it), so this stays false in practice; it is a defensive guard
		// only, kept symmetric with the C++ port.
		if _, ok := body["table"].(map[string]any); !ok {
			info.MissingTable = true
		}
	case NodeCreateView:
		info.IsView = true
		info.Materialized, _ = body["materialized"].(bool)
		info.IfNotExists, _ = body["if_not_exists"].(bool)
		if _, ok := body["query"].(map[string]any); ok {
			info.HasViewBody = true
		}
	case NodeCommand:
		// Tier-C: RENAME TABLE / EXCHANGE TABLES / ALTER…UPDATE (and the bare
		// rejects) parse to an opaque command node {"this":"<raw sql>"} with no
		// structured table refs. Sub-classify by leading keyword(s) so the
		// dispatcher (Tasks 7-10) routes to the raw splice path or passes the
		// statement through to later phases.
		raw, _ := body["this"].(string)
		info.Sub = classifyWriteCommand(raw)
	}
	writeSlots(kind, body, func(role WriteRole, tbl map[string]any) {
		if unresolvedIdentifierNode(tbl["name"]) || (tbl["schema"] != nil && unresolvedIdentifierNode(tbl["schema"])) {
			info.ParameterTarget = true
			return
		}
		info.Slots = append(info.Slots, WriteSlot{Role: role, Target: decodeTableTarget(tbl)})
	})
	// A table-function target leaves an empty-name placeholder slot: CREATE TABLE x
	// AS table_function(...) under clone_source, INSERT INTO FUNCTION(...) under
	// table. Neither is a rewriteable table — drop every empty-name slot so callers
	// see only real targets (0 for INSERT…FUNCTION, 1 for CREATE…AS function). The
	// handler rejects AsTableFunction before rewriting anyway, but keeping Slots
	// clean prevents any naive iterate-and-rewrite from corrupting the AST.
	if info.AsTableFunction {
		kept := info.Slots[:0]
		for _, s := range info.Slots {
			if s.Target.Table != "" {
				kept = append(kept, s)
			}
		}
		info.Slots = kept
	}
	return info, nil
}

// AllWriteTargets returns every table target needed by the fail-closed policy
// preflight, including targets that the normal rewrite visitor intentionally
// omits because the statement will be rejected generically (all names in a
// multi-DROP and cross-table ALTER sources/destinations). Embedded SELECT bodies
// are not write targets: an INSERT … SELECT / CTAS / CREATE VIEW body goes
// through the SELECT pipeline (rewriteEmbeddedBody), so INSERT's signed target
// exception cannot accidentally exempt its read sources.
func AllWriteTargets(e Engine, ast AST) ([]TableTarget, error) {
	kind, body, _, err := bodyOf(ast)
	if err != nil {
		return nil, err
	}
	if body == nil {
		return nil, nil
	}
	var out []TableTarget
	if kind == NodeDropTable {
		if names, ok := body["names"].([]any); ok {
			for _, name := range names {
				if tbl, ok := name.(map[string]any); ok {
					out = append(out, decodeTableTarget(tbl))
				}
			}
		}
	} else {
		writeSlots(kind, body, func(_ WriteRole, tbl map[string]any) {
			target := decodeTableTarget(tbl)
			if target.DB != "" || target.Table != "" {
				out = append(out, target)
			}
		})
	}
	if kind == NodeAlterTable {
		extra, err := alterCrossTableTargets(e, body)
		if err != nil {
			return nil, err
		}
		out = append(out, extra...)
	}
	if kind == NodeCommand {
		raw, _, err := RawTableRefs(e, ast)
		if err != nil {
			return nil, err
		}
		out = append(out, raw...)
		dbs, err := rawCommandDatabaseTargets(e, ast)
		if err != nil {
			return nil, err
		}
		out = append(out, dbs...)
	}
	if kind == NodeCreateDB || kind == NodeDropDB {
		db, _, _, err := DatabaseTarget(ast)
		if err != nil {
			return nil, err
		}
		out = append(out, TableTarget{DB: db})
	}
	if kind == NodeCreateTable || kind == NodeInsert {
		functions, err := CollectTableFunctionTargets(ast)
		if err != nil {
			return nil, err
		}
		out = append(out, functions...)
	}
	return out, nil
}

// rawCommandDatabaseTargets extracts database-name operands from the database
// DDL forms Polyglot flattens to command nodes. TableTarget{DB: name, Table: ""}
// is the existing database-level shape used by AccessedTable metadata.
func rawCommandDatabaseTargets(e Engine, ast AST) ([]TableTarget, error) {
	_, body, _, err := bodyOf(ast)
	if err != nil {
		return nil, err
	}
	raw, _ := body["this"].(string)
	toks, err := tokenizeRaw(e, raw)
	if err != nil {
		return nil, err
	}
	if len(toks) < 2 {
		return nil, nil
	}
	head := strings.ToUpper(toks[0].Text)
	if head != "RENAME" && head != "ATTACH" && head != "DETACH" {
		return nil, nil
	}
	// DATABASE is the object keyword immediately after the verb. Do not scan
	// deeper: ATTACH GRANT may contain a CREATE DATABASE privilege and must stay
	// in the grant handler rather than being mistaken for database DDL.
	database := 1
	if !strings.EqualFold(toks[database].Text, "DATABASE") {
		return nil, nil
	}
	var out []TableTarget
	for i := database + 1; i < len(toks); i++ {
		if rawTableNameTok(toks[i]) {
			out = append(out, TableTarget{DB: toks[i].Text})
			break
		}
	}
	if head == "RENAME" {
		for i := database + 1; i+1 < len(toks); i++ {
			if toks[i].TokenType == "TO" || strings.EqualFold(toks[i].Text, "TO") {
				for j := i + 1; j < len(toks); j++ {
					if rawTableNameTok(toks[j]) {
						out = append(out, TableTarget{DB: toks[j].Text})
						return out, nil
					}
				}
			}
		}
	}
	return out, nil
}

func alterCrossTableTargets(e Engine, body map[string]any) ([]TableTarget, error) {
	actions, _ := body["actions"].([]any)
	var out []TableTarget
	for _, action := range actions {
		am, ok := action.(map[string]any)
		if !ok {
			continue
		}
		if raw, ok := am["Raw"].(map[string]any); ok {
			sql, _ := raw["sql"].(string)
			if !rawActionIsCrossTable(sql) {
				continue
			}
			toks, err := tokenizeRaw(e, sql)
			if err != nil {
				return nil, err
			}
			if target, ok := rawActionCrossTableTarget(toks); ok {
				out = append(out, target)
			}
			continue
		}
		collectNestedTableTargets(am, &out)
	}
	return out, nil
}

func collectNestedTableTargets(node any, out *[]TableTarget) {
	switch n := node.(type) {
	case map[string]any:
		if tbl, ok := n["table"].(map[string]any); ok {
			if target := decodeTableTarget(tbl); target.Table != "" {
				*out = append(*out, target)
				return
			}
		}
		for _, child := range n {
			collectNestedTableTargets(child, out)
		}
	case []any:
		for _, child := range n {
			collectNestedTableTargets(child, out)
		}
	}
}

func rawActionCrossTableTarget(toks []rawToken) (TableTarget, bool) {
	for i := 0; i < len(toks); i++ {
		if toks[i].TokenType == "FROM" {
			if target, ok := rawTokenTableTarget(toks, i+1); ok {
				return target, true
			}
			continue
		}
		if toks[i].TokenType == "TO" && i+1 < len(toks) && toks[i+1].TokenType == "TABLE" {
			if target, ok := rawTokenTableTarget(toks, i+2); ok {
				return target, true
			}
		}
	}
	return TableTarget{}, false
}

func rawTokenTableTarget(toks []rawToken, i int) (TableTarget, bool) {
	if i >= len(toks) || !rawTableNameTok(toks[i]) {
		return TableTarget{}, false
	}
	first := toks[i].Text
	if i+2 < len(toks) && toks[i+1].TokenType == "DOT" && rawTableNameTok(toks[i+2]) {
		return TableTarget{DB: first, Table: toks[i+2].Text}, true
	}
	return TableTarget{Table: first}, true
}

// RewriteWriteTargets visits every rewriteable table ref and applies the
// decision returned by decide. Only ActionRename is honored — writes are never
// rewritten to remote() (ActionRemote/ActionSkip leave the node untouched).
func RewriteWriteTargets(ast AST, decide func(WriteSlot) TableDecision) (AST, error) {
	kind, body, root, err := bodyOf(ast)
	if err != nil {
		return nil, err
	}
	if body != nil {
		writeSlots(kind, body, func(role WriteRole, tbl map[string]any) {
			d := decide(WriteSlot{Role: role, Target: decodeTableTarget(tbl)})
			if d.Action == ActionRename {
				setTableRef(tbl, d.NewDB, d.NewTable)
			}
		})
	}
	out, err := json.Marshal(root)
	if err != nil {
		return nil, fmt.Errorf("engine: encode write: %w", err)
	}
	return AST(out), nil
}

// ExtractViewBody returns the view's embedded body as a standalone {"select":…}
// AST (the value of create_view.query), or ok=false when absent. The returned AST
// is an independent copy safe to rewrite before SetViewBody splices it back.
//
// Empirically verified: polyglot renders create_view.query as exactly
// {"select":{…}} for both CREATE VIEW and CREATE MATERIALIZED VIEW (… TO …),
// so the returned AST is directly consumable by CollectSelectTables /
// RewriteSelectTables, whose top-level key is "select".
func ExtractViewBody(ast AST) (AST, bool, error) {
	_, body, _, err := bodyOf(ast)
	if err != nil {
		return nil, false, err
	}
	q, ok := body["query"].(map[string]any)
	if !ok {
		return nil, false, nil
	}
	// The body is stored by ClickHouse, which binds IN operands more narrowly
	// there; mark its root read-query node so the walker starts the body's
	// scope as a stored view and carries it to every node below when the body
	// is rewritten on its own (see readSourceScope).
	markStoredViewRoot(q, true)
	b, err := json.Marshal(q)
	markStoredViewRoot(q, false)
	if err != nil {
		return nil, false, fmt.Errorf("engine: encode view body: %w", err)
	}
	return AST(b), true, nil
}

// markStoredViewRoot sets (on) or removes (off) storedViewBodyKey on the root
// read-query node of a view body: the body of its single kind (select, a set
// operation, or a subquery / parenthesis wrapper). The walker turns the
// marker into readSourceScope.storedView and carries that scope to every
// node below it.
func markStoredViewRoot(q map[string]any, on bool) {
	for _, body := range q {
		b, ok := body.(map[string]any)
		if !ok {
			continue
		}
		if on {
			b[storedViewBodyKey] = true
		} else {
			delete(b, storedViewBodyKey)
		}
	}
}

// stripStoredViewMarkers removes storedViewBodyKey anywhere under node.
func stripStoredViewMarkers(node any) {
	switch n := node.(type) {
	case map[string]any:
		delete(n, storedViewBodyKey)
		for _, child := range n {
			stripStoredViewMarkers(child)
		}
	case []any:
		for _, child := range n {
			stripStoredViewMarkers(child)
		}
	}
}

// SetViewBody replaces create_view.query with the given {"select":…} body AST and
// re-encodes the whole statement. It errors on a non-view kind so a caller cannot
// silently splice a body onto the wrong node.
func SetViewBody(ast AST, body AST) (AST, error) {
	kind, b, root, err := bodyOf(ast)
	if err != nil {
		return nil, err
	}
	if kind != NodeCreateView {
		return nil, fmt.Errorf("engine: SetViewBody on non-view kind %q", kind)
	}
	var bodyNode map[string]any
	if err := json.Unmarshal(body, &bodyNode); err != nil {
		return nil, fmt.Errorf("engine: decode view body: %w", err)
	}
	stripStoredViewMarkers(bodyNode)
	b["query"] = bodyNode
	out, err := json.Marshal(root)
	if err != nil {
		return nil, fmt.Errorf("engine: encode view: %w", err)
	}
	return AST(out), nil
}

// subqueryShells recursively peels polyglot's `{"subquery": {"this": …, …}}`
// wrapper off n — the representation of a PARENTHESIZED embedded body
// (`AS (SELECT …)` / `INSERT INTO t (SELECT …)`), which further
// parenthesization nests around itself (`AS ((SELECT …))` is
// `{"subquery":{"this":{"subquery":{"this":{"select":…}, …}}, …}}`, verified
// via probe). Returns the innermost node reached and the ordered shells
// peeled (outermost first, i.e. shells[0] is n's own "subquery" value); an
// empty slice means n itself was not parenthesized. A shell that lacks a
// map-typed "this" stops the peel (defensive: never seen from polyglot).
func subqueryShells(n map[string]any) (inner map[string]any, shells []map[string]any) {
	for {
		shell, ok := n["subquery"].(map[string]any)
		if !ok {
			return n, shells
		}
		this, ok := shell["this"].(map[string]any)
		if !ok {
			return n, shells
		}
		shells = append(shells, shell)
		n = this
	}
}

// rewrapInSubqueryShells re-nests body inside shells (outermost first, as
// returned by subqueryShells) by threading it in as the innermost shell's
// "this" and working outward, returning the outermost {"subquery": …} node
// ready to splice back in place of the original parenthesized query/as_select
// value. A shell is the exact map subqueryShells peeled (freshly decoded for
// this call, never shared), so mutating its "this" key in place is safe. An
// empty shells slice returns body unchanged (the original was not
// parenthesized).
func rewrapInSubqueryShells(body map[string]any, shells []map[string]any) map[string]any {
	for i := len(shells) - 1; i >= 0; i-- {
		shells[i]["this"] = body
		body = map[string]any{"subquery": shells[i]}
	}
	return body
}

// ExtractInsertBody returns the SELECT body of an INSERT … SELECT as a
// standalone statement AST (insert.query, peeled of any parenthesization
// wrapper), or ok=false for VALUES / FORMAT.
//
// Empirically verified (spec 2026-09-26 T4 Step 1): insert.query is
// {"select":…} (or union/intersect/except) for INSERT … SELECT, nil for
// VALUES, and {"command":{"this":"FORMAT <fmt>"}} for a FORMAT data clause —
// isReadBody tells the last two apart from a genuine read body. A
// parenthesized body (`INSERT INTO t (SELECT …)`) is polyglot's
// {"subquery":{"this":{"select":…}, …}} wrapper around the same read body
// (verified via probe); subqueryShells peels it so the returned AST is
// always a bare read-body statement the SELECT pipeline can consume.
// SetInsertBody re-peels the ORIGINAL (still-wrapped) ast to recover the same
// shell(s) and rewraps the rewritten body in them, so the generated SQL keeps
// its parentheses.
func ExtractInsertBody(ast AST) (AST, bool, error) {
	kind, body, _, err := bodyOf(ast)
	if err != nil {
		return nil, false, err
	}
	if kind != NodeInsert {
		return nil, false, nil
	}
	q, ok := body["query"].(map[string]any)
	if !ok {
		return nil, false, nil // nil (VALUES)
	}
	inner, _ := subqueryShells(q)
	if !isReadBody(inner) {
		return nil, false, nil // a FORMAT command node, not a SELECT
	}
	b, err := json.Marshal(inner)
	if err != nil {
		return nil, false, fmt.Errorf("engine: encode insert body: %w", err)
	}
	return AST(b), true, nil
}

// SetInsertBody replaces insert.query with the rewritten body and re-encodes
// the whole statement. When the ORIGINAL insert.query was parenthesized
// (ExtractInsertBody peeled a subquery shell), the rewritten body is
// re-wrapped in the same shell(s) first, so the generated SQL keeps its
// parentheses. It errors on a non-insert kind so a caller cannot silently
// splice a body onto the wrong node.
func SetInsertBody(ast AST, body AST) (AST, error) {
	kind, b, root, err := bodyOf(ast)
	if err != nil {
		return nil, err
	}
	if kind != NodeInsert {
		return nil, fmt.Errorf("engine: SetInsertBody on non-insert kind %q", kind)
	}
	var node map[string]any
	if err := json.Unmarshal(body, &node); err != nil {
		return nil, fmt.Errorf("engine: decode insert body: %w", err)
	}
	if q, ok := b["query"].(map[string]any); ok {
		if _, shells := subqueryShells(q); len(shells) > 0 {
			node = rewrapInSubqueryShells(node, shells)
		}
	}
	b["query"] = node
	out, err := json.Marshal(root)
	if err != nil {
		return nil, fmt.Errorf("engine: encode insert: %w", err)
	}
	return AST(out), nil
}

// ExtractCreateSelectBody returns a CREATE TABLE … AS SELECT's embedded body
// as a standalone statement AST (create_table.as_select, peeled of any
// parenthesization wrapper), or ok=false when absent. polyglot drops the body
// of `EMPTY AS SELECT` on parse; doRewrite removes the EMPTY keyword first
// (StripCreateTableEmpty), so the body is present here for that form too. When
// the EMPTY-stripped statement does not reparse, StripCreateTableEmpty finds
// no EMPTY and the statement falls through and is rewritten without its body;
// dynamic mode refuses (sealCreateTableEmpty) only when EMPTY cannot be
// reinserted after a successful rewrite. A
// parenthesized body (`AS (SELECT …)`, and further nesting like
// `AS ((SELECT …))`) is polyglot's {"subquery":{"this":…, …}} wrapper
// (verified via probe, including the double-nested case); subqueryShells
// peels it exactly like ExtractInsertBody.
func ExtractCreateSelectBody(ast AST) (AST, bool, error) {
	kind, body, _, err := bodyOf(ast)
	if err != nil {
		return nil, false, err
	}
	if kind != NodeCreateTable {
		return nil, false, nil
	}
	q, ok := body["as_select"].(map[string]any)
	if !ok {
		return nil, false, nil
	}
	inner, _ := subqueryShells(q)
	if !isReadBody(inner) {
		return nil, false, nil
	}
	b, err := json.Marshal(inner)
	if err != nil {
		return nil, false, fmt.Errorf("engine: encode create-select body: %w", err)
	}
	return AST(b), true, nil
}

// SetCreateSelectBody replaces create_table.as_select with the rewritten body
// and re-encodes the whole statement, re-wrapping in the original's
// subquery shell(s) exactly like SetInsertBody. It errors on a non-create_table
// kind so a caller cannot silently splice a body onto the wrong node.
func SetCreateSelectBody(ast AST, body AST) (AST, error) {
	kind, b, root, err := bodyOf(ast)
	if err != nil {
		return nil, err
	}
	if kind != NodeCreateTable {
		return nil, fmt.Errorf("engine: SetCreateSelectBody on non-create_table kind %q", kind)
	}
	var node map[string]any
	if err := json.Unmarshal(body, &node); err != nil {
		return nil, fmt.Errorf("engine: decode create-select body: %w", err)
	}
	if q, ok := b["as_select"].(map[string]any); ok {
		if _, shells := subqueryShells(q); len(shells) > 0 {
			node = rewrapInSubqueryShells(node, shells)
		}
	}
	b["as_select"] = node
	out, err := json.Marshal(root)
	if err != nil {
		return nil, fmt.Errorf("engine: encode create_table: %w", err)
	}
	return AST(out), nil
}

// StatementLevelWith reports an INSERT or CREATE TABLE that carries a WITH
// clause of its own, ahead of the statement keyword: `WITH … INSERT INTO t
// SELECT …` (insert.with) or `WITH … CREATE TABLE t … AS SELECT …`
// (create_table.with_cte). The clause is not part of the embedded body
// ExtractInsertBody / ExtractCreateSelectBody hand to the SELECT pipeline, so
// its queries would be forwarded unrewritten and unreported while the body
// (and an INSERT's VALUES rows) can read their results; the caller refuses
// the statement. A WITH inside the body (`INSERT INTO t WITH … SELECT …`) is
// part of the body and is rewritten with it.
func StatementLevelWith(ast AST) (bool, error) {
	kind, body, _, err := bodyOf(ast)
	if err != nil || body == nil {
		return false, err
	}
	switch kind {
	case NodeInsert:
		return body["with"] != nil, nil
	case NodeCreateTable:
		return body["with_cte"] != nil, nil
	}
	return false, nil
}

// isReadBody reports whether a node is a {"select"|"union"|"intersect"|"except": …} statement.
func isReadBody(n map[string]any) bool {
	for _, k := range []string{NodeSelect, NodeUnion, NodeIntersect, NodeExcept} {
		if _, ok := n[k]; ok {
			return true
		}
	}
	return false
}

// GenerateInsert generates the rewritten INSERT. Generate() reproduces VALUES
// tuples (semantically — `(1,'a')` becomes `(1, 'a')`) and keeps `INSERT INTO
// FUNCTION …`, but it DROPS a `FORMAT <fmt> <payload>` tail (Polyglot folds the
// FORMAT clause into insert.query as {"command":{"this":"FORMAT <fmt>"}} and the
// inline data payload is not modeled at all). So when the original carried a
// FORMAT payload we splice the ORIGINAL bytes back, mirroring C++ ASTInsertQuery's
// data/end splice (writes.cc:520-535). Boundary = the byte `end` of the
// format-name token (the identifier right after FORMAT).
func GenerateInsert(e Engine, originalSQL string, rewritten AST) (string, error) {
	prelude, err := e.Generate(rewritten)
	if err != nil {
		return "", err
	}
	// Only splice when the AST confirms a FORMAT *data clause* (insert.query is a
	// {"command":{"this":"FORMAT <fmt>"}}). This gate is load-bearing: the
	// tokenizer emits token_type=="FORMAT" for FORMAT used as a plain identifier
	// too (e.g. `INSERT INTO t (x) SELECT FORMAT FROM s`, where insert.query is a
	// select), so a token-only scan would false-splice and corrupt a normal
	// INSERT…SELECT. VALUES (query=nil) and INSERT…SELECT (query=select) never gate in.
	if !insertHasFormatClause(rewritten) {
		return prelude, nil
	}
	tail, ok, err := insertFormatTail(e, originalSQL)
	if err != nil {
		return "", err
	}
	if !ok {
		return prelude, nil
	}
	return prelude + tail, nil
}

// insertHasFormatClause reports whether an INSERT AST carries a FORMAT data clause
// — i.e. insert.query == {"command":{"this":"FORMAT <fmt>"}}. Verified shapes:
// VALUES → query nil; INSERT…SELECT (incl. a column literally named FORMAT) →
// query is a {"select":…}; only the data-FORMAT form folds into a command node.
func insertHasFormatClause(ast AST) bool {
	_, body, _, err := bodyOf(ast)
	if err != nil || body == nil {
		return false
	}
	q, ok := body["query"].(map[string]any)
	if !ok {
		return false
	}
	cmd, ok := q["command"].(map[string]any)
	if !ok {
		return false
	}
	this, _ := cmd["this"].(string)
	return strings.HasPrefix(strings.ToUpper(strings.TrimSpace(this)), "FORMAT")
}

// insertFormatTail tokenizes originalSQL and returns the original substring from
// the end of the format-name token to EOF (the payload tail, with its leading
// whitespace/newline). ok=false when there is no FORMAT clause. Callers MUST first
// confirm a FORMAT data clause via insertHasFormatClause — this scan keys off the
// LAST FORMAT token (the data clause always trails any FORMAT-as-identifier and
// the payload runs to EOF), so combined with the AST gate it cannot mis-target.
//
// Boundary note (VERIFIED against Polyglot's tokenizer): the token after FORMAT is
// the format NAME (e.g. JSONEachRow / CSV); its span.end is the byte offset where
// the inline payload begins. For `INSERT INTO db.t FORMAT JSONEachRow {"x":1}` the
// name token ends at byte 35, so originalSQL[35:] = ` {"x":1}` (leading space
// preserved → valid SQL). The payload itself tokenizes as a single VAR whose span
// is collapsed to EOF, so we deliberately key off the format-NAME token's end.
func insertFormatTail(e Engine, originalSQL string) (string, bool, error) {
	toks, err := tokenizeRaw(e, originalSQL)
	if err != nil {
		return "", false, err
	}
	boundary, found := -1, false
	for i, tk := range toks {
		if tk.TokenType == "FORMAT" && i+1 < len(toks) {
			boundary, found = toks[i+1].Span.End, true // keep scanning → last FORMAT wins
		}
	}
	if found && boundary >= 0 && boundary <= len(originalSQL) {
		return originalSQL[boundary:], true, nil
	}
	return "", false, nil
}

// cloneSourceIsTableFunction reports whether a create_table's `clone_source`
// slot is actually a table function (`AS remote(...)`, `AS numbers(...)`) rather
// than a plain table source (`AS db2.src`). Polyglot renders the table-function
// form as a clone_source whose `identifier_func` is populated. Mirrors the
// intent of C++ ASTCreateQuery::as_table_function (writes.cc:346), which Polyglot
// folds into clone_source instead of a dedicated field.
func cloneSourceIsTableFunction(body map[string]any) bool {
	cs, ok := body["clone_source"].(map[string]any)
	if !ok {
		return false
	}
	return cs["identifier_func"] != nil
}

// alterHasCrossTableRef reports whether any ALTER action references a second
// table (ATTACH/REPLACE PARTITION FROM <table>, MOVE PARTITION TO TABLE). Mirrors
// C++ alterHasCrossTableRef (writes.cc:160-168), which inspects each command's
// structured from_table/to_table fields. (FETCH PARTITION FROM '<zk-path>' is NOT
// cross-table — its FROM is a ZooKeeper path; C++ accepts it. See rawActionIsCrossTable.)
//
// Polyglot models these two ways: some forms (ATTACH PART|PARTITION ... FROM,
// MOVE PART|PARTITION ... TO TABLE) arrive as {"Raw":{"sql":"…"}} actions detected
// by rawActionIsCrossTable; others (e.g. REPLACE PARTITION ... FROM) arrive
// STRUCTURED as {"ReplacePartition":{"source":{"table":…}}}. We catch both so the
// Task-7 reject is faithful to the C++ test that rejects REPLACE PARTITION ... FROM
// (rewriter_test.cc:2389).
func alterHasCrossTableRef(body map[string]any) bool {
	actions, ok := body["actions"].([]any)
	if !ok {
		return false
	}
	for _, a := range actions {
		am, ok := a.(map[string]any)
		if !ok {
			continue
		}
		if raw, ok := am["Raw"].(map[string]any); ok {
			sql, _ := raw["sql"].(string)
			if rawActionIsCrossTable(sql) {
				return true
			}
			continue
		}
		// Structured (non-Raw) action: any action variant carrying a nested
		// table reference (e.g. ReplacePartition's `source.table`) is a
		// cross-table ref. Scan the single variant payload for such a ref.
		for _, v := range am {
			if vm, ok := v.(map[string]any); ok && structuredActionRefsTable(vm) {
				return true
			}
		}
	}
	return false
}

// rawActionIsCrossTable matches the cross-table ALTER partition forms by leading
// keyword over a Raw action's SQL, mirroring which forms C++ populates
// from_table/to_table for (ASTAlterQuery.h:202-219):
//   - ATTACH/REPLACE PART|PARTITION ... FROM <table>  → from_table (cross-table)
//   - MOVE         PART|PARTITION ... TO TABLE <table> → to_table   (cross-table)
//
// The leading-keyword gate (rather than a bare "PARTITION"+"FROM" scan) handles
// both granularities — PART and PARTITION — and crucially EXCLUDES:
//   - FETCH PARTITION ... FROM '<zk-path>': FETCH's FROM is a ZooKeeper path, not
//     a table; C++ leaves from_table empty and ACCEPTS it (no FETCH reject).
//   - MOVE PARTITION ... TO DISK/VOLUME: single-table, no TO TABLE.
func rawActionIsCrossTable(sql string) bool {
	u := strings.ToUpper(strings.TrimSpace(sql))
	if strings.HasPrefix(u, "ATTACH ") || strings.HasPrefix(u, "REPLACE ") {
		if strings.Contains(u, " FROM ") {
			return true
		}
	}
	if strings.HasPrefix(u, "MOVE ") && strings.Contains(u, " TO TABLE ") {
		return true
	}
	// The same forms on lexical tokens, so the match does not depend on the
	// action text separating its words with exactly one space: a newline, a
	// tab or a comment between them is the same action.
	toks := opaqueSQLTokens(sql, len(sql))
	if len(toks) == 0 {
		return false
	}
	switch toks[0] {
	case "ATTACH", "REPLACE":
		for _, tok := range toks[1:] {
			if tok == "FROM" {
				return true
			}
		}
	case "MOVE":
		for i := 1; i+1 < len(toks); i++ {
			if toks[i] == "TO" && toks[i+1] == "TABLE" {
				return true
			}
		}
	}
	return false
}

// structuredActionRefsTable reports whether a structured ALTER action payload
// references a second table via a `source` or `destination` object holding a
// `table` node (the shape Polyglot uses for REPLACE/MOVE PARTITION between
// tables). Known structured cross-table variant as of this writing:
// ReplacePartition (source.table). The check is deliberately broad (any
// source/destination.table) — erring toward CrossTable=true is safe for a reject
// gate. If Polyglot exposes a NEW structured variant whose source/destination
// table is NOT a cross-table ref (so C++ would accept it), tighten this to an
// allow-list of cross-table variant keys to avoid over-rejecting.
func structuredActionRefsTable(payload map[string]any) bool {
	for _, key := range []string{"source", "destination"} {
		ref, ok := payload[key].(map[string]any)
		if !ok {
			continue
		}
		if _, ok := ref["table"].(map[string]any); ok {
			return true
		}
	}
	return false
}

// classifyWriteCommand sub-classifies a raw `command` SQL string by leading
// keyword(s). It rejects ONLY the table/dictionary/database DDL that C++
// writes.cc rejects via a structured AST guard; everything else returns CmdNone
// so the dispatcher passes it through (handled=false) to later phases / the
// SELECT handler — matching C++, which returns NotAWrite for any kind it doesn't
// recognize.
//
// CRITICAL — access-entity DDL parity: ALTER USER / DROP USER / DROP ROLE /
// DROP QUOTA / DROP ROW POLICY / DROP SETTINGS PROFILE / DROP NAMED COLLECTION
// all flatten to a `command` node, but in C++ they are a SEPARATE AST type that
// writes.cc never matches → they fall through to SELECT → Success. So they MUST
// classify as CmdNone (pass-through), NOT a reject. That is why the broad "ALTER "
// and "DROP " reject prefixes are gone: "DROP " is narrowed to "DROP DICTIONARY"
// (the only command-node DROP C++ rejects), and there is no bare "ALTER " reject
// at all (the only command-node ALTER C++ rejects, ALTER non-TABLE, lands in a
// `raw` node — handled by the handler's dispatchRawReject, not here). No
// access-entity form begins with RENAME / EXCHANGE / DETACH / OPTIMIZE-family, so
// the retained reject prefixes never catch one (there is no RENAME USER, no
// EXCHANGE USER; DETACH is only table/view/dictionary). Verified via probe.
func classifyWriteCommand(sql string) CommandSub {
	// The text is the original statement (decodeASTIdentifiers), so the
	// keywords are matched on its lexical tokens: a comment or any whitespace
	// between two of them (`RENAME/*x*/TABLE`, `DETACH /* x */ TABLE`) is not
	// part of either, exactly as ClickHouse reads the statement.
	return classifyWriteWords(opaqueSQLTokens(sql, len(sql)))
}

// CommandClassIsAmbiguous reports a command node whose write class differs
// between the two lexers that can read it: the statement scanner
// classifyWriteCommand uses, and the engine tokenizer every later step
// (RawTableRefs, SpliceRawTables, the opaque scans) reads the same text with.
// The class decides whether the statement is rewritten, refused or passed
// on, so a text the two read differently is refused rather than routed by
// either reading. A text the engine cannot tokenize gives no second reading
// and is not reported here.
func CommandClassIsAmbiguous(e Engine, ast AST) (bool, error) {
	kind, body, _, err := bodyOf(ast)
	if err != nil || kind != NodeCommand || body == nil {
		return false, err
	}
	raw, _ := body["this"].(string)
	toks, err := tokenizeRaw(e, raw)
	if err != nil {
		return false, nil
	}
	words := make([]string, 0, len(toks))
	for _, tok := range toks {
		if isStringLiteralToken(tok) || tok.TokenType == "QUOTED_IDENTIFIER" {
			words = append(words, "<QUOTED>")
		} else {
			words = append(words, strings.ToUpper(tok.Text))
		}
	}
	return classifyWriteWords(words) != classifyWriteCommand(raw), nil
}

// classifyWriteWords is classifyWriteCommand over a statement's upper-cased
// lexical tokens.
func classifyWriteWords(toks []string) CommandSub {
	word := func(i int, prefix string) bool {
		return i < len(toks) && strings.HasPrefix(toks[i], prefix)
	}
	first := ""
	if len(toks) > 0 {
		first = toks[0]
	}
	switch {
	// Accepted table forms FIRST — the reject prefixes below (RENAME / EXCHANGE)
	// would otherwise swallow them.
	case first == "RENAME" && word(1, "TABLE"):
		return CmdRename
	case first == "RENAME" && len(toks) > 1: // RENAME DATABASE / RENAME DICTIONARY → reject (writes.cc:564-572)
		return CmdBareReject
	case first == "EXCHANGE" && word(1, "TABLE"): // EXCHANGE TABLES
		return CmdExchange
	case first == "EXCHANGE" && len(toks) > 1: // EXCHANGE DICTIONARIES → reject
		return CmdBareReject
	case first == "ALTER" && word(1, "TABLE") && hasWord(toks, "UPDATE"):
		return CmdAlterUpdate
	case attachDetachDDL(toks, "DETACH"): // DETACH TABLE/VIEW/DB/DICTIONARY
		return CmdBareReject
	case attachDetachDDL(toks, "ATTACH"): // ATTACH GRANT deliberately falls through
		return CmdBareReject
	case first == "DROP" && word(1, "DICTIONARY"): // ONLY DICTIONARY → reject (writes.cc:387-389).
		// DROP TABLE/VIEW/DATABASE are STRUCTURED nodes (never here); DROP
		// USER/ROLE/QUOTA/ROW POLICY/SETTINGS PROFILE/NAMED COLLECTION are
		// access-entity DDL C++ passes through → fall to CmdNone default below.
		return CmdBareReject
	case word(0, "OPTIMIZE"), word(0, "UNDROP"), word(0, "MOVE"), word(0, "BACKUP"),
		word(0, "RESTORE"), word(0, "KILL"):
		return CmdBareReject
	default:
		// USE / SHOW / SHOW CREATE / GRANT / REVOKE / EXISTS + ALL access-entity
		// ALTER/DROP/CREATE command-node forms (ALTER USER, DROP USER/ROLE/QUOTA/…)
		// — not a write this phase rejects → pass through (Phase 3/4 / SELECT).
		return CmdNone
	}
}

// attachDetachDDL reports, over a statement's lexical tokens, verb followed
// by TABLE / TEMPORARY TABLE / VIEW / MATERIALIZED VIEW / DATABASE /
// DICTIONARY.
func attachDetachDDL(toks []string, verb string) bool {
	if len(toks) < 2 || toks[0] != verb {
		return false
	}
	switch toks[1] {
	case "TABLE", "VIEW", "DATABASE", "DICTIONARY":
		return true
	case "TEMPORARY":
		return len(toks) > 2 && toks[2] == "TABLE"
	case "MATERIALIZED":
		return len(toks) > 2 && toks[2] == "VIEW"
	}
	return false
}

// hasWord reports whether a statement's lexical tokens hold word as an
// unquoted word (never UPDATE inside an identifier, a string or a comment).
func hasWord(toks []string, word string) bool {
	for _, tok := range toks {
		if tok == word {
			return true
		}
	}
	return false
}

// rawToken is one lexer token from Engine.Tokenize. tokenizeRaw normalizes the
// engine's Unicode-scalar spans to Go byte offsets before returning it.
// Empirically (probed against
// Polyglot's ClickHouse tokenizer): plain identifiers are token_type=="VAR";
// backtick-quoted identifiers are token_type=="QUOTED_IDENTIFIER" with the
// backticks STRIPPED from text (Text=="weird.name" for `weird.name`) while span
// still covers the full quoted run; the keywords TABLE/TO/AND/UPDATE/WHERE/RENAME/
// ALTER and punctuation DOT/COMMA/EQ are their own token types. NOTE: EXCHANGE and
// TABLES are emitted as VAR (not dedicated keywords), so the TABLE/TABLES boundary
// is found by case-insensitive TEXT match, not token-type.
type rawToken struct {
	TokenType string `json:"token_type"`
	Text      string `json:"text"`
	Span      struct {
		Start int `json:"start"`
		End   int `json:"end"`
	} `json:"span"`
	// Source is the token's exact source text (sql[Span.Start:Span.End]),
	// set by tokenizeRaw. Text is Polyglot's decoded spelling, which may
	// differ (a quoted identifier's escapes).
	Source string `json:"-"`
}

// tokenizeRaw runs the engine lexer over sql and decodes the token stream.
// tokenizeRaw tokenizes sql and normalizes token spans and text. It does NOT
// enforce the glued-'#' rule: that check needs the parsed AST to exempt a
// genuine INSERT … FORMAT data payload while refusing every other unquoted '#'
// (round 4 R3-1), so it lives in CheckParsedInFull, which runs before any
// handler or opaque scanner on every SQL-generating path.
func tokenizeRaw(e Engine, sql string) ([]rawToken, error) {
	toksAST, err := e.Tokenize(sql)
	if err != nil {
		return nil, err
	}
	var toks []rawToken
	if err := json.Unmarshal(toksAST, &toks); err != nil {
		return nil, fmt.Errorf("engine: decode tokens: %w", err)
	}
	// ClickHouse has no hint syntax: `/*+ … */` is an ordinary block
	// comment, and ClickHouse block comments nest, while Polyglot lexes a
	// HINT that ends at the first `*/`. `/*+ /* */ '*/ (SELECT …) --'` is a
	// comment then a query to ClickHouse and a hint then a string to
	// Polyglot, so no token stream read past a HINT can be trusted; keeping
	// the token instead split names ClickHouse sees as adjacent. Every HINT
	// is refused (review rounds 2 and 3 of F-47cde5eb25).
	for _, tok := range toks {
		if tok.TokenType == "HINT" {
			return nil, fmt.Errorf("engine: tokenize: a /*+ comment is not accepted")
		}
	}
	cursor := newTokenStream(sql)
	for i := range toks {
		start, end, ok := cursor.byteRange(toks[i].Span.Start, toks[i].Span.End)
		if !ok {
			return nil, fmt.Errorf("engine: invalid token span [%d,%d) for %d-character SQL",
				toks[i].Span.Start, toks[i].Span.End, cursor.characters())
		}
		toks[i].Span.Start, toks[i].Span.End = start, end
		toks[i].Source = sql[start:end]
		if err := decodeRawTokenText(&toks[i], sql[start:end]); err != nil {
			return nil, err
		}
	}
	return toks, nil
}

// stringLikeTokenType reports a token whose text is data, not SQL grammar: a
// string literal (including a heredoc) or a quoted identifier. ClickHouse reads
// a `#` inside one of these literally, so it is not a comment introducer there.
func stringLikeTokenType(tt string) bool {
	switch tt {
	case "STRING", "QUOTED_IDENTIFIER", "DOLLAR_STRING", "HEREDOC_STRING", "HEREDOC_STRING_ALTERNATIVE":
		return true
	}
	return false
}

// rejectHashGluedTokens fails closed on any unquoted token, in toks[:limit],
// whose text contains a '#'. ClickHouse ends an unquoted word at '#' and reads
// '# …' / '#!…' as a line comment, but the pinned Polyglot lexes a '#' glued to
// a word (`TABLE#`, `IN#`, `TO#`) as one identifier token. That divergence let
// a keyword vanish from Polyglot's view — `RENAME TABLE# c<newline>…` scanned
// as having no TABLE keyword and was forwarded verbatim, renaming another
// tenant's table (round 3 N1) — so every statement carrying such a token is
// refused, in every mode.
//
// limit is len(toks) for every statement except a genuine INSERT … FORMAT one,
// where the caller passes the format-name boundary so the inline data payload
// (which ClickHouse reads as rows, not SQL, and may legitimately contain '#')
// is not scanned. A string / quoted-identifier / heredoc token is skipped
// because '#' is data there. This extends the mid-statement gate's
// regenerated-bare-word '#' rule (PR #50) to the input text.
func rejectHashGluedTokens(toks []rawToken, limit int) error {
	if limit > len(toks) {
		limit = len(toks)
	}
	for i := 0; i < limit; i++ {
		if stringLikeTokenType(toks[i].TokenType) {
			continue
		}
		if strings.IndexByte(toks[i].Text, '#') >= 0 {
			return fmt.Errorf("engine: tokenize: %q is not a token ClickHouse reads (a '#' ends an unquoted word as a comment)", toks[i].Text)
		}
	}
	return nil
}

// decodeRawTokenText replaces the text of a quoted identifier or single-quoted
// string token with the value ClickHouse decodes from its source spelling
// (decodeQuotedIdentifier / decodeQuotedString). Polyglot keeps several
// ClickHouse escapes verbatim in token text (`ph\Nys` for the database
// ClickHouse reads as phys), and opaque text is forwarded verbatim, so every
// token matcher must see ClickHouse's value; token text is decoded here once
// and must not be decoded again by a matcher. Only a spelling with a backslash
// differs. An identifier ClickHouse itself rejects fails the tokenize (a
// refusal). A string literal is never refused for its bytes, and a value that
// is not valid UTF-8 keeps Polyglot's text (see decodedNotUTF8).
func decodeRawTokenText(tok *rawToken, raw string) error {
	if !strings.Contains(raw, "\\") {
		return nil
	}
	switch tok.TokenType {
	case "QUOTED_IDENTIFIER":
		decoded, st := decodeQuotedIdentifier(raw)
		switch st {
		case decodedRejected:
			return fmt.Errorf("engine: tokenize: quoted identifier %s is not a name ClickHouse accepts", raw)
		case decodedExact:
			tok.Text = decoded
		}
	case "STRING":
		if decoded, st := decodeQuotedString(raw); st == decodedExact {
			tok.Text = decoded
		}
	}
	return nil
}

// tokenStream is the sole authority for translating Polyglot token spans.
// Polyglot indexes Unicode scalar values; Go slices index bytes. Keeping one
// rune-to-byte table here makes every token consumer (LIVE adapters, raw write
// splices, GRANT cluster stripping, and INSERT FORMAT tails) share the same
// semantics.
type tokenStream struct {
	sql        string
	runeToByte []int
}

func newTokenStream(sql string) tokenStream {
	offsets := make([]int, 0, utf8.RuneCountInString(sql)+1)
	for byteOffset := range sql {
		offsets = append(offsets, byteOffset)
	}
	offsets = append(offsets, len(sql))
	return tokenStream{sql: sql, runeToByte: offsets}
}

func (s tokenStream) characters() int { return len(s.runeToByte) - 1 }

func (s tokenStream) byteRange(start, end int) (int, int, bool) {
	// Polyglot intentionally represents an INSERT FORMAT inline payload with a
	// zero-width VAR at EOF.  Zero-width spans are valid cursor positions; the
	// consumers that need a non-empty token enforce that requirement locally.
	if start < 0 || end < start || end >= len(s.runeToByte) {
		return 0, 0, false
	}
	startByte, endByte := s.runeToByte[start], s.runeToByte[end]
	return startByte, endByte, startByte >= 0 && endByte >= startByte && endByte <= len(s.sql)
}

// tableRefSpan is one [db.]table name-run located in the raw token stream, with
// the byte span [Start,End) it occupies in the ORIGINAL SQL (for splicing).
type tableRefSpan struct {
	Target TableTarget
	Start  int
	End    int
}

// isNameTok reports whether a token type denotes an identifier name-run element.
// Plain names lex as VAR; backtick-quoted names lex as QUOTED_IDENTIFIER (with
// the backticks stripped from .Text — see rawToken). Both can sit in a db/table
// position.
func isNameTok(tt string) bool {
	return tt == "VAR" || tt == "QUOTED_IDENTIFIER"
}

// rawTableNameTok reports a token that names a database or table in a raw
// command's table position: a plain or quoted identifier, a leading-digit
// IDENTIFIER (`1db`), or an unquoted word Polyglot lexes as a keyword
// (`default`, `order`, `format`, `user`), which ClickHouse reads as a name
// there. isNameTok's VAR / QUOTED_IDENTIFIER test skipped the last two, so
// `RENAME TABLE default.order TO db1.stolen` rewrote only the destination
// (F-db7fb7f050, X-6c2236fc99).
func rawTableNameTok(tok rawToken) bool {
	switch tok.TokenType {
	case "VAR", "QUOTED_IDENTIFIER", "IDENTIFIER":
		return true
	case "STRING", "NUMBER", "DOLLAR_STRING", "HEREDOC_STRING", "HEREDOC_STRING_ALTERNATIVE", "HINT":
		return false
	}
	return identifierWordText(tok.Text)
}

// identifierWordText reports an unquoted word: ASCII letters, digits and
// underscores, not all digits.
func identifierWordText(s string) bool {
	letter := false
	for _, r := range s {
		switch {
		case r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
			letter = true
		case r >= '0' && r <= '9':
		default:
			return false
		}
	}
	return letter
}

// parseRawTableName reads one `name` or `db DOT name` run at toks[i].
func parseRawTableName(toks []rawToken, i int) (tableRefSpan, int, bool) {
	if i >= len(toks) || !rawTableNameTok(toks[i]) {
		return tableRefSpan{}, i, false
	}
	if i+2 < len(toks) && toks[i+1].TokenType == "DOT" {
		if !rawTableNameTok(toks[i+2]) {
			return tableRefSpan{}, i, false
		}
		return tableRefSpan{
			Target: TableTarget{DB: toks[i].Text, Table: toks[i+2].Text},
			Start:  toks[i].Span.Start, End: toks[i+2].Span.End,
		}, i + 3, true
	}
	if i+1 < len(toks) && toks[i+1].TokenType == "DOT" {
		return tableRefSpan{}, i, false // `db.` with no table
	}
	return tableRefSpan{
		Target: TableTarget{Table: toks[i].Text},
		Start:  toks[i].Span.Start, End: toks[i].Span.End,
	}, i + 1, true
}

// scanTableRefs extracts every [db.]table name-run in a table-name position
// for the command sub-kind, by grammar position:
//
//	rename:          RENAME TABLE a TO b [, c TO d …]
//	exchange:        EXCHANGE TABLES a AND b [, c AND d …]
//	alter_update:    the single name-run immediately after TABLE
//	bare reject:     the first name-run after TABLE / TABLES, if any
//
// A name is any rawTableNameTok (keyword-lexed words included). ok=false
// means the table positions do not parse: no TABLE / TABLES keyword, a
// RENAME / EXCHANGE item that is not exactly one source and one destination,
// or an ALTER whose TABLE is not followed by a name. The caller refuses such
// a statement rather than forward a target it did not decide. After the
// last pair only an ON CLUSTER clause, SETTINGS, SYNC and semicolons may
// follow. The TABLE / TABLES boundary is matched on token TEXT (EXCHANGE
// TABLES both lex as VAR). For a QUOTED_IDENTIFIER the .Text already has its
// backticks stripped, so the Target carries the unquoted identifier.
func scanTableRefs(toks []rawToken, sub CommandSub) ([]tableRefSpan, bool) {
	start := -1
	for i, tk := range toks {
		if tk.TokenType != "QUOTED_IDENTIFIER" && (strings.EqualFold(tk.Text, "TABLE") || strings.EqualFold(tk.Text, "TABLES")) {
			start = i + 1
			break
		}
	}
	if start < 0 {
		return nil, sub == CmdBareReject
	}
	switch sub {
	case CmdAlterUpdate:
		// ALTER TABLE [IF EXISTS] [db.]name [ON CLUSTER c] <action> …: skip
		// IF EXISTS, which rawTableNameTok would otherwise read as the
		// table, and require an action keyword (or ON) after the name.
		if start+1 < len(toks) && unquotedWord(toks[start], "IF") && unquotedWord(toks[start+1], "EXISTS") {
			start += 2
		}
		span, next, ok := parseRawTableName(toks, start)
		if !ok || next >= len(toks) || !alterActionStart(toks[next]) {
			return nil, false
		}
		return []tableRefSpan{span}, true
	case CmdBareReject:
		// DETACH / OPTIMIZE TABLE IF EXISTS t: report t, not IF.
		if start+1 < len(toks) && unquotedWord(toks[start], "IF") && unquotedWord(toks[start+1], "EXISTS") {
			start += 2
		}
		for i := start; i < len(toks); i++ {
			if span, _, ok := parseRawTableName(toks, i); ok {
				return []tableRefSpan{span}, true
			}
		}
		return nil, true
	case CmdRename, CmdExchange:
	default:
		return nil, false
	}
	separator := "TO"
	if sub == CmdExchange {
		separator = "AND"
	}
	var out []tableRefSpan
	i := start
	for {
		from, next, ok := parseRawTableName(toks, i)
		if !ok || next >= len(toks) || toks[next].TokenType == "QUOTED_IDENTIFIER" || !strings.EqualFold(toks[next].Text, separator) {
			return nil, false
		}
		to, after, ok := parseRawTableName(toks, next+1)
		if !ok {
			return nil, false
		}
		out = append(out, from, to)
		i = after
		if i < len(toks) && toks[i].TokenType == "COMMA" {
			i++
			continue
		}
		break
	}
	if !rawCommandTailIsPlain(toks[i:]) {
		return nil, false
	}
	return out, true
}

func unquotedWord(tok rawToken, word string) bool {
	return tok.TokenType != "QUOTED_IDENTIFIER" && strings.EqualFold(tok.Text, word)
}

// alterActionStart reports a token that can follow an ALTER TABLE target: ON
// (CLUSTER) or the keyword starting an action.
func alterActionStart(tok rawToken) bool {
	// Only an unquoted word is a keyword: a string or a quoted name that
	// spells one ('on', `update`) is data.
	if !opaqueKeyword(tok) {
		return false
	}
	switch strings.ToUpper(tok.Text) {
	case "ON", "UPDATE", "DELETE", "ADD", "DROP", "MODIFY", "ALTER", "CLEAR", "COMMENT",
		"RENAME", "MATERIALIZE", "FREEZE", "UNFREEZE", "ATTACH", "DETACH", "REPLACE",
		"MOVE", "FETCH", "RESET", "REMOVE", "APPLY":
		return true
	}
	return false
}

// rawCommandTailIsPlain reports whether the tokens after the last RENAME /
// EXCHANGE pair are only `ON CLUSTER <name>`, `SYNC`, one final `SETTINGS`
// clause and semicolons. Anything else would be a table position the scan did
// not read.
func rawCommandTailIsPlain(toks []rawToken) bool {
	for i := 0; i < len(toks); i++ {
		tk := toks[i]
		switch {
		case tk.TokenType == "SEMICOLON":
		case tk.TokenType != "QUOTED_IDENTIFIER" && strings.EqualFold(tk.Text, "ON"):
			if i+2 >= len(toks) || !strings.EqualFold(toks[i+1].Text, "CLUSTER") {
				return false
			}
			if !rawTableNameTok(toks[i+2]) && !stringLiteralTokenType(toks[i+2].TokenType) {
				return false
			}
			i += 2
		case tk.TokenType != "QUOTED_IDENTIFIER" && strings.EqualFold(tk.Text, "SYNC"):
		case tk.TokenType != "QUOTED_IDENTIFIER" && strings.EqualFold(tk.Text, "SETTINGS"):
			return settingsTailIsPlain(toks[i+1:])
		default:
			return false
		}
	}
	return true
}

// settingsTailIsPlain reports whether toks, the tokens after a SETTINGS
// keyword, are one `name = value [, …]` list whose every value is a single
// value, and nothing but semicolons after it. Which names are allowed is R5's
// question; this one only proves that the list hides no further grammar, in
// static mode too, where R5 does not run.
func settingsTailIsPlain(toks []rawToken) bool {
	assignments, end, ok := parseSettingAssignments(toks, 0)
	if !ok {
		return false
	}
	for _, a := range assignments {
		if !a.OneValue {
			return false
		}
	}
	return onlySemicolons(toks[end:])
}

func onlySemicolons(toks []rawToken) bool {
	for _, tk := range toks {
		if tk.TokenType != "SEMICOLON" {
			return false
		}
	}
	return true
}

// RawTableRefs returns the table refs in a tier-C raw command (read-only), in
// document order, together with the command sub-kind. Bare rejects return at
// most their first target after TABLE/TABLES so callers can attach fail-closed
// metadata without attempting a rewrite. Other non-rewriteable commands return
// no refs and the classified sub-kind.
func RawTableRefs(e Engine, ast AST) ([]TableTarget, CommandSub, error) {
	_, body, _, err := bodyOf(ast)
	if err != nil {
		return nil, CmdNone, err
	}
	raw, _ := body["this"].(string)
	sub := classifyWriteCommand(raw)
	if sub != CmdRename && sub != CmdExchange && sub != CmdAlterUpdate && sub != CmdBareReject {
		return nil, sub, nil
	}
	toks, err := tokenizeRaw(e, raw)
	if err != nil {
		return nil, sub, err
	}
	spans, ok := scanTableRefs(toks, sub)
	if !ok {
		return nil, sub, ErrRawTargetUnparsed
	}
	out := make([]TableTarget, 0, len(spans))
	for _, s := range spans {
		out = append(out, s.Target)
	}
	return out, sub, nil
}

// RawAlterIsCrossTable reports whether an ALTER TABLE … UPDATE command also
// carries an action that names a second table (`…, ATTACH PARTITION p FROM
// other`), which RawTableRefs does not report. It is alterHasCrossTableRef for
// the ALTER forms Polyglot keeps as opaque text.
func RawAlterIsCrossTable(e Engine, ast AST) (bool, error) {
	_, body, _, err := bodyOf(ast)
	if err != nil {
		return false, err
	}
	raw, _ := body["this"].(string)
	toks, err := tokenizeRaw(e, raw)
	if err != nil {
		return false, err
	}
	for _, action := range opaqueActionSegments(toks) {
		if opaqueCrossTableAction(action) {
			return true, nil
		}
	}
	return false, nil
}

// ErrRawTargetUnparsed reports a tier-C raw command whose table positions do
// not parse (scanTableRefs); the statement must be refused.
var ErrRawTargetUnparsed = errors.New("engine: raw command table targets do not parse")

// ErrRawTargetUndecided reports a table-name span of a tier-C raw command that
// the caller made no decision for; the statement must be refused.
var ErrRawTargetUndecided = errors.New("engine: raw command table target was not decided")

// SpliceRawTables rewrites the table-name spans of a tier-C raw command and
// returns the command text to forward. It reads the same text RawTableRefs
// reads — the command node's "this", which decodeASTIdentifiers set to the
// original statement text — and tokenizes it the same way, so every span it
// splices is a target RawTableRefs reported and the caller decided. decisions
// maps each decided reference's Identity() to its replacement: a pre-quoted
// qualified name (QuoteQualified), or "" to keep the span as written. A span
// with no decision fails with ErrRawTargetUndecided rather than being
// forwarded unchecked. Spans are replaced right-to-left so earlier byte
// offsets stay valid.
func SpliceRawTables(e Engine, ast AST, decisions map[TableTarget]string) (string, error) {
	_, body, _, err := bodyOf(ast)
	if err != nil {
		return "", err
	}
	raw, _ := body["this"].(string)
	sub := classifyWriteCommand(raw)
	// Only the tier-C table-bearing commands have a table-name grammar to splice.
	if sub != CmdRename && sub != CmdExchange && sub != CmdAlterUpdate {
		return raw, nil
	}
	toks, err := tokenizeRaw(e, raw)
	if err != nil {
		return "", err
	}
	spans, ok := scanTableRefs(toks, sub)
	if !ok {
		return "", ErrRawTargetUnparsed
	}
	out := raw
	for i := len(spans) - 1; i >= 0; i-- {
		s := spans[i]
		nv, ok := decisions[s.Target.Identity()]
		if !ok {
			return "", fmt.Errorf("%w: %s", ErrRawTargetUndecided, raw[s.Start:s.End])
		}
		if nv == "" {
			continue
		}
		out = out[:s.Start] + nv + out[s.End:]
	}
	return out, nil
}

// QuoteQualified renders "db.table" with each segment backtick-quoted only when
// needsQuoting (so a dotted dynamic table name like `tenant1.events` splices as a
// single quoted identifier rather than re-parsing as a multi-part name).
func QuoteQualified(db, table string) string {
	q := func(s string) string {
		if needsQuoting(s) {
			return quoteIdentifierSQL(s)
		}
		return s
	}
	if db == "" {
		return q(table)
	}
	return q(db) + "." + q(table)
}
