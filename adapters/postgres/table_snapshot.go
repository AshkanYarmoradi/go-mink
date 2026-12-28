package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	mink "go-mink.dev"
)

// SnapshotTable names a source table, copied under the same name, and its
// bigint row-count column in the manifest.
type SnapshotTable struct {
	Name        string
	CountColumn string
}

// TableSnapshot describes a data-only copy into a new schema. All names are
// exact PostgreSQL identifiers. Tables defines the order of count columns
// after the manifest's single timestamptz column.
type TableSnapshot struct {
	SourceSchema      string
	DestinationSchema string
	ManifestTable     string
	TimestampColumn   string
	Tables            []SnapshotTable
}

// CreateTableSnapshot copies the rows and column types visible to tx and
// records the transaction timestamp and counts of the copies. It requires a
// caller-owned repeatable read or serializable transaction. Call it before
// any statement that establishes a snapshot, including SELECT. SetLocalTimeouts
// may run first. PostgreSQL cannot make an earlier snapshot safe against a
// concurrent TRUNCATE. All source tables are locked in ACCESS SHARE mode until
// the caller ends tx. Ordinary writes can continue. Roll back on error.
// Existing schemas are never reused. CREATE TABLE AS does not copy indexes,
// defaults, constraints, or grants.
func CreateTableSnapshot(ctx context.Context, tx *sql.Tx, plan TableSnapshot) error {
	if err := plan.validate(); err != nil {
		return err
	}
	var isolation string
	if err := Native("admin.snapshot-isolation", One, InTx, "SHOW transaction_isolation").QueryRow(ctx, tx).Scan(&isolation); err != nil {
		return err
	}
	if isolation != "repeatable read" && isolation != "serializable" {
		return fmt.Errorf("%w: snapshot requires repeatable read or serializable isolation", mink.ErrInvalidQuery)
	}
	// SHOW and LOCK leave the transaction snapshot unset. Acquire the locks
	// in a consistent order before CREATE SCHEMA can establish a snapshot.
	sources := make([]string, len(plan.Tables))
	for i, table := range plan.Tables {
		sources[i] = quoteQualifiedTable(plan.SourceSchema, table.Name)
	}
	slices.Sort(sources)
	if _, err := tx.ExecContext(ctx, "LOCK TABLE "+strings.Join(sources, ", ")+" IN ACCESS SHARE MODE"); err != nil {
		return fmt.Errorf("lock snapshot sources: %w", err)
	}
	dest := plan.DestinationSchema
	create := Privileged("admin.snapshot-schema", Command, InTx, "CREATE SCHEMA {{}}", Ident(dest))
	if _, err := create.Exec(ctx, tx); err != nil {
		return fmt.Errorf("create snapshot schema: %w", err)
	}
	columns := []SQLPart{Fragment("pg_catalog.transaction_timestamp() AS {{}}", Ident(plan.TimestampColumn))}
	for _, table := range plan.Tables {
		copyName := Ident(dest, table.Name)
		copyTable := Privileged("admin.snapshot-table", Command, InTx, "CREATE TABLE {{}} AS TABLE {{}}",
			copyName, Ident(plan.SourceSchema, table.Name))
		if _, err := copyTable.Exec(ctx, tx); err != nil {
			return fmt.Errorf("copy %s into snapshot: %w", table.Name, err)
		}
		columns = append(columns, Fragment("(SELECT pg_catalog.count(*) FROM {{}}) AS {{}}", copyName, Ident(table.CountColumn)))
	}
	manifest := Privileged("admin.snapshot-manifest", Command, InTx, "CREATE TABLE {{}} AS SELECT {{}}",
		Ident(dest, plan.ManifestTable), JoinSQL(", ", columns...))
	if _, err := manifest.Exec(ctx, tx); err != nil {
		return fmt.Errorf("create snapshot manifest: %w", err)
	}
	return nil
}

func (p TableSnapshot) validate() error {
	// PostgreSQL permits at most 1600 columns per table, including the timestamp.
	if !catalogName(p.SourceSchema) || !catalogName(p.DestinationSchema) || p.SourceSchema == p.DestinationSchema ||
		!catalogName(p.ManifestTable) || !catalogName(p.TimestampColumn) || len(p.Tables) == 0 || len(p.Tables) >= 1600 {
		return fmt.Errorf("%w: invalid snapshot plan", mink.ErrInvalidQuery)
	}
	tables := map[string]bool{p.ManifestTable: true}
	columns := map[string]bool{p.TimestampColumn: true}
	for _, table := range p.Tables {
		if !catalogName(table.Name) || !catalogName(table.CountColumn) || tables[table.Name] || columns[table.CountColumn] {
			return fmt.Errorf("%w: invalid or duplicate snapshot table or count column", mink.ErrInvalidQuery)
		}
		tables[table.Name], columns[table.CountColumn] = true, true
	}
	return nil
}
