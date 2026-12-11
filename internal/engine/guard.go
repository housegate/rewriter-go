package engine

import "encoding/json"

// maxParseDepth bounds bracket nesting handed to the polyglot parser. The Rust
// recursive-descent parser overflows its stack (SIGSEGV during the FFI call,
// which Go cannot recover) on deeply-nested input — empirically around depth ~180
// on darwin/arm64 in earlier Polyglot releases. We cap well below that:
// legitimate SQL essentially never nests expression brackets past ~40, and an
// over-cap statement is a parse error (the engine returns an error and the
// handlers answer SyntaxError). Lower this if a platform with a smaller stack is
// found to crash below it.
const maxParseDepth = 100

// exceedsNestingDepth reports whether sql nests (), [] or {} brackets deeper
// than maxParseDepth as Polyglot's own lexer (for the given dialect) reads it,
// so brackets inside string literals, quoted identifiers, heredocs and comments
// do not count and nothing the lexer reads as a bracket is hidden from the
// count.
//
// An earlier byte scanner tried to mirror the lexer's literal rules and did
// not know its comment forms: a quote inside a comment (`/* ' */`, `-- '`,
// `# '`, `// '`) or a heredoc (`$$'$$`) made it treat the rest of the query as
// one string at depth 0 and pass arbitrary nesting to the FFI parser
// (F-f7bf255efa). Counting the lexer's own bracket tokens leaves no such
// divergence.
//
// The lexer is iterative (it does not recurse on nesting), so tokenizing is
// safe on any input. Fast path: openingBracketsWithinCap admits a statement
// without the FFI call. Depth is a stack of open brackets, popped only by a
// closer of the same kind. Fails closed: a tokenize or decode error reports
// the statement as too deep.
func (e *polyglotEngine) exceedsNestingDepth(sql, dialect string) bool {
	if openingBracketsWithinCap(sql) {
		return false
	}
	raw, err := e.c.Tokenize(sql, dialect)
	if err != nil {
		return true
	}
	var toks []struct {
		TokenType string `json:"token_type"`
	}
	if err := json.Unmarshal(raw, &toks); err != nil {
		return true
	}
	// A closer pops only a matching opener. Polyglot skips the braces of a
	// `{p:(…)}` parameter type while the enclosing ( / [ stay open on its
	// parser stack, so a shared counter let `}` cancel `[` and hid the
	// nesting. An unmatched closer is ignored, which can only over-count.
	stack := make([]string, 0, maxParseDepth+1)
	for _, t := range toks {
		switch t.TokenType {
		case "L_PAREN", "L_BRACKET", "L_BRACE":
			stack = append(stack, t.TokenType)
			if len(stack) > maxParseDepth {
				return true
			}
		case "R_PAREN", "R_BRACKET", "R_BRACE":
			if n := len(stack); n > 0 && stack[n-1] == "L_"+t.TokenType[2:] {
				stack = stack[:n-1]
			}
		}
	}
	return false
}

// openingBracketsWithinCap is exceedsNestingDepth's FFI-free fast path: a
// statement with at most maxParseDepth opening bracket bytes in total cannot
// nest deeper than the cap however it lexes.
func openingBracketsWithinCap(sql string) bool {
	openers := 0
	for i := 0; i < len(sql); i++ {
		switch sql[i] {
		case '(', '[', '{':
			openers++
		}
	}
	return openers <= maxParseDepth
}
