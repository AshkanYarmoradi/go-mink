package adapters

import "context"

// SchemaInspector reads metadata for a nonempty list of tables in one schema
// from a single statement snapshot. Names are literal, case-sensitive catalog
// names. A missing table has no entry in the result. Inspectors never change
// the schema or take ownership of the caller's transaction.
type SchemaInspector interface {
	InspectSchema(ctx context.Context, schema string, tables ...string) (map[string]TableInfo, error)
}

// TableInfo describes one table. Look up objects by exact name and use the
// map membership result to distinguish absence from a false flag.
type TableInfo struct {
	Columns map[string]ColumnInfo
	Checks  map[string]CheckInfo
	Indexes map[string]IndexInfo
}

// ColumnInfo reports whether a column is declared nullable.
type ColumnInfo struct {
	Nullable bool
}

// CheckInfo reports whether the database validated an existing CHECK constraint.
type CheckInfo struct {
	Validated bool
}

// IndexInfo describes an index, including primary and unique constraint indexes.
type IndexInfo struct {
	Unique  bool
	Primary bool
	Partial bool
	Valid   bool
	// KeyColumns preserves index order, omits INCLUDE columns and uses an
	// empty string at each expression position.
	KeyColumns []string
}

// UniqueOn reports whether this valid unique index has exactly the specified
// column keys in any order. It excludes expression keys and repeated names.
// Check Partial separately when uniqueness must cover the entire table.
func (idx IndexInfo) UniqueOn(columns ...string) bool {
	if !idx.Valid || !idx.Unique || len(columns) == 0 || len(columns) != len(idx.KeyColumns) {
		return false
	}
	wanted := make(map[string]struct{}, len(columns))
	for _, column := range columns {
		if column == "" {
			return false
		}
		wanted[column] = struct{}{}
	}
	for _, key := range idx.KeyColumns {
		if _, ok := wanted[key]; !ok {
			return false
		}
		delete(wanted, key)
	}
	return true
}
