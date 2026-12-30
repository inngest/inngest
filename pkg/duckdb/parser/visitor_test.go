package parser

import (
	"fmt"
	"go/ast"
	goparser "go/parser"
	"go/token"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// fakeLeaf/fakeBranch exist only for this test, standing in for real AST
// node types before Task 7 introduces any.
type fakeLeaf struct {
	pos Position
	val string
}

func (f *fakeLeaf) Pos() Position    { return f.pos }
func (f *fakeLeaf) End() Position    { return f.pos } // real node types have a distinct span; this fake doesn't need one
func (f *fakeLeaf) Children() []Node { return nil }
func (f *fakeLeaf) String() string   { return fmt.Sprintf("Leaf(%s)", f.val) }

type fakeBranch struct {
	pos      Position
	name     string
	children []Node
}

func (f *fakeBranch) Pos() Position    { return f.pos }
func (f *fakeBranch) End() Position    { return f.pos }
func (f *fakeBranch) Children() []Node { return f.children }
func (f *fakeBranch) String() string   { return fmt.Sprintf("Branch(%s)", f.name) }

func buildFakeTree() Node {
	return &fakeBranch{name: "root", children: []Node{
		&fakeLeaf{val: "a"},
		&fakeBranch{name: "mid", children: []Node{
			&fakeLeaf{val: "b"},
		}},
		&fakeLeaf{val: "c"},
	}}
}

type countingVisitor struct{ count *int }

func (c countingVisitor) Visit(n Node) Visitor {
	*c.count++
	return c
}

func TestWalkVisitsEveryNode(t *testing.T) {
	var count int
	Walk(countingVisitor{count: &count}, buildFakeTree())
	require.Equal(t, 5, count) // root, a, mid, b, c
}

type stopAtVisitor struct{ name string }

func (s stopAtVisitor) Visit(n Node) Visitor {
	if b, ok := n.(*fakeBranch); ok && b.name == s.name {
		return nil // don't descend into this subtree
	}
	return s
}

// composedVisitor runs both visitors' Visit on every node reached by the
// gate visitor, used only so this test can both filter (via stopAtVisitor)
// and count (via countingVisitor) in one Walk.
type composedVisitor struct {
	gate  Visitor
	inner Visitor
}

func compose(gate, inner Visitor) Visitor { return composedVisitor{gate: gate, inner: inner} }

func (c composedVisitor) Visit(n Node) Visitor {
	// n itself is always counted; the gate only decides whether Walk
	// descends into n's children.
	descend := c.gate.Visit(n) != nil
	c.inner.Visit(n)
	if !descend {
		return nil
	}
	return c
}

func TestWalkCanStopDescending(t *testing.T) {
	var count int
	Walk(compose(stopAtVisitor{name: "mid"}, countingVisitor{count: &count}), buildFakeTree())
	require.Equal(t, 4, count) // root, a, mid, c (not b)
}

func TestDefaultVisitorVisitsEverything(t *testing.T) {
	var count int
	Walk(compose(DefaultVisitor{}, countingVisitor{count: &count}), buildFakeTree())
	require.Equal(t, 5, count)
}

func TestDump(t *testing.T) {
	got := Dump(buildFakeTree())
	want := "Branch(root)\n  Leaf(a)\n  Branch(mid)\n    Leaf(b)\n  Leaf(c)\n"
	require.Equal(t, want, got)
}

func TestPositionString(t *testing.T) {
	require.Equal(t, "3:7", Position{Line: 3, Column: 7}.String())
}

// TestChildrenVisitsEveryChild fails when an AST node in this package has a
// child-node field that its Children() method does not return. Every pass
// built on Walk (validate, remap, reserved-name checks, size limits, fanout)
// relies on Children() to reach every descendant.
func TestChildrenVisitsEveryChild(t *testing.T) {
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	require.NoError(t, err)

	var files []*ast.File
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := goparser.ParseFile(fset, e.Name(), nil, 0)
		require.NoError(t, err)
		files = append(files, f)
	}

	structs := map[string]*ast.StructType{}
	interfaces := map[string]*ast.InterfaceType{}
	childrenMethods := map[string]*ast.FuncDecl{}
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
						structs[ts.Name.Name] = typ
					case *ast.InterfaceType:
						interfaces[ts.Name.Name] = typ
					}
				}
			case *ast.FuncDecl:
				if d.Recv != nil && d.Name.Name == "Children" {
					if star, ok := d.Recv.List[0].Type.(*ast.StarExpr); ok {
						if id, ok := star.X.(*ast.Ident); ok {
							childrenMethods[id.Name] = d
						}
					}
				}
			}
		}
	}
	require.NotEmpty(t, childrenMethods)

	// Any interface that embeds Node (directly or transitively) is a node interface.
	nodeInterfaces := map[string]bool{"Node": true}
	for changed := true; changed; {
		changed = false
		for name, iface := range interfaces {
			if nodeInterfaces[name] {
				continue
			}
			for _, m := range iface.Methods.List {
				if id, ok := m.Type.(*ast.Ident); ok && len(m.Names) == 0 && nodeInterfaces[id.Name] {
					nodeInterfaces[name] = true
					changed = true
				}
			}
		}
	}

	baseType := func(e ast.Expr) string {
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

	// childFields returns the field names of struct name that hold AST nodes,
	// looking through plain non-Node structs (e.g. AtClause, ArrayBound).
	var childFields func(name string, seen map[string]bool) []string
	childFields = func(name string, seen map[string]bool) []string {
		if seen[name] || structs[name] == nil {
			return nil
		}
		seen[name] = true
		var out []string
		for _, field := range structs[name].Fields.List {
			if len(field.Names) == 0 {
				continue // embedded baseExpr / baseTableRefNode / groupByItemNode
			}
			typ := baseType(field.Type)
			var nested []string
			isChild := nodeInterfaces[typ] || childrenMethods[typ] != nil
			if !isChild && structs[typ] != nil {
				nested = childFields(typ, seen)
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

	var missing []string
	for name, fn := range childrenMethods {
		sels := map[string]bool{}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				sels[sel.Sel.Name] = true
			}
			return true
		})
		for _, field := range childFields(name, map[string]bool{}) {
			if !sels[field] {
				missing = append(missing, name+"."+field)
			}
		}
	}
	slices.Sort(missing)
	require.Empty(t, missing, "Children() does not visit these AST fields")
}
