package postgres

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// Native accepts a deliberately small set of top-level commands. This is
// a guard against accidental batches and transaction control in reviewed
// definitions. Authorization belongs to PostgreSQL. Use Script for function
// bodies, dollar-quoted strings and multi-command DDL.
var statementStart = regexp.MustCompile(`(?i)^(select|with|values|insert|update|delete|merge|create|alter|drop|truncate|set[[:space:]]+local|show)\b`)

func singleStatement(query string) bool {
	s := strings.TrimSpace(query)
	return statementStart.MatchString(s) && scanTokens(strings.TrimSuffix(s, ";"), false)
}

// Each template segment preceding a marker must end outside quotes and
// comments. Otherwise a quote inside an identifier could terminate a string.
// Script templates with dynamic identifiers may also contain semicolons.
func completeTokens(s string) bool {
	return scanTokens(s, true)
}

func scanTokens(input string, allowBatch bool) bool {
	s := input
	for len(s) > 0 {
		var ok bool
		switch {
		case s[0] == 0 || (s[0] == ';' && !allowBatch):
			return false
		case strings.HasPrefix(s, "--"):
			i := strings.IndexAny(s, "\r\n")
			if i < 0 {
				return !allowBatch
			}
			s = s[i+1:]
		case strings.HasPrefix(s, "/*"):
			s, ok = afterBlockComment(s)
			if !ok {
				return false
			}
		case s[0] == '\'' || s[0] == '"':
			s, ok = afterQuoted(s)
			if !ok {
				return false
			}
		case s[0] == '$' && (len(s) == 1 || s[1] < '0' || s[1] > '9'):
			if !allowBatch {
				return false
			}
			s, ok = afterDollarQuoted(input, len(input)-len(s))
			if !ok {
				return false
			}
		default:
			s = s[1:]
		}
	}
	return true
}

// A dollar sign attached to an unquoted identifier is part of its name.
// Script delimiters must match exactly, including the case of the tag.
func afterDollarQuoted(input string, start int) (string, bool) {
	if start > 0 && (tagByte(input[start-1]) || input[start-1] == '$') {
		return "", false
	}
	tag, body, ok := strings.Cut(input[start+1:], "$")
	if !ok {
		return "", false
	}
	for i := 0; i < len(tag); i++ {
		if !tagByte(tag[i]) {
			return "", false
		}
	}
	_, tail, closed := strings.Cut(body, input[start:start+len(tag)+2])
	return tail, closed
}

func tagByte(c byte) bool {
	return c == '_' || c >= utf8.RuneSelf || c >= 'A' && c <= 'Z' ||
		c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
}

func afterQuoted(s string) (string, bool) {
	delim := s[0]
	for i := 1; i < len(s); i++ {
		if delim == '\'' && s[i] == '\\' && i+1 < len(s) && s[i+1] == '\'' {
			return "", false
		}
		if s[i] != delim {
			continue
		}
		if i+1 < len(s) && s[i+1] == delim {
			i++
			continue
		}
		return s[i+1:], true
	}
	return "", false
}

// SpelledIdent resolves one SQL identifier spelling. Unquoted ASCII letters
// fold to lower case. Double-quoted names retain their exact spelling.
// Use Ident instead when you already have the physical name.
func SpelledIdent(name string) SQLPart {
	return Ident(physicalIdentifier(name))
}

func physicalIdentifier(name string) string {
	if !utf8.ValidString(name) {
		return ""
	}
	if strings.HasPrefix(name, `"`) {
		if tail, ok := afterQuoted(name); !ok || tail != "" {
			return ""
		}
		return strings.ReplaceAll(name[1:len(name)-1], `""`, `"`)
	}
	var b strings.Builder
	for i, r := range name {
		switch {
		case r >= 'A' && r <= 'Z':
			r += 'a' - 'A'
		case r >= 'a' && r <= 'z' || r == '_' || r >= 128:
		case i > 0 && (r == '$' || r >= '0' && r <= '9'):
		default:
			return ""
		}
		b.WriteRune(r)
	}
	return b.String()
}
