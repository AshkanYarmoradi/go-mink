package postgres

import (
	"fmt"
	"reflect"

	mink "go-mink.dev"
	"go-mink.dev/internal/readmodel"
)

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
