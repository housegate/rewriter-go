package engine

import (
	"strings"
	"testing"
)

func TestExceedsNestingDepth(t *testing.T) {
	e := newTestEngine(t).(*polyglotEngine)
	deep := func(open, close string, n int) string {
		return strings.Repeat(open, n) + "1" + strings.Repeat(close, n)
	}
	cases := []struct {
		name string
		sql  string
		want bool
	}{
		{"flat", "SELECT 1", false},
		{"shallow", "SELECT f(g(h(x)))", false},
		{"large flat IN (depth 1)", "SELECT x IN (" + strings.Repeat("1,", 1000) + "1)", false},
		{"many sibling calls", "SELECT " + strings.Repeat("f(1), ", 500) + "1", false},
		{"at limit", "SELECT " + deep("(", ")", 100), false},
		{"over limit parens", "SELECT " + deep("(", ")", 101), true},
		{"over limit brackets", "SELECT " + deep("[", "]", 101), true},
		{"over limit braces", "SELECT " + deep("{", "}", 101), true},
		{"over limit mixed", "SELECT " + deep("([{", "}])", 34), true},
		{"deep parens in STRING literal do not count", "SELECT '" + strings.Repeat("(", 500) + "'", false},
		{"doubled-quote escape inside string", "SELECT 'O''" + strings.Repeat("(", 500) + "'", false},
		{"deep parens in a block comment do not count", "/* " + strings.Repeat("(", 500) + " */ SELECT 1", false},
		{"deep parens in a heredoc do not count", "SELECT $$" + strings.Repeat("(", 500) + "$$", false},
		// A quote inside a comment opens no literal: the nesting after it is
		// real and must be counted (F-f7bf255efa).
		{"quote in a block comment", "/* ' */ SELECT " + deep("(", ")", 300), true},
		{"quote in a nested block comment", "/* /* */ ' */ SELECT " + deep("(", ")", 300), true},
		{"quote in a -- comment", "-- '\nSELECT " + deep("(", ")", 300), true},
		{"quote in a # comment", "# '\nSELECT " + deep("(", ")", 300), true},
		{"quote in a // comment", "// '\nSELECT " + deep("(", ")", 300), true},
		{"backtick in a comment", "/* ` */ SELECT " + deep("(", ")", 300), true},
		{"quote in a heredoc", "SELECT $$'$$, " + deep("(", ")", 300), true},
		{"quote in a tagged heredoc", "SELECT $t$'$t$, " + deep("(", ")", 300), true},
		{"closers inside a string do not hide nesting", "SELECT " + strings.Repeat("(", 60) + "')))))))))'" + deep("(", ")", 60) + strings.Repeat(")", 60), true},
	}
	for _, c := range cases {
		if got := e.exceedsNestingDepth(c.sql, "clickhouse"); got != c.want {
			t.Errorf("%s: exceedsNestingDepth=%v want %v", c.name, got, c.want)
		}
	}
}

// The fast path needs no FFI: a statement with at most maxParseDepth opening
// bracket bytes is admitted without tokenizing, and one with more is not.
func TestOpeningBracketsWithinCap(t *testing.T) {
	for sql, want := range map[string]bool{
		"SELECT 1": true,
		"SELECT " + strings.Repeat("(", 100) + "1" + strings.Repeat(")", 100):  true,
		"SELECT " + strings.Repeat("(", 101) + "1" + strings.Repeat(")", 101):  false,
		"SELECT " + strings.Repeat("{", 101):                                   false,
		"SELECT '" + strings.Repeat("[", 101) + "'":                            false,
		"SELECT " + strings.Repeat("f(1), ", 60) + strings.Repeat("[1], ", 40): true,
	} {
		if got := openingBracketsWithinCap(sql); got != want {
			t.Errorf("openingBracketsWithinCap(%.30q) = %v, want %v", sql, got, want)
		}
	}
}

// A closer of another kind does not close a bracket: Polyglot skips the
// braces of a `{p:(…)}` parameter type while the enclosing brackets stay open
// on its parser stack, so counting `}` against `[` hid the nesting (review
// round 2 of F-f7bf255efa).
func TestExceedsNestingDepthCrossKindClosers(t *testing.T) {
	e := newTestEngine(t).(*polyglotEngine)
	chunk := strings.Repeat("[", 50) + "{p:(" + strings.Repeat("}", 52) + ")}, "
	sql := "SELECT " + strings.Repeat(chunk, 6) + "1" + strings.Repeat("]", 300)
	if !e.exceedsNestingDepth(sql, "clickhouse") {
		t.Fatal("cross-kind closers hid 300 levels of nesting")
	}
	if _, err := e.ParseOne(sql); err == nil {
		t.Fatal("ParseOne accepted the hidden nesting")
	}
}

func TestParseDeepNestingFailsOpen(t *testing.T) {
	e := newTestEngine(t) // skips when FFI absent
	// ~600-deep — far past the ~180 crash point. Must return an error, NOT crash.
	nest := strings.Repeat("(", 600) + "1" + strings.Repeat(")", 600)
	for _, sql := range []string{
		"SELECT ~" + nest,
		// A quote inside a leading comment used to hide the rest of the query
		// from the guard and crash the process in the FFI parser (F-f7bf255efa).
		"/* ' */ SELECT " + nest,
		"-- '\nSELECT " + nest,
		"# '\nSELECT " + nest,
		"SELECT $$'$$, " + nest,
	} {
		if _, err := e.ParseOne(sql); err == nil {
			t.Errorf("ParseOne deep-nest %.20q: err=nil, want guard error", sql)
		}
		if _, err := e.ParseGeneric(sql); err == nil {
			t.Errorf("ParseGeneric deep-nest %.20q: err=nil, want guard error", sql)
		}
		if _, err := e.DiffSQL(sql, "SELECT 1"); err == nil {
			t.Errorf("DiffSQL deep-nest %.20q: err=nil, want guard error", sql)
		}
	}
}
