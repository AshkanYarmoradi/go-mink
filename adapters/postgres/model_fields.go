package postgres

import (
	"fmt"
	"reflect"
	"strings"
	"unicode/utf8"

	mink "go-mink.dev"
	"go-mink.dev/internal/readmodel"
)

// catalogName validates a physical name used as a bound catalog value or
// quoted identifier. PostgreSQL truncates names longer than 63 bytes.
func catalogName(name string) bool {
	return name != "" && len(name) <= 63 && utf8.ValidString(name) && !strings.ContainsRune(name, '\x00')
}

func (r *PostgresRepository[T]) modelField(name string) (string, int, error) {
	return modelField(r.modelType, name)
}

// modelField resolves the same Go names and mapped columns as guarded updates.
// Returning the struct index lets callers check the Go type before building SQL.
func modelField(typ reflect.Type, name string) (string, int, error) {
	var column string
	index := -1
	for i := range typ.NumField() {
		field := typ.Field(i)
		col, skip := readmodel.ColumnName(field)
		if skip || !field.IsExported() || (field.Name != name && col != name) {
			continue
		}
		if index >= 0 || isValidIdentifier(col) != "" {
			return "", -1, fmt.Errorf("%w: ambiguous or invalid field %q", mink.ErrInvalidQuery, name)
		}
		column, index = col, i
	}
	if index < 0 {
		return "", -1, fmt.Errorf("%w: unknown field %q", mink.ErrInvalidQuery, name)
	}
	// A Go name can be unique even if its mapped column is ambiguous.
	if name != column {
		return modelField(typ, column)
	}
	return column, index, nil
}

// Reject custom storage types that would change the precision or overflow
// behavior promised by the model's signed integer type.
func integerColumn(model reflect.Type, name string) (string, int, error) {
	column, index, err := modelField(model, name)
	if err != nil {
		return "", -1, err
	}
	field := model.Field(index)
	mapping, _ := parseFieldTag(field)
	sqlType := strings.ToUpper(strings.TrimSpace(mapping.SQLType))
	var valid bool
	switch scalarType(field.Type).Kind() {
	case reflect.Int16:
		valid = sqlType == "SMALLINT" || sqlType == "INT2"
	case reflect.Int32, reflect.Int:
		valid = sqlType == "INTEGER" || sqlType == "INT" || sqlType == "INT4"
	case reflect.Int64:
		valid = sqlType == "BIGINT" || sqlType == "INT8"
	}
	if !valid {
		return "", -1, fmt.Errorf("%w: incompatible integer mapping for %q", mink.ErrInvalidQuery, name)
	}
	return column, index, nil
}

func (r *PostgresRepository[T]) validateComputed(set []mink.Assignment) error {
	for _, a := range set {
		if _, ok := a.Value.(mink.IntegerExpression); ok {
			if _, _, err := integerColumn(r.modelType, a.Field); err != nil {
				return err
			}
		}
	}
	return nil
}
