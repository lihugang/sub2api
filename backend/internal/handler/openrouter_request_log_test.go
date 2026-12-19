//go:build unit

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/handler/dto"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openrouter"
	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

type memOpenRouterRepo struct {
	mu                sync.Mutex
	records           []*service.OpenRouterRequestRecord
	nextID            int64
	lastListFilters   service.OpenRouterRequestListFilters
	lastExportFilters service.OpenRouterRequestListFilters
}

func (m *memOpenRouterRepo) CreateWithRounds(_ context.Context, record *service.OpenRouterRequestRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.records {
		if existing.RequestUID == record.RequestUID {
			return nil
		}
	}
	m.nextID++
	cp := *record
	cp.ID = m.nextID
	cp.Rounds = append([]service.OpenRouterRequestRound(nil), record.Rounds...)
	m.records = append(m.records, &cp)
	record.ID = cp.ID
	return nil
}

func (m *memOpenRouterRepo) List(_ context.Context, params pagination.PaginationParams, filters service.OpenRouterRequestListFilters) ([]service.OpenRouterRequestRecord, *pagination.PaginationResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastListFilters = filters
	out := make([]service.OpenRouterRequestRecord, 0)
	for i := len(m.records) - 1; i >= 0; i-- {
		r := m.records[i]
		if filters.UserID > 0 && r.UserID != filters.UserID {
			continue
		}
		if filters.APIKeyID > 0 && r.APIKeyID != filters.APIKeyID {
			continue
		}
		if filters.Stream != nil && r.Stream != *filters.Stream {
			continue
		}
		if filters.AccountID > 0 {
			matched := false
			for _, rd := range r.Rounds {
				if rd.AccountID != nil && *rd.AccountID == filters.AccountID {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		out = append(out, *r)
	}
	return out, &pagination.PaginationResult{Total: int64(len(out)), Page: params.Page, PageSize: params.Limit()}, nil
}

func (m *memOpenRouterRepo) GetByID(_ context.Context, id int64) (*service.OpenRouterRequestRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.records {
		if r.ID == id {
			cp := *r
			cp.Rounds = append([]service.OpenRouterRequestRound(nil), r.Rounds...)
			return &cp, nil
		}
	}
	return nil, service.ErrOpenRouterRequestNotFound
}

func (m *memOpenRouterRepo) ListForExportBatch(_ context.Context, filters service.OpenRouterRequestListFilters, beforeID int64, limit int) ([]service.OpenRouterRequestRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastExportFilters = filters
	out := make([]service.OpenRouterRequestRecord, 0, limit)
	for i := len(m.records) - 1; i >= 0; i-- {
		r := m.records[i]
		if beforeID > 0 && r.ID >= beforeID {
			continue
		}
		if filters.UserID > 0 && r.UserID != filters.UserID {
			continue
		}
		if filters.Stream != nil && r.Stream != *filters.Stream {
			continue
		}
		if filters.AccountID > 0 {
			matched := false
			for _, rd := range r.Rounds {
				if rd.AccountID != nil && *rd.AccountID == filters.AccountID {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		cp := *r
		cp.Rounds = append([]service.OpenRouterRequestRound(nil), r.Rounds...)
		out = append(out, cp)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (m *memOpenRouterRepo) CleanExpiredDebugPayloads(_ context.Context, _ time.Time, _ int) (int64, error) {
	return 0, nil
}

func (m *memOpenRouterRepo) ReconcileOrphanedUsageLogs(_ context.Context, _ time.Time, _, _ time.Duration, _ int) (int, error) {
	return 0, nil
}

func TestOpenRouterRequestLog_MultiRoundLogicalAggregationAndFailoverExclusion(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := &memOpenRouterRepo{}
	orSvc := service.NewOpenRouterRequestService(repo, nil)

	rawReq := []byte(`{"model":"openai/gpt-5","messages":[{"role":"user","content":"return name"}],"response_format":{"type":"json_schema","json_schema":{"name":"person","strict":true,"schema":{"type":"object","properties":{"name":{"type":"string"}},"required":["name"],"additionalProperties":false}}}}`)
	sanitized, err := openrouter.SanitizeChatCompletionsRequest(rawReq)
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(rawReq))

	var roundNum int
	var mandatoryCalled bool
	mult := 0.8
	adapter := openRouterPlatformAdapter{
		openRouterRequestService: orSvc,
		apiKey: &service.APIKey{
			ID:                           11,
			UserID:                       7,
			OpenRouterCompat:             true,
			OpenRouterSchemaMaxRetries:   2,
			OpenRouterDebugLogging:       true,
			OpenRouterDebugRetentionDays: 14,
		},
		subject:        middleware2.AuthSubject{UserID: 7},
		reqModel:       "openai/gpt-5",
		rawRequestBody: rawReq,
		requestStart:   time.Now().Add(-50 * time.Millisecond),
		submitMandatoryTask: func(parent context.Context, task service.UsageRecordTask) {
			mandatoryCalled = true
			// Execute synchronously simulating pool-overflow inline fallback
			task(context.Background())
		},
		errorWriter: func(c *gin.Context, status int, errType, message string) {
			c.JSON(status, gin.H{"error": gin.H{"type": errType, "message": message}})
		},
		runRound: func(c *gin.Context, roundBody []byte) openRouterRoundOutcome {
			ctx := c.Request.Context()
			require.NotEmpty(t, openRouterRequestUIDFromContext(ctx))
			if roundNum == 0 {
				// Simulate intra-round failover: attempt 1 fails with 429, attempt 2 succeeds with invalid schema JSON
				req1, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://fail-node.internal/v1/responses", bytes.NewReader([]byte(`{"model":"gpt-5-fail"}`)))
				service.ObserveOpenRouterUpstreamRequest(ctx, req1, nil)
				service.ObserveOpenRouterUpstreamError(ctx, 429, []byte(`{"error":{"message":"rate limit"}}`))

				req2, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://good-node.internal/v1/responses", bytes.NewReader([]byte(`{"model":"gpt-5-up","prompt_cache_key":"secret-pc","messages":[{"role":"user","content":"r0"}]}`)))
				service.ObserveOpenRouterUpstreamRequest(ctx, req2, nil)

				c.Writer.Header().Set("Content-Type", "application/json")
				c.Writer.WriteHeader(http.StatusOK)
				_, _ = c.Writer.Write([]byte(`{"id":"c0","object":"chat.completion","model":"gpt-5-up","choices":[{"index":0,"message":{"role":"assistant","content":"not valid json yet"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120}}`))
				roundNum++
				return openRouterRoundOutcome{
					AccountID:   201,
					AccountName: "prod-acct-A",
					Platform:    "openai",
					Settlement: &service.UsageSettlementResult{
						BillingRequestID:      "base:or-r0",
						Applied:               true,
						Billed:                true,
						ActualCostDecimal:     decimal.RequireFromString("0.015"),
						ActualCost:            0.015,
						InputTokens:           100,
						OutputTokens:          20,
						StandardCost:          0.01,
						AccountRateMultiplier: &mult,
						AccountCost:           0.008,
						DurationMs:            300,
						UpstreamModel:         "gpt-5-up",
					},
				}
			}
			// Round 1 repair succeeds
			req3, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://good-node.internal/v1/responses", bytes.NewReader([]byte(`{"model":"gpt-5-up","messages":[{"role":"user","content":"r1 repair"}]}`)))
			service.ObserveOpenRouterUpstreamRequest(ctx, req3, nil)

			c.Writer.Header().Set("Content-Type", "application/json")
			c.Writer.WriteHeader(http.StatusOK)
			_, _ = c.Writer.Write([]byte(`{"id":"c1","object":"chat.completion","model":"gpt-5-up","choices":[{"index":0,"message":{"role":"assistant","content":"{\"name\":\"Ada\"}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":150,"completion_tokens":15,"total_tokens":165}}`))
			roundNum++
			return openRouterRoundOutcome{
				AccountID:   201,
				AccountName: "prod-acct-A",
				Platform:    "openai",
				Settlement: &service.UsageSettlementResult{
					BillingRequestID:      "base:or-r1",
					Applied:               true,
					Billed:                true,
					ActualCostDecimal:     decimal.RequireFromString("0.020"),
					ActualCost:            0.020,
					InputTokens:           150,
					OutputTokens:          15,
					StandardCost:          0.015,
					AccountRateMultiplier: &mult,
					AccountCost:           0.012,
					DurationMs:            250,
					UpstreamModel:         "gpt-5-up",
				},
			}
		},
	}

	runOpenRouterChatCompletions(c, sanitized, adapter)
	require.Equal(t, http.StatusOK, w.Code)
	require.True(t, mandatoryCalled, "must persist via submitMandatoryTask")
	require.Equal(t, int64(0), orSvc.DebugBudget().Used(), "debug budget must return to 0 after async handoff completes")

	require.Len(t, repo.records, 1)
	rec := repo.records[0]
	require.Equal(t, 2, rec.RoundCount, "must record only 2 logical rounds, excluding intra-round failover attempt")
	require.Len(t, rec.Rounds, 2)
	require.True(t, rec.StructuredOutput)
	require.Equal(t, "json_schema", rec.ResponseFormatType)
	require.True(t, rec.DebugLogged)
	require.NotNil(t, rec.DebugExpiresAt)
	require.Equal(t, 250, rec.TotalInputTokens)
	require.Equal(t, 35, rec.TotalOutputTokens)
	require.InDelta(t, 0.035, rec.TotalActualCost, 1e-9)
	require.InDelta(t, 0.025, rec.TotalStandardCost, 1e-9)
	require.InDelta(t, 0.020, rec.TotalAccountCost, 1e-9)

	// Stage ① ② ③ ④ captured
	require.NotNil(t, rec.ClientRequestBody)
	require.Contains(t, *rec.ClientRequestBody, `"json_schema"`)
	require.NotNil(t, rec.ClientResponseBody)
	require.Contains(t, *rec.ClientResponseBody, `Ada`)
	require.NotNil(t, rec.Rounds[0].UpstreamRequestBody)
	require.Contains(t, *rec.Rounds[0].UpstreamRequestBody, "gpt-5-up")
	require.NotContains(t, *rec.Rounds[0].UpstreamRequestBody, "gpt-5-fail", "failed intra-round attempt must be overwritten")
	require.Equal(t, service.OpenRouterRoundStatusValidationFailed, rec.Rounds[0].Status)
	require.NotNil(t, rec.Rounds[0].ValidationSummary)
	require.Equal(t, service.OpenRouterRoundStatusCompleted, rec.Rounds[1].Status)
}

func TestOpenRouterRequestLog_ZeroUpstreamAttemptsNotRecorded(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := &memOpenRouterRepo{}
	orSvc := service.NewOpenRouterRequestService(repo, nil)

	rawReq := []byte(`{"model":"openai/gpt-5","messages":[{"role":"user","content":"hi"}]}`)
	sanitized, err := openrouter.SanitizeChatCompletionsRequest(rawReq)
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(rawReq))

	adapter := openRouterPlatformAdapter{
		openRouterRequestService: orSvc,
		apiKey: &service.APIKey{
			ID:                     11,
			UserID:                 7,
			OpenRouterCompat:       true,
			OpenRouterDebugLogging: true,
		},
		subject:        middleware2.AuthSubject{UserID: 7},
		reqModel:       "openai/gpt-5",
		rawRequestBody: rawReq,
		errorWriter: func(c *gin.Context, status int, errType, message string) {
			c.JSON(status, gin.H{"error": gin.H{"type": errType, "message": message}})
		},
		runRound: func(c *gin.Context, roundBody []byte) openRouterRoundOutcome {
			// Fail before any upstream call (e.g., no available accounts)
			return openRouterRoundOutcome{ForwardErr: errors.New("no available accounts")}
		},
	}

	runOpenRouterChatCompletions(c, sanitized, adapter)
	require.Empty(t, repo.records, "0-upstream-attempt failure must NEVER be recorded in openrouter_requests")
	require.Equal(t, int64(0), orSvc.DebugBudget().Used(), "debug budget must be released to 0")
}

func TestOpenRouterRequestLog_StreamingAssemblesAndReleasesBudget(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := &memOpenRouterRepo{}
	orSvc := service.NewOpenRouterRequestService(repo, nil)

	rawReq := []byte(`{"model":"openai/gpt-5","stream":true,"messages":[{"role":"user","content":"stream"}]}`)
	sanitized, err := openrouter.SanitizeChatCompletionsRequest(rawReq)
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(rawReq))

	adapter := openRouterPlatformAdapter{
		openRouterRequestService: orSvc,
		apiKey: &service.APIKey{
			ID:                     12,
			UserID:                 7,
			OpenRouterCompat:       true,
			OpenRouterDebugLogging: true,
		},
		subject:        middleware2.AuthSubject{UserID: 7},
		reqModel:       "openai/gpt-5",
		rawRequestBody: rawReq,
		submitMandatoryTask: func(_ context.Context, task service.UsageRecordTask) {
			task(context.Background())
		},
		runRound: func(c *gin.Context, roundBody []byte) openRouterRoundOutcome {
			ctx := c.Request.Context()
			req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.openai.com/v1/responses", bytes.NewReader([]byte(`{"model":"gpt-5","stream":true}`)))
			service.ObserveOpenRouterUpstreamRequest(ctx, req, nil)
			c.Writer.Header().Set("Content-Type", "text/event-stream")
			c.Writer.WriteHeader(http.StatusOK)
			_, _ = c.Writer.Write([]byte("data: {\"id\":\"s1\",\"model\":\"gpt-5\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Hel\"}}]}\n\n"))
			_, _ = c.Writer.Write([]byte("data: {\"id\":\"s1\",\"model\":\"gpt-5\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"lo!\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}}\n\n"))
			_, _ = c.Writer.Write([]byte("data: [DONE]\n\n"))
			return openRouterRoundOutcome{
				AccountID:              301,
				AccountName:            "stream-acct",
				Platform:               "openai",
				StreamVerifiedComplete: true,
				Settlement: &service.UsageSettlementResult{
					Applied:           true,
					ActualCostDecimal: decimal.RequireFromString("0.005"),
					ActualCost:        0.005,
					InputTokens:       10,
					OutputTokens:      2,
				},
			}
		},
	}

	runOpenRouterChatCompletions(c, sanitized, adapter)
	require.Equal(t, int64(0), orSvc.DebugBudget().Used())
	require.Len(t, repo.records, 1)
	rec := repo.records[0]
	require.True(t, rec.Stream)
	require.NotNil(t, rec.ClientResponseBody)
	require.Contains(t, *rec.ClientResponseBody, `"chat.completion"`)
	require.Contains(t, *rec.ClientResponseBody, `"Hello!"`)
	require.NotNil(t, rec.Rounds[0].UpstreamResponseBody)
	require.Contains(t, *rec.Rounds[0].UpstreamResponseBody, `"Hello!"`)
}

func TestOpenRouterRequestLog_StreamingHTTP200SSEErrorEvents(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("immediate HTTP 200 SSE error event preserves raw upstream error in stage 3 and matches client response in stage 4", func(t *testing.T) {
		repo := &memOpenRouterRepo{}
		orSvc := service.NewOpenRouterRequestService(repo, nil)

		rawReq := []byte(`{"model":"openai/gpt-5","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		sanitized, err := openrouter.SanitizeChatCompletionsRequest(rawReq)
		require.NoError(t, err)

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(rawReq))

		sseErrLine := "data: {\"error\":{\"type\":\"overloaded_error\",\"message\":\"Account stream-acct on https://secret-upstream.example/v1/responses failed for gpt-5-internal\",\"metadata\":{\"vendor_secret\":\"leaked\"}}}\n\n"
		adapter := openRouterPlatformAdapter{
			openRouterRequestService: orSvc,
			apiKey: &service.APIKey{
				ID:                     13,
				UserID:                 7,
				OpenRouterCompat:       true,
				OpenRouterDebugLogging: true,
			},
			subject:        middleware2.AuthSubject{UserID: 7},
			reqModel:       "openai/gpt-5",
			rawRequestBody: rawReq,
			submitMandatoryTask: func(_ context.Context, task service.UsageRecordTask) {
				task(context.Background())
			},
			runRound: func(c *gin.Context, _ []byte) openRouterRoundOutcome {
				ctx := c.Request.Context()
				req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://secret-upstream.example/v1/responses", bytes.NewReader([]byte(`{"model":"gpt-5-internal","stream":true}`)))
				service.ObserveOpenRouterUpstreamRequest(ctx, req, nil)
				c.Writer.Header().Set("Content-Type", "text/event-stream")
				c.Writer.WriteHeader(http.StatusOK)
				_, _ = c.Writer.Write([]byte(sseErrLine))
				return openRouterRoundOutcome{
					AccountID:     302,
					AccountName:   "stream-acct",
					Platform:      "openai",
					UpstreamModel: "gpt-5-internal",
				}
			},
		}

		runOpenRouterChatCompletions(c, sanitized, adapter)
		require.Equal(t, int64(0), orSvc.DebugBudget().Used(), "debug budget must return to 0")
		require.Len(t, repo.records, 1)

		rec := repo.records[0]
		require.Equal(t, http.StatusOK, rec.HTTPStatus)
		require.Equal(t, service.OpenRouterTerminalUpstreamError, rec.TerminalType)
		require.Len(t, rec.Rounds, 1)
		require.Equal(t, service.OpenRouterRoundStatusUpstreamError, rec.Rounds[0].Status)

		// Stage ③ must contain the raw upstream SSE error event, NOT an empty {"choices":[]} completion
		require.NotNil(t, rec.Rounds[0].UpstreamResponseBody)
		upResp := *rec.Rounds[0].UpstreamResponseBody
		require.Contains(t, upResp, `"overloaded_error"`)
		require.Contains(t, upResp, `"vendor_secret"`)
		require.NotContains(t, upResp, `"choices":[]`)

		// Stage ④ must match the client-returned SSE error event
		require.NotNil(t, rec.ClientResponseBody)
		require.Equal(t, w.Body.String(), *rec.ClientResponseBody)
		require.Contains(t, *rec.ClientResponseBody, `"overloaded_error"`)

		// Role isolation: admin sees full raw error; user sees redacted error without vendor metadata/account/endpoint
		adminDTO := dto.AdminOpenRouterRequestDetailFromService(rec)
		require.NotNil(t, adminDTO.Rounds[0].UpstreamResponseBody)
		require.Contains(t, *adminDTO.Rounds[0].UpstreamResponseBody, "vendor_secret")

		userDTO := dto.UserOpenRouterRequestDetailFromService(rec)
		require.NotNil(t, userDTO.Rounds[0].UpstreamResponseBody)
		userUpResp := *userDTO.Rounds[0].UpstreamResponseBody
		require.Contains(t, userUpResp, "overloaded_error")
		require.NotContains(t, userUpResp, "vendor_secret")
		require.NotContains(t, userUpResp, "stream-acct")
		require.NotContains(t, userUpResp, "secret-upstream.example")
		require.NotContains(t, userUpResp, "gpt-5-internal")
		require.Contains(t, userUpResp, "openai/gpt-5")
	})

	t.Run("mid-stream HTTP 200 SSE error event after partial content preserves both content and error", func(t *testing.T) {
		repo := &memOpenRouterRepo{}
		orSvc := service.NewOpenRouterRequestService(repo, nil)

		rawReq := []byte(`{"model":"openai/gpt-5","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		sanitized, err := openrouter.SanitizeChatCompletionsRequest(rawReq)
		require.NoError(t, err)

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(rawReq))

		adapter := openRouterPlatformAdapter{
			openRouterRequestService: orSvc,
			apiKey: &service.APIKey{
				ID:                     14,
				UserID:                 7,
				OpenRouterCompat:       true,
				OpenRouterDebugLogging: true,
			},
			subject:        middleware2.AuthSubject{UserID: 7},
			reqModel:       "openai/gpt-5",
			rawRequestBody: rawReq,
			submitMandatoryTask: func(_ context.Context, task service.UsageRecordTask) {
				task(context.Background())
			},
			runRound: func(c *gin.Context, _ []byte) openRouterRoundOutcome {
				ctx := c.Request.Context()
				req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://secret-upstream.example/v1/responses", bytes.NewReader([]byte(`{"model":"gpt-5-internal","stream":true}`)))
				service.ObserveOpenRouterUpstreamRequest(ctx, req, nil)
				c.Writer.Header().Set("Content-Type", "text/event-stream")
				c.Writer.WriteHeader(http.StatusOK)
				_, _ = c.Writer.Write([]byte("data: {\"id\":\"s2\",\"model\":\"gpt-5-internal\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Partial reply\"}}]}\n\n"))
				_, _ = c.Writer.Write([]byte("data: {\"error\":{\"type\":\"server_error\",\"message\":\"stream dropped on stream-acct\",\"metadata\":{\"internal_node\":\"node-9\"}}}\n\n"))
				return openRouterRoundOutcome{
					AccountID:     303,
					AccountName:   "stream-acct",
					Platform:      "openai",
					UpstreamModel: "gpt-5-internal",
				}
			},
		}

		runOpenRouterChatCompletions(c, sanitized, adapter)
		require.Equal(t, int64(0), orSvc.DebugBudget().Used())
		require.Len(t, repo.records, 1)

		rec := repo.records[0]
		require.Equal(t, service.OpenRouterTerminalUpstreamError, rec.TerminalType)
		require.NotNil(t, rec.Rounds[0].UpstreamResponseBody)
		require.Contains(t, *rec.Rounds[0].UpstreamResponseBody, "Partial reply")
		require.Contains(t, *rec.Rounds[0].UpstreamResponseBody, "server_error")
		require.Contains(t, *rec.Rounds[0].UpstreamResponseBody, "internal_node")

		require.NotNil(t, rec.ClientResponseBody)
		require.Contains(t, *rec.ClientResponseBody, "Partial reply")
		require.Contains(t, *rec.ClientResponseBody, "server_error")

		// User redaction keeps partial content and scrubs upstream metadata/account
		userDTO := dto.UserOpenRouterRequestDetailFromService(rec)
		require.NotNil(t, userDTO.Rounds[0].UpstreamResponseBody)
		userUpResp := *userDTO.Rounds[0].UpstreamResponseBody
		require.Contains(t, userUpResp, "Partial reply")
		require.Contains(t, userUpResp, "server_error")
		require.Contains(t, userUpResp, "openai/gpt-5")
		require.NotContains(t, userUpResp, "internal_node")
		require.NotContains(t, userUpResp, "stream-acct")
	})

	t.Run("HTTP 429 non-SSE streaming error still captures upstream error in stage 3 and client error in stage 4", func(t *testing.T) {
		repo := &memOpenRouterRepo{}
		orSvc := service.NewOpenRouterRequestService(repo, nil)

		rawReq := []byte(`{"model":"openai/gpt-5","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		sanitized, err := openrouter.SanitizeChatCompletionsRequest(rawReq)
		require.NoError(t, err)

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(rawReq))

		adapter := openRouterPlatformAdapter{
			openRouterRequestService: orSvc,
			apiKey: &service.APIKey{
				ID:                     15,
				UserID:                 7,
				OpenRouterCompat:       true,
				OpenRouterDebugLogging: true,
			},
			subject:        middleware2.AuthSubject{UserID: 7},
			reqModel:       "openai/gpt-5",
			rawRequestBody: rawReq,
			submitMandatoryTask: func(_ context.Context, task service.UsageRecordTask) {
				task(context.Background())
			},
			runRound: func(c *gin.Context, _ []byte) openRouterRoundOutcome {
				ctx := c.Request.Context()
				req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://secret-upstream.example/v1/responses", bytes.NewReader([]byte(`{"model":"gpt-5-internal","stream":true}`)))
				service.ObserveOpenRouterUpstreamRequest(ctx, req, nil)
				service.ObserveOpenRouterUpstreamError(ctx, http.StatusTooManyRequests, []byte(`{"error":{"type":"rate_limit_error","message":"raw upstream 429"}}`))
				c.Writer.Header().Set("Content-Type", "application/json")
				c.Writer.WriteHeader(http.StatusTooManyRequests)
				_, _ = c.Writer.Write([]byte(`{"error":{"type":"rate_limit_error","message":"client 429"}}`))
				return openRouterRoundOutcome{
					AccountID:  304,
					ForwardErr: errors.New("upstream 429"),
				}
			},
		}

		runOpenRouterChatCompletions(c, sanitized, adapter)
		require.Equal(t, int64(0), orSvc.DebugBudget().Used())
		require.Len(t, repo.records, 1)
		rec := repo.records[0]
		require.Equal(t, http.StatusTooManyRequests, rec.HTTPStatus)
		require.NotNil(t, rec.Rounds[0].UpstreamResponseBody)
		require.Contains(t, *rec.Rounds[0].UpstreamResponseBody, "raw upstream 429")
		require.NotNil(t, rec.ClientResponseBody)
		require.Contains(t, *rec.ClientResponseBody, "client 429")
	})
}

func TestOpenRouterUsageHandlers_RoleIsolationRedactionAndExport(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := &memOpenRouterRepo{}
	orSvc := service.NewOpenRouterRequestService(repo, nil)

	accID := int64(42)
	accName := "secret-oauth-acc-01"
	plat := "anthropic"
	upModel := "claude-sonnet-4-6-internal"
	upEndpoint := "https://secret-upstream.example/v1/messages"
	mult := 0.75
	cReq := `{"model":"anthropic/claude-sonnet-4.6","messages":[{"role":"user","content":"hi"}]}`
	cResp := `{"error":{"message":"upstream failure"}}`
	upReq := `{"model":"claude-sonnet-4-6-internal","prompt_cache_key":"pc_secret","metadata":{"user_id":"u_hash"},"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1;"},{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude."},{"type":"text","text":"Be concise"}],"messages":[{"role":"user","content":"hi"}]}`
	upResp := `{"error":{"type":"rate_limit","code":"429","message":"secret-oauth-acc-01 failed at https://secret-upstream.example/v1/messages for claude-sonnet-4-6-internal with sk-abc123456789","metadata":{"vendor_secret":"leaked"}}}`

	require.NoError(t, orSvc.Create(context.Background(), &service.OpenRouterRequestRecord{
		RequestUID:         "uid-role-test",
		UserID:             10,
		APIKeyID:           20,
		RequestedModel:     "anthropic/claude-sonnet-4.6",
		RoundCount:         1,
		HTTPStatus:         429,
		TerminalType:       service.OpenRouterTerminalUpstreamError,
		TotalStandardCost:  0.10,
		TotalActualCost:    0.15,
		TotalAccountCost:   0.075,
		DebugLogged:        true,
		ClientRequestBody:  &cReq,
		ClientResponseBody: &cResp,
		Rounds: []service.OpenRouterRequestRound{
			{
				RoundIndex:            0,
				RoundKind:             service.OpenRouterRoundKindInitial,
				AccountID:             &accID,
				AccountName:           &accName,
				Platform:              &plat,
				UpstreamModel:         &upModel,
				UpstreamEndpoint:      &upEndpoint,
				HTTPStatus:            429,
				Status:                service.OpenRouterRoundStatusUpstreamError,
				StandardCost:          0.10,
				ActualCost:            0.15,
				AccountRateMultiplier: &mult,
				AccountCost:           0.075,
				UpstreamRequestBody:   &upReq,
				UpstreamResponseBody:  &upResp,
			},
		},
	}))

	userH := NewUsageHandler(nil, nil, nil, nil)
	userH.SetOpenRouterRequestService(orSvc)
	adminH := adminhandler.NewUsageHandler(nil, nil, nil, nil)
	adminH.SetOpenRouterRequestService(orSvc)

	// 1. User detail: strictly redacted & no admin cost/upstream fields
	wUser := httptest.NewRecorder()
	cUser, _ := gin.CreateTestContext(wUser)
	cUser.Request = httptest.NewRequest(http.MethodGet, "/api/v1/usage/openrouter/1", nil)
	cUser.Params = gin.Params{{Key: "id", Value: "1"}}
	cUser.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 10})
	userH.GetOpenRouterByID(cUser)
	require.Equal(t, http.StatusOK, wUser.Code)
	userBody := wUser.Body.String()
	require.NotContains(t, userBody, "total_standard_cost")
	require.NotContains(t, userBody, "total_account_cost")
	require.NotContains(t, userBody, "account_rate_multiplier")
	require.NotContains(t, userBody, "secret-oauth-acc-01")
	require.NotContains(t, userBody, "secret-upstream.example")
	require.NotContains(t, userBody, "claude-sonnet-4-6-internal")
	require.NotContains(t, userBody, "x-anthropic-billing-header")
	require.NotContains(t, userBody, "prompt_cache_key")
	require.NotContains(t, userBody, "vendor_secret")
	require.NotContains(t, userBody, "sk-abc123456789")
	require.Contains(t, userBody, "Be concise")
	require.Contains(t, userBody, "total_actual_cost")

	// 2. Other user forbidden / 404
	wOther := httptest.NewRecorder()
	cOther, _ := gin.CreateTestContext(wOther)
	cOther.Request = httptest.NewRequest(http.MethodGet, "/api/v1/usage/openrouter/1", nil)
	cOther.Params = gin.Params{{Key: "id", Value: "1"}}
	cOther.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 999})
	userH.GetOpenRouterByID(cOther)
	require.Equal(t, http.StatusNotFound, wOther.Code)

	// 3. Admin detail: full unredacted payloads + cost & account metadata
	wAdmin := httptest.NewRecorder()
	cAdmin, _ := gin.CreateTestContext(wAdmin)
	cAdmin.Request = httptest.NewRequest(http.MethodGet, "/api/v1/admin/usage/openrouter/1", nil)
	cAdmin.Params = gin.Params{{Key: "id", Value: "1"}}
	adminH.GetOpenRouterByID(cAdmin)
	require.Equal(t, http.StatusOK, wAdmin.Code)
	adminBody := wAdmin.Body.String()
	require.Contains(t, adminBody, "total_standard_cost")
	require.Contains(t, adminBody, "total_account_cost")
	require.Contains(t, adminBody, "secret-oauth-acc-01")
	require.Contains(t, adminBody, "secret-upstream.example")
	require.Contains(t, adminBody, "vendor_secret")

	// 4. Streaming batch exports
	wUserExp := httptest.NewRecorder()
	cUserExp, _ := gin.CreateTestContext(wUserExp)
	cUserExp.Request = httptest.NewRequest(http.MethodGet, "/api/v1/usage/openrouter/export", nil)
	cUserExp.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 10})
	userH.ExportOpenRouter(cUserExp)
	require.Equal(t, http.StatusOK, wUserExp.Code)
	var expPayload map[string]any
	require.NoError(t, json.Unmarshal(wUserExp.Body.Bytes(), &expPayload))
	require.Equal(t, "user", expPayload["role"])
	require.EqualValues(t, 1, expPayload["count"])
	require.NotContains(t, wUserExp.Body.String(), "vendor_secret")
	require.NotContains(t, wUserExp.Body.String(), "total_account_cost")

	wAdminExp := httptest.NewRecorder()
	cAdminExp, _ := gin.CreateTestContext(wAdminExp)
	cAdminExp.Request = httptest.NewRequest(http.MethodGet, "/api/v1/admin/usage/openrouter/export", nil)
	adminH.ExportOpenRouter(cAdminExp)
	require.Equal(t, http.StatusOK, wAdminExp.Code)
	require.Contains(t, wAdminExp.Body.String(), "vendor_secret")
	require.Contains(t, wAdminExp.Body.String(), "total_account_cost")
}

func TestAPIKeyHandler_RejectsUserMutationOfOpenRouterDebugFields(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewAPIKeyHandler(nil)

	t.Run("Create rejects openrouter_debug_logging", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/keys", bytes.NewReader([]byte(`{"name":"k1","openrouter_debug_logging":true}`)))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 5})
		h.Create(c)
		require.Equal(t, http.StatusForbidden, w.Code)
	})

	t.Run("Update rejects openrouter_debug_retention_days", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPut, "/api/v1/keys/1", bytes.NewReader([]byte(`{"openrouter_debug_retention_days":30}`)))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Params = gin.Params{{Key: "id", Value: "1"}}
		c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 5})
		h.Update(c)
		require.Equal(t, http.StatusForbidden, w.Code)
	})

	t.Run("DTO isolates admin-only debug fields from user mapper", func(t *testing.T) {
		src := &service.APIKey{
			ID:                           1,
			UserID:                       5,
			Name:                         "k1",
			OpenRouterCompat:             true,
			OpenRouterDebugLogging:       true,
			OpenRouterDebugRetentionDays: 30,
		}
		userDTO := dto.APIKeyFromService(src)
		rawUser, err := json.Marshal(userDTO)
		require.NoError(t, err)
		require.NotContains(t, string(rawUser), "openrouter_debug_logging")
		require.NotContains(t, string(rawUser), "openrouter_debug_retention_days")

		adminDTO := dto.AdminAPIKeyFromService(src)
		rawAdmin, err := json.Marshal(adminDTO)
		require.NoError(t, err)
		require.Contains(t, string(rawAdmin), `"openrouter_debug_logging":true`)
		require.Contains(t, string(rawAdmin), `"openrouter_debug_retention_days":30`)
	})
}

type stubUsageLogListRepo struct {
	service.UsageLogRepository
	lastFilters usagestats.UsageLogFilters
}

func (s *stubUsageLogListRepo) ListWithFilters(_ context.Context, params pagination.PaginationParams, filters usagestats.UsageLogFilters) ([]service.UsageLog, *pagination.PaginationResult, error) {
	s.lastFilters = filters
	return []service.UsageLog{}, &pagination.PaginationResult{Page: params.Page, PageSize: params.Limit()}, nil
}

func TestUsageHandlers_RegularListExcludesOpenRouter(t *testing.T) {
	gin.SetMode(gin.TestMode)
	usageRepo := &stubUsageLogListRepo{}
	usageSvc := service.NewUsageService(usageRepo, nil, nil, nil)

	userH := NewUsageHandler(usageSvc, nil, nil, nil)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/usage", nil)
	c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 7})
	userH.List(c)
	require.Equal(t, http.StatusOK, w.Code)
	require.True(t, usageRepo.lastFilters.ExcludeOpenRouter, "user regular usage list must set ExcludeOpenRouter=true")

	usageRepo.lastFilters = usagestats.UsageLogFilters{}
	adminH := adminhandler.NewUsageHandler(usageSvc, nil, nil, nil)
	w2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(w2)
	c2.Request = httptest.NewRequest(http.MethodGet, "/api/v1/admin/usage", nil)
	adminH.List(c2)
	require.Equal(t, http.StatusOK, w2.Code)
	require.True(t, usageRepo.lastFilters.ExcludeOpenRouter, "admin regular usage list must set ExcludeOpenRouter=true")
}

func TestOpenRouterUsageHandlers_FilterParsingAndUserAccountIsolation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := &memOpenRouterRepo{}
	orSvc := service.NewOpenRouterRequestService(repo, nil)

	acc1 := int64(101)
	acc2 := int64(202)
	require.NoError(t, orSvc.Create(context.Background(), &service.OpenRouterRequestRecord{
		RequestUID:     "uid-stream-acc1",
		UserID:         10,
		APIKeyID:       20,
		RequestedModel: "openai/gpt-4o",
		Stream:         true,
		RoundCount:     1,
		HTTPStatus:     200,
		TerminalType:   service.OpenRouterTerminalCompleted,
		Rounds:         []service.OpenRouterRequestRound{{RoundIndex: 0, AccountID: &acc1}},
	}))
	require.NoError(t, orSvc.Create(context.Background(), &service.OpenRouterRequestRecord{
		RequestUID:     "uid-sync-acc2",
		UserID:         10,
		APIKeyID:       20,
		RequestedModel: "openai/gpt-4o",
		Stream:         false,
		RoundCount:     1,
		HTTPStatus:     200,
		TerminalType:   service.OpenRouterTerminalCompleted,
		Rounds:         []service.OpenRouterRequestRound{{RoundIndex: 0, AccountID: &acc2}},
	}))

	userH := NewUsageHandler(nil, nil, nil, nil)
	userH.SetOpenRouterRequestService(orSvc)
	adminH := adminhandler.NewUsageHandler(nil, nil, nil, nil)
	adminH.SetOpenRouterRequestService(orSvc)

	// Admin list parses account_id and stream=true
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/admin/usage/openrouter?account_id=101&stream=true", nil)
	adminH.ListOpenRouter(c)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, int64(101), repo.lastListFilters.AccountID)
	require.NotNil(t, repo.lastListFilters.Stream)
	require.True(t, *repo.lastListFilters.Stream)

	// Admin export parses account_id and stream=false
	w = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/admin/usage/openrouter/export?account_id=202&stream=false", nil)
	adminH.ExportOpenRouter(c)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, int64(202), repo.lastExportFilters.AccountID)
	require.NotNil(t, repo.lastExportFilters.Stream)
	require.False(t, *repo.lastExportFilters.Stream)
	var adminExp map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &adminExp))
	require.EqualValues(t, 1, adminExp["count"])

	// Admin rejects invalid account_id / stream
	w = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/admin/usage/openrouter?account_id=not-a-num", nil)
	adminH.ListOpenRouter(c)
	require.Equal(t, http.StatusBadRequest, w.Code)

	w = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/admin/usage/openrouter?stream=maybe", nil)
	adminH.ListOpenRouter(c)
	require.Equal(t, http.StatusBadRequest, w.Code)

	// User list parses stream=true and strictly ignores account_id
	w = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/usage/openrouter?account_id=999&stream=true", nil)
	c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 10})
	userH.ListOpenRouter(c)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, int64(0), repo.lastListFilters.AccountID, "user endpoint must never accept account_id")
	require.NotNil(t, repo.lastListFilters.Stream)
	require.True(t, *repo.lastListFilters.Stream)

	// User export parses stream=false and strictly ignores account_id
	w = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/usage/openrouter/export?account_id=101&stream=false", nil)
	c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 10})
	userH.ExportOpenRouter(c)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, int64(0), repo.lastExportFilters.AccountID, "user export must never accept account_id")
	require.NotNil(t, repo.lastExportFilters.Stream)
	require.False(t, *repo.lastExportFilters.Stream)
	var userExp map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &userExp))
	require.EqualValues(t, 1, userExp["count"])

	// User rejects invalid stream
	w = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/usage/openrouter?stream=nope", nil)
	c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 10})
	userH.ListOpenRouter(c)
	require.Equal(t, http.StatusBadRequest, w.Code)
}
