package rel

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
	"go-mink.dev/adapters/postgres"
)

func TestBoundExpressions(t *testing.T) {
	tests := []struct {
		name string
		expr Expr
		sql  string
		args []any
	}{
		{"decimal", Round(Numeric(Value("1.005")).Mul(Value(100))), "round((($1)::numeric * $2))", []any{"1.005", 100}},
		{"greatest", Int64(Greatest(Null(), Value(0))), "(GREATEST(NULL, $1))::bigint", []any{0}},
		{"coalesce", Coalesce(Null(), Value("雪_%'")), "COALESCE(NULL, $1)", []any{"雪_%'"}},
		{"seconds", Seconds(0.0000015), "make_interval(secs => $1)", []any{0.0000015}},
		{"array", Value("key").Any("{key,other}"), "($1 = ANY($2))", []any{"key", "{key,other}"}},
		{"lower", Value(1).Ge(Value(0)), "($1 >= $2)", []any{1, 0}},
		{"upper", Value(1).Le(Value(2)), "($1 <= $2)", []any{1, 2}},
		{"strict", Value(1).Gt(Value(0)), "($1 > $2)", []any{1, 0}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := new(compiler)
			got := c.expr(tt.expr)
			require.NoError(t, c.err)
			require.Equal(t, tt.sql, got)
			require.Equal(t, tt.args, c.args)
		})
	}
}

func TestPlansBindValuesAndScopeAliases(t *testing.T) {
	t1 := Table("Quoted.Schema", `Strange"Name`, "group")
	t2 := Table("", "history", "h")
	literal := "新_%' --"
	last := Derived("last", Query{From: t2, Columns: t2.Columns("at"), Where: t2.Col("key").Eq(t1.Col("key")), Order: []Order{Desc(t2.Col("id"))}, Limit: 1}, "at")
	q := Query{From: t1, Joins: []Join{LeftLateral(last, t1.Col("active"))},
		Columns: []Expr{t1.Col("data").JSONText(literal), last.Col("at"), t1.Col("id")},
		Where:   And(t1.Col("key").StartsWith(Value(literal)), Not(t1.Col("key").In("x", "y"))),
		Order:   []Order{Asc(t1.Col("key"))}, Limit: 10, ForUpdate: true, SkipLocked: true}
	c := new(compiler)
	str := c.selectQuery(q, nil)
	require.NoError(t, c.err)
	require.Contains(t, str, `"Quoted.Schema"."Strange""Name" AS "group"`)
	require.Contains(t, str, `LEFT JOIN LATERAL (SELECT "h"."at" FROM "history" AS "h" WHERE ("h"."key" = "group"."key") ORDER BY "h"."id" DESC LIMIT $1)`)
	require.Contains(t, str, `LIMIT $6 FOR UPDATE OF "group" SKIP LOCKED`)
	require.NotContains(t, str, literal)
	require.Equal(t, []any{1, literal, literal, "x", "y", 10}, c.args)
}

func TestGroupKeyBindingsAreLocalToEachSelect(t *testing.T) {
	items := Table("", "items", "i")
	key := items.Col("data").JSONText("kind")
	other := Value("kind")
	q := Query{
		From:    items,
		Columns: []Expr{key, Scalar(Query{Columns: []Expr{key}}), Count()},
		Where:   key.Ne(other), GroupBy: []Expr{key}, Order: []Order{Desc(key)},
	}
	c := new(compiler)
	query := c.selectQuery(q, nil)
	require.NoError(t, c.err)
	require.Equal(t, []any{"kind", "kind", "kind"}, c.args)
	require.Equal(t, 4, strings.Count(query, "$1::text"))
	require.Contains(t, query, `(SELECT ("i"."data" ->> $2::text))`)
	require.Contains(t, query, "<> $3")
	require.Nil(t, c.groups)

	// A non-lateral derived table cannot borrow a cached outer reference.
	d := Derived("d", Query{Columns: []Expr{key}}, "label")
	q.Columns[1] = Scalar(Query{From: d, Columns: d.Columns("label")})
	c = new(compiler)
	c.selectQuery(q, nil)
	require.ErrorIs(t, c.err, mink.ErrInvalidQuery)
}

func TestGroupKeysRespectExpressionBudget(t *testing.T) {
	key := Value(1).Add(Value(2))
	q := Query{Columns: []Expr{key}, GroupBy: []Expr{key}}
	c := compiler{nodes: 131072 - 5}
	c.selectQuery(q, nil)
	require.ErrorIs(t, c.err, mink.ErrInvalidQuery)
}

func TestGroupKeysRespectDepthLimit(t *testing.T) {
	key := Value(true)
	q := Query{Columns: []Expr{Count()}}
	for range maxPlanDepth {
		q.GroupBy = append(q.GroupBy, key)
		key = Not(key)
	}
	c := new(compiler)
	c.selectQuery(q, nil)
	require.ErrorIs(t, c.err, mink.ErrInvalidQuery)
}

func TestRejectMalformedPlansBeforeExecution(t *testing.T) {
	a := Table("", "one", "a")
	b := Table("", "two", "b")
	id := a.Col("id")
	test := id.Eq(Value(1))
	set := Set("v", Value("ok"))
	d := Derived("d", Query{Columns: []Expr{Value(1)}}, "id")
	cycle := []Expr{{}}
	cycle[0] = Scalar(Query{Columns: cycle})
	shadow := Table("", "hidden", "b")
	conflictAlias := Table("", "b", "excluded")
	huge := Null()
	for range 28 {
		huge = Or(huge, huge)
	}
	for i, q := range []Query{
		{Columns: []Expr{huge}},
		{From: a, Columns: []Expr{Count()}, ForUpdate: true},
		{From: a, Columns: []Expr{RowNumber(id, Asc(id))}, ForUpdate: true},
		{}, {From: a, Columns: []Expr{b.Col("id")}}, {From: a, Columns: []Expr{id}, Joins: []Join{Inner(a, test)}},
		{From: a, Columns: []Expr{id}, Limit: -1}, {Columns: []Expr{Value(2)}, ForUpdate: true},
		{Columns: []Expr{Count()}, SkipLocked: true}, {Columns: []Expr{Case(Null())}},
		{Columns: []Expr{Scalar(Query{})}}, {Columns: []Expr{And()}}, {Columns: []Expr{Expr{}}},
		{Columns: []Expr{Excluded("a")}}, {Columns: []Expr{DateBin(0, WallTime(), time.Time{})}},
		{Columns: []Expr{RowNumber(Value(1))}}, {From: a, Columns: []Expr{id.In()}}, {From: a, Columns: []Expr{a.Col("bad\x00")}},
		{From: d, Columns: d.Columns("missing")}, {From: Derived("d", Query{}, "id"), Columns: []Expr{Count()}},
		{From: a, Columns: []Expr{id}, Joins: []Join{{}}}, {From: a, Columns: []Expr{id}, Joins: []Join{LeftLateral(b, test)}},
		{From: a, Columns: []Expr{id}, Joins: []Join{Inner(Derived("sub", Query{Columns: []Expr{id}}, "id"), test)}},
		{From: Table("", strings.Repeat("x", 64), "a"), Columns: []Expr{Count()}}, {Columns: cycle},
	} {
		_, err := q.Rows(t.Context(), nil)
		require.ErrorIs(t, err, mink.ErrInvalidQuery, "query %d", i)
	}
	insert := Insert(a, []string{"v"}, Query{Columns: []Expr{Value(1)}})
	dependent := Changes("d", Delete(a, test).Returning("id"))
	for i, m := range []Mutation{
		Insert(a, []string{"v"}, Query{From: Changes("hidden", Delete(a, test).Returning("id")), Joins: []Join{Inner(shadow, shadow.Col("id").IsNull())}, Columns: shadow.Columns("id")}),
		insert.OnConflict([]string{"id"}, Exists(Query{From: conflictAlias, Where: conflictAlias.Col("v").Eq(Excluded("v"))}), set),
		{}, Delete(a, Expr{}), Update(a, test), Update(a, test, set, set), Update(a, test, Set("v", b.Col("id"))),
		Delete(d, d.Col("id").IsNull()), Delete(a, test).OnConflict([]string{"id"}, Expr{}),
		Delete(a, test).Returning("id"), insert.OnConflict(nil, Expr{}), insert.OnConflict([]string{"id"}, test),
		insert.OnConflict([]string{"id", "id"}, Expr{}), insert.WithEffects(Delete(a, test).Returning("v")),
		Insert(a, []string{"v"}, Query{}), Insert(a, []string{"x", "x"}, Query{Columns: []Expr{Null(), Null()}}),
		Insert(a, []string{"v"}, Query{From: Changes("d", Delete(a, test)), Columns: []Expr{Count()}}),
		Delete(a, test).WithEffects(insert.WithEffects(insert)), Delete(a, Exists(Query{From: dependent})),
	} {
		_, err := m.Exec(t.Context(), nil)
		require.ErrorIs(t, err, mink.ErrInvalidQuery, "mutation %d", i)
	}
	var tx *sql.Tx
	require.ErrorIs(t, insert.Returning("id").Scan(t.Context(), tx, new(int)), postgres.ErrStatementHandle)
	require.ErrorIs(t, insert.Returning("id").Scan(t.Context(), nil, (*int)(nil)), mink.ErrInvalidQuery)
	require.ErrorIs(t, insert.Scan(t.Context(), nil), mink.ErrInvalidQuery)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cause := errors.New("private argument")
	err := executionError(ctx, cause)
	require.ErrorIs(t, err, cause)
	require.ErrorIs(t, err, context.Canceled)
	require.NotContains(t, err.Error(), cause.Error())
}
