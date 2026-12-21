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
	// A quoted name with a backslash is decoded by the server only.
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

// A session SET is text to the parser; the whole statement is the list, so a
// bare refused name between its separators is a value-less item.
func TestValuelessRefusedInSet(t *testing.T) {
	e := newTestEngine(t)
	for sql, want := range map[string]bool{
		"SET enable_streaming_queries":                          true,
		"SET enable_streaming_queries;":                         true,
		"SET max_threads = 1, enable_streaming_queries":         true,
		"SET enable_streaming_queries, max_threads = 1":         true,
		"SET max_threads = 1, user_dialect, max_block_size = 2": true,
		"SET SQL_a.b = 1, enable_streaming_queries":             true,
		"SET SQL_a.values = 1, enable_streaming_queries":        true,
		"SET SQL_a.format.b = 1, `enable_streaming_queries`":    true,
		"SET max_threads = 1":                                   false,
		"SET max_threads = 1, max_block_size = 2":               false,
		"SET log_comment = 'enable_streaming_queries'":          false,
		"SET max_threads = 1, final":                            false,
		"SET SQL_a.enable_streaming_queries = 1":                false,
		"SET profile":                                           false,
	} {
		toks, err := tokenizeRaw(e, sql)
		if err != nil {
			t.Fatalf("tokenize %q: %v", sql, err)
		}
		if got := valuelessRefusedInSet(toks); got != want {
			t.Errorf("valuelessRefusedInSet(%q) = %v, want %v", sql, got, want)
		}
	}
}
