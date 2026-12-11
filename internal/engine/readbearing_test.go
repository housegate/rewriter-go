package engine

import (
	"encoding/json"
	"testing"
)

// containsReadBearingNode counts an Identifier query parameter, bare or
// flattened into a qualified name, and a callable IN over one, so every
// unmodelled carrier holding one refuses (F-fde89b21c0).
func TestContainsReadBearingNodeCountsIdentifierParameters(t *testing.T) {
	e := newTestEngine(t)
	for _, c := range []struct {
		sql  string
		want bool
	}{
		{"SELECT in('guess', other_phys.{p:Identifier})", true},
		{"SELECT in('guess', {p:Identifier})", true},
		{"SELECT f(other_phys.{p:Identifier})", true},
		{"SELECT {p:Identifier}", true},
		{"SELECT `{p: Identifier}`", false},
		{"SELECT {p:String}", false},
		{"SELECT f(1, 'x')", false},
	} {
		ast, err := e.ParseOne(c.sql)
		if err != nil {
			t.Fatal(err)
		}
		var root map[string]any
		if err := json.Unmarshal(ast, &root); err != nil {
			t.Fatal(err)
		}
		exprs := root["select"].(map[string]any)["expressions"]
		if got := containsReadBearingNode(exprs); got != c.want {
			t.Errorf("%s: containsReadBearingNode = %v, want %v", c.sql, got, c.want)
		}
	}
}

func TestDescribeCallTargetIsLiteral(t *testing.T) {
	e := newTestEngine(t)
	for sql, want := range map[string]bool{
		"DESCRIBE TABLE numbers(10)":                    true,
		"DESC numbers()":                                true,
		"DESCRIBE numbers(-1, 'x', $$y$$)":              true,
		"DESCRIBE TABLE numbers(10) FORMAT JSON":        true,
		"DESCRIBE TABLE `view`(SELECT 1)":               false,
		"DESCRIBE TABLE `ViewExplain`('EXPLAIN', '')":   false,
		"DESCRIBE TABLE db.numbers(10)":                 false,
		"DESCRIBE TABLE numbers(1,)":                    false,
		"DESCRIBE TABLE numbers(-)":                     false,
		"DESCRIBE TABLE numbers(--1)":                   false,
		"DESCRIBE TABLE numbers(1 2)":                   false,
		"DESCRIBE TABLE numbers(a)":                     false,
		"DESCRIBE TABLE numbers((1))":                   false,
		"DESCRIBE TABLE numbers(1":                      false,
		"DESCRIBE TABLE numbers(1) SETTINGS a = (1)":    false,
		"DESCRIBE TABLE url('x' || (SELECT 1), 'CSV')":  false,
		"DESCRIBE TABLE numbers(1) /* ( */":             true,
		"DESCRIBE TABLE numbers(1, /* ) */ (SELECT 1))": false,
	} {
		if got := DescribeCallTargetIsLiteral(e, sql); got != want {
			t.Errorf("%s: DescribeCallTargetIsLiteral = %v, want %v", sql, got, want)
		}
	}
}
