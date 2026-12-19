package service

import (
	"context"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openrouter"
	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
)

const (
	OpenRouterTerminalCompleted           = "completed"
	OpenRouterTerminalUpstreamError       = "upstream_error"
	OpenRouterTerminalSchemaExhausted     = "schema_exhausted"
	OpenRouterTerminalClientCanceled      = "client_canceled"
	OpenRouterTerminalStreamError         = "stream_error"
	OpenRouterTerminalRecoveredAfterCrash = "recovered_after_crash"

	OpenRouterRoundKindInitial   = "initial"
	OpenRouterRoundKindRepair    = "repair"
	OpenRouterRoundKindRecovered = "recovered"

	OpenRouterRoundStatusCompleted        = "completed"
	OpenRouterRoundStatusValidationFailed = "validation_failed"
	OpenRouterRoundStatusUpstreamError    = "upstream_error"
	OpenRouterRoundStatusStreamError      = "stream_error"
	OpenRouterRoundStatusRecovered        = "recovered"

	OpenRouterExportMaxRecords = 200
	OpenRouterExportBatchSize  = 25

	openRouterMaintenanceTaskName      = "openrouter:request_maintenance"
	openRouterMaintenanceInitialTask   = "openrouter:request_maintenance_initial"
	openRouterMaintenanceInterval      = 5 * time.Minute
	openRouterMaintenanceInitialDelay  = 15 * time.Second
	openRouterCleanupBatchSize         = 100
	openRouterCleanupMaxBatchesPerTick = 10
	openRouterReconcileLookback        = 24 * time.Hour
	openRouterReconcileMinAge          = 5 * time.Minute
	openRouterReconcileBatchSize       = 50
)

var (
	ErrOpenRouterRequestNotFound = infraerrors.New(http.StatusNotFound, "OPENROUTER_REQUEST_NOT_FOUND", "OpenRouter request record not found")
	orRoundSuffixRe              = regexp.MustCompile(`:or-r(\d+)$`)
)

// ParseOpenRouterRoundIndex extracts the logical round index from a usage_logs.request_id
// formatted as "<base>:or-r<N>". Returns (index, true) when matched.
func ParseOpenRouterRoundIndex(requestID string) (int, bool) {
	m := orRoundSuffixRe.FindStringSubmatch(strings.TrimSpace(requestID))
	if len(m) != 2 {
		return 0, false
	}
	idx, err := strconv.Atoi(m[1])
	if err != nil || idx < 0 {
		return 0, false
	}
	return idx, true
}

// OpenRouterRequestRecord represents an aggregated OpenRouter compatibility mode request.
type OpenRouterRequestRecord struct {
	ID                       int64
	RequestUID               string
	UserID                   int64
	APIKeyID                 int64
	GroupID                  *int64
	RequestedModel           string
	Stream                   bool
	StructuredOutput         bool
	ResponseFormatType       string
	RoundCount               int
	HTTPStatus               int
	TerminalType             string
	ErrorSummary             *string
	TotalInputTokens         int
	TotalOutputTokens        int
	TotalCacheCreationTokens int
	TotalCacheReadTokens     int
	TotalTokens              int
	TotalStandardCost        float64
	TotalActualCost          float64
	TotalAccountCost         float64
	TotalDurationMs          int
	FirstTokenMs             *int
	DebugLogged              bool
	DebugExpired             bool
	DebugExpiresAt           *time.Time
	DebugCleanedAt           *time.Time
	ClientRequestBody        *string
	ClientRequestTruncated   bool
	ClientResponseBody       *string
	ClientResponseTruncated  bool
	CreatedAt                time.Time

	// Hydrated display metadata (loaded via JOIN / batch query)
	UserEmail  string
	Username   string
	APIKeyName string
	GroupName  string

	Rounds []OpenRouterRequestRound
}

// OpenRouterRequestRound represents one logical round within an OpenRouter request
// (excludes intra-round failover retries).
type OpenRouterRequestRound struct {
	ID                        int64
	OpenRouterRequestID       int64
	RoundIndex                int
	RoundKind                 string
	UsageLogRequestID         *string
	AccountID                 *int64
	AccountName               *string
	Platform                  *string
	ChannelID                 *int64
	UpstreamModel             *string
	UpstreamEndpoint          *string
	HTTPStatus                int
	Status                    string
	ValidationSummary         *string
	InputTokens               int
	OutputTokens              int
	CacheCreationTokens       int
	CacheReadTokens           int
	TotalTokens               int
	StandardCost              float64
	ActualCost                float64
	AccountRateMultiplier     *float64
	AccountCost               float64
	DurationMs                int
	FirstTokenMs              *int
	UpstreamRequestBody       *string
	UpstreamRequestTruncated  bool
	UpstreamResponseBody      *string
	UpstreamResponseTruncated bool
	CreatedAt                 time.Time
}

// OpenRouterRequestListFilters defines filter criteria for listing and exporting OR requests.
type OpenRouterRequestListFilters struct {
	UserID           int64
	APIKeyID         int64
	AccountID        int64
	GroupID          int64
	Model            string
	Stream           *bool
	TerminalType     string
	StructuredOutput *bool
	DebugLogged      *bool
	StartTime        *time.Time
	EndTime          *time.Time
}

// OpenRouterRequestRepository persists and queries aggregated OpenRouter request records.
type OpenRouterRequestRepository interface {
	CreateWithRounds(ctx context.Context, record *OpenRouterRequestRecord) error
	List(ctx context.Context, params pagination.PaginationParams, filters OpenRouterRequestListFilters) ([]OpenRouterRequestRecord, *pagination.PaginationResult, error)
	GetByID(ctx context.Context, id int64) (*OpenRouterRequestRecord, error)
	ListForExportBatch(ctx context.Context, filters OpenRouterRequestListFilters, beforeID int64, limit int) ([]OpenRouterRequestRecord, error)
	CleanExpiredDebugPayloads(ctx context.Context, now time.Time, batchSize int) (int64, error)
	ReconcileOrphanedUsageLogs(ctx context.Context, now time.Time, lookback, minAge time.Duration, batchSize int) (int, error)
}

// OpenRouterRequestService coordinates OR request persistence, querying, streaming export,
// shared debug capture memory budgeting, scheduled payload expiry cleanup, and crash reconciliation.
type OpenRouterRequestService struct {
	repo        OpenRouterRequestRepository
	timingWheel *TimingWheelService
	debugBudget *openrouter.DebugCaptureBudget

	mu          sync.Mutex
	started     bool
	stopped     bool
	stopCtx     context.Context
	stopCancel  context.CancelFunc
	wg          sync.WaitGroup
	tickRunning atomic.Bool
}

// NewOpenRouterRequestService creates a new OpenRouterRequestService with an isolated global
// 32 MiB debug capture budget.
func NewOpenRouterRequestService(repo OpenRouterRequestRepository, timingWheel *TimingWheelService) *OpenRouterRequestService {
	return &OpenRouterRequestService{
		repo:        repo,
		timingWheel: timingWheel,
		debugBudget: openrouter.NewDebugCaptureBudget(openrouter.DefaultDebugCaptureBudgetBytes),
	}
}

// DebugBudget returns the global concurrent debug memory budget shared across OR requests.
func (s *OpenRouterRequestService) DebugBudget() *openrouter.DebugCaptureBudget {
	if s == nil {
		return nil
	}
	return s.debugBudget
}

// Start registers the periodic debug cleanup & crash reconciliation task on TimingWheelService
// and schedules an initial run shortly after startup.
func (s *OpenRouterRequestService) Start() {
	if s == nil || s.timingWheel == nil || s.repo == nil {
		return
	}
	s.mu.Lock()
	if s.started || s.stopped {
		s.mu.Unlock()
		return
	}
	s.stopCtx, s.stopCancel = context.WithCancel(context.Background())
	s.started = true
	s.mu.Unlock()

	s.timingWheel.Schedule(openRouterMaintenanceInitialTask, openRouterMaintenanceInitialDelay, s.triggerMaintenanceTick)
	s.timingWheel.ScheduleRecurring(openRouterMaintenanceTaskName, openRouterMaintenanceInterval, s.triggerMaintenanceTick)
}

// Stop cancels scheduled tasks and waits for any in-flight maintenance tick to finish.
func (s *OpenRouterRequestService) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.stopped = true
	cancel := s.stopCancel
	tw := s.timingWheel
	s.mu.Unlock()

	if tw != nil {
		tw.Cancel(openRouterMaintenanceInitialTask)
		tw.Cancel(openRouterMaintenanceTaskName)
	}
	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
}

func (s *OpenRouterRequestService) triggerMaintenanceTick() {
	if s == nil || !s.tickRunning.CompareAndSwap(false, true) {
		return
	}
	s.mu.Lock()
	if s.stopped || s.stopCtx == nil {
		s.mu.Unlock()
		s.tickRunning.Store(false)
		return
	}
	baseCtx := s.stopCtx
	s.wg.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.wg.Done()
		defer s.tickRunning.Store(false)
		ctx, cancel := context.WithTimeout(baseCtx, 45*time.Second)
		defer cancel()
		s.RunMaintenanceOnce(ctx)
	}()
}

// RunMaintenanceOnce executes expired debug payload cleanup and orphaned crash-window reconciliation.
func (s *OpenRouterRequestService) RunMaintenanceOnce(ctx context.Context) {
	if s == nil || s.repo == nil {
		return
	}
	if cleaned, err := s.CleanExpiredDebugPayloads(ctx); err != nil {
		logger.LegacyPrintf("service.openrouter_request", "clean expired debug payloads failed: %v", err)
	} else if cleaned > 0 {
		logger.LegacyPrintf("service.openrouter_request", "cleaned %d expired OpenRouter debug payload records", cleaned)
	}

	if recovered, err := s.ReconcileOrphanedOpenRouterRequests(ctx); err != nil {
		logger.LegacyPrintf("service.openrouter_request", "reconcile orphaned OpenRouter requests failed: %v", err)
	} else if recovered > 0 {
		logger.LegacyPrintf("service.openrouter_request", "recovered %d orphaned OpenRouter billing records after crash window", recovered)
	}
}

// Create atomically persists the aggregated OpenRouter request and all its logical rounds.
func (s *OpenRouterRequestService) Create(ctx context.Context, record *OpenRouterRequestRecord) error {
	if s == nil || s.repo == nil || record == nil {
		return nil
	}
	return s.repo.CreateWithRounds(ctx, record)
}

// List returns paginated OpenRouter request summaries (excluding large payload bodies).
func (s *OpenRouterRequestService) List(ctx context.Context, params pagination.PaginationParams, filters OpenRouterRequestListFilters) ([]OpenRouterRequestRecord, *pagination.PaginationResult, error) {
	if s == nil || s.repo == nil {
		return []OpenRouterRequestRecord{}, &pagination.PaginationResult{Page: params.Page, PageSize: params.Limit()}, nil
	}
	return s.repo.List(ctx, params, filters)
}

// GetByIDForUser retrieves a single OpenRouter request detail owned by userID.
func (s *OpenRouterRequestService) GetByIDForUser(ctx context.Context, id, userID int64) (*OpenRouterRequestRecord, error) {
	if s == nil || s.repo == nil {
		return nil, ErrOpenRouterRequestNotFound
	}
	rec, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if rec.UserID != userID {
		return nil, ErrOpenRouterRequestNotFound
	}
	return rec, nil
}

// GetByIDForAdmin retrieves any OpenRouter request detail for an administrator.
func (s *OpenRouterRequestService) GetByIDForAdmin(ctx context.Context, id int64) (*OpenRouterRequestRecord, error) {
	if s == nil || s.repo == nil {
		return nil, ErrOpenRouterRequestNotFound
	}
	return s.repo.GetByID(ctx, id)
}

// StreamExport iterates through matching OpenRouter requests in bounded keyset batches
// up to maxRecords, invoking emit for each record so callers can stream JSON directly to HTTP
// without buffering all debug payloads in memory.
func (s *OpenRouterRequestService) StreamExport(
	ctx context.Context,
	filters OpenRouterRequestListFilters,
	maxRecords int,
	emit func(*OpenRouterRequestRecord) error,
) (exported int, truncated bool, err error) {
	if s == nil || s.repo == nil || emit == nil {
		return 0, false, nil
	}
	if maxRecords <= 0 {
		maxRecords = OpenRouterExportMaxRecords
	}

	var beforeID int64
	for exported < maxRecords {
		if ctx.Err() != nil {
			return exported, truncated, ctx.Err()
		}
		remain := maxRecords - exported
		batchLimit := OpenRouterExportBatchSize
		if remain < batchLimit {
			batchLimit = remain
		}
		// Fetch one extra item when hitting the final batch to accurately detect truncation.
		fetchLimit := batchLimit
		checkingLimit := remain <= batchLimit
		if checkingLimit {
			fetchLimit = remain + 1
		}

		batch, err := s.repo.ListForExportBatch(ctx, filters, beforeID, fetchLimit)
		if err != nil {
			return exported, truncated, err
		}
		if len(batch) == 0 {
			break
		}
		if checkingLimit && len(batch) > remain {
			truncated = true
			batch = batch[:remain]
		}
		for i := range batch {
			if err := emit(&batch[i]); err != nil {
				return exported, truncated, err
			}
			exported++
			beforeID = batch[i].ID
		}
		if len(batch) < batchLimit {
			break
		}
	}
	return exported, truncated, nil
}

// CleanExpiredDebugPayloads clears expired stage ①②③④ payload bodies in batches while keeping
// the master billing record and logical round billing details intact.
func (s *OpenRouterRequestService) CleanExpiredDebugPayloads(ctx context.Context) (int64, error) {
	if s == nil || s.repo == nil {
		return 0, nil
	}
	now := time.Now().UTC()
	var total int64
	for i := 0; i < openRouterCleanupMaxBatchesPerTick; i++ {
		if ctx.Err() != nil {
			return total, ctx.Err()
		}
		n, err := s.repo.CleanExpiredDebugPayloads(ctx, now, openRouterCleanupBatchSize)
		if err != nil {
			return total, err
		}
		total += n
		if n < openRouterCleanupBatchSize {
			break
		}
	}
	return total, nil
}

// ReconcileOrphanedOpenRouterRequests scans recent (24h lookback, >=5m old) usage_logs with
// non-null openrouter_request_id whose master record is missing (SIGKILL/OOM crash window)
// and idempotently reconstructs billing-only master & round records.
func (s *OpenRouterRequestService) ReconcileOrphanedOpenRouterRequests(ctx context.Context) (int, error) {
	if s == nil || s.repo == nil {
		return 0, nil
	}
	return s.repo.ReconcileOrphanedUsageLogs(
		ctx,
		time.Now().UTC(),
		openRouterReconcileLookback,
		openRouterReconcileMinAge,
		openRouterReconcileBatchSize,
	)
}
