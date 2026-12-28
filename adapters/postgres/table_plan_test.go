package postgres

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

func TestTableDefinitionValidation(t *testing.T) {
	ctx := t.Context()
	valid := TableDefinition{Name: "items", Columns: []ColumnDefinition{{Name: "key", Type: TextType}}, PrimaryKey: []string{"key"}}
	for _, bad := range []ColumnDefinition{
		{Name: "key", Type: TextType},
		{Name: "", Type: TextType},
		{Name: "x", Type: "text); drop table t; --"},
		{Name: "x", Type: TextType, Default: "x\x00"},
		{Name: "x", Type: TextType, Default: Column("untrusted")},
		{Name: "x", Type: TextType, OneOf: []string{}},
		{Name: "x", Type: TextType, OneOf: []string{"\xff"}},
		{Name: "x", Type: IntegerType, Default: int64(1) << 32},
		{Name: "x", Type: BigIntType, OneOf: []string{"0"}},
		{Name: "x", Type: TimestampTZType, Default: WallTime()},
		{Name: "x", Type: ByteaType, ByteLength: &ByteRange{Min: 2, Max: 1}},
		{Name: "x", Type: TextType, References: &ColumnReference{Table: "other"}},
	} {
		second := valid
		second.Name = "other"
		second.Columns = append(valid.Columns, bad)
		require.ErrorIs(t, CreateTables(ctx, &sql.DB{}, valid, second), mink.ErrInvalidQuery)
	}
	for _, key := range [][]string{nil, {"key", "key"}, {"missing"}} {
		table := valid
		table.Unique = [][]string{key}
		require.ErrorIs(t, CreateTables(ctx, &sql.DB{}, table), mink.ErrInvalidQuery)
	}
	require.ErrorIs(t, CreateTables(ctx, &sql.DB{}, valid, valid), mink.ErrInvalidQuery)
	require.ErrorIs(t, CreateTables(ctx, &sql.DB{}), mink.ErrInvalidQuery)
	require.ErrorIs(t, CreateTables(ctx, (*sql.Tx)(nil), valid), mink.ErrInvalidQuery)
}

func TestTableDefinitionConstraints(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	schema := createReadModelTestSchema(t, db)
	state := "ok\\'); DROP TABLE items; -- ☃"
	owners := TableDefinition{Schema: schema, Name: "owners", PrimaryKey: []string{"id"}, Columns: []ColumnDefinition{{Name: "id", Type: UUIDType}}}
	ref := ColumnReference{Table: "owners", Column: "id"}
	items := TableDefinition{Schema: schema, Name: "items", PrimaryKey: []string{"date", "key"}, Unique: [][]string{{"owner", "key"}}, Columns: []ColumnDefinition{
		{Name: "date", Type: DateType}, {Name: "key", Type: TextType}, {Name: "owner", Type: UUIDType, References: &ref},
		{Name: "data", Type: ByteaType, ByteLength: &ByteRange{Min: 1, Max: 2}},
		{Name: "state", Type: TextType, Default: state, OneOf: []string{state, "other"}},
		{Name: "created", Type: TimestampTZType, Default: TransactionTime()},
		{Name: "seen", Type: BooleanType, Default: false},
		{Name: "version", Type: BigIntType, Default: 1},
		{Name: "n", Type: IntegerType, Nullable: true},
	}}
	ref.Column = "missing"
	var pgErr *pgconn.PgError
	require.ErrorAs(t, CreateTables(ctx, db, owners, items), &pgErr)
	ok, err := RelationExists(ctx, db, schema+".owners")
	require.NoError(t, err)
	require.False(t, ok, "pool script must roll back a successful first table")
	ref.Column = "id"
	require.NoError(t, CreateTables(ctx, db, owners, items))
	owners.Columns = append(owners.Columns, ColumnDefinition{Name: "extra", Type: TextType})
	require.NoError(t, CreateTables(ctx, db, owners, items))
	info, err := InspectSchema(ctx, db, schema, "owners", "items")
	require.NoError(t, err)
	require.NotContains(t, info["owners"].Columns, "extra")
	require.True(t, info["items"].Columns["n"].Nullable)
	require.Equal(t, []string{"date", "key"}, info["items"].Indexes["items_pkey"].KeyColumns)
	_, err = db.ExecContext(ctx, "INSERT INTO "+quoteQualifiedTable(schema, "owners")+" VALUES ('00000000-0000-0000-0000-000000000001')")
	require.NoError(t, err)
	insert := "INSERT INTO " + quoteQualifiedTable(schema, "items") + " (date,key,owner,data) VALUES ('2001-02-03',$1,$2,$3)"
	var defaults bool
	owner := "00000000-0000-0000-0000-000000000001"
	require.NoError(t, db.QueryRowContext(ctx, insert+" RETURNING state=$4 AND created=now() AND NOT seen AND version=1 AND n IS NULL", "a", owner, []byte{1, 2}, state).Scan(&defaults))
	require.True(t, defaults)
	for _, tc := range []struct {
		key, owner string
		bytes      []byte
		code       string
	}{
		{"b", owner, []byte{}, "23514"}, {"c", owner, []byte{1, 2, 3}, "23514"}, {"a", owner, []byte{1}, "23505"},
		{"d", "00000000-0000-0000-0000-000000000002", []byte{1}, "23503"},
	} {
		_, err := db.ExecContext(ctx, insert, tc.key, tc.owner, tc.bytes)
		require.ErrorAs(t, err, &pgErr)
		require.Equal(t, tc.code, pgErr.Code)
	}
}

func TestReadModelSchemaSpelling(t *testing.T) {
	type row struct{ ID string }
	for spelling, want := range map[string]string{"Public": "public", "Pool$EU": "pool$eu", "☃_EU": "☃_eu", `"My ""Schema"`: `My "Schema`, "": ""} {
		repo, err := NewPostgresRepository[row](nil, WithSchemaSpelling(spelling), WithAutoMigrate(false))
		require.NoError(t, err)
		require.Equal(t, want, repo.Schema())
	}
	for _, spelling := range []string{"a.b", `""`, `"a"; DELETE`, strings.Repeat("x", 64), "\xff"} {
		_, err := NewPostgresRepository[row](nil, WithSchemaSpelling(spelling), WithAutoMigrate(false))
		require.ErrorIs(t, err, ErrInvalidSchemaName)
	}
	_, err := NewPostgresRepository[row](nil, WithSchemaSpelling(""))
	require.ErrorIs(t, err, ErrInvalidSchemaName)
	_, err = NewPostgresRepository[row](nil, WithReadModelSchema(""), WithAutoMigrate(false))
	require.ErrorIs(t, err, ErrInvalidSchemaName)
}
