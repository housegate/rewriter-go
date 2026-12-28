package engine

import (
	"errors"
	"fmt"
	"strings"
)

// ErrNotParsedInFull marks a statement Polyglot accepted without consuming
// all of it. The pinned Polyglot's ClickHouse dialect skips every token after
// the point where its grammar stops (parser.rs `parse`, "ClickHouse fallback:
// consume unconsumed tokens until semicolon/EOF"), discards a statement-level
// SETTINGS / FORMAT tail it does not model, and closes any bracket the input
// left open at end of input. The AST, and every SQL generated from it, then
// means something other than the input.
var ErrNotParsedInFull = errors.New("engine: parse: statement was not parsed in full")

// CheckParsedInFull returns nil when ast, which e.ParseOne produced for sql,
// accounts for the whole statement, and an error wrapping ErrNotParsedInFull
// otherwise. A tokenizer error is returned as is.
//
// Polyglot exposes no consumed position, so the check measures it:
//
//  1. Brackets. Every '(' '[' '{' token is closed by its own kind, in order,
//     before the end of the statement.
//  2. The final token. Cut sql just before its last token that is neither a
//     bracket nor a semicolon. If the cut text parses to a byte-identical AST,
//     that token did not contribute to the AST: the parser stopped at or
//     before it, or discarded it. The cut keeps every earlier token at its
//     offset, so the spans inside the two ASTs compare byte for byte.
//     Brackets are skipped because Polyglot closes an open bracket at end of
//     input, so removing a trailing ')' alone never changes the AST.
//     Zero-width tokens are skipped too: the tokenizer emits one at end of
//     input for the text after INSERT … FORMAT <name>, and cutting before it
//     would cut nothing.
//
// An INSERT … FORMAT <name> statement is checked only up to the format name:
// the rest is the data payload, which Polyglot does not model and
// GenerateInsert splices back verbatim. An INSERT … FORMAT Values <rows>,
// whose rows Polyglot parses like VALUES rows, is checked in full, and only
// whitespace may separate the tokens after the format name. Likewise only
// whitespace may separate the tokens of plain INSERT … VALUES rows, from the
// first row's '(' on, and the tokens of the opaque text of an INSERT whose
// column list is followed by SETTINGS, from that keyword on.
//
// `<statement> PARALLEL WITH <statement>` is refused whatever the first
// statement is (parallelWithStatement): Polyglot keeps the whole chain as the
// opaque text of a command node or a raw ALTER action, so the cut in step 2
// cannot see that the second statement was never read.
func CheckParsedInFull(e Engine, sql string, ast AST) error {
	toks, err := tokenizeRaw(e, sql)
	if err != nil {
		return err
	}
	// Polyglot skips semicolons ahead of the statement, while every scanner
	// that reads the statement's first tokens (the write classifier, the SHOW
	// / USE / SYSTEM head checks) would read the semicolon as its head.
	if len(toks) > 0 && toks[0].TokenType == "SEMICOLON" {
		return fmt.Errorf("%w: a semicolon precedes the statement", ErrNotParsedInFull)
	}
	if insertHasFormatClause(ast) {
		for i := len(toks) - 1; i >= 0; i-- {
			if toks[i].TokenType == "FORMAT" && i+1 < len(toks) {
				// A FORMAT Values data clause with no rows is the streamed
				// form (streamedValuesSQL). ClickHouse reads whatever
				// follows the format name as Values data, so only
				// whitespace may follow it: a comment there is not a
				// comment to ClickHouse, and rewriter-grpc refuses it too.
				if name := toks[i+1]; formatNameIsValues(name) &&
					!isClickHouseInsertWhitespace(sql[name.Span.End:]) {
					return fmt.Errorf("%w: text after a streamed FORMAT %s: %q",
						ErrNotParsedInFull, name.Source, excerpt(sql[name.Span.End:]))
				}
				if name := toks[i+1]; !formatNameIsValues(name) && insertFormatTailIsGrammar(sql[name.Span.End:]) {
					return fmt.Errorf("%w: statement grammar after FORMAT %s: %q",
						ErrNotParsedInFull, name.Source, excerpt(sql[name.Span.End:]))
				}
				toks = toks[:i+2]
				break
			}
		}
	}
	// Inline VALUES rows, after VALUES or FORMAT Values, parse into an AST
	// that drops the comments ClickHouse would read as row text
	// (valuesDataStart).
	// The opaque `(cols) SETTINGS …` text is checked from its SETTINGS
	// keyword on (opaqueInsertTextStart).
	if kind, kerr := NodeKind(ast); kerr == nil && kind == NodeInsert {
		if start, end, ok := opaqueInsertTextStart(sql, ast, toks); ok {
			if insertFormatTailIsGrammar(sql[end:]) {
				return fmt.Errorf("%w: statement grammar after the FORMAT clause: %q",
					ErrNotParsedInFull, excerpt(sql[end:]))
			}
			var text []rawToken
			for _, tok := range toks {
				if tok.Span.End <= end {
					text = append(text, tok)
				}
			}
			if err := valuesDataTextError(sql[:end], text, start, "opaque INSERT text"); err != nil {
				return err
			}
		} else if start, what, ok := valuesDataStart(ast, toks); ok {
			if err := valuesDataTextError(sql, toks, start, what); err != nil {
				return err
			}
		}
	}
	// The glued-'#' refusal (round 3 N1 / round 4 R3-1) is enforced here, over
	// exactly the tokens up to the AST-proven INSERT … FORMAT payload boundary
	// computed above. A non-INSERT statement keeps every token, so a bare
	// identifier Polyglot types FORMAT (`format` as a column, target or table
	// name) cannot exempt the rest of it.
	if herr := rejectHashGluedTokens(toks, len(toks)); herr != nil {
		return herr
	}
	if i := parallelWithStatement(toks); i >= 0 {
		return fmt.Errorf("%w: a second statement follows %q", ErrNotParsedInFull, excerpt(sql[toks[i].Span.Start:]))
	}
	for len(toks) > 0 && toks[len(toks)-1].TokenType == "SEMICOLON" {
		toks = toks[:len(toks)-1]
	}
	if err := checkBrackets(sql, toks); err != nil {
		return err
	}
	last := -1
	for i := len(toks) - 1; i >= 0; i-- {
		if !isBracketToken(toks[i].TokenType) && toks[i].Span.End > toks[i].Span.Start {
			last = i
			break
		}
	}
	if last <= 0 {
		return nil // no earlier token to cut back to
	}
	if !parsesAlike(e, sql[:toks[last].Span.Start], ast) {
		return nil
	}
	stop := firstIgnoredToken(e, sql, ast, toks[:last+1])
	return fmt.Errorf("%w: the parser stopped before %q", ErrNotParsedInFull, excerpt(sql[toks[stop].Span.Start:]))
}

// parallelWithStatement returns the index of the PARALLEL keyword of a
// `<statement> PARALLEL WITH <statement>` chain, or -1. ClickHouse runs every
// statement of the chain, and no handler models more than the first. An alias
// or a name spelled parallel may stand before a WITH modifier of its SELECT
// (`… FROM parallel WITH TOTALS`, `ORDER BY parallel WITH FILL`); none of the
// four modifier words starts a statement, so those are not chains. Neither is
// the target of an INSERT whose query starts with a WITH clause.
func parallelWithStatement(toks []rawToken) int {
	target := insertTargetName(toks)
	for i := 0; i+1 < len(toks); i++ {
		if i == target {
			continue
		}
		if !unquotedKeyword(toks[i], "PARALLEL") || !unquotedKeyword(toks[i+1], "WITH") {
			continue
		}
		if i+2 < len(toks) && unquotedKeyword(toks[i+2], "TOTALS", "ROLLUP", "CUBE", "FILL") {
			continue
		}
		return i
	}
	return -1
}

// insertTargetName returns the index of the table's own name in `INSERT INTO
// [TABLE] [db.]name`, or -1 when toks do not start that way.
func insertTargetName(toks []rawToken) int {
	i := 2
	if len(toks) <= i || !unquotedKeyword(toks[0], "INSERT") || !unquotedKeyword(toks[1], "INTO") {
		return -1
	}
	if unquotedKeyword(toks[i], "TABLE") && i+1 < len(toks) && rawTableNameTok(toks[i+1]) {
		i++
	}
	if i+2 < len(toks) && toks[i+1].TokenType == "DOT" {
		i += 2
	}
	if !rawTableNameTok(toks[i]) {
		return -1
	}
	return i
}

// unquotedKeyword reports whether tok spells one of words outside a string
// literal and a quoted identifier, in any case.
func unquotedKeyword(tok rawToken, words ...string) bool {
	if !opaqueKeyword(tok) {
		return false
	}
	for _, w := range words {
		if strings.EqualFold(tok.Text, w) {
			return true
		}
	}
	return false
}

// firstIgnoredToken finds, by binary search over the cut points of toks, the
// first token whose removal (with everything after it) leaves ast unchanged,
// then skips closing brackets, which Polyglot supplies itself at end of input.
// toks[len(toks)-1] is known to be ignored. The result names the stop point
// in the message only; it never decides whether the statement is refused.
func firstIgnoredToken(e Engine, sql string, ast AST, toks []rawToken) int {
	lo, hi := 1, len(toks)-1
	for lo < hi {
		mid := (lo + hi) / 2
		if parsesAlike(e, sql[:toks[mid].Span.Start], ast) {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	for hi < len(toks)-1 && isClosingBracket(toks[hi].TokenType) {
		hi++
	}
	return hi
}

// parsesAlike reports whether the cut statement cutSQL parses to the same AST
// as the full statement, whose ParseOne result is ast. ParseOne stores the
// original statement text in a command's "this", so a cut command's AST always
// differs from the full one by the cut token; a command is therefore also
// compared on the text Polyglot itself produced (PolyglotCommandSQL), which is
// what the parse gate compared before the ingestion decode, and only that text
// can show that Polyglot ignored the cut token.
func parsesAlike(e Engine, cutSQL string, ast AST) bool {
	cut, err := e.ParseOne(cutSQL)
	if err != nil {
		return false
	}
	if sameAST(cut, ast) {
		return true
	}
	if kind, err := NodeKind(ast); err != nil || kind != NodeCommand {
		return false
	}
	if ck, err := NodeKind(cut); err != nil || ck != NodeCommand {
		return false
	}
	a, aerr := PolyglotCommandSQL(cut)
	b, berr := PolyglotCommandSQL(ast)
	return aerr == nil && berr == nil && a == b
}

func checkBrackets(sql string, toks []rawToken) error {
	var open []rawToken
	for _, tk := range toks {
		switch tk.TokenType {
		case "L_PAREN", "L_BRACKET", "L_BRACE":
			open = append(open, tk)
		case "R_PAREN", "R_BRACKET", "R_BRACE":
			if len(open) == 0 || closerOf(open[len(open)-1].TokenType) != tk.TokenType {
				return fmt.Errorf("%w: unmatched %q before %q", ErrNotParsedInFull, tk.Text, excerpt(sql[tk.Span.Start:]))
			}
			open = open[:len(open)-1]
		}
	}
	if len(open) > 0 {
		tk := open[len(open)-1]
		return fmt.Errorf("%w: %q is never closed in %q", ErrNotParsedInFull, tk.Text, excerpt(sql[tk.Span.Start:]))
	}
	return nil
}

func closerOf(open string) string {
	switch open {
	case "L_PAREN":
		return "R_PAREN"
	case "L_BRACKET":
		return "R_BRACKET"
	}
	return "R_BRACE"
}

func isClosingBracket(t string) bool { return t == "R_PAREN" || t == "R_BRACKET" || t == "R_BRACE" }

func isBracketToken(t string) bool {
	return isClosingBracket(t) || t == "L_PAREN" || t == "L_BRACKET" || t == "L_BRACE"
}

// excerpt is the first 40 characters of s, for messages.
func excerpt(s string) string {
	const max = 40
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}
