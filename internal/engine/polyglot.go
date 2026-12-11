package engine

import (
	"encoding/json"
	"fmt"

	polyglot "github.com/tobilg/polyglot/packages/go"
)

const dialect = "clickhouse"

type polyglotEngine struct {
	c *polyglot.Client
}

// NewPolyglot loads the FFI lib. If libPath is "", OpenDefault is used
// (honours POLYGLOT_SQL_FFI_PATH and local build dirs).
func NewPolyglot(libPath string) (Engine, error) {
	var (
		c   *polyglot.Client
		err error
	)
	if libPath == "" {
		c, err = polyglot.OpenDefault()
	} else {
		c, err = polyglot.Open(libPath)
	}
	if err != nil {
		return nil, fmt.Errorf("engine: open polyglot: %w", err)
	}
	return &polyglotEngine{c: c}, nil
}

func (e *polyglotEngine) ParseOne(sql string) (AST, error) {
	if e.exceedsNestingDepth(sql, dialect) {
		return nil, fmt.Errorf("engine: parse: input bracket nesting exceeds limit %d", maxParseDepth)
	}
	ast, err := e.parseStatement(sql)
	if err != nil {
		return nil, err
	}
	// Every quoted identifier leaves the engine carrying the name ClickHouse
	// resolves (decodeASTIdentifiers), so no caller compares Polyglot's
	// partially decoded spelling.
	decoded, err := decodeASTIdentifiers(e, sql, AST(ast))
	if err != nil {
		return nil, err
	}
	// A function call Polyglot would print under another name keeps the
	// client's spelling (restoreFunctionSpellings), so every generator and
	// every fidelity gate sees the call ClickHouse will execute.
	restored, err := restoreFunctionSpellings(e, sql, decoded)
	if err != nil {
		return nil, err
	}
	// A view column's COMMENT, which Polyglot's view-column parser drops, is
	// recorded on its column_def (restoreViewColumnComments) and printed
	// back by Generate.
	return restoreViewColumnComments(e, sql, restored)
}

// parseStatement runs the ClickHouse-dialect parse. A streamed
// `INSERT … FORMAT Values`, which the pinned Polyglot refuses, is parsed
// through a same-length stand-in format name and gets the client's name back
// (streamedValuesSQL); every other statement, and every failure, is Polyglot's
// own answer.
func (e *polyglotEngine) parseStatement(sql string) (AST, error) {
	ast, err := e.c.ParseOne(sql, dialect)
	if err == nil {
		return AST(ast), nil
	}
	parseErr := fmt.Errorf("engine: parse: %w", err)
	standIn, spelling, ok := streamedValuesSQL(e, sql)
	if !ok {
		return nil, parseErr
	}
	alt, altErr := e.c.ParseOne(standIn, dialect)
	if altErr != nil {
		return nil, parseErr
	}
	return restoreStreamedValuesFormat(AST(alt), spelling)
}

func (e *polyglotEngine) ParseGeneric(sql string) (AST, error) {
	if e.exceedsNestingDepth(sql, "generic") {
		return nil, fmt.Errorf("engine: parse(generic): input bracket nesting exceeds limit %d", maxParseDepth)
	}
	ast, err := e.c.ParseOne(sql, "generic")
	if err != nil {
		return nil, fmt.Errorf("engine: parse(generic): %w", err)
	}
	return decodeASTIdentifiers(e, sql, AST(ast))
}

// Generate takes a single-statement AST (from ParseOne / RenameTables /
// QualifyTables — all produce single objects). The polyglot Generate call
// expects an array, so we wrap and unwrap.
func (e *polyglotEngine) Generate(ast AST) (string, error) {
	out, err := e.c.Generate(wrapArray(ast), dialect)
	if err != nil {
		return "", fmt.Errorf("engine: generate: %w", err)
	}
	if len(out) == 0 {
		return "", fmt.Errorf("engine: generate returned no statements")
	}
	return appendViewColumnComments(e, ast, out[0])
}

// RenameTables applies the table-name mapping. The polyglot SDK expects and
// returns an array; we wrap the input and unwrap element [0] on the way out.
func (e *polyglotEngine) RenameTables(ast AST, mapping map[string]string) (AST, error) {
	out, err := e.c.RenameTables(wrapArray(ast), mapping, polyglot.RenameTablesOptions{})
	if err != nil {
		return nil, fmt.Errorf("engine: rename tables: %w", err)
	}
	elem, err := unwrapArray(out)
	if err != nil {
		return nil, fmt.Errorf("engine: rename tables: %w", err)
	}
	return elem, nil
}

// QualifyTables qualifies unqualified table references with the given database.
// Same wrap/unwrap as RenameTables.
func (e *polyglotEngine) QualifyTables(ast AST, db string) (AST, error) {
	out, err := e.c.QualifyTables(wrapArray(ast), polyglot.QualifyTablesOptions{Dialect: dialect, DB: db})
	if err != nil {
		return nil, fmt.Errorf("engine: qualify tables: %w", err)
	}
	elem, err := unwrapArray(out)
	if err != nil {
		return nil, fmt.Errorf("engine: qualify tables: %w", err)
	}
	return elem, nil
}

func (e *polyglotEngine) Tokenize(sql string) (AST, error) {
	out, err := e.c.Tokenize(sql, dialect)
	if err != nil {
		return nil, fmt.Errorf("engine: tokenize: %w", err)
	}
	return AST(out), nil
}

func (e *polyglotEngine) DiffSQL(sql1, sql2 string) (AST, error) {
	// Diff parses both statements in the FFI, so it takes the same nesting
	// guard as ParseOne.
	if e.exceedsNestingDepth(sql1, dialect) || e.exceedsNestingDepth(sql2, dialect) {
		return nil, fmt.Errorf("engine: diff: input bracket nesting exceeds limit %d", maxParseDepth)
	}
	out, err := e.c.Diff(sql1, sql2, dialect)
	if err != nil {
		// Two streamed `INSERT … FORMAT Values` statements that name the
		// format alike compare through the stand-in ParseOne parses them
		// with (streamedValuesSQL).
		alt1, name1, ok1 := streamedValuesSQL(e, sql1)
		alt2, name2, ok2 := streamedValuesSQL(e, sql2)
		if !ok1 || !ok2 || name1 != name2 {
			return nil, fmt.Errorf("engine: diff: %w", err)
		}
		if out, err = e.c.Diff(alt1, alt2, dialect); err != nil {
			return nil, fmt.Errorf("engine: diff: %w", err)
		}
	}
	return AST(out), nil
}

func (e *polyglotEngine) Close() error { return e.c.Close() }

// wrapArray wraps a single-statement AST object in a JSON array, as required
// by polyglot operations that take a statement list (Generate, RenameTables,
// QualifyTables). ParseOne returns a bare object; Parse returns an array.
func wrapArray(ast AST) json.RawMessage {
	wrapped := make([]byte, 0, len(ast)+2)
	wrapped = append(wrapped, '[')
	wrapped = append(wrapped, ast...)
	wrapped = append(wrapped, ']')
	return json.RawMessage(wrapped)
}

// unwrapArray extracts element [0] from a single-element JSON array returned
// by RenameTables / QualifyTables, restoring it to the single-statement shape
// that the rest of the Engine interface contract uses.
func unwrapArray(arr json.RawMessage) (AST, error) {
	var elems []json.RawMessage
	if err := json.Unmarshal(arr, &elems); err != nil {
		return nil, fmt.Errorf("decode array response: %w", err)
	}
	if len(elems) == 0 {
		return nil, fmt.Errorf("array response was empty")
	}
	return AST(elems[0]), nil
}
