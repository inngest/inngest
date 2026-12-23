package puritycheck

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRunFollowsGenericReceiversAndExplicitTypeArgs verifies that puritycheck
// traverses through instantiated generic method receivers (e.g., T[A, B].Entry
// calling t.helper()) and explicit-type-argument generic calls (e.g.,
// genericHelper[int]()) rather than silently dropping synthetic go/types.Func
// instantiations where fn != fn.Origin().
func TestRunFollowsGenericReceiversAndExplicitTypeArgs(t *testing.T) {
	dir := t.TempDir()
	goMod := "module example.com/puritytest\n\ngo 1.24\n"
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goMod), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}

	src := `package puritytest

import "time"

type Table[A any, B any] struct {
	last int64
}

func (t *Table[A, B]) Entry() {
	t.helper()
}

func (t *Table[A, B]) helper() {
	t.last = time.Now().UnixNano()
}

func (t *Table[A, B]) CleanEntry(v int64) {
	t.cleanHelper(v)
}

func (t *Table[A, B]) cleanHelper(v int64) {
	t.last = v
}

func GenericEntry(dst *int64) {
	genericHelper[int64](dst)
}

func genericHelper[T ~int64](dst *T) {
	*dst = T(time.Now().UnixNano())
}
`
	if err := os.WriteFile(filepath.Join(dir, "sample.go"), []byte(src), 0o600); err != nil {
		t.Fatalf("write sample.go: %v", err)
	}

	// Negative control 1: generic 2-type-parameter receiver method calling a
	// private helper on the same generic receiver that reads time.Now().
	findings, err := Run(Config{
		Dir:     dir,
		Entries: []string{"Table.Entry"},
		Files:   []string{"sample.go"},
	})
	if err != nil {
		t.Fatalf("Run(Table.Entry): %v", err)
	}
	if len(findings) == 0 {
		t.Fatalf("expected clock finding inside generic Table.helper, got none")
	}
	foundHelper := false
	for _, f := range findings {
		if f.Rule == "clock" && f.Func == "Table.helper" && strings.Contains(f.Text, "time.Now()") {
			foundHelper = true
		}
	}
	if !foundHelper {
		t.Fatalf("expected clock finding in Table.helper, got %v", findings)
	}

	// Negative control 2: explicit type-argument generic call reaching time.Now().
	findings, err = Run(Config{
		Dir:     dir,
		Entries: []string{"GenericEntry"},
		Files:   []string{"sample.go"},
	})
	if err != nil {
		t.Fatalf("Run(GenericEntry): %v", err)
	}
	foundGeneric := false
	for _, f := range findings {
		if f.Rule == "clock" && f.Func == "genericHelper" && strings.Contains(f.Text, "time.Now()") {
			foundGeneric = true
		}
	}
	if !foundGeneric {
		t.Fatalf("expected clock finding in genericHelper, got %v", findings)
	}

	// Clean generic control: zero findings.
	findings, err = Run(Config{
		Dir:     dir,
		Entries: []string{"Table.CleanEntry"},
		Files:   []string{"sample.go"},
	})
	if err != nil {
		t.Fatalf("Run(Table.CleanEntry): %v", err)
	}
	if len(findings) != 0 {
		t.Fatalf("expected zero findings for Table.CleanEntry, got %v", findings)
	}
}
