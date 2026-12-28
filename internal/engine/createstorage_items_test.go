package engine

import "testing"

// An ENGINE or SETTINGS clause is read from either property list of a CREATE
// TABLE, and a SETTINGS item the policy cannot name is an error.
func TestCreateTableStorageReadsEveryPropertyList(t *testing.T) {
	const (
		eng     = `{"engine_property":{"this":{"identifier":{"name":"URL"}}}}`
		setting = `{"settings_property":{"expressions":[{"eq":{"left":{"column":{"name":{"name":"disk"}}},"right":{}}}]}}`
	)
	for _, key := range []string{"properties", "post_table_properties"} {
		engines, settings, ok, err := CreateTableStorage(nil, AST(`{"create_table":{"`+key+`":[`+eng+`,`+setting+`]}}`))
		if err != nil || !ok || len(engines) != 1 || engines[0].Name != "URL" || len(settings) != 1 || settings[0] != "disk" {
			t.Errorf("%s: engines=%v settings=%v ok=%v err=%v", key, engines, settings, ok, err)
		}
	}
	for _, item := range []string{
		`1`, `{"literal":{}}`, `{"eq":{"left":{"literal":{}}}}`,
		`{"eq":{"left":{"column":{"name":{"name":"disk"},"table":{"name":"a"}}}}}`,
	} {
		ast := AST(`{"create_table":{"properties":[{"settings_property":{"expressions":[` + item + `]}}]}}`)
		if _, _, _, err := CreateTableStorage(nil, ast); err == nil {
			t.Errorf("SETTINGS item %s: no error", item)
		}
	}
}

func TestOnlyComments(t *testing.T) {
	for s, want := range map[string]bool{
		"": true, " \n": true, "/**/": true, "/***/": true, "/* a */ -- b": true, "-- a\n/* b */": true,
		"/*/": false, "/*/*/": true, "/* /* */ */": false, "/*": false, "/* a */ x": false,
	} {
		if got := onlyComments(s); got != want {
			t.Errorf("onlyComments(%q) = %v, want %v", s, got, want)
		}
	}
}
