package postgres

import (
	"fmt"
	"reflect"
	"slices"
	"time"

	mink "go-mink.dev"
)

func (r *PostgresRepository[T]) insertRow(row []mink.Assignment, keys []string, scope relationScope, bind func(any) string, lateral bool) ([]string, []mink.Assignment, []string, error) {
	// Keep the ordinary insert validator responsible for duplicates, key
	// presence and literals. Substitute a typed witness for each expression
	// only after checking its source and destination against model metadata.
	fields := slices.Clone(row)
	values := make([]string, len(row))
	for i, a := range row {
		_, idx, err := r.modelField(a.Field)
		if err != nil {
			return nil, nil, nil, err
		}
		dst := r.modelType.Field(idx)
		expr, err := insertExpression(a.Value, dst, scope, bind)
		if err != nil {
			return nil, nil, nil, err
		}
		if expr != "" {
			values[i] = expr
			typ := scalarType(dst.Type)
			value := reflect.Zero(typ)
			if typ.Kind() == reflect.Slice {
				value = reflect.MakeSlice(typ, 0, 0)
			}
			fields[i].Value = value.Interface()
		}
	}
	insert, conflict, err := mink.PrepareInsert[T](fields, keys)
	if err != nil {
		return nil, nil, nil, err
	}
	for i, a := range insert {
		if values[i] != "" {
			continue
		}
		values[i] = bind(a.Value)
		if lateral {
			// A VALUES table outside the INSERT target has no destination
			// type context. Cast only to known built-in types.
			_, idx, err := r.modelField(a.Field)
			if err != nil {
				return nil, nil, nil, err
			}
			cast, err := insertCast(r.modelType.Field(idx))
			if err != nil {
				return nil, nil, nil, err
			}
			values[i] += "::pg_catalog." + cast
		}
	}
	return values, insert, conflict, nil
}

type secondsOffset struct {
	column  Column
	seconds float64
}

// AddSeconds projects a timestamptz source column shifted by d.Seconds()
// in InsertPlan. PostgreSQL make_interval applies its own rounding of
// fractional seconds. Use Add when an exact microsecond offset is required.
func (c Column) AddSeconds(d time.Duration) secondsOffset {
	return secondsOffset{column: c, seconds: d.Seconds()}
}

func insertExpression(value any, dst reflect.StructField, scope relationScope, bind func(any) string) (string, error) {
	var ref Column
	switch v := value.(type) {
	case clockValue:
		return v.sql(dst, bind)
	case Column:
		ref = v
	case timestampOffset:
		ref = v.column
	case secondsOffset:
		ref = v.column
	default:
		return "", nil
	}
	expr, src, err := scope.lookup(string(ref), modelField)
	if err != nil {
		return "", err
	}
	if !comparableColumns(dst, src) {
		return "", fmt.Errorf("%w: incompatible insert source %q for %q", mink.ErrInvalidQuery, ref, dst.Name)
	}
	if offset, ok := value.(timestampOffset); ok {
		return TransactionTime().Add(offset.offset).offsetSQL(expr, src, bind)
	}
	if offset, ok := value.(secondsOffset); ok {
		if scalarType(src.Type) != reflect.TypeFor[time.Time]() || comparisonFamily(src) != "TIMESTAMPTZ" {
			return "", fmt.Errorf("%w: interval needs a timestamptz field", mink.ErrInvalidQuery)
		}
		return "(" + expr + " + pg_catalog.make_interval(secs => " + bind(offset.seconds) + "::pg_catalog.float8))", nil
	}
	return expr, nil
}

func insertCast(field reflect.StructField) (string, error) {
	switch comparisonFamily(field) {
	case "UUID":
		return "uuid", nil
	case "TEXT":
		return "text", nil
	case "TIMESTAMPTZ":
		return "timestamptz", nil
	case "NUMERIC":
		return "numeric", nil
	case "BOOLEAN":
		return "bool", nil
	case "BYTEA":
		return "bytea", nil
	default:
		return "", fmt.Errorf("%w: unsupported two-row projection literal for %q", mink.ErrInvalidQuery, field.Name)
	}
}
