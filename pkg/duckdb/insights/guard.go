package insights

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/inngest/inngest/pkg/duckdb/schema"
)

// guardRenderedSQL gates checkRenderedSQL; only tests turn it off, to prove
// the DuckDB-level sandbox holds on its own (export_test.go).
var guardRenderedSQL = true

// syntaxFunctions are functions DuckDB's own parser desugars allowlisted
// syntax into (json_serialize_sql shows them as ordinary function calls),
// so they appear in a rendered query even though a user can't call them by
// name: EXTRACT -> date_part, [..] -> list_value, {..} -> struct_pack,
// SIMILAR TO -> regexp_full_match, INTERVAL 'n' unit -> to_<unit>s, etc.
var syntaxFunctions = map[string]bool{
	"count_star":        true,
	"date_part":         true,
	"list_value":        true,
	"struct_pack":       true,
	"row":               true,
	"regexp_full_match": true,
	"trunc":             true,
	"list_apply":        true, // [x FOR x IN l]
	"list_filter":       true, // [x FOR x IN l IF p]
	"to_years":          true,
	"to_months":         true,
	"to_weeks":          true,
	"to_days":           true,
	"to_hours":          true,
	"to_minutes":        true,
	"to_seconds":        true,
	"to_milliseconds":   true,
	"to_microseconds":   true,
}

// checkRenderedSQL is a last-line check on the exact SQL Execute is about to
// run, independent of this package's own parser and renderer: DuckDB parses
// it (json_serialize_sql, which never executes anything), and every function
// and table it references must be one Transpile could legitimately have
// produced — an allowlisted function, a syntax desugaring of one
// (syntaxFunctions), or an operator; a logical table's macro (only as a
// FROM-clause table function); or a CTE. A
// renderer or lexer gap that makes DuckDB read something other than what
// validate checked (a smuggled read_text, query(), or a bare physical
// inngest.* table that skips env scoping) is rejected here instead of run.
func checkRenderedSQL(ctx context.Context, db *sql.DB, query string, cat catalog) error {
	if !guardRenderedSQL {
		return nil
	}
	var serialized string
	if err := db.QueryRowContext(ctx, "SELECT json_serialize_sql(?)::VARCHAR;", query).Scan(&serialized); err != nil {
		return fmt.Errorf("checking rendered query: %w", err)
	}
	var tree struct {
		Error        bool   `json:"error"`
		ErrorMessage string `json:"error_message"`
		Statements   []any  `json:"statements"`
	}
	if err := json.Unmarshal([]byte(serialized), &tree); err != nil {
		return fmt.Errorf("checking rendered query: decoding: %w", err)
	}
	if tree.Error {
		return fmt.Errorf("checking rendered query: %s", tree.ErrorMessage)
	}
	if len(tree.Statements) != 1 {
		return fmt.Errorf("rendered query has %d statements, expected exactly 1", len(tree.Statements))
	}

	ctes := map[string]bool{}
	collectCTENames(tree.Statements[0], ctes)
	macros := map[string]bool{}
	for _, t := range cat.tables {
		if t.view != "" {
			macros[t.view] = true
		}
	}
	g := &renderedGuard{
		ctes:       ctes,
		macros:     macros,
		raw:        cat.raw,
		seenParams: map[string]bool{},
	}
	return g.checkRoot(tree.Statements[0])
}

type renderedGuard struct {
	ctes       map[string]bool
	macros     map[string]bool
	raw        bool
	seenParams map[string]bool
}

// checkRoot walks the top-level statement, permitting table-macro calls only
// inside top-level reserved (__inngest_*) CTEs emitted by Render.
func (g *renderedGuard) checkRoot(stmt any) error {
	m, ok := stmt.(map[string]any)
	if !ok {
		return fmt.Errorf("rendered query has unexpected statement shape")
	}
	root, ok := m["node"].(map[string]any)
	if !ok {
		return fmt.Errorf("rendered query has unexpected statement node")
	}
	if cm, ok := root["cte_map"].(map[string]any); ok {
		entries, _ := cm["map"].([]any)
		for _, e := range entries {
			em, ok := e.(map[string]any)
			if !ok {
				continue
			}
			allowMacro := strings.HasPrefix(strings.ToLower(str(em["key"])), TableCTEPrefix)
			if err := g.checkNode(em["value"], allowMacro); err != nil {
				return err
			}
		}
	}
	for k, child := range root {
		if k == "cte_map" {
			continue
		}
		if err := g.checkNode(child, false); err != nil {
			return err
		}
	}
	return nil
}

// collectCTENames gathers every CTE name defined anywhere in n. Scope is
// ignored: a name used outside its CTE's scope still can't reach a physical
// table (those live under a schema, which checkNode rejects), and
// DuckDB itself rejects the out-of-scope reference.
func collectCTENames(n any, into map[string]bool) {
	switch v := n.(type) {
	case map[string]any:
		if cm, ok := v["cte_map"].(map[string]any); ok {
			entries, _ := cm["map"].([]any)
			for _, e := range entries {
				if em, ok := e.(map[string]any); ok {
					if k, ok := em["key"].(string); ok {
						into[strings.ToLower(k)] = true
					}
				}
			}
		}
		for _, child := range v {
			collectCTENames(child, into)
		}
	case []any:
		for _, child := range v {
			collectCTENames(child, into)
		}
	}
}

func (g *renderedGuard) checkNode(n any, allowMacro bool) error {
	switch v := n.(type) {
	case map[string]any:
		if v["class"] == "PARAMETER" || v["type"] == "VALUE_PARAMETER" {
			return fmt.Errorf("rendered query contains unexpected parameter %q", str(v["identifier"]))
		}
		// A FROM-clause table function may only be a logical table's macro
		// (inside a top-level reserved CTE, with properly bound tenant
		// params) or UNNEST (the one table function scope.go admits).
		if v["type"] == "TABLE_FUNCTION" {
			fn, _ := v["function"].(map[string]any)
			name, fnSchema := strings.ToLower(str(fn["function_name"])), str(fn["schema"])
			macro := allowMacro && fnSchema == schema.MacroSchema && g.macros[name]
			unnest := fnSchema == "" && name == "unnest"
			if str(fn["catalog"]) != "" || !macro && !unnest {
				return fmt.Errorf("rendered query reads from table function %q, which is not allowed", str(fn["function_name"]))
			}
			if macro {
				if err := g.checkMacroArgs(str(fn["function_name"]), fn["arguments"]); err != nil {
					return err
				}
			} else {
				if err := g.checkNode(fn["arguments"], false); err != nil {
					return err
				}
			}
			for k, child := range v {
				if k == "function" {
					continue
				}
				if err := g.checkNode(child, false); err != nil {
					return err
				}
			}
			return nil
		}
		if name, ok := v["function_name"].(string); ok {
			if err := checkRenderedFunction(name, str(v["schema"]), str(v["catalog"])); err != nil {
				return err
			}
		}
		if name, ok := v["table_name"].(string); ok {
			if str(v["schema_name"]) != "" || str(v["catalog_name"]) != "" || !g.ctes[strings.ToLower(name)] {
				return fmt.Errorf("rendered query references table %q, which is not a logical table or CTE", name)
			}
		}
		for _, child := range v {
			if err := g.checkNode(child, allowMacro); err != nil {
				return err
			}
		}
	case []any:
		for _, child := range v {
			if err := g.checkNode(child, allowMacro); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkMacroArgs verifies a reserved CTE's table-macro call carries only the
// arguments Render produces: in product mode, two distinct positional '?'
// parameters (account_id, env_id) followed by optional named string-literal
// federated source args; in raw mode, only optional named string-literal
// federated source args.
func (g *renderedGuard) checkMacroArgs(macroName string, rawArgs any) error {
	args, _ := rawArgs.([]any)
	namedStart := 0
	if !g.raw {
		if len(args) < 2 {
			return fmt.Errorf("rendered query calls table macro %q without tenant parameters", macroName)
		}
		for i := range 2 {
			argName, expr := unpackMacroArg(args[i])
			id := str(expr["identifier"])
			if argName != "" || (expr["class"] != "PARAMETER" && expr["type"] != "VALUE_PARAMETER") || !isDecimalDigits(id) || g.seenParams[id] {
				return fmt.Errorf("rendered query calls table macro %q with invalid tenant parameter", macroName)
			}
			g.seenParams[id] = true
		}
		namedStart = 2
	}
	for _, a := range args[namedStart:] {
		argName, expr := unpackMacroArg(a)
		if argName == "" || (expr["class"] != "CONSTANT" && expr["type"] != "VALUE_CONSTANT") {
			return fmt.Errorf("rendered query calls table macro %q with unexpected argument", macroName)
		}
	}
	return nil
}

func unpackMacroArg(a any) (name string, expr map[string]any) {
	m, _ := a.(map[string]any)
	if e, ok := m["expression"].(map[string]any); ok {
		return str(m["name"]), e
	}
	return str(m["alias"]), m
}

func checkRenderedFunction(name, schema, catalog string) error {
	lower := strings.ToLower(name)
	if catalog == "" && schema == "" {
		if _, ok := allowedFunctions[lower]; ok || syntaxFunctions[lower] || isOperatorName(lower) {
			return nil
		}
	}
	qualified := name
	if schema != "" {
		qualified = schema + "." + qualified
	}
	return fmt.Errorf("rendered query calls function %q, which is not allowed", qualified)
}

// isOperatorName reports whether name is a symbolic operator (+, ~~, ->>,
// ||, ...), which DuckDB represents as a function call named after the
// operator itself.
func isOperatorName(name string) bool {
	if name == "" {
		return false
	}
	for _, r := range name {
		if r == '_' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return false
		}
	}
	return true
}

func str(v any) string {
	s, _ := v.(string)
	return s
}
