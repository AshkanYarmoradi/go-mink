package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"

	mink "go-mink.dev"
	"go-mink.dev/adapters"
)

var (
	_ adapters.SchemaInspector = (*PostgresAdapter)(nil)
	_ adapters.SchemaInspector = migrationQueries{}
)

// InspectSchema reads the requested tables through the adapter's pool.
// The schema argument is explicit, independent of WithSchema.
func (a *PostgresAdapter) InspectSchema(ctx context.Context, schema string, tables ...string) (map[string]adapters.TableInfo, error) {
	if a.closed.Load() {
		return nil, ErrAdapterClosed
	}
	return InspectSchema(ctx, a.db, schema, tables...)
}

// Expose inspection in Verify without exposing the underlying transaction.
type migrationQueries struct{ adapters.MigrationQuerier }

func (q migrationQueries) InspectSchema(ctx context.Context, schema string, tables ...string) (map[string]adapters.TableInfo, error) {
	return InspectSchema(ctx, q.MigrationQuerier, schema, tables...)
}

// InspectSchema reads ordinary and partitioned tables in one catalog query.
// Pass a *sql.DB, *sql.Tx or the MigrationQuerier supplied to Verify. The
// result omits missing tables. Provide literal schema and table names without
// SQL quoting. The caller retains transaction ownership.
func InspectSchema(ctx context.Context, q adapters.MigrationQuerier, schema string, tables ...string) (map[string]adapters.TableInfo, error) {
	if q == nil || (reflect.ValueOf(q).Kind() == reflect.Pointer && reflect.ValueOf(q).IsNil()) {
		return nil, fmt.Errorf("%w: schema inspection requires a query executor", mink.ErrInvalidQuery)
	}
	if len(tables) == 0 || !catalogName(schema) {
		return nil, fmt.Errorf("%w: schema inspection requires a schema and at least one table", mink.ErrInvalidQuery)
	}
	for _, table := range tables {
		if !catalogName(table) {
			return nil, fmt.Errorf("%w: invalid catalog table name %q", mink.ErrInvalidQuery, table)
		}
	}
	var raw []byte
	if err := q.QueryRowContext(ctx, inspectSchemaSQL, schema, textArrayLiteral(tables)).Scan(&raw); err != nil {
		return nil, fmt.Errorf("mink/postgres: inspect schema %q: %w", schema, err)
	}
	var result map[string]adapters.TableInfo
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("mink/postgres: decode schema %q: %w", schema, err)
	}
	return result, nil
}

// Aggregate once per table so the existing single-row verifier can inspect
// several related objects in one snapshot. Base attributes identify actual
// keys. PostgreSQL uses attribute zero for an expression, and lists non-key
// INCLUDE attributes after indnkeyatts.
const inspectSchemaSQL = `
SELECT COALESCE(pg_catalog.json_object_agg(t.relname, pg_catalog.json_build_object(
    'Columns', (
        SELECT pg_catalog.json_object_agg(a.attname, pg_catalog.json_build_object(
            'Nullable', CASE
                WHEN a.attnotnull OR ty.typnotnull THEN false
                WHEN ty.typbasetype = 0 THEN true
                ELSE NOT EXISTS (
                    -- A domain can inherit NOT NULL without setting its own flag.
                    WITH RECURSIVE bases AS (
                        SELECT typbasetype, typnotnull
                        FROM pg_catalog.pg_type WHERE oid = ty.typbasetype
                        UNION ALL
                        SELECT parent.typbasetype, parent.typnotnull
                        FROM pg_catalog.pg_type parent
                        JOIN bases b ON parent.oid = b.typbasetype
                    )
                    SELECT 1 FROM bases WHERE typnotnull
                )
            END))
        FROM pg_catalog.pg_attribute a
        JOIN pg_catalog.pg_type ty ON ty.oid = a.atttypid
        WHERE a.attrelid = t.oid AND a.attnum > 0 AND NOT a.attisdropped
    ),
    'Checks', (
        SELECT pg_catalog.json_object_agg(c.conname, pg_catalog.json_build_object(
            'Validated', c.convalidated))
        FROM pg_catalog.pg_constraint c
        WHERE c.conrelid = t.oid AND c.contype = 'c'
    ),
    'Indexes', (
        SELECT pg_catalog.json_object_agg(ix.relname, pg_catalog.json_build_object(
            'Unique', i.indisunique,
            'Primary', i.indisprimary,
            'Partial', i.indpred IS NOT NULL,
            'Valid', i.indisvalid AND i.indisready AND i.indislive,
            'KeyColumns', (
                SELECT pg_catalog.json_agg(COALESCE(a.attname::pg_catalog.text, '') ORDER BY k.pos)
                FROM pg_catalog.unnest(i.indkey) WITH ORDINALITY AS k(num, pos)
                LEFT JOIN pg_catalog.pg_attribute a
                    ON a.attrelid = t.oid AND a.attnum = k.num AND NOT a.attisdropped
                WHERE k.pos <= i.indnkeyatts
            )))
        FROM pg_catalog.pg_index i
        JOIN pg_catalog.pg_class ix ON ix.oid = i.indexrelid
        WHERE i.indrelid = t.oid
    )
)), '{}')
FROM pg_catalog.pg_class t
JOIN pg_catalog.pg_namespace n ON n.oid = t.relnamespace
WHERE n.nspname::pg_catalog.text COLLATE pg_catalog."C" = $1::pg_catalog.text
  AND t.relname::pg_catalog.text COLLATE pg_catalog."C" = ANY($2::pg_catalog.text[])
  AND t.relkind IN ('r', 'p')`
