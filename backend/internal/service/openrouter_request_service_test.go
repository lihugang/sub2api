//go:build unit

package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openrouter"
	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/stretchr/testify/require"
)

type stubAdminAPIKeyRepo struct {
	APIKeyRepository
	stored      *APIKey
	updatedMask APIKeyUpdateFields
	updatedKey  *APIKey
}

func (s *stubAdminAPIKeyRepo) GetByID(_ context.Context, id int64) (*APIKey, error) {
	if s.stored == nil || s.stored.ID != id {
		return nil, ErrAPIKeyNotFound
	}
	cp := *s.stored
	return &cp, nil
}

func (s *stubAdminAPIKeyRepo) Update(_ context.Context, key *APIKey, fields APIKeyUpdateFields) error {
	s.updatedMask = fields
	cp := *key
	s.updatedKey = &cp
	s.stored = &cp
	return nil
}

type stubAuthCacheInvalidator struct {
	invalidatedKeys []string
}

func (s *stubAuthCacheInvalidator) InvalidateAuthCacheByKey(_ context.Context, key string) {
	s.invalidatedKeys = append(s.invalidatedKeys, key)
}
func (s *stubAuthCacheInvalidator) InvalidateAuthCacheByUserID(_ context.Context, _ int64)  {}
func (s *stubAuthCacheInvalidator) InvalidateAuthCacheByGroupID(_ context.Context, _ int64) {}

func TestAdminUpdateAPIKey_OpenRouterDebugConfigAndValidation(t *testing.T) {
	repo := &stubAdminAPIKeyRepo{
		stored: &APIKey{
			ID:                           10,
			UserID:                       42,
			Key:                          "sk-or-test-key-0001",
			OpenRouterCompat:             true,
			OpenRouterDebugLogging:       false,
			OpenRouterDebugRetentionDays: 7,
		},
	}
	inv := &stubAuthCacheInvalidator{}
	svc := &adminServiceImpl{
		apiKeyRepo:           repo,
		authCacheInvalidator: inv,
	}

	// Out-of-range retention days must fail before touching DB
	zero := 0
	_, err := svc.AdminUpdateAPIKey(context.Background(), 10, AdminUpdateAPIKeyInput{OpenRouterDebugRetentionDays: &zero})
	require.Error(t, err)
	ninetyOne := 91
	_, err = svc.AdminUpdateAPIKey(context.Background(), 10, AdminUpdateAPIKeyInput{OpenRouterDebugRetentionDays: &ninetyOne})
	require.Error(t, err)
	require.Empty(t, inv.invalidatedKeys)

	// Valid update sets both fields and invalidates auth cache
	enable := true
	days := 30
	res, err := svc.AdminUpdateAPIKey(context.Background(), 10, AdminUpdateAPIKeyInput{
		OpenRouterDebugLogging:       &enable,
		OpenRouterDebugRetentionDays: &days,
	})
	require.NoError(t, err)
	require.True(t, res.APIKey.OpenRouterDebugLogging)
	require.Equal(t, 30, res.APIKey.OpenRouterDebugRetentionDays)
	require.True(t, repo.updatedMask.OpenRouterDebugLogging)
	require.True(t, repo.updatedMask.OpenRouterDebugRetentionDays)
	require.Equal(t, []string{"sk-or-test-key-0001"}, inv.invalidatedKeys)
}

func TestAPIKeyAuthCache_PreservesOpenRouterDebugConfig(t *testing.T) {
	svc := &APIKeyService{}
	src := &APIKey{
		ID:                           55,
		UserID:                       9,
		Key:                          "sk-cache-or-debug",
		Name:                         "OR Key",
		Status:                       StatusAPIKeyActive,
		OpenRouterCompat:             true,
		OpenRouterSchemaMaxRetries:   3,
		OpenRouterDebugLogging:       true,
		OpenRouterDebugRetentionDays: 14,
		User:                         &User{ID: 9, Status: StatusActive, Role: RoleUser},
	}
	snap := svc.snapshotFromAPIKey(context.Background(), src)
	require.NotNil(t, snap)
	require.Equal(t, apiKeyAuthSnapshotVersion, snap.Version)
	require.True(t, snap.OpenRouterDebugLogging)
	require.Equal(t, 14, snap.OpenRouterDebugRetentionDays)

	restored := svc.snapshotToAPIKey(src.Key, snap)
	require.NotNil(t, restored)
	require.True(t, restored.OpenRouterDebugLogging)
	require.Equal(t, 14, restored.OpenRouterDebugRetentionDays)
}

func TestOpenRouterRoundObserver_FailoverReleasesPreviousAttemptBudget(t *testing.T) {
	budget := openrouter.NewDebugCaptureBudget(2048)
	scope := budget.NewScope()
	defer scope.ReleaseAll()

	obs := NewOpenRouterRoundObserver(true, scope, 1024)
	ctx := WithOpenRouterRoundObserver(context.Background(), obs)

	// Attempt 1 (will fail over)
	req1, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://upstream-a.example/v1/responses?key=secret123", bytes.NewReader([]byte(`{"model":"m1","input":"attempt-1-payload"}`)))
	require.NoError(t, err)
	req1.Header.Set("Authorization", "Bearer super-secret-token")
	ObserveOpenRouterUpstreamRequest(ctx, req1, nil)
	ObserveOpenRouterUpstreamError(ctx, 429, []byte(`{"error":{"message":"rate limited on attempt 1"}}`))

	usedAfterAttempt1 := budget.Used()
	require.Greater(t, usedAfterAttempt1, int64(0))

	// Attempt 2 (failover succeeds): must overwrite attempt 1 AND immediately release attempt 1's bytes
	req2, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://upstream-b.example/v1/responses", bytes.NewReader([]byte(`{"model":"m2"}`)))
	require.NoError(t, err)
	ObserveOpenRouterUpstreamRequest(ctx, req2, nil)

	snap := obs.Snapshot()
	require.Equal(t, 2, snap.UpstreamAttempts)
	require.Equal(t, "https://upstream-b.example/v1/responses", snap.UpstreamURL)
	require.Equal(t, `{"model":"m2"}`, snap.UpstreamRequestBody)
	require.Empty(t, snap.UpstreamErrorBody)
	require.Equal(t, int64(len(`{"model":"m2"}`)), budget.Used(), "attempt 1 request+error bytes must be released on failover")

	scope.ReleaseAll()
	require.Equal(t, int64(0), budget.Used())
}

func TestOpenRouterRoundObserver_GetBodyRespectsBudget(t *testing.T) {
	// 1. Exhausted budget skips GetBody entirely without reading bytes.
	fullBudget := openrouter.NewDebugCaptureBudget(32)
	holder := fullBudget.NewScope()
	require.True(t, holder.Reserve(32))

	scope := fullBudget.NewScope()
	obs := NewOpenRouterRoundObserver(true, scope, openrouter.DefaultDebugPayloadMaxBytes)
	ctx := WithOpenRouterRoundObserver(context.Background(), obs)

	getBodyCalled := false
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://upstream.example/v1/responses", nil)
	require.NoError(t, err)
	req.GetBody = func() (io.ReadCloser, error) {
		getBodyCalled = true
		return io.NopCloser(strings.NewReader(`{"model":"m1"}`)), nil
	}
	ObserveOpenRouterUpstreamRequest(ctx, req, nil)
	require.False(t, getBodyCalled, "exhausted budget must skip req.GetBody")
	snap := obs.Snapshot()
	require.Equal(t, 1, snap.UpstreamAttempts)
	require.Empty(t, snap.UpstreamRequestBody)
	require.True(t, snap.UpstreamRequestTruncated)
	holder.ReleaseAll()
	scope.ReleaseAll()
	require.Equal(t, int64(0), fullBudget.Used())

	// 2. Large >512 KiB plain payload via GetBody stops reading early and releases cleanly.
	budget := openrouter.NewDebugCaptureBudget(2 * 1024 * 1024)
	scope2 := budget.NewScope()
	obs2 := NewOpenRouterRoundObserver(true, scope2, openrouter.DefaultDebugPayloadMaxBytes)
	ctx2 := WithOpenRouterRoundObserver(context.Background(), obs2)

	largePayload := []byte(`{"model":"m1","input":"` + strings.Repeat("x", 1500*1024) + `"}`)
	req2, err := http.NewRequestWithContext(ctx2, http.MethodPost, "https://upstream.example/v1/responses", bytes.NewReader(largePayload))
	require.NoError(t, err)
	ObserveOpenRouterUpstreamRequest(ctx2, req2, nil)

	snap2 := obs2.Snapshot()
	require.True(t, snap2.UpstreamRequestTruncated)
	require.Equal(t, openrouter.DefaultDebugPayloadMaxBytes, len(snap2.UpstreamRequestBody))
	require.Equal(t, int64(len(snap2.UpstreamRequestBody)), budget.Used())
	scope2.ReleaseAll()
	require.Equal(t, int64(0), budget.Used())
}

type stubORExportRepo struct {
	records []OpenRouterRequestRecord
}

func (s *stubORExportRepo) CreateWithRounds(_ context.Context, _ *OpenRouterRequestRecord) error {
	return nil
}
func (s *stubORExportRepo) List(_ context.Context, p pagination.PaginationParams, _ OpenRouterRequestListFilters) ([]OpenRouterRequestRecord, *pagination.PaginationResult, error) {
	return s.records, &pagination.PaginationResult{Total: int64(len(s.records)), Page: p.Page, PageSize: p.Limit()}, nil
}
func (s *stubORExportRepo) GetByID(_ context.Context, id int64) (*OpenRouterRequestRecord, error) {
	for i := range s.records {
		if s.records[i].ID == id {
			cp := s.records[i]
			return &cp, nil
		}
	}
	return nil, ErrOpenRouterRequestNotFound
}
func (s *stubORExportRepo) ListForExportBatch(_ context.Context, _ OpenRouterRequestListFilters, beforeID int64, limit int) ([]OpenRouterRequestRecord, error) {
	out := make([]OpenRouterRequestRecord, 0, limit)
	for _, r := range s.records {
		if beforeID > 0 && r.ID >= beforeID {
			continue
		}
		out = append(out, r)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}
func (s *stubORExportRepo) CleanExpiredDebugPayloads(_ context.Context, _ time.Time, _ int) (int64, error) {
	return 0, nil
}
func (s *stubORExportRepo) ReconcileOrphanedUsageLogs(_ context.Context, _ time.Time, _, _ time.Duration, _ int) (int, error) {
	return 0, nil
}

func TestOpenRouterRequestService_StreamExportTruncation(t *testing.T) {
	repo := &stubORExportRepo{
		records: []OpenRouterRequestRecord{
			{ID: 5, UserID: 1},
			{ID: 4, UserID: 1},
			{ID: 3, UserID: 1},
			{ID: 2, UserID: 1},
			{ID: 1, UserID: 1},
		},
	}
	svc := NewOpenRouterRequestService(repo, nil)

	var got []int64
	exported, truncated, err := svc.StreamExport(context.Background(), OpenRouterRequestListFilters{UserID: 1}, 3, func(r *OpenRouterRequestRecord) error {
		got = append(got, r.ID)
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, 3, exported)
	require.True(t, truncated)
	require.Equal(t, []int64{5, 4, 3}, got)

	// Ownership check
	_, err = svc.GetByIDForUser(context.Background(), 5, 999)
	require.ErrorIs(t, err, ErrOpenRouterRequestNotFound)
}
