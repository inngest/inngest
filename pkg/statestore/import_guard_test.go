package statestore_test

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// forbiddenImportPrefixes lists Inngest domain packages that pkg/statestore
// must not depend on. Any import matching one of these prefixes is rejected
// unless explicitly listed in the shrinking allowlists below.
var forbiddenImportPrefixes = []string{
	"github.com/inngest/inngest/pkg/execution/",
	"github.com/inngest/inngest/pkg/consts",
	"github.com/inngest/inngest/pkg/enums",
	"github.com/inngest/inngest/pkg/constraintapi",
}

// nonTestAllowlist maps a package directory (relative to pkg/statestore) to
// the set of temporarily allowed forbidden imports in non-test Go files.
// Entries are removed as domain dependencies are lifted out; stale entries
// fail the test so the allowlist only shrinks.
var nonTestAllowlist = map[string][]string{
	"engine": {
		"github.com/inngest/inngest/pkg/constraintapi",
		"github.com/inngest/inngest/pkg/execution/state",
		"github.com/inngest/inngest/pkg/execution/state/v2",
	},
	"cluster": {
		"github.com/inngest/inngest/pkg/execution/state",
		"github.com/inngest/inngest/pkg/execution/state/v2",
	},
}

// internalTestAllowlist maps a package directory (relative to pkg/statestore)
// to the set of temporarily allowed forbidden imports in internal *_test.go
// files (those whose package name does not end in "_test").
// External black-box *_test packages are exempt because they exercise the
// pkg/execution/state/statestore adapter end-to-end.
var internalTestAllowlist = map[string][]string{
	"engine": {
		"github.com/inngest/inngest/pkg/constraintapi",
		"github.com/inngest/inngest/pkg/consts",
		"github.com/inngest/inngest/pkg/enums",
		"github.com/inngest/inngest/pkg/execution/state",
		"github.com/inngest/inngest/pkg/execution/state/redis_state",
		"github.com/inngest/inngest/pkg/execution/state/v2",
	},
	"cluster": {
		"github.com/inngest/inngest/pkg/execution/state/v2",
	},
}

func isForbiddenImport(imp string) bool {
	for _, prefix := range forbiddenImportPrefixes {
		if strings.HasSuffix(prefix, "/") {
			if strings.HasPrefix(imp, prefix) {
				return true
			}
		} else if imp == prefix || strings.HasPrefix(imp, prefix+"/") {
			return true
		}
	}
	return false
}

func TestImportGuard(t *testing.T) {
	fset := token.NewFileSet()

	nonTestAllowed := toNestedSet(nonTestAllowlist)
	internalTestAllowed := toNestedSet(internalTestAllowlist)

	nonTestSeen := make(map[string]map[string]bool)
	internalTestSeen := make(map[string]map[string]bool)

	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "testdata" || strings.HasPrefix(d.Name(), ".") && d.Name() != "." {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}

		f, parseErr := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if parseErr != nil {
			t.Errorf("parse %s: %v", path, parseErr)
			return nil
		}

		isTestFile := strings.HasSuffix(d.Name(), "_test.go")
		if isTestFile && strings.HasSuffix(f.Name.Name, "_test") {
			// External black-box *_test package: exempt.
			return nil
		}

		pkgDir := filepath.ToSlash(filepath.Dir(path))
		allowed := nonTestAllowed[pkgDir]
		seenMap := nonTestSeen
		kind := "non-test"
		if isTestFile {
			allowed = internalTestAllowed[pkgDir]
			seenMap = internalTestSeen
			kind = "internal-test"
		}

		for _, spec := range f.Imports {
			imp := strings.Trim(spec.Path.Value, `"`)
			if !isForbiddenImport(imp) {
				continue
			}
			if seenMap[pkgDir] == nil {
				seenMap[pkgDir] = make(map[string]bool)
			}
			seenMap[pkgDir][imp] = true

			if !allowed[imp] {
				t.Errorf("%s (%s): forbidden domain import %q not in allowlist for package %q", path, kind, imp, pkgDir)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk pkg/statestore: %v", err)
	}

	checkStaleAllowlist(t, "non-test", nonTestAllowlist, nonTestSeen)
	checkStaleAllowlist(t, "internal-test", internalTestAllowlist, internalTestSeen)
}

func toNestedSet(m map[string][]string) map[string]map[string]bool {
	out := make(map[string]map[string]bool, len(m))
	for dir, imps := range m {
		s := make(map[string]bool, len(imps))
		for _, imp := range imps {
			s[imp] = true
		}
		out[dir] = s
	}
	return out
}

func checkStaleAllowlist(t *testing.T, kind string, allow map[string][]string, seen map[string]map[string]bool) {
	t.Helper()
	dirs := make([]string, 0, len(allow))
	for dir := range allow {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)
	for _, dir := range dirs {
		for _, imp := range allow[dir] {
			if !seen[dir][imp] {
				t.Errorf("%s allowlist entry %q for package %q is stale and should be removed", kind, imp, dir)
			}
		}
	}
}
