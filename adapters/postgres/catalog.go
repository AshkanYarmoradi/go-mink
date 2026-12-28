package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"

	mink "go-mink.dev"
	"go-mink.dev/adapters"
)

// RelationExists asks PostgreSQL to resolve name using to_regclass. The
// argument is a bound value and may contain a schema or quoted identifiers.
// An unqualified name follows search_path. All relation kinds count.
func RelationExists(ctx context.Context, q adapters.MigrationQuerier, name string) (bool, error) {
	if missingQuerier(q) {
		return false, fmt.Errorf("%w: relation lookup requires a query executor", mink.ErrInvalidQuery)
	}
	var exists bool
	err := q.QueryRowContext(ctx, "SELECT pg_catalog.to_regclass($1) IS NOT NULL", name).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("mink/postgres: resolve relation: %w", err)
	}
	return exists, nil
}

func missingQuerier(q adapters.MigrationQuerier) bool {
	return q == nil || reflect.ValueOf(q).Kind() == reflect.Pointer && reflect.ValueOf(q).IsNil()
}

// CatalogRelation describes a relation of any pg_class kind. VisibleColumns
// reflects information_schema.columns for the executing role. Constraints
// maps constraint names to their validation status. For an index, KeyNames
// reports its own ordered attributes, including expression names and excluding
// INCLUDE columns. Use InspectSchema for base columns, partial and validity flags.
type CatalogRelation struct {
	Kind           string
	VisibleColumns map[string]adapters.ColumnInfo
	Constraints    map[string]bool
	KeyNames       []string
}

// InspectCatalog resolves physical names in one PostgreSQL snapshot. Missing
// relations are omitted. Use a *sql.DB, *sql.Tx or the MigrationQuerier
// supplied to Verify. The caller retains transaction ownership.
func InspectCatalog(ctx context.Context, q adapters.MigrationQuerier, schema string, names ...string) (map[string]CatalogRelation, error) {
	return inspectRelations[CatalogRelation](ctx, q, inspectCatalogSQL, schema, names)
}

func inspectRelations[T any](ctx context.Context, q adapters.MigrationQuerier, query, schema string, names []string) (map[string]T, error) {
	if missingQuerier(q) || !catalogName(schema) || len(names) == 0 {
		return nil, fmt.Errorf("%w: inspection requires a query executor, schema and at least one relation", mink.ErrInvalidQuery)
	}
	for _, name := range names {
		if !catalogName(name) {
			return nil, fmt.Errorf("%w: invalid catalog relation name %q", mink.ErrInvalidQuery, name)
		}
	}
	var raw []byte
	if err := q.QueryRowContext(ctx, query, schema, textArrayLiteral(names)).Scan(&raw); err != nil {
		return nil, fmt.Errorf("mink/postgres: inspect schema %q: %w", schema, err)
	}
	var result map[string]T
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("mink/postgres: decode schema %q: %w", schema, err)
	}
	return result, nil
}

const inspectCatalogSQL = `
SELECT COALESCE(pg_catalog.json_object_agg(t.relname, pg_catalog.json_build_object(
    'Kind', t.relkind,
    'VisibleColumns', (
        SELECT pg_catalog.json_object_agg(c.column_name, pg_catalog.json_build_object(
            'Nullable', c.is_nullable = 'YES'))
        FROM information_schema.columns c
        WHERE c.table_schema = $1 AND c.table_name = t.relname
    ),
    'Constraints', (
        SELECT pg_catalog.json_object_agg(c.conname, c.convalidated)
        FROM pg_catalog.pg_constraint c
        WHERE c.conrelid = t.oid
    ),
    'KeyNames', (
        SELECT pg_catalog.json_agg(a.attname ORDER BY a.attnum)
        FROM pg_catalog.pg_index i
        JOIN pg_catalog.pg_attribute a ON a.attrelid = i.indexrelid
        WHERE i.indexrelid = t.oid AND a.attnum BETWEEN 1 AND i.indnkeyatts
    )
)), '{}'::pg_catalog.json)
FROM pg_catalog.unnest($2::pg_catalog.text[]) AS requested(name)
JOIN pg_catalog.pg_class t
    ON t.oid = pg_catalog.to_regclass(pg_catalog.format('%I.%I', $1::pg_catalog.text, requested.name))
`
