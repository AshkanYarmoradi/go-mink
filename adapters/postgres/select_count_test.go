package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

type censusItem struct {
	ID            string `mink:"item_id,pk"`
	Workspace     string `mink:"workspace_id"`
	Stage, Status string
	Paid, Covered bool
	DeletedAt     *time.Time `mink:"deleted_at,nullable"`
}

type censusAccess struct {
	ItemID  string  `mink:"item_id,pk"`
	Plan    *string `mink:"plan,nullable"`
	Paid    *bool   `mink:"paid,nullable"`
	Covered *bool   `mink:"covered,nullable"`
	Enabled bool
}

func censusModels(t *testing.T, db *sql.DB) (*PostgresRepository[censusItem], *PostgresRepository[censusAccess]) {
	t.Helper()
	schema := "example"
	if db != nil {
		schema = createReadModelTestSchema(t, db)
	}
	opts := []ReadModelOption{WithReadModelSchema(schema), WithAutoMigrate(db != nil)}
	items, err := NewPostgresRepository[censusItem](db, opts...)
	require.NoError(t, err)
	access, err := NewPostgresRepository[censusAccess](db, opts...)
	require.NoError(t, err)
	return items, access
}

func censusQuery(items, access Relation) SelectQuery {
	return SelectQuery{
		From:  items,
		Joins: []Join{LeftJoin(access, "Item.ID", Condition{})},
		Where: And(
			Where("Item.Stage", mink.FilterOpEq, "preview"),
			Where("Item.Status", mink.FilterOpNe, "deleted"),
			Where("Item.DeletedAt", mink.FilterOpIsNull, nil),
			Or(Where("Item.Paid", mink.FilterOpEq, true), Where("Item.Covered", mink.FilterOpEq, true),
				Where("A.Paid", mink.FilterOpEq, true), Where("A.Covered", mink.FilterOpEq, true)),
		),
	}
}

func TestRelationalCountsValidation(t *testing.T) {
	items, access := censusModels(t, nil)
	q := censusQuery(items.As("Item"), access.As("A"))
	const hostile = "x' OR 1=1 --"
	q.Joins[0] = LeftJoin(access.As("A"), "Item.item_id", Where("A.Plan", mink.FilterOpEq, hostile))
	query, args, err := buildCount(q, "A.Paid", "", nil)
	require.NoError(t, err)
	require.NotContains(t, query, hostile)
	require.Contains(t, query, `"Item"."item_id" = "A"."item_id" AND ("A"."plan" = $1) WHERE`)
	require.Equal(t, []any{hostile, "preview", "deleted", true, true, true, true}, args)

	type composite struct {
		ID    string `mink:"id,pk"`
		Other string `mink:"other,pk"`
	}
	c, err := NewPostgresRepository[composite](nil, WithAutoMigrate(false))
	require.NoError(t, err)
	implicit, err := NewPostgresRepository[struct{ ID string }](nil, WithTableName("implicit"), WithAutoMigrate(false))
	require.NoError(t, err)
	other := access.As("A")
	other.db = new(sql.DB)
	for name, edit := range map[string]func(*SelectQuery){
		"distinct":       func(q *SelectQuery) { q.Distinct = true },
		"projection":     func(q *SelectQuery) { q.Fields = map[string]string{"ID": "Item.ID"} },
		"order":          func(q *SelectQuery) { q.OrderBy = []mink.OrderBy{{Field: "Item.ID"}} },
		"limit":          func(q *SelectQuery) { q.Limit = 1 },
		"unknown":        func(q *SelectQuery) { q.Joins[0].On = "Item.Unknown" },
		"incompatible":   func(q *SelectQuery) { q.Joins[0].On = "Item.Paid" },
		"ambiguous":      func(q *SelectQuery) { q.Joins = append(q.Joins, q.Joins[0]) },
		"cross database": func(q *SelectQuery) { q.Joins[0] = LeftJoin(other, "Item.ID", Condition{}) },
		"invalid alias":  func(q *SelectQuery) { q.Joins[0] = LeftJoin(access.As("A;"), "Item.ID", Condition{}) },
		"missing key":    func(q *SelectQuery) { q.Joins[0] = LeftJoin(Relation{}, "Item.ID", Condition{}) },
		"inferred key":   func(q *SelectQuery) { q.Joins[0] = LeftJoin(implicit.As("A"), "Item.ID", Condition{}) },
		"composite":      func(q *SelectQuery) { q.Joins[0] = LeftJoin(c.As("A"), "Item.ID", Condition{}) },
		"malformed on":   func(q *SelectQuery) { q.Joins[0] = LeftJoin(access.As("A"), "Item.ID", And()) },
		"not a source":   func(q *SelectQuery) { q.From = q.Joins[0].Table },
		"not a witness":  func(q *SelectQuery) { q.Where = Exists(q.Joins[0].Table, q.Where) },
	} {
		t.Run(name, func(t *testing.T) {
			test := censusQuery(items.As("Item"), access.As("A"))
			edit(&test)
			_, _, err := buildCount(test, "", "", nil)
			require.ErrorIs(t, err, mink.ErrInvalidQuery)
		})
	}
	_, _, err = buildCount(q, "A.nonexistent", "", nil)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	_, _, err = buildCount(q, "", "", reflect.TypeFor[string]())
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	_, _, err = buildCount(q, "", "Item.ID", reflect.TypeFor[int]())
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	_, _, err = buildCount(q, "", "A.ItemID", reflect.TypeFor[string]())
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	_, _, err = buildCount(SelectQuery{From: access.As("A")}, "", "A.Plan", reflect.TypeFor[string]())
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	q.Fields = map[string]string{"ID": "A.ItemID"}
	_, _, _, err = buildSelect[struct{ ID string }](q)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
}

func TestLeftJoinReadOnly(t *testing.T) {
	_, access := censusModels(t, nil)
	repo, err := NewPostgresRepository[claimJob](nil, WithAutoMigrate(false))
	require.NoError(t, err)
	join := LeftJoin(access.As("a"), "j.ID", Condition{})
	pending := Where("j.State", mink.FilterOpEq, "pending")
	q := ClaimQuery{
		SelectQuery: SelectQuery{
			From: repo.As("j"), Joins: []Join{join}, Where: pending, Limit: 1,
			Fields:  map[string]string{"ID": "j.ID", "Token": "j.Token"},
			OrderBy: []mink.OrderBy{{Field: "j.ID"}},
		},
		Lease: mink.LeaseFields{Token: "Token", Until: "Until"}, Now: time.Now(), Duration: time.Minute,
	}
	_, _, _, err = buildJoinedClaim[struct{ ID, Token string }](q)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	update := JoinedUpdate{Alias: "j", Joins: q.Joins, Where: pending}
	_, _, err = repo.buildJoinedUpdate(repo.db, "1", update, []mink.Assignment{mink.Set("State", "sending")})
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	update.Joins = nil
	update.Where = Exists(join.Table, Where("a.ItemID", mink.FilterOpEq, Column("j.ID")))
	_, _, err = repo.buildJoinedUpdate(repo.db, "1", update, []mink.Assignment{mink.Set("State", "sending")})
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	mail, err := NewPostgresRepository[scheduledMail](nil, WithAutoMigrate(false))
	require.NoError(t, err)
	prefs, err := NewPostgresRepository[subscription](nil, WithAutoMigrate(false))
	require.NoError(t, err)
	claim := mailClaim(mail.As("m"), prefs.As("p"), "u")
	claim.Joins[0] = LeftJoin(prefs.As("p"), "m.UserID", Condition{})
	_, _, _, err = buildRowClaim[mailBatch](claim, nil)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
}

func TestRelationalCounts(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	items, access := censusModels(t, db)
	q := censusQuery(items.As("Item"), access.As("A"))
	n, err := Count(ctx, q, "")
	require.NoError(t, err)
	require.Zero(t, n)
	empty, err := CountBy[string](ctx, q, "Item.Workspace", "")
	require.NoError(t, err)
	require.Empty(t, empty)
	_, err = db.ExecContext(ctx, "INSERT INTO "+items.TableName()+` (item_id,workspace_id,stage,status,paid,covered,deleted_at) VALUES
		('a','first', 'preview','live',true,false,NULL),
		('b','first', 'preview','live',false,false,NULL),
		('c','first', 'preview','live',true,false,NULL),
		('d','second','preview','live',false,true,NULL),
		('e','second','preview','live',false,false,NULL),
		('f','second','preview','live',false,false,NULL),
		('g','second','preview','live',false,false,NULL),
		('h','second','preview','live',true,false,now()),
		('i','second','published','live',true,false,NULL),
		('j','second','preview','deleted',true,false,NULL)`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "INSERT INTO "+access.TableName()+` (item_id,plan,paid,covered,enabled) VALUES
		('b','active',true,false,true),
		('c','active',true,true,false),
		('e','pending',NULL,true,true),
		('f',NULL,NULL,NULL,true)`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "INSERT INTO "+access.TableName()+" (item_id,enabled) VALUES ('b',true)")
	require.Equal(t, "23505", pgErrorCode(err))

	source := fmt.Sprintf(` FROM %s i LEFT JOIN %s a ON i.item_id=a.item_id
		WHERE i.stage='preview' AND i.status<>'deleted' AND i.deleted_at IS NULL
		AND (i.paid OR i.covered OR coalesce(a.paid,false) OR coalesce(a.covered,false))`, items.TableName(), access.TableName())
	var total, matched, flags int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*),COUNT(a.item_id),COUNT(a.paid)"+source).Scan(&total, &matched, &flags))
	require.Equal(t, []int64{5, 3, 2}, []int64{total, matched, flags})
	for field, want := range map[string]int64{"": total, "A.ItemID": matched, "A.Paid": flags} {
		got, err := Count(ctx, q, field)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	rows, err := db.QueryContext(ctx, "SELECT i.workspace_id, COUNT(*)"+source+" GROUP BY i.workspace_id ORDER BY i.workspace_id")
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var expected []GroupCount[string]
	for rows.Next() {
		var group GroupCount[string]
		require.NoError(t, rows.Scan(&group.Key, &group.Count))
		expected = append(expected, group)
	}
	require.NoError(t, rows.Err())
	workspaces, err := CountBy[string](ctx, q, "Item.workspace_id", "")
	require.NoError(t, err)
	require.Equal(t, expected, workspaces)
	plans, err := CountBy[*string](ctx, q, "A.Plan", "A.Paid")
	require.NoError(t, err)
	require.Equal(t, []GroupCount[*string]{{new("active"), 2}, {new("pending"), 0}, {nil, 0}}, plans)
	status, err := CountBy[*string](ctx, SelectQuery{From: access.As("a")}, "a.Plan", "")
	require.NoError(t, err)
	require.Equal(t, []GroupCount[*string]{{new("active"), 2}, {new("pending"), 1}, {nil, 1}}, status)
}

func TestLeftJoinFiltersAndTransaction(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	items, access := censusModels(t, db)
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	for _, id := range []string{"a", "b", "c"} {
		require.NoError(t, items.WithTx(tx).Insert(ctx, &censusItem{ID: id, Workspace: "ws", Status: "active"}))
	}
	require.NoError(t, access.WithTx(tx).Insert(ctx, &censusAccess{ItemID: "a", Enabled: true}))
	require.NoError(t, access.WithTx(tx).Insert(ctx, &censusAccess{ItemID: "b", Enabled: false}))
	enabled := Where("a.Enabled", mink.FilterOpEq, true)
	q := SelectQuery{From: items.WithTx(tx).As("i"), Joins: []Join{LeftJoin(access.As("a"), "i.ID", enabled)}}
	n, err := Count(ctx, q, "")
	require.NoError(t, err)
	require.EqualValues(t, 3, n)
	groups, err := CountBy[string](ctx, q, "i.Workspace", "a.ItemID")
	require.NoError(t, err)
	require.Equal(t, []GroupCount[string]{{"ws", 1}}, groups)
	q.From = items.As("i")
	n, err = Count(ctx, q, "")
	require.NoError(t, err)
	require.Zero(t, n, "separate connection cannot see an uncommitted write")
	q.From = items.WithTx(tx).As("i")
	type item struct {
		ID    string
		Match *string
	}
	q.Fields = map[string]string{"ID": "i.ID", "Match": "a.ItemID"}
	q.OrderBy = []mink.OrderBy{{Field: "i.ID"}}
	got, err := Select[item](ctx, q)
	require.NoError(t, err)
	require.Equal(t, []item{{"a", new("a")}, {"b", nil}, {"c", nil}}, got)
	q.Joins[0] = LeftJoin(access.As("a"), "i.ID", Condition{})
	q.Where = enabled
	got, err = Select[item](ctx, q)
	require.NoError(t, err)
	require.Equal(t, []item{{"a", new("a")}}, got)
	q.Where = Condition{}
	q.Joins[0] = LeftJoin(access.As("a"), "i.ID", enabled)
	q.Fields = map[string]string{"Match": "a.ItemID"}
	q.OrderBy = []mink.OrderBy{{Field: "a.ItemID"}}
	q.Distinct = true
	type projectionRow struct{ Match *string }
	projected, err := Select[projectionRow](ctx, q)
	require.NoError(t, err)
	require.Equal(t, []projectionRow{{new("a")}, {nil}}, projected)
	require.NoError(t, tx.Rollback())
	q = SelectQuery{From: items.As("i")}
	canceled, stop := context.WithCancel(ctx)
	stop()
	_, err = Count(canceled, q, "")
	require.ErrorIs(t, err, context.Canceled)
	_, err = CountBy[string](canceled, q, "i.Status", "")
	require.ErrorIs(t, err, context.Canceled)
}
