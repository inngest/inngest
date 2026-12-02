package insights

import (
	"go/ast"
	"go/build"
	goparser "go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// parserASTInfo holds type metadata extracted from pkg/duckdb/parser's source.
type parserASTInfo struct {
	structs        map[string]*ast.StructType
	nodeInterfaces map[string]bool
	nodes          map[string]bool
	exprs          map[string]bool
	groupByItems   map[string]bool
}

func loadParserASTInfo(t *testing.T) *parserASTInfo {
	t.Helper()
	pkg, err := build.Import("github.com/inngest/inngest/pkg/duckdb/parser", ".", build.FindOnly)
	require.NoError(t, err)

	fset := token.NewFileSet()
	entries, err := os.ReadDir(pkg.Dir)
	require.NoError(t, err)

	var files []*ast.File
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := goparser.ParseFile(fset, filepath.Join(pkg.Dir, e.Name()), nil, 0)
		require.NoError(t, err)
		files = append(files, f)
	}

	info := &parserASTInfo{
		structs:        map[string]*ast.StructType{},
		nodeInterfaces: map[string]bool{"Node": true},
		nodes:          map[string]bool{},
		exprs:          map[string]bool{},
		groupByItems:   map[string]bool{},
	}
	interfaces := map[string]*ast.InterfaceType{}
	for _, f := range files {
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok {
						continue
					}
					switch typ := ts.Type.(type) {
					case *ast.StructType:
						info.structs[ts.Name.Name] = typ
					case *ast.InterfaceType:
						interfaces[ts.Name.Name] = typ
					}
				}
			case *ast.FuncDecl:
				if d.Recv != nil && d.Name.Name == "Children" {
					if star, ok := d.Recv.List[0].Type.(*ast.StarExpr); ok {
						if id, ok := star.X.(*ast.Ident); ok {
							info.nodes[id.Name] = true
						}
					}
				}
			}
		}
	}
	require.NotEmpty(t, info.nodes)

	for changed := true; changed; {
		changed = false
		for name, iface := range interfaces {
			if info.nodeInterfaces[name] {
				continue
			}
			for _, m := range iface.Methods.List {
				if id, ok := m.Type.(*ast.Ident); ok && len(m.Names) == 0 && info.nodeInterfaces[id.Name] {
					info.nodeInterfaces[name] = true
					changed = true
				}
			}
		}
	}

	// Classify concrete nodes by their embedded marker struct.
	for name := range info.nodes {
		st := info.structs[name]
		if st == nil {
			continue
		}
		for _, f := range st.Fields.List {
			if len(f.Names) != 0 {
				continue
			}
			id, ok := f.Type.(*ast.Ident)
			if !ok {
				continue
			}
			switch id.Name {
			case "baseExpr":
				info.exprs[name] = true
			case "groupByItemNode":
				info.groupByItems[name] = true
			}
		}
	}
	return info
}

func astBaseType(e ast.Expr) string {
	for {
		switch x := e.(type) {
		case *ast.StarExpr:
			e = x.X
		case *ast.ArrayType:
			e = x.Elt
		case *ast.Ident:
			return x.Name
		default:
			return ""
		}
	}
}

func (info *parserASTInfo) childFields(name string, seen map[string]bool) []string {
	if seen[name] || info.structs[name] == nil {
		return nil
	}
	seen[name] = true
	var out []string
	for _, field := range info.structs[name].Fields.List {
		if len(field.Names) == 0 {
			continue
		}
		typ := astBaseType(field.Type)
		var nested []string
		isChild := info.nodeInterfaces[typ] || info.nodes[typ]
		if !isChild && info.structs[typ] != nil {
			nested = info.childFields(typ, seen)
			isChild = len(nested) > 0
		}
		if !isChild {
			continue
		}
		for _, n := range field.Names {
			out = append(out, n.Name)
		}
		out = append(out, nested...)
	}
	return out
}

func collectSelectorsInFuncs(t *testing.T, filename string, funcNames ...string) map[string]bool {
	t.Helper()
	want := map[string]bool{}
	for _, n := range funcNames {
		want[n] = true
	}
	fset := token.NewFileSet()
	f, err := goparser.ParseFile(fset, filename, nil, 0)
	require.NoError(t, err)

	sels := map[string]bool{}
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || !want[fn.Name.Name] {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				sels[sel.Sel.Name] = true
			}
			return true
		})
	}
	return sels
}

// collectTypeSwitchCaseSelectors parses filename and returns, for each
// `*parser.<Type>` case in funcName's type switch, the field names selected
// in that case's body.
func collectTypeSwitchCaseSelectors(t *testing.T, filename, funcName string) map[string]map[string]bool {
	t.Helper()
	fset := token.NewFileSet()
	f, err := goparser.ParseFile(fset, filename, nil, 0)
	require.NoError(t, err)

	visited := map[string]map[string]bool{}
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != funcName {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			cc, ok := n.(*ast.CaseClause)
			if !ok {
				return true
			}
			sels := map[string]bool{}
			for _, stmt := range cc.Body {
				ast.Inspect(stmt, func(n ast.Node) bool {
					if sel, ok := n.(*ast.SelectorExpr); ok {
						sels[sel.Sel.Name] = true
					}
					return true
				})
			}
			for _, e := range cc.List {
				if star, ok := e.(*ast.StarExpr); ok {
					if sel, ok := star.X.(*ast.SelectorExpr); ok {
						visited[sel.Sel.Name] = sels
					}
				}
			}
			return false
		})
	}
	require.NotEmpty(t, visited)
	return visited
}

// TestValidateAndRemapVisitEverySelectStatementChild fails when a new child
// field is added to parser.SelectStatement or a new GroupByItem is added
// without updating validate.go and remap.go. Both passes walk SelectStatement
// clauses manually (via collectExprs + validateWithCTEs/remap) rather than a
// plain parser.Walk, so a missed field would skip validation or table remapping.
func TestValidateAndRemapVisitEverySelectStatementChild(t *testing.T) {
	info := loadParserASTInfo(t)

	stmtFields := info.childFields("SelectStatement", map[string]bool{})
	require.NotEmpty(t, stmtFields)

	valSels := collectSelectorsInFuncs(t, "validate.go", "validateWithCTEs", "collectExprs")
	var missingVal []string
	for _, f := range stmtFields {
		if !valSels[f] {
			missingVal = append(missingVal, "SelectStatement."+f)
		}
	}
	slices.Sort(missingVal)
	require.Empty(t, missingVal, "validate.go (validateWithCTEs/collectExprs) does not visit these SelectStatement fields")

	remapSels := collectSelectorsInFuncs(t, "remap.go", "remap")
	// remap.go reuses collectExprs from validate.go; Values is rejected by
	// stageValidate before stageRemapTables runs.
	collectSels := collectSelectorsInFuncs(t, "validate.go", "collectExprs")
	var missingRemap []string
	for _, f := range stmtFields {
		if f == "Values" {
			continue
		}
		if !remapSels[f] && !collectSels[f] {
			missingRemap = append(missingRemap, "SelectStatement."+f)
		}
	}
	slices.Sort(missingRemap)
	require.Empty(t, missingRemap, "remap.go (remap + collectExprs) does not visit these SelectStatement fields")

	// Every GroupByItem with child expressions must be handled in its own
	// switch case by both groupByItemExprs (validate.go) and rewriteGroupByItem (rewrite.go).
	for _, target := range []struct{ file, fn string }{
		{"validate.go", "groupByItemExprs"},
		{"rewrite.go", "rewriteGroupByItem"},
	} {
		visited := collectTypeSwitchCaseSelectors(t, target.file, target.fn)
		var missingGB []string
		for name := range info.groupByItems {
			for _, f := range info.childFields(name, map[string]bool{}) {
				if !visited[name][f] {
					missingGB = append(missingGB, name+"."+f)
				}
			}
		}
		slices.Sort(missingGB)
		require.Empty(t, missingGB, "%s in %s does not visit these GroupByItem fields", target.fn, target.file)
	}
}

// TestExprRewriterVisitsEveryExprChild fails when a parser.Expr node has a
// child-expression field that exprRewriter.rewrite (rewrite.go) does not visit.
func TestExprRewriterVisitsEveryExprChild(t *testing.T) {
	info := loadParserASTInfo(t)
	visited := collectTypeSwitchCaseSelectors(t, "rewrite.go", "rewrite")

	// Non-expression structural nodes that embed baseExpr for Pos()/End()
	// (clauses, helpers, and type nodes whose only children are literals)
	// are walked by their parent's dedicated helper, not exprRewriter.rewrite.
	skipNodes := map[string]bool{
		"SelectStatement": true,
		"FromClause":      true,
		"WithClause":      true,
		"CTE":             true,
		"WindowDef":       true,
		"WindowSpec":      true,
		"FrameClause":     true,
		"FrameBound":      true,
		"OrderByClause":   true,
		"OrderByItem":     true,
		"GroupByClause":   true,
		"DistinctClause":  true,
		"LimitClause":     true,
		"SelectItem":      true,
		"PivotColumn":     true,
		"CaseWhen":        true,
		"StructField":     true,
		"TypeName":        true,
		"TypeField":       true,
		"TypeLiteral":     true,
	}

	var missing []string
	for name := range info.exprs {
		if skipNodes[name] {
			continue
		}
		for _, field := range info.childFields(name, map[string]bool{}) {
			// CastExpr.Type is a *TypeName (only literal modifiers/bounds).
			if name == "CastExpr" && field == "Type" {
				continue
			}
			if !visited[name][field] {
				missing = append(missing, name+"."+field)
			}
		}
	}
	slices.Sort(missing)
	require.Empty(t, missing, "exprRewriter.rewrite in rewrite.go does not visit these parser.Expr fields")
}
