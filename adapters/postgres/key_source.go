package postgres

import (
	"fmt"
	"maps"
	"reflect"

	mink "go-mink.dev"
)

type keySource struct {
	table Relation
	key   string
	field string
}

// FromKey copies a single field by a source's explicitly tagged, unique
// string primary key. Use it as the value of mink.Set in UpdateJoined.
// A missing source assigns SQL NULL, so a NOT NULL destination rejects the
// write. A broken uniqueness invariant produces a cardinality error.
func FromKey(table Relation, key, field string) keySource {
	return keySource{table, key, field}
}

func (s keySource) subquery(outer relationScope, b *conditionBuilder, field string) (string, error) {
	scope := maps.Clone(outer)
	table, err := scope.add(b.from, s.table)
	if err != nil {
		return "", err
	}
	key, err := s.table.declaredKey()
	if err != nil {
		return "", err
	}
	id, typ, err := scope.lookup(s.table.alias+"."+key, modelField)
	if err != nil {
		return "", err
	}
	family := comparisonFamily(typ)
	if typ.Type.Kind() != reflect.String || (family != "TEXT" && family != "UUID") {
		return "", fmt.Errorf("%w: FromKey requires a text or UUID key", mink.ErrInvalidQuery)
	}
	value, src, err := scope.lookup(s.table.alias+"."+s.field, modelField)
	if err != nil {
		return "", err
	}
	_, dst, err := scope.lookup(b.from.alias+"."+field, modelField)
	if err != nil {
		return "", err
	}
	if !comparableColumns(dst, src) {
		return "", fmt.Errorf("%w: incompatible source for %q", mink.ErrInvalidQuery, field)
	}
	return "(SELECT " + value + " FROM " + table + " WHERE " + id + " = " + b.bind(s.key) + ")", nil
}
