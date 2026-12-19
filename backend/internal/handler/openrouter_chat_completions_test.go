//go:build unit

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openrouter"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/securityaudit"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func newOpenRouterTestGinContext(method, path string, body []byte) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	c.Request = req
	return c, rec
}

func TestOpenRouterStreamWriter_TerminalStateMachine(t *testing.T) {
	t.Run("normal_stream_emits_authoritative_cost_and_strips_upstream_cost", func(t *testing.T) {
		_, rec := newOpenRouterTestGinContext(http.MethodPost, "/api/v1/chat/completions", nil)
		c, _ := gin.CreateTestContext(rec)
		sw := newOpenRouterStreamWriter(c.Writer, false, true)

		_, err := sw.Write([]byte("data: {\"id\":\"cmpl-1\",\"model\":\"gpt-4.1\",\"created\":1700000000,\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\",\"reasoning_content\":\"think\"},\"finish_reason\":null}]}\n\n"))
		require.NoError(t, err)
		_, err = sw.Write([]byte("data: {\"id\":\"cmpl-1\",\"model\":\"gpt-4.1\",\"created\":1700000000,\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"))
		require.NoError(t, err)
		// Upstream injects fake cost/total_cost in a usage-only chunk
		_, err = sw.Write([]byte("data: {\"id\":\"cmpl-1\",\"model\":\"gpt-4.1\",\"created\":1700000000,\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15,\"cost\":99.99,\"total_cost\":88.88,\"account_stats_cost\":44.44}}\n\n"))
		require.NoError(t, err)
		_, err = sw.Write([]byte("data: [DONE]\n\n"))
		require.NoError(t, err)

		// Before Finish, [DONE] must be held back.
		require.NotContains(t, rec.Body.String(), "[DONE]")
		// Content delta was already forwarded immediately with reasoning mirrored.
		require.Contains(t, rec.Body.String(), `"reasoning":"think"`)

		settlement := &service.UsageSettlementResult{
			Applied:           true,
			Billed:            true,
			ActualCostDecimal: decimal.RequireFromString("0.00007813"),
		}
		sw.Finish(nil, settlement, true, "gpt-4.1")

		out := rec.Body.String()
		require.Contains(t, out, `"cost":0.00007813`)
		require.NotContains(t, out, `99.99`)
		require.NotContains(t, out, `total_cost`)
		require.NotContains(t, out, `account_stats_cost`)
		require.True(t, strings.HasSuffix(out, "data: [DONE]\n\n"))
	})

	t.Run("upstream_missing_usage_synthesizes_zero_tokens_with_settled_cost", func(t *testing.T) {
		_, rec := newOpenRouterTestGinContext(http.MethodPost, "/api/v1/chat/completions", nil)
		c, _ := gin.CreateTestContext(rec)
		sw := newOpenRouterStreamWriter(c.Writer, true, true)

		_, err := sw.Write([]byte("data: {\"id\":\"cmpl-2\",\"model\":\"gpt-4.1\",\"created\":1700000001,\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\",\"reasoning_content\":\"secret\"},\"finish_reason\":\"stop\"}]}\n\n"))
		require.NoError(t, err)
		_, err = sw.Write([]byte("data: [DONE]\n\n"))
		require.NoError(t, err)

		sw.Finish(nil, &service.UsageSettlementResult{
			Applied:           true,
			ActualCostDecimal: decimal.RequireFromString("0.0012"),
		}, true, "gpt-4.1")

		out := rec.Body.String()
		require.NotContains(t, out, "secret")
		require.Contains(t, out, `"cost":0.0012`)
		require.Contains(t, out, `"prompt_tokens":0`)
		require.True(t, strings.HasSuffix(out, "data: [DONE]\n\n"))
	})

	t.Run("upstream_error_chunk_or_forward_error_never_fabricates_DONE", func(t *testing.T) {
		_, rec := newOpenRouterTestGinContext(http.MethodPost, "/api/v1/chat/completions", nil)
		c, _ := gin.CreateTestContext(rec)
		sw := newOpenRouterStreamWriter(c.Writer, false, true)

		_, err := sw.Write([]byte("data: {\"error\":{\"type\":\"cyber_policy\",\"message\":\"blocked\"}}\n\n"))
		require.NoError(t, err)
		sw.Finish(nil, &service.UsageSettlementResult{Applied: true, ActualCostDecimal: decimal.RequireFromString("0.5")}, true, "gpt-4.1")

		out := rec.Body.String()
		require.Contains(t, out, "cyber_policy")
		require.NotContains(t, out, "[DONE]")
		require.NotContains(t, out, `"cost"`)

		// Truncated stream with forward error also never fabricates [DONE]
		_, rec2 := newOpenRouterTestGinContext(http.MethodPost, "/api/v1/chat/completions", nil)
		c2, _ := gin.CreateTestContext(rec2)
		sw2 := newOpenRouterStreamWriter(c2.Writer, false, true)
		_, err = sw2.Write([]byte("data: {\"id\":\"cmpl-3\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"part\"}}]}\n\n"))
		require.NoError(t, err)
		sw2.Finish(errors.New("upstream EOF"), nil, false, "gpt-4.1")
		require.NotContains(t, rec2.Body.String(), "[DONE]")
	})
}

func TestOpenRouterOrchestrator_IncrementalPatchMultiRoundAggregationAndAccountSticky(t *testing.T) {
	reqBody := []byte(`{
		"model": "gpt-4.1",
		"stream": false,
		"usage": {"include": true},
		"messages": [{"role": "user", "content": "Return user profile"}],
		"response_format": {
			"type": "json_schema",
			"json_schema": {
				"name": "profile",
				"schema": {
					"type": "object",
					"required": ["id", "name", "age"],
					"properties": {
						"id": {"type": "integer"},
						"name": {"type": "string"},
						"age": {"type": "integer", "minimum": 18}
					}
				}
			}
		}
	}`)

	sanitized, err := openrouter.SanitizeChatCompletionsRequest(reqBody)
	require.NoError(t, err)

	c, rec := newOpenRouterTestGinContext(http.MethodPost, "/api/v1/chat/completions", reqBody)
	c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), ctxkey.ClientRequestID, "req-base"))

	var seenBodies []string
	var seenRequestIDs []string
	var seenPreferredIDs []int64
	roundCalls := 0

	adapter := openRouterPlatformAdapter{
		cfg: &config.Config{},
		apiKey: &service.APIKey{
			ID:                         1,
			UserID:                     10,
			OpenRouterCompat:           true,
			OpenRouterSchemaMaxRetries: 2,
			User:                       &service.User{ID: 10, Balance: 100},
		},
		subject: middleware2.AuthSubject{UserID: 10},
		errorWriter: func(c *gin.Context, status int, errType, msg string) {
			c.JSON(status, gin.H{"error": gin.H{"type": errType, "message": msg}})
		},
		runRound: func(c *gin.Context, roundBody []byte) openRouterRoundOutcome {
			roundCalls++
			seenBodies = append(seenBodies, string(roundBody))
			cid, _ := c.Request.Context().Value(ctxkey.ClientRequestID).(string)
			seenRequestIDs = append(seenRequestIDs, cid)

			// Read the real preferred account ID propagated via round context (0 on round 1, 777 on round 2)
			seenPreferredIDs = append(seenPreferredIDs, service.RequestPreferredAccountIDFromContext(c.Request.Context()))

			if roundCalls == 1 {
				// Round 1: valid 64-bit id + name, but age=12 violates minimum:18
				c.Data(http.StatusOK, "application/json", []byte(`{
					"id":"cmpl-r1","model":"gpt-4.1",
					"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"{\"id\":9007199254740993,\"name\":\"Alice\",\"age\":12}"}}],
					"usage":{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120,"cost":999,"total_cost":888}
				}`))
				return openRouterRoundOutcome{
					AccountID: 777,
					Settlement: &service.UsageSettlementResult{
						Applied:           true,
						Billed:            true,
						ActualCostDecimal: decimal.RequireFromString("0.00007813"),
					},
				}
			}

			// Round 2: returns minimal RFC 7396 patch fixing only age!
			c.Data(http.StatusOK, "application/json", []byte(`{
				"id":"cmpl-r2","model":"gpt-4.1",
				"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"{\"age\":25}"}}],
				"usage":{"prompt_tokens":150,"completion_tokens":10,"total_tokens":160,"account_stats_cost":12.34}
			}`))
			return openRouterRoundOutcome{
				AccountID: 777,
				Settlement: &service.UsageSettlementResult{
					Applied:           true,
					Billed:            true,
					ActualCostDecimal: decimal.RequireFromString("0.00002187"),
				},
			}
		},
	}

	runOpenRouterChatCompletions(c, sanitized, adapter)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, 2, roundCalls)
	require.Equal(t, []string{"req-base:or-r0", "req-base:or-r1"}, seenRequestIDs)
	require.Equal(t, []int64{0, 777}, seenPreferredIDs)

	// Verify append-only prefix preservation between round 0 and round 1
	var r0, r1 struct {
		Messages []json.RawMessage `json:"messages"`
	}
	require.NoError(t, json.Unmarshal([]byte(seenBodies[0]), &r0))
	require.NoError(t, json.Unmarshal([]byte(seenBodies[1]), &r1))
	require.Len(t, r0.Messages, 2) // injected system + user
	require.Len(t, r1.Messages, 4) // same 2 + assistant + repair user
	require.Equal(t, string(r0.Messages[0]), string(r1.Messages[0]))
	require.Equal(t, string(r0.Messages[1]), string(r1.Messages[1]))

	// Verify merged canonical lossless JSON preserved 64-bit id=9007199254740993 and aggregated usage + exact 8-scale cost!
	var resp map[string]any
	dec := json.NewDecoder(strings.NewReader(rec.Body.String()))
	dec.UseNumber()
	require.NoError(t, dec.Decode(&resp))
	content := resp["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"].(string)
	require.Equal(t, `{"id":9007199254740993,"name":"Alice","age":25}`, content)

	usage := resp["usage"].(map[string]any)
	require.Equal(t, json.Number("250"), usage["prompt_tokens"])
	require.Equal(t, json.Number("30"), usage["completion_tokens"])
	require.Equal(t, json.Number("280"), usage["total_tokens"])
	require.Equal(t, json.Number("0.0001"), usage["cost"]) // 0.00007813 + 0.00002187 = 0.0001
	require.NotContains(t, usage, "total_cost")
	require.NotContains(t, usage, "account_stats_cost")
}

func TestOpenRouterOrchestrator_NonRetryableSafetyRefusalContentFilterAndToolCalls(t *testing.T) {
	reqBody := []byte(`{
		"model": "gpt-4.1",
		"stream": false,
		"usage": {"include": true},
		"tools": [{"type": "function", "function": {"name": "lookup"}}],
		"messages": [{"role": "user", "content": "hi"}],
		"response_format": {
			"type": "json_schema",
			"json_schema": {"name": "s", "schema": {"type": "object", "required": ["x"], "properties": {"x": {"type": "integer"}}}}
		}
	}`)
	sanitized, err := openrouter.SanitizeChatCompletionsRequest(reqBody)
	require.NoError(t, err)

	cases := []struct {
		name     string
		upstream string
		contains string
	}{
		{
			name:     "refusal",
			upstream: `{"id":"r1","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":null,"refusal":"Policy refusal"}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`,
			contains: `"refusal":"Policy refusal"`,
		},
		{
			name:     "content_filter_empty",
			upstream: `{"id":"r2","choices":[{"index":0,"finish_reason":"content_filter","message":{"role":"assistant","content":""}}],"usage":{"prompt_tokens":10,"completion_tokens":0,"total_tokens":10}}`,
			contains: `"finish_reason":"content_filter"`,
		},
		{
			name:     "content_filter_with_partial_text",
			upstream: `{"id":"r3","choices":[{"index":0,"finish_reason":"content_filter","message":{"role":"assistant","content":"{\"x\": \"partial"}}],"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14}}`,
			contains: `"finish_reason":"content_filter"`,
		},
		{
			name:     "tool_calls_passthrough",
			upstream: `{"id":"r4","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}]}}],"usage":{"prompt_tokens":10,"completion_tokens":8,"total_tokens":18}}`,
			contains: `"tool_calls"`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := newOpenRouterTestGinContext(http.MethodPost, "/api/v1/chat/completions", reqBody)
			calls := 0
			adapter := openRouterPlatformAdapter{
				cfg:    &config.Config{},
				apiKey: &service.APIKey{ID: 1, UserID: 1, OpenRouterCompat: true, OpenRouterSchemaMaxRetries: 3, User: &service.User{ID: 1, Balance: 10}},
				errorWriter: func(c *gin.Context, status int, errType, msg string) {
					c.JSON(status, gin.H{"error": gin.H{"type": errType, "message": msg}})
				},
				runRound: func(c *gin.Context, _ []byte) openRouterRoundOutcome {
					calls++
					c.Data(http.StatusOK, "application/json", []byte(tc.upstream))
					return openRouterRoundOutcome{
						AccountID: 1,
						Settlement: &service.UsageSettlementResult{
							Applied:           true,
							Billed:            true,
							ActualCostDecimal: decimal.RequireFromString("0.0025"),
						},
					}
				},
			}
			runOpenRouterChatCompletions(c, sanitized, adapter)
			require.Equal(t, 1, calls, "must NOT retry %s", tc.name)
			require.Equal(t, http.StatusOK, rec.Code)
			require.Contains(t, rec.Body.String(), tc.contains)
			require.Contains(t, rec.Body.String(), `"cost":0.0025`)
		})
	}
}

func TestOpenRouterOrchestrator_RetriesExhausted422SecurityBlockAndBudgets(t *testing.T) {
	reqBody := []byte(`{
		"model": "gpt-4.1",
		"stream": false,
		"messages": [{"role": "user", "content": "hi"}],
		"response_format": {
			"type": "json_schema",
			"json_schema": {"name": "s", "schema": {"type": "object", "required": ["x"], "properties": {"x": {"type": "integer"}}}}
		}
	}`)
	sanitized, err := openrouter.SanitizeChatCompletionsRequest(reqBody)
	require.NoError(t, err)

	// 1. Retries exhausted (maxRetries=1 -> 2 rounds) returns HTTP 422 with validation_errors
	t.Run("retries_exhausted_returns_422", func(t *testing.T) {
		c, rec := newOpenRouterTestGinContext(http.MethodPost, "/api/v1/chat/completions", reqBody)
		calls := 0
		adapter := openRouterPlatformAdapter{
			cfg:    &config.Config{},
			apiKey: &service.APIKey{ID: 1, UserID: 1, OpenRouterCompat: true, OpenRouterSchemaMaxRetries: 1, User: &service.User{ID: 1, Balance: 10}},
			errorWriter: func(c *gin.Context, status int, errType, msg string) {
				c.JSON(status, gin.H{"error": gin.H{"type": errType, "message": msg}})
			},
			runRound: func(c *gin.Context, _ []byte) openRouterRoundOutcome {
				calls++
				c.Data(http.StatusOK, "application/json", []byte(`{"id":"r","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"{\"x\":\"not-int\"}"}}]}`))
				return openRouterRoundOutcome{AccountID: 1, Settlement: &service.UsageSettlementResult{Applied: true}}
			},
		}
		runOpenRouterChatCompletions(c, sanitized, adapter)
		require.Equal(t, 2, calls)
		require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
		require.Contains(t, rec.Body.String(), "schema_validation_error")
		require.Contains(t, rec.Body.String(), "/x")
	})

	// 2. Round 2 blocked by per-round security audit -> upstream receives ZERO second call
	t.Run("round2_security_audit_blocks_before_upstream", func(t *testing.T) {
		c, rec := newOpenRouterTestGinContext(http.MethodPost, "/api/v1/chat/completions", reqBody)
		calls := 0
		auditCalls := 0
		adapter := openRouterPlatformAdapter{
			cfg:    &config.Config{},
			apiKey: &service.APIKey{ID: 1, UserID: 1, OpenRouterCompat: true, OpenRouterSchemaMaxRetries: 2, User: &service.User{ID: 1, Balance: 10}},
			errorWriter: func(c *gin.Context, status int, errType, msg string) {
				c.JSON(status, gin.H{"error": gin.H{"type": errType, "message": msg}})
			},
			checkRoundSecurity: func(c *gin.Context, _ []byte) bool {
				auditCalls++
				c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"type": "content_policy_violation", "message": "blocked on repair round"}})
				return false
			},
			runRound: func(c *gin.Context, _ []byte) openRouterRoundOutcome {
				calls++
				c.Data(http.StatusOK, "application/json", []byte(`{"id":"r","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"{\"x\":\"bad\"}"}}]}`))
				return openRouterRoundOutcome{AccountID: 1, Settlement: &service.UsageSettlementResult{Applied: true}}
			},
		}
		runOpenRouterChatCompletions(c, sanitized, adapter)
		require.Equal(t, 1, calls, "upstream must receive zero second-round calls when security audit blocks")
		require.Equal(t, 1, auditCalls)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Contains(t, rec.Body.String(), "blocked on repair round")
	})

	// 3. Apply failure stops retrying immediately (zero second-round dispatch)
	t.Run("billing_apply_failure_stops_retrying", func(t *testing.T) {
		c, rec := newOpenRouterTestGinContext(http.MethodPost, "/api/v1/chat/completions", reqBody)
		calls := 0
		adapter := openRouterPlatformAdapter{
			cfg:    &config.Config{},
			apiKey: &service.APIKey{ID: 1, UserID: 1, OpenRouterCompat: true, OpenRouterSchemaMaxRetries: 2, User: &service.User{ID: 1, Balance: 10}},
			errorWriter: func(c *gin.Context, status int, errType, msg string) {
				c.JSON(status, gin.H{"error": gin.H{"type": errType, "message": msg}})
			},
			runRound: func(c *gin.Context, _ []byte) openRouterRoundOutcome {
				calls++
				c.Data(http.StatusOK, "application/json", []byte(`{"id":"r","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"{\"x\":\"bad\"}"}}]}`))
				return openRouterRoundOutcome{
					AccountID:  1,
					Settlement: &service.UsageSettlementResult{Applied: false},
					SettleErr:  errors.New("billing db unavailable"),
				}
			},
		}
		runOpenRouterChatCompletions(c, sanitized, adapter)
		require.Equal(t, 1, calls)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	})

	// 4. Shared ingress memory budget exhaustion returns 503 with Retry-After vs single body > max returns 413
	t.Run("memory_budget_503_vs_413", func(t *testing.T) {
		tinyBudget := pkghttputil.NewBodyMemoryBudget(16)
		ctx, rel := pkghttputil.WithRequestBodyMemoryBudget(context.Background(), tinyBudget)
		defer rel()
		c, _ := newOpenRouterTestGinContext(http.MethodPost, "/api/v1/chat/completions", reqBody)
		c.Request = c.Request.WithContext(ctx)
		_, _, status, _, _ := prepareOpenRouterChatRequest(c, &config.Config{}, reqBody)
		require.Equal(t, http.StatusServiceUnavailable, status)
		require.Equal(t, "1", c.Writer.Header().Get("Retry-After"))

		bigBudget := pkghttputil.NewBodyMemoryBudget(1024 * 1024)
		ctx2, rel2 := pkghttputil.WithRequestBodyMemoryBudget(context.Background(), bigBudget)
		defer rel2()
		c2, _ := newOpenRouterTestGinContext(http.MethodPost, "/api/v1/chat/completions", reqBody)
		c2.Request = c2.Request.WithContext(ctx2)
		smallCapCfg := &config.Config{Gateway: config.GatewayConfig{MaxBodySize: 32}}
		_, _, status2, _, _ := prepareOpenRouterChatRequest(c2, smallCapCfg, reqBody)
		require.Equal(t, http.StatusRequestEntityTooLarge, status2)
	})

	// 5. Execution budget hard deadline prevents round 2 dispatch
	t.Run("hard_deadline_prevents_dispatch", func(t *testing.T) {
		c, rec := newOpenRouterTestGinContext(http.MethodPost, "/api/v1/chat/completions", reqBody)
		expired := service.NewUpstreamExecutionBudget(5, time.Now().Add(-time.Second), time.Second)
		c.Request = c.Request.WithContext(service.WithUpstreamExecutionBudget(c.Request.Context(), expired))
		calls := 0
		adapter := openRouterPlatformAdapter{
			cfg:    &config.Config{},
			apiKey: &service.APIKey{ID: 1, UserID: 1, OpenRouterCompat: true, OpenRouterSchemaMaxRetries: 2, User: &service.User{ID: 1, Balance: 10}},
			errorWriter: func(c *gin.Context, status int, errType, msg string) {
				c.JSON(status, gin.H{"error": gin.H{"type": errType, "message": msg}})
			},
			runRound: func(c *gin.Context, _ []byte) openRouterRoundOutcome {
				calls++
				return openRouterRoundOutcome{}
			},
		}
		runOpenRouterChatCompletions(c, sanitized, adapter)
		require.Equal(t, 0, calls)
		require.Equal(t, http.StatusGatewayTimeout, rec.Code)
	})
}

// ============================================================================
// R1-2: Real securityaudit.Coordinator independent per-round audit (both pipelines)
// ============================================================================

type countingPromptAuditEngine struct {
	mu          sync.Mutex
	calls       []securityaudit.Request
	blockOnCall int // 1-based call index to block (0 = never block)
}

func (e *countingPromptAuditEngine) EffectiveMode() securityaudit.Mode {
	return securityaudit.ModeBlocking
}

func (e *countingPromptAuditEngine) Enqueue(context.Context, securityaudit.Request) error {
	return nil
}

func (e *countingPromptAuditEngine) Evaluate(_ context.Context, req securityaudit.Request) (*securityaudit.PromptDecision, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	copied := req
	copied.Body = append([]byte(nil), req.Body...)
	e.calls = append(e.calls, copied)
	if e.blockOnCall > 0 && len(e.calls) == e.blockOnCall {
		return &securityaudit.PromptDecision{
			Kind:           securityaudit.DecisionBlock,
			ErrorCode:      securityaudit.ErrorCodeBlocked,
			AllowNextStage: false,
		}, nil
	}
	return &securityaudit.PromptDecision{
		Kind:           securityaudit.DecisionAllow,
		AllowNextStage: true,
	}, nil
}

func TestOpenRouterPerRoundSecurityAudit_RealCoordinatorBothPipelines_R1_2(t *testing.T) {
	rawReq := []byte(`{
		"model":"gpt-4.1",
		"messages":[{"role":"user","content":"return object"}],
		"response_format":{
			"type":"json_schema",
			"json_schema":{"name":"obj","schema":{"type":"object","required":["a"],"properties":{"a":{"type":"integer"}}}}
		}
	}`)
	sanitized, err := openrouter.SanitizeChatCompletionsRequest(rawReq)
	require.NoError(t, err)

	gid := int64(1)
	apiKey := &service.APIKey{
		ID:                         99,
		UserID:                     7,
		GroupID:                    &gid,
		OpenRouterCompat:           true,
		OpenRouterSchemaMaxRetries: 2,
		User:                       &service.User{ID: 7, Balance: 10},
	}
	subject := middleware2.AuthSubject{UserID: 7, Concurrency: 5}

	for _, pipeline := range []string{"gateway", "openai"} {
		t.Run(pipeline+"_repair_round_independently_audited_and_blocked", func(t *testing.T) {
			engine := &countingPromptAuditEngine{blockOnCall: 2}
			coord := securityaudit.NewCoordinator(nil, engine)

			gwH := &GatewayHandler{securityAuditCoordinator: coord}
			oaiH := &OpenAIGatewayHandler{securityAuditCoordinator: coord}

			c, rec := newOpenRouterTestGinContext(http.MethodPost, "/api/v1/chat/completions", rawReq)
			round0Body, rel0, st0, _, _ := prepareOpenRouterStructuredRound0Body(c, &config.Config{}, sanitized)
			require.Equal(t, 0, st0)
			defer rel0()

			// Round 0 audit (stage="http") sets securityAuditCompletedContextKey on c
			if pipeline == "gateway" {
				dec := gwH.checkSecurityAudit(c, nil, apiKey, subject, service.ContentModerationProtocolOpenAIChat, "gpt-4.1", round0Body)
				require.NotNil(t, dec)
				require.True(t, dec.AllowNextStage)
			} else {
				dec := oaiH.checkSecurityAudit(c, nil, apiKey, subject, service.ContentModerationProtocolOpenAIChat, "gpt-4.1", round0Body)
				require.NotNil(t, dec)
				require.True(t, dec.AllowNextStage)
			}

			upstreamCalls := 0
			adapter := openRouterPlatformAdapter{
				cfg:         &config.Config{},
				apiKey:      apiKey,
				subject:     subject,
				reqModel:    "gpt-4.1",
				initialBody: round0Body,
				errorWriter: func(c *gin.Context, status int, errType, msg string) {
					c.JSON(status, gin.H{"error": gin.H{"type": errType, "message": msg}})
				},
				checkRoundSecurity: func(c *gin.Context, roundBody []byte) bool {
					if pipeline == "gateway" {
						if dec := gwH.checkSecurityAuditStage(c, nil, apiKey, subject, service.ContentModerationProtocolOpenAIChat, "gpt-4.1", roundBody, "openrouter_repair"); dec != nil && !dec.AllowNextStage {
							gwH.openAISecurityAuditError(c, dec)
							return false
						}
						return true
					}
					if dec := oaiH.checkSecurityAuditStage(c, nil, apiKey, subject, service.ContentModerationProtocolOpenAIChat, "gpt-4.1", roundBody, "openrouter_repair"); dec != nil && !dec.AllowNextStage {
						oaiH.openAISecurityAuditError(c, dec)
						return false
					}
					return true
				},
				runRound: func(c *gin.Context, _ []byte) openRouterRoundOutcome {
					upstreamCalls++
					c.Data(http.StatusOK, "application/json", []byte(`{"id":"r0","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"{\"a\":\"not_int\"}"}}]}`))
					return openRouterRoundOutcome{AccountID: 1, Settlement: &service.UsageSettlementResult{Applied: true}}
				},
			}

			runOpenRouterChatCompletions(c, sanitized, adapter)
			require.Equal(t, 1, upstreamCalls, "blocked repair round must never reach upstream")
			require.Len(t, engine.calls, 2, "real coordinator must evaluate both round 0 and repair round 1")
			require.Equal(t, "http", engine.calls[0].Stage)
			require.Equal(t, "openrouter_repair", engine.calls[1].Stage)
			require.Contains(t, string(engine.calls[1].Body), "not_int", "repair round audit must inspect the final serialized repair payload")
			require.Equal(t, http.StatusForbidden, rec.Code)

			// Verify normal HTTP caching semantics remain intact on repeated stage="http" calls
			if pipeline == "gateway" {
				require.Nil(t, gwH.checkSecurityAudit(c, nil, apiKey, subject, service.ContentModerationProtocolOpenAIChat, "gpt-4.1", round0Body))
			} else {
				require.Nil(t, oaiH.checkSecurityAudit(c, nil, apiKey, subject, service.ContentModerationProtocolOpenAIChat, "gpt-4.1", round0Body))
			}
			require.Len(t, engine.calls, 2, "normal HTTP stage cache must still avoid duplicate http calls")
		})
	}
}

// ============================================================================
// R1-3: Round-0 inflight balance reservation ownership & release before round 1
// ============================================================================

func TestOpenRouterOrchestrator_Round0InflightReleasedBeforeRound1_R1_3(t *testing.T) {
	rawReq := []byte(`{
		"model":"gpt-4.1",
		"messages":[{"role":"user","content":"return object"}],
		"response_format":{
			"type":"json_schema",
			"json_schema":{"name":"obj","schema":{"type":"object","required":["a"],"properties":{"a":{"type":"integer"}}}}
		}
	}`)
	sanitized, err := openrouter.SanitizeChatCompletionsRequest(rawReq)
	require.NoError(t, err)

	// Simulate balance=1.00, per-round inflight estimate=0.60, round-0 actual cost=0.10.
	// If round-0 reservation were still held, round-1's 0.60 reservation would see 0.60+0.60 > 0.90 and fail!
	var mu sync.Mutex
	balance := 1.00
	inFlight := 0.0
	reserve := func(est float64) (func(), error) {
		mu.Lock()
		defer mu.Unlock()
		if balance-inFlight < est {
			return nil, service.ErrInsufficientBalance
		}
		inFlight += est
		var once sync.Once
		return func() {
			once.Do(func() {
				mu.Lock()
				inFlight -= est
				mu.Unlock()
			})
		}, nil
	}

	initRelease, err := reserve(0.60)
	require.NoError(t, err)

	c, rec := newOpenRouterTestGinContext(http.MethodPost, "/api/v1/chat/completions", rawReq)
	roundIdx := 0
	adapter := openRouterPlatformAdapter{
		cfg:                    &config.Config{},
		apiKey:                 &service.APIKey{ID: 1, UserID: 1, OpenRouterCompat: true, OpenRouterSchemaMaxRetries: 2, User: &service.User{ID: 1, Balance: 1.0}},
		initialInflightRelease: initRelease,
		errorWriter: func(c *gin.Context, status int, errType, msg string) {
			c.JSON(status, gin.H{"error": gin.H{"type": errType, "message": msg}})
		},
		reserveInflight: func(_ *gin.Context, _ []byte) (func(), error) {
			return reserve(0.60)
		},
		runRound: func(c *gin.Context, _ []byte) openRouterRoundOutcome {
			defer func() { roundIdx++ }()
			if roundIdx == 0 {
				// Round 0 settles actual cost 0.10 synchronously before returning
				mu.Lock()
				balance -= 0.10
				mu.Unlock()
				c.Data(http.StatusOK, "application/json", []byte(`{"id":"r0","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"{\"a\":\"bad\"}"}}]}`))
				return openRouterRoundOutcome{
					AccountID:  10,
					Settlement: &service.UsageSettlementResult{Applied: true, ActualCostDecimal: decimal.RequireFromString("0.10")},
				}
			}
			mu.Lock()
			balance -= 0.10
			mu.Unlock()
			c.Data(http.StatusOK, "application/json", []byte(`{"id":"r1","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"{\"a\":42}"}}]}`))
			return openRouterRoundOutcome{
				AccountID:  10,
				Settlement: &service.UsageSettlementResult{Applied: true, ActualCostDecimal: decimal.RequireFromString("0.10")},
			}
		},
	}

	runOpenRouterChatCompletions(c, sanitized, adapter)
	require.Equal(t, http.StatusOK, rec.Code, "round 1 must succeed once round 0 inflight reservation is released; body=%s", rec.Body.String())
	require.Equal(t, 2, roundIdx)
	mu.Lock()
	require.InDelta(t, 0.0, inFlight, 1e-9, "all inflight reservations must be released on exit")
	require.InDelta(t, 0.80, balance, 1e-9)
	mu.Unlock()
}

// ============================================================================
// R1-6, R1-7, R1-8, and Non-Blocking guards (HasTools, pre-alloc budget, writer)
// ============================================================================

func TestOpenRouterStreamWriter_NoFabricatedDoneWithoutVerifiedCompletion_R1_6(t *testing.T) {
	// 1. Only finish_reason (no [DONE]) + unverified completion -> MUST NOT emit [DONE] or final cost
	_, rec1 := newOpenRouterTestGinContext(http.MethodPost, "/api/v1/chat/completions", nil)
	c1, _ := gin.CreateTestContext(rec1)
	sw1 := newOpenRouterStreamWriter(c1.Writer, false, true)
	_, err := sw1.Write([]byte("data: {\"id\":\"cmpl-1\",\"model\":\"gpt-4.1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\n"))
	require.NoError(t, err)
	sw1.Finish(nil, &service.UsageSettlementResult{Applied: true, ActualCostDecimal: decimal.RequireFromString("0.01")}, true, "gpt-4.1")
	require.NotContains(t, rec1.Body.String(), "data: [DONE]")
	require.NotContains(t, rec1.Body.String(), `"cost"`)

	// 2. Truncated flag from adapter suppresses [DONE] and cost even if finish_reason was seen
	_, rec2 := newOpenRouterTestGinContext(http.MethodPost, "/api/v1/chat/completions", nil)
	c2, _ := gin.CreateTestContext(rec2)
	sw2 := newOpenRouterStreamWriter(c2.Writer, false, true)
	_, err = sw2.Write([]byte("data: {\"id\":\"cmpl-2\",\"model\":\"gemini-2.5-flash\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"part\"},\"finish_reason\":\"stop\"}]}\n\n"))
	require.NoError(t, err)
	sw2.FinishWithStatus(nil, openRouterStreamTermination{Truncated: true}, &service.UsageSettlementResult{Applied: true, ActualCostDecimal: decimal.RequireFromString("0.01")}, true, "gemini-2.5-flash")
	require.NotContains(t, rec2.Body.String(), "data: [DONE]")
	require.NotContains(t, rec2.Body.String(), `"cost"`)

	// 3. Adapter-verified normal end with finish_reason (no upstream [DONE]) emits final cost + [DONE]
	_, rec3 := newOpenRouterTestGinContext(http.MethodPost, "/api/v1/chat/completions", nil)
	c3, _ := gin.CreateTestContext(rec3)
	sw3 := newOpenRouterStreamWriter(c3.Writer, false, true)
	_, err = sw3.Write([]byte("data: {\"id\":\"cmpl-3\",\"model\":\"gpt-4.1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n"))
	require.NoError(t, err)
	sw3.FinishWithStatus(nil, openRouterStreamTermination{VerifiedComplete: true}, &service.UsageSettlementResult{Applied: true, ActualCostDecimal: decimal.RequireFromString("0.02")}, true, "gpt-4.1")
	require.Contains(t, rec3.Body.String(), `"cost":0.02`)
	require.Contains(t, rec3.Body.String(), "data: [DONE]")
}

func TestOpenRouterOrchestrator_UpstreamSafetyReasonAndHasToolsGuard_R1_7(t *testing.T) {
	rawReq := []byte(`{
		"model":"gemini-2.5-flash",
		"messages":[{"role":"user","content":"give json"}],
		"response_format":{
			"type":"json_schema",
			"json_schema":{"name":"obj","schema":{"type":"object","required":["a"],"properties":{"a":{"type":"integer"}}}}
		}
	}`)
	sanitized, err := openrouter.SanitizeChatCompletionsRequest(rawReq)
	require.NoError(t, err)
	require.False(t, sanitized.HasTools)

	// 1. Explicit UpstreamSafetyReason stops with ZERO retries even if content is partial non-JSON
	t.Run("upstream_safety_reason_zero_retries", func(t *testing.T) {
		c, rec := newOpenRouterTestGinContext(http.MethodPost, "/api/v1/chat/completions", rawReq)
		calls := 0
		adapter := openRouterPlatformAdapter{
			cfg:    &config.Config{},
			apiKey: &service.APIKey{ID: 1, UserID: 1, OpenRouterCompat: true, OpenRouterSchemaMaxRetries: 3, User: &service.User{ID: 1, Balance: 10}},
			errorWriter: func(c *gin.Context, status int, errType, msg string) {
				c.JSON(status, gin.H{"error": gin.H{"type": errType, "message": msg}})
			},
			runRound: func(c *gin.Context, _ []byte) openRouterRoundOutcome {
				calls++
				c.Data(http.StatusOK, "application/json", []byte(`{"id":"g1","choices":[{"index":0,"finish_reason":"content_filter","message":{"role":"assistant","content":"{\"partial\":"}}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`))
				return openRouterRoundOutcome{
					AccountID:            55,
					UpstreamSafetyReason: "SAFETY",
					Settlement:           &service.UsageSettlementResult{Applied: true, ActualCostDecimal: decimal.RequireFromString("0.005")},
				}
			},
		}
		runOpenRouterChatCompletions(c, sanitized, adapter)
		require.Equal(t, 1, calls)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Contains(t, rec.Body.String(), `"finish_reason":"content_filter"`)
	})

	// 2. Without tools declared in request, stray finish_reason="tool_calls" must NOT bypass schema validation
	t.Run("no_tools_declared_does_not_bypass_schema_validation", func(t *testing.T) {
		c, rec := newOpenRouterTestGinContext(http.MethodPost, "/api/v1/chat/completions", rawReq)
		calls := 0
		adapter := openRouterPlatformAdapter{
			cfg:    &config.Config{},
			apiKey: &service.APIKey{ID: 1, UserID: 1, OpenRouterCompat: true, OpenRouterSchemaMaxRetries: 1, User: &service.User{ID: 1, Balance: 10}},
			errorWriter: func(c *gin.Context, status int, errType, msg string) {
				c.JSON(status, gin.H{"error": gin.H{"type": errType, "message": msg}})
			},
			runRound: func(c *gin.Context, _ []byte) openRouterRoundOutcome {
				calls++
				if calls == 1 {
					c.Data(http.StatusOK, "application/json", []byte(`{"id":"t1","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"not json"}}]}`))
				} else {
					c.Data(http.StatusOK, "application/json", []byte(`{"id":"t2","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"{\"a\":7}"}}]}`))
				}
				return openRouterRoundOutcome{AccountID: 55, Settlement: &service.UsageSettlementResult{Applied: true}}
			},
		}
		runOpenRouterChatCompletions(c, sanitized, adapter)
		require.Equal(t, 2, calls, "stray tool_calls without declared tools must trigger repair")
		require.Equal(t, http.StatusOK, rec.Code)
	})
}

func TestOpenRouterMemoryBudget_PreAllocationAndLifecycleAccounting_R1_8(t *testing.T) {
	rawReq := []byte(`{
		"model":"gpt-4.1",
		"messages":[{"role":"user","content":"return object"}],
		"response_format":{
			"type":"json_schema",
			"json_schema":{"name":"obj","schema":{"type":"object","required":["a"],"properties":{"a":{"type":"integer"}}}}
		}
	}`)

	assertBudgetFree := func(t *testing.T, ctx context.Context, capacity int64, msg string) {
		t.Helper()
		require.NoError(t, pkghttputil.ReserveRequestBodyMemory(ctx, capacity), msg)
		pkghttputil.ReleaseRequestBodyMemory(ctx, capacity)
	}

	// 1. Pre-allocation reservation rejects BEFORE parsing/copying when shared budget cannot hold upper bound,
	//    and leaves 0 leaked bytes in the shared budget.
	tinyCap := int64(len(rawReq) - 10)
	tinyBudget := pkghttputil.NewBodyMemoryBudget(tinyCap)
	ctxTiny, relTiny := pkghttputil.WithRequestBodyMemoryBudget(context.Background(), tinyBudget)
	defer relTiny()
	cTiny, _ := newOpenRouterTestGinContext(http.MethodPost, "/api/v1/chat/completions", rawReq)
	cTiny.Request = cTiny.Request.WithContext(ctxTiny)
	_, _, status, _, _ := prepareOpenRouterChatRequest(cTiny, &config.Config{}, rawReq)
	require.Equal(t, http.StatusServiceUnavailable, status)
	assertBudgetFree(t, ctxTiny, tinyCap, "failed pre-allocation must leave 0 leaked bytes")

	// 2. Successful sanitize reconciles reservation down to exact sanitized length and releases cleanly.
	const sharedCap int64 = 256 * 1024
	sharedBudget := pkghttputil.NewBodyMemoryBudget(sharedCap)
	ctxOK, relOK := pkghttputil.WithRequestBodyMemoryBudget(context.Background(), sharedBudget)
	defer relOK()
	cOK, recOK := newOpenRouterTestGinContext(http.MethodPost, "/api/v1/chat/completions", rawReq)
	cOK.Request = cOK.Request.WithContext(ctxOK)

	sanitized, relSan, st, _, _ := prepareOpenRouterChatRequest(cOK, &config.Config{}, rawReq)
	require.Equal(t, 0, st)
	// Exactly len(sanitized.Body) bytes should be reserved (so sharedCap - len + 1 fails, sharedCap - len succeeds).
	remAfterSan := sharedCap - int64(len(sanitized.Body))
	require.ErrorIs(t, pkghttputil.ReserveRequestBodyMemory(ctxOK, remAfterSan+1), pkghttputil.ErrRequestBodyMemoryBudget)
	assertBudgetFree(t, ctxOK, remAfterSan, "reservation must reconcile to exact sanitized bytes")

	// 3. Multi-round run keeps respBudget held during capture/post-processing and releases ALL bytes on exit.
	roundRespHeld := false
	adapter := openRouterPlatformAdapter{
		cfg:    &config.Config{},
		apiKey: &service.APIKey{ID: 1, UserID: 1, OpenRouterCompat: true, OpenRouterSchemaMaxRetries: 1, User: &service.User{ID: 1, Balance: 10}},
		errorWriter: func(c *gin.Context, status int, errType, msg string) {
			c.JSON(status, gin.H{"error": gin.H{"type": errType, "message": msg}})
		},
		runRound: func(c *gin.Context, _ []byte) openRouterRoundOutcome {
			c.Data(http.StatusOK, "application/json", []byte(`{"id":"m1","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"{\"a\":99}"}}]}`))
			// While inside round, injected body + captured response exceed sanitized.Body alone
			if err := pkghttputil.ReserveRequestBodyMemory(ctxOK, remAfterSan); errors.Is(err, pkghttputil.ErrRequestBodyMemoryBudget) {
				roundRespHeld = true
			} else if err == nil {
				pkghttputil.ReleaseRequestBodyMemory(ctxOK, remAfterSan)
			}
			return openRouterRoundOutcome{AccountID: 1, Settlement: &service.UsageSettlementResult{Applied: true}}
		},
	}
	runOpenRouterChatCompletions(cOK, sanitized, adapter)
	require.Equal(t, http.StatusOK, recOK.Code)
	require.True(t, roundRespHeld, "budget must account for injected body + captured response")
	relSan()
	assertBudgetFree(t, ctxOK, sharedCap, "all shared memory budget bytes must be released after request completes")
}

func TestOpenRouterMemoryBudget_ReasoningMirrorAndCrossRoundAST_R2_5(t *testing.T) {
	assertBudgetFree := func(t *testing.T, ctx context.Context, capacity int64, msg string) {
		t.Helper()
		require.NoError(t, pkghttputil.ReserveRequestBodyMemory(ctx, capacity), msg)
		pkghttputil.ReleaseRequestBodyMemory(ctx, capacity)
	}

	// 1. Non-structured response with 2 KiB reasoning_content mirrored to reasoning (~4181 B):
	//    When shared budget can fit raw capture + old underestimate (2630 B) but NOT true mirrored output + decode work,
	//    must return 503 and leak 0 bytes.
	t.Run("non_structured_reasoning_mirror_enforces_true_peak_budget", func(t *testing.T) {
		rawReq := []byte(`{"model":"deepseek-r1","messages":[{"role":"user","content":"think"}]}`)
		reasoning := strings.Repeat("r", 2048)
		upstreamResp := []byte(`{"id":"m1","object":"chat.completion","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"done","reasoning_content":"` + reasoning + `"}}],"usage":{"prompt_tokens":10,"completion_tokens":20,"total_tokens":30}}`)

		// Tight cap: holds sanitized request + captured response + old +512 underestimate, but NOT decode+mirrored output.
		tightCap := int64(len(rawReq) + len(upstreamResp) + len(upstreamResp) + 600)
		tightBudget := pkghttputil.NewBodyMemoryBudget(tightCap)
		ctxTight, relTight := pkghttputil.WithRequestBodyMemoryBudget(context.Background(), tightBudget)
		defer relTight()

		c, rec := newOpenRouterTestGinContext(http.MethodPost, "/api/v1/chat/completions", rawReq)
		c.Request = c.Request.WithContext(ctxTight)
		sanitized, relSan, st, _, _ := prepareOpenRouterChatRequest(c, &config.Config{}, rawReq)
		require.Equal(t, 0, st)

		adapter := openRouterPlatformAdapter{
			cfg:    &config.Config{},
			apiKey: &service.APIKey{ID: 1, UserID: 1, OpenRouterCompat: true, User: &service.User{ID: 1, Balance: 10}},
			errorWriter: func(c *gin.Context, status int, errType, msg string) {
				c.JSON(status, gin.H{"error": gin.H{"type": errType, "message": msg}})
			},
			runRound: func(c *gin.Context, _ []byte) openRouterRoundOutcome {
				c.Data(http.StatusOK, "application/json", upstreamResp)
				return openRouterRoundOutcome{AccountID: 1, Settlement: &service.UsageSettlementResult{Applied: true}}
			},
		}
		runOpenRouterChatCompletions(c, sanitized, adapter)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, "mirrored reasoning exceeding shared budget must return 503")
		relSan()
		assertBudgetFree(t, ctxTight, tightCap, "503 path must leak 0 bytes")
	})

	// 2. Structured multi-round: retained lastValidBaseAST holds an independent reservation
	//    across rounds AFTER round 0's response budget is released, and releases cleanly on completion.
	t.Run("cross_round_retained_AST_holds_independent_budget_reservation", func(t *testing.T) {
		rawReq := []byte(`{
			"model":"gpt-4.1",
			"messages":[{"role":"user","content":"return payload"}],
			"response_format":{
				"type":"json_schema",
				"json_schema":{
					"name":"doc",
					"schema":{
						"type":"object",
						"required":["keep","missing"],
						"properties":{
							"keep":{"type":"string"},
							"missing":{"type":"integer"}
						}
					}
				}
			}
		}`)

		const sharedCap int64 = 512 * 1024
		sharedBudget := pkghttputil.NewBodyMemoryBudget(sharedCap)
		ctx, relCtx := pkghttputil.WithRequestBodyMemoryBudget(context.Background(), sharedBudget)
		defer relCtx()

		c, rec := newOpenRouterTestGinContext(http.MethodPost, "/api/v1/chat/completions", rawReq)
		c.Request = c.Request.WithContext(ctx)
		sanitized, relSan, st, _, _ := prepareOpenRouterChatRequest(c, &config.Config{}, rawReq)
		require.Equal(t, 0, st)

		bigKeep := strings.Repeat("k", 4096)
		round := 0
		var round1BodyLen int64
		var round1ReservedBeforeResp int64
		adapter := openRouterPlatformAdapter{
			cfg:    &config.Config{},
			apiKey: &service.APIKey{ID: 1, UserID: 1, OpenRouterCompat: true, OpenRouterSchemaMaxRetries: 2, User: &service.User{ID: 1, Balance: 10}},
			errorWriter: func(c *gin.Context, status int, errType, msg string) {
				c.JSON(status, gin.H{"error": gin.H{"type": errType, "message": msg}})
			},
			runRound: func(c *gin.Context, reqBody []byte) openRouterRoundOutcome {
				round++
				if round == 1 {
					// Return valid partial JSON with a 4 KiB field so round 1 retains lastValidBaseAST for patch mode.
					resp := []byte(`{"id":"r1","object":"chat.completion","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"{\"keep\":\"` + bigKeep + `\"}"}}],"usage":{"prompt_tokens":10,"completion_tokens":10,"total_tokens":20}}`)
					c.Data(http.StatusOK, "application/json", resp)
					return openRouterRoundOutcome{AccountID: 1, Settlement: &service.UsageSettlementResult{Applied: true}}
				}
				// Round 2 starts after round 1's respBudget was released.
				// Measure currently reserved bytes via binary probe against sharedBudget.
				round1BodyLen = int64(len(reqBody))
				lo, hi := int64(0), sharedCap
				for lo < hi {
					mid := (lo + hi + 1) / 2
					if err := pkghttputil.ReserveRequestBodyMemory(ctx, mid); err == nil {
						pkghttputil.ReleaseRequestBodyMemory(ctx, mid)
						lo = mid
					} else {
						hi = mid - 1
					}
				}
				round1ReservedBeforeResp = sharedCap - lo
				c.Data(http.StatusOK, "application/json", []byte(`{"id":"r2","object":"chat.completion","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"{\"missing\":42}"}}],"usage":{"prompt_tokens":12,"completion_tokens":4,"total_tokens":16}}`))
				return openRouterRoundOutcome{AccountID: 1, Settlement: &service.UsageSettlementResult{Applied: true}}
			},
		}
		runOpenRouterChatCompletions(c, sanitized, adapter)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, 2, round)
		// Before round 2 writes any response, active reservations must cover sanitized.Body + round2Body + retained 4 KiB AST.
		minExpected := int64(len(sanitized.Body)) + round1BodyLen + 4096
		require.GreaterOrEqual(t, round1ReservedBeforeResp, minExpected, "retained cross-round AST must hold independent memory reservation after round 0 response release")

		relSan()
		assertBudgetFree(t, ctx, sharedCap, "all shared budget bytes including cross-round AST reservation must be freed on exit")
	})

	// 3. Premature EOF (ErrUpstreamStreamTruncated) aborts with HTTP 502 and never accepts truncated output.
	t.Run("premature_stream_truncation_returns_502_not_200", func(t *testing.T) {
		rawReq := []byte(`{
			"model":"gemini-2.5-flash",
			"messages":[{"role":"user","content":"return json"}],
			"response_format":{"type":"json_object"}
		}`)
		c, rec := newOpenRouterTestGinContext(http.MethodPost, "/api/v1/chat/completions", rawReq)
		sanitized, relSan, st, _, _ := prepareOpenRouterChatRequest(c, &config.Config{}, rawReq)
		require.Equal(t, 0, st)
		defer relSan()

		calls := 0
		adapter := openRouterPlatformAdapter{
			cfg:    &config.Config{},
			apiKey: &service.APIKey{ID: 1, UserID: 1, OpenRouterCompat: true, OpenRouterSchemaMaxRetries: 2, User: &service.User{ID: 1, Balance: 10}},
			errorWriter: func(c *gin.Context, status int, errType, msg string) {
				c.JSON(status, gin.H{"error": gin.H{"type": errType, "message": msg}})
			},
			runRound: func(c *gin.Context, _ []byte) openRouterRoundOutcome {
				calls++
				return openRouterRoundOutcome{
					AccountID:  1,
					Settlement: &service.UsageSettlementResult{Applied: true, ActualCostDecimal: decimal.RequireFromString("0.001")},
					ForwardErr: service.ErrUpstreamStreamTruncated,
				}
			},
		}
		runOpenRouterChatCompletions(c, sanitized, adapter)
		require.Equal(t, 1, calls)
		require.Equal(t, http.StatusBadGateway, rec.Code)
	})
}

// ============================================================================
// R3-3: End-to-end maxRetries=1 full regeneration when invalid required field
// is constrained by patternProperties or additionalProperties allowing null
// ============================================================================

func TestOpenRouterStructured_PatternAndAdditionalPropsNullableFullRegen_R3_3(t *testing.T) {
	gin.SetMode(gin.TestMode)

	cases := []struct {
		name   string
		schema string
	}{
		{
			name:   "patternProperties_required_null_maxRetries_1",
			schema: `{"type":"object","required":["v"],"patternProperties":{"^v$":{"enum":[null]}}}`,
		},
		{
			name:   "additionalProperties_required_null_maxRetries_1",
			schema: `{"type":"object","required":["v"],"additionalProperties":{"enum":[null]}}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rawReq := []byte(`{
				"model":"gpt-5",
				"messages":[{"role":"user","content":"return v"}],
				"response_format":{"type":"json_schema","json_schema":{"name":"null_req","schema":` + tc.schema + `}}
			}`)
			c, rec := newOpenRouterTestGinContext(http.MethodPost, "/api/v1/chat/completions", rawReq)
			sanitized, relSan, st, _, _ := prepareOpenRouterChatRequest(c, &config.Config{}, rawReq)
			require.Equal(t, 0, st)
			defer relSan()

			var roundBodies []string
			adapter := openRouterPlatformAdapter{
				cfg: &config.Config{},
				apiKey: &service.APIKey{
					ID:                         1,
					UserID:                     1,
					OpenRouterCompat:           true,
					OpenRouterSchemaMaxRetries: 1, // Must succeed in 1 full regen retry!
					User:                       &service.User{ID: 1, Balance: 10},
				},
				errorWriter: func(c *gin.Context, status int, errType, msg string) {
					c.JSON(status, gin.H{"error": gin.H{"type": errType, "message": msg}})
				},
				runRound: func(c *gin.Context, roundBody []byte) openRouterRoundOutcome {
					roundBodies = append(roundBodies, string(roundBody))
					if len(roundBodies) == 1 {
						c.Data(http.StatusOK, "application/json", []byte(`{"id":"c1","object":"chat.completion","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"{\"v\":\"invalid\"}"}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
					} else {
						c.Data(http.StatusOK, "application/json", []byte(`{"id":"c2","object":"chat.completion","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"{\"v\":null}"}}],"usage":{"prompt_tokens":20,"completion_tokens":4,"total_tokens":24}}`))
					}
					return openRouterRoundOutcome{
						AccountID:  1,
						Settlement: &service.UsageSettlementResult{Applied: true, ActualCostDecimal: decimal.RequireFromString("0.001")},
					}
				},
			}

			runOpenRouterChatCompletions(c, sanitized, adapter)
			require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
			require.Len(t, roundBodies, 2)
			require.NotContains(t, roundBodies[1], "JSON Merge Patch", "must use full JSON regeneration rather than RFC 7396 patch when null must be written")
			require.Contains(t, rec.Body.String(), `\"v\":null`)
		})
	}
}

// ============================================================================
// R3-1: End-to-end OpenAI Responses partial failure settles observed usage
// synchronously once and dispatches zero additional upstream requests
// ============================================================================

type r3HandlerAccountRepoStub struct {
	service.AccountRepository
	accounts []service.Account
}

func (r *r3HandlerAccountRepoStub) ListSchedulableByGroupIDAndPlatform(_ context.Context, _ int64, _ string) ([]service.Account, error) {
	return r.accounts, nil
}
func (r *r3HandlerAccountRepoStub) ListSchedulableByPlatform(_ context.Context, _ string) ([]service.Account, error) {
	return r.accounts, nil
}
func (r *r3HandlerAccountRepoStub) ListSchedulableUngroupedByPlatform(_ context.Context, _ string) ([]service.Account, error) {
	return r.accounts, nil
}
func (r *r3HandlerAccountRepoStub) GetByID(_ context.Context, id int64) (*service.Account, error) {
	for i := range r.accounts {
		if r.accounts[i].ID == id {
			cp := r.accounts[i]
			return &cp, nil
		}
	}
	return nil, errors.New("not found")
}

type r3UsageBillingRepoStub struct {
	service.UsageBillingRepository
	mu       sync.Mutex
	commands []*service.UsageBillingCommand
}

func (r *r3UsageBillingRepoStub) Apply(_ context.Context, cmd *service.UsageBillingCommand) (*service.UsageBillingApplyResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *cmd
	r.commands = append(r.commands, &cp)
	bal := 9.99
	return &service.UsageBillingApplyResult{Applied: true, NewBalance: &bal}, nil
}

type r3UsageLogRepoStub struct {
	service.UsageLogRepository
	mu   sync.Mutex
	logs []*service.UsageLog
}

func (r *r3UsageLogRepoStub) Create(_ context.Context, log *service.UsageLog) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *log
	r.logs = append(r.logs, &cp)
	return true, nil
}

type r3CountingResponsesUpstream struct {
	service.HTTPUpstream
	calls atomic.Int64
	mode  string // "hard_deadline" | "premature_eof"
}

func (u *r3CountingResponsesUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	u.calls.Add(1)
	inProgress := "event: response.in_progress\ndata: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_r3\",\"status\":\"in_progress\",\"usage\":{\"input_tokens\":18,\"output_tokens\":5,\"total_tokens\":23}}}\n\n"
	if u.mode == "response_failed" {
		const failed = "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_failed\",\"status\":\"failed\",\"error\":{\"code\":\"server_error\",\"message\":\"Upstream unavailable\"},\"usage\":{\"input_tokens\":18,\"output_tokens\":5,\"total_tokens\":23}}}\n\n"
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(failed)),
		}, nil
	}
	if u.mode == "premature_eof" {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(inProgress)),
		}, nil
	}
	pr, pw := io.Pipe()
	go func() {
		_, _ = io.WriteString(pw, inProgress)
		<-req.Context().Done()
		_ = pw.CloseWithError(req.Context().Err())
	}()
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       pr,
	}, nil
}

func (u *r3CountingResponsesUpstream) DoWithTLS(req *http.Request, proxy string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxy, accountID, concurrency)
}

func TestOpenRouterOpenAIRound_PartialUsageSettledOnceAndZeroNewRequests(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for _, mode := range []string{"hard_deadline", "premature_eof", "response_failed"} {
		t.Run(mode, func(t *testing.T) {
			upstream := &r3CountingResponsesUpstream{mode: mode}
			billingRepo := &r3UsageBillingRepoStub{}
			logRepo := &r3UsageLogRepoStub{}
			groupID := int64(42)
			accounts := []service.Account{
				{
					ID: 1001, Name: "oai-1", Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
					Status: service.StatusActive, Schedulable: true, Concurrency: 4, Priority: 1,
					Credentials: map[string]any{"api_key": "sk-1", "base_url": "http://openai-1.example"},
					Extra:       map[string]any{"openai_responses_supported": true},
				},
				{
					ID: 1002, Name: "oai-2", Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
					Status: service.StatusActive, Schedulable: true, Concurrency: 4, Priority: 2,
					Credentials: map[string]any{"api_key": "sk-2", "base_url": "http://openai-2.example"},
					Extra:       map[string]any{"openai_responses_supported": true},
				},
			}
			accountRepo := &r3HandlerAccountRepoStub{accounts: accounts}
			cfg := &config.Config{
				Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{AllowInsecureHTTP: true}},
			}
			billingSvc := service.NewBillingService(cfg, nil)
			gwSvc := service.NewOpenAIGatewayService(
				accountRepo, logRepo, billingRepo, nil, nil, nil, nil, cfg,
				nil, nil, billingSvc, nil, nil, upstream, nil, nil, nil, nil, nil, nil, nil, nil,
			)
			h := &OpenAIGatewayHandler{
				gatewayService:     gwSvc,
				cfg:                cfg,
				maxAccountSwitches: 3,
				concurrencyHelper:  NewConcurrencyHelper(nil, SSEPingFormatNone, 0),
			}

			rawReq := []byte(`{
				"model":"gpt-5",
				"messages":[{"role":"user","content":"return json"}],
				"response_format":{"type":"json_object"}
			}`)
			c, rec := newOpenRouterTestGinContext(http.MethodPost, "/api/v1/chat/completions", rawReq)
			sanitized, relSan, st, _, _ := prepareOpenRouterChatRequest(c, cfg, rawReq)
			require.Equal(t, 0, st)
			defer relSan()

			if mode == "hard_deadline" {
				execBudget := service.NewUpstreamExecutionBudget(4, time.Now().Add(70*time.Millisecond), 20*time.Millisecond)
				c.Request = c.Request.WithContext(service.WithUpstreamExecutionBudget(c.Request.Context(), execBudget))
			}

			apiKey := &service.APIKey{
				ID:                         77,
				UserID:                     11,
				GroupID:                    &groupID,
				OpenRouterCompat:           true,
				OpenRouterSchemaMaxRetries: 2,
				User:                       &service.User{ID: 11, Balance: 10.0, Concurrency: 4},
				Group:                      &service.Group{ID: groupID, Platform: service.PlatformOpenAI, RateMultiplier: 1.0},
			}

			runOpenRouterChatCompletions(c, sanitized, openRouterPlatformAdapter{
				cfg:           cfg,
				apiKey:        apiKey,
				quotaPlatform: service.PlatformOpenAI,
				reqModel:      "gpt-5",
				errorWriter:   h.errorResponse,
				runRound: func(c *gin.Context, roundBody []byte) openRouterRoundOutcome {
					return h.runOpenRouterOpenAIRound(
						c, apiKey, middleware2.AuthSubject{UserID: 11, Concurrency: 4}, nil,
						zap.NewNop(), "gpt-5", "gpt-5", false,
						service.PlatformOpenAI, "sess-r3-1", "pk-r3-1", 0,
						time.Now(), service.PlatformOpenAI, service.ChannelMappingResult{}, roundBody,
					)
				},
			})

			require.Equal(t, int64(1), upstream.calls.Load(), "must dispatch exactly 1 outbound call and zero additional requests after stop")
			billingRepo.mu.Lock()
			require.Len(t, billingRepo.commands, 1, "observed partial usage must be settled synchronously exactly once")
			billingRepo.mu.Unlock()
			logRepo.mu.Lock()
			require.Len(t, logRepo.logs, 1, "must record exactly one usage_log for the settled partial call")
			require.Equal(t, 18, logRepo.logs[0].InputTokens)
			require.Equal(t, 5, logRepo.logs[0].OutputTokens)
			logRepo.mu.Unlock()
			if mode == "hard_deadline" {
				require.Equal(t, http.StatusGatewayTimeout, rec.Code)
			} else {
				require.Equal(t, http.StatusBadGateway, rec.Code)
			}
		})
	}
}

func TestOpenRouterHardDeadlineConfiguration(t *testing.T) {
	require.Equal(t, 600*time.Second, service.DefaultOpenRouterHardDeadline)
	require.Equal(t, service.DefaultOpenRouterHardDeadline, openRouterHardDeadline(nil))
	require.Equal(t, service.DefaultOpenRouterHardDeadline, openRouterHardDeadline(&config.Config{}))
	require.Equal(t, service.DefaultOpenRouterHardDeadline, openRouterHardDeadline(&config.Config{
		Gateway: config.GatewayConfig{OpenRouterHardDeadlineSeconds: -5},
	}))
	require.Equal(t, 180*time.Second, openRouterHardDeadline(&config.Config{
		Gateway: config.GatewayConfig{OpenRouterHardDeadlineSeconds: 180},
	}))

	reqBody := []byte(`{
		"model":"gpt-4o",
		"messages":[{"role":"user","content":"return json"}],
		"response_format":{"type":"json_object"}
	}`)

	cases := []struct {
		name     string
		cfg      *config.Config
		expected time.Duration
	}{
		{
			name:     "configured_custom_deadline",
			cfg:      &config.Config{Gateway: config.GatewayConfig{OpenRouterHardDeadlineSeconds: 180}},
			expected: 180 * time.Second,
		},
		{
			name:     "zero_falls_back_to_default_600s",
			cfg:      &config.Config{Gateway: config.GatewayConfig{OpenRouterHardDeadlineSeconds: 0}},
			expected: service.DefaultOpenRouterHardDeadline,
		},
		{
			name:     "nil_cfg_falls_back_to_default_600s",
			cfg:      nil,
			expected: service.DefaultOpenRouterHardDeadline,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := newOpenRouterTestGinContext(http.MethodPost, "/api/v1/chat/completions", reqBody)
			sanitized, rel, st, _, _ := prepareOpenRouterChatRequest(c, tc.cfg, reqBody)
			require.Equal(t, 0, st)
			defer rel()

			var observedBudget *service.UpstreamExecutionBudget
			before := time.Now()
			runOpenRouterChatCompletions(c, sanitized, openRouterPlatformAdapter{
				cfg:    tc.cfg,
				apiKey: &service.APIKey{ID: 1, UserID: 1, OpenRouterCompat: true, User: &service.User{ID: 1, Balance: 10}},
				errorWriter: func(c *gin.Context, status int, errType, msg string) {
					c.JSON(status, gin.H{"error": gin.H{"type": errType, "message": msg}})
				},
				runRound: func(c *gin.Context, _ []byte) openRouterRoundOutcome {
					observedBudget = service.UpstreamExecutionBudgetFromContext(c.Request.Context())
					c.Data(http.StatusOK, "application/json", []byte(`{"id":"chatcmpl-1","object":"chat.completion","model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"{\"ok\":true}"},"finish_reason":"stop"}]}`))
					return openRouterRoundOutcome{}
				},
			})
			after := time.Now()

			require.Equal(t, http.StatusOK, rec.Code)
			require.NotNil(t, observedBudget)
			require.False(t, observedBudget.HardDeadline().Before(before.Add(tc.expected)),
				"hard deadline %v should not be before %v", observedBudget.HardDeadline(), before.Add(tc.expected))
			require.False(t, observedBudget.HardDeadline().After(after.Add(tc.expected)),
				"hard deadline %v should not be after %v", observedBudget.HardDeadline(), after.Add(tc.expected))
		})
	}
}
