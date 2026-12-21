package engine

import (
	"strings"
	"testing"
)

// The analyzer switch passes only with a true literal (user ruling
// 2026-10-01): the closed spelling list is compared on the raw lexeme.
func TestTrueLiteralSpelling(t *testing.T) {
	for src, want := range map[string]bool{
		"1": true, "true": true, "TRUE": true, "True": true, "'1'": true, "'true'": true, "'TRUE'": true,
		"0": false, "false": false, "'0'": false, "0x1": false, "+1": false, "1.0": false, "01": false,
		"'01'": false, "' 1'": false, "x'31'": false, "$$true$$": false, `'tr\x75e'`: false, "": false,
	} {
		if got := TrueLiteralSpelling(src); got != want {
			t.Errorf("TrueLiteralSpelling(%q) = %v, want %v", src, got, want)
		}
	}
}

func TestSettingsBackstopAnalyzer(t *testing.T) {
	e := newTestEngine(t)
	for sql, want := range map[string]bool{
		"SELECT 1 SETTINGS enable_analyzer = 1":                             false,
		"SELECT 1 SETTINGS enable_analyzer = true, max_threads = 1":         false,
		"SELECT 1 SETTINGS allow_experimental_analyzer = 'True' FORMAT TSV": false,
		"SELECT * FROM (SELECT 1 SETTINGS enable_analyzer = '1')":           false,
		"SELECT 1 SETTINGS enable_analyzer = 0":                             true,
		"SELECT 1 SETTINGS `enable_analyzer` = 0":                           true,
		"SELECT 1 SETTINGS enable_analyzer = 1 + 0":                         true,
		"SELECT 1 SETTINGS enable_analyzer = 0x1":                           true,
		"SELECT 1 SETTINGS enable_analyzer = -1":                            true,
		"SELECT 1 SETTINGS enable_analyzer =":                               true,
		"SELECT 1 SETTINGS legacy_column_name_of_tuple_literal = 0":         true,
		"SELECT 1 SETTINGS profile = 'default'":                             true,
	} {
		_, hit := SettingsBackstop(e, sql)
		if hit != want {
			t.Errorf("SettingsBackstop(%q) = %v, want %v", sql, hit, want)
		}
	}
}

// A refused setting written without a value is found from the parse, in
// every settings list the parser attaches to a statement and in every
// position of the list. The item shapes are the ones ClickHouse 26.8.37.168
// was measured to accept in front of a bare name. A statement Polyglot does
// not parse is refused before any setting rule runs, so only a parse that
// loses the name would be a miss.
func TestValuelessRefusedSettingFromTheParse(t *testing.T) {
	e := newTestEngine(t)
	const b = "enable_streaming_queries"
	check := func(sql, want string) {
		t.Helper()
		ast, err := e.ParseOne(sql)
		if err != nil {
			if want == "" {
				t.Errorf("ParseOne(%q): %v", sql, err)
			}
			return
		}
		name, hit, err := ValuelessRefusedSetting(ast)
		if err != nil || hit != (want != "") || name != want {
			t.Errorf("ValuelessRefusedSetting(%q) = %q, %v, %v; want %q", sql, name, hit, err, want)
		}
	}
	lists := []string{
		"SELECT a FROM t SETTINGS %s",
		"SELECT a FROM t ORDER BY a LIMIT 1 SETTINGS %s FORMAT TSV",
		"SELECT * FROM (SELECT a FROM t SETTINGS %s) AS s",
		"SELECT * FROM (SELECT a FROM t SETTINGS max_threads = 1) SETTINGS %s",
		"SELECT a FROM t SETTINGS %s UNION ALL SELECT 1",
		"SELECT 1 UNION ALL SELECT a FROM t SETTINGS %s",
		"WITH 1 AS x SELECT x SETTINGS %s",
		"INSERT INTO t SETTINGS %s VALUES (1)",
		"INSERT INTO t SETTINGS %s SELECT 1",
		"INSERT INTO t SELECT a FROM o SETTINGS %s",
		"INSERT INTO t (a) SELECT a FROM o SETTINGS %s",
		"CREATE TABLE n (a UInt8) ENGINE = MergeTree ORDER BY a SETTINGS %s",
		"CREATE TABLE n (a UInt8) ENGINE = Log SETTINGS %s AS (SELECT 1)",
		"CREATE TABLE n ENGINE = Memory AS SELECT a FROM o SETTINGS %s",
		"CREATE TABLE n (v Bool) ENGINE = MergeTree ORDER BY v SETTINGS index_granularity = 8192 AS (SELECT a FROM o) SETTINGS %s",
		"CREATE MATERIALIZED VIEW v ENGINE = MergeTree ORDER BY a SETTINGS %s AS SELECT a FROM o",
		"CREATE VIEW v AS SELECT a FROM o SETTINGS %s",
		// A column or alias spelled like a statement verb, or named settings.
		"SELECT * FROM t AS changed SETTINGS %s",
		"SELECT * FROM t AS show SETTINGS %s",
		"SELECT * FROM t AS replace SETTINGS %s",
		"SELECT 1 AS settings FROM t SETTINGS %s",
		"SELECT settings FROM t SETTINGS %s",
	}
	for _, list := range lists {
		for _, items := range []string{
			b,                       // alone
			b + ", max_threads = 1", // first
			"max_threads = 1, " + b, // last
			"max_threads = 1, " + b + ", max_block_size = 2", // middle
			"`" + b + "`",
		} {
			check(strings.Replace(list, "%s", items, 1), b)
		}
		check(strings.Replace(list, "%s", "max_threads = 1, max_block_size = 2", 1), "")
	}
	for _, item := range []string{
		"max_threads=1", "max_threads == 1", "max_threads = -1", "max_threads = 0x2", "max_threads = DEFAULT",
		"max_threads = 1.5e3", "log_comment = 'a'", "log_comment = $$hi$$", "final", "`max_threads` = 1",
		"\"max_threads\" = 1", "SQL_x = 1", "SQL_a.b = 1", "SQL_a.b.c = 1", "SQL_a.`b` = 1", "`SQL_a`.b = 1",
		"`SQL_a`.`b` = 1", "SQL_a . b = 1", "/* c */ max_threads = 1 /* c */", "\n-- c\nmax_threads = 1",
		"http_response_headers = {'a': 'b'}", "http_response_headers = {'a': 'b', 'c': 'd'}",
		"max_threads = {n:UInt64}", "use_query_cache = true", "log_comment = default",
		// A clause keyword as a part of a dotted name is a name part.
		"SQL_a.values = 1", "SQL_a.with = 1", "SQL_a.select.b = 1", "SQL_a.format.b = 1", "SQL_a.from = 1",
		"SQL_a.where = 1", "SQL_a.settings = 1", "SQL_a.union = 1", "SQL_a.as = 1", "SQL_a.`x y` = 1",
		"SQL_a.1b = 1", "SQL_format = 1",
		"SQL_x = NULL", "SQL_x = +1", "SQL_x = 1.5", "SQL_x = inf", "SQL_x = -inf", "SQL_x = x'41'",
		// An array or a tuple, which the server takes for a param_ name.
		"param_x = [1, 2]", "param_x = (1, 2)", "`param_x` = [1, 2]", "param_a.b = [1, 2]", "param_x = [[1], (2, 3)]",
		"param_x = []", "param_x = ()", "param_x = [1, {'a': 'b'}]", "param_x = ((1, 2), [3])", "param_x = [NULL, true]",
	} {
		for _, list := range []string{
			"SELECT a FROM t SETTINGS %s",
			"INSERT INTO t SELECT a FROM o SETTINGS %s",
			"CREATE TABLE n (a UInt8) ENGINE = Log SETTINGS %s",
		} {
			check(strings.Replace(list, "%s", item+", "+b, 1), b)
			check(strings.Replace(list, "%s", b+", "+item, 1), b)
		}
	}
	// The parse has decoded a quoted name's escapes; a name that still holds
	// a backslash is refused as a safeguard.
	check("SELECT 1 SETTINGS `enable_streaming\\_queries`", "enable_streaming\\_queries")
	check("SELECT 1 SETTINGS `\\Nenable_streaming_queries`", b)
	// No settings list, whatever the words are spelled like; a list without a
	// refused bare name; a refused name the server rejects without a value.
	for _, sql := range []string{
		"SELECT settings cfg, t.a, user_dialect AS lang FROM o AS t",
		"SELECT settings cfg, t.a, user_dialect, a + 1 FROM o AS t",
		"SELECT settings s, user_dialect UNION ALL SELECT 1, 2",
		"SELECT a FROM settings s, user_dialect",
		"SELECT a FROM settings s, t2, enable_streaming_queries",
		"SELECT a FROM settings enable_streaming_queries",
		"SELECT settings AS cfg, user_dialect FROM t",
		"SELECT settings['lang'], user_dialect FROM t",
		"SELECT settings.a, user_dialect FROM t",
		"SELECT a AS settings FROM t ORDER BY a, enable_streaming_queries",
		"SELECT a FROM t ORDER BY settings DESC, user_dialect",
		"SELECT settings = 1, user_dialect FROM t",
		"SELECT count(settings), user_dialect FROM t",
		"SELECT settings, enable_streaming_queries FROM t",
		"SELECT settings, count() FROM db1.o GROUP BY settings ORDER BY settings",
		"SELECT settings FROM db1.settings profile",
		"CREATE TABLE n (settings UInt8, a UInt8, user_dialect UInt8) ENGINE = Memory",
		"CREATE TABLE n (settings UInt8, enable_streaming_queries UInt8) ENGINE = Memory",
		"SELECT CAST((1,2,3) AS Tuple(settings UInt8, a UInt8, user_dialect UInt8))",
		"INSERT INTO t (settings, profile) VALUES (1, 2)",
		"SELECT a FROM t SETTINGS http_response_headers = {'t': 'enable_streaming_queries'}",
		"SELECT a FROM t SETTINGS log_comment = 'enable_streaming_queries'",
		"SELECT a FROM t SETTINGS max_threads = 1, final",
		"SELECT 1 SETTINGS profile",
		"SELECT 1 SETTINGS max_threads = 1, database",
		"SELECT 1 SETTINGS format",
	} {
		check(sql, "")
	}
}

// The guard against a walk that reads less than the server does, for text the
// parser keeps as text: every item shape measured as accepted by ClickHouse
// 26.8.37.168 in a settings list must be an item to the walk, in first
// position and after another item, so that a bare refused name behind it is
// found. TestValuelessRefusedSettingFromTheParse holds the same shapes for
// the statements the parser models.
func TestValuelessWalkReadsEveryItemTheServerAccepts(t *testing.T) {
	e := newTestEngine(t)
	const b = "enable_streaming_queries"
	items := []string{
		"max_threads = 1",
		"max_threads=1",
		"max_threads == 1",
		"max_threads = -1",
		"max_threads = 0x2",
		"max_threads = DEFAULT",
		"max_threads = 1.5e3",
		"log_comment = 'a'",
		"log_comment = $$hi$$",
		"final",
		"`max_threads` = 1",
		"\"max_threads\" = 1",
		"SQL_x = 1",
		"SQL_a.b = 1",
		"SQL_a.b.c = 1",
		"SQL_a.`b` = 1",
		"`SQL_a`.b = 1",
		"`SQL_a`.`b` = 1",
		"SQL_a . b = 1",
		"/* c */ max_threads = 1 /* c */",
		"\n-- c\nmax_threads = 1",
		"http_response_headers = {'a': 'b'}",
		"http_response_headers = {'a': 'b', 'c': 'd'}",
		"max_threads = {n:UInt64}",
		"use_query_cache = true",
		"log_comment = default",
		// A clause keyword as a part of a dotted name is a name part.
		"SQL_a.values = 1",
		"SQL_a.with = 1",
		"SQL_a.select.b = 1",
		"SQL_a.format.b = 1",
		"SQL_a.from = 1",
		"SQL_a.where = 1",
		"SQL_a.settings = 1",
		"SQL_a.union = 1",
		"SQL_a.as = 1",
		"SQL_a.`x y` = 1",
		"SQL_a.1b = 1",
		"SQL_format = 1",
		// Values.
		"SQL_x = DEFAULT",
		"SQL_x = NULL",
		"SQL_x = +1",
		"SQL_x = 1.5",
		"SQL_x = inf",
		"SQL_x = -inf",
		"SQL_x = x'41'",
		"SQL_x = true",
		// An array or a tuple, which the server takes for a param_ name.
		"param_x = [1, 2]",
		"param_x = (1, 2)",
		"`param_x` = [1, 2]",
		"\"param_x\" = (1, 2)",
		"param_a.b = [1, 2]",
		"param_x = [[1], (2, 3)]",
		"param_x = []",
		"param_x = ()",
		"param_x = [1, {'a': 'b'}]",
		"param_x = ((1, 2), [3])",
		"param_x = [NULL, true]",
	}
	for _, item := range items {
		for _, sql := range []string{
			"SELECT a FROM t SETTINGS " + item + ", " + b,
			"SELECT a FROM t SETTINGS max_block_size = 1, " + item + ", " + b,
			"SELECT a FROM t SETTINGS " + item + ", " + b + " FORMAT TSV",
			"INSERT INTO t (a) SETTINGS " + item + ", " + b + " VALUES (1)",
			"EXPLAIN SELECT a FROM t SETTINGS " + item + ", " + b,
			"DESCRIBE TABLE t SETTINGS " + item + ", " + b + " FORMAT TSV",
			"DELETE WHERE a = 1 SETTINGS " + item + ", " + b,
		} {
			if name, hit, err := ValuelessRefusedSettingInText(e, sql); err != nil || !hit || name != b {
				t.Errorf("ValuelessRefusedSettingInText(%q) = %q, %v, %v; want %q", sql, name, hit, err, b)
			}
		}
	}
	// What may follow a bare last item, as measured.
	for _, tail := range []string{"", ";", " FORMAT TSV", " UNION ALL SELECT 1", " INTERSECT SELECT 1", " EXCEPT SELECT 1",
		" INTO OUTFILE 'x'", " PARALLEL WITH SELECT 1", " SETTINGS max_threads = 1", ") AS s", " SELECT 1", " WITH 1 AS x SELECT x",
		" VALUES (1)", " (SELECT 1)", " COMMENT 'x'", " AS SELECT 1", " AS (SELECT 1)", " EMPTY AS SELECT 1"} {
		sql := "X SETTINGS max_threads = 1, " + b + tail
		if strings.HasPrefix(tail, ")") {
			sql = "SELECT * FROM (SELECT 1 SETTINGS max_threads = 1, " + b + tail
		}
		if name, hit, err := ValuelessRefusedSettingInText(e, sql); err != nil || !hit || name != b {
			t.Errorf("ValuelessRefusedSettingInText(%q) = %q, %v, %v; want %q", sql, name, hit, err, b)
		}
	}
}

// In kept text the walk reads each settings list on its own; the SHOW
// SETTINGS forms and the SETTINGS PROFILE of a profile statement open none;
// and a table named settings followed by names that read like a list is
// taken for one.
func TestValuelessRefusedSettingInText(t *testing.T) {
	e := newTestEngine(t)
	const b = "enable_streaming_queries"
	for sql, want := range map[string]string{
		"EXPLAIN SELECT a FROM t SETTINGS " + b:                                               b,
		"EXPLAIN SELECT a FROM (SELECT a FROM t SETTINGS " + b + ") SETTINGS max_threads = 1": b,
		"SETTINGS max_threads = 1 SELECT a FROM t SETTINGS " + b:                              b,
		"SETTINGS " + b + " (SELECT 1)":                                                       b,
		"RENAME TABLE a TO b SETTINGS " + b:                                                   b,
		"DELETE WHERE a = 1 SETTINGS max_threads = 1, " + b:                                   b,
		"EXPLAIN SELECT a FROM t AS show SETTINGS " + b:                                       b,
		"EXPLAIN SELECT a FROM t SETTINGS max_threads = 1, final":                             "",
		"EXPLAIN SELECT a FROM t SETTINGS log_comment = '" + b + "'":                          "",
		"EXPLAIN SELECT settings cfg, a + 1, user_dialect FROM t":                             "",
		"EXPLAIN SELECT settings AS cfg, user_dialect FROM t":                                 "",
		"DESCRIBE (SELECT settings, count() FROM t GROUP BY settings ORDER BY settings)":      "",
		"SHOW SETTINGS LIKE 'allow%'":                                                         "",
		"SHOW CHANGED SETTINGS":                                                               "",
		"CREATE SETTINGS PROFILE p SETTINGS max_threads = 1":                                  "",
		"DROP SETTINGS PROFILE IF EXISTS p":                                                   "",
		// The list between an INSERT's target and its query: FROM ends an
		// item there, in front of a FROM-first query, and nowhere else.
		"INSERT INTO t SETTINGS " + b + " FROM o SELECT a":                                              b,
		"INSERT INTO t SETTINGS max_threads = 1, " + b + " FROM o SELECT a":                             b,
		"SETTINGS " + b + " FROM o SELECT a":                                                            b,
		"SETTINGS param_x = [1], " + b + " (SELECT 1)":                                                  b,
		"INSERT INTO settings (a) SETTINGS " + b + " FROM o SELECT a":                                   b,
		"INSERT INTO t SETTINGS max_threads = 1 FROM o SELECT a":                                        "",
		"INSERT INTO t SETTINGS max_threads = 1 SELECT a FROM o SETTINGS max_threads = 1, final FROM x": "",
		"EXPLAIN SELECT settings s, user_dialect FROM t":                                                "",
		"EXPLAIN SELECT a FROM t SETTINGS param_x = [1, 2], " + b:                                       b,
		"DELETE WHERE a = 1 SETTINGS param_x = (1, 2), " + b:                                            b,
		// Over-refused: no parse tells this table from the clause keyword.
		"EXPLAIN SELECT a FROM settings s, user_dialect": "user_dialect",
	} {
		if name, hit, err := ValuelessRefusedSettingInText(e, sql); err != nil || hit != (want != "") || name != want {
			t.Errorf("ValuelessRefusedSettingInText(%q) = %q, %v, %v; want %q", sql, name, hit, err, want)
		}
	}
}

// The assignment rule is unchanged by a value-less item: a refused name is
// reported by SettingsBackstop only where `=` follows it.
func TestSettingsBackstopNeedsAnAssignment(t *testing.T) {
	e := newTestEngine(t)
	for sql, want := range map[string]string{
		"SELECT 1 SETTINGS database = 'x'":                         "database",
		"SELECT 1 FROM settings ORDER BY 1 SETTINGS order = 'x'":   "order",
		"SELECT 1 SETTINGS SQL_a.select = 1":                       "select",
		"SELECT 1 SETTINGS enable_streaming_queries":               "",
		"SELECT a FROM settings s, user_dialect":                   "",
		"SHOW SETTINGS LIKE 'allow%'":                              "",
		"CREATE SETTINGS PROFILE profile SETTINGS max_threads = 1": "",
	} {
		if name, hit := SettingsBackstop(e, sql); hit != (want != "") || name != want {
			t.Errorf("SettingsBackstop(%q) = %q, %v; want %q", sql, name, hit, want)
		}
	}
}

// A session SET is text to the parser and a list from its first word on. The
// walk reads it like any kept text, also where the SET follows PARALLEL WITH
// and where PARALLEL ends the list.
func TestValuelessRefusedSettingInSet(t *testing.T) {
	e := newTestEngine(t)
	const b = "enable_streaming_queries"
	for sql, want := range map[string]string{
		"SET " + b:                       b,
		"SET " + b + ";":                 b,
		"SET max_threads = 1, " + b:      b,
		"SET " + b + ", max_threads = 1": b,
		"SET max_threads = 1, user_dialect, max_block_size = 2":                                         "user_dialect",
		"SET SQL_a.b = 1, " + b:                                                                         b,
		"SET SQL_a.values = 1, " + b:                                                                    b,
		"SET SQL_a.format.b = 1, `" + b + "`":                                                           b,
		"SET " + b + " PARALLEL WITH SET max_threads = 1":                                               b,
		"SET max_threads = 1, " + b + " PARALLEL WITH SET max_threads = 1":                              b,
		"SET SQL_a.b = 1, " + b + " PARALLEL WITH SET max_threads = 1":                                  b,
		"SET SQL_a.values = 1, " + b + " PARALLEL WITH SET max_threads = 1":                             b,
		"SET SQL_a.format.b = 1, " + b + " PARALLEL WITH SET max_threads = 1":                           b,
		"SET http_response_headers = {'a': 'b'}, " + b + " PARALLEL WITH SET max_threads = 1":           b,
		"SET final, " + b + " PARALLEL WITH SET max_threads = 1":                                        b,
		"SET max_threads == 1, " + b + " PARALLEL WITH SET max_threads = 1":                             b,
		"SET max_threads = DEFAULT, " + b + " PARALLEL WITH SET max_threads = 1":                        b,
		"SET log_comment = $$hi$$, " + b + " PARALLEL WITH SET max_threads = 1":                         b,
		"SET param_x = [1, 2], " + b:                                                                    b,
		"SET param_x = (1, 2), " + b:                                                                    b,
		"SET `param_x` = [1, 2], " + b:                                                                  b,
		"SET \"param_x\" = (1, 2), " + b:                                                                b,
		"SET param_a.b = [1, 2], " + b:                                                                  b,
		"SET param_x = [1, 2], " + b + " PARALLEL WITH SET max_threads = 1":                             b,
		"SET param_x = [1, 2], max_threads = 1":                                                         "",
		"SET param_x = [" + b + "]":                                                                     "",
		"SET param_x = -[1], " + b:                                                                      "",
		"SET max_threads = 1 PARALLEL WITH SET " + b:                                                    b,
		"SET max_threads = 1 PARALLEL WITH SET " + b + ", max_threads = 1":                              b,
		"SET max_threads = 1 PARALLEL WITH SET max_threads = 2 PARALLEL WITH SET max_threads = 3, " + b: b,
		"SET " + b + " PARALLEL WITH SELECT 1":                                                          b,
		"USE db1 PARALLEL WITH SET " + b:                                                                b,
		"SET max_threads = 1":                                                                           "",
		"SET max_threads = 1, max_block_size = 2":                                                       "",
		"SET log_comment = '" + b + "'":                                                                 "",
		"SET max_threads = 1, final":                                                                    "",
		"SET SQL_a." + b + " = 1":                                                                       "",
		"SET profile":                                                                                   "",
		"SET max_threads = 1 PARALLEL WITH SET max_block_size = 2":                                      "",
		"SELECT a AS set, " + b + " FROM t":                                                             "",
		"SELECT set, " + b + " FROM t":                                                                  "",
		"ALTER TABLE t UPDATE set = 1 WHERE " + b:                                                       "",
	} {
		if name, hit, err := ValuelessRefusedSettingInText(e, sql); err != nil || hit != (want != "") || name != want {
			t.Errorf("ValuelessRefusedSettingInText(%q) = %q, %v, %v; want %q", sql, name, hit, err, want)
		}
	}
}
