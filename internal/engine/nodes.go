package engine

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// TableTarget is the read view of one real table reference in a SELECT AST.
type TableTarget struct {
	DB    string // schema.name.name; "" if unqualified
	Table string // name.name
	Alias string // alias.name; "" if none
}

// Identity is the reference's (database, table) identity with the alias
// dropped: the key every dedupe or rewrite map over table references must
// use. Never key on the written "db.table" string — the quoted single
// identifier `db1.t` (DB "", Table "db1.t") and the qualified db1.t both
// write "db1.t", yet they are two tables.
func (t TableTarget) Identity() TableTarget {
	return TableTarget{DB: t.DB, Table: t.Table}
}

// TableAction is the rewrite a caller chose for a TableTarget.
type TableAction int

const (
	ActionSkip     TableAction = iota // leave the node untouched
	ActionRename                      // set table name (+ optionally schema/db)
	ActionRemote                      // replace the table expr with remote(...)
	ActionSubquery                    // replace the table expr with a derived table (Spec G SI surface)
)

// RemoteSpec are the five positional args of a remote() table function.
type RemoteSpec struct{ Addr, DB, Table, User, Password string }

// TableDecision is what a caller returns for a TableTarget.
type TableDecision struct {
	Action   TableAction
	NewDB    string      // ActionRename: new schema; "" keeps the existing schema untouched
	NewTable string      // ActionRename: new table name
	Remote   *RemoteSpec // ActionRemote: the remote() args
	// Subquery is the derived-table body for ActionSubquery: a parsed single
	// statement ({"select":…} or {"union":…}) obtained from Engine.ParseOne.
	// The alias is the user's alias, else the original qualified name —
	// same rule as ActionRemote — so column qualifiers keep resolving.
	Subquery AST
	// SubqueryAlias, when set, replaces the original qualified name as the
	// ActionSubquery alias of a table the user did not alias. The tenant-
	// filtered system tables use the short table name: ClickHouse resolves
	// `tables.name` against a derived table aliased `tables` but not against
	// one aliased `system.tables` (measured on 26.8.37.168).
	SubqueryAlias string
}

// opaqueDerivedTableKey marks a derived table injected by RewriteSelectTables.
// The marker is internal JSON metadata (polyglot ignores unknown AST fields)
// that prevents a later collection/rewrite pass from treating the physical
// tables inside the injected body as additional user-authored references.
const opaqueDerivedTableKey = "_rewriter_go_opaque_derived_table"

// opaqueIdentifierParameterKey marks a synthetic parser probe identifier that
// stands in for an otherwise unsupported {x:Identifier} alias. It is retained
// only in the in-memory AST used for read-source collection and must never be
// treated as a concrete alias or namespace component.
const opaqueIdentifierParameterKey = "_rewriter_go_opaque_identifier_parameter"

// BareTableNames returns every unqualified (no DB prefix) table name referenced
// in the AST, without recursing into CTE bodies already in scope. This is used
// to seed the referenced-CTE set: CTE aliases appear as bare table refs in the
// outer query before any injection has happened.
// Unlike CollectSelectTables it does NOT skip bare refs that match an in-scope
// CTE alias — those are exactly the refs we want to collect.
func BareTableNames(ast AST) ([]string, error) {
	var root map[string]any
	if err := json.Unmarshal(ast, &root); err != nil {
		return nil, fmt.Errorf("engine: decode select: %w", err)
	}
	seen := map[string]bool{}
	var out []string
	var walk func(node any)
	walk = func(node any) {
		switch n := node.(type) {
		case map[string]any:
			if tbl, ok := n["table"].(map[string]any); ok {
				tt := decodeTableTarget(tbl)
				if tt.Table != "" && tt.DB == "" {
					if !seen[tt.Table] {
						seen[tt.Table] = true
						out = append(out, tt.Table)
					}
				}
				// Don't recurse further into this table-expression node;
				// any children are column/subquery nodes, not table refs.
				return
			}
			for _, v := range n {
				walk(v)
			}
		case []any:
			for _, v := range n {
				walk(v)
			}
		}
	}
	walk(root)
	return out, nil
}

// CollectSelectTables returns every real table reference in a SELECT AST, in
// document order, recursing into JOINs, FROM-subqueries, and CTE bodies. Bare
// references whose name matches an in-scope CTE alias are skipped (they are not
// physical tables). Mirrors collectAccessedTablePairsFromAST (select.cc:67-106).
func CollectSelectTables(ast AST) ([]TableTarget, error) {
	var root map[string]any
	if err := json.Unmarshal(ast, &root); err != nil {
		return nil, fmt.Errorf("engine: decode select: %w", err)
	}
	var out []TableTarget
	if err := walkStatementObjects(root, readSourceScope{}, readSourceVisitor{
		table: func(_, _ map[string]any, tt TableTarget) { out = append(out, tt) },
		// An IN operand that decodes to a column/dot identifier is a real table
		// reference (spec 2026-09-26 T4); a literal or other non-identifier
		// operand is reported to the SI namespace policy instead (see
		// walkInExpression/walkFunctionExpression) and never reaches here.
		inTable: func(_ map[string]any, d namespaceRefDetail) {
			if tt := d.ref.Target; tt.Table != "" && d.tableOrigin == namespaceValueIdentifier {
				out = append(out, tt)
			}
		},
	}); err != nil {
		return nil, err
	}
	return out, nil
}

// NamespaceRefSource identifies an AST surface that carries a ClickHouse
// database/table identity outside an ordinary FROM/JOIN table node.
type NamespaceRefSource string

const (
	NamespaceRefTableFunction    NamespaceRefSource = "table_function"
	NamespaceRefInTable          NamespaceRefSource = "in_table"
	NamespaceRefTableEngine      NamespaceRefSource = "table_engine"
	NamespaceRefDictionarySource NamespaceRefSource = "dictionary_source"
)

// NamespaceRef is one namespace-bearing surface that can reach a local table
// without passing through the ordinary table-name rewriter. This deliberately
// models table functions, IN/GLOBAL IN <table>, CREATE TABLE engine source
// arguments, and local CLICKHOUSE dictionary sources through one shape so
// storage-integrity policy cannot grow another per-command allow-list gap.
type NamespaceRef struct {
	Source              NamespaceRefSource
	Name                string
	Target              TableTarget
	Resolved            bool
	UsesCurrentDatabase bool
	databaseIdentifier  bool
	tableIdentifier     bool
}

// TableFunctionRef is the compatibility view of one recognized ClickHouse
// table-function namespace.
// Resolved means both database and table arguments are statically known. When
// only the database is known, Target.DB is preserved while Resolved stays false;
// policy can then reserve a protocol-owned database even if the table argument
// is an expression. A fully dynamic database leaves Target.DB empty and must be
// treated conservatively by storage-integrity policy.
type TableFunctionRef struct {
	Target              TableTarget
	Resolved            bool
	UsesCurrentDatabase bool // one-argument merge(<table-regexp>) overload
}

// ReadSourceKind distinguishes ordinary table nodes, recognized table
// functions reached through a real FROM/JOIN source role, and parser-proven
// IN/GLOBAL IN table operands. Arbitrary scalar arguments are not read sources.
type ReadSourceKind uint8

const (
	ReadSourceTable ReadSourceKind = iota + 1
	ReadSourceTableFunction
	ReadSourceInTable
)

// ReadSourceRef is the ordered union of ordinary tables, source-role table
// functions, and IN-table operands found in embedded SELECT/set-operation
// bodies. The origin flags are intentionally package-private: D2 uses them to
// normalize parser-preserved identifier escapes without ever decoding an
// already-semantic string literal a second time.
type ReadSourceRef struct {
	Kind                ReadSourceKind
	Target              TableTarget
	Resolved            bool
	UsesCurrentDatabase bool
	databaseIdentifier  bool
	tableIdentifier     bool
}

type namespaceValueOrigin uint8

const (
	namespaceValueUnknown namespaceValueOrigin = iota
	namespaceValueLiteral
	namespaceValueIdentifier
)

type namespaceRefDetail struct {
	ref            NamespaceRef
	databaseOrigin namespaceValueOrigin
	tableOrigin    namespaceValueOrigin
}

func (detail namespaceRefDetail) refWithOrigins() NamespaceRef {
	ref := detail.ref
	ref.databaseIdentifier = ref.databaseIdentifier || detail.databaseOrigin == namespaceValueIdentifier
	ref.tableIdentifier = ref.tableIdentifier || detail.tableOrigin == namespaceValueIdentifier
	return ref
}

// CollectNamespaceRefs returns all AST surfaces that carry a database/table
// identity outside normal table nodes. The function families are derived from
// ClickHouse's local-catalog table functions: remote/cluster, merge/loop,
// mergeTree* inspection functions, TimeSeries/Prometheus functions, and
// dictionary. Prefix handling for mergeTree* intentionally covers newly added
// inspection functions such as mergeTreeCodecBlockCounts without a brittle
// one-name patch. The shared statement walker carries forked CTE scope into
// every SELECT block: a bare IN target bound to an in-scope CTE is not a
// namespace reference, while a qualified target and an unbound bare target
// remain real references (Spec I D7b).
func CollectNamespaceRefs(ast AST) ([]NamespaceRef, error) {
	namespaces, _, err := collectNamespaceAndInTableRefs(ast)
	return namespaces, err
}

// CollectInTableIdentifierRefs returns every IN/GLOBAL IN/callable-IN-family
// table operand that decodes as an identifier — the complement of what
// CollectNamespaceRefs excludes (spec 2026-09-26 T4): an identifier operand is
// a real table target that CollectSelectTables/RewriteSelectTables handle
// through visitor.inTable, routed through an ordinary TableDecision
// (including ActionSubquery for an Active SI table) instead of a blanket
// namespace rejection.
func CollectInTableIdentifierRefs(ast AST) ([]NamespaceRef, error) {
	_, inTables, err := collectNamespaceAndInTableRefs(ast)
	return inTables, err
}

// CollectNamespaceAndInTableRefs returns CollectNamespaceRefs followed by
// CollectInTableIdentifierRefs from one walk. A caller with no rewrite
// pipeline over the statement's embedded reads (the SI write preflight) needs
// both checked against the storage-integrity / protected-database policy.
func CollectNamespaceAndInTableRefs(ast AST) ([]NamespaceRef, error) {
	namespaces, inTables, err := collectNamespaceAndInTableRefs(ast)
	return append(namespaces, inTables...), err
}

func collectNamespaceAndInTableRefs(ast AST) (namespaces, inTables []NamespaceRef, err error) {
	var root any
	if err := json.Unmarshal(ast, &root); err != nil {
		return nil, nil, fmt.Errorf("engine: decode namespace references: %w", err)
	}
	err = walkStatementObjects(root, readSourceScope{}, readSourceVisitor{
		namespace: func(_ map[string]any, detail namespaceRefDetail) {
			namespaces = append(namespaces, detail.refWithOrigins())
		},
		inTable: func(_ map[string]any, detail namespaceRefDetail) {
			if detail.tableOrigin == namespaceValueIdentifier {
				inTables = append(inTables, detail.refWithOrigins())
			}
		},
	})
	if err != nil {
		return nil, nil, err
	}
	return namespaces, inTables, nil
}

// CollectTableFunctionRefs returns recognized source-role table functions and
// explicit INSERT FUNCTION targets, including partially or wholly unresolved
// namespace arguments. Scalar functions with the same spelling are excluded.
func CollectTableFunctionRefs(ast AST) ([]TableFunctionRef, error) {
	refs, err := CollectNamespaceRefs(ast)
	if err != nil {
		return nil, err
	}
	var out []TableFunctionRef
	for _, ref := range refs {
		if ref.Source != NamespaceRefTableFunction {
			continue
		}
		out = append(out, TableFunctionRef{
			Target: ref.Target, Resolved: ref.Resolved,
			UsesCurrentDatabase: ref.UsesCurrentDatabase,
		})
	}
	return out, nil
}

// CollectTableFunctionTargets is the compatibility view used by ordinary
// callers that only need fully resolved physical database/table pairs.
func CollectTableFunctionTargets(ast AST) ([]TableTarget, error) {
	refs, err := CollectTableFunctionRefs(ast)
	if err != nil {
		return nil, err
	}
	var out []TableTarget
	for _, ref := range refs {
		if ref.Resolved {
			out = append(out, ref.Target)
		}
	}
	return out, nil
}

// CollectSourceFunctionNames returns every function name reached through a
// source role — FROM/JOIN (walkTableSource), INSERT INTO FUNCTION
// (walkInsertObjects), and CREATE … AS function(…) (walkCreateTableFunctionSource)
// — in document order, regardless of whether the name is one this package
// otherwise recognizes as a namespace-bearing table function (spec
// 2026-09-26 T5): the allowlist must see an unrecognized name too, so it can
// refuse it as "not recognised" rather than silently forwarding it.
func CollectSourceFunctionNames(ast AST) ([]string, error) {
	var root any
	if err := json.Unmarshal(ast, &root); err != nil {
		return nil, fmt.Errorf("engine: decode source functions: %w", err)
	}
	var out []string
	if err := walkStatementObjects(root, readSourceScope{}, readSourceVisitor{
		sourceFunction: func(name string) {
			if name != "" {
				out = append(out, name)
			}
		},
	}); err != nil {
		return nil, err
	}
	return out, nil
}

// StorageEngine is one ENGINE clause of a CREATE TABLE / CREATE MATERIALIZED
// VIEW: the engine name as written and its argument count.
type StorageEngine struct {
	Name     string
	ArgCount int
}

// CreateTableStorage returns every CREATE TABLE / CREATE MATERIALIZED VIEW
// ENGINE clause, in source order, and every SETTINGS key from either of the
// two shapes the T5 policy inspects (spec 2026-09-26 §5, R4):
//
//   - a CREATE TABLE's engine_property (decoded the same way
//     decodeTableEngineNamespaceRef reads it: property.this.anonymous.this.
//     identifier for a parenthesized engine, or property.this.identifier for
//     a bare one) and settings_property (each SETTINGS key, read from its
//     "eq" expressions' left-hand column name).
//   - an ALTER TABLE … MODIFY SETTING action. Polyglot leaves this one
//     unstructured — a {"Raw":{"sql":"MODIFY SETTING <k>=<v>[, …]"}} action,
//     the same shape alterCrossTableTargets already reads for other raw ALTER
//     forms — so its setting keys are recovered by tokenizing, not by a
//     structured field read. There is no engine to check for an ALTER, so
//     engines is always empty here.
//
// Every engine_property is returned, not only the last: Polyglot keeps a
// second ENGINE clause (`ENGINE = URL(…) ENGINE = Memory`) as a second
// property and generates both, so the allowlist must see each of them. An
// engine_property whose name cannot be decoded is an error (the caller seals
// it as UnsupportedStatement): an engine the allowlist cannot name is never
// forwarded.
//
// ok=false when ast is neither shape (or a CREATE TABLE with no engine and no
// settings at all — nothing for the allowlist to check).
func CreateTableStorage(e Engine, ast AST) (engines []StorageEngine, settings []string, ok bool, err error) {
	var root map[string]any
	if err := json.Unmarshal(ast, &root); err != nil {
		return nil, nil, false, fmt.Errorf("engine: decode create table storage: %w", err)
	}
	// A materialized view with its own storage (CREATE MATERIALIZED VIEW …
	// ENGINE = … [SETTINGS …] AS SELECT …) carries the same engine and
	// settings properties as a CREATE TABLE, under table_properties (spec
	// 2026-09-26 R4).
	createBody, isCreateTable := root[NodeCreateTable].(map[string]any)
	propsKeys := []string{"properties", "post_table_properties"}
	if !isCreateTable {
		createBody, isCreateTable = root[NodeCreateView].(map[string]any)
		propsKeys = []string{"table_properties"}
	}
	if body := createBody; isCreateTable {
		var props []any
		for _, key := range propsKeys {
			list, _ := body[key].([]any)
			props = append(props, list...)
		}
		for _, p := range props {
			pm, ok := p.(map[string]any)
			if !ok {
				continue
			}
			if engProp, ok := pm["engine_property"].(map[string]any); ok {
				name, argCount := decodeEngineProperty(engProp)
				if name == "" {
					return nil, nil, false, fmt.Errorf("engine: undecodable ENGINE clause")
				}
				engines = append(engines, StorageEngine{Name: name, ArgCount: argCount})
			}
			if setProp, ok := pm["settings_property"].(map[string]any); ok {
				keys, kerr := settingsPropertyKeys(setProp)
				if kerr != nil {
					return nil, nil, false, kerr
				}
				settings = append(settings, keys...)
			}
		}
		if len(engines) == 0 && len(settings) == 0 {
			return nil, nil, false, nil
		}
		return engines, settings, true, nil
	}
	// The Raw actions are read as one text joined with ", ": Polyglot splits
	// a setting list at its commas (`RESET SETTING a, b` is the actions
	// "RESET SETTING a" and "b"), and the joined text makes the list whole
	// again. An `ALTER TABLE … UPDATE` is a command node whose whole text can
	// carry a MODIFY / RESET SETTING action beside the UPDATE.
	var text string
	if body, isAlterTable := root[NodeAlterTable].(map[string]any); isAlterTable {
		var raws []string
		actions, _ := body["actions"].([]any)
		for _, a := range actions {
			am, _ := a.(map[string]any)
			if raw, ok := am["Raw"].(map[string]any); ok {
				if sql, ok := raw["sql"].(string); ok {
					raws = append(raws, sql)
				}
			}
		}
		text = strings.Join(raws, ", ")
	} else if body, isCommand := root[NodeCommand].(map[string]any); isCommand {
		if raw, _ := body["this"].(string); classifyWriteCommand(raw) == CmdAlterUpdate {
			text = raw
		}
	}
	if text == "" {
		return nil, nil, false, nil
	}
	settings, err = modifySettingKeys(e, text)
	if err != nil {
		return nil, nil, false, err
	}
	return nil, settings, len(settings) > 0, nil
}

// decodeEngineProperty reads one engine_property node's identifier/argument
// count, matching the two shapes polyglot emits: a parenthesized engine
// ({"this":{"anonymous":{"this":{"identifier":{"name":…}},"expressions":[…]}}})
// or a bare one ({"this":{"identifier":{"name":…}}}, no arguments).
func decodeEngineProperty(property map[string]any) (name string, argCount int) {
	outer, ok := property["this"].(map[string]any)
	if !ok {
		return "", 0
	}
	if anon, ok := outer["anonymous"].(map[string]any); ok {
		nameHolder, _ := anon["this"].(map[string]any)
		args, _ := anon["expressions"].([]any)
		return identName(nameHolder["identifier"]), len(args)
	}
	return identName(outer["identifier"]), 0
}

// settingsPropertyKeys reads every SETTINGS key from a CREATE TABLE
// settings_property node: {"expressions":[{"eq":{"left":{"column":{"name":
// {"name":"<key>"}}},"right":…}},…]}. An item of any other shape is an error
// (the caller seals it as UnsupportedStatement): a setting the policy cannot
// name is never forwarded.
func settingsPropertyKeys(property map[string]any) ([]string, error) {
	exprs, _ := property["expressions"].([]any)
	var out []string
	for _, e := range exprs {
		em, _ := e.(map[string]any)
		eq, _ := em["eq"].(map[string]any)
		left, _ := eq["left"].(map[string]any)
		col, _ := left["column"].(map[string]any)
		name := identName(col["name"])
		if name == "" || col["table"] != nil {
			return nil, fmt.Errorf("engine: undecodable SETTINGS item")
		}
		out = append(out, name)
	}
	return out, nil
}

// modifySettingKeys extracts every setting key from the ALTER TABLE … MODIFY
// SETTING (`k = v [, …]`) and RESET SETTING (`k [, …]`) actions of an ALTER
// text, which the rewriter forwards verbatim. An action is the unquoted
// keyword pair MODIFY | RESET then SETTING | SETTINGS, wherever it stands in
// the token stream (after another action, with any whitespace or comment
// between the two words). A list runs to the end of the text or to the
// keyword that starts the next action (alterActionStart): a key spelled like
// an action verb is still a key, because a MODIFY key is followed by `=` and
// a RESET key by `,` or the end, which no action keyword is. Whatever follows
// the list stays in the text the opaque scans read. It fails closed with an error
// (sealed as UnsupportedStatement) on anything it cannot vet (review round 9,
// N17): ClickHouse decodes an escaped name (`\Nstorage_policy` applies
// storage_policy), so every key must be verbatim-safe (settingNameVerbatim:
// no backslash, no doubled quote) and simple (no dotted compound name), and
// the list must parse, with every bracket of its values balanced.
func modifySettingKeys(e Engine, sql string) ([]string, error) {
	toks, err := tokenizeRaw(e, sql)
	if err != nil {
		return nil, err
	}
	word := func(i int, words ...string) bool {
		if i >= len(toks) || !opaqueKeyword(toks[i]) {
			return false
		}
		for _, w := range words {
			if strings.EqualFold(toks[i].Text, w) {
				return true
			}
		}
		return false
	}
	var out []string
	for at := 0; at+1 < len(toks); at++ {
		if !word(at, "MODIFY", "RESET") || !word(at+1, "SETTING", "SETTINGS") {
			continue
		}
		reset := word(at, "RESET")
		depth := 0
		expectKey := true
	list:
		for i := at + 2; i < len(toks); i++ {
			tok := toks[i]
			if expectKey {
				next := ""
				if i+1 < len(toks) {
					next = toks[i+1].TokenType
				}
				isKey := reset && (next == "" || next == "COMMA") || !reset && next == "EQ"
				if !isKey && i > at+2 && alterActionStart(tok) {
					expectKey = false
					break list // the next action of the statement
				}
				if !isNameTok(tok.TokenType) && !mutationProbeKeywordToken(tok) {
					return nil, fmt.Errorf("engine: unparseable table setting list %q", sql)
				}
				if !settingNameVerbatim(tok) {
					return nil, fmt.Errorf("engine: table setting name %q needs decoding", tok.Source)
				}
				if !isKey {
					return nil, fmt.Errorf("engine: unparseable table setting list %q", sql)
				}
				out = append(out, tok.Text)
				expectKey = false
				continue
			}
			// A value's bracket group of any kind — `disk(…)`, an array
			// `['a', 'b']`, a map `{…}` — is skipped by depth, so a comma
			// inside it never starts a key.
			switch tok.TokenType {
			case "L_PAREN", "L_BRACKET", "L_BRACE":
				depth++
			case "R_PAREN", "R_BRACKET", "R_BRACE":
				depth--
			case "COMMA":
				if depth == 0 {
					expectKey = true
				}
			}
			if depth < 0 {
				return nil, fmt.Errorf("engine: unparseable table setting list %q", sql)
			}
		}
		if expectKey || depth != 0 {
			return nil, fmt.Errorf("engine: unparseable table setting list %q", sql)
		}
	}
	return out, nil
}

func decodeNamespaceFunctionRef(fn map[string]any) (NamespaceRef, bool) {
	detail, ok := decodeNamespaceFunctionRefDetail(fn)
	return detail.ref, ok
}

func decodeNamespaceFunctionRefDetail(fn map[string]any) (namespaceRefDetail, bool) {
	name := functionName(fn)
	args, _ := fn["args"].([]any)
	if canonical, ok := canonicalCallableInName(name); ok {
		return decodeCallableInNamespaceRefDetail(canonical, args)
	}
	// The carrier table functions below are matched case-insensitively (a
	// deliberate over-match: ClickHouse resolves them case-sensitively, so a
	// wrong-case spelling reads nothing); functionName has finished the
	// ClickHouse escapes, so a quoted `\Nremote` is recognised as the carrier
	// it runs.
	lower := strings.ToLower(name)
	switch lower {
	case "remote", "remotesecure", "cluster", "clusterallreplicas":
		return decodeNamespacePairDetail(NamespaceRefTableFunction, name, args, 1), true
	case "merge":
		if len(args) == 1 {
			return decodeNamespaceSingleDetail(NamespaceRefTableFunction, name, args[0]), true
		}
		return decodeNamespacePairDetail(NamespaceRefTableFunction, name, args, 0), true
	case "loop", "dictionary":
		if len(args) == 1 {
			return decodeNamespaceSingleDetail(NamespaceRefTableFunction, name, args[0]), true
		}
		return decodeNamespacePairDetail(NamespaceRefTableFunction, name, args, 0), true
	case "timeseriesdata", "timeseriestags", "timeseriesmetrics":
		if len(args) == 1 {
			return decodeNamespaceSingleDetail(NamespaceRefTableFunction, name, args[0]), true
		}
		return decodeNamespacePairDetail(NamespaceRefTableFunction, name, args, 0), true
	case "timeseriesselector":
		if len(args) == 4 && len(args) > 0 {
			return decodeNamespaceSingleDetail(NamespaceRefTableFunction, name, args[0]), true
		}
		return decodeNamespacePairDetail(NamespaceRefTableFunction, name, args, 0), true
	case "prometheusquery":
		if len(args) == 3 && len(args) > 0 {
			return decodeNamespaceSingleDetail(NamespaceRefTableFunction, name, args[0]), true
		}
		return decodeNamespacePairDetail(NamespaceRefTableFunction, name, args, 0), true
	case "prometheusqueryrange":
		if len(args) == 5 && len(args) > 0 {
			return decodeNamespaceSingleDetail(NamespaceRefTableFunction, name, args[0]), true
		}
		return decodeNamespacePairDetail(NamespaceRefTableFunction, name, args, 0), true
	}
	// The mergeTree* inspection table functions (mergeTreeIndex,
	// mergeTreeProjection, …) take (database, table) first. The bare name is
	// the MergeTree storage engine, which reads no other table.
	if lower != "mergetree" && strings.HasPrefix(lower, "mergetree") {
		return decodeNamespacePairDetail(NamespaceRefTableFunction, name, args, 0), true
	}
	// Foreign-connector table functions whose signature carries a
	// (database|schema, table) pair reachable by a ClickHouse loopback:
	// ClickHouse ships its own MySQL (9004) and PostgreSQL (9005) wire
	// listeners, and a JDBC/ODBC datasource can point back at ClickHouse
	// itself (Spec N D4). Signatures read from the ClickHouse documentation on
	// 2026-08-25; the decode is by ARITY because several of them have a short
	// form whose index 1 is the table rather than the database, and all five
	// also accept a named-collection form that names nothing statically.
	//
	// sqlite() and redis() are deliberately absent: sqlite's second argument is
	// a table inside a SQLite FILE and redis's is a COLUMN name, so neither
	// names a ClickHouse namespace and gating them would only manufacture false
	// positives (plan deviation D-2). Object-storage and file connectors (s3,
	// url, hdfs, azureBlobStorage, file, iceberg, deltaLake) address paths, not
	// (database, table) pairs, and are out of scope for the same reason.
	switch lower {
	case "mysql", "postgresql":
		// mysql(host:port, database, table, user, password[, ...])
		// postgresql(host:port, database, table, user, password[, schema[, on_conflict]])
		return decodeNamespacePairDetail(NamespaceRefTableFunction, name, args, 1), true
	case "mongodb":
		// mongodb(host:port, database, collection, user, password, structure[, options[, oid_columns]])
		// versus the URI form mongodb(uri, collection, structure[, oid_columns]),
		// which carries its database inside the connection string and so names
		// no ClickHouse namespace at index 1.
		if len(args) >= 6 {
			return decodeNamespacePairDetail(NamespaceRefTableFunction, name, args, 1), true
		}
		return decodeNamespaceSingleDetail(NamespaceRefTableFunction, name, argAt(args, 1)), true
	case "jdbc", "odbc":
		// f(datasource, external_database, external_table) versus the short
		// f(datasource, external_table).
		if len(args) == 3 {
			return decodeNamespacePairDetail(NamespaceRefTableFunction, name, args, 1), true
		}
		return decodeNamespaceSingleDetail(NamespaceRefTableFunction, name, argAt(args, 1)), true
	}
	return namespaceRefDetail{}, false
}

// argAt returns the argument at index i, or nil when the call is shorter. A nil
// argument is neither a current-database marker nor a resolvable value, so the
// namespace decoders treat it as unresolved rather than panicking on a short
// call.
func argAt(args []any, i int) any {
	if i < 0 || i >= len(args) {
		return nil
	}
	return args[i]
}

// inFamilyCanonical maps each exact ClickHouse-registered IN-family function
// name to its lowercased canonical key (callableInDisplayNames' key and the
// namespace-policy identity). The IgnoreSet implementations are callable
// aliases of the same family. The keys are case-sensitive: ClickHouse resolves
// these function names case-sensitively (measured on 26.2 — `in` runs, `IN`,
// `In`, `NOTIN` and `GLOBALIN` are all unknown functions that read nothing), so
// a wrong-case spelling must not be treated as an IN read.
var inFamilyCanonical = map[string]string{
	"in": "in", "notIn": "notin", "nullIn": "nullin", "notNullIn": "notnullin",
	"globalIn": "globalin", "globalNotIn": "globalnotin", "globalNullIn": "globalnullin", "globalNotNullIn": "globalnotnullin",
	"inIgnoreSet": "in", "notInIgnoreSet": "notin", "nullInIgnoreSet": "nullin", "notNullInIgnoreSet": "notnullin",
	"globalInIgnoreSet": "globalin", "globalNotInIgnoreSet": "globalnotin", "globalNullInIgnoreSet": "globalnullin", "globalNotNullInIgnoreSet": "globalnotnullin",
}

// canonicalCallableInName reports whether name is a callable of the ClickHouse
// IN family and returns its lowercased canonical key, matching the registered
// spellings case-sensitively. name must already be the name ClickHouse
// resolves: token text is decoded once by tokenizeRaw, and an AST function name
// is read through functionName. It is never decoded here, so a name is decoded
// exactly once (`\\x69n` names the unknown function \x69n, not in).
func canonicalCallableInName(name string) (string, bool) {
	canonical, ok := inFamilyCanonical[name]
	return canonical, ok
}

var callableInDisplayNames = map[string]string{
	"in": "IN", "notin": "NOT IN", "nullin": "NULL IN", "notnullin": "NOT NULL IN",
	"globalin": "GLOBAL IN", "globalnotin": "GLOBAL NOT IN", "globalnullin": "GLOBAL NULL IN", "globalnotnullin": "GLOBAL NOT NULL IN",
}

func decodeCallableInNamespaceRefDetail(name string, args []any) (namespaceRefDetail, bool) {
	if len(args) != 2 {
		return namespaceRefDetail{}, false
	}
	kind, detail := decodeInOperand(args[1], false)
	if kind != inOperandTable {
		return namespaceRefDetail{}, false
	}
	detail.ref.Name = callableInDisplayNames[name]
	return detail, true
}

// inOperandKind is decodeInOperand's classification of one IN operand.
type inOperandKind uint8

const (
	// inOperandValue: not a table position (a literal value list, a
	// subquery, an arbitrary expression); the caller walks it as an
	// ordinary expression.
	inOperandValue inOperandKind = iota
	// inOperandTable: a table reference; the detail names it.
	inOperandTable
	// inOperandParameter: an Identifier query parameter in the table or
	// database part (spec 2026-09-26 T2).
	inOperandParameter
)

// decodeInOperand is the one decoder every consumer uses to decide whether a
// single IN operand (`x IN <op>`, `x IN (<op>)`, `in(x, <op>)` and the rest of
// the callable IN family) is a table reference (spec 2026-09-26 T2-T4):
//
//   - `paren` and `alias` wrappers are unwrapped to any depth and in any
//     interleaving, so `x IN ((db.t))`, `x IN (db.t AS z)` and
//     `x IN ((db.t) AS z)` are the same operand as `x IN db.t`
//     (inOperandAlias);
//   - a parameter node, or an identifier whose table or database part is an
//     Identifier parameter, is a T2 hit;
//   - an identifier operand is decoded structurally from the node's own
//     fields: `db.t` is qualified, and a bare quoted name such as
//     `db2.x` is an unqualified table named "db2.x" in the session's logical
//     database, exactly like FROM, never split on its dot;
//   - a literal is a value, except that literalIsTable (only the bare,
//     is_field-tagged infix form) keeps treating a lone literal as a
//     namespace question for the storage-integrity policy, as before.
func decodeInOperand(operand any, literalIsTable bool) (inOperandKind, namespaceRefDetail) {
	node, _ := operand.(map[string]any)
	for node != nil {
		wrapper, ok := node["paren"].(map[string]any)
		if !ok {
			wrapper, ok = inOperandAlias(node)
		}
		if !ok {
			break
		}
		node, _ = wrapper["this"].(map[string]any)
	}
	if node == nil {
		return inOperandValue, namespaceRefDetail{}
	}
	if _, ok := node["parameter"]; ok {
		return inOperandParameter, namespaceRefDetail{}
	}
	if col, ok := node["column"].(map[string]any); ok {
		target, parameter, ok := decodeColumnIdentifier(col)
		switch {
		case parameter:
			return inOperandParameter, namespaceRefDetail{}
		case !ok:
			return inOperandValue, namespaceRefDetail{}
		}
		detail := namespaceRefDetail{
			ref:         NamespaceRef{Source: NamespaceRefInTable, Target: target},
			tableOrigin: namespaceValueIdentifier,
		}
		if target.DB != "" {
			detail.ref.Resolved = true
			detail.databaseOrigin = namespaceValueIdentifier
		} else {
			detail.ref.UsesCurrentDatabase = true
		}
		return inOperandTable, detail
	}
	if _, ok := node["dot"]; ok {
		if inOperandHoldsParameter(node) {
			return inOperandParameter, namespaceRefDetail{}
		}
		return inOperandFromSingleDetail(decodeNamespaceSingleDetail(NamespaceRefInTable, "", node))
	}
	if _, ok := node["literal"]; ok {
		if !literalIsTable {
			return inOperandValue, namespaceRefDetail{}
		}
		return inOperandFromSingleDetail(decodeNamespaceSingleDetail(NamespaceRefInTable, "", node))
	}
	if unresolvedIdentifierNode(node) {
		return inOperandParameter, namespaceRefDetail{}
	}
	// A bare keyword (`a IN NOW`, `a IN (current_user)`, `a IN EXISTS`) is a
	// no-parens function or an `identifier` node to Polyglot but an ordinary
	// identifier to ClickHouse 26.2, which reads the table of that name in the
	// current database under both analyzers. It is an unqualified table
	// operand like `a IN b`.
	name, ok := noParensKeywordName(node)
	if !ok {
		// `a IN EXISTS` / `a IN interval`: Polyglot emits a bare `identifier`
		// node (not a `column`) for these words, and ClickHouse 26.2 reads the
		// table of that name under both analyzers (review round 3, N4).
		name, ok = bareIdentifierOperandName(node)
	}
	if ok {
		return inOperandTable, namespaceRefDetail{
			ref: NamespaceRef{
				Source:              NamespaceRefInTable,
				Target:              TableTarget{Table: name},
				UsesCurrentDatabase: true,
			},
			tableOrigin: namespaceValueIdentifier,
		}
	}
	return inOperandValue, namespaceRefDetail{}
}

// bareIdentifierOperandName returns the name of a bare `identifier` node, the
// shape Polyglot gives the words EXISTS and INTERVAL in IN-operand position.
func bareIdentifierOperandName(node map[string]any) (string, bool) {
	if len(node) != 1 {
		return "", false
	}
	ident, ok := node["identifier"].(map[string]any)
	if !ok {
		return "", false
	}
	name, _ := ident["name"].(string)
	return name, name != ""
}

// noParensKeywordName returns the spelling of a bare keyword that Polyglot
// parsed as a no-parens, argument-less function call (`NOW`, `CURRENT_DATE`,
// `current_user`, `PI`, …). ClickHouse has no niladic-keyword syntax: such a
// word is an identifier, so it must never count as a function call.
func noParensKeywordName(node map[string]any) (string, bool) {
	fn, ok := node["function"].(map[string]any)
	if !ok || len(node) != 1 {
		return "", false
	}
	if noParens, _ := fn["no_parens"].(bool); !noParens {
		return "", false
	}
	if args, _ := fn["args"].([]any); len(args) != 0 {
		return "", false
	}
	name, _ := fn["name"].(string)
	return name, name != ""
}

// inOperandAlias returns the body of an aliased IN operand, `x IN (db.t AS z)`
// or `in(x, db.t AS z)`: Polyglot drops the parentheses and emits the operand
// as {"alias": {"this": <operand>, "alias": z, ...}}. Measured on ClickHouse
// 26.2, the aliased operand is the same table-valued IN as `x IN (db.t)` (it
// reads db.t), so it is decoded, checked, reported and rewritten exactly like
// the unaliased operand.
//
// The rewrite drops the alias: applyInOperandDecision replaces the whole
// operand, alias wrapper included, so `a IN (db1.o AS z)` becomes
// `a IN (phys."db1.o")`, byte-identical to the unaliased rewrite. Measured on
// 26.2, ClickHouse accepts both `a IN (phys."db1.o" AS z)` and the dropped
// form with the same result, and an IN operand's alias can be referenced
// nowhere else in the query (`SELECT z …` and `… AND a IN z` both fail with
// UNKNOWN_IDENTIFIER), so dropping it changes no query ClickHouse would run.
func inOperandAlias(node map[string]any) (map[string]any, bool) {
	alias, ok := node["alias"].(map[string]any)
	if !ok || alias["this"] == nil {
		return nil, false
	}
	return alias, true
}

func inOperandFromSingleDetail(detail namespaceRefDetail) (inOperandKind, namespaceRefDetail) {
	if detail.ref.Target.Table == "" && !detail.ref.Resolved {
		return inOperandValue, namespaceRefDetail{}
	}
	return inOperandTable, detail
}

// decodeInNamespaceRefDetail decodes an infix `in` node's single operand
// through decodeInOperand. A multi-element list is a value list.
func decodeInNamespaceRefDetail(in map[string]any) (namespaceRefDetail, bool) {
	kind, detail := decodeInNodeOperand(in)
	if kind != inOperandTable {
		return namespaceRefDetail{}, false
	}
	return detail, true
}

// decodeInNodeOperand classifies an infix `in` node's operand. is_field marks
// only the syntactic bare (unparenthesized) form; it matters solely for the
// lone-literal case decodeInOperand documents.
func decodeInNodeOperand(in map[string]any) (inOperandKind, namespaceRefDetail) {
	exprs, _ := in["expressions"].([]any)
	if len(exprs) != 1 {
		return inOperandValue, namespaceRefDetail{}
	}
	isField, _ := in["is_field"].(bool)
	kind, detail := decodeInOperand(exprs[0], isField)
	if kind != inOperandTable {
		return kind, detail
	}
	name := "IN"
	if not, _ := in["not"].(bool); not {
		name = "NOT IN"
	}
	if global, _ := in["global"].(bool); global {
		name = "GLOBAL " + name
	}
	detail.ref.Name = name
	return kind, detail
}

func decodeTableEngineNamespaceRef(property map[string]any) (NamespaceRef, bool) {
	outer, _ := property["this"].(map[string]any)
	anon, _ := outer["anonymous"].(map[string]any)
	nameHolder, _ := anon["this"].(map[string]any)
	name := identName(nameHolder["identifier"])
	args, _ := anon["expressions"].([]any)
	first, ok := tableEngineDatabaseArg(name)
	if !ok {
		return NamespaceRef{}, false
	}
	return decodeNamespacePair(NamespaceRefTableEngine, name, args, first), true
}

// tableEngineDatabaseArg returns, for a table engine that reads another table
// of this server by (database, table), the index of its database argument.
func tableEngineDatabaseArg(name string) (first int, ok bool) {
	switch strings.ToLower(name) {
	case "remote", "distributed":
		return 1, true
	case "merge", "buffer":
		return 0, true
	}
	return 0, false
}

func decodeDictionarySourceNamespaceRef(property map[string]any) (NamespaceRef, bool) {
	propertyName, _ := property["this"].(map[string]any)
	if !strings.EqualFold(identName(propertyName["identifier"]), "SOURCE") {
		return NamespaceRef{}, false
	}
	kind, _ := property["kind"].(string)
	if !strings.EqualFold(kind, "CLICKHOUSE") {
		return NamespaceRef{}, false
	}
	ref := NamespaceRef{Source: NamespaceRefDictionarySource, Name: "CLICKHOUSE"}
	settings, _ := property["settings"].(map[string]any)
	tuple, _ := settings["tuple"].(map[string]any)
	pairs, _ := tuple["expressions"].([]any)
	var databaseArg, tableArg any
	hasOpaqueSetting := false
	for _, rawPair := range pairs {
		pair, _ := rawPair.(map[string]any)
		body, _ := pair["tuple"].(map[string]any)
		expressions, _ := body["expressions"].([]any)
		if len(expressions) != 2 {
			continue
		}
		keyHolder, _ := expressions[0].(map[string]any)
		key := strings.ToUpper(identName(keyHolder["identifier"]))
		switch key {
		case "DB", "DATABASE":
			databaseArg = expressions[1]
		case "TABLE":
			tableArg = expressions[1]
		case "QUERY", "WHERE", "INVALIDATE_QUERY", "NAME":
			// SQL-bearing filters/probes and named collections can override or
			// extend DB/TABLE. Even when those two fields are constant, the final
			// execution namespace is not proven and SI policy must fail closed.
			hasOpaqueSetting = true
		}
	}
	if hasOpaqueSetting {
		if databaseArg != nil {
			ref = decodeNamespacePair(
				NamespaceRefDictionarySource, "CLICKHOUSE", []any{databaseArg, tableArg}, 0)
			ref.Resolved = false
			ref.UsesCurrentDatabase = false
			return ref, true
		}
		if tableArg != nil {
			ref.Target.Table, _ = tableFunctionArgText(tableArg)
		}
		return ref, true
	}
	if databaseArg == nil && tableArg == nil {
		return ref, true
	}
	if databaseArg == nil {
		ref = decodeNamespaceSingle(NamespaceRefDictionarySource, "CLICKHOUSE", tableArg)
		// A dynamic TABLE expression still executes in the current DB.
		ref.UsesCurrentDatabase = true
		return ref, true
	}
	return decodeNamespacePair(NamespaceRefDictionarySource, "CLICKHOUSE", []any{databaseArg, tableArg}, 0), true
}

func decodeNamespaceSingle(source NamespaceRefSource, name string, arg any) NamespaceRef {
	return decodeNamespaceSingleDetail(source, name, arg).refWithOrigins()
}

func decodeNamespaceSingleDetail(source NamespaceRefSource, name string, arg any) namespaceRefDetail {
	detail := namespaceRefDetail{ref: NamespaceRef{Source: source, Name: name, UsesCurrentDatabase: true}}
	if isCurrentDatabaseArg(arg) {
		detail.ref.UsesCurrentDatabase = true
		return detail
	}
	// A qualified `column` node (e.g. an IN-table operand `db.\`table.with.dots\``)
	// already carries its database/table split structurally. Decode it directly
	// instead of round-tripping through tableFunctionArgValue's single joined
	// "db.table" string and exactFunctionQualified's dot-count heuristic, which
	// cannot tell a genuine qualifier from a backtick-quoted table name that
	// itself contains a literal '.' (spec 2026-09-26 T3/T4).
	if target, origin, ok := qualifiedColumnArgTarget(arg); ok {
		detail.ref.Target = target
		detail.ref.Resolved = true
		detail.ref.UsesCurrentDatabase = false
		detail.databaseOrigin = origin
		detail.tableOrigin = origin
		return detail
	}
	value, origin, ok := tableFunctionArgValue(arg)
	if !ok {
		return detail
	}
	if db, table, qualified := exactFunctionQualified(value); qualified {
		detail.ref.Target = TableTarget{DB: db, Table: table}
		detail.ref.Resolved = true
		detail.ref.UsesCurrentDatabase = false
		detail.databaseOrigin = origin
		detail.tableOrigin = origin
		return detail
	}
	detail.ref.Target.Table = value
	detail.tableOrigin = origin
	return detail
}

// qualifiedColumnArgTarget recovers an already-split (database, table) pair
// directly from a qualified `column` node (`{"column":{"name":...,"table":...}}`),
// the shape polyglot uses for a bare `db.table` reference such as an IN-table
// operand. Returns ok=false for anything else, including an unqualified
// column (whose bare name is decided by the caller's existing single-string
// path) — a `dot`-chain or literal-string argument keeps its existing
// dot-count-based split, which is this function's only known limitation
// (inherent to an opaque string with no structural database/table boundary).
func qualifiedColumnArgTarget(arg any) (TableTarget, namespaceValueOrigin, bool) {
	m, ok := arg.(map[string]any)
	if !ok {
		return TableTarget{}, namespaceValueUnknown, false
	}
	col, ok := m["column"].(map[string]any)
	if !ok {
		return TableTarget{}, namespaceValueUnknown, false
	}
	target, parameter, ok := decodeColumnIdentifier(col)
	if parameter || !ok || target.DB == "" {
		return TableTarget{}, namespaceValueUnknown, false
	}
	return target, namespaceValueIdentifier, true
}

// decodeColumnIdentifier is the one structural decode of a `column` node used
// as a table reference: its "table" field is the database and its "name" the
// table, so a quoted name containing a literal '.' is never split. parameter
// reports an Identifier query parameter in either part; ok=false means the
// node names no table.
func decodeColumnIdentifier(col map[string]any) (target TableTarget, parameter, ok bool) {
	if unresolvedIdentifierNode(col["name"]) || unresolvedIdentifierNode(col["table"]) {
		return TableTarget{}, true, false
	}
	name := identName(col["name"])
	if name == "" {
		return TableTarget{}, false, false
	}
	return TableTarget{DB: identName(col["table"]), Table: name}, false, true
}

func decodeNamespacePair(source NamespaceRefSource, name string, args []any, first int) NamespaceRef {
	return decodeNamespacePairDetail(source, name, args, first).refWithOrigins()
}

func decodeNamespacePairDetail(source NamespaceRefSource, name string, args []any, first int) namespaceRefDetail {
	detail := namespaceRefDetail{ref: NamespaceRef{Source: source, Name: name}}
	if first >= len(args) {
		return detail
	}
	if isCurrentDatabaseArg(args[first]) {
		detail.ref.UsesCurrentDatabase = true
		if first+1 < len(args) {
			detail.ref.Target.Table, detail.tableOrigin, _ = tableFunctionArgValue(args[first+1])
		}
		return detail
	}
	firstArg, firstOrigin, firstOK := tableFunctionArgValue(args[first])
	if firstOK {
		if db, table, qualified := exactFunctionQualified(firstArg); qualified {
			detail.ref.Target = TableTarget{DB: db, Table: table}
			detail.ref.Resolved = true
			detail.databaseOrigin = firstOrigin
			detail.tableOrigin = firstOrigin
			return detail
		}
		detail.ref.Target.DB = firstArg
		detail.databaseOrigin = firstOrigin
	}
	if first+1 >= len(args) {
		return detail
	}
	secondArg, secondOrigin, secondOK := tableFunctionArgValue(args[first+1])
	if secondOK {
		detail.ref.Target.Table = secondArg
		detail.tableOrigin = secondOrigin
	}
	detail.ref.Resolved = firstOK && secondOK && firstArg != "" && secondArg != ""
	return detail
}

func isCurrentDatabaseArg(arg any) bool {
	m, ok := arg.(map[string]any)
	if !ok {
		return false
	}
	fn, ok := m["function"].(map[string]any)
	if !ok {
		return false
	}
	name, _ := fn["name"].(string)
	return strings.EqualFold(name, "currentDatabase")
}

// CollectEmbeddedReadSources returns one ordered, role-aware union of ordinary
// table nodes, source-role table functions, and parser-proven IN-table operands
// inside SELECT/set-operation bodies. Write targets outside those bodies are
// excluded. A table function is a source only through FROM/JOIN; arbitrary
// scalar projection/predicate arguments are never promoted to table references.
func CollectEmbeddedReadSources(ast AST) ([]ReadSourceRef, error) {
	var root any
	if err := json.Unmarshal(ast, &root); err != nil {
		return nil, fmt.Errorf("engine: decode embedded SELECT sources: %w", err)
	}
	var out []ReadSourceRef
	err := walkStatementObjects(root, readSourceScope{}, readSourceVisitor{
		table: func(_, _ map[string]any, target TableTarget) {
			out = append(out, ReadSourceRef{
				Kind: ReadSourceTable, Target: target, Resolved: true,
				databaseIdentifier: target.DB != "", tableIdentifier: true,
			})
		},
		function: func(_ map[string]any, detail namespaceRefDetail) {
			out = append(out, ReadSourceRef{
				Kind: ReadSourceTableFunction, Target: detail.ref.Target,
				Resolved: detail.ref.Resolved, UsesCurrentDatabase: detail.ref.UsesCurrentDatabase,
				databaseIdentifier: detail.databaseOrigin == namespaceValueIdentifier,
				tableIdentifier:    detail.tableOrigin == namespaceValueIdentifier,
			})
		},
		inTable: func(_ map[string]any, detail namespaceRefDetail) {
			out = append(out, ReadSourceRef{
				Kind: ReadSourceInTable, Target: detail.ref.Target,
				Resolved: detail.ref.Resolved, UsesCurrentDatabase: detail.ref.UsesCurrentDatabase,
				databaseIdentifier: detail.databaseOrigin == namespaceValueIdentifier,
				tableIdentifier:    detail.tableOrigin == namespaceValueIdentifier,
			})
		},
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

type readSourceVisitor struct {
	table     func(expr, table map[string]any, target TableTarget)
	function  func(function map[string]any, detail namespaceRefDetail)
	inTable   func(expression map[string]any, detail namespaceRefDetail)
	namespace func(expression map[string]any, detail namespaceRefDetail)
	// parameter fires once for every database or table position that holds
	// an Identifier query parameter (spec 2026-09-26 T2). Callers that do not
	// set it keep dropping those positions, as before.
	parameter func(node map[string]any)
	// sourceFunction fires once for EVERY function reached through a source
	// role (FROM/JOIN, INSERT INTO FUNCTION, CREATE … AS function(…)) —
	// before decodeNamespaceFunctionRefDetail's recognized-namespace check,
	// so an unrecognized name is reported too (spec 2026-09-26 T5:
	// CollectSourceFunctionNames must see it to refuse it as "not
	// recognised" rather than silently accepting it).
	sourceFunction func(name string)
}

// readSourceScope holds the names an unqualified IN operand may bind to
// instead of a table. Measured on ClickHouse 26.2 with enable_analyzer=1 and
// =0 (a tenant chooses the analyzer per query or per session):
//
//   - ctes: a read-query CTE name (`WITH c AS (SELECT …)`) binds a FROM table
//     and an IN operand in every nested scope, even under a same-named table
//     alias;
//   - aliases: a WITH expression alias whose value is provably not a table
//     reference (`WITH 1 AS c`, `WITH (1, 2) AS c`, `WITH f(x) AS c`,
//     `WITH (SELECT 1) AS c`; not `WITH NOW AS c`, a bare keyword) binds an IN operand as an expression in every
//     nested scope. An identifier value (`WITH "other.secret" AS c`,
//     `WITH w AS c`) binds nothing: ClickHouse reads a table through it, so
//     declareCTEBinding leaves it out and lets it shadow an enclosing binding;
//   - projection: a projection alias whose value is provably not a table
//     reference binds an IN operand as an expression only in its own SELECT,
//     outside its own defining expression and outside the FROM / JOIN
//     clauses. In a nested SELECT the old analyzer reads the table of that
//     name, so it is never inherited. An identifier-valued projection alias
//     binds nothing and shadows an enclosing binding of its name, like an
//     identifier-valued WITH alias.
//
// A table-source alias (FROM / JOIN table, subquery or table function) binds
// nothing here: in an enclosing SELECT both analyzers read the table of that
// name, and in the IN's own SELECT the old analyzer does. Treating it as a
// binding forwarded the operand verbatim, so ClickHouse read that table in
// the session's physical database, unreported.
//
// Inside a stored view body (CREATE VIEW, CREATE MATERIALIZED VIEW with TO,
// ENGINE, POPULATE or REFRESH; measured on ClickHouse 26.2 and 25.8 under
// both analyzers) the binding is narrower, so storedView is set there and
// inherited by every nested query: a WITH alias binds only when its value is
// a single folded literal (withValueIsStoredViewLiteral), and no projection
// alias binds. A read-query CTE name binds as elsewhere. The `view()` table
// function, INSERT … SELECT and CTAS bodies follow the plain-SELECT rule.
type readSourceScope struct {
	ctes       map[string]bool
	aliases    map[string]bool
	projection map[string]bool
	storedView bool
	// unbound marks an expression position ClickHouse stores or executes
	// outside a SELECT scope: a structured UPDATE / DELETE, an INSERT's VALUES
	// rows, and a CREATE TABLE / CREATE VIEW / ALTER column, constraint
	// (CHECK / ASSUME), index, TTL or other non-engine storage expression —
	// the spec 2026-09-26 R2 positions. ClickHouse qualifies every table name
	// there with the current database before any WITH clause is consulted,
	// so a CTE declared inside the position (in a subquery, recursively, or
	// nested deeper) binds nothing: `a IN (WITH x AS (…) SELECT a FROM x)`
	// reads the physical table x (measured on ClickHouse 26.2 and 25.8 under
	// both analyzers). The same holds for a WITH expression alias, whatever
	// its value, and for a projection alias, in every such position except a
	// lightweight UPDATE and a table TTL … WHERE written in CREATE TABLE,
	// which bind them (ALTER … MODIFY TTL reads the table); treating them as
	// tables there too only refuses a statement that names no table
	// (fail-safe). A table-source alias reads the table under both
	// analyzers. In an unbound scope no WITH clause or SELECT declares a
	// binding, so each such name is a table reference like any other.
	unbound bool
}

// unboundScope is the scope of an R2 expression position: no binding of an
// enclosing statement reaches it, and no WITH inside it declares one.
func unboundScope() readSourceScope {
	return readSourceScope{unbound: true}
}

// storedViewBodyKey marks the root read-query node of a view body that
// ExtractViewBody hands to the SELECT pipeline on its own. walkReadQuery turns
// it into readSourceScope.storedView, which the scope then carries to every
// node below (SELECT arms, set operations, subqueries). It is internal JSON
// metadata (polyglot ignores unknown AST fields); SetViewBody strips it.
const storedViewBodyKey = "_rewriter_go_stored_view_body"

// storedViewRootMarked reports whether the read-query node m (its single
// kind's body) carries storedViewBodyKey.
func storedViewRootMarked(m map[string]any) bool {
	for _, body := range m {
		if b, ok := body.(map[string]any); ok {
			if marked, _ := b[storedViewBodyKey].(bool); marked {
				return true
			}
		}
	}
	return false
}

// walkStatementObjects is the sole statement-level dispatcher behind the
// ordered table, read-source, namespace, and rewrite projections.
func walkStatementObjects(node any, scope readSourceScope, visitor readSourceVisitor) error {
	if node == nil {
		return nil
	}
	if handled, err := walkReadQuery(node, scope, visitor); handled {
		return err
	}

	switch n := node.(type) {
	case []any:
		for _, child := range n {
			if err := walkStatementObjects(child, scope, visitor); err != nil {
				return err
			}
		}
		return nil
	case map[string]any:
		switch {
		case statementMap(n, NodeInsert) != nil:
			return walkInsertObjects(statementMap(n, NodeInsert), scope, visitor)
		case statementMap(n, NodeCreateTable) != nil:
			return walkCreateTableObjects(statementMap(n, NodeCreateTable), scope, visitor)
		case statementMap(n, NodeCreateView) != nil:
			body := statementMap(n, NodeCreateView)
			bodyScope := scope
			bodyScope.storedView = true
			if err := walkExpression(body["query"], bodyScope, visitor); err != nil {
				return err
			}
			if err := walkExpression(body["options"], scope, visitor); err != nil {
				return err
			}
			// The column list and the inner table's storage properties are
			// R2 expression positions: no CTE binds there (unboundScope).
			if err := walkGenericExpression(body["columns"], unboundScope(), visitor); err != nil {
				return err
			}
			// A view's typed column list (`(a UInt8 DEFAULT …, INDEX …)`)
			// is create_view.schema, not columns: its DEFAULT / MATERIALIZED
			// / ALIAS / EPHEMERAL / TTL expressions are expression positions
			// exactly like a CREATE TABLE column list's (spec 2026-09-26 R2).
			// Its INDEX / PROJECTION / PRIMARY KEY items are opaque raw
			// nodes, governed through ViewColumnListRawTexts. Like the CREATE TABLE
			// column list, no CTE binds there (unboundScope).
			if err := walkGenericExpression(body["schema"], unboundScope(), visitor); err != nil {
				return err
			}
			return walkCreateProperties(body["table_properties"], unboundScope(), visitor)
		case statementMap(n, NodeAlterTable) != nil:
			// Structured ALTER actions (ADD COLUMN … DEFAULT, REPLACE PARTITION
			// … FROM, …) have no per-field model; walkGenericExpression hands
			// every read-bearing node to the ordinary walker (spec 2026-09-26
			// R2). Raw actions are opaque text, governed by OpaqueAlterTexts.
			body := statementMap(n, NodeAlterTable)
			if err := walkGenericExpression(body["actions"], unboundScope(), visitor); err != nil {
				return err
			}
			return walkGenericExpression(body["partition"], unboundScope(), visitor)
		case statementMap(n, NodeDelete) != nil:
			return walkDeleteObjects(statementMap(n, NodeDelete), unboundScope(), visitor)
		case statementMap(n, NodeUpdate) != nil:
			return walkUpdateObjects(statementMap(n, NodeUpdate), unboundScope(), visitor)
		case statementMap(n, NodeCopy) != nil:
			body := statementMap(n, NodeCopy)
			if err := walkExpression(body["this"], scope, visitor); err != nil {
				return err
			}
			if err := walkExpression(body["files"], scope, visitor); err != nil {
				return err
			}
			return walkExpression(body["params"], scope, visitor)
		case n[NodeRaw] != nil, n[NodeCommand] != nil, n[NodeDropTable] != nil,
			n[NodeDropView] != nil, n[NodeTruncate] != nil, n[NodeCreateDB] != nil,
			n[NodeDropDB] != nil:
			return nil
		default:
			return rejectUnknownReadCarrier(n, "statement")
		}
	default:
		return nil
	}
}

func statementMap(node map[string]any, kind string) map[string]any {
	body, _ := node[kind].(map[string]any)
	return body
}

func walkInsertObjects(body map[string]any, parent readSourceScope, visitor readSourceVisitor) error {
	scope, err := walkWithObjects(body["with"], parent, visitor)
	if err != nil {
		return err
	}
	if target, ok := body["function_target"].(map[string]any); ok {
		if function, ok := target["function"].(map[string]any); ok {
			if visitor.sourceFunction != nil {
				visitor.sourceFunction(functionName(function))
			}
			if detail, recognized := decodeNamespaceFunctionRefDetail(function); recognized &&
				detail.ref.Source == NamespaceRefTableFunction && visitor.namespace != nil {
				visitor.namespace(function, detail)
			}
			if err := walkExpression(function["args"], tableFunctionArgScope(function, scope), visitor); err != nil {
				return err
			}
			if err := rejectUnknownReadFields(function, fields("name", "args", "distinct",
				"trailing_comments", "use_bracket_syntax", "no_parens", "quoted",
				"span", "inferred_type"), "INSERT FUNCTION target"); err != nil {
				return err
			}
		} else if err := rejectUnknownReadCarrier(target, "INSERT FUNCTION target"); err != nil {
			return err
		}
	}
	// VALUES rows are an R2 expression position: no CTE binds there, not
	// even one the INSERT's own WITH declares (unboundScope).
	if err := walkExpression(body["values"], unboundScope(), visitor); err != nil {
		return err
	}
	for _, key := range []string{
		"query", "partition", "returning", "output", "on_conflict",
		"replace_where", "source", "partition_by", "settings", "hint",
	} {
		if err := walkExpression(body[key], scope, visitor); err != nil {
			return err
		}
	}
	return rejectUnknownReadFields(body, fields(
		"table", "columns", "values", "query", "overwrite", "partition", "directory",
		"returning", "output", "on_conflict", "leading_comments", "if_exists", "with",
		"ignore", "source_alias", "alias", "alias_explicit_as", "default_values",
		"by_name", "conflict_action", "is_replace", "hint", "replace_where", "source",
		"function_target", "partition_by", "settings",
	), "INSERT")
}

func walkCreateTableObjects(body map[string]any, scope readSourceScope, visitor readSourceVisitor) error {
	var err error
	scope, err = walkWithObjects(body["with_cte"], scope, visitor)
	if err != nil {
		return err
	}
	if err := walkCreateTableFunctionSource(body["clone_source"], scope, visitor); err != nil {
		return err
	}
	for _, key := range []string{"as_select", "clone_at_clause", "partition_of", "using_template"} {
		if err := walkExpression(body[key], scope, visitor); err != nil {
			return err
		}
	}
	// Column definitions (DEFAULT / MATERIALIZED / ALIAS / EPHEMERAL / TTL),
	// constraints (CHECK / ASSUME, INDEX … TYPE) and storage properties are
	// expression positions the walker sees like any other (spec 2026-09-26
	// R2), in an unbound scope: ClickHouse binds no CTE there.
	if err := walkGenericExpression(body["columns"], unboundScope(), visitor); err != nil {
		return err
	}
	if err := walkGenericExpression(body["constraints"], unboundScope(), visitor); err != nil {
		return err
	}
	if err := walkCreateProperties(body["properties"], unboundScope(), visitor); err != nil {
		return err
	}
	return walkCreateProperties(body["post_table_properties"], unboundScope(), visitor)
}

// Polyglot stores CREATE TABLE target AS table_function(...) in the otherwise
// table-shaped clone_source slot. Only the exact identifier_func.function path
// has source semantics; ordinary scalar functions and plain clone tables do not.
// This is a namespace projection (like INSERT FUNCTION), not an embedded SELECT
// read-source event: the write preflight must reject the SI namespace before its
// generic AsTableFunction rejection erases that metadata.
func walkCreateTableFunctionSource(node any, scope readSourceScope, visitor readSourceVisitor) error {
	cloneSource, ok := node.(map[string]any)
	if !ok {
		return nil
	}
	identifierFunc, ok := cloneSource["identifier_func"].(map[string]any)
	if !ok {
		return nil
	}
	function, ok := identifierFunc["function"].(map[string]any)
	if !ok {
		return rejectUnknownReadCarrier(identifierFunc, "CREATE AS table function")
	}
	if visitor.sourceFunction != nil {
		visitor.sourceFunction(functionName(function))
	}
	if detail, recognized := decodeNamespaceFunctionRefDetail(function); recognized &&
		detail.ref.Source == NamespaceRefTableFunction && visitor.namespace != nil {
		visitor.namespace(function, detail)
	}
	return walkExpression(function["args"], tableFunctionArgScope(function, scope), visitor)
}

// CREATE adapters are deliberately the only place where engine and dictionary
// namespace carriers are decoded. A scalar lookalike never reaches this path.
func walkCreateProperties(node any, scope readSourceScope, visitor readSourceVisitor) error {
	switch n := node.(type) {
	case nil:
		return nil
	case []any:
		for _, child := range n {
			if err := walkCreateProperties(child, scope, visitor); err != nil {
				return err
			}
		}
		return nil
	case map[string]any:
		if property, ok := n["engine_property"].(map[string]any); ok {
			if ref, ok := decodeTableEngineNamespaceRef(property); ok && visitor.namespace != nil {
				visitor.namespace(property, namespaceRefDetail{ref: ref})
			}
			if err := rejectUnknownReadFields(n, fields("engine_property"), "CREATE engine property"); err != nil {
				return err
			}
			// The engine's arguments are an expression position like
			// PARTITION BY (spec 2026-09-26 §5, amendment 2026-10-01):
			// ClickHouse evaluates them — 25.8 runs a subquery in a deprecated
			// *MergeTree signature at CREATE time, and 26.2 still accepts an
			// IN-table key — so every collector must see a read there. The
			// whole property is walked, not only the argument list, so an
			// engine shape the decoder does not know is still seen; the
			// engine name is an identifier and reads nothing.
			return walkGenericExpression(property, scope, visitor)
		}
		if property, ok := n["dict_property"].(map[string]any); ok {
			if ref, ok := decodeDictionarySourceNamespaceRef(property); ok && visitor.namespace != nil {
				visitor.namespace(property, namespaceRefDetail{ref: ref})
			}
			return rejectUnknownReadFields(n, fields("dict_property"), "CREATE dictionary property")
		}
		// Every other storage property (PARTITION BY, ORDER BY, PRIMARY KEY,
		// SAMPLE BY, TTL, SETTINGS, …) is an expression position.
		return walkGenericExpression(n, scope, visitor)
	default:
		return nil
	}
}

func walkDeleteObjects(body map[string]any, parent readSourceScope, visitor readSourceVisitor) error {
	scope, err := walkWithObjects(body["with"], parent, visitor)
	if err != nil {
		return err
	}
	if err := walkTableSource(body["using"], scope, visitor); err != nil {
		return err
	}
	if err := walkJoinObjects(body["joins"], scope, visitor); err != nil {
		return err
	}
	for _, key := range []string{"where_clause", "output", "limit", "order_by", "returning", "hint"} {
		if err := walkExpression(body[key], scope, visitor); err != nil {
			return err
		}
	}
	return nil
}

func walkUpdateObjects(body map[string]any, parent readSourceScope, visitor readSourceVisitor) error {
	scope, err := walkWithObjects(body["with"], parent, visitor)
	if err != nil {
		return err
	}
	fromFirst, _ := body["from_before_set"].(bool)
	walkSet := func() error { return walkExpression(body["set"], scope, visitor) }
	walkFrom := func() error {
		if err := walkTableSource(body["from_clause"], scope, visitor); err != nil {
			return err
		}
		return walkJoinObjects(body["from_joins"], scope, visitor)
	}
	if fromFirst {
		if err := walkFrom(); err != nil {
			return err
		}
		if err := walkSet(); err != nil {
			return err
		}
	} else {
		if err := walkSet(); err != nil {
			return err
		}
		if err := walkFrom(); err != nil {
			return err
		}
	}
	for _, key := range []string{"where_clause", "returning", "output", "limit", "order_by", "hint"} {
		if err := walkExpression(body[key], scope, visitor); err != nil {
			return err
		}
	}
	return nil
}

// IsReadQuery reports whether ast is a SELECT or a set operation, in any
// number of parentheses.
func IsReadQuery(ast AST) bool {
	var node any
	return json.Unmarshal(ast, &node) == nil && cteBodyIsReadQuery(node)
}

// transparentReadQueryBody unwraps only grammar-transparent query wrappers.
// It is shared by query traversal and CTE role classification.
func transparentReadQueryBody(node any) (inner any, wrapper map[string]any, kind string, ok bool) {
	m, ok := node.(map[string]any)
	if !ok {
		return nil, nil, "", false
	}
	if subquery, ok := m["subquery"].(map[string]any); ok {
		if opaque, _ := subquery[opaqueDerivedTableKey].(bool); opaque {
			return nil, subquery, "subquery", true
		}
		return subquery["this"], subquery, "subquery", true
	}
	if paren, ok := m["paren"].(map[string]any); ok {
		return paren["this"], paren, "paren", true
	}
	return nil, nil, "", false
}

// walkReadQuery handles SELECT/set roots and transparent parenthesized/subquery
// wrappers. The bool reports whether node was a read-query carrier.
func walkReadQuery(node any, parent readSourceScope, visitor readSourceVisitor) (bool, error) {
	m, ok := node.(map[string]any)
	if !ok {
		return false, nil
	}
	// A nested query never sees the enclosing SELECT's projection aliases.
	parent.projection = nil
	// A view body handed to the SELECT pipeline on its own carries the
	// stored-view marker on its root read-query node (select, set operation,
	// or subquery / parenthesis wrapper); from here the scope carries it to
	// every node below, set operations included.
	if storedViewRootMarked(m) {
		parent.storedView = true
	}
	if selectNode, ok := m[NodeSelect].(map[string]any); ok {
		return true, walkSelectObjects(selectNode, parent, visitor)
	}
	for _, kind := range []string{NodeUnion, NodeIntersect, NodeExcept} {
		if setNode, ok := m[kind].(map[string]any); ok {
			return true, walkSetObjects(setNode, parent, visitor)
		}
	}
	inner, wrapper, kind, transparent := transparentReadQueryBody(m)
	if !transparent {
		return false, nil
	}
	if kind == "subquery" {
		if opaque, _ := wrapper[opaqueDerivedTableKey].(bool); opaque {
			return true, nil
		}
	}
	handled, err := walkReadQuery(inner, parent, visitor)
	if err != nil {
		return true, err
	}
	if !handled {
		return false, nil
	}
	if kind == "subquery" {
		for _, key := range []string{"order_by", "limit", "offset", "distribute_by", "sort_by", "cluster_by"} {
			if err := walkExpression(wrapper[key], parent, visitor); err != nil {
				return true, err
			}
		}
		return true, rejectUnknownReadFields(wrapper, fields(
			"this", "alias", "column_aliases", "alias_explicit_as", "alias_keyword",
			"order_by", "limit", "offset", "distribute_by", "sort_by", "cluster_by",
			"lateral", "pattern", "quoted", opaqueDerivedTableKey,
		), "subquery")
	}
	return true, rejectUnknownReadFields(wrapper, fields("this", "trailing_comments"), "parenthesized query")
}

func walkSelectObjects(selectNode map[string]any, parent readSourceScope, visitor readSourceVisitor) error {
	// ClickHouse builds a SELECT's alias map from all of its clauses before it
	// resolves names in its WITH, so the SELECT's shadows already apply there
	// (`WITH (x IN c) AS e SELECT other_phys.secret AS c, e …`).
	var shadows map[string]bool
	if !parent.unbound {
		_, shadows = selectAliasSets(selectNode, parent.storedView)
	}
	scope, err := walkWithObjectsShadowed(selectNode["with"], withoutBindings(parent, shadows), visitor, shadows)
	if err != nil {
		return err
	}
	scope = selectAliasScope(selectNode, scope)

	if err := walkProjectionExpressions(selectNode["expressions"], scope, visitor); err != nil {
		return err
	}
	// A projection alias binds no IN operand in a FROM / JOIN source or a
	// JOIN condition: an operand there is a table like any other, which
	// fails safe (see readSourceScope.projection).
	sourceScope := scope
	sourceScope.projection = nil
	if err := walkTableSource(selectNode["from"], sourceScope, visitor); err != nil {
		return err
	}
	if err := walkJoinObjects(selectNode["joins"], sourceScope, visitor); err != nil {
		return err
	}
	if err := walkExpression(selectNode["lateral_views"], scope, visitor); err != nil {
		return err
	}
	if err := walkExpression(selectNode["prewhere"], scope, visitor); err != nil {
		return err
	}
	if err := walkExpression(selectNode["where_clause"], scope, visitor); err != nil {
		return err
	}
	if err := walkExpression(selectNode["group_by"], scope, visitor); err != nil {
		return err
	}
	if err := walkExpression(selectNode["having"], scope, visitor); err != nil {
		return err
	}

	qualifyAfterWindow, _ := selectNode["qualify_after_window"].(bool)
	if qualifyAfterWindow {
		if err := walkNamedWindows(selectNode["windows"], scope, visitor); err != nil {
			return err
		}
		if err := walkExpression(selectNode["qualify"], scope, visitor); err != nil {
			return err
		}
	} else {
		if err := walkExpression(selectNode["qualify"], scope, visitor); err != nil {
			return err
		}
		if err := walkNamedWindows(selectNode["windows"], scope, visitor); err != nil {
			return err
		}
	}

	for _, key := range []string{
		"order_by", "distribute_by", "cluster_by", "sort_by", "limit_by",
		"limit", "offset", "fetch", "distinct_on", "top", "sample", "settings",
		"format", "hint", "connect", "into", "locks", "for_xml", "for_json", "exclude",
	} {
		if err := walkExpression(selectNode[key], scope, visitor); err != nil {
			return err
		}
	}
	return rejectUnknownReadFields(selectNode, fields(
		"expressions", "from", "joins", "lateral_views", "prewhere", "where_clause",
		"group_by", "having", "qualify", "order_by", "distribute_by", "cluster_by",
		"sort_by", "limit", "offset", "limit_by", "fetch", "distinct", "distinct_on",
		"top", "with", "sample", "settings", "format", "windows", "hint", "connect",
		"into", "locks", "for_xml", "for_json", "leading_comments",
		"post_select_comments", "kind", "operation_modifiers",
		"qualify_after_window", "option", "exclude",
	), "SELECT")
}

func walkSetObjects(setNode map[string]any, parent readSourceScope, visitor readSourceVisitor) error {
	// Polyglot attaches a leading WITH to the set node; ClickHouse attaches
	// it to the first arm. Every arm's shadows apply to it (fail-safe: an
	// operand they shadow is a table).
	var shadows map[string]bool
	if setNode["with"] != nil && !parent.unbound {
		shadows = map[string]bool{}
		collectSetArmShadows(setNode, parent.storedView, shadows)
	}
	scope, err := walkWithObjectsShadowed(setNode["with"], withoutBindings(parent, shadows), visitor, shadows)
	if err != nil {
		return err
	}
	if err := walkExpression(setNode["left"], scope, visitor); err != nil {
		return err
	}
	if err := walkExpression(setNode["right"], scope, visitor); err != nil {
		return err
	}
	for _, key := range []string{
		"order_by", "limit", "offset", "distribute_by", "sort_by", "cluster_by", "on_columns",
	} {
		if err := walkExpression(setNode[key], scope, visitor); err != nil {
			return err
		}
	}
	return rejectUnknownReadFields(setNode, fields(
		"left", "right", "all", "distinct", "with", "order_by", "limit", "offset",
		"distribute_by", "sort_by", "cluster_by", "by_name", "side", "kind",
		"corresponding", "strict", "on_columns",
	), "set operation")
}

func walkWithObjects(withNode any, parent readSourceScope, visitor readSourceVisitor) (readSourceScope, error) {
	return walkWithObjectsShadowed(withNode, parent, visitor, nil)
}

// walkWithObjectsShadowed walks a WITH clause. A name in shadows (the
// enclosing SELECT's aliases that bind nothing), or aliased by an `expr AS
// name` nested in any of this WITH's expression values, binds nothing here and
// is removed from every enclosing binding before any value is walked: in
// `WITH 1 AS c, identity(other_phys.secret AS c) AS d, (x IN c) AS e`
// ClickHouse resolves c through the nested alias.
func walkWithObjectsShadowed(withNode any, parent readSourceScope, visitor readSourceVisitor, shadows map[string]bool) (readSourceScope, error) {
	if wrapped, ok := withNode.(map[string]any); ok {
		if body, exists := wrapped["with"].(map[string]any); exists {
			withNode = body
		}
	}
	parent.projection = nil
	with, _ := withNode.(map[string]any)
	ctes, _ := with["ctes"].([]any)
	if len(ctes) == 0 {
		return parent, walkExpression(with["search"], parent, visitor)
	}
	scope := readSourceScope{
		ctes:       cloneReadSourceNames(parent.ctes, len(ctes)),
		aliases:    cloneReadSourceNames(parent.aliases, len(ctes)),
		storedView: parent.storedView,
		unbound:    parent.unbound,
	}
	shadowed := cloneReadSourceNames(shadows, 0)
	if !scope.unbound {
		for _, raw := range ctes {
			cte, _ := raw.(map[string]any)
			collectExpressionAliases(cte["this"], shadowed)
		}
	}
	for name := range shadowed {
		delete(scope.aliases, name)
		delete(scope.ctes, name)
	}
	declare := func(cte map[string]any) {
		declareCTEBinding(scope, cte)
		if name := concreteIdentifierName(cte["alias"]); shadowed[name] {
			delete(scope.aliases, name)
			delete(scope.ctes, name)
		}
	}
	recursive, _ := with["recursive"].(bool)
	if recursive {
		for _, raw := range ctes {
			cte, _ := raw.(map[string]any)
			declare(cte)
		}
	}
	for _, raw := range ctes {
		cte, _ := raw.(map[string]any)
		if err := walkExpression(cte["this"], scope, visitor); err != nil {
			return scope, err
		}
		if !recursive {
			declare(cte)
		}
		if err := rejectUnknownReadFields(cte, fields(
			"alias", "this", "columns", "materialized", "key_expressions",
			"alias_first", "comments",
		), "CTE"); err != nil {
			return scope, err
		}
	}
	if err := walkExpression(with["search"], scope, visitor); err != nil {
		return scope, err
	}
	return scope, rejectUnknownReadFields(with, fields(
		"ctes", "recursive", "leading_comments", "search",
	), "WITH")
}

func declareCTEBinding(scope readSourceScope, cte map[string]any) {
	name := concreteIdentifierName(cte["alias"])
	if name == "" || scope.unbound {
		// Neither a CTE nor a WITH expression alias binds in an R2
		// expression position: ClickHouse has already qualified the name
		// with the current database there.
		return
	}
	aliasFirst, _ := cte["alias_first"].(bool)
	if aliasFirst && cteBodyIsReadQuery(cte["this"]) {
		scope.ctes[name] = true
		return
	}
	binds := withValueIsNotTableReference(cte["this"])
	if scope.storedView {
		binds = withValueIsStoredViewLiteral(cte["this"])
	}
	if binds {
		scope.aliases[name] = true
		return
	}
	// An identifier value (or a chain through another alias) binds nothing,
	// and it shadows any enclosing binding of the same name.
	delete(scope.aliases, name)
	delete(scope.ctes, name)
}

// withValueIsNotTableReference reports whether a WITH expression alias's value
// is provably not a table reference, so that the alias binds an IN operand of
// its name as an expression. Measured on ClickHouse 26.2 with both analyzers:
// a literal, a tuple or array of literals, a parenthesised function call and a
// scalar subquery bind as expressions at every depth (a no-parens keyword such
// as `NOW` or `CURRENT_DATE`, which Polyglot parses as a function call, is an
// identifier to ClickHouse); an identifier value (bare,
// quoted, parenthesised, qualified or unresolvable), including another alias,
// makes ClickHouse read a table in the IN position (the table the identifier
// names, or the table named after the alias). Anything else is treated as an
// identifier: the operand is then rewritten as a table, which fails safe.
func withValueIsNotTableReference(node any) bool {
	for {
		m, ok := node.(map[string]any)
		if !ok || len(m) != 1 {
			return false
		}
		paren, ok := m["paren"].(map[string]any)
		if !ok {
			break
		}
		node = paren["this"]
	}
	m := node.(map[string]any)
	if cteBodyIsReadQuery(m) {
		return true
	}
	if lexedNumberColumn(m) {
		return true
	}
	if neg, ok := m["neg"].(map[string]any); ok {
		if inner, _ := neg["this"].(map[string]any); lexedNumberColumn(inner) {
			return true
		}
	}
	// A parenthesised call only: a no-parens keyword (`NOW`, `CURRENT_DATE`)
	// is an identifier to ClickHouse, which reads a table through it.
	for _, kind := range []string{"function", "aggregate_function"} {
		if fn, ok := m[kind].(map[string]any); ok {
			noParens, _ := fn["no_parens"].(bool)
			return !noParens
		}
	}
	return !containsNameReference(m)
}

// withValueIsStoredViewLiteral reports whether a WITH alias's value binds an
// IN operand inside a stored view body. Measured on ClickHouse 26.2 and 25.8,
// both analyzers: only a value the ClickHouse parser folds into one literal
// binds there — a number (negated or not), a string, NULL or a boolean,
// optionally parenthesised, or a flat tuple / bracket array of those. A
// function call, cast, operator, scalar subquery, `tuple(…)` / `array(…)`, a
// parenthesised or nested tuple and an array of tuples make ClickHouse read
// the table named after the alias.
func withValueIsStoredViewLiteral(node any) bool {
	m, ok := node.(map[string]any)
	if !ok || len(m) != 1 {
		return false
	}
	if storedViewScalarLiteral(unwrapParenNodes(m)) {
		return true
	}
	if tuple, ok := m["tuple"].(map[string]any); ok {
		return allStoredViewScalarLiterals(tuple["expressions"])
	}
	if array, ok := m["array_func"].(map[string]any); ok {
		if bracket, _ := array["bracket_notation"].(bool); bracket {
			return allStoredViewScalarLiterals(array["expressions"])
		}
	}
	return false
}

func unwrapParenNodes(m map[string]any) map[string]any {
	for len(m) == 1 {
		paren, ok := m["paren"].(map[string]any)
		if !ok {
			break
		}
		inner, ok := paren["this"].(map[string]any)
		if !ok {
			return nil
		}
		m = inner
	}
	return m
}

func allStoredViewScalarLiterals(node any) bool {
	items, ok := node.([]any)
	if !ok || len(items) == 0 {
		return false
	}
	for _, item := range items {
		m, _ := item.(map[string]any)
		if !storedViewScalarLiteral(m) {
			return false
		}
	}
	return true
}

// storedViewScalarLiteral: a number (decimal, hex `0x…`, binary `0b…`,
// inf / nan) or string (quoted, `x'…'`, heredoc) literal, NULL, a boolean, or
// a negated number, with no parentheses of its own. Measured on ClickHouse
// 26.2 and 25.8, both analyzers: each binds in a stored view body. Known
// Polyglot divergences (review round 6, N10; not "measured to bind", they
// only turn a name or a syntax error into a constant, so no table is read):
// `0x_10` is a ClickHouse identifier that Polyglot types `hex_number` and
// regenerates as `0x10`; `$é$x$é$`, and `x'41'` immediately followed by
// `'42'`, are ClickHouse syntax errors Polyglot regenerates as `'x'` and
// `x'41'42'`.
func storedViewScalarLiteral(m map[string]any) bool {
	if len(m) != 1 {
		return false
	}
	if lit, ok := m["literal"].(map[string]any); ok {
		switch lit["literal_type"] {
		case "number", "hex_number", "string", "hex_string", "dollar_string":
			return true
		}
		return false
	}
	if _, ok := m["null"]; ok {
		return true
	}
	if _, ok := m["boolean"]; ok {
		return true
	}
	if lexedNumberColumn(m) {
		return true
	}
	if neg, ok := m["neg"].(map[string]any); ok {
		inner, _ := neg["this"].(map[string]any)
		if len(inner) != 1 {
			return false
		}
		if lit, ok := inner["literal"].(map[string]any); ok {
			return lit["literal_type"] == "number" || lit["literal_type"] == "hex_number"
		}
		return lexedNumberColumn(inner)
	}
	return false
}

// lexedNumberColumn reports whether m is a `column` node Polyglot produced
// for a word the ClickHouse lexer reads as a number literal: an unquoted,
// unqualified `inf` / `nan` (any case) or `0b…` binary literal. Measured on
// ClickHouse 26.2 and 25.8, both analyzers: `WITH inf AS s … a IN s` binds the
// value, in a plain SELECT and in a stored view body. A quoted `inf` stays an
// identifier.
func lexedNumberColumn(m map[string]any) bool {
	col, ok := m["column"].(map[string]any)
	if !ok || len(m) != 1 || col["table"] != nil {
		return false
	}
	name, _ := col["name"].(map[string]any)
	if quoted, _ := name["quoted"].(bool); quoted {
		return false
	}
	word, _ := name["name"].(string)
	switch strings.ToLower(word) {
	case "inf", "nan":
		return true
	}
	if len(word) > 2 && strings.HasPrefix(word, "0b") {
		for _, r := range word[2:] {
			if r != '0' && r != '1' {
				return false
			}
		}
		return true
	}
	return false
}

// nameReferenceKeys are the AST node kinds that can carry a name ClickHouse
// might resolve to a table (or a nested query that can).
var nameReferenceKeys = map[string]bool{
	"column": true, "identifier": true, "dot": true, "parameter": true,
	"star": true, "lambda": true, "table": true, "subquery": true,
	NodeSelect: true, NodeUnion: true, NodeIntersect: true, NodeExcept: true,
}

// containsNameReference reports whether node has any name-bearing node, so
// that a value without one (literals and operators over them) is a constant.
func containsNameReference(node any) bool {
	switch n := node.(type) {
	case map[string]any:
		for key, child := range n {
			if nameReferenceKeys[key] || containsNameReference(child) {
				return true
			}
			// A no-parens function node is a bare keyword, i.e. a name.
			if key == "function" || key == "aggregate_function" {
				if fn, ok := child.(map[string]any); ok {
					if noParens, _ := fn["no_parens"].(bool); noParens {
						return true
					}
				}
			}
		}
	case []any:
		for _, child := range n {
			if containsNameReference(child) {
				return true
			}
		}
	}
	return false
}

func cteBodyIsReadQuery(node any) bool {
	for {
		m, ok := node.(map[string]any)
		if !ok {
			return false
		}
		if _, ok := m[NodeSelect]; ok {
			return true
		}
		for _, kind := range []string{NodeUnion, NodeIntersect, NodeExcept} {
			if _, ok := m[kind]; ok {
				return true
			}
		}
		inner, wrapper, kind, transparent := transparentReadQueryBody(node)
		if !transparent {
			return false
		}
		if kind == "subquery" {
			if opaque, _ := wrapper[opaqueDerivedTableKey].(bool); opaque {
				return false
			}
		}
		node = inner
	}
}

func cloneReadSourceNames(names map[string]bool, extra int) map[string]bool {
	cloned := make(map[string]bool, len(names)+extra)
	for name := range names {
		cloned[name] = true
	}
	return cloned
}

func isScopedCurrentDatabaseRef(ref NamespaceRef, scope readSourceScope) bool {
	if !ref.UsesCurrentDatabase || ref.Target.DB != "" || ref.Target.Table == "" {
		return false
	}
	name := ref.Target.Table
	return scope.ctes[name] || scope.aliases[name] || scope.projection[name]
}

// selectAliasScope gives a SELECT its own projection aliases. Its table-source
// aliases are deliberately not bindings (see readSourceScope).
func selectAliasScope(selectNode map[string]any, parent readSourceScope) readSourceScope {
	if parent.unbound {
		// Neither a projection alias nor a table-source alias binds an IN
		// operand in an R2 expression position: in a lightweight DELETE or
		// UPDATE, `(SELECT v FROM (…) AS x WHERE v IN x)` reads the table x
		// under both analyzers (see readSourceScope.unbound).
		return parent
	}
	projection := make(map[string]bool)
	binds, shadows := selectAliasSets(selectNode, parent.storedView)
	for name := range binds {
		projection[name] = true
	}
	// A shadow binds nothing and removes every enclosing binding of its
	// name, like an identifier-valued WITH alias (declareCTEBinding).
	parent = withoutBindings(parent, shadows)
	parent.projection = projection
	return parent
}

// selectAliasSets splits a SELECT's aliases into the projection aliases that
// bind an IN operand as an expression and the shadows that bind nothing:
//   - an identifier-valued projection alias (collectProjectionAliases);
//   - an `expr AS c` nested anywhere in the SELECT's clauses (a call
//     argument, an array element, WHERE, a WITH value, a JOIN condition),
//     which is in the same alias scope, so `WITH 1 AS c SELECT
//     identity(other_phys.secret AS c) … WHERE x IN c` reads a table through
//     c and the operand is rewritten as one (fail-safe);
//   - in a stored view body, every projection alias: none binds an IN
//     operand there, and ClickHouse reads the table named after it.
func selectAliasSets(selectNode map[string]any, storedView bool) (binds, shadows map[string]bool) {
	binds, shadows = collectProjectionAliases(selectNode["expressions"])
	collectNestedAliases(selectNode, shadows)
	for name := range binds {
		if storedView {
			shadows[name] = true
		}
		if shadows[name] {
			delete(binds, name)
		}
	}
	return binds, shadows
}

// collectSetArmShadows adds every arm's selectAliasSets shadows under a set
// operation.
func collectSetArmShadows(node any, storedView bool, out map[string]bool) {
	m, ok := node.(map[string]any)
	if !ok {
		return
	}
	if selectNode, ok := m[NodeSelect].(map[string]any); ok {
		_, shadows := selectAliasSets(selectNode, storedView)
		for name := range shadows {
			out[name] = true
		}
		return
	}
	for _, key := range []string{NodeUnion, NodeIntersect, NodeExcept} {
		if setNode, ok := m[key].(map[string]any); ok {
			collectSetArmShadows(setNode, storedView, out)
			return
		}
	}
	for _, key := range []string{"left", "right", "this"} {
		collectSetArmShadows(m[key], storedView, out)
	}
	for _, key := range []string{"subquery", "paren"} {
		collectSetArmShadows(m[key], storedView, out)
	}
}

// withoutBindings returns scope with names removed from its WITH aliases and
// CTEs (cloned, so the caller's maps are untouched).
func withoutBindings(scope readSourceScope, names map[string]bool) readSourceScope {
	if len(names) == 0 {
		return scope
	}
	scope.aliases = cloneReadSourceNames(scope.aliases, 0)
	scope.ctes = cloneReadSourceNames(scope.ctes, 0)
	for name := range names {
		delete(scope.aliases, name)
		delete(scope.ctes, name)
	}
	return scope
}

// collectProjectionAliases splits a SELECT list's aliases. One whose value is
// provably not a table reference (withValueIsNotTableReference) binds an IN
// operand of its name as an expression. Any other (an identifier, quoted or
// qualified, or a chain through another alias) binds nothing: ClickHouse
// resolves `a IN c` through `x.secret AS c` to the table x.secret names, so
// treating it as a binding forwarded the operand unrewritten into another
// tenant's, a protected or an SI physical table (F-dc1c854895, X-f1aeaa35be).
// A name aliased both ways is a shadow only.
func collectProjectionAliases(node any) (binds, shadows map[string]bool) {
	binds, shadows = map[string]bool{}, map[string]bool{}
	expressions, _ := node.([]any)
	for _, raw := range expressions {
		expression, _ := raw.(map[string]any)
		alias, _ := expression["alias"].(map[string]any)
		name := concreteIdentifierName(alias["alias"])
		if name == "" {
			continue
		}
		if withValueIsNotTableReference(alias["this"]) {
			binds[name] = true
		} else {
			shadows[name] = true
		}
	}
	for name := range shadows {
		delete(binds, name)
	}
	return binds, shadows
}

// collectNestedAliases records the name of every expression alias (`expr AS
// name`) inside node except a top-level projection alias of the SELECT list
// itself, without entering a nested query (whose aliases are its own).
func collectNestedAliases(node any, out map[string]bool) {
	selectNode, ok := node.(map[string]any)
	if !ok {
		return
	}
	for key, child := range selectNode {
		if key != "expressions" {
			collectExpressionAliases(child, out)
			continue
		}
		expressions, _ := child.([]any)
		for _, raw := range expressions {
			expression, _ := raw.(map[string]any)
			if alias, ok := expression["alias"].(map[string]any); ok && len(expression) == 1 {
				collectExpressionAliases(alias["this"], out)
				continue
			}
			collectExpressionAliases(raw, out)
		}
	}
}

func collectExpressionAliases(node any, out map[string]bool) {
	switch n := node.(type) {
	case []any:
		for _, child := range n {
			collectExpressionAliases(child, out)
		}
	case map[string]any:
		for _, key := range []string{NodeSelect, NodeUnion, NodeIntersect, NodeExcept, "subquery"} {
			if _, ok := n[key].(map[string]any); ok {
				return
			}
		}
		if alias, ok := n["alias"].(map[string]any); ok {
			if _, expression := alias["this"]; expression {
				if name := concreteIdentifierName(alias["alias"]); name != "" {
					out[name] = true
				}
			}
		}
		for _, child := range n {
			collectExpressionAliases(child, out)
		}
	}
}

// walkProjectionExpressions walks a SELECT list. A projection alias does not
// bind inside its own defining expression: `(a IN c) AS c` reads the table
// c there, which fails safe.
func walkProjectionExpressions(node any, scope readSourceScope, visitor readSourceVisitor) error {
	expressions, ok := node.([]any)
	if !ok || len(scope.projection) == 0 {
		return walkExpression(node, scope, visitor)
	}
	for _, raw := range expressions {
		own := scope
		expression, _ := raw.(map[string]any)
		alias, _ := expression["alias"].(map[string]any)
		if name := concreteIdentifierName(alias["alias"]); name != "" && scope.projection[name] {
			own.projection = cloneReadSourceNames(scope.projection, 0)
			delete(own.projection, name)
		}
		if err := walkExpression(raw, own, visitor); err != nil {
			return err
		}
	}
	return nil
}

// walkTableSource is the only source-role entry point. It may emit recognized
// table functions; walkExpression never does.
func walkTableSource(node any, scope readSourceScope, visitor readSourceVisitor) error {
	switch n := node.(type) {
	case nil:
		return nil
	case []any:
		for _, child := range n {
			if err := walkTableSource(child, scope, visitor); err != nil {
				return err
			}
		}
		return nil
	case map[string]any:
		if opaqueSubquery(n) {
			return nil
		}
		if handled, err := walkReadQuery(n, scope, visitor); handled {
			return err
		}
		if from, ok := n["from"].(map[string]any); ok {
			return walkTableSource(from["expressions"], scope, visitor)
		}
		if expressions, ok := n["expressions"].([]any); ok {
			return walkTableSource(expressions, scope, visitor)
		}
		if table, ok := n["table"].(map[string]any); ok {
			emitTableSource(n, table, scope, visitor)
			return nil
		}
		if isTableRefPayload(n) {
			emitTableSource(n, n, scope, visitor)
			return nil
		}
		if function, ok := n["function"].(map[string]any); ok {
			if visitor.sourceFunction != nil {
				visitor.sourceFunction(functionName(function))
			}
			if detail, recognized := decodeNamespaceFunctionRefDetail(function); recognized &&
				detail.ref.Source == NamespaceRefTableFunction {
				if visitor.namespace != nil {
					visitor.namespace(function, detail)
				}
				if visitor.function != nil {
					visitor.function(function, detail)
				}
			}
			return walkExpression(function["args"], tableFunctionArgScope(function, scope), visitor)
		}
		if alias, ok := n["alias"].(map[string]any); ok {
			return walkTableSource(alias["this"], scope, visitor)
		}
		if paren, ok := n["paren"].(map[string]any); ok {
			if handled, err := walkReadQuery(paren["this"], scope, visitor); handled {
				return err
			}
			return walkTableSource(paren["this"], scope, visitor)
		}
		if joined, ok := n["joined_table"].(map[string]any); ok {
			if err := walkTableSource(joined["left"], scope, visitor); err != nil {
				return err
			}
			if err := walkJoinObjects(joined["joins"], scope, visitor); err != nil {
				return err
			}
			return walkExpression(joined["lateral_views"], scope, visitor)
		}
		for _, kind := range []string{"pivot", "pivot_alias", "unpivot"} {
			if body, ok := n[kind].(map[string]any); ok {
				if err := walkTableSource(body["this"], scope, visitor); err != nil {
					return err
				}
				return walkExpression(body["expressions"], scope, visitor)
			}
		}
		if rows, ok := n["rows_from"].(map[string]any); ok {
			return walkTableSource(rows["expressions"], scope, visitor)
		}
		return rejectUnknownReadCarrier(n, "table source")
	default:
		return nil
	}
}

// QueryBodiedTableFunction reports whether a table function's argument is an
// independent query: view(SELECT …), viewIfPermitted(SELECT … ELSE …) and
// viewExplain(…, (SELECT …)), matched case-insensitively as ClickHouse
// resolves table-function names. ClickHouse 26.2 (analyzer on, the default)
// resolves such a body as its own query: a CTE declared outside it never
// binds a name inside it, at any depth, so `WITH t AS (…) SELECT * FROM
// view(SELECT * FROM t)` reads the table t of the current database. An
// ordinary subquery and a scalar argument of any other table function
// (`numbers((SELECT count() FROM t))`) do see the outer CTE. Measured
// 2026-09-30.
func QueryBodiedTableFunction(name string) bool {
	switch strings.ToLower(name) {
	case "view", "viewifpermitted", "viewexplain":
		return true
	}
	return false
}

// tableFunctionArgScope is the scope a source-role table function's arguments
// are walked in: the enclosing scope for an ordinary table function, and an
// empty one for a query-bodied one, so an outer CTE or alias can never hide a
// table inside its body. A table the body names is then rewritten, reported
// and storage-integrity checked like any other; where ClickHouse would in fact
// bind the outer CTE (a CREATE VIEW / MATERIALIZED VIEW body, the legacy
// analyzer) the rewrite is fail-safe: it reaches only the caller's own
// governed table.
//
// The empty scope keeps storedView: a view() body inside a stored view body is
// stored with it, and ClickHouse 26.2 / 25.8 apply the stored-view binding
// rule there (a function-valued WITH alias reads the table named after it).
func tableFunctionArgScope(function map[string]any, scope readSourceScope) readSourceScope {
	if QueryBodiedTableFunction(nameOf(function)) {
		return readSourceScope{storedView: scope.storedView}
	}
	return scope
}

func isTableRefPayload(node map[string]any) bool {
	name, ok := node["name"].(map[string]any)
	return ok && identName(name) != ""
}

func emitTableSource(expr, table map[string]any, scope readSourceScope, visitor readSourceVisitor) {
	if unresolvedIdentifierNode(table["name"]) ||
		(table["schema"] != nil && unresolvedIdentifierNode(table["schema"])) {
		if visitor.parameter != nil {
			visitor.parameter(table)
		}
		return
	}
	target := decodeTableTarget(table)
	if target.Table == "" || (target.DB == "" && scope.ctes[target.Table]) {
		return
	}
	if visitor.table != nil {
		visitor.table(expr, table, target)
	}
}

func walkJoinObjects(node any, scope readSourceScope, visitor readSourceVisitor) error {
	switch n := node.(type) {
	case nil:
		return nil
	case []any:
		for _, child := range n {
			if err := walkJoinObjects(child, scope, visitor); err != nil {
				return err
			}
		}
		return nil
	case map[string]any:
		if join, ok := n["join"].(map[string]any); ok {
			n = join
		}
		if err := walkTableSource(n["this"], scope, visitor); err != nil {
			return err
		}
		for _, key := range []string{"on", "using", "pivots", "sample"} {
			if err := walkExpression(n[key], scope, visitor); err != nil {
				return err
			}
		}
		return rejectUnknownReadFields(n, fields(
			"this", "on", "using", "kind", "pivots", "sample",
		), "JOIN")
	default:
		return nil
	}
}

// walkExpression traverses scalar grammar roles and embedded read-query roots.
// Generic scalar functions recurse their arguments only; recognized table
// functions are intentionally not emitted here.
func walkExpression(node any, scope readSourceScope, visitor readSourceVisitor) error {
	switch n := node.(type) {
	case nil:
		return nil
	case []any:
		for _, child := range n {
			if err := walkExpression(child, scope, visitor); err != nil {
				return err
			}
		}
		return nil
	case map[string]any:
		if opaqueSubquery(n) {
			return nil
		}
		if handled, err := walkReadQuery(n, scope, visitor); handled {
			return err
		}
		if _, ordered := n["with_fill"]; ordered || n["desc"] != nil || n["nulls_first"] != nil {
			return walkOrderedExpression(n, scope, visitor)
		}
		if handled, err := walkExpressionStruct(n, scope, visitor); handled {
			return err
		}
		kind := expressionNodeKind(n)
		if kind == "" {
			return rejectUnknownReadCarrier(n, "expression carrier")
		}
		body, _ := n[kind].(map[string]any)
		switch kind {
		case "in":
			return walkInExpression(body, scope, visitor)
		case "function":
			return walkFunctionExpression(body, scope, visitor)
		case "aggregate_function":
			return walkAggregateExpression(body, scope, visitor)
		case "window_function":
			return walkWindowFunction(body, scope, visitor)
		case "case":
			return walkCaseExpression(body, scope, visitor)
		case "if_func":
			return walkIfExpression(body, scope, visitor)
		case "ordered":
			return walkOrderedExpression(body, scope, visitor)
		case "window", "over":
			return walkWindowSpec(body, scope, visitor)
		case "between":
			return walkExpressionFields(body, scope, visitor, kind, "this", "low", "high")
		case "like", "i_like":
			return walkExpressionFields(body, scope, visitor, kind, "left", "right", "escape")
		case "cast", "try_cast", "safe_cast":
			// The target type is not an expression and holds no table
			// position: an Identifier parameter there names a type. It is
			// still refused if it carries a query or a table read.
			if containsTableReadNode(body["to"]) {
				return fmt.Errorf("engine: ordered object walk: unmodeled %s field %q contains a read object", kind, "to")
			}
			rest := make(map[string]any, len(body))
			for key, value := range body {
				if key != "to" {
					rest[key] = value
				}
			}
			return walkExpressionFields(rest, scope, visitor, kind, "this", "format", "default")
		case "values":
			return walkExpressionFields(body, scope, visitor, kind, "rows", "expressions")
		case "str_position":
			// POSITION(haystack, needle[, start]) / locate.
			return walkExpressionFields(body, scope, visitor, kind, "this", "substr", "position", "occurrence")
		case "rand":
			return walkExpressionFields(body, scope, visitor, kind, "seed", "lower", "upper")
		case "parameter", "column":
			// A query parameter or a column reference is a leaf (a column
			// may carry a name Polyglot flattened from `db.{p:Identifier}`).
			// One in a table position is decoded by the IN / table decoders
			// (T2), and an Identifier parameter anywhere else is refused by
			// finalize (HasIdentifierParameter). Inside an unmodelled carrier
			// containsReadBearingNode still counts it.
			return nil
		}
		if binaryExpressionKind(kind) {
			return walkExpressionFields(body, scope, visitor, kind, "left", "right")
		}
		if unaryExpressionKind(kind) {
			return walkExpressionFields(body, scope, visitor, kind, "this")
		}
		if expressionListKind(kind) {
			return walkExpressionFields(body, scope, visitor, kind, "expressions")
		}
		if typedAggregateExpressionKind(kind) {
			return walkExpressionFields(body, scope, visitor, kind,
				"this", "condition", "filter", "order_by", "separator", "limit",
				"percentile", "accuracy", "having_max")
		}
		if typedWindowExpressionKind(kind) {
			return walkExpressionFields(body, scope, visitor, kind,
				"this", "num_buckets", "offset", "default", "order_by", "args")
		}
		if scalarFieldExpressionKind(kind) {
			return walkExpressionFields(body, scope, visitor, kind,
				"this", "expression", "expressions", "args", "start", "length",
				"replacement", "position", "format", "default", "separator",
				"condition", "true_value", "false_value")
		}
		return rejectUnknownReadCarrier(n, "expression "+kind)
	default:
		return nil
	}
}

// walkExpressionStruct handles grammar structs reached through an already
// explicit parent field (WHERE, ORDER BY, LIMIT, SAMPLE, and similar clauses).
// It never dispatches an externally tagged expression variant.
func walkExpressionStruct(node map[string]any, scope readSourceScope, visitor readSourceVisitor) (bool, error) {
	if _, ok := node["this"]; ok {
		for _, key := range []string{
			"this", "expressions", "format", "default", "value", "on", "order_by",
		} {
			if err := walkExpression(node[key], scope, visitor); err != nil {
				return true, err
			}
		}
		return true, rejectUnknownReadFields(node, fields(
			"this", "expressions", "format", "default", "value", "on", "order_by",
			"all", "totals", "siblings", "percent", "rows", "comments", "count",
			"direction", "with_ties", "parenthesized", "table_alias", "column_aliases",
			"outer", "temporary", "unlogged", "bulk_collect",
		), "clause expression")
	}
	if _, ok := node["expressions"]; ok {
		if err := walkExpression(node["expressions"], scope, visitor); err != nil {
			return true, err
		}
		return true, rejectUnknownReadFields(node, fields(
			"expressions", "all", "totals", "siblings", "comments",
		), "expression list clause")
	}
	if _, ok := node["count"]; ok {
		if err := walkExpression(node["count"], scope, visitor); err != nil {
			return true, err
		}
		return true, rejectUnknownReadFields(node, fields(
			"count", "direction", "percent", "rows", "with_ties",
		), "FETCH")
	}
	if _, ok := node["size"]; ok {
		for _, key := range []string{
			"size", "seed", "offset", "bucket_numerator", "bucket_denominator", "bucket_field",
		} {
			if err := walkExpression(node[key], scope, visitor); err != nil {
				return true, err
			}
		}
		return true, rejectUnknownReadFields(node, fields(
			"method", "size", "seed", "offset", "unit_after_size", "use_sample_keyword",
			"explicit_method", "method_before_size", "use_seed_keyword", "bucket_numerator",
			"bucket_denominator", "bucket_field", "is_using_sample", "is_percent",
			"suppress_method_output",
		), "SAMPLE")
	}
	if _, ok := node["connect"]; ok {
		if err := walkExpression(node["start"], scope, visitor); err != nil {
			return true, err
		}
		if err := walkExpression(node["connect"], scope, visitor); err != nil {
			return true, err
		}
		return true, rejectUnknownReadFields(node, fields(
			"start", "connect", "nocycle",
		), "CONNECT")
	}
	if _, ok := node["columns"]; ok {
		if err := walkExpression(node["columns"], scope, visitor); err != nil {
			return true, err
		}
		if err := walkExpression(node["into_table"], scope, visitor); err != nil {
			return true, err
		}
		return true, rejectUnknownReadFields(node, fields(
			"columns", "into_table",
		), "OUTPUT")
	}
	return false, nil
}

func expressionNodeKind(node map[string]any) string {
	kind := ""
	for key := range node {
		if key == opaqueDerivedTableKey || key == opaqueIdentifierParameterKey ||
			strings.HasPrefix(key, "_rewriter_go_") {
			continue
		}
		if kind != "" {
			return ""
		}
		kind = key
	}
	return kind
}

func walkInExpression(inNode map[string]any, scope readSourceScope, visitor readSourceVisitor) error {
	if err := walkExpression(inNode["this"], scope, visitor); err != nil {
		return err
	}
	// decodeInNodeOperand is the shared IN-operand decoder (spec 2026-09-26
	// T2-T4): a parameter operand is reported to visitor.parameter, a table
	// operand below, and anything else is walked as an ordinary expression.
	kind, detail := decodeInNodeOperand(inNode)
	if kind == inOperandParameter {
		if visitor.parameter != nil {
			visitor.parameter(inNode)
		}
	} else if kind == inOperandTable {
		if !isScopedCurrentDatabaseRef(detail.ref, scope) {
			// A plain identifier/dot operand is now a real table target handled
			// by CollectSelectTables/RewriteSelectTables through visitor.inTable
			// below (spec 2026-09-26 T4); routing it through the SI namespace
			// policy too would fail-closed-reject it a second time instead of
			// letting the ordinary TableDecision (including ActionSubquery for
			// an Active SI table) apply. A literal or otherwise-unrewritable
			// operand can't go through that path, so it still reaches
			// visitor.namespace as a namespace question — and so does a bare,
			// unqualified identifier operand (UsesCurrentDatabase): resolving
			// "current database" against dynamic args is exactly what the SI
			// namespace policy already does (tableFunctionExecutionDatabase),
			// and CollectSelectTables/RewriteSelectTables have no access to
			// those dynamic args to reproduce it, so a qualified operand is the
			// only shape that gets the new subquery-rewrite treatment; an
			// unqualified one keeps the old conservative reject-or-pass-through
			// namespace path (controller review round 1, finding 1).
			if visitor.namespace != nil && (detail.tableOrigin != namespaceValueIdentifier || detail.ref.UsesCurrentDatabase) {
				visitor.namespace(inNode, detail)
			}
			if visitor.inTable != nil {
				// visitor.inTable's RewriteSelectTables consumer may replace an
				// ActionSubquery target's operand in place by populating
				// "query" (applyInOperandDecision) — decode-ok is only ever
				// true when "expressions" held exactly one element, which a
				// genuine pre-existing `a IN (SELECT …)` node never does (its
				// "expressions" is empty and its "query" already holds the
				// statement), so nothing pre-existing in "query" is skipped by
				// not walking it here. Walking it anyway would re-discover the
				// just-injected derived-table body (e.g. hg_safe.db1__t) as a
				// second, user-authored table reference in this same pass.
				visitor.inTable(inNode, detail)
			}
		}
	} else {
		if err := walkExpression(inNode["expressions"], scope, visitor); err != nil {
			return err
		}
		// A genuine subquery IN (`a IN (SELECT …)`) reaches this branch
		// (decode-ok is false: "expressions" is empty, not length 1) with its
		// tables/IN-operands still to be walked/rewritten.
		if err := walkExpression(inNode["query"], scope, visitor); err != nil {
			return err
		}
	}
	if err := walkExpression(inNode["unnest"], scope, visitor); err != nil {
		return err
	}
	return rejectUnknownReadFields(inNode, fields(
		"this", "expressions", "query", "not", "global", "unnest", "is_field",
	), "IN")
}

func walkFunctionExpression(function map[string]any, scope readSourceScope, visitor readSourceVisitor) error {
	args, _ := function["args"].([]any)
	// The callable IN family's second argument goes through the same shared
	// decoder as the infix form; a parameter operand is a T2 hit.
	if _, ok := canonicalCallableInName(functionName(function)); ok && len(args) == 2 {
		if kind, _ := decodeInOperand(args[1], false); kind == inOperandParameter && visitor.parameter != nil {
			visitor.parameter(function)
		}
	}
	if detail, recognized := decodeNamespaceFunctionRefDetail(function); recognized &&
		detail.ref.Source == NamespaceRefInTable {
		if len(args) > 0 {
			if err := walkExpression(args[0], scope, visitor); err != nil {
				return err
			}
		}
		if !isScopedCurrentDatabaseRef(detail.ref, scope) {
			// Same reasoning as walkInExpression above: a qualified identifier
			// operand is now handled as an ordinary table target via
			// visitor.inTable; an unqualified (UsesCurrentDatabase) one still
			// needs the SI namespace policy's dynamic-args-aware current-database
			// resolution, which this package cannot reproduce (controller review
			// round 1, finding 1). The plain non-identifier case is never
			// reachable here today since decodeCallableInNamespaceRefDetail
			// already requires a column/dot arg.
			if visitor.namespace != nil && (detail.tableOrigin != namespaceValueIdentifier || detail.ref.UsesCurrentDatabase) {
				visitor.namespace(function, detail)
			}
			if visitor.inTable != nil {
				visitor.inTable(function, detail)
			}
		}
	} else if err := walkExpression(args, scope, visitor); err != nil {
		return err
	}
	return rejectUnknownReadFields(function, fields(
		"name", "args", "distinct", "trailing_comments", "use_bracket_syntax",
		"no_parens", "quoted", "span", "inferred_type",
	), "scalar function")
}

func walkAggregateExpression(function map[string]any, scope readSourceScope, visitor readSourceVisitor) error {
	for _, key := range []string{"args", "filter", "order_by", "limit"} {
		if err := walkExpression(function[key], scope, visitor); err != nil {
			return err
		}
	}
	return rejectUnknownReadFields(function, fields(
		"name", "args", "distinct", "filter", "order_by", "limit",
		"ignore_nulls", "inferred_type",
	), "aggregate function")
}

func walkCaseExpression(caseNode map[string]any, scope readSourceScope, visitor readSourceVisitor) error {
	if err := walkExpression(caseNode["operand"], scope, visitor); err != nil {
		return err
	}
	if whens, ok := caseNode["whens"].([]any); ok {
		for _, pair := range whens {
			if err := walkExpression(pair, scope, visitor); err != nil {
				return err
			}
		}
	} else if err := walkExpression(caseNode["whens"], scope, visitor); err != nil {
		return err
	}
	if err := walkExpression(caseNode["else_"], scope, visitor); err != nil {
		return err
	}
	return rejectUnknownReadFields(caseNode, fields(
		"operand", "whens", "else_", "comments", "inferred_type",
	), "CASE")
}

func walkIfExpression(ifNode map[string]any, scope readSourceScope, visitor readSourceVisitor) error {
	for _, key := range []string{"condition", "true_value", "false_value"} {
		if err := walkExpression(ifNode[key], scope, visitor); err != nil {
			return err
		}
	}
	return rejectUnknownReadFields(ifNode, fields(
		"condition", "true_value", "false_value", "original_name", "inferred_type",
	), "IF")
}

func walkWindowFunction(windowFunction map[string]any, scope readSourceScope, visitor readSourceVisitor) error {
	if err := walkExpression(windowFunction["this"], scope, visitor); err != nil {
		return err
	}
	if err := walkWindowSpec(windowFunction["over"], scope, visitor); err != nil {
		return err
	}
	if keep, ok := windowFunction["keep"].(map[string]any); ok {
		if err := walkExpression(keep["order_by"], scope, visitor); err != nil {
			return err
		}
	}
	return rejectUnknownReadFields(windowFunction, fields(
		"this", "over", "keep", "inferred_type", "comments",
	), "window function")
}

func walkNamedWindows(node any, scope readSourceScope, visitor readSourceVisitor) error {
	switch n := node.(type) {
	case nil:
		return nil
	case []any:
		for _, child := range n {
			if err := walkNamedWindows(child, scope, visitor); err != nil {
				return err
			}
		}
		return nil
	case map[string]any:
		if err := walkWindowSpec(n["spec"], scope, visitor); err != nil {
			return err
		}
		return rejectUnknownReadFields(n, fields("name", "spec"), "named WINDOW")
	default:
		return nil
	}
}

func walkWindowSpec(node any, scope readSourceScope, visitor readSourceVisitor) error {
	if wrapped, ok := node.(map[string]any); ok {
		if body, exists := wrapped["window"].(map[string]any); exists {
			node = body
		} else if body, exists := wrapped["over"].(map[string]any); exists {
			node = body
		}
	}
	spec, _ := node.(map[string]any)
	if spec == nil {
		return nil
	}
	if err := walkExpression(spec["partition_by"], scope, visitor); err != nil {
		return err
	}
	if err := walkExpression(spec["order_by"], scope, visitor); err != nil {
		return err
	}
	if err := walkWindowFrame(spec["frame"], scope, visitor); err != nil {
		return err
	}
	return rejectUnknownReadFields(spec, fields(
		"window_name", "partition_by", "order_by", "frame", "alias",
	), "window specification")
}

func walkWindowFrame(node any, scope readSourceScope, visitor readSourceVisitor) error {
	frame, _ := node.(map[string]any)
	if frame == nil {
		return nil
	}
	if err := walkFrameBound(frame["start"], scope, visitor); err != nil {
		return err
	}
	if err := walkFrameBound(frame["end"], scope, visitor); err != nil {
		return err
	}
	return rejectUnknownReadFields(frame, fields(
		"kind", "start", "end", "exclude", "kind_text", "start_side_text", "end_side_text",
	), "window frame")
}

func walkFrameBound(node any, scope readSourceScope, visitor readSourceVisitor) error {
	bound, _ := node.(map[string]any)
	if bound == nil {
		return nil
	}
	for _, key := range []string{"preceding", "following", "value"} {
		if child, ok := bound[key]; ok {
			return walkExpression(child, scope, visitor)
		}
	}
	return rejectUnknownReadCarrier(bound, "window frame bound")
}

func walkOrderedExpression(ordered map[string]any, scope readSourceScope, visitor readSourceVisitor) error {
	if err := walkExpression(ordered["this"], scope, visitor); err != nil {
		return err
	}
	withFill, _ := ordered["with_fill"].(map[string]any)
	if withFill != nil {
		for _, key := range []string{"from_", "to", "step", "staleness", "interpolate"} {
			if err := walkExpression(withFill[key], scope, visitor); err != nil {
				return err
			}
		}
		if err := rejectUnknownReadFields(withFill, fields(
			"from_", "to", "step", "staleness", "interpolate",
		), "WITH FILL"); err != nil {
			return err
		}
	}
	return rejectUnknownReadFields(ordered, fields(
		"this", "desc", "nulls_first", "explicit_asc", "with_fill", "comments",
	), "ordered expression")
}

func walkExpressionFields(body map[string]any, scope readSourceScope, visitor readSourceVisitor, context string, keys ...string) error {
	for _, key := range keys {
		if err := walkExpression(body[key], scope, visitor); err != nil {
			return err
		}
	}
	allowed := fields(keys...)
	for _, key := range []string{
		"inferred_type", "trailing_comments", "comments", "distinct", "not",
		"kind", "quoted", "literal_type", "value", "name", "alias",
	} {
		allowed[key] = true
	}
	return rejectUnknownReadFields(body, allowed, context)
}

func binaryExpressionKind(kind string) bool {
	switch kind {
	case "and", "or", "add", "sub", "mul", "div", "mod", "eq", "neq", "lt",
		"lte", "gt", "gte", "match", "bitwise_and", "bitwise_or", "bitwise_xor",
		"concat", "adjacent", "ts_match", "property_eq", "array_contains_all",
		"array_contained_by", "array_overlaps", "jsonb_contains_all_top_keys",
		"jsonb_contains_any_top_keys", "jsonb_delete_at_path", "extends_left",
		"extends_right", "is", "member_of", "null_safe_eq", "null_safe_neq",
		"glob", "similar_to", "overlaps", "bitwise_left_shift",
		"bitwise_right_shift":
		return true
	default:
		return false
	}
}

func unaryExpressionKind(kind string) bool {
	switch kind {
	case "alias", "paren", "annotated", "braced_wildcard", "not", "neg",
		"bitwise_not", "is_null", "is_true", "is_false", "is_json", "exists",
		"pre_where", "where", "having", "qualify", "prior", "connect_by_root",
		"collation", "upper", "lower", "length", "ltrim", "rtrim", "reverse",
		"abs", "floor", "ceil", "sqrt", "cbrt", "ln", "exp", "sign",
		"array_length", "array_size", "cardinality", "array_reverse",
		"array_distinct", "array_flatten", "array_compact", "to_array",
		"json_array_length", "json_keys", "json_type", "parse_json", "to_json":
		return true
	default:
		return false
	}
}

func expressionListKind(kind string) bool {
	switch kind {
	case "array", "struct", "tuple", "coalesce", "greatest", "least",
		"group_by", "order_by", "distribute_by", "cluster_by", "sort_by",
		"from", "hint", "array_func", "map_func", "json_array", "json_object",
		"named_struct":
		return true
	default:
		return false
	}
}

func typedAggregateExpressionKind(kind string) bool {
	switch kind {
	case "count", "sum", "avg", "min", "max", "group_concat", "string_agg",
		"list_agg", "array_agg", "count_if", "sum_if", "stddev", "stddev_pop",
		"stddev_samp", "variance", "var_pop", "var_samp", "median", "mode",
		"first", "last", "any_value", "approx_distinct", "approx_count_distinct",
		"approx_percentile", "percentile", "logical_and", "logical_or", "skewness",
		"array_concat_agg", "array_unique_agg", "bool_xor_agg", "percentile_cont",
		"percentile_disc":
		return true
	default:
		return false
	}
}

func typedWindowExpressionKind(kind string) bool {
	switch kind {
	case "rank", "dense_rank", "n_tile", "lead", "lag", "first_value",
		"last_value", "nth_value", "percent_rank", "cume_dist":
		return true
	default:
		return false
	}
}

func scalarFieldExpressionKind(kind string) bool {
	switch kind {
	case "substring", "trim", "replace", "left", "right", "repeat", "lpad",
		"rpad", "split", "regexp_like", "regexp_replace", "regexp_extract",
		"overlay", "round", "power", "log", "at_time_zone", "date_add",
		"date_sub", "date_diff", "date_trunc", "extract", "to_date",
		"to_timestamp", "null_if", "if_null", "nvl", "nvl2", "contains",
		"starts_with", "ends_with", "position", "array_contains",
		"array_position", "array_append", "array_prepend", "array_concat",
		"array_sort", "array_join", "array_to_string", "array_intersect",
		"array_union", "array_except", "array_remove", "array_zip", "sequence",
		"generate", "struct_extract", "map_from_entries", "map_from_arrays",
		"map_keys", "map_values", "map_contains_key", "map_concat",
		"element_at", "transform_keys", "transform_values", "json_extract",
		"json_extract_scalar", "json_extract_path", "json_query", "json_value",
		"json_set", "json_insert", "json_remove", "json_merge_patch",
		"named_argument", "subscript", "dot", "method_call", "array_slice",
		"lambda", "interval":
		return true
	default:
		return false
	}
}

func rejectUnknownReadCarrier(node any, context string) error {
	if containsReadBearingNode(node) {
		return fmt.Errorf("engine: ordered object walk: unmodeled %s contains a read object", context)
	}
	return nil
}

func rejectUnknownReadFields(node map[string]any, handled map[string]bool, context string) error {
	for key, child := range node {
		if handled[key] {
			continue
		}
		if containsReadBearingNode(child) {
			return fmt.Errorf("engine: ordered object walk: unmodeled %s field %q contains a read object", context, key)
		}
	}
	return nil
}

func fields(keys ...string) map[string]bool {
	out := make(map[string]bool, len(keys))
	for _, key := range keys {
		out[key] = true
	}
	return out
}

// containsReadBearingNode reports whether an unmodelled subtree holds anything
// that reads a table or binds one at execution time: a query, a table node, a
// recognized table-reading function, an IN, an Identifier query parameter
// (bare, or flattened into a qualified name as `db.{p: Identifier}`), or a
// callable IN over one. An unmodelled carrier holding any of them is refused,
// so no table position the walk cannot see is forwarded (F-fde89b21c0).
func containsReadBearingNode(node any) bool {
	return readBearing(node, true)
}

// containsTableReadNode is containsReadBearingNode without the Identifier
// parameter rule, for a subtree that is a data type rather than an
// expression (a CAST target type).
func containsTableReadNode(node any) bool {
	return readBearing(node, false)
}

func readBearing(node any, parameters bool) bool {
	switch n := node.(type) {
	case []any:
		for _, child := range n {
			if readBearing(child, parameters) {
				return true
			}
		}
	case map[string]any:
		if opaqueSubquery(n) {
			return false
		}
		if parameters && identifierParameterNode(n) {
			return true
		}
		for _, key := range []string{NodeSelect, NodeUnion, NodeIntersect, NodeExcept} {
			if _, ok := n[key].(map[string]any); ok {
				return true
			}
		}
		if subquery, ok := n["subquery"].(map[string]any); ok && subquery["this"] != nil {
			return true
		}
		if inNode, ok := n["in"].(map[string]any); ok && inNode["this"] != nil {
			return true
		}
		if table, ok := n["table"].(map[string]any); ok && isTableRefPayload(table) {
			return true
		}
		if _, ok := n["engine_property"].(map[string]any); ok {
			return true
		}
		if _, ok := n["dict_property"].(map[string]any); ok {
			return true
		}
		if function, ok := n["function"].(map[string]any); ok {
			if _, recognized := decodeNamespaceFunctionRefDetail(function); recognized {
				return true
			}
			args, _ := function["args"].([]any)
			if _, ok := canonicalCallableInName(functionName(function)); ok && len(args) == 2 {
				if kind, _ := decodeInOperand(args[1], false); kind != inOperandValue {
					return true
				}
			}
		}
		for _, child := range n {
			if readBearing(child, parameters) {
				return true
			}
		}
	}
	return false
}

func opaqueSubquery(node map[string]any) bool {
	subquery, ok := node["subquery"].(map[string]any)
	if !ok {
		return false
	}
	opaque, _ := subquery[opaqueDerivedTableKey].(bool)
	return opaque
}

func tableFunctionArgText(arg any) (string, bool) {
	value, _, ok := tableFunctionArgValue(arg)
	return value, ok
}

// decodeStringLiteralValue returns the semantic string a polyglot literal node
// denotes, and whether the node is a literal kind whose value is safe to use as
// a namespace name. ClickHouse heredocs arrive as literal_type "dollar_string";
// the tagged form $tag$body$tag$ encodes as "<tag>\x00<body>", so reading
// lit["value"] raw made storage-integrity policy see a different string than
// Generate emits for ClickHouse to execute (Spec N D6).
//
// Any other literal type is deliberately NOT decoded. Treating an unmodelled
// encoding as an opaque, harmless value is exactly how the tagged heredoc got
// through; an unrecognized kind must reach the caller as unresolvable so
// storage-integrity policy fails closed. Widening this whitelist requires
// proving that the decoded value equals the value Generate emits — the
// invariant TestTableFunctionArgValue_PolicyValueMatchesGeneratedValueOrRefuses
// enforces for every literal_type polyglot can produce here.
func decodeStringLiteralValue(lit map[string]any) (string, bool) {
	value, ok := lit["value"].(string)
	if !ok {
		return "", false
	}
	switch lit["literal_type"] {
	case "string":
		return value, true
	case "dollar_string":
		if nul := strings.IndexByte(value, 0); nul >= 0 {
			return value[nul+1:], true // strip the "<tag>\x00" prefix
		}
		return value, true
	default:
		return "", false
	}
}

func tableFunctionArgValue(arg any) (string, namespaceValueOrigin, bool) {
	m, ok := arg.(map[string]any)
	if !ok {
		return "", namespaceValueUnknown, false
	}
	if lit, ok := m["literal"].(map[string]any); ok {
		value, ok := decodeStringLiteralValue(lit)
		return value, namespaceValueLiteral, ok && value != ""
	}
	if col, ok := m["column"].(map[string]any); ok {
		if unresolvedIdentifierNode(col["name"]) || unresolvedIdentifierNode(col["table"]) {
			return "", namespaceValueUnknown, false
		}
		name := identName(col["name"])
		if name == "" {
			return "", namespaceValueUnknown, false
		}
		if table := identName(col["table"]); table != "" {
			return table + "." + name, namespaceValueIdentifier, true
		}
		return name, namespaceValueIdentifier, true
	}
	if dot, ok := m["dot"].(map[string]any); ok {
		left, origin, lok := tableFunctionArgValue(dot["this"])
		if unresolvedIdentifierNode(dot["field"]) {
			return "", namespaceValueUnknown, false
		}
		right := identName(dot["field"])
		if lok && origin == namespaceValueIdentifier && right != "" {
			return left + "." + right, namespaceValueIdentifier, true
		}
	}
	if unresolvedIdentifierNode(m) {
		return "", namespaceValueUnknown, false
	}
	if name := identName(m); name != "" {
		return name, namespaceValueIdentifier, true
	}
	return "", namespaceValueUnknown, false
}

// identifierParameterNode reports an Identifier-typed query parameter node
// (`{p:Identifier}`), a name Polyglot flattened from a qualified
// `db.{p:Identifier}`, or a node already marked as one. A value parameter
// (`{p:String}`) is not one.
func identifierParameterNode(m map[string]any) bool {
	if opaque, _ := m[opaqueIdentifierParameterKey].(bool); opaque {
		return true
	}
	if p, ok := m["parameter"].(map[string]any); ok {
		return p["expression"] == "Identifier"
	}
	if _, parameter := m["parameter"]; parameter {
		return false
	}
	return unresolvedIdentifierNode(m)
}

// Polyglot preserves a fully dynamic {x:Identifier} as a parameter node, but
// flattens a qualified db.{x:Identifier} field into an unquoted Identifier
// named "{x: Identifier}". Neither shape proves a concrete namespace value.
// Quoted identifiers with the same visible spelling remain ordinary names.
func unresolvedIdentifierNode(node any) bool {
	m, ok := node.(map[string]any)
	if !ok {
		return false
	}
	if opaque, _ := m[opaqueIdentifierParameterKey].(bool); opaque {
		return true
	}
	if _, parameter := m["parameter"]; parameter {
		return true
	}
	quoted, _ := m["quoted"].(bool)
	name, _ := m["name"].(string)
	if quoted {
		return false
	}
	return looksLikeUnresolvedIdentifierName(name)
}

// looksLikeUnresolvedIdentifierName is unresolvedIdentifierNode's name-pattern
// check ("{x: Identifier}"), factored out so a caller holding only the decoded
// name string (e.g. DatabaseTarget's return, which has already thrown away the
// node's "quoted" flag) can still recognize the same flattened shape.
func looksLikeUnresolvedIdentifierName(name string) bool {
	if len(name) < len("{x: Identifier}") || name[0] != '{' || name[len(name)-1] != '}' {
		return false
	}
	colon := strings.LastIndexByte(name, ':')
	return colon > 1 && strings.EqualFold(strings.TrimSpace(name[colon+1:len(name)-1]), "Identifier")
}

func exactFunctionQualified(s string) (db, table string, ok bool) {
	if strings.Count(s, ".") != 1 {
		return "", "", false
	}
	dot := strings.IndexByte(s, '.')
	db, table = s[:dot], s[dot+1:]
	return db, table, db != "" && table != ""
}

// RewriteSelectTables walks every real table reference (same traversal as
// CollectSelectTables) and applies the TableDecision returned by decide. The AST
// is decoded once, mutated in place (Go maps are references), and re-encoded.
// Mirrors ASTReplaceTransformer::transform.
func RewriteSelectTables(ast AST, decide func(TableTarget) TableDecision) (AST, error) {
	var root map[string]any
	if err := json.Unmarshal(ast, &root); err != nil {
		return nil, fmt.Errorf("engine: decode select: %w", err)
	}
	if err := walkStatementObjects(root, readSourceScope{}, readSourceVisitor{
		table: func(expr, tbl map[string]any, tt TableTarget) {
			applyDecision(expr, tbl, tt, decide(tt))
		},
		inTable: func(container map[string]any, d namespaceRefDetail) {
			tt := d.ref.Target
			if tt.Table == "" || d.tableOrigin != namespaceValueIdentifier {
				return
			}
			applyInOperandDecision(container, tt, decide(tt))
		},
	}); err != nil {
		return nil, err
	}
	out, err := json.Marshal(root)
	if err != nil {
		return nil, fmt.Errorf("engine: encode select: %w", err)
	}
	return AST(out), nil
}

// originName returns the qualified original table name — "db.table" when the
// source had a db prefix, or bare "table" when it did not. This is the value
// C++ passes to setAlias when the user supplied no alias (origin_table_name /
// origin_full_name in ASTTransformers.cc:157,179,192 and select.cc:201,225).
func originName(tt TableTarget) string {
	if tt.DB != "" {
		return tt.DB + "." + tt.Table
	}
	return tt.Table
}

// applyDecision mutates the table-expression wrapper `expr` (expr["table"]==tbl) per d.
// When the user supplied no alias, a back-alias equal to the original qualified name is
// added to keep qualified column references (e.g. t.col) and result-column names stable
// after renaming — matching ASTReplaceTransformer::transform (ASTTransformers.cc:154-192)
// and dynamicRewriteWalk (select.cc:198-225).
func applyDecision(expr, tbl map[string]any, tt TableTarget, d TableDecision) {
	switch d.Action {
	case ActionRename:
		tbl["name"] = ident(d.NewTable)
		if d.NewDB != "" {
			tbl["schema"] = ident(d.NewDB)
		}
		if tt.Alias != "" {
			// User alias already sits in tbl["alias"] — leave it untouched.
		} else {
			// Back-alias to the original qualified name so qualified column refs stay valid.
			tbl["alias"] = ident(originName(tt))
		}
	case ActionRemote:
		if d.Remote == nil {
			return // misconfigured decision — leave the table untouched
		}
		delete(expr, "table")
		fn := remoteFunc(d.Remote)
		// The alias for a remote() always goes on the wrapper node (not the function
		// itself). Use the user alias when present; otherwise back-alias to the original
		// qualified name (mirrors ASTReplaceTransformer::transform, ASTTransformers.cc:175-179).
		aliasName := tt.Alias
		if aliasName == "" {
			aliasName = originName(tt)
		}
		// Polyglot places the alias on a wrapper node that contains the
		// function under "this", not directly on the function node itself.
		// Empirically: `remote(...) AS x` parses as
		//   expr["alias"] = {"alias":{name:"x",...}, "this":{"function":{...}}}
		// rather than fn["alias"] = {name:"x",...}.
		expr["alias"] = map[string]any{
			"alias":              ident(aliasName),
			"alias_explicit_as":  true,
			"alias_keyword":      "AS",
			"column_aliases":     []any{},
			"pre_alias_comments": []any{},
			"this":               map[string]any{"function": fn},
			"trailing_comments":  []any{},
		}
	case ActionSubquery:
		if len(d.Subquery) == 0 {
			return // misconfigured decision — leave the table untouched
		}
		var body any
		if err := json.Unmarshal(d.Subquery, &body); err != nil {
			return
		}
		aliasName := tt.Alias
		if aliasName == "" {
			aliasName = d.SubqueryAlias
		}
		if aliasName == "" {
			aliasName = originName(tt)
		}
		delete(expr, "table")
		// Shape mirrors what polyglot emits for `FROM (SELECT …) AS x`
		// (see testdata/ast-shapes/select_subquery_from.json).
		expr["subquery"] = map[string]any{
			"this":                body,
			"alias":               ident(aliasName),
			"alias_explicit_as":   true,
			"alias_keyword":       "AS",
			"column_aliases":      []any{},
			"lateral":             false,
			"limit":               nil,
			"modifiers_inside":    false,
			"offset":              nil,
			"order_by":            nil,
			"trailing_comments":   []any{},
			opaqueDerivedTableKey: true,
		}
	case ActionSkip:
		// no-op
	}
}

// applyInOperandDecision rewrites the table operand of an IN expression. The
// container is either the `in` node (infix/parenthesised form: operand at
// expressions[0], or — once a subquery replaces it — at "query" instead) or
// the callable-IN `function` node (operand at args[1]). ActionRename installs
// a qualified column node in place of the operand; ActionSubquery replaces it
// with the derived-table body the FROM path uses, so an Active SI table is
// read through hg_safe / hg_unsafe here too (spec 2026-09-26 T4); ActionRemote
// installs a bare remote(...) call, mirroring applyDecision's ActionRemote
// branch for FROM. An IN operand takes no back-alias/alias at all — unlike a
// FROM table, nothing ever qualifies a column against it.
func applyInOperandDecision(container map[string]any, tt TableTarget, d TableDecision) {
	// The infix and parenthesised forms both carry "expressions" (Step 1: only
	// the identifier-vs-value-list distinction, not parens, is is_field-gated);
	// the callable form carries "args" instead.
	_, isInNode := container["expressions"]
	setOperand := func(node any) {
		if isInNode {
			container["expressions"] = []any{node}
			return
		}
		if args, ok := container["args"].([]any); ok && len(args) == 2 {
			container["args"] = []any{args[0], node}
		}
	}
	switch d.Action {
	case ActionRename:
		col := map[string]any{"name": ident(d.NewTable)}
		if d.NewDB != "" {
			col["table"] = ident(d.NewDB)
		}
		setOperand(map[string]any{"column": col})
	case ActionSubquery:
		if len(d.Subquery) == 0 {
			return // misconfigured decision — leave the operand untouched
		}
		var body any
		if err := json.Unmarshal(d.Subquery, &body); err != nil {
			return
		}
		if isInNode {
			// Measured shape (spec 2026-09-26 T4 Step 1, confirmed by parsing
			// `a IN (SELECT …)` directly): {"in": {"this": …, "expressions": [],
			// "query": {"select": …}}} — polyglot's generator requires the
			// "expressions" key to still be present (an empty array), even
			// though it carries no operand once "query" is populated; is_field
			// must read false once the identifier operand is gone (it may have
			// been true for the bare unparenthesized form, or absent for the
			// parenthesised one — either way the query field, not a field-list,
			// now governs).
			container["expressions"] = []any{}
			container["is_field"] = false
			container["query"] = body
			return
		}
		// Callable form has no documented subquery spelling in Step 1, but
		// measured directly (parsing `in(a, (SELECT …))`): the generator
		// requires the full subquery-wrapper field set, not just "this" —
		// mirrors what polyglot itself emits for a parenthesized subquery
		// argument. No alias fields are populated: an IN operand is never
		// column-qualified against its subquery, unlike a FROM table.
		setOperand(map[string]any{"subquery": map[string]any{
			"this":                body,
			"alias":               nil,
			"alias_explicit_as":   false,
			"column_aliases":      []any{},
			"order_by":            nil,
			"limit":               nil,
			"offset":              nil,
			"lateral":             false,
			"modifiers_inside":    false,
			"trailing_comments":   []any{},
			opaqueDerivedTableKey: true,
		}})
	case ActionRemote:
		// Mirrors applyDecision's ActionRemote branch (the FROM path): a
		// remote-mapped logical database renders as a bare remote(addr, db,
		// table, user, password) call. decideTable already recorded this in
		// table_rewrites/accessed as a real rewrite (controller review round
		// 1, finding 3 — the prior comment claiming the SELECT handler's
		// remote rules catch this operand was wrong: nothing rejects it, and
		// leaving the operand untouched left a logical name in the generated
		// SQL that table_rewrites falsely claimed had been rewritten). An IN
		// operand takes no alias, so — unlike applyDecision — the function
		// call is installed directly as the operand rather than wrapped in an
		// alias node.
		if d.Remote == nil {
			return // misconfigured decision — leave the operand untouched
		}
		setOperand(map[string]any{"function": remoteFunc(d.Remote)})
	default:
		// ActionSkip: leave the operand as written.
	}
}

// ReferencesIdentifier reports whether any column reference in the AST has
// the final name part `name` (bare `_hg_row_id`, qualified `t._hg_row_id`,
// in select list / WHERE / ORDER BY / function args / subqueries), or any
// `* EXCEPT|REPLACE|RENAME (...)` entry names it. String literals never
// match. Used for the Spec G reserved-column guard.
func ReferencesIdentifier(ast AST, name string) (bool, error) {
	var root any
	if err := json.Unmarshal(ast, &root); err != nil {
		return false, fmt.Errorf("engine: decode: %w", err)
	}
	return refWalk(root, name), nil
}

// QuoteIdentifier forces Identifier-shaped nodes named name to render quoted.
// Polyglot's parser normalizes some quoted ClickHouse keywords (for example
// `from` inside star EXCEPT) back to quoted=false, so trusted synthesized ASTs
// must restore the structural quote before generation. Callers should use this
// only on a generated fragment whose identifier roles they control.
func QuoteIdentifier(ast AST, name string) (AST, error) {
	var root any
	if err := json.Unmarshal(ast, &root); err != nil {
		return nil, fmt.Errorf("engine: decode: %w", err)
	}
	quoteIdentifierWalk(root, name)
	out, err := json.Marshal(root)
	if err != nil {
		return nil, fmt.Errorf("engine: encode: %w", err)
	}
	return AST(out), nil
}

func quoteIdentifierWalk(node any, name string) {
	switch n := node.(type) {
	case map[string]any:
		if got, ok := n["name"].(string); ok && got == name {
			n["quoted"] = true
		}
		for _, v := range n {
			quoteIdentifierWalk(v, name)
		}
	case []any:
		for _, v := range n {
			quoteIdentifierWalk(v, name)
		}
	}
}

// UnsupportedTableWrapperTargets returns only the table expressions whose
// wrappers carry semantics ActionSubquery cannot preserve: FINAL, SAMPLE, or an
// alias column list. Keeping the target attached to the finding lets callers
// reject an SI wrapper without falsely rejecting an ordinary JOIN peer's wrapper.
// WITH OFFSET is lost by Polyglot during parse and is token-checked separately.
func UnsupportedTableWrapperTargets(ast AST) ([]TableTarget, error) {
	var root map[string]any
	if err := json.Unmarshal(ast, &root); err != nil {
		return nil, fmt.Errorf("engine: decode: %w", err)
	}
	var out []TableTarget
	appendUnique := func(tt TableTarget) {
		for _, existing := range out {
			if existing == tt {
				return
			}
		}
		out = append(out, tt)
	}
	if err := walkStatementObjects(root, readSourceScope{}, readSourceVisitor{table: func(_ map[string]any, tbl map[string]any, tt TableTarget) {
		final, _ := tbl["final_"].(bool)
		sampled := tbl["table_sample"] != nil
		aliases, _ := tbl["column_aliases"].([]any)
		if final || sampled || len(aliases) > 0 {
			appendUnique(tt)
		}
	}}); err != nil {
		return nil, err
	}
	if err := collectSelectLevelSampleTargets(root, appendUnique); err != nil {
		return nil, err
	}
	return out, nil
}

// HasUnsupportedTableWrapper is retained as the coarse compatibility helper;
// new policy code should use UnsupportedTableWrapperTargets.
func HasUnsupportedTableWrapper(ast AST) (bool, error) {
	targets, err := UnsupportedTableWrapperTargets(ast)
	return len(targets) > 0, err
}

func collectSelectLevelSampleTargets(node any, appendTarget func(TableTarget)) error {
	switch n := node.(type) {
	case map[string]any:
		if sel, ok := n["select"].(map[string]any); ok && sel["sample"] != nil {
			if from, ok := sel["from"].(map[string]any); ok {
				found := false
				if err := walkTableSource(from, readSourceScope{}, readSourceVisitor{table: func(_ map[string]any, _ map[string]any, tt TableTarget) {
					if !found {
						appendTarget(tt)
						found = true
					}
				}}); err != nil {
					return err
				}
			}
		}
		for _, v := range n {
			if err := collectSelectLevelSampleTargets(v, appendTarget); err != nil {
				return err
			}
		}
	case []any:
		for _, v := range n {
			if err := collectSelectLevelSampleTargets(v, appendTarget); err != nil {
				return err
			}
		}
	}
	return nil
}

// HasWithOffset recognizes the actual WITH OFFSET keyword pair from the lexer.
// Whitespace is irrelevant because tokens are adjacent, while string literals
// and comments cannot false-positive because their token types are not WITH and
// OFFSET.
func HasWithOffset(e Engine, sql string) (bool, error) {
	toks, err := tokenizeRaw(e, sql)
	if err != nil {
		return false, err
	}
	for i := 0; i+1 < len(toks); i++ {
		if toks[i].TokenType == "WITH" && toks[i+1].TokenType == "OFFSET" {
			return true, nil
		}
	}
	return false, nil
}

// WithOffsetTargets binds each real WITH OFFSET keyword pair to the nearest
// preceding FROM/JOIN table name in the token stream. This keeps wrapper policy
// attached to the table that owns the modifier instead of rejecting an entire
// mixed SI/ordinary SELECT. String literals and comments cannot participate
// because only keyword token types are considered.
func WithOffsetTargets(e Engine, sql string) ([]TableTarget, error) {
	toks, err := tokenizeRaw(e, sql)
	if err != nil {
		return nil, err
	}
	var out []TableTarget
	for i := 0; i+1 < len(toks); i++ {
		if toks[i].TokenType != "WITH" || toks[i+1].TokenType != "OFFSET" {
			continue
		}
		boundary := -1
		nesting := 0
		for j := i - 1; j >= 0; j-- {
			if toks[j].Text == ")" {
				nesting++
				continue
			}
			if toks[j].Text == "(" && nesting > 0 {
				nesting--
				continue
			}
			if nesting == 0 && (toks[j].TokenType == "FROM" || toks[j].TokenType == "JOIN" || toks[j].TokenType == "COMMA") {
				boundary = j
				break
			}
		}
		if boundary < 0 {
			continue
		}
		if target, ok := rawTokenTableTarget(toks, boundary+1); ok {
			out = append(out, target)
		}
	}
	return out, nil
}

func refWalk(node any, name string) bool {
	switch n := node.(type) {
	case map[string]any:
		// Every Polyglot Identifier-shaped node (columns, aliases, CTE names,
		// table aliases, star rename pairs, etc.) carries name+quoted. The SI
		// contract rejects ANY user identifier equal to the reserved RID, not
		// just column.name, so inspect that shape before role-specific fallbacks.
		if got, ok := n["name"].(string); ok && got == name {
			if _, identifierShape := n["quoted"]; identifierShape {
				return true
			}
		}
		if col, ok := n["column"].(map[string]any); ok && identName(col["name"]) == name {
			return true
		}
		if dot, ok := n["dot"].(map[string]any); ok && identName(dot["field"]) == name {
			return true
		}
		if using, ok := n["using"].([]any); ok {
			for _, e := range using {
				if identName(e) == name {
					return true
				}
			}
		}
		if star, ok := n["star"].(map[string]any); ok {
			if list, ok := star["except"].([]any); ok {
				for _, e := range list {
					if identName(e) == name {
						return true
					}
				}
			}
			if list, ok := star["replace"].([]any); ok {
				for _, e := range list {
					if m, ok := e.(map[string]any); ok && identName(m["alias"]) == name {
						return true
					}
				}
			}
			if list, ok := star["rename"].([]any); ok {
				for _, e := range list {
					pair, ok := e.([]any)
					if ok {
						for _, side := range pair {
							if identName(side) == name {
								return true
							}
						}
					}
				}
			}
		}
		for _, v := range n {
			if refWalk(v, name) {
				return true
			}
		}
	case []any:
		for _, v := range n {
			if refWalk(v, name) {
				return true
			}
		}
	}
	return false
}

// needsQuoting reports whether s must be quoted to survive as a single ClickHouse
// identifier — i.e. it is empty or contains a character outside [A-Za-z0-9_] or
// starts with a digit. Mirrors ClickHouse IdentifierQuotingRule::WhenNecessary for
// the cases the rewriter produces (notably dotted dynamic table names).
func needsQuoting(s string) bool {
	if s == "" {
		return true
	}
	for i, r := range s {
		isLower := r >= 'a' && r <= 'z'
		isUpper := r >= 'A' && r <= 'Z'
		isDigit := r >= '0' && r <= '9'
		if r == '_' || isLower || isUpper {
			continue
		}
		if isDigit && i > 0 {
			continue
		}
		return true // includes '.', leading digit, and any other char
	}
	return false
}

// ident builds an Identifier node, quoting the name only when necessary (so a
// dotted dynamic table name like `tenant1.events` round-trips as a single
// identifier, not a multi-part db.table.col reference).
func ident(s string) map[string]any {
	return map[string]any{"name": s, "quoted": needsQuoting(s), "trailing_comments": []any{}}
}

// litStr builds a string-literal argument node; used for addr, user, and password in remote().
func litStr(s string) map[string]any {
	return map[string]any{"literal": map[string]any{"literal_type": "string", "value": s}}
}

// colBare builds a bare identifier argument node; used for db and table in remote(), rendered unquoted.
func colBare(s string) map[string]any {
	return map[string]any{"column": map[string]any{
		"name": ident(s), "table": nil, "join_mark": false, "trailing_comments": []any{},
	}}
}

// remoteFunc builds {"name":"remote","args":[addr, db, table, user, pw], ...}.
// All five args are string literals, matching ClickHouse's canonical remote()
// form `remote('addr', 'db', 'table', 'user', 'password')` (the C++ oracle quotes
// db/table as string literals, not bare identifiers).
func remoteFunc(r *RemoteSpec) map[string]any {
	return map[string]any{
		"name": "remote",
		"args": []any{
			litStr(r.Addr), litStr(r.DB), litStr(r.Table), litStr(r.User), litStr(r.Password),
		},
		"distinct": false, "trailing_comments": []any{},
		"use_bracket_syntax": false, "no_parens": false, "quoted": false,
	}
}

// forkCTEScope copies the parent scope and adds this select's CTE aliases.
// The returned map MUST be treated read-only: when parent has no new CTEs it
// is returned by reference (shared with callers up the stack).
func forkCTEScope(sel map[string]any, parent map[string]bool) map[string]bool {
	with, ok := sel["with"].(map[string]any)
	if !ok {
		return parent
	}
	ctes, ok := with["ctes"].([]any)
	if !ok || len(ctes) == 0 {
		return parent
	}
	extended := make(map[string]bool, len(parent)+len(ctes))
	for k := range parent {
		extended[k] = true
	}
	for _, c := range ctes {
		if cm, ok := c.(map[string]any); ok {
			aliasFirst, _ := cm["alias_first"].(bool)
			if aliasFirst && cteBodyIsReadQuery(cm["this"]) {
				name := concreteIdentifierName(cm["alias"])
				if name == "" {
					continue
				}
				extended[name] = true
			}
		}
	}
	return extended
}

// decodeTableTarget reads {name:{name}, schema:{name}, alias:{name}} from a table node.
func decodeTableTarget(tbl map[string]any) TableTarget {
	if unresolvedIdentifierNode(tbl["name"]) ||
		(tbl["schema"] != nil && unresolvedIdentifierNode(tbl["schema"])) {
		return TableTarget{}
	}
	return TableTarget{
		DB:    identName(tbl["schema"]),
		Table: identName(tbl["name"]),
		Alias: concreteIdentifierName(tbl["alias"]),
	}
}

func concreteIdentifierName(v any) string {
	if unresolvedIdentifierNode(v) {
		return ""
	}
	return identName(v)
}

// identName extracts the .name string from an Identifier-shaped node ({"name":"x",...}).
// Returns "" for null/missing/malformed.
func identName(v any) string {
	m, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	s, _ := m["name"].(string)
	return s
}

// numLiteral builds {"literal":{"literal_type":"number","value":"<n>"}}.
func numLiteral(n int64) map[string]any {
	return map[string]any{"literal": map[string]any{"literal_type": "number", "value": strconv.FormatInt(n, 10)}}
}

// outerSelect decodes the AST and returns the outermost select object (value under
// the top-level "select" key) for in-place mutation, plus a re-encode closure.
func outerSelect(ast AST) (sel map[string]any, encode func() (AST, error), err error) {
	var root map[string]any
	if err = json.Unmarshal(ast, &root); err != nil {
		return nil, nil, fmt.Errorf("engine: decode select: %w", err)
	}
	s, ok := root["select"].(map[string]any)
	if !ok {
		return nil, nil, fmt.Errorf("engine: not a select node")
	}
	encode = func() (AST, error) {
		b, e := json.Marshal(root)
		if e != nil {
			return nil, fmt.Errorf("engine: encode select: %w", e)
		}
		return AST(b), nil
	}
	return s, encode, nil
}

// GetLimit returns the outer select's LIMIT literal value, if present and numeric.
func GetLimit(ast AST) (val int64, ok bool, err error) {
	sel, _, err := outerSelect(ast)
	if err != nil {
		return 0, false, err
	}
	lim, ok := sel["limit"].(map[string]any)
	if !ok {
		return 0, false, nil
	}
	this, ok := lim["this"].(map[string]any)
	if !ok {
		return 0, false, nil
	}
	lit, ok := this["literal"].(map[string]any)
	if !ok {
		return 0, false, nil
	}
	s, _ := lit["value"].(string)
	n, e := strconv.ParseInt(s, 10, 64)
	if e != nil {
		return 0, false, nil // non-literal/expression limit → treat as absent
	}
	return n, true, nil
}

// SetLimit sets the outer select's LIMIT to n.
func SetLimit(ast AST, n int64) (AST, error) {
	sel, encode, err := outerSelect(ast)
	if err != nil {
		return nil, err
	}
	sel["limit"] = map[string]any{"this": numLiteral(n)}
	return encode()
}

// InjectCTEs appends named CTEs (alias → body select AST) to the outer select's
// WITH clause, creating the clause if absent. Aliases are inserted in
// alphabetical order for determinism. Only referenced bodies should be passed
// by the caller (see RewriteSelect). Mirrors ASTRewriteCTETransformer.
func InjectCTEs(ast AST, bodies map[string]AST) (AST, error) {
	if len(bodies) == 0 {
		return ast, nil
	}
	sel, encode, err := outerSelect(ast)
	if err != nil {
		return nil, err
	}
	with, _ := sel["with"].(map[string]any)
	if with == nil {
		with = map[string]any{"ctes": []any{}, "recursive": false, "leading_comments": []any{}}
	}
	ctes, _ := with["ctes"].([]any)

	aliases := make([]string, 0, len(bodies))
	for a := range bodies {
		aliases = append(aliases, a)
	}
	sort.Strings(aliases)
	for _, alias := range aliases {
		var bodyNode any
		if err := json.Unmarshal(bodies[alias], &bodyNode); err != nil {
			return nil, fmt.Errorf("engine: decode cte %q: %w", alias, err)
		}
		ctes = append(ctes, map[string]any{
			"alias":        ident(alias),
			"this":         bodyNode,
			"columns":      []any{},
			"materialized": nil,
			"alias_first":  true,
		})
	}
	with["ctes"] = ctes
	sel["with"] = with
	return encode()
}

// SetOffset sets the outer select's OFFSET to n.
func SetOffset(ast AST, n int64) (AST, error) {
	sel, encode, err := outerSelect(ast)
	if err != nil {
		return nil, err
	}
	sel["offset"] = map[string]any{"this": numLiteral(n)}
	return encode()
}

// Setting is one SETTINGS key=value to render. LiteralType is polyglot's
// literal_type ("number"|"string"); Value is the encoded value.
type Setting struct {
	Key         string
	LiteralType string
	Value       string
}

// SetSettings appends settings to the outer select's SETTINGS array (creating it
// if absent). Each renders as {"eq":{"left":{"column":...},"right":{"literal":...}}}.
func SetSettings(ast AST, settings []Setting) (AST, error) {
	sel, encode, err := outerSelect(ast)
	if err != nil {
		return nil, err
	}
	arr, _ := sel["settings"].([]any)
	for _, s := range settings {
		arr = append(arr, map[string]any{"eq": map[string]any{
			"left":          colBare(s.Key),
			"right":         map[string]any{"literal": map[string]any{"literal_type": s.LiteralType, "value": s.Value}},
			"left_comments": []any{}, "operator_comments": []any{}, "trailing_comments": []any{},
		}})
	}
	sel["settings"] = arr
	return encode()
}
