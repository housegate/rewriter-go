package engine

import (
	"encoding/json"
	"fmt"
	"strings"
)

// MetadataAccessDisabledMessage is the refusal of a statement that reads
// ClickHouse metadata under RewriteSQLRequest.refuse_metadata_access. Same
// text as rewriter-grpc (handlers/metadata_access.h) and as upstream
// sql-rewriter answered its static-mode caller.
const MetadataAccessDisabledMessage = "metadata access is disabled"

// isMetadataDatabase reports whether a decoded database name is `system` or
// `information_schema`, compared case-insensitively. ClickHouse database
// names are case-sensitive, so `SYSTEM` is not the metadata database; the
// comparison errs toward refusing, as rewriter-grpc's does.
func isMetadataDatabase(db string) bool {
	db = strings.ReplaceAll(db, "`", "")
	return strings.EqualFold(db, systemDatabaseName) || strings.EqualFold(db, "information_schema")
}

// ReadsMetadata reports whether a statement reads ClickHouse metadata, the
// rule RewriteSQLRequest.refuse_metadata_access opts into (mirrors
// rewriter-grpc's readsMetadata):
//   - a reference to the `system` / `information_schema` database in any
//     position CollectObjectRefs reads (tables, targets, IN operands, table
//     function and engine arguments, string lookups, command text);
//   - every SHOW form backed by a system table or access storage (SHOW
//     CREATE and SHOW COLUMNS / INDEX are checked by target instead), and
//     DESCRIBE FILESYSTEM CACHE;
//   - a table function, table engine or CLICKHOUSE dictionary source whose
//     database is not a static name outside those databases (the session
//     database included); an external connector (mysql, postgresql, jdbc,
//     odbc, mongodb; the engines of the same name) only in the exact
//     positional form that names a plain database and table, and
//     clickhouse(…) never (externalConnectorMayReachMetadata);
//   - a string lookup whose name argument is not static, and a
//     hasColumnInTable remote-host form;
//   - a version() call and the deployment-identity calls and bare names
//     (FirstDeploymentIdentityName);
//   - an Identifier query parameter anywhere (its value is not in the
//     request, so it can name any database, table, column or function), and
//     the `_database` virtual column or the setting that makes `*` expand to
//     it (metadataNameInText);
//   - in text no structured walk reads — a command node (EXPLAIN, DESCRIBE,
//     ALTER TABLE … UPDATE), a Raw ALTER action, a view's raw column-list
//     item, an opaque INSERT query — any call of a string-lookup function or
//     of a table function that reads a table by name (opaqueTextCallsReader).
//
// ast is the parse of sql. A non-nil error means the statement could not be
// read in full; callers refuse it.
func ReadsMetadata(e Engine, ast AST, sql string) (bool, error) {
	kind, err := NodeKind(ast)
	if err != nil {
		return false, err
	}
	// The inline data of an INSERT … FORMAT <name> is not SQL: the token
	// scans below read the statement up to the format name only, as
	// CheckParsedInFull does. FORMAT Values rows are expressions and stay.
	paramText, tailJudged := sql, false
	if insertHasFormatClause(ast) {
		toks, err := tokenizeRaw(e, sql)
		if err != nil {
			return false, err
		}
		// The data clause is the last FORMAT token (insertFormatTail).
		for i := len(toks) - 2; i >= 0; i-- {
			if toks[i].TokenType == "FORMAT" {
				if name := toks[i+1]; formatNameIsData(name) {
					if insertFormatTailIsGrammar(sql[name.Span.End:]) {
						return true, nil // not data: grammar the server would parse
					}
					sql = sql[:name.Span.End]
				}
				break
			}
		}
	} else if kind == NodeInsert {
		// `INSERT INTO t (cols) SETTINGS … FORMAT <name> <data>`: Polyglot
		// keeps everything from SETTINGS on, the data included, as the
		// insert's opaque query text. The statement is cut at the format
		// name and parsed again, so that text, which the checks below read
		// from the tree, ends there too. The SETTINGS clause stays.
		toks, err := tokenizeRaw(e, sql)
		if err != nil {
			return false, err
		}
		if start, end, ok := opaqueInsertTextStart(sql, ast, toks); ok && end < len(sql) {
			if insertFormatTailIsGrammar(sql[end:]) {
				return true, nil
			}
			sql = sql[:end]
			if ast, err = e.ParseOne(sql); err != nil {
				return false, err
			}
		} else if ok {
			// `… (cols) SETTINGS … SELECT format cfg FROM t`: the tokenizer
			// keeps what follows a word spelled format and the name after it
			// as one data token, so the token scans below do not see the rest
			// of the query. Where the parser reads that query on its own, in
			// full and without a FORMAT clause, it is judged as the statement
			// it is, and the fail-closed parameter scan reads the text in
			// front of it.
			if all, isQuery := opaqueInsertQueryTokens(e, sql, toks, start); isQuery && len(all) != len(toks) {
				_, next, query, _ := opaqueInsertQuery(e, sql, toks, start)
				at := toks[next].Span.Start
				if refused, err := ReadsMetadata(e, query, sql[at:]); err != nil || refused {
					return refused, err
				}
				paramText = sql[:at]
				tailJudged = true
			}
		}
	}
	if !tailJudged {
		paramText = sql
	}
	if IdentifierParameterInText(e, paramText) {
		return true, nil
	}
	if found, err := HasIdentifierParameter(ast); err != nil || found {
		return found, err
	}
	if refused, err := metadataNameInText(e, sql); err != nil || refused {
		return refused, err
	}
	if refused, err := metadataSettingRefused(e, ast, sql, kind); err != nil || refused {
		return refused, err
	}
	if kind == NodeCommand {
		if refused, err := metadataCommand(e, sql); err != nil || refused {
			return refused, err
		}
	}
	if kind == NodeRaw {
		// A statement Polyglot keeps as raw SQL (CREATE / ALTER ROW POLICY,
		// …) has no structure to read: a metadata database named anywhere
		// in it is refused, and its text is scanned like a command's.
		if refused, err := metadataDatabaseInText(e, sql); err != nil || refused {
			return refused, err
		}
	}
	opaque := []string{sql}
	if kind != NodeCommand && kind != NodeRaw {
		if opaque, err = OpaqueStatementTexts(e, ast, sql); err != nil {
			return false, err
		}
		if text, ok, err := OpaqueInsertQueryText(ast); err != nil {
			return false, err
		} else if ok {
			opaque = append(opaque, text)
		}
	}
	for _, text := range opaque {
		if refused, err := opaqueTextCallsReader(e, text); err != nil || refused {
			return refused, err
		}
	}
	// USE / SHOW … FROM, and the `… DATABASE <name>` statements (CREATE,
	// DROP, SHOW CREATE, EXISTS, …), name a bare database, which no qualified
	// run carries.
	if info, err := ParseDBLevel(e, sql); err == nil && info.Kind != DBNone && isMetadataDatabase(info.DB) {
		return true, nil
	}
	if refused, err := databaseKeywordTarget(e, sql); err != nil || refused {
		return refused, err
	}
	refs, err := CollectObjectRefs(e, ast, sql)
	if err != nil {
		return false, err
	}
	for _, ref := range refs {
		if isMetadataDatabase(ref.DB) {
			return true, nil
		}
	}
	if kind != NodeCommand {
		var root any
		if err := json.Unmarshal(ast, &root); err != nil {
			return false, fmt.Errorf("engine: decode: %w", err)
		}
		found := false
		check := func(fn map[string]any, d namespaceRefDetail) {
			args, _ := fn["args"].([]any)
			if !found && readerMayReachMetadata(d, args) {
				found = true
			}
		}
		// A table function no namespace decoder models, and the ENGINE
		// clauses, which the walk reports for Merge / Distributed / Buffer
		// only: each engine is judged as the table function of its name.
		names, err := CollectSourceFunctionNames(ast)
		if err != nil {
			return false, err
		}
		for _, name := range names {
			// A reader the namespace decoder does not model as a table
			// function (clickhouse, an engine name) cannot be judged by
			// its arguments.
			if _, modelled := decodeNamespaceFunctionRefDetail(map[string]any{"name": name}); !modelled && metadataReaderName(name) {
				return true, nil
			}
		}
		for _, call := range engineCalls(root) {
			args, _ := call["args"].([]any)
			if !metadataReaderName(nameOf(call)) {
				continue
			}
			if _, decided := externalConnectorMayReachMetadata(nameOf(call), args); decided {
				check(call, namespaceRefDetail{ref: NamespaceRef{Source: NamespaceRefTableEngine, Name: nameOf(call)}})
			} else if detail, reader := decodeNamespaceFunctionRefDetail(call); reader {
				check(call, detail)
			}
		}
		if found {
			return true, nil
		}
		if err := walkStatementObjects(root, readSourceScope{}, readSourceVisitor{
			table:     func(_, _ map[string]any, _ TableTarget) {},
			inTable:   check,
			namespace: check,
		}); err != nil {
			return false, err
		}
		if found {
			return true, nil
		}
		for _, o := range collectStringLookupOccurrences(root) {
			if o.call.Arg == "" {
				return true, nil
			}
			// A name given as a string is lexed by ClickHouse, so it is
			// read here only when it is spelled plainly: `name`, `db.name`,
			// or hasColumnInTable's separate database.
			if o.call.Literal {
				name := o.call.Arg
				if o.call.DB != "" {
					name = o.call.DB
				}
				parts := strings.Split(name, ".")
				if len(parts) > 2 || !plainNamespaceName(parts[0]) || !plainNamespaceName(parts[len(parts)-1]) {
					return true, nil
				}
			}
			if strings.HasPrefix(strings.ToLower(o.call.Function), "hascolumnintable") && len(o.args) != 3 {
				return true, nil
			}
		}
	}
	if found, err := hasVersionCall(e, sql); err != nil || found {
		return found, err
	}
	_, found, err := FirstDeploymentIdentityName(e, ast, sql)
	return found, err
}

// readerMayReachMetadata is the namespace half of ReadsMetadata for one
// table function, table engine, dictionary source or IN table operand with
// its call arguments: an external connector is judged by its exact form
// (externalConnectorMayReachMetadata), everything else by its decoded
// namespace.
func readerMayReachMetadata(d namespaceRefDetail, args []any) bool {
	if d.ref.Source != NamespaceRefInTable {
		if refuse, decided := externalConnectorMayReachMetadata(d.ref.Name, args); decided {
			return refuse
		}
	}
	return namespaceMayReachMetadata(d)
}

// namespaceMayReachMetadata: an IN table operand is checked by
// CollectObjectRefs alone; a table function, table engine or dictionary
// source must name a static database outside the metadata databases. A
// database that comes from a string argument — the database slot, or the
// part before the dot of a "db.name" string — must also be spelled plainly
// (plainNamespaceName): ClickHouse lexes such a string as SQL, so with a
// quote, whitespace or a comment in it ('"system"."x"', ' system.x ',
// '/* . */ x', '/**/') the database it addresses is not the text before the
// dot.
func namespaceMayReachMetadata(d namespaceRefDetail) bool {
	ref := d.ref
	if isMetadataDatabase(ref.Target.DB) {
		return true
	}
	if ref.Source == NamespaceRefInTable {
		return false
	}
	fromIdentifier := ref.databaseIdentifier || d.databaseOrigin == namespaceValueIdentifier
	if ref.Target.DB != "" && !fromIdentifier && !plainNamespaceName(ref.Target.DB) {
		return true
	}
	return ref.UsesCurrentDatabase || (ref.Target.DB == "" && !ref.Resolved)
}

// plainNamespaceName reports a database, table or dictionary name written in
// a string argument with ASCII letters, digits, `_` and `$` only: the one
// spelling ClickHouse's lexer and a split on `.` read alike.
func plainNamespaceName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '$') {
			return false
		}
	}
	return true
}

// metadataReaderName reports a function or engine name whose call reads a
// table by name: a string lookup, an external connector, a table function
// the namespace decoder models, or a table engine that addresses another
// table of this server. It is the one list behind both the structured ENGINE
// check and the scan of text no structured walk reads.
func metadataReaderName(name string) bool {
	if IsStringLookup(name) {
		return true
	}
	if _, decided := externalConnectorMayReachMetadata(name, nil); decided {
		return true
	}
	if _, engine := tableEngineDatabaseArg(name); engine {
		return true
	}
	_, reader := decodeNamespaceFunctionRefDetail(map[string]any{"name": name})
	return reader
}

// externalConnectorMayReachMetadata judges the foreign-connector table
// functions and the table engines of the same name, which a loopback turns
// into a (database, table) read of this server. decided=false for any other
// name. Mirrors rewriter-grpc: only the positional form that names its
// database is accepted, with every argument a string literal and the
// database and table plain names (plainConnectorName); any other arity — a
// named collection, a DSN or URI form, a query argument, trailing SQL such as
// on_duplicate_clause / on_conflict — cannot show which database it reads and
// is refused.
//
//	mysql(host:port, database, table, user, password)
//	postgresql(host:port, database, table, user, password[, schema])
//	jdbc / odbc(datasource, database, table)
//	mongodb(host:port, database, collection, user, password[, …])
//	clickhouse(…), ExternalDistributed(…): refused in every form
func externalConnectorMayReachMetadata(name string, args []any) (refuse, decided bool) {
	literals := make([]string, len(args))
	allLiteral := true
	for i, arg := range args {
		value, ok := literalStringArg(arg)
		literals[i], allLiteral = value, allLiteral && ok
	}
	plainTarget := func(allowUnderscore bool) bool {
		return allLiteral && len(literals) >= 3 && !isMetadataDatabase(literals[1]) &&
			plainConnectorName(literals[1], allowUnderscore) && plainConnectorName(literals[2], allowUnderscore)
	}
	switch strings.ToLower(name) {
	case "clickhouse", "externaldistributed":
		// ExternalDistributed('MySQL' | 'PostgreSQL', …) wraps the connector
		// engines in another argument layout.
		return true, true
	case "mysql":
		return len(args) != 5 || !plainTarget(true), true
	case "postgresql":
		if len(args) != 5 && len(args) != 6 || !plainTarget(true) {
			return true, true
		}
		// The schema, when present, qualifies the table in place of the database.
		return len(args) == 6 && (!plainConnectorName(literals[5], true) || isMetadataDatabase(literals[5])), true
	case "jdbc", "odbc":
		// JDBC and ODBC pass both names to their column lookups as search
		// patterns, where `_` matches any character.
		return len(args) != 3 || !plainTarget(false), true
	case "mongodb":
		// A URI (`mongodb://…/db`) carries its database in the first argument.
		if len(args) < 5 || !allLiteral || strings.Contains(literals[0], "://") {
			return true, true
		}
		return isMetadataDatabase(literals[1]) || !plainConnectorName(literals[1], true), true
	}
	return false, false
}

// plainConnectorName reports a connector database or table argument that can
// only be a name: non-empty, ASCII letters, digits, `$` and single `-` (and
// `_` when allowed). A separator, quote, dot or non-ASCII byte could turn the
// argument into a query, another schema, or the datasource's default database.
func plainConnectorName(value string, allowUnderscore bool) bool {
	if value == "" || strings.Contains(value, "--") {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '$', c == '-':
		case c == '_' && allowUnderscore:
		default:
			return false
		}
	}
	return true
}

// engineCalls returns every ENGINE clause of a statement as a call node
// ({"name": …, "args": […]}), the shape the table-function decoders read.
func engineCalls(node any) []map[string]any {
	var out []map[string]any
	switch n := node.(type) {
	case []any:
		for _, child := range n {
			out = append(out, engineCalls(child)...)
		}
	case map[string]any:
		if property, ok := n["engine_property"].(map[string]any); ok {
			outer, _ := property["this"].(map[string]any)
			if anon, ok := outer["anonymous"].(map[string]any); ok {
				holder, _ := anon["this"].(map[string]any)
				args, _ := anon["expressions"].([]any)
				out = append(out, map[string]any{"name": identName(holder["identifier"]), "args": args})
			}
		}
		for _, key := range sortedMapKeys(n) {
			out = append(out, engineCalls(n[key])...)
		}
	}
	return out
}

// metadataDatabaseInText reports a metadata database named by any token of
// sql other than a string literal.
func metadataDatabaseInText(e Engine, sql string) (bool, error) {
	toks, err := tokenizeRaw(e, sql)
	if err != nil {
		return false, err
	}
	for _, tk := range toks {
		if !isStringLiteralToken(tk) && isMetadataDatabase(tk.Text) {
			return true, nil
		}
	}
	return false, nil
}

// metadataNameInText reports, anywhere in sql, a metadata database used as a
// qualifier, a semicolon ahead of the statement, or the `_database` virtual column
// (deploymentIdentityColumn) written as a bare or quoted name — in a
// structured expression, a dotted reference (`t._database`) or opaque text
// alike — or the asterisk_include_virtual_columns setting, which makes `*`
// expand to it. A string literal that only spells the name is not a hit.
func metadataNameInText(e Engine, sql string) (bool, error) {
	toks, err := tokenizeRaw(e, sql)
	if err != nil {
		return false, err
	}
	// A semicolon ahead of the statement: Polyglot skips it, the head checks
	// below (SHOW, USE, DESCRIBE) would read it as the statement's first word.
	if len(toks) > 0 && toks[0].TokenType == "SEMICOLON" {
		return true, nil
	}
	for i, tk := range toks {
		// A metadata database used as a qualifier (`system.x`, `"system" .
		// x`, `system.*`) anywhere in the statement, whatever the position
		// or the statement kind: it can only be a table of that database, or
		// a column of a source named like it.
		if !isStringLiteralToken(tk) && isMetadataDatabase(tk.Text) && i+1 < len(toks) && toks[i+1].TokenType == "DOT" {
			return true, nil
		}
		if !isNameTok(tk.TokenType) {
			continue
		}
		if tk.Text == deploymentIdentityColumn || strings.EqualFold(tk.Text, "asterisk_include_virtual_columns") {
			return true, nil
		}
	}
	return false, nil
}

// metadataSettingRefused reports a setting the flag refuses, as
// rewriter-grpc does for the same flag: a SQL-bearing, dialect,
// database-switching or name-resolution setting whatever its value
// (SQLBearingSetting — additional_result_filter and additional_table_filters
// carry a query, `database` moves every unqualified name, `select` / `filter`
// wrap the query in SQL text), and an analyzer switch that does not keep the
// new analyzer on; assigned, or written without a value where the server
// reads that as true.
//
// Where the parser models the statement its settings lists are asked
// (AssignedRefusedSetting, ValuelessRefusedSetting), so a column, alias or
// table named settings, and a condition such as `settings = 1 AND
// user_dialect = 2`, are no list. Text the parser keeps as text — a command
// node, a raw statement, the raw actions of an ALTER, the query text after an
// INSERT column list — is read as tokens (SettingsBackstop,
// ValuelessRefusedSettingInText), a session SET included, which is a list
// from its first word on. A setting name that needs decoding is refused
// wherever it stands (SettingsEscapeBackstop).
func metadataSettingRefused(e Engine, ast AST, sql, kind string) (bool, error) {
	if SettingsEscapeBackstop(e, sql) {
		return true, nil
	}
	if _, hit, err := AssignedRefusedSetting(ast); err != nil || hit {
		return hit, err
	}
	if _, hit, err := ValuelessRefusedSetting(ast); err != nil || hit {
		return hit, err
	}
	// Kept text is read from the statement's source: the raw actions Polyglot
	// stores are split at commas and need not keep a literal's spelling.
	text := kind == NodeCommand || kind == NodeRaw
	if !text {
		raws, err := OpaqueAlterTexts(ast)
		if err != nil {
			return false, err
		}
		text = len(raws) > 0
	}
	toks, err := tokenizeRaw(e, sql)
	if err != nil {
		return false, err
	}
	if start, _, ok := opaqueInsertTextStart(sql, ast, toks); ok && !text {
		// `INSERT INTO t (cols) SETTINGS … <query>`: where the query parses
		// on its own, only the list in front of it is text, and the query's
		// own settings lists are asked like any parsed statement's.
		first, next, query, ok := opaqueInsertQuery(e, sql, toks, start)
		if !ok {
			text = true
		} else {
			if _, hit := refusedSettingAssigned(toks[first+1 : next]); hit {
				return true, nil
			}
			if _, hit := valuelessRefusedSetting(toks[first+1 : next]); hit {
				return true, nil
			}
			if _, hit, err := AssignedRefusedSetting(query); err != nil || hit {
				return hit, err
			}
			if _, hit, err := ValuelessRefusedSetting(query); err != nil || hit {
				return hit, err
			}
		}
	}
	if text {
		if _, hit := SettingsBackstop(e, sql); hit {
			return true, nil
		}
		if _, hit, err := ValuelessRefusedSettingInText(e, sql); err != nil || hit {
			return hit, err
		}
	}
	// A session SET: every `name =` of the statement is judged, including a
	// name the tokenizer reads as a keyword (`SET database = …`).
	if len(toks) == 0 || !opaqueKeyword(toks[0]) || !strings.EqualFold(toks[0].Text, "SET") {
		return false, nil
	}
	_, hit := refusedSettingAssigned(toks[1:])
	return hit, nil
}

// opaqueTextCallsReader reports, in text no structured walk reads, a call —
// a bare or quoted name directly followed by "(" — of a function or engine
// that reads a table by name (metadataReaderName). Its arguments cannot be
// read reliably from text, so the call itself is refused.
func opaqueTextCallsReader(e Engine, text string) (bool, error) {
	toks, err := tokenizeRaw(e, text)
	if err != nil {
		return false, err
	}
	for i := 0; i+1 < len(toks); i++ {
		// Any token but a string literal can spell the name: `merge` lexes
		// as a keyword, and a quoted identifier calls the same function.
		if isStringLiteralToken(toks[i]) || toks[i+1].TokenType != "L_PAREN" {
			continue
		}
		if metadataReaderName(toks[i].Text) {
			return true, nil
		}
	}
	return false, nil
}

// metadataCommand reports a SHOW form that reads a system table or access
// storage, DESCRIBE FILESYSTEM CACHE, and a USE of a metadata database.
// SHOW CREATE … and SHOW COLUMNS /
// INDEX name a table, which CollectObjectRefs checks.
func metadataCommand(e Engine, sql string) (bool, error) {
	toks, err := tokenizeRaw(e, sql)
	if err != nil {
		return false, err
	}
	var words []string
	for _, tk := range toks {
		if len(words) == 3 {
			break
		}
		word := strings.ToUpper(tk.Text)
		// SHOW [EXTENDED] [FULL] COLUMNS / INDEX …: the modifiers stand
		// before the kind, which is what the SHOW rule below reads.
		if len(words) == 1 && words[0] == "SHOW" && (word == "EXTENDED" || word == "FULL") {
			continue
		}
		words = append(words, word)
	}
	if len(words) == 0 {
		return false, nil
	}
	switch words[0] {
	case "SHOW":
		if len(words) < 2 {
			return true, nil
		}
		if words[1] == "CREATE" {
			// SHOW CREATE [TEMPORARY] TABLE / VIEW / DICTIONARY / DATABASE
			// name a target; SHOW CREATE USER / ROLE / QUOTA / … read access
			// storage.
			if len(words) < 3 {
				return true, nil
			}
			switch words[2] {
			case "TABLE", "TEMPORARY", "VIEW", "DICTIONARY", "DATABASE":
				return false, nil
			}
			// `SHOW CREATE t` is SHOW CREATE TABLE t; an access-entity kind
			// is refused.
			return isAccessEntityKind(words[2]), nil
		}
		if isShowTableTargetKind(words[1]) {
			return false, nil
		}
		return true, nil
	case "DESCRIBE", "DESC":
		return len(words) >= 2 && words[1] == "FILESYSTEM", nil
	case "USE":
		// ParseDBLevel drops a keyword-spelled target (`USE system`);
		// sourceNameValue reads it as ClickHouse does. A target it cannot
		// read statically is refused.
		if len(toks) < 2 {
			return false, nil
		}
		db, ok := sourceNameValue(sql, toks[1])
		return !ok || isMetadataDatabase(db), nil
	}
	return false, nil
}

func isAccessEntityKind(word string) bool {
	switch word {
	case "USER", "USERS", "ROLE", "ROLES", "QUOTA", "QUOTAS", "PROFILE", "PROFILES",
		"SETTINGS", "ROW", "POLICY", "POLICIES", "MASKING":
		return true
	}
	return false
}

// hasVersionCall reports a version() call in sql: a bare word or a quoted
// identifier spelling version, case-insensitively, directly followed by "("
// and not after "." (the call shape FirstDeploymentIdentityCall reads). The
// dynamic-mode identity list leaves version() alone because HouseGate's
// ServerHello already carries it; a static-mode caller gets no hello.
func hasVersionCall(e Engine, sql string) (bool, error) {
	toks, err := tokenizeRaw(e, sql)
	if err != nil {
		return false, err
	}
	for i := 0; i+1 < len(toks); i++ {
		tk := toks[i]
		if toks[i+1].TokenType != "L_PAREN" || tk.Source == "" {
			continue
		}
		if i > 0 && toks[i-1].TokenType == "DOT" {
			continue
		}
		if i > 0 && !isQuotedLexeme(toks[i-1].TokenType) && tableNameIntroducers[strings.ToLower(toks[i-1].Source)] {
			continue
		}
		name := tk.Source
		switch {
		case isQuotedLexeme(tk.TokenType) && isQuotedIdentifier(tk.Source):
			unquoted, ok := clickhouseUnquote(tk.Source)
			if !ok {
				unquoted = tk.Text
			}
			name = unquoted
		case !isQuotedLexeme(tk.TokenType) && isWordStart(tk.Source):
		default:
			continue
		}
		if strings.EqualFold(name, "version") {
			return true, nil
		}
	}
	return false, nil
}

// databaseKeywordTarget reports a statement whose head names a metadata
// database after the DATABASE keyword (`DROP DATABASE system`, `SHOW CREATE
// DATABASE system`, `CREATE DATABASE IF NOT EXISTS system`, …): the keyword
// within the first four tokens, then an optional IF [NOT] EXISTS, then the
// name, read as ClickHouse reads it (sourceNameValue).
func databaseKeywordTarget(e Engine, sql string) (bool, error) {
	toks, err := tokenizeRaw(e, sql)
	if err != nil {
		return false, err
	}
	for i := 0; i < len(toks) && i < 4; i++ {
		if !strings.EqualFold(toks[i].Text, "DATABASE") {
			continue
		}
		j := i + 1
		for j < len(toks) && (strings.EqualFold(toks[j].Text, "IF") || strings.EqualFold(toks[j].Text, "NOT") ||
			strings.EqualFold(toks[j].Text, "EXISTS")) {
			j++
		}
		if j >= len(toks) {
			return false, nil
		}
		db, ok := sourceNameValue(sql, toks[j])
		return ok && isMetadataDatabase(db), nil
	}
	return false, nil
}
