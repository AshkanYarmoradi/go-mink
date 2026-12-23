package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

type selectWorkspace struct {
	ID        string `mink:"workspace_id,pk"`
	Name      string
	OwnerID   *string `mink:"owner_id,nullable"`
	OwnerType string  `mink:"owner_type"`
	Status    string
	Internal  string `mink:"-"`
}

type selectUser struct {
	UserKey string  `mink:"clerk_user_id,pk"`
	Status  *string `mink:"status,nullable"`
	Active  bool
}

type orphan struct {
	ID    string
	Name  string
	Owner *string
}

func selectRepositories(t *testing.T, db *sql.DB, schema string) (*PostgresRepository[selectWorkspace], *PostgresRepository[selectUser]) {
	t.Helper()
	w, err := NewPostgresRepository[selectWorkspace](db, WithReadModelSchema(schema), WithTableName("workspaces"), WithAutoMigrate(db != nil))
	require.NoError(t, err)
	u, err := NewPostgresRepository[selectUser](db, WithReadModelSchema(schema), WithTableName("users"), WithAutoMigrate(db != nil))
	require.NoError(t, err)
	return w, u
}

func orphanQuery(workspaces, users Relation) SelectQuery {
	return SelectQuery{
		From:   workspaces,
		Fields: map[string]string{"ID": "w.ID", "Name": "w.name", "Owner": "w.OwnerID"},
		Where: And(
			Where("w.OwnerType", mink.FilterOpEq, "user"),
			Where("w.Status", mink.FilterOpNe, "deleted"),
			NotExists(users, And(
				Where("u.clerk_user_id", mink.FilterOpEq, Column("w.owner_id")),
				Where("u.Status", mink.FilterOpNe, "deleted"),
			)),
		),
		OrderBy: []mink.OrderBy{{Field: "w.workspace_id"}},
		Limit:   500,
	}
}

func TestRelationalSelectBoundData(t *testing.T) {
	w, u := selectRepositories(t, nil, "app")
	q := orphanQuery(w.As("w"), u.As("u"))
	const input = "x' OR 1=1 --"
	q.Where = And(q.Where, Or(Where("w.Name", mink.FilterOpLike, input), Where("w.OwnerID", mink.FilterOpIsNull, nil)))
	_, query, args, err := buildSelect[orphan](q)
	require.NoError(t, err)
	assert.NotContains(t, query, input)
	assert.Contains(t, query, `SELECT "w"."workspace_id", "w"."name", "w"."owner_id" FROM "app"."workspaces" AS "w"`)
	assert.Contains(t, query, `NOT EXISTS (SELECT 1 FROM "app"."users" AS "u" WHERE ("u"."clerk_user_id" = "w"."owner_id" AND "u"."status" != $3))`)
	assert.Contains(t, query, `("w"."name" LIKE $4 OR "w"."owner_id" IS NULL)`)
	assert.Contains(t, query, `ORDER BY "w"."workspace_id" LIMIT $5`)
	assert.Equal(t, []any{"user", "deleted", "deleted", input, 500}, args)
}

type likeRecord struct {
	ID      string  `mink:"record_id,pk,type=uuid"`
	Label   string  `mink:"label,type=varchar(60)"`
	Pattern *string `mink:"pattern,nullable,type=CHARACTER VARYING (60)"`
	Note    string
}

func TestRelationalSelectLikeValidation(t *testing.T) {
	repo, err := NewPostgresRepository[likeRecord](nil, WithAutoMigrate(false))
	require.NoError(t, err)
	q := SelectQuery{From: repo.As("r"), Fields: map[string]string{"Label": "r.Label"}}
	type result struct{ Label string }
	for _, tt := range []struct {
		name  string
		left  string
		right any
	}{
		{"uuid with literal", "r.ID", "x%"},
		{"uuid with column", "r.record_id", Column("r.Pattern")},
		{"uuid as pattern", "r.Note", Column("r.record_id")},
		{"invalid literal", "r.Label", 42},
	} {
		t.Run(tt.name, func(t *testing.T) {
			q.Where = Where(tt.left, mink.FilterOpLike, tt.right)
			_, _, _, err := buildSelect[result](q)
			require.ErrorIs(t, err, mink.ErrInvalidQuery)
		})
	}
}

func TestRelationalSelectLikeTextColumns(t *testing.T) {
	ctx := t.Context()
	db := getTestDBWithCleanup(t)
	repo, err := NewPostgresRepository[likeRecord](db, WithReadModelSchema(createReadModelTestSchema(t, db)))
	require.NoError(t, err)
	row := likeRecord{ID: "8a66ff11-34ae-4a0f-a0b8-578afb7f6493", Label: "alpha", Pattern: new("a%"), Note: "also matches"}
	require.NoError(t, repo.Insert(ctx, &row))
	type result struct{ Label string }
	got, err := Select[result](ctx, SelectQuery{
		From:   repo.As("r"),
		Fields: map[string]string{"Label": "r.Label"},
		Where: And(
			Where("r.ID", mink.FilterOpEq, row.ID),
			Where("r.Label", mink.FilterOpLike, "a%"),
			Where("r.label", mink.FilterOpLike, Column("r.Pattern")),
			Where("r.Note", mink.FilterOpLike, Column("r.pattern")),
		),
	})
	require.NoError(t, err)
	require.Equal(t, []result{{Label: row.Label}}, got)
}

type relatedRecord struct {
	ID       string  `mink:"id,pk"`
	ParentID *string `mink:"parent_id,nullable,type=UUID"`
	Data     string  `mink:"data,type=json"`
}

func TestRelationalSelectIncompatibleColumns(t *testing.T) {
	left, err := NewPostgresRepository[likeRecord](nil, WithAutoMigrate(false))
	require.NoError(t, err)
	right, err := NewPostgresRepository[relatedRecord](nil, WithAutoMigrate(false))
	require.NoError(t, err)
	type result struct{ ID string }
	for _, tt := range []struct {
		name  string
		from  Relation
		join  Join
		where Condition
	}{
		{"uuid to text join", left.As("a"), Join{Table: right.As("b"), On: "a.ID"}, Condition{}},
		{"text to uuid join", right.As("a"), Join{Table: left.As("b"), On: "a.ID"}, Condition{}},
		{"uuid equals text", left.As("a"), Join{Table: right.As("b"), On: "a.Label"}, Where("a.record_id", mink.FilterOpEq, Column("b.id"))},
		{"varchar less than uuid", left.As("a"), Join{Table: right.As("b"), On: "a.Label"}, Where("a.Label", mink.FilterOpLt, Column("b.parent_id"))},
		{"json has no equality", right.As("a"), Join{Table: right.As("b"), On: "a.ID"}, Where("a.Data", mink.FilterOpEq, Column("b.Data"))},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, _, _, err := buildSelect[result](SelectQuery{
				From: tt.from, Fields: map[string]string{"ID": "a.ID"}, Joins: []Join{tt.join}, Where: tt.where,
			})
			require.ErrorIs(t, err, mink.ErrInvalidQuery)
		})
	}
}

func TestRelationalSelectCompatibleColumns(t *testing.T) {
	ctx := t.Context()
	db := getTestDBWithCleanup(t)
	schema := WithReadModelSchema(createReadModelTestSchema(t, db))
	records, err := NewPostgresRepository[likeRecord](db, schema)
	require.NoError(t, err)
	related, err := NewPostgresRepository[relatedRecord](db, schema)
	require.NoError(t, err)
	id := "8a66ff11-34ae-4a0f-a0b8-578afb7f6493"
	require.NoError(t, records.Insert(ctx, &likeRecord{ID: id, Label: "record"}))
	require.NoError(t, related.Insert(ctx, &relatedRecord{ID: "record", ParentID: &id, Data: "{}"}))
	type result struct{ ID string }
	rows, err := Select[result](ctx, SelectQuery{
		From: related.As("a"), Fields: map[string]string{"ID": "r.ID"},
		Joins: []Join{{Table: records.As("r"), On: "a.ParentID"}, {Table: related.As("b"), On: "r.Label"}},
		Where: And(
			Where("r.ID", mink.FilterOpEq, Column("b.ParentID")),
			Where("r.Label", mink.FilterOpEq, Column("a.ID")),
		),
	})
	require.NoError(t, err)
	require.Equal(t, []result{{ID: id}}, rows)
}

func TestRelationalSelectPreservesUniqueKeys(t *testing.T) {
	// With the same Go types on both sides, only the SQL mappings reveal
	// whether an implicit conversion can collapse distinct key values.
	type localKey struct {
		ID time.Time `mink:"id,pk,type=timestamp(6) without time zone"`
	}
	type exactKey struct {
		ID int64 `mink:"id,pk,type=bigint"`
	}
	type reference struct {
		ID      string    `mink:"id,pk"`
		Local   time.Time `mink:"local_time,type=timestamp"`
		Day     time.Time `mink:"day,type=date"`
		Instant time.Time `mink:"instant,type=timestamptz(6)"`
		Exact   int64     `mink:"amount,type=numeric(16)"`
		Approx  int64     `mink:"approx,type=double precision"`
	}
	local, err := NewPostgresRepository[localKey](nil, WithAutoMigrate(false))
	require.NoError(t, err)
	exact, err := NewPostgresRepository[exactKey](nil, WithAutoMigrate(false))
	require.NoError(t, err)
	refs, err := NewPostgresRepository[reference](nil, WithAutoMigrate(false))
	require.NoError(t, err)
	type result struct{ ID string }
	for _, tt := range []struct {
		key            Relation
		valid, invalid string
	}{
		{local.As("k"), "r.Local", "r.Instant"},
		{local.As("k"), "r.Day", "r.Instant"},
		{exact.As("k"), "r.Exact", "r.Approx"},
	} {
		q := SelectQuery{
			From: refs.As("r"), Fields: map[string]string{"ID": "r.ID"},
			Joins: []Join{{Table: tt.key, On: tt.valid}},
		}
		_, _, _, err := buildSelect[result](q)
		require.NoError(t, err, tt.valid)
		q.Joins[0].On = tt.invalid
		_, _, _, err = buildSelect[result](q)
		require.ErrorIs(t, err, mink.ErrInvalidQuery, tt.invalid)
		q.Joins = nil
		q.Where = Where(tt.invalid, mink.FilterOpEq, Column(tt.valid))
		_, _, _, err = buildSelect[result](q)
		require.ErrorIs(t, err, mink.ErrInvalidQuery, tt.invalid)
	}
}

func TestRelationalSelectPrecision(t *testing.T) {
	type sample struct {
		ID       string    `mink:"id,pk"`
		From     time.Time `mink:"started,type=timestamptz(6)"`
		Until    time.Time `mink:"deadline,type=TIMESTAMP(6) WITH TIME ZONE"`
		Actual   int64     `mink:"actual,type=numeric(12)"`
		Expected int64     `mink:"expected,type=decimal(10)"`
	}
	ctx := t.Context()
	db := getTestDBWithCleanup(t)
	repo, err := NewPostgresRepository[sample](db, WithReadModelSchema(createReadModelTestSchema(t, db)))
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Microsecond)
	require.NoError(t, repo.Insert(ctx, &sample{"one", now, now.Add(time.Microsecond), 42, 42}))
	type result struct{ ID string }
	rows, err := Select[result](ctx, SelectQuery{
		From: repo.As("s"), Fields: map[string]string{"ID": "s.ID"},
		Where: And(
			Where("s.From", mink.FilterOpLt, Column("s.Until")),
			Where("s.Actual", mink.FilterOpEq, Column("s.Expected")),
		),
	})
	require.NoError(t, err)
	require.Equal(t, []result{{ID: "one"}}, rows)
}

func TestRelationalSelectRejectsInvalidMetadata(t *testing.T) {
	// The repositories have no database. A query reaching execution fails the test.
	w, u := selectRepositories(t, nil, "app")
	bad := Where("w.Status", mink.FilterOpEq, "deleted")
	for range 65 {
		bad = And(bad)
	}
	tests := map[string]func(*SelectQuery){
		"bad alias":                    func(q *SelectQuery) { q.From = w.As("w;--") },
		"long alias":                   func(q *SelectQuery) { q.From = w.As(strings.Repeat("x", 64)) },
		"shadowed alias":               func(q *SelectQuery) { q.Where = Exists(u.As("w"), Where("w.Status", mink.FilterOpEq, "new")) },
		"subquery alias outside scope": func(q *SelectQuery) { q.Fields["ID"] = "u.UserKey" },
		"unknown output":               func(q *SelectQuery) { q.Fields["Age"] = "w.ID" },
		"missing output":               func(q *SelectQuery) { delete(q.Fields, "Owner") },
		"wrong output type": func(q *SelectQuery) {
			q.Joins = []Join{{Table: u.As("v"), On: "w.OwnerID"}}
			q.Fields["ID"] = "v.Active"
		},
		"ignored field":          func(q *SelectQuery) { q.Fields["ID"] = "w.Internal" },
		"order":                  func(q *SelectQuery) { q.OrderBy[0].Field = "w.ID DESC" },
		"join forward reference": func(q *SelectQuery) { q.Joins = []Join{{Table: u.As("u"), On: "u.UserKey"}} },
		"invalid comparison":     func(q *SelectQuery) { q.Where = Where("w.ID", "= $1 OR true --", "bad") },
		"wrong column":           func(q *SelectQuery) { q.Where = Where("w.ID", mink.FilterOpEq, Column("w.bad")) },
		"wrong value":            func(q *SelectQuery) { q.Where = Where("w.Status", mink.FilterOpEq, false) },
		"typed nil":              func(q *SelectQuery) { q.Where = Where("w.OwnerID", mink.FilterOpEq, (*string)(nil)) },
		"null with value":        func(q *SelectQuery) { q.Where = Where("w.OwnerID", mink.FilterOpIsNull, "x") },
		"empty condition":        func(q *SelectQuery) { q.Where = Or() },
		"empty subquery":         func(q *SelectQuery) { q.Where = Exists(u.As("u"), Condition{}) },
		"deep condition":         func(q *SelectQuery) { q.Where = bad },
		"negative limit":         func(q *SelectQuery) { q.Limit = -1 },
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			q := orphanQuery(w.As("w"), u.As("u"))
			change(&q)
			_, err := Select[orphan](t.Context(), q)
			require.ErrorIs(t, err, mink.ErrInvalidQuery)
		})
	}
}

func TestRelationalSelectOrphans(t *testing.T) {
	db := getTestDBWithCleanup(t)
	schema := createReadModelTestSchema(t, db)
	w, u := selectRepositories(t, db, schema)
	workspaces, users := quoteQualifiedTable(schema, "workspaces"), quoteQualifiedTable(schema, "users")
	ctx := t.Context()
	_, err := db.ExecContext(ctx, "INSERT INTO "+users+` (clerk_user_id,status,active) VALUES
        ('live','active',true),('gone','deleted',false),('unknown',NULL,false)`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "INSERT INTO "+workspaces+` (workspace_id,name,owner_id,owner_type,status) VALUES
        ('g','Null status','unknown','user','active'),
        ('f','Null owner',NULL,'user','active'),
        ('e','Deleted workspace','missing','user','deleted'),
        ('d','Organization','missing','organization','active'),
        ('c','Live user','live','user','active'),
        ('b','Deleted user','gone','user','active'),
        ('a','Missing user','missing','user','active')`)
	require.NoError(t, err)
	q := orphanQuery(w.As("w"), u.As("u"))
	check := func() []orphan {
		t.Helper()
		rows, err := db.QueryContext(ctx, fmt.Sprintf(`SELECT w.workspace_id, w.name, w.owner_id
            FROM %s w WHERE w.owner_type='user' AND w.status <> 'deleted'
            AND NOT EXISTS (SELECT 1 FROM %s u WHERE u.clerk_user_id = w.owner_id AND u.status <> 'deleted')
            ORDER BY w.workspace_id LIMIT 500`, workspaces, users))
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		var want []orphan
		for rows.Next() {
			var row orphan
			require.NoError(t, rows.Scan(&row.ID, &row.Name, &row.Owner))
			want = append(want, row)
		}
		require.NoError(t, rows.Err())
		got, err := Select[orphan](ctx, q)
		require.NoError(t, err)
		require.Equal(t, want, got)
		return got
	}
	got := check()
	missing, gone, unknown := "missing", "gone", "unknown"
	require.Equal(t, []orphan{
		{"a", "Missing user", &missing}, {"b", "Deleted user", &gone},
		{"f", "Null owner", nil}, {"g", "Null status", &unknown},
	}, got)
	_, err = db.ExecContext(ctx, "INSERT INTO "+workspaces+` (workspace_id,name,owner_id,owner_type,status)
        SELECT 'w' || lpad(i::text,4,'0'), 'Pending','missing','user','active' FROM generate_series(501,1,-1) i`)
	require.NoError(t, err)
	got = check()
	require.Len(t, got, 500)
	assert.Equal(t, "w0496", got[499].ID)
}

func TestRelationalSelectJoinsAndTransaction(t *testing.T) {
	db := getTestDBWithCleanup(t)
	schema := createReadModelTestSchema(t, db)
	w, u := selectRepositories(t, db, schema)
	ctx := t.Context()
	_, err := db.ExecContext(ctx, "INSERT INTO "+quoteQualifiedTable(schema, "users")+` (clerk_user_id,status,active) VALUES
        ('one','active',true),('two',NULL,false)`)
	require.NoError(t, err)
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, "INSERT INTO "+quoteQualifiedTable(schema, "workspaces")+` (workspace_id,name,owner_id,owner_type,status) VALUES
        ('a','First','one','user','active'),('b','Second','one','user','active'),
        ('c','Third','two','user','active'),('d','No owner',NULL,'user','active')`)
	require.NoError(t, err)

	type owner struct{ Key string }
	q := SelectQuery{
		From:    u.WithTx(tx).As("u"),
		Fields:  map[string]string{"Key": "u.UserKey"},
		Where:   Exists(w.As("w"), Where("w.OwnerID", mink.FilterOpEq, Column("u.UserKey"))),
		OrderBy: []mink.OrderBy{{Field: "u.UserKey"}},
	}
	owners, err := Select[owner](ctx, q)
	require.NoError(t, err)
	require.Equal(t, []owner{{"one"}, {"two"}}, owners, "two matching workspaces must not duplicate one user")

	type result struct {
		ID     string
		Status *string
	}
	q = SelectQuery{
		From:    w.WithTx(tx).As("w"),
		Fields:  map[string]string{"ID": "w.workspace_id", "Status": "v.Status"},
		Joins:   []Join{{Table: u.As("u"), On: "w.OwnerID"}, {Table: u.WithTx(tx).As("v"), On: "u.UserKey"}},
		Where:   Or(Where("u.Active", mink.FilterOpEq, true), Where("v.Status", mink.FilterOpIsNull, nil)),
		OrderBy: []mink.OrderBy{{Field: "u.UserKey", Desc: true}, {Field: "w.ID"}},
	}
	rows, err := Select[result](ctx, q)
	require.NoError(t, err)
	active := "active"
	require.Equal(t, []result{{"c", nil}, {"a", &active}, {"b", &active}}, rows)
	q.From = w.As("w")
	_, err = Select[result](ctx, q)
	require.ErrorIs(t, err, mink.ErrInvalidQuery, "a joined relation cannot select its own transaction")
	require.NoError(t, tx.Rollback())
	q.Joins[1].Table = u.As("v")
	rows, err = Select[result](ctx, q)
	require.NoError(t, err)
	assert.Empty(t, rows)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = Select[result](canceled, q)
	require.ErrorIs(t, err, context.Canceled)
}
