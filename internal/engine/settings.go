package engine

import (
	"encoding/json"
	"fmt"
	"strings"
)

// sqlBearingSettings are the ClickHouse settings dynamic mode refuses
// wherever they appear (spec 2026-09-26 R5): those whose value is SQL
// evaluated against tables (a filter expression, or a map of per-table filter
// expressions ClickHouse parses and executes with the query — it can read any
// table the rewriter never sees), the dialect switches, which make
// ClickHouse parse later SQL with a grammar the rewriter does not model (the
// polyglot dialect transpiles `IN [db2.x]` into a table operand), and the
// name-resolution settings that change what a name the rewriter trusts binds
// to (review round 6, N9; measured on ClickHouse 26.2 and 25.8 under both
// analyzers by flipping every Bool setting and eleven `compatibility`
// versions over the binding shapes):
//
//   - enable_global_with_statement = 0 stops a WITH alias or CTE name from
//     reaching nested queries and later set arms, so ClickHouse reads the
//     table of that name there (the only Bool flip that did);
//   - compatibility restores older defaults as a group; the versions 20.1,
//     20.8 and 21.1 restore enable_global_with_statement = 0 and read the
//     same tables, and any version can change defaults nobody measured;
//   - implicit_table_at_top_level names the table a FROM-less SELECT reads
//     (`SELECT a SETTINGS implicit_table_at_top_level = 'z'` reads phys.z).
//
// The old analyzer is refused (user ruling 2026-10-01; rewriter-grpc I3
// review C2 / C3, measured on 25.8.28 and 26.2.15): its rewrites turn an
// operand the binding rules trust into a table read — the EXISTS rewrite
// drops a projection alias (`SELECT EXISTS(SELECT 1) AS "db2.x" … WHERE a IN
// "db2.x" SETTINGS enable_analyzer = 0` read phys."db2.x"), and
// `legacy_column_name_of_tuple_literal = 1` defeats its name-based WITH
// propagation of a tuple alias. Rather than model the old analyzer's binding,
// enable_analyzer / allow_experimental_analyzer (aliases of one setting) are
// refused unless their value is a literal ClickHouse reads as true
// (analyzerSettings, TrueLiteralSpelling), and
//
//   - legacy_column_name_of_tuple_literal is refused whatever the value;
//   - profile is refused whatever the value: `SET profile = '<name>'` applies
//     a server settings profile to the session as a group, so a profile that
//     carries enable_analyzer = 0 (or any refused setting) would bypass the
//     list, like compatibility.
var sqlBearingSettings = map[string]bool{
	"additional_table_filters":            true,
	"additional_result_filter":            true,
	"parallel_replicas_custom_key":        true,
	"dialect":                             true,
	"polyglot_dialect":                    true,
	"allow_experimental_polyglot_dialect": true,
	"allow_experimental_prql_dialect":     true,
	"allow_experimental_kusto_dialect":    true,
	"enable_global_with_statement":        true,
	"compatibility":                       true,
	"implicit_table_at_top_level":         true,
	// promql_table / promql_database name the TimeSeries table the promql
	// dialect reads. They act only under dialect = 'promql', which is refused
	// above; they are refused too as defence in depth (review round 7, N12).
	"promql_table":    true,
	"promql_database": true,
	// The old analyzer's name resolution (see above).
	"legacy_column_name_of_tuple_literal": true,
	"profile":                             true,
	// Settings a ClickHouse 26.8 server honours, refused whatever the
	// embedded parser since the backend decides (rewriter-grpc
	// sqlBearingSetting). select / filter / order / sort are SQL text the
	// server parses and wraps around the query (`SELECT <select> FROM
	// (<query>) WHERE <filter> ORDER BY <order>`), outside every walker;
	// database sets the current database like USE, moving every position the
	// rewriter does not qualify; format / input_format override the format an
	// INSERT's inline data is read with (`input_format = 'Values'` over
	// `FORMAT CSV` data the rewriter left opaque), output_format /
	// default_format the result's; asterisk_include_virtual_columns puts
	// `_database` into `SELECT *`; the cloud-credential and dynamic-disk
	// switches (dynamic_disk_allow_*, SQLBearingSetting) hand the server's own
	// credentials, environment, Keeper and config includes to s3() / disk();
	// url_base / s3_base relocate a relative url() / s3() target; the analyzer
	// compatibility switches and view inlining change what a name binds;
	// enable_streaming_queries admits the STREAM table expression; the AI
	// functions' default credentials name a server named collection.
	"select":                           true,
	"filter":                           true,
	"order":                            true,
	"sort":                             true,
	"database":                         true,
	"format":                           true,
	"input_format":                     true,
	"output_format":                    true,
	"default_format":                   true,
	"asterisk_include_virtual_columns": true,
	"s3_allow_server_credentials_in_user_queries": true,
	"url_base": true,
	"s3_base":  true,
	"analyzer_compatibility_allow_cte_redefinition":              true,
	"analyzer_compatibility_prefer_alias_over_subcolumn":         true,
	"analyzer_compatibility_multiple_joins_qualify_column_names": true,
	"analyzer_inline_views":                                      true,
	"enable_streaming_queries":                                   true,
	// Makes ClickHouse parse a statement-level SETTINGS clause after an
	// INSERT's `FORMAT <name>`, where every scan here reads inline data.
	"allow_settings_after_format_in_insert":     true,
	"ai_function_text_default_credentials":      true,
	"ai_function_embedding_default_credentials": true,
}

// analyzerSettings switch the query analyzer; the second is an alias of the
// first (system.settings alias_for). They are refused unless the value keeps
// the new analyzer on (SettingRefused).
var analyzerSettings = map[string]bool{
	"enable_analyzer":             true,
	"allow_experimental_analyzer": true,
}

// AnalyzerSetting reports whether name switches the query analyzer
// (case-insensitively, like SQLBearingSetting).
func AnalyzerSetting(name string) bool { return analyzerSettings[strings.ToLower(name)] }

// TrueLiteralSpelling reports whether a value's raw source lexeme is one of
// the closed list of spellings measured on ClickHouse 25.8 and 26.2 to set a
// Bool setting to true: the number `1`, the keyword `true` and the strings
// `'1'` / `'true'`, the words in any case. Other values ClickHouse also reads
// as true (`0x1`, `+1`, `1.0`, `0.5`, `1e0`, `x'31'`, `$$true$$`, an escaped
// string) are refused: the list is closed, and the raw lexeme is compared so
// no decoding difference can turn a refused spelling into an admitted one.
func TrueLiteralSpelling(source string) bool {
	switch strings.ToLower(source) {
	case "1", "true", "'1'", "'true'":
		return true
	}
	return false
}

// SettingRefused reports whether a setting assignment is refused by R5 for
// its name: a SQL-bearing, dialect or name-resolution setting whatever the
// value, or an analyzer switch whose value is not a true literal.
func SettingRefused(a SettingAssignment) bool {
	return SQLBearingSetting(a.Name) || (AnalyzerSetting(a.Name) && !a.TrueLiteral)
}

// trueLiteralTokens reports a value made of exactly one token whose raw
// source is a TrueLiteralSpelling.
func trueLiteralTokens(value []rawToken) bool {
	if len(value) != 1 {
		return false
	}
	switch value[0].TokenType {
	case "NUMBER", "TRUE", "STRING":
		return TrueLiteralSpelling(value[0].Source)
	}
	return false
}

// SQLBearingSetting reports whether name is one of sqlBearingSettings or any
// other setting whose name ends in "_dialect" (case-insensitively, a deliberate
// over-match: ClickHouse setting names are case-sensitive, so a wrong-case
// spelling is simply an unknown setting). name must already be the name
// ClickHouse resolves — a token text or an AST identifier, both decoded once
// from source (so a quoted `\Ndialect` arrives as dialect) — and is not
// decoded again here.
func SQLBearingSetting(name string) bool {
	lower := strings.ToLower(name)
	return sqlBearingSettings[lower] || strings.HasSuffix(lower, "_dialect") ||
		strings.HasPrefix(lower, "dynamic_disk_allow_")
}

// SettingAssignment is one `name = value` of a SET statement or a query-level
// SETTINGS clause. PlainValue reports a value that is a numeric literal
// (optionally signed), a string literal, or a bare identifier / keyword —
// the only values a setting may carry in dynamic mode (spec 2026-09-26 R5).
type SettingAssignment struct {
	Name       string
	PlainValue bool
	// OneValue reports a value that is syntactically one setting value
	// (oneSettingValueTokens), whatever the policy on it.
	OneValue bool
	// TrueLiteral reports a value whose source spelling is one ClickHouse
	// reads as true (TrueLiteralSpelling); it decides the analyzer switch.
	TrueLiteral bool
	// EscapedName reports a name whose source spelling is not its plain text
	// (settingNameVerbatim): ClickHouse would decode it, and the rewriter
	// forwards the statement text verbatim, so it cannot tell which setting
	// the name is (review round 7, N11: `\N` decodes to nothing, so
	// `\Nenable_global_with_statement` is the refused setting).
	EscapedName bool
}

// SessionSettingAssignments parses a `command` node's text as a session SET
// statement. isSet reports a settings assignment (SET <name> = …; SET ROLE /
// SET DEFAULT ROLE are access management, not settings, and report false).
// wellFormed=false means the text is a SET statement whose assignment list
// does not parse as `name = value [, name = value …]`; the caller refuses it.
func SessionSettingAssignments(e Engine, text string) (assignments []SettingAssignment, isSet, wellFormed bool) {
	toks, err := tokenizeRaw(e, text)
	if err != nil || len(toks) < 3 || !strings.EqualFold(toks[0].Text, "SET") {
		return nil, false, false
	}
	if !isNameTok(toks[1].TokenType) || strings.EqualFold(toks[1].Text, "ROLE") || strings.EqualFold(toks[1].Text, "DEFAULT") {
		return nil, false, false
	}
	if toks[2].TokenType != "EQ" {
		return nil, false, false
	}
	assignments, end, ok := parseSettingAssignments(toks, 1)
	if !ok || end != len(toks) {
		return assignments, true, false
	}
	return assignments, true, true
}

// parseSettingAssignments parses `name = value [, name = value …]` starting at
// toks[i] and returns the index just past the list. A trailing semicolon ends
// the list. ok=false when an assignment is malformed.
func parseSettingAssignments(toks []rawToken, i int) ([]SettingAssignment, int, bool) {
	var out []SettingAssignment
	for {
		if i+2 > len(toks) || !settingNameToken(toks[i]) || toks[i+1].TokenType != "EQ" {
			return out, i, false
		}
		name := toks[i].Text
		j := i + 2
		depth := 0
		for j < len(toks) {
			switch toks[j].TokenType {
			case "L_PAREN", "L_BRACKET", "L_BRACE":
				depth++
			case "R_PAREN", "R_BRACKET", "R_BRACE":
				depth--
			}
			if depth == 0 && (toks[j].TokenType == "COMMA" || toks[j].TokenType == "SEMICOLON" || settingsListEnd(toks[j])) {
				break
			}
			j++
		}
		value := toks[i+2 : j]
		if len(value) == 0 {
			return out, j, false
		}
		out = append(out, SettingAssignment{Name: name, PlainValue: plainSettingValueTokens(value), OneValue: oneSettingValueTokens(value),
			TrueLiteral: trueLiteralTokens(value), EscapedName: !settingNameVerbatim(toks[i])})
		if j < len(toks) && settingsListEnd(toks[j]) {
			return out, j, true // an INSERT's query follows its SETTINGS list
		}
		if j >= len(toks) || toks[j].TokenType == "SEMICOLON" {
			if j < len(toks) {
				j++
			}
			return out, j, true
		}
		i = j + 1 // past the comma
	}
}

// settingsListEnd reports a keyword that ends a SETTINGS assignment list: the
// query or data clause of an INSERT (`INSERT INTO t (a) SETTINGS x = 1 SELECT
// …`), which follows the list without a separator.
func settingsListEnd(tok rawToken) bool {
	if !opaqueKeyword(tok) || tok.TokenType == "VAR" {
		return false
	}
	switch strings.ToUpper(tok.Text) {
	case "SELECT", "WITH", "VALUES", "FORMAT":
		return true
	}
	return false
}

// SettingsBackstop is a token-level backstop for R5 (spec 2026-09-26): it
// reports the first SQL-bearing or dialect setting name (quoted or not, any
// case) assigned (`name =`) anywhere after a SETTINGS keyword in sql, so no AST shape
// can hide one from the structured check. A tokenizer failure reports
// hit=false: the structured checks and the fail-closed tokenizer paths
// elsewhere still apply.
func SettingsBackstop(e Engine, sql string) (name string, hit bool) {
	// A SETTINGS keyword is plain ASCII in the source text; skip the tokenizer
	// when it cannot be there.
	if !strings.Contains(strings.ToUpper(sql), "SETTINGS") {
		return "", false
	}
	toks, err := tokenizeRaw(e, sql)
	if err != nil {
		return "", false
	}
	for i, tok := range toks {
		if opaqueKeyword(tok) && strings.EqualFold(tok.Text, "SETTINGS") {
			return refusedSettingAssigned(toks[i+1:])
		}
	}
	return "", false
}

// ValuelessRefusedSetting reports a refused setting written without a value
// in a settings list of a parsed statement: ClickHouse 26.8 reads a bare Bool
// setting name in a SETTINGS clause as `= true` (25.8 accepts it nowhere).
// It is decided from the parse, not from the tokens, because only the parser
// tells a SETTINGS clause from a column, alias or table named settings. The
// lists are the ones Polyglot attaches to a query, a subquery, an arm of a
// set operation or an INSERT ("settings") and to the storage clause of a
// CREATE TABLE or materialized view ("settings_property"); a value-less item
// is a bare column node there. A refused name the server accepts bare
// (valuelessSettingRejected excludes the others) is reported. The parse has
// already decoded the escapes of a quoted name; a name that still holds a
// backslash is refused as a safeguard, though no known spelling needs it.
func ValuelessRefusedSetting(ast AST) (name string, hit bool, err error) {
	items, err := parsedSettingsItems(ast)
	if err != nil {
		return "", false, err
	}
	for _, item := range items {
		col, ok := item["column"].(map[string]any)
		if !ok || col["table"] != nil {
			continue
		}
		n := identName(col["name"])
		if SQLBearingSetting(n) && !valuelessSettingRejected[strings.ToLower(n)] || strings.Contains(n, "\\") {
			return n, true, nil
		}
	}
	return "", false, nil
}

// AssignedRefusedSetting reports the first refused setting assigned (`name =
// value`) in a settings list of a parsed statement, the lists of
// ValuelessRefusedSetting: a SQL-bearing name whatever its value, or an
// analyzer switch whose value is not a true literal (SettingRefused). It is
// the assignment rule for a statement the parser models, where `settings = 1
// AND user_dialect = 2` in a WHERE clause is a condition and no list. A
// dotted name (`SQL_a.b`, `SQL_a.values`) is a custom setting and no refused
// name. An item of any other shape is reported with an empty name (fail
// closed).
func AssignedRefusedSetting(ast AST) (name string, hit bool, err error) {
	items, err := parsedSettingsItems(ast)
	if err != nil {
		return "", false, err
	}
	for _, item := range items {
		if _, bare := item["column"]; bare && len(item) == 1 {
			continue // a value-less item
		}
		eq, _ := item["eq"].(map[string]any)
		left, _ := eq["left"].(map[string]any)
		if eq == nil || len(item) != 1 || len(left) != 1 {
			return "", true, nil
		}
		var n string
		if col, ok := left["column"].(map[string]any); ok {
			if col["table"] != nil {
				continue
			}
			n = identName(col["name"])
		} else if _, dotted := left["dot"]; dotted {
			continue
		} else if n = identName(left["identifier"]); n == "" {
			return "", true, nil
		}
		if SettingRefused(SettingAssignment{Name: n, TrueLiteral: trueLiteralNode(eq["right"])}) {
			return n, true, nil
		}
	}
	return "", false, nil
}

// parsedSettingsItems returns, in no particular order, the items of every
// settings list of a parsed statement: the "settings" list Polyglot attaches
// to a query, a subquery, an arm of a set operation or an INSERT, and the
// "settings_property" of a CREATE TABLE or materialized view.
func parsedSettingsItems(ast AST) ([]map[string]any, error) {
	var root any
	if err := json.Unmarshal(ast, &root); err != nil {
		return nil, fmt.Errorf("engine: decode settings lists: %w", err)
	}
	var items []map[string]any
	add := func(list []any) {
		for _, item := range list {
			m, _ := item.(map[string]any)
			items = append(items, m)
		}
	}
	var walk func(node any)
	walk = func(node any) {
		switch n := node.(type) {
		case map[string]any:
			for k, v := range n {
				if list, ok := v.([]any); ok && k == "settings" {
					add(list)
					continue
				}
				if prop, ok := v.(map[string]any); ok && k == "settings_property" {
					list, _ := prop["expressions"].([]any)
					add(list)
				}
				walk(v)
			}
		case []any:
			for _, v := range n {
				walk(v)
			}
		}
	}
	walk(root)
	return items, nil
}

// ValuelessRefusedSettingInText is the value-less rule for text the parser
// keeps as text — a command node (EXPLAIN, DESCRIBE, RENAME, …), a raw
// statement, the raw actions of an ALTER, the query text after an INSERT
// column list — where there is no parse to ask (ValuelessRefusedSetting). It
// reads every settings list of the text on its own
// (settingsKeywordOpensAList, valuelessRefusedSetting), the list of a session
// SET included, also where the SET follows PARALLEL WITH. In such text a
// column, alias or table named settings cannot be told from the clause
// keyword, so a run of names after one that reads exactly like a settings
// list and ends in a refused name is refused too. A tokenizer failure is an
// error the caller refuses.
func ValuelessRefusedSettingInText(e Engine, text string) (name string, hit bool, err error) {
	if !strings.Contains(strings.ToUpper(text), "SET") {
		return "", false, nil
	}
	toks, err := tokenizeRaw(e, text)
	if err != nil {
		return "", false, err
	}
	word := func(i int, w string) bool {
		return i >= 0 && opaqueKeyword(toks[i]) && strings.EqualFold(toks[i].Text, w)
	}
	// The first SETTINGS keyword of an INSERT, or of the text that starts at
	// it (the text after an INSERT's column list), opens the header list.
	header := len(toks) > 0 && (word(0, "INSERT") || word(0, "SETTINGS"))
	for i := range toks {
		// A list follows a SETTINGS keyword, and the SET that starts the
		// text or a statement chained to it with PARALLEL WITH.
		opens := word(i, "SETTINGS") && settingsKeywordOpensAList(toks, i) ||
			word(i, "SET") && (i == 0 || word(i-1, "WITH") && word(i-2, "PARALLEL"))
		if opens {
			if name, hit := valuelessRefusedSetting(toks[i+1:], header && word(i, "SETTINGS")); hit {
				return name, true, nil
			}
		}
		// A target table named settings is no list and leaves the header
		// list still to come.
		if header && word(i, "SETTINGS") {
			_, _, isList := settingsItem(toks, i+1, true)
			header = !isList
		}
	}
	return "", false, nil
}

// settingsKeywordOpensAList reports whether the SETTINGS keyword toks[i]
// opens a settings list. It does not in `SHOW [CHANGED] SETTINGS …`, anchored
// at the statement's head (showSettingsKeyword), and where it is directly
// followed by PROFILE | PROFILES in a statement that starts with CREATE /
// ALTER / DROP / SHOW / MOVE: there the keyword names an object kind. The
// second test is not anchored to the statement's header; a `SETTINGS PROFILE`
// further on in such a statement is exempt too, which the server's profile
// grammar makes harmless today (measured: a bare name after `SETTINGS PROFILE
// 'p',` is read as another profile's name, which does not exist, and after
// an assignment it is a syntax error; no setting is applied either way). A
// column or alias spelled like one of those verbs in front of a real
// SETTINGS clause exempts nothing.
func settingsKeywordOpensAList(toks []rawToken, i int) bool {
	if showSettingsKeyword(toks, i) {
		return false
	}
	word := func(j int, words ...string) bool {
		if j >= len(toks) || !opaqueKeyword(toks[j]) {
			return false
		}
		for _, w := range words {
			if strings.EqualFold(toks[j].Text, w) {
				return true
			}
		}
		return false
	}
	return !(word(0, "CREATE", "ALTER", "DROP", "SHOW", "MOVE") && word(i+1, "PROFILE", "PROFILES"))
}

// valuelessRefusedSetting reports a refused setting written without a value
// in the settings list that toks start: ClickHouse 26.8 reads a bare Bool
// setting name in SET / SETTINGS as `= true`, in every position that takes a
// list (measured: a query, a subquery, each arm of a set operation, an INSERT
// header, a CREATE TABLE, SET; 25.8 accepts it nowhere).
//
// The walk reads the list item by item, with an item grammar that is a
// superset of what the server was measured to accept, and stops at the first
// thing that is not such an item. Stopping is safe in both directions: the
// server answers a syntax error there, so nothing behind it is applied, and
// text that is no list at all — what follows a column, alias or table named
// settings — ends the walk at once. An item is
//
//   - a name: a bare word or a quoted identifier, with any `.name` parts;
//   - then nothing (a value-less item), or `=` / `==` and one value: an
//     optional sign and one literal or word (a number in any spelling, a
//     string, a heredoc, DEFAULT, true, …), or one balanced `{…}`, `[…]`
//     or `(…)` group without a sign (a map, a typed parameter; an array or a
//     tuple, which the server takes for a name that starts with param_ and
//     the walk takes for any name);
//   - followed by a comma, after which the next item is read, or by the end
//     of the list (settingsItemEnds). In the list between an INSERT's target
//     and its query (header) FROM ends an item too: a FROM-first query may
//     follow that list and no other (measured).
//
// A refused name the server accepts bare (valuelessSettingRejected excludes
// the others) is reported when it is itself a complete value-less item.
// ASC and DESC, which follow a column named settings in an ORDER BY and are
// no settings (measured), start no list.
func valuelessRefusedSetting(toks []rawToken, header bool) (name string, hit bool) {
	for i := 0; ; {
		end, bare, ok := settingsItem(toks, i, header)
		if !ok {
			return "", false
		}
		if bare {
			tok := toks[i]
			word := strings.ToUpper(tok.Text)
			if i == 0 && (word == "ASC" || word == "DESC") {
				return "", false
			}
			if end == i+1 && !isStringLiteralToken(tok) && SQLBearingSetting(tok.Text) && !valuelessSettingRejected[strings.ToLower(tok.Text)] {
				return tok.Text, true
			}
		}
		if end >= len(toks) || toks[end].TokenType != "COMMA" {
			return "", false
		}
		i = end + 1
	}
}

// settingsItem reads the one settings item that starts at toks[i], by the
// item grammar of valuelessRefusedSetting, and returns the index of the token
// after it. bare reports an item without a value. ok is false when toks[i]
// starts no item or what follows the item cannot follow one
// (settingsItemEnds; in an INSERT header, FROM as well).
func settingsItem(toks []rawToken, i int, header bool) (end int, bare, ok bool) {
	if i >= len(toks) || !rawTableNameTok(toks[i]) {
		return i, false, false
	}
	for i++; i+1 < len(toks) && toks[i].TokenType == "DOT" && rawTableNameTok(toks[i+1]); {
		i += 2
	}
	bare = i >= len(toks) || toks[i].TokenType != "EQ"
	if !bare {
		i++
		group := map[string]string{"L_BRACKET": "R_BRACKET", "L_PAREN": "R_PAREN"}
		if i < len(toks) && (toks[i].TokenType == "DASH" || toks[i].TokenType == "PLUS") {
			i, group = i+1, nil
		}
		switch {
		case i >= len(toks):
			return i, false, false
		case toks[i].TokenType == "L_BRACE" || group[toks[i].TokenType] != "":
			closing := "R_BRACE"
			if toks[i].TokenType != "L_BRACE" {
				closing = group[toks[i].TokenType]
			}
			after, closed := balancedTokenGroupEnd(toks, i, toks[i].TokenType, closing)
			if !closed {
				return i, false, false
			}
			i = after
		case strings.HasSuffix(toks[i].TokenType, "NUMBER"), strings.HasSuffix(toks[i].TokenType, "STRING"), rawTableNameTok(toks[i]):
			i++
		default:
			return i, false, false
		}
	}
	from := header && i < len(toks) && opaqueKeyword(toks[i]) && strings.EqualFold(toks[i].Text, "FROM")
	return i, bare, from || settingsItemEnds(toks, i)
}

// settingsItemsEnd returns the index of the token that follows the settings
// list starting at toks[i]: the list is read item by item with settingsItem,
// across the commas between items. ok is false when the text is no list.
// header says the list is an INSERT's header list.
func settingsItemsEnd(toks []rawToken, i int, header bool) (end int, ok bool) {
	for {
		end, _, ok := settingsItem(toks, i, header)
		if !ok {
			return 0, false
		}
		if end >= len(toks) || toks[end].TokenType != "COMMA" {
			return end, true
		}
		i = end + 1
	}
}

// settingsItemEnds reports whether toks[i] can directly follow an item of a
// settings list: a comma, or the end of the list. Measured on ClickHouse
// 26.8.37.168 after a bare last item: the end of the text, `;`, a closing
// bracket (a subquery's clause), FORMAT, UNION / INTERSECT / EXCEPT, INTO
// OUTFILE, PARALLEL WITH, another SETTINGS clause, the SELECT / WITH / VALUES
// or parenthesised query of an INSERT, and the COMMENT / AS / EMPTY AS of a
// CREATE TABLE. LIMIT, ORDER BY, WINDOW and a storage clause are syntax
// errors there.
func settingsItemEnds(toks []rawToken, i int) bool {
	if i >= len(toks) {
		return true
	}
	tok := toks[i]
	switch tok.TokenType {
	case "COMMA", "SEMICOLON", "L_PAREN":
		return true
	}
	if isClosingBracket(tok.TokenType) {
		return true
	}
	if !opaqueKeyword(tok) {
		return false
	}
	switch strings.ToUpper(tok.Text) {
	case "FORMAT", "UNION", "INTERSECT", "EXCEPT", "INTO", "PARALLEL", "SETTINGS",
		"SELECT", "WITH", "VALUES", "COMMENT", "AS", "EMPTY":
		return true
	}
	return false
}

// valuelessSettingRejected lists the refused settings ClickHouse 26.8.37.168
// was measured to reject when written without a value: the ones that are not
// Bool settings ("has type …, so it cannot be set without a value"), and
// profile, which a query cannot name at all ("Unknown setting 'profile'").
// Every other refused name, the prefix and suffix families included, is
// taken to be settable that way.
var valuelessSettingRejected = map[string]bool{
	"additional_table_filters": true, "additional_result_filter": true, "parallel_replicas_custom_key": true,
	"dialect": true, "polyglot_dialect": true, "compatibility": true, "implicit_table_at_top_level": true,
	"promql_table": true, "promql_database": true, "profile": true,
	"select": true, "filter": true, "order": true, "sort": true, "database": true,
	"format": true, "input_format": true, "output_format": true, "default_format": true,
	"url_base": true, "s3_base": true,
	"ai_function_text_default_credentials": true, "ai_function_embedding_default_credentials": true,
}

// refusedSettingAssigned reports the first refused setting assigned (`name =`)
// among toks: a SQL-bearing name whatever its value, or an analyzer switch
// whose value is not a true literal.
func refusedSettingAssigned(toks []rawToken) (name string, hit bool) {
	for i, tok := range toks {
		// An assignment: the denylisted name must be followed by "=", so a
		// column alias named settings / dialect is not a setting.
		if tok.TokenType != "STRING" && SQLBearingSetting(tok.Text) && i+1 < len(toks) && toks[i+1].TokenType == "EQ" {
			return tok.Text, true
		}
		// An analyzer switch passes only with a true literal followed by
		// the end of its assignment (fail closed on anything else).
		if tok.TokenType != "STRING" && AnalyzerSetting(tok.Text) && i+1 < len(toks) && toks[i+1].TokenType == "EQ" &&
			!(i+2 < len(toks) && trueLiteralTokens(toks[i+2:i+3]) && settingValueEnds(toks, i+3)) {
			return tok.Text, true
		}
	}
	return "", false
}

// settingValueEnds reports whether toks[j] ends a one-token setting value:
// the end of the text, a comma, a semicolon or a closing parenthesis, or a
// keyword that starts the next clause.
func settingValueEnds(toks []rawToken, j int) bool {
	if j >= len(toks) {
		return true
	}
	switch toks[j].TokenType {
	case "COMMA", "SEMICOLON", "R_PAREN":
		return true
	}
	if !opaqueKeyword(toks[j]) {
		return false
	}
	switch strings.ToUpper(toks[j].Text) {
	case "FORMAT", "UNION", "EXCEPT", "INTERSECT", "INTO", "SELECT", "WITH", "VALUES", "SETTINGS":
		return true
	}
	return false
}

// settingNameVerbatim reports whether a setting-name token's source text is
// exactly its name: a bare word, or a name in one pair of backticks or double
// quotes with no escape sequence (no backslash) and no doubled quote. Any
// other spelling needs decoding, and ClickHouse's decoding differs from
// Polyglot's (`\N` is decoded to nothing by ClickHouse and kept by Polyglot),
// so a path that forwards the text verbatim refuses it.
func settingNameVerbatim(tok rawToken) bool {
	src := tok.Source
	if src == "" || strings.Contains(src, "\\") {
		return false
	}
	if src == tok.Text {
		return true
	}
	if len(src) < 2 {
		return false
	}
	quote := src[0]
	if (quote != '`' && quote != '"') || src[len(src)-1] != quote {
		return false
	}
	inner := src[1 : len(src)-1]
	return inner == tok.Text && !strings.ContainsRune(inner, rune(quote))
}

func settingNameToken(tok rawToken) bool {
	return isNameTok(tok.TokenType) || mutationProbeKeywordToken(tok)
}

// plainSettingValueTokens accepts exactly one number (optionally preceded by
// a sign), string, identifier, quoted identifier or keyword token — never a
// parenthesis, brace, bracket or SELECT / WITH.
func plainSettingValueTokens(value []rawToken) bool {
	if len(value) == 2 && (value[0].TokenType == "DASH" || value[0].TokenType == "PLUS") {
		return value[1].TokenType == "NUMBER"
	}
	if len(value) != 1 {
		return false
	}
	tok := value[0]
	switch tok.TokenType {
	case "NUMBER", "STRING", "VAR", "QUOTED_IDENTIFIER":
		return true
	}
	if strings.EqualFold(tok.Text, "SELECT") || strings.EqualFold(tok.Text, "WITH") {
		return false
	}
	return mutationProbeKeywordToken(tok)
}

// oneSettingValueTokens reports tokens that are one setting value and nothing
// else: a plain value, a hex or otherwise spelled number, a string literal in
// any spelling (a heredoc included), or a single bracket group — a map
// `{'k': 'v'}`, a typed parameter `{n:UInt64}`, an array `[…]`, a call
// `name(…)` — that closes at the last token and holds no query keyword. It
// says nothing about whether the value is allowed; it only tells one value
// from a value followed by more grammar (`1 (SELECT …)`).
func oneSettingValueTokens(value []rawToken) bool {
	if plainSettingValueTokens(value) {
		return true
	}
	if len(value) == 0 {
		return false
	}
	if len(value) == 2 && (value[0].TokenType == "DASH" || value[0].TokenType == "PLUS") {
		value = value[1:]
	}
	if len(value) == 1 {
		return isStringLiteralToken(value[0]) || strings.HasSuffix(value[0].TokenType, "NUMBER")
	}
	group := value
	if isNameTok(value[0].TokenType) && value[1].TokenType == "L_PAREN" {
		group = value[1:]
	}
	if !isBracketToken(group[0].TokenType) || isClosingBracket(group[0].TokenType) {
		return false
	}
	depth := 0
	for i, tok := range group {
		switch {
		case isBracketToken(tok.TokenType) && !isClosingBracket(tok.TokenType):
			depth++
		case isClosingBracket(tok.TokenType):
			depth--
			if depth == 0 && i != len(group)-1 {
				return false
			}
		case opaqueKeyword(tok):
			switch strings.ToUpper(tok.Text) {
			case "SELECT", "WITH", "FROM", "TABLE", "EXPLAIN":
				return false
			}
		}
		if depth < 0 {
			return false
		}
	}
	return depth == 0
}

// RawSettingsClauses returns the assignments of every SETTINGS clause in an
// opaque text (a command node, a Raw ALTER action, the query text after an
// INSERT column list), which the rewriter forwards verbatim. It fails closed
// (ok=false; the caller refuses) whenever it cannot fully parse a clause into
// `name = value` pairs with simple names (review round 8, N14): the text
// cannot be tokenized; a SETTINGS keyword followed by a name is nested in
// parentheses or is not followed by an assignment list; a SETTINGS keyword
// ends the text; or a clause does not parse,
// which includes a compound (dotted) setting name such as `SQL_a.b` — a
// valid custom setting to ClickHouse, but one the scanner cannot tell apart
// from an escaped refused name. Only the non-assignment forms `SHOW
// [CHANGED] SETTINGS …` are skipped.
func RawSettingsClauses(e Engine, text string) (assignments []SettingAssignment, ok bool) {
	toks, err := tokenizeRaw(e, text)
	if err != nil {
		return nil, false
	}
	depth := 0
	for i := 0; i < len(toks); i++ {
		switch toks[i].TokenType {
		case "L_PAREN":
			depth++
			continue
		case "R_PAREN":
			depth--
			continue
		}
		if !opaqueKeyword(toks[i]) || !strings.EqualFold(toks[i].Text, "SETTINGS") {
			continue
		}
		if showSettingsKeyword(toks, i) && !settingsListFollows(toks, i) {
			continue // SHOW [CHANGED] SETTINGS [LIKE | ILIKE …]: not an assignment list
		}
		if i+1 < len(toks) && !settingNameToken(toks[i+1]) {
			// A SETTINGS clause starts with a setting name; followed by
			// anything else (`UPDATE settings = 1`) the word is a column,
			// not a clause ClickHouse could apply.
			continue
		}
		if depth != 0 || i+2 >= len(toks) || toks[i+2].TokenType != "EQ" {
			return assignments, false
		}
		parsed, end, pok := parseSettingAssignments(toks, i+1)
		assignments = append(assignments, parsed...)
		if !pok {
			return assignments, false
		}
		i = end - 1
	}
	return assignments, true
}

// showSettingsKeyword reports whether toks[i] (a SETTINGS keyword) is the
// object of a SHOW SETTINGS / SHOW CHANGED SETTINGS statement: SHOW must be
// the statement's first token (comments are not tokens), optionally followed
// by CHANGED, and SETTINGS the next one. A column or alias named show in
// front of a real SETTINGS clause is not exempt (review round 9, N16).
func showSettingsKeyword(toks []rawToken, i int) bool {
	first := func(j int, word string) bool {
		return opaqueKeyword(toks[j]) && strings.EqualFold(toks[j].Text, word)
	}
	switch i {
	case 1:
		return first(0, "SHOW")
	case 2:
		return first(0, "SHOW") && first(1, "CHANGED")
	}
	return false
}

// settingsListFollows reports whether the SETTINGS keyword toks[i] is
// followed by what could start an assignment list: a setting-name token that
// is not the LIKE / ILIKE of SHOW SETTINGS LIKE, nor the PROFILES of the
// access-control form SHOW SETTINGS PROFILES (which the SHOW handler
// refuses by the system table it reads). `SHOW SETTINGS max_threads = [1]`
// and `SHOW SETTINGS profiles = 1` are then scanned like any other clause
// (review round 9: main refused them, and an exemption must not turn a
// refusal into Success).
func settingsListFollows(toks []rawToken, i int) bool {
	if i+1 >= len(toks) || !settingNameToken(toks[i+1]) {
		return false
	}
	next := toks[i+1]
	if opaqueKeyword(next) && (strings.EqualFold(next.Text, "LIKE") || strings.EqualFold(next.Text, "ILIKE")) {
		return false
	}
	if strings.EqualFold(next.Text, "PROFILES") && i == 1 {
		// SHOW SETTINGS PROFILES only: SHOW CHANGED SETTINGS PROFILES is
		// no ClickHouse statement, so it stays a scanned (refused) clause.
		return i+2 < len(toks) && toks[i+2].TokenType == "EQ"
	}
	return true
}

// SettingsEscapeBackstop is a token-level backstop for N11 / N14 / N17
// (review rounds 7-9): it reports a quoted name followed by `=` anywhere
// after a SETTINGS keyword, or the SETTING keyword of ALTER … MODIFY SETTING,
// in sql whose source spelling is not its plain text (a backslash escape or a
// doubled quote). ClickHouse decodes such a name
// (`\N` to nothing), so it may be a refused setting whatever position the
// structured checks think it is in. A tokenizer failure reports false: the
// fail-closed paths elsewhere still apply.
func SettingsEscapeBackstop(e Engine, sql string) bool {
	if !strings.Contains(strings.ToUpper(sql), "SETTING") {
		return false
	}
	toks, err := tokenizeRaw(e, sql)
	if err != nil {
		return false
	}
	seen := false
	for i, tok := range toks {
		if !seen {
			seen = opaqueKeyword(tok) && (strings.EqualFold(tok.Text, "SETTINGS") || strings.EqualFold(tok.Text, "SETTING"))
			continue
		}
		if tok.TokenType == "QUOTED_IDENTIFIER" && i+1 < len(toks) && toks[i+1].TokenType == "EQ" && !settingNameVerbatim(tok) {
			return true
		}
	}
	return false
}

// QuerySettings returns, in document order, every query-level SETTINGS
// assignment in a structured statement: each "settings" list polyglot attaches
// to a SELECT / set operation / INSERT, including one nested in an embedded
// body. A CREATE TABLE / materialized-view storage SETTINGS clause is a
// settings_property, not a query-level clause, and is governed by the T5
// allowlist instead.
func QuerySettings(ast AST) ([]SettingAssignment, error) {
	var root any
	if err := json.Unmarshal(ast, &root); err != nil {
		return nil, fmt.Errorf("engine: decode query settings: %w", err)
	}
	var out []SettingAssignment
	var walk func(node any)
	walk = func(node any) {
		switch n := node.(type) {
		case map[string]any:
			for _, k := range sortedMapKeys(n) {
				if k == "settings" {
					if list, ok := n[k].([]any); ok {
						for _, item := range list {
							out = append(out, decodeSettingAssignment(item))
						}
						continue
					}
				}
				walk(n[k])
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

// decodeSettingAssignment decodes one {"eq":{"left":<name>,"right":<value>}}
// settings item. An item of any other shape is reported with an empty name and
// a non-plain value, so the caller refuses it.
func decodeSettingAssignment(item any) SettingAssignment {
	m, _ := item.(map[string]any)
	eq, _ := m["eq"].(map[string]any)
	if eq == nil {
		return SettingAssignment{}
	}
	var name string
	if left, ok := eq["left"].(map[string]any); ok {
		if col, ok := left["column"].(map[string]any); ok && col["table"] == nil {
			name = identName(col["name"])
		} else {
			name = identName(left)
		}
	}
	return SettingAssignment{Name: name, PlainValue: name != "" && plainSettingValueNode(eq["right"]),
		TrueLiteral: trueLiteralNode(eq["right"])}
}

// trueLiteralNode is trueLiteralTokens for a structured value: the boolean
// true, the number literal 1 or a string literal '1' / 'true' (any case).
// Polyglot's value is decoded, so a string spelled with an escape that
// decodes to one of those passes here, as it does on the server. Dynamic
// mode also runs the token backstop (SettingsBackstop), which reads the raw
// lexeme and is stricter; the metadata-access path asks only this for a
// parsed statement.
func trueLiteralNode(node any) bool {
	m, ok := node.(map[string]any)
	if !ok || len(m) != 1 {
		return false
	}
	if b, ok := m["boolean"].(map[string]any); ok {
		v, _ := b["value"].(bool)
		return v
	}
	lit, ok := m["literal"].(map[string]any)
	if !ok {
		return false
	}
	value, _ := lit["value"].(string)
	switch lit["literal_type"] {
	case "number":
		return value == "1"
	case "string":
		return strings.EqualFold(value, "1") || strings.EqualFold(value, "true")
	}
	return false
}

// plainSettingValueNode is plainSettingValueTokens for a structured value:
// a literal (optionally negated), an unqualified column / identifier, or a
// boolean.
func plainSettingValueNode(node any) bool {
	m, ok := node.(map[string]any)
	if !ok || len(m) != 1 {
		return false
	}
	for kind, body := range m {
		switch kind {
		case "literal", "boolean", "null":
			return true
		case "neg":
			inner, _ := body.(map[string]any)
			lit, _ := inner["this"].(map[string]any)
			l, ok := lit["literal"].(map[string]any)
			return ok && l["literal_type"] == "number"
		case "column":
			col, _ := body.(map[string]any)
			return col["table"] == nil && identName(col["name"]) != ""
		case "identifier":
			return identName(body) != ""
		}
	}
	return false
}
