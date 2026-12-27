package postgres

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	mink "go-mink.dev"
)

// Unexported so callers can supply untyped string constants but cannot
// convert runtime strings into executable SQL or operation names.
type literal string

// SQLPart is a quoted identifier, parameter reference, or code-controlled SQL fragment.
type SQLPart struct {
	text string
	err  error
}

// SQL returns the rendered fragment for definition tests. It can contain
// sensitive identifiers or literals and must stay out of routine logs.
func (p SQLPart) SQL() (string, error) {
	if p.text == "" || p.err != nil {
		return "", mink.ErrInvalidQuery
	}
	return p.text, nil
}

// Ident quotes one or more exact PostgreSQL name components. Pass a single
// name to retain search_path resolution. A dot in a component is literal.
func Ident(names ...string) SQLPart {
	if len(names) == 0 {
		return invalidPart()
	}
	quoted := make([]string, len(names))
	for i, name := range names {
		if !catalogName(name) {
			return invalidPart()
		}
		quoted[i] = quoteIdentifier(name)
	}
	return SQLPart{text: strings.Join(quoted, ".")}
}

func invalidPart() SQLPart {
	return SQLPart{err: fmt.Errorf("%w: invalid SQL fragment or identifier", mink.ErrInvalidQuery)}
}

// Placeholder refers to an argument at a one-based PostgreSQL parameter position.
func Placeholder(position int) SQLPart {
	if position < 1 || position > 65535 {
		return invalidPart()
	}
	return SQLPart{text: "$" + strconv.Itoa(position)}
}

// Fragment composes a constant template with one SQLPart per {{}} marker.
// Place markers at token boundaries outside quotes and comments. Use $1, $2,
// etc. for data. Fragments are never reparsed as templates.
func Fragment(template literal, parts ...SQLPart) SQLPart {
	rest := string(template)
	var b strings.Builder
	for _, part := range parts {
		before, after, ok := strings.Cut(rest, "{{}}")
		if !ok || part.err != nil || part.text == "" || !completeTokens(before) {
			return invalidPart()
		}
		b.WriteString(before)
		b.WriteString(part.text)
		rest = after
	}
	if strings.Contains(rest, "{{}}") || strings.ContainsRune(string(template), 0) {
		return invalidPart()
	}
	b.WriteString(rest)
	return SQLPart{text: b.String()}
}

// JoinSQL combines a nonempty list of parts with a constant separator.
func JoinSQL(separator literal, parts ...SQLPart) SQLPart {
	if len(parts) == 0 || !completeTokens(string(separator)) {
		return invalidPart()
	}
	var b strings.Builder
	for i, p := range parts {
		if p.err != nil || p.text == "" {
			return invalidPart()
		}
		if i > 0 {
			b.WriteString(string(separator))
		}
		b.WriteString(p.text)
	}
	return SQLPart{text: b.String()}
}

// ResultShape declares how the caller consumes a statement.
type ResultShape uint8

const (
	// Command returns the driver's result, including the affected row count.
	Command ResultShape = iota + 1
	// One reads the first row and reports sql.ErrNoRows for an empty result.
	One
	// Many opens a sequential result stream.
	Many
	// Script runs a trusted, parameterless batch through PostgreSQL's transactional DDL path.
	Script
)

// Binding is a set of permitted database/sql handles. Combine flags with |.
type Binding uint8

const (
	// OnPool permits a standalone operation on a PostgreSQL *sql.DB.
	OnPool Binding = 1 << iota
	// InTx permits a caller-owned *sql.Tx or a migration verifier's read handle.
	InTx
	// OnSession permits a pinned *sql.Conn owned by the caller.
	OnSession
)

// Statement is an immutable PostgreSQL operation. Declare with Native or
// Privileged. All construction errors are reported before execution.
type Statement struct {
	id         string
	shape      ResultShape
	binding    Binding
	query      SQLPart
	privileged bool
}

var operationID = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,95}$`)

// Native declares one reviewed statement with a stable diagnostic ID.
// Only constants can provide the ID and template. Use Ident for dynamic
// names and pass data separately at execution. The shape is a consumption
// contract, not an authorization check. Enforce reads with database roles
// or a read-only transaction.
func Native(id literal, shape ResultShape, binding Binding, template literal, parts ...SQLPart) Statement {
	return Statement{id: string(id), shape: shape, binding: binding, query: Fragment(template, parts...)}
}

// Privileged explicitly marks an administrative command or script. Outside
// a caller transaction the adapter owns a transaction for this operation.
// It grants no permissions and must be paired with an authorized database role.
func Privileged(id literal, shape ResultShape, binding Binding, template literal, parts ...SQLPart) Statement {
	s := Native(id, shape, binding, template, parts...)
	s.privileged = true
	return s
}

func (s Statement) validate(shape ResultShape, handle Binding, argc int) error {
	if s.query.err != nil {
		return s.query.err
	}
	if !operationID.MatchString(s.id) || s.shape != shape || s.binding&handle == 0 ||
		s.binding & ^(OnPool|InTx|OnSession) != 0 || argc > 65535 || !hasMigrationSQL(s.query.text) {
		return fmt.Errorf("%w: invalid PostgreSQL operation, result shape or binding", mink.ErrInvalidQuery)
	}
	if shape == Script {
		if !s.privileged || argc != 0 {
			return fmt.Errorf("%w: scripts require privileged execution without arguments", mink.ErrInvalidQuery)
		}
	} else if (s.privileged && shape != Command) || !singleStatement(s.query.text) {
		return fmt.Errorf("%w: expected one statement without transaction control", mink.ErrInvalidQuery)
	}
	return nil
}
