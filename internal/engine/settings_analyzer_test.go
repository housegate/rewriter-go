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

// A refused setting written without a value is found in every settings list
// of a statement, each list on its own, and only two forms of the SETTINGS
// keyword open no list: SHOW [CHANGED] SETTINGS at the statement's head and
// the SETTINGS PROFILE of a profile statement.
func TestSettingsBackstopValuelessSettingsInEveryList(t *testing.T) {
	e := newTestEngine(t)
	const b = "allow_settings_after_format_in_insert"
	for sql, want := range map[string]string{
		// A column or alias spelled like a statement verb exempts nothing.
		"SELECT * FROM t AS changed SETTINGS " + b:                                         b,
		"SELECT * FROM t changed SETTINGS " + b:                                            b,
		"SELECT * FROM t AS show SETTINGS " + b:                                            b,
		"SELECT * FROM t AS replace SETTINGS " + b:                                         b,
		"SELECT * FROM t AS move SETTINGS " + b:                                            b,
		"SELECT * FROM t AS exists SETTINGS " + b:                                          b,
		"SELECT * FROM t AS create SETTINGS " + b:                                          b,
		"SELECT * FROM t AS alter SETTINGS " + b:                                           b,
		"SELECT * FROM t AS drop SETTINGS " + b:                                            b,
		"SELECT 1 AS changed SETTINGS " + b:                                                b,
		"CREATE TABLE t (changed UInt8) ENGINE = MergeTree ORDER BY changed SETTINGS " + b: b,
		// Every list of the statement.
		"SELECT * FROM (SELECT * FROM t SETTINGS max_threads = 1) SETTINGS " + b:                                                     b,
		"SELECT * FROM (SELECT * FROM t SETTINGS " + b + ") SETTINGS max_threads = 1":                                                b,
		"SELECT 1 FROM t SETTINGS max_threads = 1 UNION ALL SELECT 2 FROM t SETTINGS " + b:                                           b,
		"INSERT INTO t (a) SETTINGS max_threads = 1 SELECT a FROM t SETTINGS " + b:                                                   b,
		"INSERT INTO t (a) SETTINGS " + b + " SELECT a FROM t SETTINGS max_threads = 1":                                              b,
		"SELECT 1 AS settings FROM t SETTINGS " + b:                                                                                  b,
		"SELECT settings FROM t SETTINGS max_threads = 1, " + b:                                                                      b,
		"CREATE TABLE t (v Bool) ENGINE = MergeTree ORDER BY v SETTINGS index_granularity = 8192 AS (SELECT a FROM o) SETTINGS " + b: b,
		"CREATE SETTINGS PROFILE p SETTINGS " + b:                                                                                    b,
		"CREATE SETTINGS PROFILE p SETTINGS max_threads = 1, " + b:                                                                   b,
		// Items the walk does not read do not end it: every shape the server
		// was measured to accept in front of a bare name.
		"SELECT a FROM t SETTINGS SQL_a.b = 1, " + b:                        b,
		"SELECT a FROM t SETTINGS SQL_a.b.c = 1, " + b:                      b,
		"SELECT a FROM t SETTINGS SQL_a.`b` = 1, " + b:                      b,
		"SELECT a FROM t SETTINGS `SQL_a`.b = 1, " + b:                      b,
		"SELECT a FROM t SETTINGS http_response_headers = {'a': 'b'}, " + b: b,
		"SELECT a FROM t SETTINGS max_threads = DEFAULT, " + b:              b,
		"SELECT a FROM t SETTINGS max_threads = 0x2, " + b:                  b,
		"SELECT a FROM t SETTINGS log_comment = $$hi$$, " + b:               b,
		"SELECT a FROM t SETTINGS max_threads = -1, " + b:                   b,
		// A value the server rejects (a call, an array) ends the walk: the
		// statement is a syntax error there, so nothing after it is applied.
		"SELECT a FROM t SETTINGS x = f(1, 2), " + b:                                  "",
		"SELECT a FROM t SETTINGS y = [1, 2], " + b:                                   "",
		"SELECT a FROM t SETTINGS " + b + ", SQL_a.b = 1":                             b,
		"SELECT a FROM t SETTINGS SQL_a.b = 1, max_threads = 1, " + b + " FORMAT CSV": b,
		"SET SQL_a.b = 1, " + b:                                                       "",
		"INSERT INTO t (a) SETTINGS SQL_a.b = 1, " + b + " VALUES (1)":                b,
		"INSERT INTO t SETTINGS SQL_a.b = 1, " + b + " FORMAT CSV\n1":                 b,
		"CREATE TABLE n (a UInt8) ENGINE = Log SETTINGS SQL_a.b = 1, " + b:            b,
		"ALTER TABLE t DELETE WHERE a = 1 SETTINGS SQL_a.b = 1, " + b:                 b,
		// Every first item the server was measured to accept opens the list.
		"SELECT a FROM t SETTINGS \"max_threads\" = 1, " + b:                     b,
		"SELECT a FROM t SETTINGS `max_threads` = 1, " + b:                       b,
		"SELECT a FROM t SETTINGS `SQL_a`.`b` = 1, " + b:                         b,
		"SELECT a FROM t SETTINGS SQL_a . b = 1, " + b:                           b,
		"SELECT a FROM t SETTINGS /* c */ max_threads = 1, " + b:                 b,
		"SELECT a FROM t SETTINGS\n-- c\nmax_threads = 1, " + b:                  b,
		"SELECT a FROM t SETTINGS max_threads=1," + b:                            b,
		"SELECT a FROM t SETTINGS max_threads == 1, " + b:                        b,
		"SELECT a FROM t SETTINGS final, " + b:                                   b,
		"SELECT a FROM t SETTINGS " + b + " UNION ALL SELECT 1":                  b,
		"SELECT a FROM t SETTINGS " + b + " FORMAT TSV":                          b,
		"CREATE TABLE n (a UInt8) ENGINE = Log SETTINGS " + b + " AS (SELECT 1)": b,
		// A column, alias or table named settings is not followed by an item:
		// nothing after it is a setting, whatever it is spelled like.
		"SELECT settings AS cfg, user_dialect FROM t":                            "",
		"SELECT settings['lang'], user_dialect FROM t":                           "",
		"SELECT settings AS cfg, enable_streaming_queries FROM t":                "",
		"SELECT settings.a, user_dialect FROM t":                                 "",
		"SELECT t.settings, user_dialect FROM t":                                 "",
		"SELECT a AS settings FROM t ORDER BY a, enable_streaming_queries":       "",
		"SELECT a FROM t ORDER BY settings DESC, user_dialect":                   "",
		"SELECT a FROM t ORDER BY settings ASC, enable_streaming_queries":        "",
		"SELECT settings = 1, user_dialect FROM t":                               "",
		"SELECT settings + 1 AS s, user_dialect FROM t":                          "",
		"SELECT a FROM t WHERE settings IN (1, 2) ORDER BY a, user_dialect":      "",
		"SELECT a FROM t GROUP BY settings WITH TOTALS ORDER BY a, user_dialect": "",
		"SELECT count(settings), user_dialect FROM t":                            "",
		// A complete column definition or expression between the token and
		// the name is no item, so the walk ends before the name.
		"CREATE TABLE n (settings UInt8, a UInt8, user_dialect UInt8) ENGINE = Memory":           "",
		"CREATE TABLE n (settings UInt8, a UInt8, dynamic_disk_allow_x UInt8) ENGINE = Memory":   "",
		"CREATE TABLE n (settings UInt8, enable_streaming_queries UInt8) ENGINE = Memory":        "",
		"SELECT CAST((1,2,3) AS Tuple(settings UInt8, a UInt8, user_dialect UInt8))":             "",
		"SELECT CAST((1,2,3) AS Tuple(settings UInt8, a UInt8, enable_streaming_queries UInt8))": "",
		"SELECT settings cfg, a + 1, user_dialect FROM t":                                        "",
		"SELECT settings cfg, a + 1, enable_streaming_queries FROM t":                            "",
		"SELECT settings, a, user_dialect FROM t":                                                "",
		"SELECT settings s, a, user_dialect FROM t":                                              "",
		"SELECT settings cfg, f(a), user_dialect FROM t":                                         "",
		// Deliberately refused: after a table or column named settings, a
		// run of bare names (or `name = literal` pairs) separated by commas
		// reads exactly like a settings list, and it ends in a name spelled
		// like a refused setting that stands last in its clause.
		"SELECT a FROM settings s, user_dialect":                 "user_dialect",
		"SELECT a FROM settings s, t2, enable_streaming_queries": "enable_streaming_queries",
		// A name inside a value's brackets is not in item position.
		"SELECT a FROM t SETTINGS http_response_headers = {'t': 'enable_streaming_queries'}": "",
		"SELECT a FROM t SETTINGS x = f(1, enable_streaming_queries)":                        "",
		"SELECT a FROM t SETTINGS SQL_a.b = 1, max_threads = 1":                              "",
		"SELECT a, b FROM t SETTINGS max_threads = 1, max_block_size = 2":                    "",
		"SELECT settings, enable_streaming_queries FROM t":                                   "",
		// A refused setting that is not a Bool one cannot be written without
		// a value, so the ordinary words among those names are not reported
		// after a column, alias or table named settings.
		"SELECT settings, count() FROM db1.o GROUP BY settings ORDER BY settings":                   "",
		"SELECT settings FROM db1.settings profile":                                                 "",
		"SELECT settings FROM t ORDER BY settings":                                                  "",
		"SELECT t.settings, profile FROM t":                                                         "",
		"SELECT 1 AS settings, 2 AS profile":                                                        "",
		"INSERT INTO t (settings, profile) VALUES (1, 2)":                                           "",
		"CREATE TABLE db1.x (settings String, profile String) ENGINE = MergeTree ORDER BY settings": "",
		"SELECT 1 FROM settings format":                                                             "",
		"SELECT 1 SETTINGS profile":                                                                 "",
		"SELECT 1 SETTINGS max_threads = 1, database":                                               "",
		"SELECT 1 SETTINGS database = 'x'":                                                          "database",
		"SELECT 1 FROM settings ORDER BY 1 SETTINGS order = 'x'":                                    "order",
		// Deliberately refused: a table named settings whose alias is spelled
		// exactly like a Bool refused setting reads as that setting.
		"SELECT a FROM settings enable_streaming_queries": "enable_streaming_queries",
		// No list, or no refused name in it.
		"SHOW SETTINGS LIKE 'allow%'":                                                 "",
		"SHOW CHANGED SETTINGS":                                                       "",
		"SHOW SETTINGS PROFILES":                                                      "",
		"SHOW CREATE SETTINGS PROFILE profile":                                        "",
		"CREATE SETTINGS PROFILE profile SETTINGS max_threads = 1":                    "",
		"ALTER SETTINGS PROFILE p SETTINGS max_threads = 2":                           "",
		"DROP SETTINGS PROFILE IF EXISTS database":                                    "",
		"SELECT 1 AS settings FROM t":                                                 "",
		"SELECT settings, format FROM t":                                              "",
		"SELECT a AS settings, database FROM t":                                       "",
		"SELECT settings.format FROM t AS settings":                                   "",
		"SELECT format, database FROM t SETTINGS max_threads = 1, max_block_size = 2": "",
		"SELECT * FROM t SETTINGS max_threads = 1 FORMAT CSV":                         "",
		"INSERT INTO t (a) SETTINGS max_threads = 1 SELECT a, format FROM t":          "",
		"SELECT 1 AS show SETTINGS max_threads = 1":                                   "",
	} {
		name, hit := SettingsBackstop(e, sql)
		if hit != (want != "") || name != want {
			t.Errorf("SettingsBackstop(%q) = %q, %v; want %q", sql, name, hit, want)
		}
	}
}

// The guard against a walk that reads less than the server does: every item
// shape measured as accepted by ClickHouse 26.8.37.168 in a settings list
// must be an item to the walk, in first position and after another item, so
// that a bare refused name behind it is found.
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
	}
	for _, item := range items {
		for _, sql := range []string{
			"SELECT a FROM t SETTINGS " + item + ", " + b,
			"SELECT a FROM t SETTINGS max_block_size = 1, " + item + ", " + b,
			"SELECT a FROM t SETTINGS " + item + ", " + b + " FORMAT TSV",
			"INSERT INTO t (a) SETTINGS " + item + ", " + b + " VALUES (1)",
		} {
			if name, hit := SettingsBackstop(e, sql); !hit || name != b {
				t.Errorf("SettingsBackstop(%q) = %q, %v; want %q", sql, name, hit, b)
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
		if name, hit := SettingsBackstop(e, sql); !hit || name != b {
			t.Errorf("SettingsBackstop(%q) = %q, %v; want %q", sql, name, hit, b)
		}
	}
}
