package postgres

import (
	"context"
	"database/sql"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go-mink.dev"
)

func TestSubjectIndex_IndexSubjects_NoOpAndCancellation(t *testing.T) {
	db, err := sql.Open("pgx", "postgres://localhost:1/none")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	idx := NewSubjectIndex(db)
	ctx := pgCanceledContext()

	require.NoError(t, idx.IndexSubjects(ctx, "", []string{"u1"}))
	for _, ids := range pgEmptyIDInputs {
		require.NoError(t, idx.IndexSubjects(ctx, "stream", ids))
	}
	err = idx.IndexSubjects(ctx, "stream", []string{"u1"})
	require.ErrorIs(t, err, context.Canceled)
	assert.ErrorContains(t, err, `mink/postgres/subjectindex: failed to index subjects for stream "stream"`)
}

func TestSubjectIndex_IndexSubjects_LargeBatch(t *testing.T) {
	idx, cleanup := setupSubjectIndex(t)
	defer cleanup()
	ctx := context.Background()

	// Two parameters per subject would exceed PostgreSQL's 65,535 parameter limit.
	const count = 32_768
	ids := make([]string, count)
	for i := range ids {
		ids[i] = strconv.Itoa(i)
	}
	ids[0], ids[count-1] = hostileID, "NULL"
	ids = append(ids, "", hostileID)
	require.NoError(t, idx.IndexSubjects(ctx, "stream", ids))

	var rows int
	require.NoError(t, idx.db.QueryRowContext(ctx, "SELECT count(*) FROM "+idx.fullTableName()).Scan(&rows))
	assert.Equal(t, count, rows)
	for _, id := range []string{hostileID, "1", "NULL"} {
		got, err := idx.StreamsBySubject(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, []string{"stream"}, got)
	}
}

func TestSubjectIndex_DeleteSubject(t *testing.T) {
	idx, cleanup := setupSubjectIndex(t)
	defer cleanup()
	ctx := context.Background()

	require.NoError(t, idx.IndexSubjects(ctx, "User-u1", []string{"u1", "u2"}))
	require.NoError(t, idx.IndexSubjects(ctx, "Order-o1", []string{"u1"}))

	require.NoError(t, idx.DeleteSubject(ctx, "u1"))

	got, err := idx.StreamsBySubject(ctx, "u1")
	require.NoError(t, err)
	assert.Empty(t, got, "every entry for the purged subject is gone")

	got, err = idx.StreamsBySubject(ctx, "u2")
	require.NoError(t, err)
	assert.Equal(t, []string{"User-u1"}, got, "other subjects keep their entries")

	require.NoError(t, idx.DeleteSubject(ctx, "u1"), "idempotent")
	require.NoError(t, idx.DeleteSubject(ctx, "nobody"), "unknown subject is a no-op")
	require.NoError(t, idx.DeleteSubject(ctx, ""), "empty subject is a no-op")

	var _ mink.SubjectIndexPurger = idx
}

func TestSubjectIndex_DeleteSubject_ClosedDB(t *testing.T) {
	// sql.Open does not connect, so this needs no database: the closed pool makes
	// ExecContext fail, which must surface as a wrapped error.
	db, err := sql.Open("pgx", "postgres://localhost:1/none")
	require.NoError(t, err)
	require.NoError(t, db.Close())

	err = NewSubjectIndex(db).DeleteSubject(context.Background(), "u1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mink/postgres/subjectindex: failed to delete subject")
}
