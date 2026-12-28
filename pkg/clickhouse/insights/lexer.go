package insights

import (
	"fmt"
	"strings"
)

type tokenKind int

const (
	tokIdent tokenKind = iota
	tokQuotedIdent
	tokString
	tokNumber
	tokLParen
	tokRParen
	tokLBracket
	tokRBracket
	tokLBrace
	tokRBrace
	tokComma
	tokSemicolon
	tokDot
	tokDoubleColon
	tokArrow
	tokOperator
)

type token struct {
	Kind       tokenKind
	Value      string   // unquoted/decoded for tokQuotedIdent; raw text otherwise
	Raw        string   // exact source slice
	Start      Position // inclusive start in original SQL
	End        Position // exclusive end in original SQL
	HadComment bool     // true if a comment appeared in the trivia preceding this token
}

func (t token) isKeyword(kw string) bool {
	return t.Kind == tokIdent && strings.EqualFold(t.Value, kw)
}

func (t token) upper() string {
	if t.Kind != tokIdent {
		return ""
	}
	return strings.ToUpper(t.Value)
}

// lexSQL tokenizes a ClickHouse SQL string, tracking exact byte offsets and
// 1-based line/column positions. Comments (-- ..., # ..., and nested /* ... */)
// are stripped while setting HadComment on the following token so the rewriter
// never preserves comment text into the executed SQL.
func lexSQL(src string) ([]token, error) {
	if idx := strings.IndexByte(src, 0); idx >= 0 {
		return nil, &ValidationError{
			Pos:     offsetToPosition(src, idx),
			End:     offsetToPosition(src, idx+1),
			Code:    "syntax-error",
			Message: "NUL byte is not allowed in SQL",
		}
	}

	var tokens []token
	n := len(src)
	i := 0
	line := 1
	col := 1

	pos := func() Position {
		return Position{Offset: i, Line: line, Column: col}
	}

	advance := func() byte {
		c := src[i]
		i++
		if c == '\n' {
			line++
			col = 1
		} else {
			col++
		}
		return c
	}

	hadComment := false

	for i < n {
		c := src[i]

		// Whitespace
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\f' || c == '\v' {
			advance()
			continue
		}

		// Line comment: -- ...
		if c == '-' && i+1 < n && src[i+1] == '-' {
			hadComment = true
			advance()
			advance()
			for i < n && src[i] != '\n' {
				advance()
			}
			continue
		}

		// Hash line comment: # ... (ClickHouse supports # and #! comments)
		if c == '#' {
			hadComment = true
			for i < n && src[i] != '\n' {
				advance()
			}
			continue
		}

		// Block comment: /* ... */ (ClickHouse supports nested block comments)
		if c == '/' && i+1 < n && src[i+1] == '*' {
			hadComment = true
			start := pos()
			advance()
			advance()
			depth := 1
			for i < n && depth > 0 {
				if src[i] == '/' && i+1 < n && src[i+1] == '*' {
					advance()
					advance()
					depth++
				} else if src[i] == '*' && i+1 < n && src[i+1] == '/' {
					advance()
					advance()
					depth--
				} else {
					advance()
				}
			}
			if depth > 0 {
				return nil, &ValidationError{
					Pos:     start,
					End:     pos(),
					Code:    "syntax-error",
					Message: "unterminated block comment",
				}
			}
			continue
		}

		start := pos()

		// Reject dollar-quoted heredocs ($tag$...$tag$) and bare '$' outright
		// so ClickHouse heredoc parsing can never diverge from this lexer.
		if c == '$' {
			advance()
			return nil, &ValidationError{
				Pos:     start,
				End:     pos(),
				Code:    "unsupported-syntax",
				Message: "dollar-quoted strings and '$' tokens are not allowed",
			}
		}

		// Single-quoted string literal: supports '' and \' / \\ escapes.
		if c == '\'' {
			advance()
			closed := false
			for i < n {
				ch := advance()
				if ch == '\\' {
					if i < n {
						advance()
					}
					continue
				}
				if ch == '\'' {
					if i < n && src[i] == '\'' {
						advance()
						continue
					}
					closed = true
					break
				}
			}
			if !closed {
				return nil, &ValidationError{
					Pos:     start,
					End:     pos(),
					Code:    "syntax-error",
					Message: "unterminated string literal",
				}
			}
			raw := src[start.Offset:i]
			tokens = append(tokens, token{
				Kind:       tokString,
				Value:      raw,
				Raw:        raw,
				Start:      start,
				End:        pos(),
				HadComment: hadComment,
			})
			hadComment = false
			continue
		}

		// Quoted identifier: `...` or "..."
		if c == '`' || c == '"' {
			quote := advance()
			var decoded strings.Builder
			closed := false
			for i < n {
				ch := advance()
				if ch == '\\' {
					if i < n {
						next := advance()
						decoded.WriteByte(next)
					}
					continue
				}
				if ch == quote {
					if i < n && src[i] == quote {
						advance()
						decoded.WriteByte(quote)
						continue
					}
					closed = true
					break
				}
				decoded.WriteByte(ch)
			}
			if !closed {
				return nil, &ValidationError{
					Pos:     start,
					End:     pos(),
					Code:    "syntax-error",
					Message: "unterminated quoted identifier",
				}
			}
			raw := src[start.Offset:i]
			tokens = append(tokens, token{
				Kind:       tokQuotedIdent,
				Value:      decoded.String(),
				Raw:        raw,
				Start:      start,
				End:        pos(),
				HadComment: hadComment,
			})
			hadComment = false
			continue
		}

		// Number literal (including leading dot floats like .5 when not
		// immediately following an identifier / closing delimiter).
		if isDigit(c) || (c == '.' && i+1 < n && isDigit(src[i+1]) && !prevCanHaveMemberAccess(tokens)) {
			if c == '0' && i+1 < n && (src[i+1] == 'x' || src[i+1] == 'X') {
				advance()
				advance()
				for i < n && (isHexDigit(src[i]) || src[i] == '_') {
					advance()
				}
			} else if c == '0' && i+1 < n && (src[i+1] == 'b' || src[i+1] == 'B') {
				advance()
				advance()
				for i < n && (src[i] == '0' || src[i] == '1' || src[i] == '_') {
					advance()
				}
			} else {
				for i < n && (isDigit(src[i]) || src[i] == '_') {
					advance()
				}
				if i < n && src[i] == '.' && (i+1 >= n || src[i+1] != '.') {
					advance()
					for i < n && (isDigit(src[i]) || src[i] == '_') {
						advance()
					}
				}
				if i < n && (src[i] == 'e' || src[i] == 'E') {
					// Peek ahead to verify an actual exponent.
					j := i + 1
					if j < n && (src[j] == '+' || src[j] == '-') {
						j++
					}
					if j < n && isDigit(src[j]) {
						advance() // e/E
						if src[i] == '+' || src[i] == '-' {
							advance()
						}
						for i < n && (isDigit(src[i]) || src[i] == '_') {
							advance()
						}
					}
				}
			}
			raw := src[start.Offset:i]
			tokens = append(tokens, token{
				Kind:       tokNumber,
				Value:      raw,
				Raw:        raw,
				Start:      start,
				End:        pos(),
				HadComment: hadComment,
			})
			hadComment = false
			continue
		}

		// Unquoted identifier or keyword
		if isIdentStart(c) {
			advance()
			for i < n && isIdentPart(src[i]) {
				advance()
			}
			raw := src[start.Offset:i]
			tokens = append(tokens, token{
				Kind:       tokIdent,
				Value:      raw,
				Raw:        raw,
				Start:      start,
				End:        pos(),
				HadComment: hadComment,
			})
			hadComment = false
			continue
		}

		// Two-character operators
		if i+1 < n {
			two := src[i : i+2]
			switch two {
			case "::":
				advance()
				advance()
				tokens = append(tokens, token{Kind: tokDoubleColon, Value: two, Raw: two, Start: start, End: pos(), HadComment: hadComment})
				hadComment = false
				continue
			case "->":
				advance()
				advance()
				tokens = append(tokens, token{Kind: tokArrow, Value: two, Raw: two, Start: start, End: pos(), HadComment: hadComment})
				hadComment = false
				continue
			case "!=", "<>", "<=", ">=", "==", "||":
				advance()
				advance()
				tokens = append(tokens, token{Kind: tokOperator, Value: two, Raw: two, Start: start, End: pos(), HadComment: hadComment})
				hadComment = false
				continue
			}
		}

		// Single-character punctuation & operators
		advance()
		raw := src[start.Offset:i]
		var kind tokenKind
		switch c {
		case '(':
			kind = tokLParen
		case ')':
			kind = tokRParen
		case '[':
			kind = tokLBracket
		case ']':
			kind = tokRBracket
		case '{':
			kind = tokLBrace
		case '}':
			kind = tokRBrace
		case ',':
			kind = tokComma
		case ';':
			kind = tokSemicolon
		case '.':
			kind = tokDot
		case '=', '<', '>', '+', '-', '*', '/', '%', '?', ':', '!', '~', '&', '|', '^':
			kind = tokOperator
		default:
			return nil, &ValidationError{
				Pos:     start,
				End:     pos(),
				Code:    "syntax-error",
				Message: fmt.Sprintf("unexpected character %q", c),
			}
		}
		tokens = append(tokens, token{
			Kind:       kind,
			Value:      raw,
			Raw:        raw,
			Start:      start,
			End:        pos(),
			HadComment: hadComment,
		})
		hadComment = false
	}

	return tokens, nil
}

func prevCanHaveMemberAccess(tokens []token) bool {
	if len(tokens) == 0 {
		return false
	}
	switch tokens[len(tokens)-1].Kind {
	case tokIdent, tokQuotedIdent, tokRParen, tokRBracket:
		return true
	default:
		return false
	}
}

func isDigit(c byte) bool {
	return c >= '0' && c <= '9'
}

func isHexDigit(c byte) bool {
	return isDigit(c) || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func isIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isIdentPart(c byte) bool {
	return isIdentStart(c) || isDigit(c)
}

func offsetToPosition(src string, offset int) Position {
	if offset < 0 {
		offset = 0
	}
	if offset > len(src) {
		offset = len(src)
	}
	line := 1
	col := 1
	for i := 0; i < offset; i++ {
		if src[i] == '\n' {
			line++
			col = 1
		} else {
			col++
		}
	}
	return Position{Offset: offset, Line: line, Column: col}
}
