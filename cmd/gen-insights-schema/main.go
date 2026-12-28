// Command gen-insights-schema dumps the Insights static schema registry
// (pkg/clickhouse/insights by default, or pkg/duckdb/insights with
// -backend=duckdb) -- the six logical tables (with their columns, types,
// hints, and descriptions) and the allowed SQL function list (with descriptions
// and docs links) -- as a single JSON document, embedded into the dev-server
// UI's SQL editor at build time rather than fetched live over GQL.
//
// Usage:
//
//	go run ./cmd/gen-insights-schema -o path/to/output.json
//	go run ./cmd/gen-insights-schema -backend=clickhouse [-o path/to/output.json]
//	go run ./cmd/gen-insights-schema -backend=duckdb [-o path/to/output.json]
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	chinsights "github.com/inngest/inngest/pkg/clickhouse/insights"
	"github.com/inngest/inngest/pkg/duckdb/insights"
)

// schemaDump is the top-level JSON shape written to -o.
type schemaDump struct {
	Tables    []tableDump    `json:"tables"`
	Functions []functionDump `json:"functions"`
}

type tableDump struct {
	Name        string       `json:"name"`
	Description string       `json:"description"`
	Columns     []columnDump `json:"columns"`
}

type columnDump struct {
	Name        string  `json:"name"`
	Type        string  `json:"type"`
	Hint        *string `json:"hint,omitempty"`
	Description string  `json:"description"`
}

type functionDump struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	DocsURL     string `json:"docsUrl"`
	Signature   string `json:"signature"`
}

func main() {
	output := flag.String("o", "", "output JSON file path (writes to stdout when omitted or '-')")
	backend := flag.String("backend", "clickhouse", "insights backend schema to emit: clickhouse or duckdb")
	flag.Parse()

	var (
		payload      any
		numTables    int
		numFunctions int
	)
	switch *backend {
	case "duckdb":
		dump := schemaDump{
			Tables:    tableDumps(),
			Functions: functionDumps(),
		}
		payload = dump
		numTables = len(dump.Tables)
		numFunctions = len(dump.Functions)
	case "clickhouse":
		dump := chinsights.StaticSchema()
		payload = dump
		numTables = len(dump.Tables)
		numFunctions = len(dump.Functions)
	default:
		fmt.Fprintf(os.Stderr, "error: unsupported -backend %q (expected duckdb or clickhouse)\n", *backend)
		os.Exit(1)
	}

	b, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		fmt.Fprintf(os.Stderr, "error marshaling schema: %v\n", err)
		os.Exit(1)
	}
	b = append(b, '\n')

	if *output == "" || *output == "-" {
		if _, err := os.Stdout.Write(b); err != nil {
			fmt.Fprintf(os.Stderr, "error writing stdout: %v\n", err)
			os.Exit(1)
		}
		return
	}

	if err := os.WriteFile(*output, b, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "error writing %s: %v\n", *output, err)
		os.Exit(1)
	}

	fmt.Printf("Generated %s with %d table(s) and %d function(s)\n", *output, numTables, numFunctions)
}

func tableDumps() []tableDump {
	tables := insights.AllTableSchemas()
	out := make([]tableDump, len(tables))
	for i, tbl := range tables {
		cols := make([]columnDump, len(tbl.Columns))
		for j, col := range tbl.Columns {
			cols[j] = columnDump{
				Name:        col.Name,
				Type:        col.Type.String(),
				Hint:        hintPtr(col.Hint),
				Description: col.Description,
			}
		}
		out[i] = tableDump{Name: tbl.Name, Description: tbl.Description, Columns: cols}
	}
	return out
}

// hintPtr omits the field entirely for HintNone rather than serializing an
// empty string -- matches ColumnHint.String()'s own "" == no hint contract.
func hintPtr(h insights.ColumnHint) *string {
	if h == insights.HintNone {
		return nil
	}
	s := h.String()
	return &s
}

func functionDumps() []functionDump {
	fns := insights.AllFunctionSchemas()
	out := make([]functionDump, len(fns))
	for i, fn := range fns {
		out[i] = functionDump{Name: fn.Name, Description: fn.Description, DocsURL: fn.DocsURL, Signature: fn.Signature}
	}
	return out
}
