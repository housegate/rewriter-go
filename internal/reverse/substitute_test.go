package reverse

import (
	"runtime"
	"strings"
	"testing"
)

func TestSubstituteIdent(t *testing.T) {
	cases := []struct{ in, target, repl, want string }{
		{"Database phys1 does not exist", "phys1", "logical1", "Database logical1 does not exist"},
		{"Database `phys1` missing", "phys1", "logical1", "Database logical1 missing"},
		// boundary: must not match inside a larger identifier.
		{"phys1x and xphys1", "phys1", "L", "phys1x and xphys1"},
		// two adjacent occurrences separated by one boundary char: both fire.
		{"phys1 phys1", "phys1", "L", "L L"},
		// no match → unchanged.
		{"nothing here", "phys1", "L", "nothing here"},
	}
	for _, c := range cases {
		if got := substituteIdent(c.in, c.target, c.repl); got != c.want {
			t.Errorf("substituteIdent(%q,%q)=%q want %q", c.in, c.target, got, c.want)
		}
	}
}

func TestSubstituteQualified(t *testing.T) {
	cases := []struct{ in, qualified, repl, want string }{
		// dotted dynamic table → ClickHouse backticks the table half.
		{"Table phys1.`logical1.t` does not exist", "phys1.logical1.t", "logical1.t", "Table logical1.t does not exist"},
		// plain qualified, no dot in table → optional backticks.
		{"Table phys1.events gone", "phys1.events", "logical1.events", "Table logical1.events gone"},
		{"Table `phys1`.`events` gone", "phys1.events", "logical1.events", "Table logical1.events gone"},
		// no dot in the qualified key → falls back to ident match.
		{"db phys1 here", "phys1", "logical1", "db logical1 here"},
	}
	for _, c := range cases {
		if got := substituteQualified(c.in, c.qualified, c.repl); got != c.want {
			t.Errorf("substituteQualified(%q,%q)=%q want %q", c.in, c.qualified, got, c.want)
		}
	}
}

func TestFlexibleSQLReplace(t *testing.T) {
	// verbatim hit → first occurrence replaced.
	got := flexibleSQLReplace("In scope SELECT 1 FROM phys.t", "SELECT 1 FROM phys.t", "SELECT 1 FROM t")
	if got != "In scope SELECT 1 FROM t" {
		t.Errorf("verbatim: %q", got)
	}
	// whitespace-flexible: error collapsed newlines/spaces vs single-spaced rewritten.
	got = flexibleSQLReplace("err: SELECT   1\nFROM phys.t !", "SELECT 1 FROM phys.t", "SELECT 1 FROM t")
	if got != "err: SELECT 1 FROM t !" {
		t.Errorf("flexible: %q", got)
	}
	// no match → unchanged.
	if got := flexibleSQLReplace("unrelated", "SELECT 1", "x"); got != "unrelated" {
		t.Errorf("nomatch: %q", got)
	}
}

// The whitespace-flexible match compiles a regex as large as the statement,
// so it runs only when it can match (the message is at least as long as the
// statement's shortest match) and the statement is within maxRemapSQL. A
// large failing statement with an ordinary error message must cost no more
// than reading it.
func TestFlexibleSQLReplaceCompilesNoRegexItCannotUse(t *testing.T) {
	allocated := func(f func()) uint64 {
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		f()
		runtime.ReadMemStats(&after)
		return after.TotalAlloc - before.TotalAlloc
	}
	const budget = 1 << 20
	token := "SELECT a FROM phys.t WHERE a = 1 "
	withinCap := strings.Repeat(token, maxRemapSQL/len(token)-1)
	overCap := strings.Repeat(token, 2*maxRemapSQL/len(token))
	for name, c := range map[string]struct{ msg, rewritten string }{
		"message shorter than the statement":  {"Code: 60. Unknown table phys.t", withinCap},
		"message one byte short":              {strings.Repeat("x", flexibleSQLMinMatch(withinCap)-1), withinCap},
		"statement over the cap":              {strings.Repeat("y", 3*maxRemapSQL), overCap},
		"statement over the cap, short error": {"Code: 60. Unknown table phys.t", overCap},
	} {
		var got string
		if n := allocated(func() { got = flexibleSQLReplace(c.msg, c.rewritten, "original") }); n > budget {
			t.Errorf("%s: allocated %d bytes, want at most %d", name, n, budget)
		}
		if got != c.msg {
			t.Errorf("%s: the message changed", name)
		}
	}

	// The match itself is unchanged: verbatim at any size, and flexible in
	// whitespace and case when the message can hold the statement.
	if got := flexibleSQLReplace("err: "+overCap+" !", overCap, "original"); got != "err: original !" {
		t.Errorf("verbatim over the cap: got %d bytes", len(got))
	}
	if got := flexibleSQLReplace("err: select\t1\n\nfrom PHYS.t !", "SELECT 1 FROM phys.t", "SELECT 1 FROM t"); got != "err: SELECT 1 FROM t !" {
		t.Errorf("flexible: %q", got)
	}
	if got := flexibleSQLReplace("SELECT 1 FROM phys.t", "SELECT  1   FROM\nphys.t", "SELECT 1 FROM t"); got != "SELECT 1 FROM t" {
		t.Errorf("message exactly the shortest match: %q", got)
	}
	for sql, want := range map[string]int{"": 0, "a": 1, " ": 1, "a  b": 3, " a\t\n b ": 5, "SELECT 1": 8} {
		if got := flexibleSQLMinMatch(sql); got != want {
			t.Errorf("flexibleSQLMinMatch(%q) = %d, want %d", sql, got, want)
		}
	}
}
