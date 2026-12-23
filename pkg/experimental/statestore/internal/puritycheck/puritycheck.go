// Package puritycheck finds code that lets node-local inputs reach the
// replicated state of a store.  every replica applies the same committed log,
// so the apply and replay paths must not read the local clock, a local
// counter or a random source.  the engine and cluster tests run it.
package puritycheck

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/tools/go/packages"
)

// Config selects the package and the apply and replay entry points.
type Config struct {
	// Dir is the package directory.
	Dir string
	// Entries are the entry points, as "Type.Method" or "Func".
	Entries []string
	// ReplayType is the type of the replay context, such as "replayCtx".  a
	// branch that runs only when a value of this type is nil is primary-only
	// code, and the check skips it.
	ReplayType string
	// Files limits the generation and watermark checks of local work to
	// these base file names.  empty means every file.
	Files []string
}

// Finding is one site that reads a node-local input.
type Finding struct {
	// Rule is clock, generation, watermark or random.
	Rule string
	Func string
	Pos  string
	Text string
}

// Key identifies a finding without its line number, for an allowlist.
func (f Finding) Key() string {
	return f.Rule + " " + f.Func + " " + f.Text
}

func (f Finding) String() string {
	return fmt.Sprintf("%s: [%s] %s: %s", f.Pos, f.Rule, f.Func, f.Text)
}

type checker struct {
	cfg      Config
	fset     *token.FileSet
	info     *types.Info
	decls    map[*types.Func]*ast.FuncDecl
	names    map[*ast.FuncDecl]string
	wrappers map[*types.Func]bool
	tainted  map[*types.Var]bool
	out      map[string]Finding
}

// Run loads the package in cfg.Dir and returns every finding, sorted by
// position.
func Run(cfg Config) ([]Finding, error) {
	pcfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax |
			packages.NeedTypes | packages.NeedTypesInfo,
		Dir: cfg.Dir,
	}
	pkgs, err := packages.Load(pcfg, ".")
	if err != nil {
		return nil, err
	}
	if len(pkgs) != 1 {
		return nil, fmt.Errorf("puritycheck: loaded %d packages", len(pkgs))
	}
	pkg := pkgs[0]
	if len(pkg.Errors) > 0 {
		return nil, fmt.Errorf("puritycheck: %v", pkg.Errors[0])
	}
	c := &checker{
		cfg:      cfg,
		fset:     pkg.Fset,
		info:     pkg.TypesInfo,
		decls:    make(map[*types.Func]*ast.FuncDecl),
		names:    make(map[*ast.FuncDecl]string),
		wrappers: make(map[*types.Func]bool),
		tainted:  make(map[*types.Var]bool),
		out:      make(map[string]Finding),
	}
	byName := make(map[string]*ast.FuncDecl)
	for _, f := range pkg.Syntax {
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			obj, ok := c.info.Defs[fd.Name].(*types.Func)
			if !ok {
				continue
			}
			name := fd.Name.Name
			if fd.Recv != nil && len(fd.Recv.List) > 0 {
				name = recvName(fd.Recv.List[0].Type) + "." + name
			}
			c.decls[obj] = fd
			c.names[fd] = name
			byName[name] = fd
		}
	}
	for _, e := range cfg.Entries {
		if byName[e] == nil {
			return nil, fmt.Errorf("puritycheck: entry point %s not found", e)
		}
	}
	c.findWrappers()
	reach := c.reachable(byName)
	c.taint(reach)
	for fd := range reach {
		c.checkApply(fd)
	}
	for fd := range c.names {
		c.checkLocal(fd)
	}
	out := make([]Finding, 0, len(c.out))
	for _, f := range c.out {
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Pos != out[j].Pos {
			return out[i].Pos < out[j].Pos
		}
		return out[i].Rule < out[j].Rule
	})
	return out, nil
}

func recvName(x ast.Expr) string {
	switch t := x.(type) {
	case *ast.StarExpr:
		return recvName(t.X)
	case *ast.IndexExpr:
		return recvName(t.X)
	case *ast.IndexListExpr:
		return recvName(t.X)
	case *ast.Ident:
		return t.Name
	}
	return "?"
}

// walkLive visits the nodes of body that can run during a replay.  it skips
// the body of `if rc == nil`, the else of `if rc != nil`, and the statements
// after an `if rc != nil { return }`.
func (c *checker) walkLive(body ast.Node, visit func(ast.Node)) {
	var walk func(n ast.Node) bool
	walkList := func(stmts []ast.Stmt) {
		for _, s := range stmts {
			ast.Inspect(s, walk)
			if ifs, ok := s.(*ast.IfStmt); ok && ifs.Else == nil && c.isReplayCheck(ifs.Cond, token.NEQ) && endsInReturn(ifs.Body) {
				return
			}
		}
	}
	walk = func(n ast.Node) bool {
		if n == nil {
			return false
		}
		switch s := n.(type) {
		case *ast.BlockStmt:
			visit(s)
			walkList(s.List)
			return false
		case *ast.CaseClause:
			visit(s)
			for _, e := range s.List {
				ast.Inspect(e, walk)
			}
			walkList(s.Body)
			return false
		case *ast.CommClause:
			visit(s)
			if s.Comm != nil {
				ast.Inspect(s.Comm, walk)
			}
			walkList(s.Body)
			return false
		case *ast.IfStmt:
			visit(s)
			if s.Init != nil {
				ast.Inspect(s.Init, walk)
			}
			ast.Inspect(s.Cond, walk)
			if !c.hasReplayConjunct(s.Cond, token.EQL) {
				ast.Inspect(s.Body, walk)
			}
			if s.Else != nil && !c.isReplayCheck(s.Cond, token.NEQ) {
				ast.Inspect(s.Else, walk)
			}
			return false
		}
		visit(n)
		return true
	}
	ast.Inspect(body, walk)
}

func endsInReturn(b *ast.BlockStmt) bool {
	if len(b.List) == 0 {
		return false
	}
	_, ok := b.List[len(b.List)-1].(*ast.ReturnStmt)
	return ok
}

// isReplayCheck reports whether cond is `rc op nil` for a replay context rc.
func (c *checker) isReplayCheck(cond ast.Expr, op token.Token) bool {
	if c.cfg.ReplayType == "" {
		return false
	}
	be, ok := ast.Unparen(cond).(*ast.BinaryExpr)
	if !ok || be.Op != op {
		return false
	}
	if id, ok := ast.Unparen(be.Y).(*ast.Ident); !ok || id.Name != "nil" {
		return false
	}
	t := c.info.TypeOf(be.X)
	if t == nil {
		return false
	}
	return strings.HasSuffix(types.TypeString(t, nil), "."+c.cfg.ReplayType)
}

func (c *checker) hasReplayConjunct(cond ast.Expr, op token.Token) bool {
	if c.isReplayCheck(cond, op) {
		return true
	}
	if be, ok := ast.Unparen(cond).(*ast.BinaryExpr); ok && be.Op == token.LAND {
		return c.hasReplayConjunct(be.X, op) || c.hasReplayConjunct(be.Y, op)
	}
	return false
}

func (c *checker) funcOf(call *ast.CallExpr) *types.Func {
	fun := ast.Unparen(call.Fun)
	switch f := fun.(type) {
	case *ast.IndexExpr:
		fun = ast.Unparen(f.X)
	case *ast.IndexListExpr:
		fun = ast.Unparen(f.X)
	}
	var id *ast.Ident
	switch f := fun.(type) {
	case *ast.Ident:
		id = f
	case *ast.SelectorExpr:
		id = f.Sel
	default:
		return nil
	}
	fn, _ := c.info.Uses[id].(*types.Func)
	if fn != nil {
		fn = fn.Origin()
	}
	return fn
}

// isClockRead reports whether call reads a wall or monotonic clock.
func (c *checker) isClockRead(call *ast.CallExpr) bool {
	fn := c.funcOf(call)
	if fn == nil {
		return false
	}
	if c.wrappers[fn] {
		return true
	}
	if fn.Pkg() != nil && fn.Pkg().Path() == "time" {
		switch fn.Name() {
		case "Now", "Since", "Until":
			return fn.Type().(*types.Signature).Recv() == nil
		}
		return false
	}
	switch fn.Name() {
	case "Now", "NowMS", "MonoNow":
	default:
		return false
	}
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return false
	}
	t := c.info.TypeOf(sel.X)
	if t == nil {
		return false
	}
	obj, _, _ := types.LookupFieldOrMethod(t, true, nil, "AfterFunc")
	return obj != nil
}

// findWrappers marks package functions without parameters whose last
// statement returns a clock value, such as nowMS.  a call to one of them
// counts as a clock read.
func (c *checker) findWrappers() {
	for changed := true; changed; {
		changed = false
		for obj, fd := range c.decls {
			if c.wrappers[obj] || fd.Type.Params.NumFields() != 0 || fd.Type.Results.NumFields() != 1 || len(fd.Body.List) == 0 {
				continue
			}
			ret, ok := fd.Body.List[len(fd.Body.List)-1].(*ast.ReturnStmt)
			if !ok || len(ret.Results) != 1 {
				continue
			}
			tainted := make(map[*types.Var]bool)
			for again := true; again; {
				again = false
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					if c.propagate(n, tainted, false) {
						again = true
					}
					return true
				})
			}
			if c.local(ret.Results[0], tainted) {
				c.wrappers[obj] = true
				changed = true
			}
		}
	}
}

// reachable returns the functions that the entry points reach through
// static references in code that can run during a replay.
func (c *checker) reachable(byName map[string]*ast.FuncDecl) map[*ast.FuncDecl]bool {
	reach := make(map[*ast.FuncDecl]bool)
	var queue []*ast.FuncDecl
	for _, e := range c.cfg.Entries {
		reach[byName[e]] = true
		queue = append(queue, byName[e])
	}
	for len(queue) > 0 {
		fd := queue[0]
		queue = queue[1:]
		c.walkLive(fd.Body, func(n ast.Node) {
			id, ok := n.(*ast.Ident)
			if !ok {
				return
			}
			fn, ok := c.info.Uses[id].(*types.Func)
			if !ok {
				return
			}
			fn = fn.Origin()
			if c.wrappers[fn] {
				return
			}
			if callee := c.decls[fn]; callee != nil && !reach[callee] {
				reach[callee] = true
				queue = append(queue, callee)
			}
		})
	}
	return reach
}

func (c *checker) varOf(x ast.Expr) *types.Var {
	id, ok := ast.Unparen(x).(*ast.Ident)
	if !ok {
		return nil
	}
	if v, ok := c.info.Defs[id].(*types.Var); ok {
		return v
	}
	v, _ := c.info.Uses[id].(*types.Var)
	return v
}

// local reports whether x contains a clock read or a variable in tainted.
func (c *checker) local(x ast.Node, tainted map[*types.Var]bool) bool {
	found := false
	ast.Inspect(x, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			if c.isClockRead(n) {
				found = true
			}
		case *ast.Ident:
			if v, ok := c.info.Uses[n].(*types.Var); ok && tainted[v] {
				found = true
			}
		case *ast.FuncLit:
			return false
		}
		return !found
	})
	return found
}

// propagate marks the variables that n assigns from a local value.  with
// params it also marks the parameters of package functions that n passes a
// local value to.
func (c *checker) propagate(n ast.Node, tainted map[*types.Var]bool, params bool) bool {
	changed := false
	mark := func(v *types.Var) {
		if v != nil && !tainted[v] {
			tainted[v] = true
			changed = true
		}
	}
	switch s := n.(type) {
	case *ast.AssignStmt:
		if len(s.Lhs) == len(s.Rhs) {
			for i := range s.Lhs {
				if c.local(s.Rhs[i], tainted) {
					mark(c.varOf(s.Lhs[i]))
				}
			}
		}
	case *ast.ValueSpec:
		if len(s.Names) == len(s.Values) {
			for i := range s.Names {
				if c.local(s.Values[i], tainted) {
					mark(c.varOf(s.Names[i]))
				}
			}
		}
	case *ast.CallExpr:
		if !params {
			break
		}
		fn := c.funcOf(s)
		fd := c.decls[fn]
		if fd == nil || c.wrappers[fn] {
			break
		}
		var ps []*ast.Ident
		for _, f := range fd.Type.Params.List {
			ps = append(ps, f.Names...)
		}
		for i, a := range s.Args {
			if i < len(ps) && c.local(a, tainted) {
				mark(c.varOf(ps[i]))
			}
		}
	}
	return changed
}

// taint finds the variables in reach that contain a local clock value.  a
// parameter is marked only when a call in reach passes such a value.
func (c *checker) taint(reach map[*ast.FuncDecl]bool) {
	for changed := true; changed; {
		changed = false
		for fd := range reach {
			c.walkLive(fd.Body, func(n ast.Node) {
				if c.propagate(n, c.tainted, true) {
					changed = true
				}
			})
		}
	}
}

func (c *checker) add(rule string, fd *ast.FuncDecl, n ast.Node, text string) {
	p := c.fset.Position(n.Pos())
	f := Finding{
		Rule: rule,
		Func: c.names[fd],
		Pos:  fmt.Sprintf("%s:%d", filepath.Base(p.Filename), p.Line),
		Text: text,
	}
	c.out[f.Pos+" "+f.Key()] = f
}

func isRelational(op token.Token) bool {
	switch op {
	case token.LSS, token.LEQ, token.GTR, token.GEQ:
		return true
	}
	return false
}

// checkApply reports the clock reads, the decisions on clock values, the
// spill watermark reads and the random sources in a function that a replay
// reaches.
func (c *checker) checkApply(fd *ast.FuncDecl) {
	if obj, ok := c.info.Defs[fd.Name].(*types.Func); ok && c.wrappers[obj] {
		return
	}
	c.walkLive(fd.Body, func(n ast.Node) {
		switch n := n.(type) {
		case *ast.CallExpr:
			if c.isClockRead(n) {
				c.add("clock", fd, n, types.ExprString(n))
				return
			}
			fn := c.funcOf(n)
			if fn == nil || fn.Pkg() == nil {
				return
			}
			path := fn.Pkg().Path()
			switch {
			case path == "math/rand" || path == "math/rand/v2" || path == "crypto/rand":
				c.add("random", fd, n, types.ExprString(n))
			case (strings.HasSuffix(path, "/ulid") || strings.HasSuffix(path, "/ulid/v2") || strings.HasSuffix(path, "/uuid")) &&
				(strings.HasPrefix(fn.Name(), "New") || fn.Name() == "Make" || fn.Name() == "MustNew"):
				c.add("random", fd, n, types.ExprString(n))
			case strings.Contains(fn.Name(), "Watermark") && !c.sameRecv(fd, fn):
				c.add("watermark", fd, n, types.ExprString(n))
			}
		case *ast.BinaryExpr:
			if isRelational(n.Op) && (c.local(n.X, c.tainted) || c.local(n.Y, c.tainted)) {
				c.add("clock", fd, n, types.ExprString(n))
			}
		}
	})
}

// sameRecv reports whether fn is a method of the type that fd is a method
// of.  the store that keeps a watermark reads it to keep it, not to decide.
func (c *checker) sameRecv(fd *ast.FuncDecl, fn *types.Func) bool {
	recv := fn.Type().(*types.Signature).Recv()
	if recv == nil || fd.Recv == nil || len(fd.Recv.List) == 0 {
		return false
	}
	t := recv.Type()
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	named, ok := t.(*types.Named)
	return ok && named.Obj().Name() == recvName(fd.Recv.List[0].Type)
}

// isGeneration reports whether x is a run generation.  that is a Generation
// field, or an integer variable whose name says that it is a generation.
func (c *checker) isGeneration(x ast.Expr) bool {
	switch x := ast.Unparen(x).(type) {
	case *ast.SelectorExpr:
		return x.Sel.Name == "Generation"
	case *ast.Ident:
		v := c.varOf(x)
		if v == nil {
			return false
		}
		b, ok := v.Type().Underlying().(*types.Basic)
		if !ok || b.Info()&types.IsInteger == 0 {
			return false
		}
		name := strings.ToLower(x.Name)
		return name == "gen" || strings.HasSuffix(name, "gen") || strings.Contains(name, "generation")
	}
	return false
}

func isOne(x ast.Expr) bool {
	lit, ok := ast.Unparen(x).(*ast.BasicLit)
	return ok && lit.Kind == token.INT && lit.Value == "1"
}

// checkLocal reports, in every function, a run generation that this node
// raises on its own, and a spill watermark that it computes from its own
// clock.  both reach state that a later replay reads.
func (c *checker) checkLocal(fd *ast.FuncDecl) {
	if len(c.cfg.Files) > 0 {
		base := filepath.Base(c.fset.Position(fd.Pos()).Filename)
		keep := false
		for _, f := range c.cfg.Files {
			keep = keep || f == base
		}
		if !keep {
			return
		}
	}
	tainted := make(map[*types.Var]bool)
	for changed := true; changed; {
		changed = false
		c.walkLive(fd.Body, func(n ast.Node) {
			if c.propagate(n, tainted, false) {
				changed = true
			}
		})
	}
	c.walkLive(fd.Body, func(n ast.Node) {
		switch n := n.(type) {
		case *ast.IncDecStmt:
			if n.Tok == token.INC && c.isGeneration(n.X) {
				c.add("generation", fd, n, types.ExprString(n.X)+"++")
			}
		case *ast.BinaryExpr:
			if n.Op == token.ADD && ((c.isGeneration(n.X) && isOne(n.Y)) || (c.isGeneration(n.Y) && isOne(n.X))) {
				c.add("generation", fd, n, types.ExprString(n))
			}
		case *ast.CallExpr:
			fn := c.funcOf(n)
			if fn == nil || !strings.Contains(fn.Name(), "Watermark") {
				return
			}
			for _, a := range n.Args {
				if c.local(a, tainted) {
					c.add("watermark", fd, n, types.ExprString(n))
					return
				}
			}
		}
	})
}

// Filter returns the findings that allow does not list, and the keys of allow
// that match no finding.  a key is a Finding.Key, or the same key with "*" in
// place of the function name.
func Filter(findings []Finding, allow map[string]string) (bad []Finding, unused []string) {
	used := make(map[string]bool)
	for _, f := range findings {
		any := f.Rule + " * " + f.Text
		switch {
		case allow[f.Key()] != "":
			used[f.Key()] = true
		case allow[any] != "":
			used[any] = true
		default:
			bad = append(bad, f)
		}
	}
	for k := range allow {
		if !used[k] {
			unused = append(unused, k)
		}
	}
	sort.Strings(unused)
	return bad, unused
}
