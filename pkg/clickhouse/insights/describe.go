package insights

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// ShortCircuitResult is returned by TryShortCircuit for schema-introspection
// statements (SHOW TABLES, DESCRIBE <table>) answered directly from the static
// schema registry without a ClickHouse round trip.
type ShortCircuitResult struct {
	Result *Result
	Tables []string
}

// TryShortCircuit recognizes SHOW TABLES and DESCRIBE [TABLE] <table> (or DESC
// [TABLE] <table>) and answers them directly from the static logicalTables
// registry. ok is false for any other SQL, so callers fall through to
// Transpile + Execute.
func TryShortCircuit(sql string) (result *ShortCircuitResult, ok bool, err error) {
	if len(sql) > maxQueryBytes {
		return nil, false, nil
	}
	// Lex to strip comments cleanly and handle whitespace/quoting consistently.
	tokens, lexErr := lexSQL(sql)
	if lexErr != nil {
		return nil, false, nil
	}
	// Strip a single optional trailing semicolon.
	if len(tokens) > 0 && tokens[len(tokens)-1].Kind == tokSemicolon {
		tokens = tokens[:len(tokens)-1]
	}
	if len(tokens) == 0 {
		return nil, false, nil
	}

	first := strings.ToUpper(tokens[0].Value)
	if tokens[0].Kind == tokIdent && first == "SHOW" {
		if len(tokens) == 2 && tokens[1].Kind == tokIdent && strings.ToUpper(tokens[1].Value) == "TABLES" {
			return showTables(), true, nil
		}
		return nil, false, nil
	}

	if tokens[0].Kind == tokIdent && (first == "DESCRIBE" || first == "DESC") {
		idx := 1
		if idx < len(tokens) && tokens[idx].Kind == tokIdent && strings.ToUpper(tokens[idx].Value) == "TABLE" {
			idx++
		}
		if idx != len(tokens)-1 {
			return nil, false, nil
		}
		target := tokens[idx]
		if target.Kind != tokIdent && target.Kind != tokQuotedIdent {
			return nil, false, nil
		}
		res, descErr := describeTable(target.Value, target.Start, target.End)
		return res, true, descErr
	}

	return nil, false, nil
}

func showTables() *ShortCircuitResult {
	names := slices.Sorted(maps.Keys(logicalTables))
	rows := make([][]any, len(names))
	for i, n := range names {
		rows[i] = []any{n, logicalTables[n].description}
	}
	return &ShortCircuitResult{
		Result: &Result{
			Columns: []Column{
				{Name: "name", Type: ColumnTypeString},
				{Name: "description", Type: ColumnTypeString},
			},
			Rows: rows,
		},
		Tables: names,
	}
}

func describeTable(name string, start, end Position) (*ShortCircuitResult, error) {
	schema, ok := LookupTableSchema(name)
	if !ok {
		return nil, &ValidationError{
			Pos:     start,
			End:     end,
			Code:    "unknown-table",
			Message: fmt.Sprintf("unknown table %q", name),
		}
	}

	rows := make([][]any, len(schema.Columns))
	for i, col := range schema.Columns {
		rows[i] = []any{col.Name, col.Type.String(), col.Description}
	}
	return &ShortCircuitResult{
		Result: &Result{
			Columns: []Column{
				{Name: "column_name", Type: ColumnTypeString},
				{Name: "column_type", Type: ColumnTypeString},
				{Name: "description", Type: ColumnTypeString},
			},
			Rows: rows,
		},
		Tables: []string{schema.Name},
	}, nil
}

// TableSchema is one logical table's exported schema with columns in exact
// projection order.
type TableSchema struct {
	Name        string
	Description string
	Columns     []ColumnSchema
}

// ColumnSchema is one column of a TableSchema.
type ColumnSchema struct {
	Name        string
	Type        ColumnType
	Hint        ColumnHint
	Description string
}

// LookupTableSchema returns name's schema (case-insensitive), or ok=false if
// name is not one of the six exposed logical tables.
func LookupTableSchema(name string) (TableSchema, bool) {
	tbl, ok := logicalTables[strings.ToLower(name)]
	if !ok {
		return TableSchema{}, false
	}
	return newTableSchema(tbl), true
}

// AllTableSchemas returns every logical table's schema, sorted by name.
func AllTableSchemas() []TableSchema {
	names := slices.Sorted(maps.Keys(logicalTables))
	schemas := make([]TableSchema, len(names))
	for i, name := range names {
		schemas[i] = newTableSchema(logicalTables[name])
	}
	return schemas
}

func newTableSchema(tbl logicalTable) TableSchema {
	cols := make([]ColumnSchema, len(tbl.columnOrder))
	for i, colName := range tbl.columnOrder {
		col := tbl.columns[colName]
		cols[i] = ColumnSchema{
			Name:        colName,
			Type:        col.colType,
			Hint:        col.hint(),
			Description: col.description,
		}
	}
	return TableSchema{
		Name:        tbl.name,
		Description: tbl.description,
		Columns:     cols,
	}
}

// StaticSchemaDump is the JSON-serializable schema registry shape consumed by
// cmd/gen-insights-schema and embedded into the SQL editor UI.
type StaticSchemaDump struct {
	Tables    []StaticTableSchema `json:"tables"`
	Functions []FunctionSchema    `json:"functions"`
}

// StaticTableSchema is the JSON-serializable representation of a TableSchema.
type StaticTableSchema struct {
	Name        string               `json:"name"`
	Description string               `json:"description"`
	Columns     []StaticColumnSchema `json:"columns"`
}

// StaticColumnSchema is the JSON-serializable representation of a ColumnSchema.
type StaticColumnSchema struct {
	Name        string  `json:"name"`
	Type        string  `json:"type"`
	Hint        *string `json:"hint,omitempty"`
	Description string  `json:"description"`
}

// StaticSchema returns the full JSON-serializable schema registry (all logical
// tables and allowed functions) for cmd/gen-insights-schema.
func StaticSchema() StaticSchemaDump {
	tables := AllTableSchemas()
	outTables := make([]StaticTableSchema, len(tables))
	for i, tbl := range tables {
		cols := make([]StaticColumnSchema, len(tbl.Columns))
		for j, col := range tbl.Columns {
			var hintPtr *string
			if col.Hint != HintNone {
				s := col.Hint.String()
				hintPtr = &s
			}
			cols[j] = StaticColumnSchema{
				Name:        col.Name,
				Type:        col.Type.String(),
				Hint:        hintPtr,
				Description: col.Description,
			}
		}
		outTables[i] = StaticTableSchema{
			Name:        tbl.Name,
			Description: tbl.Description,
			Columns:     cols,
		}
	}
	return StaticSchemaDump{
		Tables:    outTables,
		Functions: AllFunctionSchemas(),
	}
}
