package insights

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// ValidationError is returned when a user SQL query violates syntax, schema,
// function allowlist, or security rules before reaching ClickHouse.
type ValidationError struct {
	Pos     Position
	End     Position
	Code    string
	Message string
}

func (e *ValidationError) Error() string {
	if e.Pos.Line > 0 {
		return fmt.Sprintf("insights: line %d, column %d: %s", e.Pos.Line, e.Pos.Column, e.Message)
	}
	return fmt.Sprintf("insights: %s", e.Message)
}

// Diagnostic converts e into an ERROR-severity Diagnostic for inline UI markers.
func (e *ValidationError) Diagnostic() Diagnostic {
	end := e.End
	if (end == Position{}) {
		end = e.Pos
	}
	code := e.Code
	if code == "" {
		code = "validation-error"
	}
	return Diagnostic{
		Start:    e.Pos,
		End:      end,
		Severity: DiagnosticError,
		Code:     code,
		Message:  e.Message,
	}
}

// ExecutionError wraps a failure that occurred while running a transpiled
// query against ClickHouse.
type ExecutionError struct {
	Err        error
	Start, End Position
}

func (e *ExecutionError) Error() string { return fmt.Sprintf("insights: %s", e.Err) }
func (e *ExecutionError) Unwrap() error { return e.Err }

// Diagnostic converts e into an ERROR-severity Diagnostic spanning the query.
func (e *ExecutionError) Diagnostic() Diagnostic {
	return Diagnostic{
		Start:    e.Start,
		End:      e.End,
		Severity: DiagnosticError,
		Code:     "execution-error",
		Message:  e.Err.Error(),
	}
}

// ExecutionDiagnostic returns e.Diagnostic() with its message rewritten to hide
// internal ClickHouse parameterized view calls and implementation details.
func ExecutionDiagnostic(e *ExecutionError) Diagnostic {
	d := e.Diagnostic()
	d.Message = UserFacingExecutionMessage(d.Message)
	return d
}

var (
	viewRefOnce sync.Once
	viewRefRe   *regexp.Regexp
	viewToTable map[string]string

	// chVersionSuffixRe trims trailing ClickHouse server version tags like
	// "(version 25.3.1.1 (official build))" from exception strings.
	chVersionSuffixRe = regexp.MustCompile(`\s*\(version\s+[^)]*(?:\([^)]*\))?[^)]*\)\s*$`)
)

// UserFacingExecutionMessage rewrites ClickHouse error messages referencing
// internal parameterized view calls (e.g. `insights_runs(account_id=...)`)
// back to the logical table names the user wrote (e.g. `runs`).
func UserFacingExecutionMessage(msg string) string {
	viewRefOnce.Do(buildViewRefRe)
	msg = chVersionSuffixRe.ReplaceAllString(msg, "")

	var b strings.Builder
	pos := 0
	for pos < len(msg) {
		loc := viewRefRe.FindStringSubmatchIndex(msg[pos:])
		if loc == nil {
			b.WriteString(msg[pos:])
			break
		}
		matchStart := pos + loc[0]
		matchEnd := pos + loc[1]
		viewName := msg[pos+loc[2] : pos+loc[3]]
		logical, ok := viewToTable[viewName]
		if !ok {
			b.WriteString(msg[pos:matchEnd])
			pos = matchEnd
			continue
		}
		b.WriteString(msg[pos:matchStart])
		b.WriteString(logical)
		pos = skipBalancedCallArgs(msg, matchEnd)
	}
	return b.String()
}

// skipBalancedCallArgs advances past an optional parenthesized argument list
// after a view name, handling nested parens such as `_CAST(123, 'Int64')` and
// single-quoted string literals. If no `(` follows (ignoring whitespace) or
// parens are unbalanced, it returns start unchanged.
func skipBalancedCallArgs(s string, start int) int {
	i := start
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
		i++
	}
	if i >= len(s) || s[i] != '(' {
		return start
	}
	depth := 0
	inQuote := false
	for i < len(s) {
		ch := s[i]
		if inQuote {
			if ch == '\\' && i+1 < len(s) {
				i += 2
				continue
			}
			if ch == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i += 2
					continue
				}
				inQuote = false
			}
			i++
			continue
		}
		switch ch {
		case '\'':
			inQuote = true
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i + 1
			}
		}
		i++
	}
	return start
}

func buildViewRefRe() {
	viewToTable = make(map[string]string, len(logicalTables))
	views := make([]string, 0, len(logicalTables))
	for name, tbl := range logicalTables {
		viewToTable[tbl.view] = name
		views = append(views, regexp.QuoteMeta(tbl.view))
	}
	// Longest first so insights_step_attempts always matches before insights_steps.
	slices.SortFunc(views, func(a, b string) int { return len(b) - len(a) })
	// Match optional database qualifier and view name; balanced call args are
	// consumed by skipBalancedCallArgs so nested parens like _CAST(...) work.
	viewRefRe = regexp.MustCompile(`(?:\b[a-zA-Z_][a-zA-Z0-9_]*\.)?\b(` + strings.Join(views, "|") + `)\b`)
}
