package postgres

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	mink "go-mink.dev"
)

// TableDefinition describes a CREATE TABLE IF NOT EXISTS operation. Names are
// physical identifiers, with an empty Schema selecting the session search_path.
// PrimaryKey and each Unique key list physical columns in index order.
type TableDefinition struct {
	Schema, Name string
	Columns      []ColumnDefinition
	PrimaryKey   []string
	Unique       [][]string
}

// ColumnDefinition declares a non-nullable column unless Nullable is true.
// Default accepts bool, int, int64, string or TransactionTime() for the
// corresponding type. A nil default omits DEFAULT. OneOf is a text check.
// ByteLength applies inclusive octet_length bounds to a bytea column.
type ColumnDefinition struct {
	Name       string
	Type       ColumnKind
	Nullable   bool
	Default    any
	OneOf      []string
	ByteLength *ByteRange
	References *ColumnReference
}

// ColumnKind identifies a supported PostgreSQL built-in column type.
type ColumnKind string

// Supported column kinds.
const (
	TextType        ColumnKind = "text"
	BooleanType     ColumnKind = "bool"
	IntegerType     ColumnKind = "int4"
	BigIntType      ColumnKind = "int8"
	DateType        ColumnKind = "date"
	TimestampTZType ColumnKind = "timestamptz"
	UUIDType        ColumnKind = "uuid"
	ByteaType       ColumnKind = "bytea"
)

// ByteRange specifies inclusive lower and upper byte limits.
type ByteRange struct{ Min, Max int32 }

// ColumnReference identifies a foreign key target in the same schema.
type ColumnReference struct{ Table, Column string }

// CreateTables validates the whole plan before sending one ordered script
// through the supplied *sql.DB or *sql.Tx. On a pool PostgreSQL executes the
// script in one implicit transaction. The caller retains ownership of a tx.
// No schema creation, existing-table repair, or retry is attempted.
func CreateTables(ctx context.Context, db dbExecutor, tables ...TableDefinition) error {
	if err := requireExecutor(db); err != nil {
		return err
	}
	if len(tables) == 0 {
		return fmt.Errorf("%w: no table definitions", mink.ErrInvalidQuery)
	}
	script := make([]string, len(tables))
	seen := make(map[[2]string]bool)
	for i, t := range tables {
		key := [2]string{t.Schema, t.Name}
		if seen[key] {
			return fmt.Errorf("%w: duplicate table %q", mink.ErrInvalidQuery, t.Name)
		}
		seen[key] = true
		stmt, err := t.createSQL()
		if err != nil {
			return fmt.Errorf("mink/postgres: define table %q: %w", t.Name, err)
		}
		script[i] = stmt
	}
	if _, err := db.ExecContext(ctx, strings.Join(script, ";\n")); err != nil {
		return fmt.Errorf("mink/postgres: create tables: %w", err)
	}
	return nil
}

func (t TableDefinition) createSQL() (string, error) {
	if (t.Schema != "" && !catalogName(t.Schema)) || !catalogName(t.Name) {
		return "", fmt.Errorf("%w: invalid table identifier", mink.ErrInvalidQuery)
	}
	var definitions []string
	fields := make(map[string]ColumnDefinition)
	for _, c := range t.Columns {
		if _, ok := fields[c.Name]; ok || !catalogName(c.Name) {
			return "", fmt.Errorf("%w: invalid or duplicate column %q", mink.ErrInvalidQuery, c.Name)
		}
		fields[c.Name] = c
		def, err := c.sql(t.Schema)
		if err != nil {
			return "", fmt.Errorf("column %q: %w", c.Name, err)
		}
		definitions = append(definitions, def)
	}
	for i, key := range append([][]string{t.PrimaryKey}, t.Unique...) {
		kind := "UNIQUE"
		if i == 0 {
			kind = "PRIMARY KEY"
		}
		if len(key) == 0 {
			return "", fmt.Errorf("%w: empty %s", mink.ErrInvalidQuery, kind)
		}
		seen := make(map[string]bool)
		for _, name := range key {
			field, ok := fields[name]
			if !ok || seen[name] || (i == 0 && field.Nullable) {
				return "", fmt.Errorf("%w: invalid %s column %q", mink.ErrInvalidQuery, kind, name)
			}
			seen[name] = true
		}
		definitions = append(definitions, kind+" ("+quotedColumns(key)+")")
	}
	return "CREATE TABLE IF NOT EXISTS " + quoteQualifiedTable(t.Schema, t.Name) + " (" + strings.Join(definitions, ", ") + ")", nil
}

func (c ColumnDefinition) sql(schema string) (string, error) {
	switch c.Type {
	case TextType, BooleanType, IntegerType, BigIntType, DateType, TimestampTZType, UUIDType, ByteaType:
	default:
		return "", fmt.Errorf("%w: unsupported column type", mink.ErrInvalidQuery)
	}
	col := quoteIdentifier(c.Name)
	def := col + " pg_catalog." + string(c.Type)
	if !c.Nullable {
		def += " NOT NULL"
	}
	if c.Default != nil {
		value, err := c.defaultSQL()
		if err != nil {
			return "", err
		}
		def += " DEFAULT " + value
	}
	if c.OneOf != nil {
		if c.Type != TextType || len(c.OneOf) == 0 {
			return "", fmt.Errorf("%w: OneOf requires text and at least one choice", mink.ErrInvalidQuery)
		}
		values := make([]string, len(c.OneOf))
		for i, s := range c.OneOf {
			value, err := ddlText(s)
			if err != nil {
				return "", err
			}
			values[i] = value
		}
		def += " CHECK (" + col + " IN (" + strings.Join(values, ", ") + "))"
	}
	if r := c.ByteLength; r != nil {
		if c.Type != ByteaType || r.Min < 0 || r.Max < r.Min {
			return "", fmt.Errorf("%w: invalid bytea length check", mink.ErrInvalidQuery)
		}
		def += fmt.Sprintf(" CHECK (pg_catalog.octet_length(%s) BETWEEN %d AND %d)", col, r.Min, r.Max)
	}
	if ref := c.References; ref != nil {
		if !catalogName(ref.Table) || !catalogName(ref.Column) {
			return "", fmt.Errorf("%w: invalid foreign key reference", mink.ErrInvalidQuery)
		}
		def += " REFERENCES " + quoteQualifiedTable(schema, ref.Table) + " (" + quoteIdentifier(ref.Column) + ")"
	}
	return def, nil
}

func (c ColumnDefinition) defaultSQL() (string, error) {
	switch v := c.Default.(type) {
	case string:
		if c.Type == TextType {
			return ddlText(v)
		}
	case bool:
		if c.Type == BooleanType {
			return strconv.FormatBool(v), nil
		}
	case int:
		return c.integerDefault(int64(v))
	case int64:
		return c.integerDefault(v)
	case clockValue:
		if c.Type == TimestampTZType && v == TransactionTime() {
			return "pg_catalog.transaction_timestamp()", nil
		}
	}
	return "", fmt.Errorf("%w: unsupported default for %s", mink.ErrInvalidQuery, c.Type)
}

func (c ColumnDefinition) integerDefault(n int64) (string, error) {
	if c.Type == BigIntType || c.Type == IntegerType && n >= math.MinInt32 && n <= math.MaxInt32 {
		return strconv.FormatInt(n, 10), nil
	}
	return "", fmt.Errorf("%w: invalid integer default for %s", mink.ErrInvalidQuery, c.Type)
}

// PostgreSQL utility statements cannot bind data parameters. E strings
// escape both special characters independently of standard_conforming_strings.
func ddlText(value string) (string, error) {
	if !utf8.ValidString(value) || strings.ContainsRune(value, '\x00') {
		return "", fmt.Errorf("%w: invalid text literal", mink.ErrInvalidQuery)
	}
	return "E'" + strings.NewReplacer("\\", "\\\\", "'", "''").Replace(value) + "'", nil
}
