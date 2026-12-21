package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

// streamedValuesStandIn is the format name parsed in place of a streamed
// `FORMAT Values`. It is a format Polyglot reads as a plain FORMAT <name>
// clause and, like "Values", six bytes long, so every span in the stand-in
// statement is the span of the same token in the client's SQL.
const streamedValuesStandIn = "Native"

// streamedValuesSQL reports whether sql is an INSERT whose last token is the
// format name of a trailing `FORMAT Values` clause (any case), and if so
// returns the statement with that name replaced by streamedValuesStandIn and
// the client's spelling of the name.
//
// clickhouse-client sends `INSERT … FORMAT Values` whose rows come from stdin
// as the statement text alone and streams the rows as Data packets, so nothing
// follows the format name. The pinned Polyglot requires a row after
// `FORMAT Values` and refuses the statement, while it accepts the same
// statement with any other format name (parser.rs, the ClickHouse FORMAT
// branches of the INSERT source). The tokenizer drops comments, so a comment
// after the name still matches here; CheckParsedInFull refuses it.
func streamedValuesSQL(e Engine, sql string) (standIn, spelling string, ok bool) {
	toks, err := tokenizeRaw(e, sql)
	if err != nil {
		return "", "", false
	}
	n := len(toks)
	if n < 3 || toks[0].TokenType != "INSERT" ||
		toks[n-2].TokenType != "FORMAT" || toks[n-1].TokenType != "VALUES" {
		return "", "", false
	}
	name := toks[n-1]
	spelling = sql[name.Span.Start:name.Span.End]
	if len(spelling) != len(streamedValuesStandIn) || !strings.EqualFold(spelling, "values") {
		return "", "", false
	}
	return sql[:name.Span.Start] + streamedValuesStandIn + sql[name.Span.End:], spelling, true
}

// restoreStreamedValuesFormat puts the client's format name back into the
// FORMAT data clause of an INSERT parsed from streamedValuesSQL's stand-in.
// Polyglot folds the clause into insert.query as
// {"command":{"this":"FORMAT <name>"}}; the generated SQL then names the
// format the client sent.
func restoreStreamedValuesFormat(ast AST, spelling string) (AST, error) {
	dec := json.NewDecoder(bytes.NewReader(ast))
	dec.UseNumber()
	var root map[string]any
	if err := dec.Decode(&root); err != nil {
		return nil, fmt.Errorf("engine: parse: decode streamed FORMAT Values: %w", err)
	}
	ins, _ := root[NodeInsert].(map[string]any)
	q, _ := ins["query"].(map[string]any)
	cmd, _ := q["command"].(map[string]any)
	if want := "FORMAT " + streamedValuesStandIn; cmd == nil || cmd["this"] != want {
		return nil, fmt.Errorf("engine: parse: streamed FORMAT Values stand-in did not parse to a FORMAT %s clause", streamedValuesStandIn)
	}
	cmd["this"] = "FORMAT " + spelling
	out, err := json.Marshal(root)
	if err != nil {
		return nil, fmt.Errorf("engine: parse: encode streamed FORMAT Values: %w", err)
	}
	return AST(out), nil
}

// isClickHouseInsertWhitespace reports whether s is empty or only the
// whitespace ClickHouse skips between tokens.
func isClickHouseInsertWhitespace(s string) bool {
	return strings.Trim(s, " \t\n\r\f\v") == ""
}

// valuesRowsKeyword returns the index in toks of the VALUES token that starts
// the inline rows of an INSERT whose rows Polyglot parsed into insert.values
// (the VALUES keyword, or the format name of FORMAT Values), or -1. It is the
// last VALUES token outside brackets: the rows themselves sit inside brackets,
// with only commas and a semicolon between them, while a table or column named
// values comes before them, and a quoted `Values` is not a VALUES token.
func valuesRowsKeyword(ast AST, toks []rawToken) int {
	_, body, _, err := bodyOf(ast)
	if err != nil || body == nil || body["query"] != nil {
		return -1
	}
	if rows, _ := body["values"].([]any); len(rows) == 0 {
		return -1
	}
	depth, last := 0, -1
	for i, tok := range toks {
		switch {
		case isBracketToken(tok.TokenType) && !isClosingBracket(tok.TokenType):
			depth++
		case isClosingBracket(tok.TokenType):
			depth--
		case depth == 0 && tok.TokenType == "VALUES":
			last = i
		}
	}
	return last
}

// inlineFormatValues returns the index in toks of the FORMAT keyword of an
// INSERT … FORMAT Values <rows> whose rows Polyglot parsed into insert.values,
// or -1. ClickHouse runs such a statement exactly like INSERT … VALUES <rows>
// (measured on 25.8 and 26.8, any case of the format name), and Polyglot
// parses it into the same AST, so it is checked and rewritten as the VALUES
// form, which rewriter-grpc generates too (housegate/rewriter-go#75).
//
// The FORMAT keyword is the token right before the VALUES token where the
// AST's rows begin (valuesRowsKeyword).
func inlineFormatValues(ast AST, toks []rawToken) int {
	if v := valuesRowsKeyword(ast, toks); v > 0 && toks[v-1].TokenType == "FORMAT" {
		return v - 1
	}
	return -1
}

// plainValuesRows returns the index in toks of the '(' that opens the first
// row of a plain INSERT … VALUES <rows> whose rows Polyglot parsed into
// insert.values, or -1 (housegate/rewriter-go#77).
func plainValuesRows(ast AST, toks []rawToken) int {
	v := valuesRowsKeyword(ast, toks)
	if v < 0 || (v > 0 && toks[v-1].TokenType == "FORMAT") ||
		v+1 >= len(toks) || toks[v+1].TokenType != "L_PAREN" {
		return -1
	}
	return v + 1
}

// opaqueInsertTextStart returns the byte offset in sql of the SETTINGS keyword
// that follows the column list of an INSERT Polyglot keeps as one opaque
// command text (`INSERT … (cols) SETTINGS … VALUES <rows>`, `… SELECT …`,
// `… FORMAT <name> [data]`), and the offset where that text ends: the end of
// sql, or the end of the format name of a FORMAT clause other than Values,
// whose data is not SQL. ok is false for any other statement. The keyword is
// the first SETTINGS token outside brackets after the column list's ')'.
//
// rewriter-grpc refuses a comment anywhere in that text in dynamic mode
// (`opaqueTextIsUngoverned`: a comment can hide a read from the comment-free
// lexical scan), while Polyglot's tokenizer, and so the R2 / R5 scan over the
// text (OpaqueInsertQueryIsUngoverned), skips it (housegate/rewriter-go#84).
// CheckParsedInFull admits only whitespace between the tokens of the text, in
// every mode, as it does for Values data (valuesDataStart); rewriter-grpc's
// static and no-rewrite modes forward the text verbatim instead.
func opaqueInsertTextStart(sql string, ast AST, toks []rawToken) (start, end int, ok bool) {
	_, body, _, err := bodyOf(ast)
	if err != nil || body == nil {
		return 0, 0, false
	}
	q, _ := body["query"].(map[string]any)
	cmd, _ := q["command"].(map[string]any)
	this, _ := cmd["this"].(string)
	if !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(this)), "SETTINGS") {
		return 0, 0, false
	}
	depth, columns, settings := 0, false, -1
	for i, tok := range toks {
		switch {
		case isBracketToken(tok.TokenType) && !isClosingBracket(tok.TokenType):
			depth++
		case isClosingBracket(tok.TokenType):
			depth--
			columns = columns || depth == 0
		case depth != 0 || !columns:
		case settings < 0 && tok.TokenType == "SETTINGS":
			settings = i
		}
		if settings >= 0 {
			break
		}
	}
	if settings < 0 {
		return 0, 0, false
	}
	start = toks[settings].Span.Start
	// The data after a format name other than Values is not SQL; the
	// tokenizer does not split it. That is so only when the FORMAT keyword
	// is the insert's data clause itself, the token that ends the SETTINGS
	// list: a FORMAT token further on belongs to a query (`… SELECT 1 AS
	// format FROM t`, `… SELECT format('{}', x)`), whose text is SQL to its
	// end.
	// The list is read with the item grammar the server was measured to
	// accept (settingsItem: an item may have no value, a name may be dotted),
	// and each value must also be one value, so that nothing between the
	// SETTINGS keyword and FORMAT can be a query of its own.
	ok, next := true, settings+1
	for i := next; ok; {
		end, bare, isItem := settingsItem(toks, i, true)
		if ok = isItem; !ok {
			break
		}
		if !bare {
			eq := i
			for eq < end && toks[eq].TokenType != "EQ" {
				eq++
			}
			ok = eq < end && oneSettingValueTokens(toks[eq+1:end])
		}
		next = end
		if end >= len(toks) || toks[end].TokenType != "COMMA" {
			break
		}
		i = end + 1
	}
	if ok && next+1 < len(toks) && toks[next].TokenType == "FORMAT" && formatNameIsData(toks[next+1]) {
		return start, toks[next+1].Span.End, true
	}
	return start, len(sql), true
}

// opaqueInsertQuery finds the query in the opaque text of an INSERT whose
// column list is followed by SETTINGS (opaqueInsertTextStart gave start, the
// offset of that keyword): toks[first] is the keyword, toks[next] the SELECT
// or WITH that ends its list, and query the parse of sql from there on. ok is
// true only when that text parses on its own, in full, as a query that
// carries no FORMAT clause. The parser then answers for it what tokens
// cannot: whether a word spelled format or settings in it is a name.
func opaqueInsertQuery(e Engine, sql string, toks []rawToken, start int) (first, next int, query AST, ok bool) {
	first = -1
	for i, tok := range toks {
		if tok.Span.Start == start {
			first = i
			break
		}
	}
	if first < 0 {
		return 0, 0, nil, false
	}
	// The list ends where the item grammar the server was measured to accept
	// ends (settingsItemsEnd): an item may have no value.
	next, ok = settingsItemsEnd(toks, first+1, true)
	if !ok || next >= len(toks) || toks[next].TokenType == "FORMAT" {
		return 0, 0, nil, false
	}
	// A query starts with SELECT, WITH or, FROM-first, with FROM.
	if !settingsListEnd(toks[next]) && !(opaqueKeyword(toks[next]) && strings.EqualFold(toks[next].Text, "FROM")) {
		return 0, 0, nil, false
	}
	text := sql[toks[next].Span.Start:]
	query, err := e.ParseOne(text)
	if err != nil {
		return 0, 0, nil, false
	}
	if kind, err := NodeKind(query); err != nil || (kind != NodeSelect && kind != NodeUnion && kind != NodeIntersect && kind != NodeExcept) || astHasFormatClause(query) {
		return 0, 0, nil, false
	}
	if CheckParsedInFull(e, text, query) != nil {
		return 0, 0, nil, false
	}
	return first, next, query, true
}

// opaqueInsertQueryTokens returns the tokens of sql with the opaque INSERT
// text that starts at byte offset start tokenized on its own. Inside an
// INSERT the tokenizer keeps whatever follows a word spelled format and the
// name after it as one data token, also where the word is a column of the
// insert's query (`… (cols) SETTINGS x = 1 SELECT format cfg FROM t`). ok is
// true only when the parser reads that query without a FORMAT clause
// (opaqueInsertQuery), so the word is a name and the text is SQL to its end;
// query is then the byte offset where that query starts. Otherwise the caller
// keeps the tokens it has, which end at the format name.
func opaqueInsertQueryTokens(e Engine, sql string, toks []rawToken, start int) (all []rawToken, query int, ok bool) {
	first, next, _, ok := opaqueInsertQuery(e, sql, toks, start)
	if !ok {
		return nil, 0, false
	}
	text, err := tokenizeRaw(e, sql[start:])
	if err != nil {
		return nil, 0, false
	}
	all = append([]rawToken(nil), toks[:first]...)
	for _, tok := range text {
		tok.Span.Start += start
		tok.Span.End += start
		all = append(all, tok)
	}
	return all, toks[next].Span.Start, true
}

// astHasFormatClause reports a non-empty "format" field anywhere in ast: the
// FORMAT clause Polyglot attaches to a query.
func astHasFormatClause(ast AST) bool {
	var root any
	if err := json.Unmarshal(ast, &root); err != nil {
		return true
	}
	found := false
	var walk func(node any)
	walk = func(node any) {
		switch n := node.(type) {
		case map[string]any:
			for k, v := range n {
				if k == "format" && v != nil {
					found = true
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
	return found
}

// formatNameIsData reports a format name after which an INSERT's inline text
// is data and not SQL: a name (never a bracket, a literal or an operator)
// other than Values.
func formatNameIsData(name rawToken) bool {
	return rawTableNameTok(name) && !formatNameIsValues(name)
}

// insertFormatTailIsGrammar classifies what follows the name of a data
// format (any format but Values) in an INSERT, as ClickHouse 25.8 and 26.8
// were measured to read it. The tokenizer keeps all of it as one data token,
// so this is the only look the rewriter takes at it:
//
//   - nothing, or anything else, is row data: the server skips blanks and one
//     newline after the name by raw bytes and inserts the rest, so
//     `FORMAT CSV ; x`, `FORMAT CSV<LF>;hello`, `FORMAT CSV -- c<LF>abc` and a
//     non-breaking space before the data are all data, never a statement;
//   - a `;` directly after the name is a syntax error on the server; it is
//     accepted here only as a lone terminator;
//   - `PARALLEL WITH <statement>` and a `SETTINGS` clause are grammar, and
//     here the server's lexer decides, not raw bytes: it finds the keywords
//     past any whitespace it skips (the Unicode set included) and past
//     comments. The second statement of a PARALLEL WITH is executed, and
//     SETTINGS is parsed whenever the session's
//     allow_settings_after_format_in_insert is on, which the rewriter cannot
//     know.
//
// It reports the last two cases, which the caller refuses: text the server
// would parse and the rewriter did not judge. What the server's lexer skips
// before and between the keywords was measured too, and is narrower than a
// general SQL comment rule: `--` and `//` to the end of the line, `#` only
// when a space or `!` follows it, and a `/* … */` block (nested) only when it
// is closed. `#SKU`, a lone `#` and an unclosed `/*` are the first bytes of
// row data, and so is everything after them.
func insertFormatTailIsGrammar(tail string) bool {
	if strings.HasPrefix(tail, ";") {
		return !isClickHouseInsertWhitespace(tail[1:])
	}
	// skip returns the offset of the first byte at or after i that is neither
	// whitespace nor a comment the server's lexer skips.
	skip := func(i int) int {
		for i < len(tail) {
			rest := tail[i:]
			r, size := utf8.DecodeRuneInString(rest)
			switch {
			case isOpaqueSQLSpace(rest[0]):
				i++
			case r >= utf8.RuneSelf && isClickHouseUnicodeSpace(r):
				i += size
			case strings.HasPrefix(rest, "--"), strings.HasPrefix(rest, "//"),
				strings.HasPrefix(rest, "# "), strings.HasPrefix(rest, "#!"):
				end := strings.IndexByte(rest, '\n')
				if end < 0 {
					return len(tail)
				}
				i += end + 1
			case strings.HasPrefix(rest, "/*"):
				depth, j := 1, 2
				for j < len(rest) && depth > 0 {
					switch {
					case strings.HasPrefix(rest[j:], "/*"):
						depth++
						j += 2
					case strings.HasPrefix(rest[j:], "*/"):
						depth--
						j += 2
					default:
						j++
					}
				}
				if depth > 0 {
					return i // an unclosed block is data
				}
				i += j
			default:
				return i
			}
		}
		return i
	}
	// word returns the bare word at i, upper-cased, and the offset after it.
	word := func(i int) (string, int) {
		j := i
		for j < len(tail) && isOpaqueSQLWordPart(tail[j]) {
			j++
		}
		return strings.ToUpper(tail[i:j]), j
	}
	first, next := word(skip(0))
	if first == "SETTINGS" {
		return true
	}
	if first != "PARALLEL" {
		return false
	}
	second, _ := word(skip(next))
	return second == "WITH"
}

// formatNameIsValues reports a format name that is Values in any spelling.
// ClickHouse reads the name as an identifier and looks the format up
// case-insensitively, so `Values`, a quoted "Values" and vaLues all name the
// format whose rows are expressions it evaluates.
func formatNameIsValues(name rawToken) bool {
	return name.TokenType == "VALUES" || !isStringLiteralToken(name) && strings.EqualFold(name.Text, "Values")
}

// valuesDataStart returns the byte offset in sql from which ClickHouse reads
// an INSERT's inline rows as Values data, and a label for messages, or ok
// false when the statement has no inline rows. After `FORMAT Values` the data
// starts right after the format name; after VALUES ClickHouse's parser first
// skips comments, and the data starts at the first row's '('.
//
// Polyglot drops a comment in the data, or regenerates it, while ClickHouse
// reads it as row text: 25.8 refuses one after a row as unparsable data (26.8
// accepts most, but not a trailing block comment), and rewriter-grpc refuses
// every comment in the rows in dynamic mode (housegate/rewriter-go#75, #77).
// The opaque `(cols) SETTINGS …` form is checked from its SETTINGS keyword on
// instead (opaqueInsertTextStart), which covers its rows too.
// CheckParsedInFull therefore admits only whitespace between the data's
// tokens, in every mode. rewriter-grpc's static and no-rewrite modes forward
// the rows verbatim instead, comment included, so those modes differ: this
// engine refuses the statement there.
func valuesDataStart(ast AST, toks []rawToken) (start int, what string, ok bool) {
	if i := inlineFormatValues(ast, toks); i >= 0 {
		name := toks[i+1]
		return name.Span.End, "FORMAT " + name.Source + " data", true
	}
	if i := plainValuesRows(ast, toks); i >= 0 {
		return toks[i].Span.Start, "VALUES rows", true
	}
	return 0, "", false
}

// valuesDataTextError returns an error wrapping ErrNotParsedInFull when the
// text of sql from offset start holds anything but whitespace between or after
// its tokens, that is, a comment.
func valuesDataTextError(sql string, toks []rawToken, start int, what string) error {
	end := start
	for _, tok := range toks {
		if tok.Span.Start < end {
			continue
		}
		if !isClickHouseInsertWhitespace(sql[end:tok.Span.Start]) {
			return fmt.Errorf("%w: comment in %s: %q", ErrNotParsedInFull, what, excerpt(sql[end:]))
		}
		end = tok.Span.End
	}
	if !isClickHouseInsertWhitespace(sql[end:]) {
		return fmt.Errorf("%w: comment in %s: %q", ErrNotParsedInFull, what, excerpt(sql[end:]))
	}
	return nil
}
