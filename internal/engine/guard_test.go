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
