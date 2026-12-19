//go:build unit

package service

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
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestUpstreamExecutionBudget_AttemptCapAndHardDeadlinePenetratesDetach(t *testing.T) {
	deadline := time.Now().Add(80 * time.Millisecond)
	budget := NewUpstreamExecutionBudget(2, deadline, 20*time.Millisecond)
	ctx := WithUpstreamExecutionBudget(context.Background(), budget)

	require.NoError(t, ConsumeUpstreamAttempt(ctx))
	require.NoError(t, ConsumeUpstreamAttempt(ctx))
	require.ErrorIs(t, ConsumeUpstreamAttempt(ctx), ErrUpstreamAttemptBudgetExceeded)
	require.Equal(t, int64(2), budget.UsedAttempts())

	// Detach strips parent deadline/cancel, but BindUpstreamAttemptHardDeadline must re-impose hardDeadline.
	parentCtx, parentCancel := context.WithCancel(ctx)
	detached, relDetach := detachUpstreamContext(parentCtx)
	defer relDetach()
	bound, relBound := BindUpstreamAttemptHardDeadline(parentCtx, detached)
	defer relBound()

	// Cancel parent -> bound must stay alive briefly for late-usage drain, then cancel within drainTimeout.
	parentCancel()
	select {
	case <-bound.Done():
		// Should cancel promptly via drainTimeout (20ms) before hardDeadline (80ms).
	case <-time.After(250 * time.Millisecond):
		t.Fatal("expected bound upstream context to cancel after drain window")
	}

	// Expired hard deadline blocks ConsumeUpstreamAttempt immediately.
	expiredBudget := NewUpstreamExecutionBudget(5, time.Now().Add(-time.Millisecond), time.Second)
	expiredCtx := WithUpstreamExecutionBudget(context.Background(), expiredBudget)
	require.ErrorIs(t, ConsumeUpstreamAttempt(expiredCtx), ErrUpstreamHardDeadlineExceeded)
}

func TestDefaultOpenRouterHardDeadline(t *testing.T) {
	require.Equal(t, 600*time.Second, DefaultOpenRouterHardDeadline)

	before := time.Now()
	budget := NewUpstreamExecutionBudget(0, time.Time{}, 0)
	after := time.Now()

	require.False(t, budget.HardDeadline().Before(before.Add(DefaultOpenRouterHardDeadline)))
	require.False(t, budget.HardDeadline().After(after.Add(DefaultOpenRouterHardDeadline)))
}

func TestBufferedResponseBudget_Shared503VsSingle502AndAnthropicManySmallFrames(t *testing.T) {
	// 1. Shared memory budget exhaustion -> ErrBufferedResponseMemoryBudgetExhausted (503)
	sharedBudget := pkghttputil.NewBodyMemoryBudget(64)
	baseCtx, relRoot := pkghttputil.WithRequestBodyMemoryBudget(context.Background(), sharedBudget)
	defer relRoot()

	_, respBudget1, rel1 := WithBufferedResponseBudget(baseCtx, 1024)
	require.NoError(t, respBudget1.Reserve(40))
	require.ErrorIs(t, respBudget1.Reserve(40), ErrBufferedResponseMemoryBudgetExhausted)
	rel1()
	// After ReleaseAll, bytes are returned to sharedBudget.
	_, respBudget2, rel2 := WithBufferedResponseBudget(baseCtx, 1024)
	require.NoError(t, respBudget2.Reserve(60))
	rel2()

	// 2. Single-response limit exceeded -> ErrBufferedResponseTooLarge (502/413)
	largeShared := pkghttputil.NewBodyMemoryBudget(4096)
	baseCtx2, relRoot2 := pkghttputil.WithRequestBodyMemoryBudget(context.Background(), largeShared)
	defer relRoot2()
	_, respBudget3, rel3 := WithBufferedResponseBudget(baseCtx2, 50)
	defer rel3()
	require.NoError(t, respBudget3.Reserve(30))
	require.ErrorIs(t, respBudget3.Reserve(30), ErrBufferedResponseTooLarge)

	// 3. Anthropic buffered SSE with many small frames hits budget and preserves observed usage!
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)

	sharedForSSE := pkghttputil.NewBodyMemoryBudget(120)
	sseRootCtx, relSSERoot := pkghttputil.WithRequestBodyMemoryBudget(context.Background(), sharedForSSE)
	defer relSSERoot()
	sseCtx, _, relSSEBudget := WithBufferedResponseBudget(sseRootCtx, 1024)
	defer relSSEBudget()

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(sseCtx)
	c.Request = req

	var sse bytes.Buffer
	sse.WriteString("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-3-7-sonnet\",\"content\":[],\"usage\":{\"input_tokens\":42,\"output_tokens\":1}}}\n\n")
	sse.WriteString("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
	for i := 0; i < 30; i++ {
		sse.WriteString("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"0123456789\"}}\n\n")
	}
	sse.WriteString("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":99}}\n\n")

	gw := &GatewayService{cfg: &config.Config{}}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"x-request-id": []string{"req-anth-1"}},
		Body:       io.NopCloser(strings.NewReader(sse.String())),
	}
	res, err := gw.handleCCBufferedFromAnthropic(resp, c, "claude-3-7-sonnet", "claude-3-7-sonnet", nil, time.Now())
	require.ErrorIs(t, err, ErrBufferedResponseMemoryBudgetExhausted)
	require.NotNil(t, res)
	require.Equal(t, 42, res.Usage.InputTokens)
}

type stubRateLimitLoader struct {
	data *APIKeyRateLimitData
	err  error
}

func (s *stubRateLimitLoader) GetRateLimitData(_ context.Context, _ int64) (*APIKeyRateLimitData, error) {
	return s.data, s.err
}

type stubBillingCacheForInterRound struct {
	BillingCache
	balance  float64
	subData  *SubscriptionCacheData
	rpmCalls int
}

func (s *stubBillingCacheForInterRound) GetUserBalance(_ context.Context, _ int64) (float64, error) {
	return s.balance, nil
}
func (s *stubBillingCacheForInterRound) GetSubscriptionCache(_ context.Context, _, _ int64) (*SubscriptionCacheData, error) {
	return s.subData, nil
}
func (s *stubBillingCacheForInterRound) GetAPIKeyRateLimitUsage(_ context.Context, _ int64) (*APIKeyRateLimitCacheData, error) {
	// Deliberately stale (zero usage) cache to prove inter-round check uses DB authority!
	return &APIKeyRateLimitCacheData{Usage5h: 0, Usage1d: 0, Usage7d: 0}, nil
}

type stubUserRPMCacheCounter struct {
	calls int
}

func (s *stubUserRPMCacheCounter) IncrementUserGroupRPM(_ context.Context, _, _ int64) (int, error) {
	s.calls++
	return s.calls, nil
}
func (s *stubUserRPMCacheCounter) IncrementUserRPM(_ context.Context, _ int64) (int, error) {
	s.calls++
	return s.calls, nil
}
func (s *stubUserRPMCacheCounter) GetUserGroupRPM(_ context.Context, _, _ int64) (int, error) {
	return s.calls, nil
}
func (s *stubUserRPMCacheCounter) GetUserRPM(_ context.Context, _ int64) (int, error) {
	return s.calls, nil
}

type stubSubRepoForInterRound struct {
	UserSubscriptionRepository
	sub *UserSubscription
}

func (s *stubSubRepoForInterRound) GetActiveByUserIDAndGroupID(_ context.Context, _, _ int64) (*UserSubscription, error) {
	return s.sub, nil
}

func TestCheckInterRoundBillingEligibility_DBAuthoritativeStaleCacheAndNoRPM(t *testing.T) {
	now := time.Now()
	rpmCache := &stubUserRPMCacheCounter{}
	staleCache := &stubBillingCacheForInterRound{
		balance: 100.0,
		subData: &SubscriptionCacheData{
			Status:     SubscriptionStatusActive,
			ExpiresAt:  now.Add(time.Hour),
			DailyUsage: 0, // Stale Redis says 0!
		},
	}

	user := &User{ID: 1, Status: StatusActive, Balance: 100, RPMLimit: 1}
	dailyLimit := 1.0
	subGroup := &Group{
		ID:               10,
		Status:           StatusActive,
		SubscriptionType: SubscriptionTypeSubscription,
		DailyLimitUSD:    &dailyLimit,
		RPMLimit:         1,
	}
	sub := &UserSubscription{
		ID:            7,
		UserID:        1,
		GroupID:       10,
		Status:        SubscriptionStatusActive,
		ExpiresAt:     now.Add(time.Hour),
		DailyUsageUSD: 1.0, // DB authoritative says daily limit exhausted!
	}

	svc := &BillingCacheService{
		cache:        staleCache,
		subRepo:      &stubSubRepoForInterRound{sub: sub},
		userRPMCache: rpmCache,
		cfg:          &config.Config{},
	}

	// 1. Subscription daily limit exhausted in DB while Redis cache is stale -> blocked!
	err := svc.CheckInterRoundBillingEligibility(context.Background(), user, &APIKey{ID: 5}, subGroup, sub, PlatformOpenAI, nil)
	require.ErrorIs(t, err, ErrDailyLimitExceeded)
	require.Zero(t, rpmCache.calls, "inter-round check must NEVER consume RPM")

	// 2. API Key total quota exhausted in DB while cache is stale -> blocked!
	svc.apiKeyRateLimitLoader = &stubRateLimitLoader{
		data: &APIKeyRateLimitData{QuotaUsed: 5.0},
	}
	err = svc.CheckInterRoundBillingEligibility(context.Background(), user, &APIKey{ID: 5, Quota: 5.0}, nil, nil, PlatformOpenAI, nil)
	require.ErrorIs(t, err, ErrAPIKeyQuotaExhausted)
	require.Zero(t, rpmCache.calls)

	// 3. API Key 5h window exhausted in DB while Redis cache says 0 -> blocked!
	svc.apiKeyRateLimitLoader = &stubRateLimitLoader{
		data: &APIKeyRateLimitData{Usage5h: 2.0, Window5hStart: &now},
	}
	err = svc.CheckInterRoundBillingEligibility(context.Background(), user, &APIKey{ID: 5, RateLimit5h: 2.0}, nil, nil, PlatformOpenAI, nil)
	require.ErrorIs(t, err, ErrAPIKeyRateLimit5hExceeded)
	require.Zero(t, rpmCache.calls)

	// 4. Authoritative prevSettlement signals immediately block without waiting on cache.
	zeroBal := 0.0
	err = svc.CheckInterRoundBillingEligibility(context.Background(), user, &APIKey{ID: 5}, nil, nil, PlatformOpenAI, &UsageSettlementResult{
		APIKeyQuotaExhausted: true,
	})
	require.ErrorIs(t, err, ErrAPIKeyQuotaExhausted)
	err = svc.CheckInterRoundBillingEligibility(context.Background(), user, &APIKey{ID: 5}, nil, nil, PlatformOpenAI, &UsageSettlementResult{
		NewBalance: &zeroBal,
	})
	require.ErrorIs(t, err, ErrInsufficientBalance)
	require.Zero(t, rpmCache.calls)
}

type stubUsageBillingRepoForSettlement struct {
	UsageBillingRepository
	res *UsageBillingApplyResult
	err error
}

func (s *stubUsageBillingRepoForSettlement) Apply(_ context.Context, _ *UsageBillingCommand) (*UsageBillingApplyResult, error) {
	return s.res, s.err
}

type stubUsageLogRepoForSettlement struct {
	UsageLogRepository
	logs []*UsageLog
	err  error
}

func (s *stubUsageLogRepoForSettlement) Create(_ context.Context, log *UsageLog) (bool, error) {
	if s.err != nil {
		return false, s.err
	}
	cp := *log
	s.logs = append(s.logs, &cp)
	return true, nil
}

func TestGatewayServiceRecordUsageWithSettlement_8ScaleAndEdgeCases(t *testing.T) {
	// quantizeMonetaryDecimal checks 0.000078125 -> 0.00007813 & tiny -> 0
	require.Equal(t, "0.00007813", quantizeMonetaryDecimal(0.000078125).String())
	require.True(t, quantizeMonetaryDecimal(0.000000004).Equal(decimal.Zero))

	billingSvc := NewBillingService(&config.Config{}, nil)
	user := &User{ID: 1, Balance: 10}
	apiKey := &APIKey{ID: 2, UserID: 1, Key: "sk-settle"}
	account := &Account{ID: 3, Platform: PlatformAnthropic, Type: AccountTypeAPIKey}
	fwdRes := &ForwardResult{
		RequestID: "req-1",
		Model:     "claude-sonnet-4",
		Usage:     ClaudeUsage{InputTokens: 1000, OutputTokens: 500},
	}

	// 1. Standard billing: applied=true, quantized 8-scale cost matches usage_log.actual_cost
	logRepo := &stubUsageLogRepoForSettlement{}
	newBal := 9.5
	testCfg := &config.Config{Default: config.DefaultConfig{RateMultiplier: 1.0}}
	gw := &GatewayService{
		cfg:              testCfg,
		billingService:   billingSvc,
		usageBillingRepo: &stubUsageBillingRepoForSettlement{res: &UsageBillingApplyResult{Applied: true, NewBalance: &newBal, APIKeyQuotaExhausted: true}},
		usageLogRepo:     logRepo,
	}
	settlement, err := gw.RecordUsageWithSettlement(context.Background(), &RecordUsageInput{
		Result:  fwdRes,
		APIKey:  apiKey,
		User:    user,
		Account: account,
	})
	require.NoError(t, err)
	require.True(t, settlement.Applied)
	require.True(t, settlement.Billed)
	require.True(t, settlement.APIKeyQuotaExhausted)
	require.NotNil(t, settlement.NewBalance)
	require.Equal(t, 9.5, *settlement.NewBalance)
	require.Len(t, logRepo.logs, 1)
	require.Equal(t, settlement.ActualCost, logRepo.logs[0].ActualCost)

	// 2. Idempotent replay (Applied: false) -> ActualCost == 0
	gw.usageBillingRepo = &stubUsageBillingRepoForSettlement{res: &UsageBillingApplyResult{Applied: false}}
	replaySettlement, err := gw.RecordUsageWithSettlement(context.Background(), &RecordUsageInput{
		Result:  fwdRes,
		APIKey:  apiKey,
		User:    user,
		Account: account,
	})
	require.NoError(t, err)
	require.False(t, replaySettlement.Applied)
	require.True(t, replaySettlement.ActualCostDecimal.IsZero())

	// 3. Apply error -> ActualCost == 0 and error returned
	gw.usageBillingRepo = &stubUsageBillingRepoForSettlement{err: errors.New("db tx error")}
	errSettlement, err := gw.RecordUsageWithSettlement(context.Background(), &RecordUsageInput{
		Result:  fwdRes,
		APIKey:  apiKey,
		User:    user,
		Account: account,
	})
	require.Error(t, err)
	require.False(t, errSettlement.Applied)
	require.True(t, errSettlement.ActualCostDecimal.IsZero())

	// 4. Usage log failure after successful Apply preserves committed ActualCostDecimal & surfaces UsageLogErr
	gw.usageBillingRepo = &stubUsageBillingRepoForSettlement{res: &UsageBillingApplyResult{Applied: true}}
	gw.usageLogRepo = &stubUsageLogRepoForSettlement{err: errors.New("log write failed")}
	logErrSettlement, err := gw.RecordUsageWithSettlement(context.Background(), &RecordUsageInput{
		Result:  fwdRes,
		APIKey:  apiKey,
		User:    user,
		Account: account,
	})
	require.NoError(t, err)
	require.True(t, logErrSettlement.Applied)
	require.True(t, logErrSettlement.ActualCostDecimal.Sign() > 0)
	require.Error(t, logErrSettlement.UsageLogErr)

	// 5. Pure Simple Mode -> ActualCost == 0, Applied == false
	gwSimple := &GatewayService{
		cfg:            &config.Config{RunMode: config.RunModeSimple},
		billingService: billingSvc,
		usageLogRepo:   &stubUsageLogRepoForSettlement{},
	}
	simpleSettlement, err := gwSimple.RecordUsageWithSettlement(context.Background(), &RecordUsageInput{
		Result:  fwdRes,
		APIKey:  apiKey,
		User:    user,
		Account: account,
	})
	require.NoError(t, err)
	require.False(t, simpleSettlement.Applied)
	require.False(t, simpleSettlement.Billed)
	require.True(t, simpleSettlement.ActualCostDecimal.IsZero())
}

func TestOpenAIGatewayServiceRecordUsageWithSettlement_8ScaleAndEdgeCases(t *testing.T) {
	// 1 * 0.000078125 = 0.000078125 -> rounds half-away-from-zero to 0.00007813 at 8-scale!
	pricingSvc := &PricingService{
		pricingData: map[string]*LiteLLMModelPricing{
			"gpt-4.1": {
				InputCostPerToken:  0.000078125,
				OutputCostPerToken: 0,
			},
		},
	}
	billingSvc := NewBillingService(&config.Config{Default: config.DefaultConfig{RateMultiplier: 1.0}}, pricingSvc)
	user := &User{ID: 1, Balance: 10}
	apiKey := &APIKey{ID: 2, UserID: 1, Key: "sk-openai-settle"}
	account := &Account{ID: 3, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	fwdRes := &OpenAIForwardResult{
		RequestID: "req-oai-1",
		Model:     "gpt-4.1",
		Usage:     OpenAIUsage{InputTokens: 1, OutputTokens: 0},
	}

	logRepo := &stubUsageLogRepoForSettlement{}
	newBal := 9.25
	svc := &OpenAIGatewayService{
		cfg:              &config.Config{Default: config.DefaultConfig{RateMultiplier: 1.0}},
		billingService:   billingSvc,
		usageBillingRepo: &stubUsageBillingRepoForSettlement{res: &UsageBillingApplyResult{Applied: true, NewBalance: &newBal, BalanceOverdrafted: false}},
		usageLogRepo:     logRepo,
	}
	settlement, err := svc.RecordUsageWithSettlement(context.Background(), &OpenAIRecordUsageInput{
		Result:  fwdRes,
		APIKey:  apiKey,
		User:    user,
		Account: account,
	})
	require.NoError(t, err)
	require.True(t, settlement.Applied)
	require.True(t, settlement.Billed)
	require.Equal(t, "0.00007813", settlement.ActualCostDecimal.String())
	require.NotNil(t, settlement.NewBalance)
	require.Equal(t, 9.25, *settlement.NewBalance)
	require.Len(t, logRepo.logs, 1)
	require.Equal(t, settlement.ActualCost, logRepo.logs[0].ActualCost)

	// Pure Simple Mode -> 0
	svcSimple := &OpenAIGatewayService{
		cfg:            &config.Config{RunMode: config.RunModeSimple},
		billingService: billingSvc,
		usageLogRepo:   &stubUsageLogRepoForSettlement{},
	}
	simpleSettlement, err := svcSimple.RecordUsageWithSettlement(context.Background(), &OpenAIRecordUsageInput{
		Result:  fwdRes,
		APIKey:  apiKey,
		User:    user,
		Account: account,
	})
	require.NoError(t, err)
	require.False(t, simpleSettlement.Applied)
	require.True(t, simpleSettlement.ActualCostDecimal.IsZero())
}

type stubPreferredAccountRepo struct {
	AccountRepository
	accounts map[int64]*Account
}

func (r *stubPreferredAccountRepo) GetByID(_ context.Context, id int64) (*Account, error) {
	if acc, ok := r.accounts[id]; ok {
		cp := *acc
		return &cp, nil
	}
	return nil, ErrAccountNotFound
}

func (r *stubPreferredAccountRepo) ListSchedulableByGroupIDAndPlatform(_ context.Context, _ int64, platform string) ([]Account, error) {
	out := make([]Account, 0, len(r.accounts))
	for _, acc := range r.accounts {
		if acc.Platform == platform && acc.IsSchedulable() {
			out = append(out, *acc)
		}
	}
	return out, nil
}

func (r *stubPreferredAccountRepo) ListSchedulableByPlatform(_ context.Context, platform string) ([]Account, error) {
	return r.ListSchedulableByGroupIDAndPlatform(context.Background(), 0, platform)
}

func (r *stubPreferredAccountRepo) ListSchedulableByGroupIDAndPlatforms(_ context.Context, _ int64, platforms []string) ([]Account, error) {
	set := make(map[string]bool, len(platforms))
	for _, p := range platforms {
		set[p] = true
	}
	out := make([]Account, 0, len(r.accounts))
	for _, acc := range r.accounts {
		if set[acc.Platform] && acc.IsSchedulable() {
			out = append(out, *acc)
		}
	}
	return out, nil
}

func (r *stubPreferredAccountRepo) ListSchedulableByPlatforms(_ context.Context, platforms []string) ([]Account, error) {
	return r.ListSchedulableByGroupIDAndPlatforms(context.Background(), 0, platforms)
}

func (r *stubPreferredAccountRepo) ListSchedulableUngroupedByPlatforms(ctx context.Context, platforms []string) ([]Account, error) {
	return r.ListSchedulableByGroupIDAndPlatforms(ctx, 0, platforms)
}

func (r *stubPreferredAccountRepo) ListSchedulableUngroupedByPlatform(ctx context.Context, platform string) ([]Account, error) {
	return r.ListSchedulableByGroupIDAndPlatform(ctx, 0, platform)
}

func TestOpenAISchedulerPreferredAccount_LegacyAdvancedEmptyHashAndFallback(t *testing.T) {
	gid := int64(10)
	acc1 := &Account{
		ID:          101,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Status:      StatusActive,
		Schedulable: true,
		Priority:    50,
		Concurrency: 5,
		GroupIDs:    []int64{gid},
		Credentials: map[string]any{"api_key": "sk-1"},
	}
	acc2 := &Account{
		ID:          102,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Status:      StatusActive,
		Schedulable: true,
		Priority:    100, // Higher priority than acc1, yet preferred acc1 must win!
		Concurrency: 5,
		GroupIDs:    []int64{gid},
		Credentials: map[string]any{"api_key": "sk-2"},
	}
	repo := &stubPreferredAccountRepo{
		accounts: map[int64]*Account{101: acc1, 102: acc2},
	}

	// Legacy mode (scheduler=nil), nil cache, empty sessionHash
	svcLegacy := &OpenAIGatewayService{
		accountRepo: repo,
		cfg:         &config.Config{},
	}
	ctxPref := WithRequestPreferredAccountID(context.Background(), 101)
	sel, dec, err := svcLegacy.selectAccountWithSchedulerOnce(
		ctxPref, &gid, "", "", "gpt-4.1", nil,
		OpenAIUpstreamTransportAny, OpenAIEndpointCapabilityResponses, "", false,
		PlatformOpenAI, false, false,
	)
	require.NoError(t, err)
	require.NotNil(t, sel)
	require.Equal(t, int64(101), sel.Account.ID)
	require.Equal(t, "request_preferred", dec.Layer)

	// When preferred account is excluded -> seamlessly falls back to acc2
	selFallback, _, err := svcLegacy.selectAccountWithSchedulerOnce(
		ctxPref, &gid, "", "", "gpt-4.1", map[int64]struct{}{101: {}},
		OpenAIUpstreamTransportAny, OpenAIEndpointCapabilityResponses, "", false,
		PlatformOpenAI, false, false,
	)
	require.NoError(t, err)
	require.NotNil(t, selFallback)
	require.Equal(t, int64(102), selFallback.Account.ID)

	// Advanced mode (with scheduler set) + empty sessionHash + nil cache -> preferred still wins!
	svcAdv := &OpenAIGatewayService{
		accountRepo:        repo,
		cfg:                &config.Config{},
		openaiAccountStats: newOpenAIAccountRuntimeStats(),
	}
	svcAdv.openaiScheduler = newDefaultOpenAIAccountScheduler(svcAdv, svcAdv.openaiAccountStats)
	selAdv, decAdv, err := svcAdv.selectAccountWithSchedulerOnce(
		ctxPref, &gid, "", "", "gpt-4.1", nil,
		OpenAIUpstreamTransportAny, OpenAIEndpointCapabilityResponses, "", false,
		PlatformOpenAI, false, false,
	)
	require.NoError(t, err)
	require.NotNil(t, selAdv)
	require.Equal(t, int64(101), selAdv.Account.ID)
	require.Equal(t, "request_preferred", decAdv.Layer)
}

func TestGatewaySchedulerPreferredAccount_LockAndFallback(t *testing.T) {
	acc1 := &Account{
		ID:          201,
		Platform:    PlatformAnthropic,
		Type:        AccountTypeAPIKey,
		Status:      StatusActive,
		Schedulable: true,
		Priority:    50,
		Concurrency: 5,
		Credentials: map[string]any{"api_key": "sk-ant-1"},
	}
	acc2 := &Account{
		ID:          202,
		Platform:    PlatformAnthropic,
		Type:        AccountTypeAPIKey,
		Status:      StatusActive,
		Schedulable: true,
		Priority:    100,
		Concurrency: 5,
		Credentials: map[string]any{"api_key": "sk-ant-2"},
	}
	repo := &stubPreferredAccountRepo{
		accounts: map[int64]*Account{201: acc1, 202: acc2},
	}
	gw := &GatewayService{
		accountRepo: repo,
		cfg:         &config.Config{},
	}

	ctxPref := WithRequestPreferredAccountID(context.Background(), 201)
	sel, err := gw.SelectAccountWithLoadAwareness(ctxPref, nil, "", "claude-sonnet-4", nil, "", 1)
	require.NoError(t, err)
	require.NotNil(t, sel)
	require.Equal(t, int64(201), sel.Account.ID)

	// When preferred account is excluded, falls back to acc2
	selFallback, err := gw.SelectAccountWithLoadAwareness(ctxPref, nil, "", "claude-sonnet-4", map[int64]struct{}{201: {}}, "", 1)
	require.NoError(t, err)
	require.NotNil(t, selFallback)
	require.Equal(t, int64(202), selFallback.Account.ID)
}

// ============================================================================
// R1-1, R1-6, R1-7, R1-9: Anthropic tool placeholder, Gemini premature EOF,
// Gemini/Anthropic native safety terminal state, and Gemini detached drain + usage
// ============================================================================

func TestHandleCCBufferedFromAnthropic_EmptyPlaceholderAndCompleteStartInput_R1_1(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// Case 1: content_block_start has `{}` placeholder followed by input_json_delta (both budgeted and non-budgeted)
	sseWithDelta := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4","content":[],"stop_reason":null,"usage":{"input_tokens":10,"output_tokens":1}}}`,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{}}}`,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"city\":"}}`,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"\"Paris\"}"}}`,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":15}}`,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")

	for _, withBudget := range []bool{false, true} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		if withBudget {
			mem := pkghttputil.NewBodyMemoryBudget(64 * 1024)
			memCtx, relMem := pkghttputil.WithRequestBodyMemoryBudget(req.Context(), mem)
			defer relMem()
			bCtx, _, relB := WithBufferedResponseBudget(memCtx, 64*1024)
			defer relB()
			req = req.WithContext(bCtx)
		}
		c.Request = req

		svc := &GatewayService{cfg: &config.Config{}}
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(sseWithDelta)),
		}
		res, err := svc.handleCCBufferedFromAnthropic(resp, c, "claude-sonnet-4", "claude-sonnet-4", nil, time.Now())
		require.NoError(t, err)
		require.NotNil(t, res)
		require.Contains(t, rec.Body.String(), `"arguments":"{\"city\":\"Paris\"}"`)
		require.NotContains(t, rec.Body.String(), `{}{`)
	}

	// Case 2: complete non-empty starting input with NO input_json_delta is preserved verbatim
	sseCompleteStart := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_2","type":"message","role":"assistant","model":"claude-sonnet-4","content":[],"stop_reason":null,"usage":{"input_tokens":8,"output_tokens":1}}}`,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_2","name":"ping","input":{"host":"1.1.1.1"}}}`,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}`,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")
	rec2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(rec2)
	c2.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	svc := &GatewayService{cfg: &config.Config{}}
	resp2 := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(sseCompleteStart)),
	}
	_, err := svc.handleCCBufferedFromAnthropic(resp2, c2, "claude-sonnet-4", "claude-sonnet-4", nil, time.Now())
	require.NoError(t, err)
	require.Contains(t, rec2.Body.String(), `"arguments":"{\"host\":\"1.1.1.1\"}"`)

	// Case 3: Anthropic native stop_reason="refusal" preserves content_filter + UpstreamSafetyReason (R1-7)
	sseRefusal := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_3","type":"message","role":"assistant","model":"claude-sonnet-4","content":[],"stop_reason":null,"usage":{"input_tokens":12,"output_tokens":1}}}`,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"I cannot assist with that."}}`,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"refusal"},"usage":{"output_tokens":6}}`,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")
	rec3 := httptest.NewRecorder()
	c3, _ := gin.CreateTestContext(rec3)
	c3.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	resp3 := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(sseRefusal)),
	}
	res3, err := svc.handleCCBufferedFromAnthropic(resp3, c3, "claude-sonnet-4", "claude-sonnet-4", nil, time.Now())
	require.NoError(t, err)
	require.Equal(t, "refusal", res3.UpstreamSafetyReason)
	require.Contains(t, rec3.Body.String(), `"finish_reason":"content_filter"`)
}

func TestGeminiStreamingPrematureEOF_NoSyntheticStopOrDone_R1_6(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// Truncated Gemini SSE: one text+usage chunk, then EOF with NO finishReason and NO [DONE]
	truncatedSSE := `data: {"candidates":[{"content":{"parts":[{"text":"partial"}]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4}}` + "\n\n"
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/chat/completions", nil)

	svc := &GeminiMessagesCompatService{cfg: &config.Config{}}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(truncatedSSE)),
	}
	streamRes, err := svc.handleChatCompletionsStreamingResponseFromGemini(c, resp, time.Now(), "gemini-2.5-flash", false, true)
	require.NoError(t, err)
	require.NotNil(t, streamRes)
	require.False(t, streamRes.finished, "premature EOF must not be marked finished")
	require.Equal(t, 10, streamRes.usage.InputTokens)
	require.Equal(t, 4, streamRes.usage.OutputTokens)
	out := rec.Body.String()
	require.Contains(t, out, `"content":"partial"`)
	require.NotContains(t, out, `"finish_reason":"stop"`, "must not synthesize finish_reason=stop on premature EOF")
	require.NotContains(t, out, "data: [DONE]", "must not emit [DONE] on premature EOF")
}

func TestGeminiNativeSafetyStatesPreserved_R1_7(t *testing.T) {
	// 1. Direct non-streaming Gemini safety finishReasons & promptFeedback.blockReason
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"safety_empty", `{"candidates":[{"finishReason":"SAFETY"}],"usageMetadata":{"promptTokenCount":11,"candidatesTokenCount":0}}`},
		{"safety_partial_text", `{"candidates":[{"content":{"parts":[{"text":"{\"partial\":"}]},"finishReason":"SAFETY"}],"usageMetadata":{"promptTokenCount":11,"candidatesTokenCount":3}}`},
		{"prohibited_content", `{"candidates":[{"finishReason":"PROHIBITED_CONTENT"}],"usageMetadata":{"promptTokenCount":9,"candidatesTokenCount":0}}`},
		{"recitation", `{"candidates":[{"content":{"parts":[{"text":"quoted"}]},"finishReason":"RECITATION"}],"usageMetadata":{"promptTokenCount":9,"candidatesTokenCount":2}}`},
		{"prompt_feedback_blocked", `{"promptFeedback":{"blockReason":"SAFETY"},"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":0}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gmap map[string]any
			require.NoError(t, json.Unmarshal([]byte(tc.raw), &gmap))
			ccResp, usage, err := geminiResponseToChatCompletions(gmap, "gemini-2.5-flash", []byte(tc.raw), nil)
			require.NoError(t, err)
			require.NotNil(t, ccResp)
			require.NotEmpty(t, ccResp.Choices)
			require.Equal(t, "content_filter", ccResp.Choices[0].FinishReason)
			require.NotEmpty(t, extractGeminiSafetyTerminalReason(gmap))
			require.Greater(t, usage.InputTokens, 0)
		})
	}

	// 2. OAuth SSE aggregation: chunk 1 partial text, chunk 2 SAFETY finishReason without parts
	oauthSSE := `data: {"response":{"candidates":[{"content":{"parts":[{"text":"{\"partial\":"}]}}],"usageMetadata":{"promptTokenCount":15,"candidatesTokenCount":3}}}` + "\n\n" +
		`data: {"response":{"candidates":[{"finishReason":"SAFETY"}],"usageMetadata":{"promptTokenCount":15,"candidatesTokenCount":3}}}` + "\n\n"
	collected, usageObj, sawTerminal, err := collectGeminiSSEBudgeted(&config.Config{}, strings.NewReader(oauthSSE), true, nil)
	require.NoError(t, err)
	require.True(t, sawTerminal)
	require.Equal(t, "SAFETY", extractGeminiSafetyTerminalReason(collected))
	collectedBytes, _ := json.Marshal(collected)
	ccResp, _, err := geminiResponseToChatCompletions(collected, "gemini-2.5-flash", collectedBytes, usageObj)
	require.NoError(t, err)
	require.Equal(t, "content_filter", ccResp.Choices[0].FinishReason)
	require.Equal(t, 15, usageObj.InputTokens)
	require.Equal(t, 3, usageObj.OutputTokens)
}

type blockingUsageReader struct {
	firstChunk []byte
	sentFirst  bool
	releaseCh  <-chan struct{}
	errAfter   error
}

func (r *blockingUsageReader) Read(p []byte) (int, error) {
	if !r.sentFirst {
		r.sentFirst = true
		n := copy(p, r.firstChunk)
		return n, nil
	}
	<-r.releaseCh
	return 0, r.errAfter
}

func (r *blockingUsageReader) Close() error { return nil }

type geminiCancelDrainUpstreamStub struct {
	mu        sync.Mutex
	calls     int
	onRequest func(req *http.Request) (*http.Response, error)
}

func (s *geminiCancelDrainUpstreamStub) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	return s.onRequest(req)
}

func (s *geminiCancelDrainUpstreamStub) DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return s.Do(req, proxyURL, accountID, accountConcurrency)
}

func TestGeminiOAuthSSE_DetachedDrainAndPartialUsagePreserved_R1_9(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// 1. collectGeminiSSEBudgeted preserves observed usage on read error (not only budget error)
	errReader := &blockingUsageReader{
		firstChunk: []byte(`data: {"response":{"candidates":[{"content":{"parts":[{"text":"hi"}]}}],"usageMetadata":{"promptTokenCount":21,"candidatesTokenCount":6}}}` + "\n\n"),
		releaseCh:  func() chan struct{} { ch := make(chan struct{}); close(ch); return ch }(),
		errAfter:   context.DeadlineExceeded,
	}
	_, partialUsage, sawTerm, err := collectGeminiSSEBudgeted(&config.Config{}, errReader, true, nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.False(t, sawTerm)
	require.NotNil(t, partialUsage)
	require.Equal(t, 21, partialUsage.InputTokens)
	require.Equal(t, 6, partialUsage.OutputTokens)

	// 2. Client cancel during in-flight Gemini structured request does NOT immediately cancel
	//    outbound req.Context() (drain window allows finishing), collects usage, and prevents new dispatch.
	parentCtx, parentCancel := context.WithCancel(context.Background())
	execBudget := NewUpstreamExecutionBudget(3, time.Now().Add(2*time.Second), 200*time.Millisecond)
	budgetedCtx := WithUpstreamExecutionBudget(parentCtx, execBudget)

	upstreamStarted := make(chan struct{})
	clientCanceled := make(chan struct{})
	stub := &geminiCancelDrainUpstreamStub{
		onRequest: func(req *http.Request) (*http.Response, error) {
			close(upstreamStarted)
			<-clientCanceled
			// Outbound context must STILL be alive immediately after client cancel (within drain window)
			require.NoError(t, req.Context().Err(), "detached outbound attempt ctx should remain alive for late-usage drain")
			sse := `data: {"response":{"candidates":[{"content":{"parts":[{"text":"{\"ok\":true}"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":30,"candidatesTokenCount":8}}}` + "\n\n"
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sse)),
			}, nil
		},
	}

	svc := &GeminiMessagesCompatService{
		httpUpstream:  stub,
		tokenProvider: &GeminiTokenProvider{},
		cfg:           &config.Config{},
	}
	account := &Account{
		ID:          301,
		Platform:    PlatformGemini,
		Type:        AccountTypeOAuth,
		Credentials: map[string]any{"access_token": "ya29.test", "project_id": "proj-1"},
		Concurrency: 2,
	}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	reqBody := []byte(`{"model":"gemini-2.5-flash","stream":false,"messages":[{"role":"user","content":"hi"}]}`)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/chat/completions", bytes.NewReader(reqBody)).WithContext(budgetedCtx)

	go func() {
		<-upstreamStarted
		parentCancel()
		close(clientCanceled)
	}()

	res, err := svc.ForwardAsChatCompletions(budgetedCtx, c, account, reqBody)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, 30, res.Usage.InputTokens)
	require.Equal(t, 8, res.Usage.OutputTokens)
	require.Equal(t, 1, stub.calls)

	// Subsequent dispatch check on canceled parentCtx MUST reject with zero new attempts
	require.ErrorIs(t, execBudget.CheckBeforeDispatch(budgetedCtx), context.Canceled)
}

func TestGeminiCancelAfter503PreventsRetryDispatch_R2_1(t *testing.T) {
	gin.SetMode(gin.TestMode)

	account := &Account{
		ID:          302,
		Platform:    PlatformGemini,
		Type:        AccountTypeOAuth,
		Credentials: map[string]any{"access_token": "ya29.test", "project_id": "proj-1"},
		Concurrency: 2,
	}
	reqBody := []byte(`{"model":"gemini-2.5-flash","stream":false,"messages":[{"role":"user","content":"hi"}]}`)

	cfgWithRetry := &config.Config{
		Gateway: config.GatewayConfig{
			MaxSameAccountRetriesGemini: 2,
		},
	}

	t.Run("cancel_after_first_503_aborts_backoff_and_never_dispatches_retry", func(t *testing.T) {
		parentCtx, parentCancel := context.WithCancel(context.Background())
		execBudget := NewUpstreamExecutionBudget(4, time.Now().Add(5*time.Second), 500*time.Millisecond)
		budgetedCtx := WithUpstreamExecutionBudget(parentCtx, execBudget)

		stub := &geminiCancelDrainUpstreamStub{
			onRequest: func(req *http.Request) (*http.Response, error) {
				// Simulate client disconnect right after first attempt is dispatched and returns transient 503.
				parentCancel()
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"temporarily unavailable"}}`)),
				}, nil
			},
		}
		svc := &GeminiMessagesCompatService{
			httpUpstream:  stub,
			tokenProvider: &GeminiTokenProvider{},
			cfg:           cfgWithRetry,
		}
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/chat/completions", bytes.NewReader(reqBody)).WithContext(budgetedCtx)

		start := time.Now()
		res, err := svc.ForwardAsChatCompletions(budgetedCtx, c, account, reqBody)
		elapsed := time.Since(start)

		require.Nil(t, res)
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, 1, stub.calls, "canceled client must never trigger a second upstream HTTP dispatch")
		require.Equal(t, int64(1), execBudget.UsedAttempts())
		require.Less(t, elapsed, 400*time.Millisecond, "retry backoff must abort immediately on cancel")
	})

	t.Run("already_canceled_parent_never_dispatches_and_gets_no_drain_window", func(t *testing.T) {
		parentCtx, parentCancel := context.WithCancel(context.Background())
		parentCancel()
		execBudget := NewUpstreamExecutionBudget(4, time.Now().Add(5*time.Second), 500*time.Millisecond)
		budgetedCtx := WithUpstreamExecutionBudget(parentCtx, execBudget)

		// Even BindUpstreamAttemptHardDeadline must not grant a drain window when parentCtx is already canceled.
		bound, rel := BindUpstreamAttemptHardDeadline(budgetedCtx, context.WithoutCancel(budgetedCtx))
		defer rel()
		require.ErrorIs(t, bound.Err(), context.Canceled)

		stub := &geminiCancelDrainUpstreamStub{
			onRequest: func(req *http.Request) (*http.Response, error) {
				t.Fatalf("unexpected upstream dispatch after parent cancel")
				return nil, nil
			},
		}
		svc := &GeminiMessagesCompatService{
			httpUpstream:  stub,
			tokenProvider: &GeminiTokenProvider{},
			cfg:           &config.Config{},
		}
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/chat/completions", bytes.NewReader(reqBody)).WithContext(budgetedCtx)

		res, err := svc.ForwardAsChatCompletions(budgetedCtx, c, account, reqBody)
		require.Nil(t, res)
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, 0, stub.calls)
	})

	t.Run("hard_deadline_during_503_backoff_stops_retry", func(t *testing.T) {
		execBudget := NewUpstreamExecutionBudget(4, time.Now().Add(60*time.Millisecond), 500*time.Millisecond)
		budgetedCtx := WithUpstreamExecutionBudget(context.Background(), execBudget)

		stub := &geminiCancelDrainUpstreamStub{
			onRequest: func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"overloaded"}}`)),
				}, nil
			},
		}
		svc := &GeminiMessagesCompatService{
			httpUpstream:  stub,
			tokenProvider: &GeminiTokenProvider{},
			cfg:           cfgWithRetry,
		}
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/chat/completions", bytes.NewReader(reqBody)).WithContext(budgetedCtx)

		res, err := svc.ForwardAsChatCompletions(budgetedCtx, c, account, reqBody)
		require.Nil(t, res)
		require.ErrorIs(t, err, ErrUpstreamHardDeadlineExceeded)
		require.Equal(t, 1, stub.calls)
	})
}

func TestGeminiOAuthSSE_TrailingUsagePreservesTerminalAndRejectsPrematureEOF_R2_2_R2_3(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("R2_2_trailing_usage_frame_preserves_SAFETY_finishReason", func(t *testing.T) {
		oauthSSE := `data: {"response":{"candidates":[{"content":{"parts":[{"text":"{\"partial\":"}]}}]}}` + "\n\n" +
			`data: {"response":{"candidates":[{"finishReason":"SAFETY"}]}}` + "\n\n" +
			`data: {"response":{"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":4}}}` + "\n\n"

		collected, usageObj, sawTerminal, err := collectGeminiSSEBudgeted(&config.Config{}, strings.NewReader(oauthSSE), true, nil)
		require.NoError(t, err)
		require.True(t, sawTerminal)
		require.Equal(t, "SAFETY", extractGeminiSafetyTerminalReason(collected))
		require.Equal(t, 12, usageObj.InputTokens)
		require.Equal(t, 4, usageObj.OutputTokens)

		collectedBytes, _ := json.Marshal(collected)
		ccResp, _, err := geminiResponseToChatCompletions(collected, "gemini-2.5-flash", collectedBytes, usageObj)
		require.NoError(t, err)
		require.Equal(t, "content_filter", ccResp.Choices[0].FinishReason)
	})

	t.Run("R2_2_trailing_usage_frame_preserves_MAX_TOKENS_finishReason", func(t *testing.T) {
		oauthSSE := `data: {"response":{"candidates":[{"content":{"parts":[{"text":"hello"}]}}]}}` + "\n\n" +
			`data: {"response":{"candidates":[{"finishReason":"MAX_TOKENS"}]}}` + "\n\n" +
			`data: {"response":{"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4}}}` + "\n\n"

		collected, usageObj, sawTerminal, err := collectGeminiSSEBudgeted(&config.Config{}, strings.NewReader(oauthSSE), true, nil)
		require.NoError(t, err)
		require.True(t, sawTerminal)
		require.Equal(t, "MAX_TOKENS", extractGeminiFinishReason(collected))
		require.Equal(t, 4, usageObj.OutputTokens)
	})

	t.Run("R2_2_trailing_usage_frame_preserves_promptFeedback_without_text_parts", func(t *testing.T) {
		oauthSSE := `data: {"response":{"promptFeedback":{"blockReason":"PROHIBITED_CONTENT"}}}` + "\n\n" +
			`data: {"response":{"usageMetadata":{"promptTokenCount":9,"candidatesTokenCount":0}}}` + "\n\n"

		collected, usageObj, sawTerminal, err := collectGeminiSSEBudgeted(&config.Config{}, strings.NewReader(oauthSSE), true, nil)
		require.NoError(t, err)
		require.True(t, sawTerminal)
		require.Equal(t, "PROMPT_BLOCKED:PROHIBITED_CONTENT", extractGeminiSafetyTerminalReason(collected))
		require.Equal(t, 9, usageObj.InputTokens)
	})

	t.Run("R2_3_premature_EOF_without_terminal_returns_error_with_observed_usage_and_no_200", func(t *testing.T) {
		// Upstream sends a coincidental valid JSON prefix + usage, then EOF with no finishReason / blockReason / [DONE].
		prematureSSE := `data: {"response":{"candidates":[{"content":{"parts":[{"text":"{\"ok\":true}"}]}}],"usageMetadata":{"promptTokenCount":18,"candidatesTokenCount":5}}}` + "\n\n"

		stub := &geminiCancelDrainUpstreamStub{
			onRequest: func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(prematureSSE)),
				}, nil
			},
		}
		svc := &GeminiMessagesCompatService{
			httpUpstream:  stub,
			tokenProvider: &GeminiTokenProvider{},
			cfg:           &config.Config{},
		}
		account := &Account{
			ID:          303,
			Platform:    PlatformGemini,
			Type:        AccountTypeOAuth,
			Credentials: map[string]any{"access_token": "ya29.test", "project_id": "proj-1"},
			Concurrency: 2,
		}
		reqBody := []byte(`{"model":"gemini-2.5-flash","stream":false,"messages":[{"role":"user","content":"return json"}]}`)

		// Budgeted (OpenRouter structured) path: must return ErrUpstreamStreamTruncated, preserve usage, and not write 200.
		budgetCtx, _, release := WithBufferedResponseBudget(context.Background(), DefaultOpenRouterMaxBufferedResponseBytes)
		defer release()
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/chat/completions", bytes.NewReader(reqBody)).WithContext(budgetCtx)

		res, err := svc.ForwardAsChatCompletions(budgetCtx, c, account, reqBody)
		require.ErrorIs(t, err, ErrUpstreamStreamTruncated)
		require.NotNil(t, res)
		require.True(t, res.StreamTruncated)
		require.Equal(t, 18, res.Usage.InputTokens)
		require.Equal(t, 5, res.Usage.OutputTokens)
		require.Equal(t, 0, rec.Body.Len(), "budgeted path must not write fake HTTP 200 body on premature EOF")
	})
}

// ============================================================================
// R3-1: OpenAI Responses buffered adapter preserves partial usage on deadline,
// client cancel, transport error, and premature EOF without terminal event
// ============================================================================

type r3ChunkedErrReader struct {
	chunks [][]byte
	idx    int
	err    error
}

func (r *r3ChunkedErrReader) Read(p []byte) (int, error) {
	if r.idx < len(r.chunks) {
		n := copy(p, r.chunks[r.idx])
		r.chunks[r.idx] = r.chunks[r.idx][n:]
		if len(r.chunks[r.idx]) == 0 {
			r.idx++
		}
		return n, nil
	}
	return 0, r.err
}

func (r *r3ChunkedErrReader) Close() error { return nil }

func TestOpenAIResponsesBuffered_PartialUsageAndTerminalClassification_R3_1(t *testing.T) {
	gin.SetMode(gin.TestMode)

	inProgressFrame := "event: response.in_progress\n" +
		"data: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\",\"usage\":{\"input_tokens\":18,\"output_tokens\":5,\"total_tokens\":23}}}\n\n"

	svc := &OpenAIGatewayService{cfg: &config.Config{}}
	acc := &Account{ID: 501, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}

	t.Run("hard_deadline_preserves_observed_usage_and_classifies_deadline", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		execBudget := NewUpstreamExecutionBudget(3, time.Now().Add(-time.Millisecond), time.Second)
		ctx := WithOpenRouterCompat(WithUpstreamExecutionBudget(context.Background(), execBudget))
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/chat/completions", nil).WithContext(ctx)

		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"x-request-id": []string{"req-r3-1-dl"}},
			Body: &r3ChunkedErrReader{
				chunks: [][]byte{[]byte(inProgressFrame)},
				err:    context.DeadlineExceeded,
			},
		}
		res, err := svc.handleChatBufferedStreamingResponse(resp, c, acc, "gpt-5", "gpt-5", "gpt-5", time.Now())
		require.ErrorIs(t, err, ErrUpstreamHardDeadlineExceeded)
		require.NotNil(t, res, "must return partial ForwardResult carrying observed usage")
		require.Equal(t, 18, res.Usage.InputTokens)
		require.Equal(t, 5, res.Usage.OutputTokens)
	})

	t.Run("client_cancel_preserves_observed_usage_and_classifies_canceled", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		parentCtx, cancel := context.WithCancel(WithOpenRouterCompat(context.Background()))
		cancel()
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/chat/completions", nil).WithContext(parentCtx)

		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"x-request-id": []string{"req-r3-1-cancel"}},
			Body: &r3ChunkedErrReader{
				chunks: [][]byte{[]byte(inProgressFrame)},
				err:    context.Canceled,
			},
		}
		res, err := svc.handleChatBufferedStreamingResponse(resp, c, acc, "gpt-5", "gpt-5", "gpt-5", time.Now())
		require.ErrorIs(t, err, context.Canceled)
		require.NotNil(t, res)
		require.Equal(t, 18, res.Usage.InputTokens)
		require.Equal(t, 5, res.Usage.OutputTokens)
	})

	t.Run("premature_EOF_without_terminal_preserves_usage_and_returns_ErrUpstreamStreamTruncated", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		ctx := WithOpenRouterCompat(context.Background())
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/chat/completions", nil).WithContext(ctx)

		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"x-request-id": []string{"req-r3-1-eof"}},
			Body:       io.NopCloser(strings.NewReader(inProgressFrame)),
		}
		res, err := svc.handleChatBufferedStreamingResponse(resp, c, acc, "gpt-5", "gpt-5", "gpt-5", time.Now())
		require.ErrorIs(t, err, ErrUpstreamStreamTruncated)
		require.NotNil(t, res)
		require.True(t, res.StreamTruncated)
		require.Equal(t, 18, res.Usage.InputTokens)
		require.Equal(t, 5, res.Usage.OutputTokens)
		require.Equal(t, 0, rec.Body.Len(), "compat mode lets orchestrator settle before writing error")
	})

	t.Run("normal_key_without_compat_preserves_legacy_nil_result_on_EOF", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"x-request-id": []string{"req-r3-1-legacy"}},
			Body:       io.NopCloser(strings.NewReader(inProgressFrame)),
		}
		res, err := svc.handleChatBufferedStreamingResponse(resp, c, acc, "gpt-5", "gpt-5", "gpt-5", time.Now())
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrUpstreamStreamTruncated)
		require.Nil(t, res)
		require.Equal(t, http.StatusBadGateway, rec.Code)
	})
}

// ============================================================================
// R3-2: OpenAI native Anthropic protocol branch binds hard deadline, checks
// pre-dispatch cancellation, preserves partial usage on timeout, and respects
// attempt budget exhaustion
// ============================================================================

type r3NativeAnthropicUpstreamStub struct {
	mu          sync.Mutex
	calls       int
	sawDeadline bool
	onDo        func(req *http.Request) (*http.Response, error)
}

func (s *r3NativeAnthropicUpstreamStub) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	s.mu.Lock()
	s.calls++
	_, hasDL := req.Context().Deadline()
	s.sawDeadline = hasDL
	fn := s.onDo
	s.mu.Unlock()
	return fn(req)
}

func (s *r3NativeAnthropicUpstreamStub) DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return s.Do(req, proxyURL, accountID, accountConcurrency)
}

func TestOpenAINativeAnthropic_HardDeadlinePartialUsageAndBudget_R3_2(t *testing.T) {
	gin.SetMode(gin.TestMode)
	reqBody := []byte(`{"model":"k3","messages":[{"role":"user","content":"hi"}],"stream":false}`)

	t.Run("hard_deadline_penetrates_detach_and_aborts_slow_upstream", func(t *testing.T) {
		stub := &r3NativeAnthropicUpstreamStub{
			onDo: func(req *http.Request) (*http.Response, error) {
				select {
				case <-req.Context().Done():
					return nil, req.Context().Err()
				case <-time.After(150 * time.Millisecond):
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader("")),
					}, nil
				}
			},
		}
		svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: stub}
		account := nativeAnthropicTestAccount()

		execBudget := NewUpstreamExecutionBudget(3, time.Now().Add(50*time.Millisecond), 20*time.Millisecond)
		ctx := WithOpenRouterCompat(WithUpstreamExecutionBudget(context.Background(), execBudget))
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/chat/completions", bytes.NewReader(reqBody)).WithContext(ctx)

		start := time.Now()
		_, err := svc.ForwardAsChatCompletions(ctx, c, account, reqBody, "", "")
		elapsed := time.Since(start)

		require.ErrorIs(t, err, ErrUpstreamHardDeadlineExceeded)
		require.True(t, stub.sawDeadline, "outbound native Anthropic HTTP request must carry absolute hard deadline")
		require.Less(t, elapsed, 120*time.Millisecond, "must abort near 50ms hard deadline rather than waiting 150ms")
		require.Equal(t, 1, stub.calls)
	})

	t.Run("mid_stream_hard_deadline_timeout_preserves_partial_usage", func(t *testing.T) {
		pr, pw := io.Pipe()
		stub := &r3NativeAnthropicUpstreamStub{
			onDo: func(req *http.Request) (*http.Response, error) {
				go func() {
					_, _ = io.WriteString(pw, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_nat\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"k3\",\"content\":[],\"usage\":{\"input_tokens\":27,\"output_tokens\":4}}}\n\n")
					<-req.Context().Done()
					_ = pw.CloseWithError(req.Context().Err())
				}()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       pr,
				}, nil
			},
		}
		svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: stub}
		account := nativeAnthropicTestAccount()

		execBudget := NewUpstreamExecutionBudget(3, time.Now().Add(60*time.Millisecond), 20*time.Millisecond)
		ctx := WithOpenRouterCompat(WithUpstreamExecutionBudget(context.Background(), execBudget))
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/chat/completions", bytes.NewReader(reqBody)).WithContext(ctx)

		res, err := svc.ForwardAsChatCompletions(ctx, c, account, reqBody, "", "")
		require.ErrorIs(t, err, ErrUpstreamHardDeadlineExceeded)
		require.NotNil(t, res, "must preserve observed partial usage when native Anthropic SSE times out on hard deadline")
		require.Equal(t, 27, res.Usage.InputTokens)
		require.Equal(t, 4, res.Usage.OutputTokens)
	})

	t.Run("pre_canceled_parent_and_exhausted_attempt_budget_dispatch_zero_calls", func(t *testing.T) {
		stub := &r3NativeAnthropicUpstreamStub{
			onDo: func(req *http.Request) (*http.Response, error) {
				t.Fatal("must not dispatch HTTP call")
				return nil, nil
			},
		}
		svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: stub}
		account := nativeAnthropicTestAccount()

		// 1. Pre-canceled parent ctx
		parentCtx, cancel := context.WithCancel(context.Background())
		cancel()
		execBudget := NewUpstreamExecutionBudget(3, time.Now().Add(time.Second), 20*time.Millisecond)
		ctxCanceled := WithOpenRouterCompat(WithUpstreamExecutionBudget(parentCtx, execBudget))
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/chat/completions", bytes.NewReader(reqBody)).WithContext(ctxCanceled)
		_, err := svc.ForwardAsChatCompletions(ctxCanceled, c, account, reqBody, "", "")
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, 0, stub.calls)

		// 2. Exhausted attempt budget
		exhaustedBudget := NewUpstreamExecutionBudget(1, time.Now().Add(time.Second), 20*time.Millisecond)
		ctxExhausted := WithOpenRouterCompat(WithUpstreamExecutionBudget(context.Background(), exhaustedBudget))
		require.NoError(t, ConsumeUpstreamAttempt(ctxExhausted))
		rec2 := httptest.NewRecorder()
		c2, _ := gin.CreateTestContext(rec2)
		c2.Request = httptest.NewRequest(http.MethodPost, "/api/v1/chat/completions", bytes.NewReader(reqBody)).WithContext(ctxExhausted)
		_, err = svc.ForwardAsChatCompletions(ctxExhausted, c2, account, reqBody, "", "")
		require.ErrorIs(t, err, ErrUpstreamAttemptBudgetExceeded)
		require.Equal(t, 0, stub.calls)
	})
}

// ============================================================================
// R3-4: Buffered aggregation reserves structural overhead, message_start
// content, output_item slots before retention, and EOF parser.Finish() tail frame
// ============================================================================

func TestBufferedAggregationMemoryBudgets_AnthropicAndOpenAI_R3_4(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("anthropic_3000_empty_content_blocks_hits_512B_budget_with_usage", func(t *testing.T) {
		var sse bytes.Buffer
		sse.WriteString("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-3-7-sonnet\",\"content\":[],\"usage\":{\"input_tokens\":33,\"output_tokens\":2}}}\n\n")
		for i := 0; i < 3000; i++ {
			sse.WriteString("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		}
		sse.WriteString("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":10}}\n\n")
		sse.WriteString("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")

		shared := pkghttputil.NewBodyMemoryBudget(1024 * 1024)
		rootCtx, relRoot := pkghttputil.WithRequestBodyMemoryBudget(context.Background(), shared)
		defer relRoot()
		bCtx, respBudget, relB := WithBufferedResponseBudget(rootCtx, 512)
		defer relB()

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/chat/completions", nil).WithContext(bCtx)

		gw := &GatewayService{cfg: &config.Config{}}
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"x-request-id": []string{"req-anth-empty-blocks"}},
			Body:       io.NopCloser(strings.NewReader(sse.String())),
		}
		res, err := gw.handleCCBufferedFromAnthropic(resp, c, "claude-3-7-sonnet", "claude-3-7-sonnet", nil, time.Now())
		require.ErrorIs(t, err, ErrBufferedResponseTooLarge)
		require.NotNil(t, res)
		require.Equal(t, 33, res.Usage.InputTokens)
		require.Greater(t, respBudget.Used(), int64(0))
		require.LessOrEqual(t, respBudget.Used(), int64(512))
	})

	t.Run("anthropic_message_start_initial_content_checked_against_budget", func(t *testing.T) {
		bigText := strings.Repeat("x", 1024)
		sse := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m2\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-3-7-sonnet\",\"content\":[{\"type\":\"text\",\"text\":\"" + bigText + "\"}],\"usage\":{\"input_tokens\":19,\"output_tokens\":3}}}\n\n" +
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"

		shared := pkghttputil.NewBodyMemoryBudget(1024 * 1024)
		rootCtx, relRoot := pkghttputil.WithRequestBodyMemoryBudget(context.Background(), shared)
		defer relRoot()
		bCtx, _, relB := WithBufferedResponseBudget(rootCtx, 256)
		defer relB()

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/chat/completions", nil).WithContext(bCtx)

		gw := &GatewayService{cfg: &config.Config{}}
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader(sse)),
		}
		res, err := gw.handleCCBufferedFromAnthropic(resp, c, "claude-3-7-sonnet", "claude-3-7-sonnet", nil, time.Now())
		require.ErrorIs(t, err, ErrBufferedResponseTooLarge)
		require.NotNil(t, res)
		require.Equal(t, 19, res.Usage.InputTokens)
	})

	t.Run("openai_responses_output_item_added_reserved_before_outputSlots", func(t *testing.T) {
		var sse bytes.Buffer
		sse.WriteString("event: response.in_progress\ndata: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"r1\",\"status\":\"in_progress\",\"usage\":{\"input_tokens\":21,\"output_tokens\":2}}}\n\n")
		for i := 0; i < 50; i++ {
			sse.WriteString("event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"msg_item\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"\"}]}}\n\n")
		}

		shared := pkghttputil.NewBodyMemoryBudget(1024 * 1024)
		rootCtx, relRoot := pkghttputil.WithRequestBodyMemoryBudget(context.Background(), shared)
		defer relRoot()
		bCtx, respBudget, relB := WithBufferedResponseBudget(rootCtx, 512)
		defer relB()

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/chat/completions", nil).WithContext(bCtx)

		svc := &OpenAIGatewayService{cfg: &config.Config{}}
		acc := &Account{ID: 601, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader(sse.String())),
		}
		_, usage, _, _, err := svc.readOpenAICompatBufferedTerminal(resp, c, acc, "test", "req-oa-slots")
		require.ErrorIs(t, err, ErrBufferedResponseTooLarge)
		require.Equal(t, 21, usage.InputTokens)
		require.Greater(t, respBudget.Used(), int64(0))
		require.LessOrEqual(t, respBudget.Used(), int64(512))
	})

	t.Run("openai_responses_EOF_tail_frame_enforces_budget_and_preserves_usage", func(t *testing.T) {
		// No trailing blank line so the terminal event is processed in parser.Finish() at EOF.
		bigText := strings.Repeat("z", 1024)
		tailOnlySSE := "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r_tail\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"" + bigText + "\"}]}],\"usage\":{\"input_tokens\":44,\"output_tokens\":11,\"total_tokens\":55}}}"

		shared := pkghttputil.NewBodyMemoryBudget(1024 * 1024)
		rootCtx, relRoot := pkghttputil.WithRequestBodyMemoryBudget(context.Background(), shared)
		defer relRoot()
		bCtx, _, relB := WithBufferedResponseBudget(rootCtx, 512)
		defer relB()

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/chat/completions", nil).WithContext(bCtx)

		svc := &OpenAIGatewayService{cfg: &config.Config{}}
		acc := &Account{ID: 602, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader(tailOnlySSE)),
		}
		_, usage, _, _, err := svc.readOpenAICompatBufferedTerminal(resp, c, acc, "test", "req-oa-tail")
		require.ErrorIs(t, err, ErrBufferedResponseTooLarge)
		require.Equal(t, 44, usage.InputTokens)
		require.Equal(t, 11, usage.OutputTokens)
	})
}

// ============================================================================
// R3-5: Gemini missing-finishReason SSE preserves legacy HEAD behavior for
// normal keys while enforcing strict truncation contract for OpenRouter keys
// ============================================================================

func TestGeminiOAuthSSE_NormalKeyBaselineVsOpenRouterCompatIsolation_R3_5(t *testing.T) {
	gin.SetMode(gin.TestMode)

	noFinishSSE := `data: {"response":{"candidates":[{"content":{"parts":[{"text":"{\"ok\":true}"}]}}],"usageMetadata":{"promptTokenCount":18,"candidatesTokenCount":5}}}` + "\n\n"

	newService := func() (*GeminiMessagesCompatService, *Account) {
		stub := &geminiCancelDrainUpstreamStub{
			onRequest: func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(noFinishSSE)),
				}, nil
			},
		}
		svc := &GeminiMessagesCompatService{
			httpUpstream:  stub,
			tokenProvider: &GeminiTokenProvider{},
			cfg:           &config.Config{},
		}
		account := &Account{
			ID:          305,
			Platform:    PlatformGemini,
			Type:        AccountTypeOAuth,
			Credentials: map[string]any{"access_token": "ya29.test", "project_id": "proj-1"},
			Concurrency: 2,
		}
		return svc, account
	}

	t.Run("normal_key_non_stream_preserves_HEAD_HTTP_200", func(t *testing.T) {
		svc, account := newService()
		reqBody := []byte(`{"model":"gemini-2.5-flash","stream":false,"messages":[{"role":"user","content":"hi"}]}`)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(reqBody))

		res, err := svc.ForwardAsChatCompletions(c.Request.Context(), c, account, reqBody)
		require.NoError(t, err)
		require.NotNil(t, res)
		require.False(t, res.StreamTruncated)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Contains(t, rec.Body.String(), `"ok\":true`)
		require.Equal(t, 18, res.Usage.InputTokens)
		require.Equal(t, 5, res.Usage.OutputTokens)
	})

	t.Run("normal_key_stream_preserves_HEAD_closing_chunk_and_DONE", func(t *testing.T) {
		svc, account := newService()
		reqBody := []byte(`{"model":"gemini-2.5-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(reqBody))

		res, err := svc.ForwardAsChatCompletions(c.Request.Context(), c, account, reqBody)
		require.NoError(t, err)
		require.NotNil(t, res)
		require.False(t, res.StreamTruncated)
		require.Contains(t, rec.Body.String(), "data: [DONE]\n\n", "normal key streaming must preserve legacy [DONE] finalization")
	})

	t.Run("openrouter_compat_non_stream_rejects_truncation_with_usage", func(t *testing.T) {
		svc, account := newService()
		reqBody := []byte(`{"model":"gemini-2.5-flash","stream":false,"messages":[{"role":"user","content":"hi"}]}`)
		compatCtx := WithOpenRouterCompat(context.Background())
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/chat/completions", bytes.NewReader(reqBody)).WithContext(compatCtx)

		res, err := svc.ForwardAsChatCompletions(compatCtx, c, account, reqBody)
		require.ErrorIs(t, err, ErrUpstreamStreamTruncated)
		require.NotNil(t, res)
		require.True(t, res.StreamTruncated)
		require.Equal(t, 18, res.Usage.InputTokens)
		require.Equal(t, 5, res.Usage.OutputTokens)
	})

	t.Run("openrouter_compat_stream_never_synthesizes_DONE_and_marks_truncated", func(t *testing.T) {
		svc, account := newService()
		reqBody := []byte(`{"model":"gemini-2.5-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		compatCtx := WithOpenRouterCompat(context.Background())
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/chat/completions", bytes.NewReader(reqBody)).WithContext(compatCtx)

		res, err := svc.ForwardAsChatCompletions(compatCtx, c, account, reqBody)
		require.NoError(t, err)
		require.NotNil(t, res)
		require.True(t, res.StreamTruncated)
		require.NotContains(t, rec.Body.String(), "data: [DONE]", "compat streaming must never synthesize [DONE] on truncated stream")
		require.Equal(t, 18, res.Usage.InputTokens)
		require.Equal(t, 5, res.Usage.OutputTokens)
	})
}
