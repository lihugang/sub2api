//go:build unit

package repository

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestListWithFilters_ExcludeOpenRouterOrphanSafe(t *testing.T) {
	t.Run("ExcludeOpenRouter=true appends orphan-safe NOT EXISTS condition", func(t *testing.T) {
		var captured []string
		db, mock := newSQLCapturingMock(t, &captured)
		repo := &usageLogRepository{sql: db}

		mock.ExpectQuery("SELECT COUNT").
			WithArgs(int64(7)).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(0)))
		mock.ExpectQuery("SELECT .* FROM usage_logs").
			WithArgs(int64(7), 20, 0).
			WillReturnRows(sqlmock.NewRows([]string{"id"}))

		_, _, err := repo.ListWithFilters(context.Background(), pagination.PaginationParams{Page: 1, PageSize: 20}, usagestats.UsageLogFilters{
			UserID:            7,
			ExcludeOpenRouter: true,
		})
		require.NoError(t, err)
		require.NoError(t, mock.ExpectationsWereMet())
		require.Len(t, captured, 2)
		for _, q := range captured {
			require.Contains(t, q, "openrouter_request_id IS NULL OR NOT EXISTS (SELECT 1 FROM openrouter_requests r WHERE r.request_uid = usage_logs.openrouter_request_id)")
		}
	})

	t.Run("ExcludeOpenRouter=false leaves query unchanged", func(t *testing.T) {
		var captured []string
		db, mock := newSQLCapturingMock(t, &captured)
		repo := &usageLogRepository{sql: db}

		mock.ExpectQuery("SELECT COUNT").
			WithArgs(int64(7)).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(0)))
		mock.ExpectQuery("SELECT .* FROM usage_logs").
			WithArgs(int64(7), 20, 0).
			WillReturnRows(sqlmock.NewRows([]string{"id"}))

		_, _, err := repo.ListWithFilters(context.Background(), pagination.PaginationParams{Page: 1, PageSize: 20}, usagestats.UsageLogFilters{
			UserID:            7,
			ExcludeOpenRouter: false,
		})
		require.NoError(t, err)
		require.NoError(t, mock.ExpectationsWereMet())
		for _, q := range captured {
			require.NotContains(t, q, "openrouter_requests")
		}
	})
}

func TestOpenRouterRequestRepo_CreateWithRoundsIdempotent(t *testing.T) {
	t.Run("inserts master and rounds in a single transaction", func(t *testing.T) {
		var captured []string
		db, mock := newSQLCapturingMock(t, &captured)
		repo := NewOpenRouterRequestRepository(db)

		mock.ExpectBegin()
		mock.ExpectQuery("INSERT INTO openrouter_requests").
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(int64(101)))
		mock.ExpectExec("INSERT INTO openrouter_request_rounds").
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectExec("INSERT INTO openrouter_request_rounds").
			WillReturnResult(sqlmock.NewResult(2, 1))
		mock.ExpectCommit()

		rec := &service.OpenRouterRequestRecord{
			RequestUID:     "or-uid-1",
			UserID:         1,
			APIKeyID:       2,
			RequestedModel: "openai/gpt-5",
			RoundCount:     2,
			HTTPStatus:     200,
			TerminalType:   service.OpenRouterTerminalCompleted,
			Rounds: []service.OpenRouterRequestRound{
				{RoundIndex: 0, RoundKind: service.OpenRouterRoundKindInitial, HTTPStatus: 200, Status: service.OpenRouterRoundStatusValidationFailed},
				{RoundIndex: 1, RoundKind: service.OpenRouterRoundKindRepair, HTTPStatus: 200, Status: service.OpenRouterRoundStatusCompleted},
			},
		}
		require.NoError(t, repo.CreateWithRounds(context.Background(), rec))
		require.Equal(t, int64(101), rec.ID)
		require.NoError(t, mock.ExpectationsWereMet())
		require.Contains(t, captured[0], "ON CONFLICT (request_uid) DO NOTHING")
	})

	t.Run("duplicate request_uid is idempotent no-op", func(t *testing.T) {
		var captured []string
		db, mock := newSQLCapturingMock(t, &captured)
		repo := NewOpenRouterRequestRepository(db)

		mock.ExpectBegin()
		mock.ExpectQuery("INSERT INTO openrouter_requests").
			WillReturnError(sql.ErrNoRows)
		mock.ExpectCommit()

		rec := &service.OpenRouterRequestRecord{
			RequestUID: "or-uid-dup",
			Rounds:     []service.OpenRouterRequestRound{{RoundIndex: 0}},
		}
		require.NoError(t, repo.CreateWithRounds(context.Background(), rec))
		require.Equal(t, int64(0), rec.ID)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestOpenRouterRequestRepo_CleanExpiredDebugPayloads(t *testing.T) {
	var captured []string
	db, mock := newSQLCapturingMock(t, &captured)
	repo := NewOpenRouterRequestRepository(db)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id FROM openrouter_requests").
		WithArgs(now, 100).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(int64(11)).AddRow(int64(12)))
	mock.ExpectExec("UPDATE openrouter_request_rounds").
		WillReturnResult(sqlmock.NewResult(0, 3))
	mock.ExpectExec("UPDATE openrouter_requests").
		WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectCommit()

	cleaned, err := repo.CleanExpiredDebugPayloads(context.Background(), now, 100)
	require.NoError(t, err)
	require.Equal(t, int64(2), cleaned)
	require.NoError(t, mock.ExpectationsWereMet())
	require.Contains(t, captured[1], "upstream_request_body = NULL")
	require.Contains(t, captured[1], "upstream_response_body = NULL")
	require.Contains(t, captured[2], "client_request_body = NULL")
	require.Contains(t, captured[2], "client_response_body = NULL")
	require.Contains(t, captured[2], "debug_expired = TRUE")
}

func TestOpenRouterRequestRepo_ReconcileOrphanedUsageLogs(t *testing.T) {
	var captured []string
	db, mock := newSQLCapturingMock(t, &captured)
	repo := NewOpenRouterRequestRepository(db)

	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	lookback := 24 * time.Hour
	minAge := 5 * time.Minute
	r0Time := now.Add(-10 * time.Minute)
	r1Time := now.Add(-9 * time.Minute)

	// Step 1: discover orphaned openrouter_request_id within bounded window (never NULL historical rows)
	mock.ExpectQuery("SELECT DISTINCT ul.openrouter_request_id").
		WithArgs(now.Add(-lookback), now.Add(-minAge), 50).
		WillReturnRows(sqlmock.NewRows([]string{"openrouter_request_id"}).AddRow("or-crash-uid-1"))

	// Step 2: load usage_logs rows for those orphaned UIDs
	cols := []string{
		"id", "user_id", "api_key_id", "account_id",
		"name", "platform", "group_id", "channel_id",
		"request_id", "openrouter_request_id",
		"requested_model", "upstream_model", "upstream_endpoint", "stream",
		"input_tokens", "output_tokens", "cache_creation_tokens", "cache_read_tokens",
		"total_cost", "actual_cost", "account_rate_multiplier", "account_stats_cost",
		"duration_ms", "first_token_ms", "created_at",
	}
	mock.ExpectQuery("SELECT .* FROM usage_logs ul").
		WillReturnRows(sqlmock.NewRows(cols).
			AddRow(int64(502), int64(7), int64(9), int64(31), "acc-prod", "openai", int64(4), nil,
				"req-base:or-r1", "or-crash-uid-1", "openai/gpt-5", "gpt-5-2026", "/v1/responses", false,
				120, 40, 0, 10, 0.03, 0.045, 0.8, nil, int64(800), nil, r1Time).
			AddRow(int64(501), int64(7), int64(9), int64(31), "acc-prod", "openai", int64(4), nil,
				"req-base:or-r0", "or-crash-uid-1", "openai/gpt-5", "gpt-5-2026", "/v1/responses", false,
				100, 30, 5, 0, 0.02, 0.03, 0.8, nil, int64(600), int64(150), r0Time))

	// Step 3: single-transaction idempotent insert of recovered master + 2 rounds
	mock.ExpectBegin()
	mock.ExpectQuery("INSERT INTO openrouter_requests").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(int64(888)))
	mock.ExpectExec("INSERT INTO openrouter_request_rounds").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("INSERT INTO openrouter_request_rounds").
		WillReturnResult(sqlmock.NewResult(2, 1))
	mock.ExpectCommit()

	recovered, err := repo.ReconcileOrphanedUsageLogs(context.Background(), now, lookback, minAge, 50)
	require.NoError(t, err)
	require.Equal(t, 1, recovered)
	require.NoError(t, mock.ExpectationsWereMet())

	// Verify discovery SQL strictly skips historical NULL rows
	require.Contains(t, captured[0], "ul.openrouter_request_id IS NOT NULL")
	require.Contains(t, captured[0], "NOT EXISTS")

	// Also verify buildRecoveredOpenRouterRecord orders by :or-r0 before :or-r1 and aggregates totals
	rec := buildRecoveredOpenRouterRecord("or-crash-uid-1", []orphanUsageRow{
		{
			ID: 502, UserID: 7, APIKeyID: 9, AccountID: 31, RequestID: "req-base:or-r1", OpenRouterRequestID: "or-crash-uid-1",
			RequestedModel: "openai/gpt-5", InputTokens: 120, OutputTokens: 40, CacheReadTokens: 10,
			TotalCost: 0.03, ActualCost: 0.045, AccountRateMultiplier: sql.NullFloat64{Float64: 0.8, Valid: true},
			DurationMs: sql.NullInt64{Int64: 800, Valid: true}, CreatedAt: r1Time,
		},
		{
			ID: 501, UserID: 7, APIKeyID: 9, AccountID: 31, RequestID: "req-base:or-r0", OpenRouterRequestID: "or-crash-uid-1",
			RequestedModel: "openai/gpt-5", InputTokens: 100, OutputTokens: 30, CacheCreationTokens: 5,
			TotalCost: 0.02, ActualCost: 0.03, AccountRateMultiplier: sql.NullFloat64{Float64: 0.8, Valid: true},
			DurationMs: sql.NullInt64{Int64: 600, Valid: true}, FirstTokenMs: sql.NullInt64{Int64: 150, Valid: true}, CreatedAt: r0Time,
		},
	})
	require.Equal(t, service.OpenRouterTerminalRecoveredAfterCrash, rec.TerminalType)
	require.False(t, rec.DebugLogged)
	require.Equal(t, 2, rec.RoundCount)
	require.Equal(t, 220, rec.TotalInputTokens)
	require.Equal(t, 70, rec.TotalOutputTokens)
	require.Equal(t, 5, rec.TotalCacheCreationTokens)
	require.Equal(t, 10, rec.TotalCacheReadTokens)
	require.Equal(t, 305, rec.TotalTokens)
	require.InDelta(t, 0.05, rec.TotalStandardCost, 1e-9)
	require.InDelta(t, 0.075, rec.TotalActualCost, 1e-9)
	require.InDelta(t, 0.04, rec.TotalAccountCost, 1e-9)
	require.Equal(t, 1400, rec.TotalDurationMs)
	require.NotNil(t, rec.FirstTokenMs)
	require.Equal(t, 150, *rec.FirstTokenMs)
	require.Len(t, rec.Rounds, 2)
	require.Equal(t, 0, rec.Rounds[0].RoundIndex)
	require.Equal(t, 1, rec.Rounds[1].RoundIndex)
	require.True(t, strings.HasSuffix(*rec.Rounds[0].UsageLogRequestID, ":or-r0"))
	require.True(t, strings.HasSuffix(*rec.Rounds[1].UsageLogRequestID, ":or-r1"))
}

func TestOpenRouterRequestRepo_ListAndExportFilters(t *testing.T) {
	streamTrue := true
	streamFalse := false
	structured := true
	debugLogged := false

	t.Run("buildOpenRouterListWhere includes account_id EXISTS, stream, and escaped model ILIKE", func(t *testing.T) {
		where, args := buildOpenRouterListWhere(service.OpenRouterRequestListFilters{
			UserID:           7,
			APIKeyID:         11,
			AccountID:        42,
			GroupID:          3,
			Model:            "openai/gpt_4%o",
			Stream:           &streamTrue,
			TerminalType:     service.OpenRouterTerminalCompleted,
			StructuredOutput: &structured,
			DebugLogged:      &debugLogged,
		}, "r", "r.id < $%d", int64(500))

		require.Contains(t, where, "r.user_id = $1")
		require.Contains(t, where, "r.api_key_id = $2")
		require.Contains(t, where, "EXISTS (SELECT 1 FROM openrouter_request_rounds orr WHERE orr.openrouter_request_id = r.id AND orr.account_id = $3)")
		require.Contains(t, where, "r.group_id = $4")
		require.Contains(t, where, "r.requested_model ILIKE $5")
		require.Contains(t, where, "r.stream = $6")
		require.Contains(t, where, "r.terminal_type = $7")
		require.Contains(t, where, "r.structured_output = $8")
		require.Contains(t, where, "r.debug_logged = $9")
		require.Contains(t, where, "r.id < $10")
		require.Equal(t, []any{
			int64(7),
			int64(11),
			int64(42),
			int64(3),
			`%openai/gpt\_4\%o%`,
			true,
			service.OpenRouterTerminalCompleted,
			true,
			false,
			int64(500),
		}, args)
	})

	t.Run("List and ListForExportBatch propagate account_id and stream filters", func(t *testing.T) {
		var captured []string
		db, mock := newSQLCapturingMock(t, &captured)
		repo := NewOpenRouterRequestRepository(db)

		filters := service.OpenRouterRequestListFilters{
			AccountID: 99,
			Stream:    &streamFalse,
		}

		mock.ExpectQuery("SELECT COUNT\\(\\*\\) FROM openrouter_requests r").
			WithArgs(int64(99), false).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(0)))
		mock.ExpectQuery("SELECT .* FROM openrouter_requests r").
			WithArgs(int64(99), false, 10, 0).
			WillReturnRows(sqlmock.NewRows([]string{"id"}))

		items, res, err := repo.List(context.Background(), pagination.PaginationParams{Page: 1, PageSize: 10}, filters)
		require.NoError(t, err)
		require.Empty(t, items)
		require.Equal(t, int64(0), res.Total)

		mock.ExpectQuery("SELECT .* FROM openrouter_requests r").
			WithArgs(int64(99), false, int64(250), 25).
			WillReturnRows(sqlmock.NewRows([]string{"id"}))

		exported, err := repo.ListForExportBatch(context.Background(), filters, 250, 25)
		require.NoError(t, err)
		require.Empty(t, exported)
		require.NoError(t, mock.ExpectationsWereMet())

		require.Len(t, captured, 3)
		for _, q := range captured {
			require.Contains(t, q, "EXISTS (SELECT 1 FROM openrouter_request_rounds orr WHERE orr.openrouter_request_id = r.id AND orr.account_id = $1)")
			require.Contains(t, q, "r.stream = $2")
		}
	})
}
