package kms

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/kms/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go-mink.dev/encryption"
	"go-mink.dev/encryption/providertest"
)

// mockKMSRevocationClient extends mockKMSClient with the optional revocation API.
type mockKMSRevocationClient struct {
	*mockKMSClient
	state             types.KeyState
	scheduled         int
	notFound          bool
	deletionConfirmed bool
	confirmErr        error

	// canonicalID is the KeyMetadata.KeyId DescribeKey reports, mirroring how AWS
	// resolves an alias/ARN input to the bare key id. Empty echoes the input id.
	canonicalID string
	// scheduledIDs / windows record the KeyId and PendingWindowInDays of every
	// ScheduleKeyDeletion call so tests can assert what the provider sent to AWS.
	scheduledIDs []string
	windows      []int32
	// describeCall holds what the provider handed the most recent DescribeKey call
	// (ctx threading), observed at call time; nil until DescribeKey has been called.
	describeCall *ctxFacts
	// describeFunc overrides DescribeKey when set (error injection, blocking, ...).
	describeFunc func(ctx context.Context, params *kms.DescribeKeyInput) (*kms.DescribeKeyOutput, error)
}

func (m *mockKMSRevocationClient) ConfirmKeyDeletion(context.Context, string) (bool, error) {
	return m.deletionConfirmed, m.confirmErr
}

// ctxFacts is what a test double records about the context a call arrived with —
// the facts the tests assert — instead of retaining the context itself.
type ctxFacts struct {
	hasDeadline bool
	deadline    time.Time
	traceID     interface{} // the ctxKey{} value threaded by the caller, if any
}

func observeCtx(ctx context.Context) *ctxFacts {
	dl, ok := ctx.Deadline()
	return &ctxFacts{hasDeadline: ok, deadline: dl, traceID: ctx.Value(ctxKey{})}
}

func (m *mockKMSRevocationClient) ScheduleKeyDeletion(_ context.Context, params *kms.ScheduleKeyDeletionInput, _ ...func(*kms.Options)) (*kms.ScheduleKeyDeletionOutput, error) {
	m.scheduled++
	m.scheduledIDs = append(m.scheduledIDs, derefString(params.KeyId))
	if params.PendingWindowInDays != nil {
		m.windows = append(m.windows, *params.PendingWindowInDays)
	}
	m.state = types.KeyStatePendingDeletion
	return &kms.ScheduleKeyDeletionOutput{}, nil
}

func (m *mockKMSRevocationClient) DescribeKey(ctx context.Context, params *kms.DescribeKeyInput, _ ...func(*kms.Options)) (*kms.DescribeKeyOutput, error) {
	m.describeCall = observeCtx(ctx)
	if m.describeFunc != nil {
		return m.describeFunc(ctx, params)
	}
	if m.notFound {
		return nil, &types.NotFoundException{}
	}
	st := m.state
	if st == "" {
		st = types.KeyStateEnabled
	}
	id := params.KeyId
	if m.canonicalID != "" {
		canonical := m.canonicalID
		id = &canonical
	}
	return &kms.DescribeKeyOutput{KeyMetadata: &types.KeyMetadata{KeyId: id, KeyState: st}}, nil
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// A key pending deletion (or disabled) is unusable for crypto operations — mirror AWS
// so the shred property is actually exercised.
func (m *mockKMSRevocationClient) revokedForCrypto() bool {
	return m.state == types.KeyStatePendingDeletion || m.state == types.KeyStateDisabled
}

func (m *mockKMSRevocationClient) Decrypt(ctx context.Context, params *kms.DecryptInput, o ...func(*kms.Options)) (*kms.DecryptOutput, error) {
	if m.revokedForCrypto() {
		return nil, errors.New("kms: key is pending deletion")
	}
	return m.mockKMSClient.Decrypt(ctx, params, o...)
}

func (m *mockKMSRevocationClient) GenerateDataKey(ctx context.Context, params *kms.GenerateDataKeyInput, o ...func(*kms.Options)) (*kms.GenerateDataKeyOutput, error) {
	if m.revokedForCrypto() {
		return nil, errors.New("kms: key is pending deletion")
	}
	return m.mockKMSClient.GenerateDataKey(ctx, params, o...)
}

func TestProvider_ResolveKeyIdentity(t *testing.T) {
	keyID, keyARN := "key-1", "arn:aws:kms:eu-west-1:123456789012:key/key-1"
	rc := newRevocationMock()
	rc.describeFunc = func(context.Context, *kms.DescribeKeyInput) (*kms.DescribeKeyOutput, error) {
		return &kms.DescribeKeyOutput{KeyMetadata: &types.KeyMetadata{KeyId: &keyID, Arn: &keyARN}}, nil
	}
	p := New(WithKMSClient(rc))
	for _, ref := range []string{keyID, keyARN} {
		id, err := p.ResolveKeyIdentity(context.Background(), ref)
		require.NoError(t, err)
		assert.Equal(t, keyARN, id)
	}
	_, err := p.ResolveKeyIdentity(context.Background(), "arn:aws:kms:eu-west-1:999999999999:key/key-1")
	require.Error(t, err)
	_, err = p.ResolveKeyIdentity(context.Background(), "alias/mutable")
	require.Error(t, err)
	for _, invalid := range []string{"key-1", "arn:aws:kms:eu-west-1:123456789012:alias/key-1", "arn:aws:kms:eu-west-1:123456789012:key/other"} {
		keyARN = invalid
		_, err = p.ResolveKeyIdentity(context.Background(), keyID)
		require.Error(t, err)
	}
	rc.describeFunc = func(context.Context, *kms.DescribeKeyInput) (*kms.DescribeKeyOutput, error) {
		return &kms.DescribeKeyOutput{}, nil
	}
	_, err = p.ResolveKeyIdentity(context.Background(), "key-1")
	require.Error(t, err)
	assert.Zero(t, rc.scheduled)
}

func TestProvider_GuardedRevokePreservesKeyARN(t *testing.T) {
	keyID, keyARN := "key-1", "arn:aws:kms:eu-west-1:123456789012:key/key-1"
	rc := newRevocationMock()
	rc.describeFunc = func(_ context.Context, in *kms.DescribeKeyInput) (*kms.DescribeKeyOutput, error) {
		if derefString(in.KeyId) != keyARN {
			return nil, &types.NotFoundException{}
		}
		return &kms.DescribeKeyOutput{KeyMetadata: &types.KeyMetadata{
			KeyId: &keyID, Arn: &keyARN, KeyState: types.KeyStateEnabled,
		}}, nil
	}
	p := New(WithKMSClient(rc))
	defer func() { _ = p.Close() }()
	id, err := p.ResolveKeyIdentity(context.Background(), keyARN)
	require.NoError(t, err)
	require.Equal(t, keyARN, id)
	require.NoError(t, p.RevokeKey(id))
	require.Equal(t, []string{keyARN}, rc.scheduledIDs)
}

func TestProvider_ResolveKeyIdentityAfterDeletion(t *testing.T) {
	rc := &mockKMSRevocationClient{mockKMSClient: &mockKMSClient{}, notFound: true, deletionConfirmed: true}
	p := New(WithKMSClient(rc))
	defer func() { _ = p.Close() }()
	for _, ref := range []string{"key-1", "arn:aws:kms:eu-west-1:123456789012:key/key-1"} {
		id, err := p.ResolveKeyIdentity(context.Background(), ref)
		require.Empty(t, id)
		require.ErrorIs(t, err, ErrKeyPermanentlyDeleted)
		require.ErrorIs(t, err, encryption.ErrKeyPermanentlyDeleted)
	}
	_, err := p.ResolveKeyIdentity(context.Background(), "alias/missing")
	require.Error(t, err)
	require.NotErrorIs(t, err, encryption.ErrKeyPermanentlyDeleted)
	rc.describeFunc = func(context.Context, *kms.DescribeKeyInput) (*kms.DescribeKeyOutput, error) {
		return nil, context.DeadlineExceeded
	}
	_, err = p.ResolveKeyIdentity(context.Background(), "key-1")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Zero(t, rc.scheduled)
}

func TestProvider_RevokeMakesDecryptFail(t *testing.T) {
	rc := &mockKMSRevocationClient{mockKMSClient: &mockKMSClient{}}
	p := New(WithKMSClient(rc))
	defer func() { _ = p.Close() }()

	providertest.AssertRevokeMakesDecryptFail(t, p, "k")
}

func TestProvider_RevokeKey_DisabledKeyIsScheduledForDeletion(t *testing.T) {
	// A merely-Disabled CMK is reversible (EnableKey), so it must NOT count as revoked:
	// RevokeKey schedules its deletion, and IsRevoked reports false until then. Otherwise
	// an erasure would certify a still-recoverable key as permanently shredded.
	rc := &mockKMSRevocationClient{mockKMSClient: &mockKMSClient{}, state: types.KeyStateDisabled}
	p := New(WithKMSClient(rc))
	defer func() { _ = p.Close() }()

	revoked, err := p.IsRevoked("k")
	require.NoError(t, err)
	assert.False(t, revoked, "a disabled (reversible) key must not be reported as revoked")

	require.NoError(t, p.RevokeKey("k"))
	assert.Equal(t, 1, rc.scheduled, "RevokeKey must schedule deletion for a disabled key")

	revoked, err = p.IsRevoked("k")
	require.NoError(t, err)
	assert.True(t, revoked, "after scheduling deletion the key is revoked")
}

func TestWithPendingDeletionWindow_Clamps(t *testing.T) {
	// AWS accepts only 7–30 days; out-of-range values are clamped so RevokeKey can't fail.
	assert.Equal(t, int32(7), New(WithKMSClient(&mockKMSClient{}), WithPendingDeletionWindow(3)).pendingWindowDays)
	assert.Equal(t, int32(30), New(WithKMSClient(&mockKMSClient{}), WithPendingDeletionWindow(45)).pendingWindowDays)
	assert.Equal(t, int32(14), New(WithKMSClient(&mockKMSClient{}), WithPendingDeletionWindow(14)).pendingWindowDays)
}

func TestProvider_RevokeKey(t *testing.T) {
	rc := &mockKMSRevocationClient{mockKMSClient: &mockKMSClient{}}
	p := New(WithKMSClient(rc))
	defer func() { _ = p.Close() }()

	revoked, err := p.IsRevoked("k")
	require.NoError(t, err)
	assert.False(t, revoked)

	require.NoError(t, p.RevokeKey("k"))
	assert.Equal(t, 1, rc.scheduled)

	revoked, err = p.IsRevoked("k")
	require.NoError(t, err)
	assert.True(t, revoked)
}

func TestProvider_IsRevoked_DeletedKeyIsRevoked(t *testing.T) {
	// Once AWS finishes deleting the CMK, DescribeKey returns NotFound. That terminal
	// crypto-shred state must read as revoked, not surface as an error.
	rc := &mockKMSRevocationClient{mockKMSClient: &mockKMSClient{}, notFound: true, deletionConfirmed: true}
	p := New(WithKMSClient(rc))
	defer func() { _ = p.Close() }()

	revoked, err := p.IsRevoked("k")
	require.NoError(t, err)
	assert.True(t, revoked, "a fully-deleted CMK (DescribeKey NotFound) must report revoked")
}

func TestProvider_RevokeKey_Idempotent(t *testing.T) {
	rc := &mockKMSRevocationClient{mockKMSClient: &mockKMSClient{}, state: types.KeyStatePendingDeletion}
	p := New(WithKMSClient(rc))
	defer func() { _ = p.Close() }()

	require.NoError(t, p.RevokeKey("k"))
	assert.Equal(t, 0, rc.scheduled, "a key already pending deletion must not be re-scheduled")
}

func TestProvider_RevokeKey_Unsupported(t *testing.T) {
	p := New(WithKMSClient(&mockKMSClient{})) // base client: no revocation support
	defer func() { _ = p.Close() }()

	assert.ErrorIs(t, p.RevokeKey("k"), encryption.ErrRevocationUnsupported)
	_, err := p.IsRevoked("k")
	assert.ErrorIs(t, err, encryption.ErrRevocationUnsupported)
}
