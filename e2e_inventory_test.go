package mink_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
	"go-mink.dev/adapters"
)

// An uncommitted lower position delays delivery of a committed row. Governance
// must see both committed rows even while delivery remains at the first one.
func TestE2E_InventoryBeyondDeliveryWatermark(t *testing.T) {
	p, provider := newRetentionStore(t)
	ctx := p.Ctx
	appendFor := func(stream, id string) {
		t.Helper()
		md := mink.Metadata{Custom: map[string]string{mink.SubjectTagsKey: fmt.Sprintf("[\"%s\"]", id)}}
		require.NoError(t, p.Store.Append(ctx, stream, []interface{}{e2ePerson{PersonID: id, Email: id + "@example.org"}}, mink.WithAppendMetadata(md)))
	}
	appendFor("person-a", "a")
	tx, err := p.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %q.events
		(stream_id, version, event_type, data) VALUES ('person-a', 2, 'Pending', '{}')`, p.Schema))
	require.NoError(t, err)
	appendFor("other-b", "b")
	feed, err := p.Store.LoadEventsFromPosition(ctx, 0, 10)
	require.NoError(t, err)
	require.Len(t, feed, 1)
	hidden, err := p.Store.LoadEventsFromPosition(ctx, feed[0].GlobalPosition, 10)
	require.NoError(t, err)
	require.Empty(t, hidden)

	resolver := mink.NewSubjectResolver(p.Store, mink.WithResolverBatchSize(1))
	fp, err := resolver.Resolve(ctx, "b")
	require.NoError(t, err)
	require.False(t, fp.Partial)
	require.Equal(t, []string{"other-b"}, fp.Streams)
	idx := mink.NewMemorySubjectIndex()
	report, err := mink.BackfillSubjectIndexWithReport(ctx, p.Store, func(string, []byte, mink.Metadata) []string { return nil }, idx, 1)
	require.NoError(t, err)
	require.EqualValues(t, 2, report.Scanned)
	streams, err := idx.StreamsBySubject(ctx, "b")
	require.NoError(t, err)
	require.Equal(t, fp.Streams, streams)
	result, err := mink.NewDataExporter(p.Store).Export(ctx, mink.ExportRequest{SubjectID: "b", Filter: mink.SubjectFilter("b")})
	require.NoError(t, err)
	require.Len(t, result.Events, 1)
	// Release the writer before protected erasure. Writer exclusion is
	// exercised separately by TestE2E_InventorySnapshotAndWriterExclusion.
	require.NoError(t, tx.Rollback())
	eraser := mink.NewDataEraser(p.Store, mink.WithSharedKeyGuard(), mink.WithEraseSubjectResolver(resolver))
	for _, req := range []mink.ErasureRequest{
		{SubjectID: "a"}, {SubjectID: "a", KeyIDs: []string{"k"}}, {SubjectID: "b", Filter: mink.SubjectFilter("b")},
	} {
		_, err = eraser.Erase(ctx, req)
		require.ErrorIs(t, err, mink.ErrSharedKeyRevocation)
	}
	mgr := mink.NewRetentionManager(p.Store, []mink.RetentionPolicy{{Name: "people", StreamPrefix: "person-", Action: mink.ActionShred}})
	sweep, err := mgr.Apply(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"k"}, sweep.SharedKeysSkipped)
	revoked, err := provider.IsRevoked("k")
	require.NoError(t, err)
	require.False(t, revoked)
}

func TestE2E_InventorySnapshotAndWriterExclusion(t *testing.T) {
	p, provider := newRetentionStore(t)
	ctx := p.Ctx
	appendOne := func(id string) {
		t.Helper()
		require.NoError(t, p.Store.Append(ctx, "person-"+id, []interface{}{e2ePerson{PersonID: id, Email: id + "@example.org"}}))
	}
	appendOne("a")
	require.NoError(t, p.Adapter.WithEventInventory(ctx, false, func(read adapters.InventoryPage) error {
		first, err := read(0, 1)
		require.NoError(t, err)
		require.Len(t, first, 1)
		appendOne("b")
		second, err := read(first[0].GlobalPosition, 1)
		require.NoError(t, err)
		require.Empty(t, second)
		return nil
	}))
	lock := fmt.Sprintf("LOCK TABLE %q.events IN ROW EXCLUSIVE MODE NOWAIT", p.Schema)
	tx, err := p.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, lock)
	require.NoError(t, err)
	mgr := mink.NewRetentionManager(p.Store, []mink.RetentionPolicy{{Name: "all", StreamPrefix: "person-", Action: mink.ActionShred}})
	_, err = mgr.Apply(ctx)
	require.Error(t, err)
	revoked, err := provider.IsRevoked("k")
	require.NoError(t, err)
	require.False(t, revoked)
	require.NoError(t, tx.Rollback())
	require.NoError(t, p.Adapter.WithEventInventory(ctx, true, func(read adapters.InventoryPage) error {
		events, err := read(0, 5)
		require.NoError(t, err)
		require.Len(t, events, 2)
		writer, err := p.DB.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = writer.Rollback() }()
		_, err = writer.ExecContext(ctx, lock)
		require.Error(t, err)
		return nil
	}))
	appendOne("c")
}
