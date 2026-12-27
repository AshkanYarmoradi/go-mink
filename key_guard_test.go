package mink

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go-mink.dev/adapters"
	"go-mink.dev/adapters/memory"
	"go-mink.dev/encryption"
)

type equivalentKeys struct {
	noRevokeProvider
	revoked []string
}

func (p *equivalentKeys) ResolveKeyIdentity(_ context.Context, ref string) (string, error) {
	switch ref {
	case "key", "arn:key":
		return "key", nil
	case "deleted", "arn:deleted":
		return "", encryption.ErrKeyPermanentlyDeleted
	default:
		return "", errors.New("unknown identity")
	}
}

func (p *equivalentKeys) IsRevoked(string) (bool, error) { return false, nil }
func (p *equivalentKeys) RevokeKey(id string) error {
	p.revoked = append(p.revoked, id)
	return nil
}

func TestKeyGuardEquivalentReferences(t *testing.T) {
	ctx := context.Background()
	for _, other := range []string{"key", "unknown", ""} {
		t.Run("other="+other, func(t *testing.T) {
			p := &equivalentKeys{}
			a := memory.NewAdapter()
			cfg := NewFieldEncryptionConfig(WithEncryptionProvider(p))
			store := New(a, WithFieldEncryption(cfg))
			seed := func(stream, subject, ref string) {
				t.Helper()
				md := setSubjectTags(refactorEnvelopedMeta(ref), []string{subject})
				_, err := a.Append(ctx, stream, []adapters.EventRecord{{
					Type: "Private", Data: []byte("{}"), Metadata: convertMetadataToAdapter(md),
				}}, NoStream)
				require.NoError(t, err)
			}
			seed("user-1", "one", "arn:key")
			if other != "" {
				seed("other-2", "two", other)
			}
			e := NewDataEraser(store, WithEraseSubjectResolver(NewSubjectResolver(store)), WithSharedKeyGuard())
			_, err := e.Erase(ctx, ErasureRequest{SubjectID: "one", KeyIDs: []string{"arn:key"}})
			switch other {
			case "key":
				require.ErrorIs(t, err, ErrSharedKeyRevocation)
				res := &ErasureResult{SubjectID: "one"}
				e.reconcileAfterRevoke(ctx, "one", cfg, map[string]struct{}{}, res)
				require.True(t, res.Partial)
				require.NotEmpty(t, res.Errors)
				require.ErrorIs(t, res.Errors[0], ErrSharedKeyRevocation)
			case "unknown":
				require.ErrorContains(t, err, "unknown identity")
			default:
				require.NoError(t, err)
				require.Equal(t, []string{"key"}, p.revoked)
				p.revoked = nil
			}
			m := NewRetentionManager(store, []RetentionPolicy{{Name: "users", StreamPrefix: "user-", Action: ActionShred}})
			report, err := m.Apply(ctx)
			switch other {
			case "key":
				require.NoError(t, err)
				require.Equal(t, []string{"arn:key"}, report.SharedKeysSkipped)
			case "unknown":
				require.ErrorContains(t, err, "unknown identity")
			default:
				require.NoError(t, err)
				require.Equal(t, []string{"key"}, p.revoked)
				return
			}
			require.Empty(t, p.revoked)
		})
	}
}

func TestKeyGuardPermanentlyDeletedHistory(t *testing.T) {
	ctx := context.Background()
	p := &equivalentKeys{}
	a := memory.NewAdapter()
	store := New(a, WithFieldEncryption(NewFieldEncryptionConfig(WithEncryptionProvider(p))))
	for stream, ref := range map[string]string{"old-1": "deleted", "live-1": "arn:key"} {
		md := setSubjectTags(refactorEnvelopedMeta(ref), []string{stream})
		_, err := a.Append(ctx, stream, []adapters.EventRecord{{
			Type: "Private", Data: []byte("{}"), Metadata: convertMetadataToAdapter(md),
		}}, NoStream)
		require.NoError(t, err)
	}
	eraser := NewDataEraser(store, WithSharedKeyGuard())
	result, err := eraser.Erase(ctx, ErasureRequest{SubjectID: "old-1", KeyIDs: []string{"arn:deleted"}})
	require.NoError(t, err)
	require.Equal(t, []string{"arn:deleted"}, result.KeysRevoked)
	require.Empty(t, p.revoked)
	_, err = eraser.Erase(ctx, ErasureRequest{SubjectID: "live-1", KeyIDs: []string{"key"}})
	require.NoError(t, err)
	require.Equal(t, []string{"key"}, p.revoked)
	p.revoked = nil
	for _, prefix := range []string{"old-", "live-"} {
		mgr := NewRetentionManager(store, []RetentionPolicy{{Name: "retire", StreamPrefix: prefix, Action: ActionShred}})
		report, err := mgr.Apply(ctx)
		require.NoError(t, err)
		require.Empty(t, report.Errors)
		require.Equal(t, 1, report.Acted)
	}
	require.Equal(t, []string{"key"}, p.revoked)
}

type withheldFeed struct{ *memory.MemoryAdapter }

func (withheldFeed) LoadFromPosition(context.Context, uint64, int) ([]adapters.StoredEvent, error) {
	return nil, nil
}

func TestIncompleteInventoryRejectsPartialFeed(t *testing.T) {
	ctx := context.Background()
	a := withheldFeed{memory.NewAdapter()}
	p := &equivalentKeys{}
	store := New(a, WithFieldEncryption(NewFieldEncryptionConfig(WithEncryptionProvider(p))))
	_, err := a.Append(ctx, "hidden", []adapters.EventRecord{{Type: "Private", Data: []byte("{}")}}, NoStream)
	require.NoError(t, err)
	_, err = NewSubjectResolver(store).Resolve(ctx, "one")
	require.ErrorIs(t, err, ErrIncompleteInventory)
	_, err = BackfillSubjectIndexWithReport(ctx, store, userIDTagger, NewMemorySubjectIndex(), 10)
	require.ErrorIs(t, err, ErrIncompleteInventory)
	_, err = NewDataEraser(store, WithSharedKeyGuard()).Erase(ctx, ErasureRequest{SubjectID: "one", KeyIDs: []string{"key"}})
	require.ErrorIs(t, err, ErrIncompleteInventory)
	require.Empty(t, p.revoked)
}
