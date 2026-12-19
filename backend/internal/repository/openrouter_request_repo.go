package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

type openRouterRequestRepository struct {
	db *sql.DB
}

// NewOpenRouterRequestRepository creates a PostgreSQL repository for OpenRouter request records.
func NewOpenRouterRequestRepository(db *sql.DB) service.OpenRouterRequestRepository {
	return &openRouterRequestRepository{db: db}
}

func (r *openRouterRequestRepository) CreateWithRounds(ctx context.Context, record *service.OpenRouterRequestRecord) error {
	if r == nil || r.db == nil || record == nil {
		return nil
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin openrouter request tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := insertOpenRouterRequestTx(ctx, tx, record); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit openrouter request tx: %w", err)
	}
	return nil
}

func insertOpenRouterRequestTx(ctx context.Context, tx *sql.Tx, record *service.OpenRouterRequestRecord) error {
	createdAt := record.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}

	const insertMasterSQL = `
		INSERT INTO openrouter_requests (
			request_uid,
			user_id,
			api_key_id,
			group_id,
			requested_model,
			stream,
			structured_output,
			response_format_type,
			round_count,
			http_status,
			terminal_type,
			error_summary,
			total_input_tokens,
			total_output_tokens,
			total_cache_creation_tokens,
			total_cache_read_tokens,
			total_tokens,
			total_standard_cost,
			total_actual_cost,
			total_account_cost,
			total_duration_ms,
			first_token_ms,
			debug_logged,
			debug_expired,
			debug_expires_at,
			debug_cleaned_at,
			client_request_body,
			client_request_truncated,
			client_response_body,
			client_response_truncated,
			created_at
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8, $9, $10,
			$11, $12, $13, $14, $15, $16, $17, $18, $19, $20,
			$21, $22, $23, $24, $25, $26, $27, $28, $29, $30,
			$31
		)
		ON CONFLICT (request_uid) DO NOTHING
		RETURNING id
	`

	var masterID int64
	err := tx.QueryRowContext(
		ctx,
		insertMasterSQL,
		record.RequestUID,
		record.UserID,
		record.APIKeyID,
		nullInt64(record.GroupID),
		record.RequestedModel,
		record.Stream,
		record.StructuredOutput,
		record.ResponseFormatType,
		record.RoundCount,
		record.HTTPStatus,
		record.TerminalType,
		nullString(record.ErrorSummary),
		record.TotalInputTokens,
		record.TotalOutputTokens,
		record.TotalCacheCreationTokens,
		record.TotalCacheReadTokens,
		record.TotalTokens,
		record.TotalStandardCost,
		record.TotalActualCost,
		record.TotalAccountCost,
		record.TotalDurationMs,
		nullInt(record.FirstTokenMs),
		record.DebugLogged,
		record.DebugExpired,
		nullTime(record.DebugExpiresAt),
		nullTime(record.DebugCleanedAt),
		nullString(record.ClientRequestBody),
		record.ClientRequestTruncated,
		nullString(record.ClientResponseBody),
		record.ClientResponseTruncated,
		createdAt,
	).Scan(&masterID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// Idempotent conflict: request_uid already persisted.
			return nil
		}
		return fmt.Errorf("insert openrouter_requests: %w", err)
	}
	record.ID = masterID
	record.CreatedAt = createdAt

	if len(record.Rounds) == 0 {
		return nil
	}

	const insertRoundSQL = `
		INSERT INTO openrouter_request_rounds (
			openrouter_request_id,
			round_index,
			round_kind,
			usage_log_request_id,
			account_id,
			account_name,
			platform,
			channel_id,
			upstream_model,
			upstream_endpoint,
			http_status,
			status,
			validation_summary,
			input_tokens,
			output_tokens,
			cache_creation_tokens,
			cache_read_tokens,
			total_tokens,
			standard_cost,
			actual_cost,
			account_rate_multiplier,
			account_cost,
			duration_ms,
			first_token_ms,
			upstream_request_body,
			upstream_request_truncated,
			upstream_response_body,
			upstream_response_truncated,
			created_at
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8, $9, $10,
			$11, $12, $13, $14, $15, $16, $17, $18, $19, $20,
			$21, $22, $23, $24, $25, $26, $27, $28, $29
		)
		ON CONFLICT (openrouter_request_id, round_index) DO NOTHING
	`

	for i := range record.Rounds {
		rd := &record.Rounds[i]
		rdCreated := rd.CreatedAt
		if rdCreated.IsZero() {
			rdCreated = createdAt
		}
		if _, err := tx.ExecContext(
			ctx,
			insertRoundSQL,
			masterID,
			rd.RoundIndex,
			rd.RoundKind,
			nullString(rd.UsageLogRequestID),
			nullInt64(rd.AccountID),
			nullString(rd.AccountName),
			nullString(rd.Platform),
			nullInt64(rd.ChannelID),
			nullString(rd.UpstreamModel),
			nullString(rd.UpstreamEndpoint),
			rd.HTTPStatus,
			rd.Status,
			nullString(rd.ValidationSummary),
			rd.InputTokens,
			rd.OutputTokens,
			rd.CacheCreationTokens,
			rd.CacheReadTokens,
			rd.TotalTokens,
			rd.StandardCost,
			rd.ActualCost,
			nullFloat64(rd.AccountRateMultiplier),
			rd.AccountCost,
			rd.DurationMs,
			nullInt(rd.FirstTokenMs),
			nullString(rd.UpstreamRequestBody),
			rd.UpstreamRequestTruncated,
			nullString(rd.UpstreamResponseBody),
			rd.UpstreamResponseTruncated,
			rdCreated,
		); err != nil {
			return fmt.Errorf("insert openrouter_request_rounds[%d]: %w", rd.RoundIndex, err)
		}
		rd.OpenRouterRequestID = masterID
		rd.CreatedAt = rdCreated
	}
	return nil
}

func buildOpenRouterListWhere(filters service.OpenRouterRequestListFilters, alias string, extraCond string, extraArg any) (string, []any) {
	prefix := ""
	outerID := "openrouter_requests.id"
	if alias != "" {
		prefix = alias + "."
		outerID = alias + ".id"
	}
	conds := make([]string, 0, 12)
	args := make([]any, 0, 12)

	if filters.UserID > 0 {
		args = append(args, filters.UserID)
		conds = append(conds, fmt.Sprintf("%suser_id = $%d", prefix, len(args)))
	}
	if filters.APIKeyID > 0 {
		args = append(args, filters.APIKeyID)
		conds = append(conds, fmt.Sprintf("%sapi_key_id = $%d", prefix, len(args)))
	}
	if filters.AccountID > 0 {
		args = append(args, filters.AccountID)
		conds = append(conds, fmt.Sprintf("EXISTS (SELECT 1 FROM openrouter_request_rounds orr WHERE orr.openrouter_request_id = %s AND orr.account_id = $%d)", outerID, len(args)))
	}
	if filters.GroupID > 0 {
		args = append(args, filters.GroupID)
		conds = append(conds, fmt.Sprintf("%sgroup_id = $%d", prefix, len(args)))
	}
	if m := strings.TrimSpace(filters.Model); m != "" {
		args = append(args, "%"+escapeLikePattern(m)+"%")
		conds = append(conds, fmt.Sprintf("%srequested_model ILIKE $%d", prefix, len(args)))
	}
	if filters.Stream != nil {
		args = append(args, *filters.Stream)
		conds = append(conds, fmt.Sprintf("%sstream = $%d", prefix, len(args)))
	}
	if t := strings.TrimSpace(filters.TerminalType); t != "" {
		args = append(args, t)
		conds = append(conds, fmt.Sprintf("%sterminal_type = $%d", prefix, len(args)))
	}
	if filters.StructuredOutput != nil {
		args = append(args, *filters.StructuredOutput)
		conds = append(conds, fmt.Sprintf("%sstructured_output = $%d", prefix, len(args)))
	}
	if filters.DebugLogged != nil {
		args = append(args, *filters.DebugLogged)
		conds = append(conds, fmt.Sprintf("%sdebug_logged = $%d", prefix, len(args)))
	}
	if filters.StartTime != nil {
		args = append(args, *filters.StartTime)
		conds = append(conds, fmt.Sprintf("%screated_at >= $%d", prefix, len(args)))
	}
	if filters.EndTime != nil {
		args = append(args, *filters.EndTime)
		conds = append(conds, fmt.Sprintf("%screated_at < $%d", prefix, len(args)))
	}
	if extraCond != "" {
		args = append(args, extraArg)
		conds = append(conds, fmt.Sprintf(extraCond, len(args)))
	}

	if len(conds) == 0 {
		return "", args
	}
	return "WHERE " + strings.Join(conds, " AND "), args
}

func (r *openRouterRequestRepository) List(ctx context.Context, params pagination.PaginationParams, filters service.OpenRouterRequestListFilters) ([]service.OpenRouterRequestRecord, *pagination.PaginationResult, error) {
	whereClause, args := buildOpenRouterListWhere(filters, "r", "", nil)

	countSQL := "SELECT COUNT(*) FROM openrouter_requests r " + whereClause
	var total int64
	if err := r.db.QueryRowContext(ctx, countSQL, args...).Scan(&total); err != nil {
		return nil, nil, fmt.Errorf("count openrouter_requests: %w", err)
	}

	limitPos := len(args) + 1
	offsetPos := len(args) + 2
	listArgs := append(append([]any{}, args...), params.Limit(), params.Offset())

	// Intentionally omit client_request_body / client_response_body on list queries.
	listSQL := fmt.Sprintf(`
		SELECT
			r.id, r.request_uid, r.user_id, r.api_key_id, r.group_id,
			r.requested_model, r.stream, r.structured_output, r.response_format_type,
			r.round_count, r.http_status, r.terminal_type, r.error_summary,
			r.total_input_tokens, r.total_output_tokens, r.total_cache_creation_tokens, r.total_cache_read_tokens, r.total_tokens,
			r.total_standard_cost, r.total_actual_cost, r.total_account_cost,
			r.total_duration_ms, r.first_token_ms,
			r.debug_logged, r.debug_expired, r.debug_expires_at, r.debug_cleaned_at,
			r.client_request_truncated, r.client_response_truncated, r.created_at,
			COALESCE(u.email, ''), COALESCE(u.username, ''), COALESCE(ak.name, ''), COALESCE(g.name, '')
		FROM openrouter_requests r
		LEFT JOIN users u ON u.id = r.user_id
		LEFT JOIN api_keys ak ON ak.id = r.api_key_id
		LEFT JOIN groups g ON g.id = r.group_id
		%s
		ORDER BY r.created_at DESC, r.id DESC
		LIMIT $%d OFFSET $%d
	`, whereClause, limitPos, offsetPos)

	rows, err := r.db.QueryContext(ctx, listSQL, listArgs...)
	if err != nil {
		return nil, nil, fmt.Errorf("list openrouter_requests: %w", err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]service.OpenRouterRequestRecord, 0, params.Limit())
	for rows.Next() {
		rec, err := scanOpenRouterRequestSummary(rows)
		if err != nil {
			return nil, nil, err
		}
		items = append(items, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return items, paginationResultFromTotal(total, params), nil
}

func (r *openRouterRequestRepository) GetByID(ctx context.Context, id int64) (*service.OpenRouterRequestRecord, error) {
	const query = `
		SELECT
			r.id, r.request_uid, r.user_id, r.api_key_id, r.group_id,
			r.requested_model, r.stream, r.structured_output, r.response_format_type,
			r.round_count, r.http_status, r.terminal_type, r.error_summary,
			r.total_input_tokens, r.total_output_tokens, r.total_cache_creation_tokens, r.total_cache_read_tokens, r.total_tokens,
			r.total_standard_cost, r.total_actual_cost, r.total_account_cost,
			r.total_duration_ms, r.first_token_ms,
			r.debug_logged, r.debug_expired, r.debug_expires_at, r.debug_cleaned_at,
			r.client_request_body, r.client_request_truncated, r.client_response_body, r.client_response_truncated, r.created_at,
			COALESCE(u.email, ''), COALESCE(u.username, ''), COALESCE(ak.name, ''), COALESCE(g.name, '')
		FROM openrouter_requests r
		LEFT JOIN users u ON u.id = r.user_id
		LEFT JOIN api_keys ak ON ak.id = r.api_key_id
		LEFT JOIN groups g ON g.id = r.group_id
		WHERE r.id = $1
	`
	row := r.db.QueryRowContext(ctx, query, id)
	rec, err := scanOpenRouterRequestDetail(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrOpenRouterRequestNotFound
		}
		return nil, fmt.Errorf("get openrouter_request %d: %w", id, err)
	}

	roundsByReq, err := r.loadRoundsByRequestIDs(ctx, []int64{rec.ID})
	if err != nil {
		return nil, err
	}
	rec.Rounds = roundsByReq[rec.ID]
	if rec.Rounds == nil {
		rec.Rounds = []service.OpenRouterRequestRound{}
	}
	return &rec, nil
}

func (r *openRouterRequestRepository) ListForExportBatch(ctx context.Context, filters service.OpenRouterRequestListFilters, beforeID int64, limit int) ([]service.OpenRouterRequestRecord, error) {
	if limit <= 0 {
		limit = service.OpenRouterExportBatchSize
	}
	extraCond := ""
	var extraArg any
	if beforeID > 0 {
		extraCond = "r.id < $%d"
		extraArg = beforeID
	}
	whereClause, args := buildOpenRouterListWhere(filters, "r", extraCond, extraArg)
	limitPos := len(args) + 1
	args = append(args, limit)

	query := fmt.Sprintf(`
		SELECT
			r.id, r.request_uid, r.user_id, r.api_key_id, r.group_id,
			r.requested_model, r.stream, r.structured_output, r.response_format_type,
			r.round_count, r.http_status, r.terminal_type, r.error_summary,
			r.total_input_tokens, r.total_output_tokens, r.total_cache_creation_tokens, r.total_cache_read_tokens, r.total_tokens,
			r.total_standard_cost, r.total_actual_cost, r.total_account_cost,
			r.total_duration_ms, r.first_token_ms,
			r.debug_logged, r.debug_expired, r.debug_expires_at, r.debug_cleaned_at,
			r.client_request_body, r.client_request_truncated, r.client_response_body, r.client_response_truncated, r.created_at,
			COALESCE(u.email, ''), COALESCE(u.username, ''), COALESCE(ak.name, ''), COALESCE(g.name, '')
		FROM openrouter_requests r
		LEFT JOIN users u ON u.id = r.user_id
		LEFT JOIN api_keys ak ON ak.id = r.api_key_id
		LEFT JOIN groups g ON g.id = r.group_id
		%s
		ORDER BY r.id DESC
		LIMIT $%d
	`, whereClause, limitPos)

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list export batch openrouter_requests: %w", err)
	}
	defer func() { _ = rows.Close() }()

	records := make([]service.OpenRouterRequestRecord, 0, limit)
	ids := make([]int64, 0, limit)
	for rows.Next() {
		rec, err := scanOpenRouterRequestDetail(rows)
		if err != nil {
			return nil, err
		}
		records = append(records, rec)
		ids = append(ids, rec.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return records, nil
	}

	roundsByReq, err := r.loadRoundsByRequestIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	for i := range records {
		records[i].Rounds = roundsByReq[records[i].ID]
		if records[i].Rounds == nil {
			records[i].Rounds = []service.OpenRouterRequestRound{}
		}
	}
	return records, nil
}

func (r *openRouterRequestRepository) loadRoundsByRequestIDs(ctx context.Context, requestIDs []int64) (map[int64][]service.OpenRouterRequestRound, error) {
	out := make(map[int64][]service.OpenRouterRequestRound, len(requestIDs))
	if len(requestIDs) == 0 {
		return out, nil
	}
	const query = `
		SELECT
			id, openrouter_request_id, round_index, round_kind, usage_log_request_id,
			account_id, account_name, platform, channel_id, upstream_model, upstream_endpoint,
			http_status, status, validation_summary,
			input_tokens, output_tokens, cache_creation_tokens, cache_read_tokens, total_tokens,
			standard_cost, actual_cost, account_rate_multiplier, account_cost,
			duration_ms, first_token_ms,
			upstream_request_body, upstream_request_truncated,
			upstream_response_body, upstream_response_truncated,
			created_at
		FROM openrouter_request_rounds
		WHERE openrouter_request_id = ANY($1)
		ORDER BY openrouter_request_id ASC, round_index ASC
	`
	rows, err := r.db.QueryContext(ctx, query, pq.Array(requestIDs))
	if err != nil {
		return nil, fmt.Errorf("load openrouter_request_rounds: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		rd, err := scanOpenRouterRequestRound(rows)
		if err != nil {
			return nil, err
		}
		out[rd.OpenRouterRequestID] = append(out[rd.OpenRouterRequestID], rd)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *openRouterRequestRepository) CleanExpiredDebugPayloads(ctx context.Context, now time.Time, batchSize int) (int64, error) {
	if r == nil || r.db == nil {
		return 0, nil
	}
	if batchSize <= 0 {
		batchSize = 100
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin clean openrouter debug payloads tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	const selectIDsSQL = `
		SELECT id
		FROM openrouter_requests
		WHERE debug_logged = TRUE
		  AND debug_expired = FALSE
		  AND debug_expires_at IS NOT NULL
		  AND debug_expires_at <= $1
		ORDER BY debug_expires_at ASC
		LIMIT $2
		FOR UPDATE SKIP LOCKED
	`
	rows, err := tx.QueryContext(ctx, selectIDsSQL, now, batchSize)
	if err != nil {
		return 0, fmt.Errorf("select expired openrouter debug requests: %w", err)
	}
	ids := make([]int64, 0, batchSize)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	_ = rows.Close()

	if len(ids) == 0 {
		return 0, nil
	}

	const clearRoundsSQL = `
		UPDATE openrouter_request_rounds
		SET upstream_request_body = NULL,
		    upstream_response_body = NULL
		WHERE openrouter_request_id = ANY($1)
	`
	if _, err := tx.ExecContext(ctx, clearRoundsSQL, pq.Array(ids)); err != nil {
		return 0, fmt.Errorf("clear expired openrouter round payloads: %w", err)
	}

	const clearMasterSQL = `
		UPDATE openrouter_requests
		SET client_request_body = NULL,
		    client_response_body = NULL,
		    debug_expired = TRUE,
		    debug_cleaned_at = $1
		WHERE id = ANY($2)
	`
	res, err := tx.ExecContext(ctx, clearMasterSQL, now, pq.Array(ids))
	if err != nil {
		return 0, fmt.Errorf("clear expired openrouter master payloads: %w", err)
	}
	affected, _ := res.RowsAffected()

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit clean openrouter debug payloads tx: %w", err)
	}
	return affected, nil
}

type orphanUsageRow struct {
	ID                    int64
	UserID                int64
	APIKeyID              int64
	AccountID             int64
	AccountName           sql.NullString
	Platform              sql.NullString
	GroupID               sql.NullInt64
	ChannelID             sql.NullInt64
	RequestID             string
	OpenRouterRequestID   string
	RequestedModel        string
	UpstreamModel         sql.NullString
	UpstreamEndpoint      sql.NullString
	Stream                bool
	InputTokens           int
	OutputTokens          int
	CacheCreationTokens   int
	CacheReadTokens       int
	TotalCost             float64
	ActualCost            float64
	AccountRateMultiplier sql.NullFloat64
	AccountStatsCost      sql.NullFloat64
	DurationMs            sql.NullInt64
	FirstTokenMs          sql.NullInt64
	CreatedAt             time.Time
}

// ReconcileOrphanedUsageLogs scans bounded crash-window usage_logs rows that carry a non-null
// openrouter_request_id without a matching openrouter_requests master row and idempotently
// reconstructs billing-only master & logical round records. Historical NULL rows are never touched.
func (r *openRouterRequestRepository) ReconcileOrphanedUsageLogs(ctx context.Context, now time.Time, lookback, minAge time.Duration, batchSize int) (int, error) {
	if r == nil || r.db == nil {
		return 0, nil
	}
	if batchSize <= 0 {
		batchSize = 50
	}
	windowStart := now.Add(-lookback)
	windowEnd := now.Add(-minAge)

	const findOrphansSQL = `
		SELECT DISTINCT ul.openrouter_request_id
		FROM usage_logs ul
		WHERE ul.openrouter_request_id IS NOT NULL
		  AND ul.created_at >= $1
		  AND ul.created_at <= $2
		  AND NOT EXISTS (
		      SELECT 1 FROM openrouter_requests r WHERE r.request_uid = ul.openrouter_request_id
		  )
		LIMIT $3
	`
	uidRows, err := r.db.QueryContext(ctx, findOrphansSQL, windowStart, windowEnd, batchSize)
	if err != nil {
		return 0, fmt.Errorf("find orphaned openrouter usage_logs: %w", err)
	}
	uids := make([]string, 0, batchSize)
	for uidRows.Next() {
		var uid string
		if err := uidRows.Scan(&uid); err != nil {
			_ = uidRows.Close()
			return 0, err
		}
		if strings.TrimSpace(uid) != "" {
			uids = append(uids, uid)
		}
	}
	if err := uidRows.Err(); err != nil {
		_ = uidRows.Close()
		return 0, err
	}
	_ = uidRows.Close()

	if len(uids) == 0 {
		return 0, nil
	}

	const loadOrphanRowsSQL = `
		SELECT
			ul.id, ul.user_id, COALESCE(ul.api_key_id, 0), ul.account_id,
			a.name, a.platform, ul.group_id, ul.channel_id,
			COALESCE(ul.request_id, ''), ul.openrouter_request_id,
			COALESCE(NULLIF(TRIM(ul.requested_model), ''), ul.model),
			ul.upstream_model, ul.upstream_endpoint, ul.stream,
			ul.input_tokens, ul.output_tokens, ul.cache_creation_tokens, ul.cache_read_tokens,
			ul.total_cost, ul.actual_cost, ul.account_rate_multiplier, ul.account_stats_cost,
			ul.duration_ms, ul.first_token_ms, ul.created_at
		FROM usage_logs ul
		LEFT JOIN accounts a ON a.id = ul.account_id
		WHERE ul.openrouter_request_id = ANY($1)
		ORDER BY ul.created_at ASC, ul.id ASC
	`
	rows, err := r.db.QueryContext(ctx, loadOrphanRowsSQL, pq.Array(uids))
	if err != nil {
		return 0, fmt.Errorf("load orphaned openrouter usage_logs: %w", err)
	}
	grouped := make(map[string][]orphanUsageRow, len(uids))
	for rows.Next() {
		var item orphanUsageRow
		if err := rows.Scan(
			&item.ID, &item.UserID, &item.APIKeyID, &item.AccountID,
			&item.AccountName, &item.Platform, &item.GroupID, &item.ChannelID,
			&item.RequestID, &item.OpenRouterRequestID,
			&item.RequestedModel,
			&item.UpstreamModel, &item.UpstreamEndpoint, &item.Stream,
			&item.InputTokens, &item.OutputTokens, &item.CacheCreationTokens, &item.CacheReadTokens,
			&item.TotalCost, &item.ActualCost, &item.AccountRateMultiplier, &item.AccountStatsCost,
			&item.DurationMs, &item.FirstTokenMs, &item.CreatedAt,
		); err != nil {
			_ = rows.Close()
			return 0, err
		}
		grouped[item.OpenRouterRequestID] = append(grouped[item.OpenRouterRequestID], item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	_ = rows.Close()

	recovered := 0
	for _, uid := range uids {
		orRows := grouped[uid]
		if len(orRows) == 0 {
			continue
		}
		rec := buildRecoveredOpenRouterRecord(uid, orRows)
		tx, err := r.db.BeginTx(ctx, nil)
		if err != nil {
			return recovered, fmt.Errorf("begin reconcile openrouter tx: %w", err)
		}
		if err := insertOpenRouterRequestTx(ctx, tx, rec); err != nil {
			_ = tx.Rollback()
			return recovered, err
		}
		if err := tx.Commit(); err != nil {
			return recovered, fmt.Errorf("commit reconcile openrouter tx: %w", err)
		}
		if rec.ID > 0 {
			recovered++
		}
	}
	return recovered, nil
}

func buildRecoveredOpenRouterRecord(uid string, rows []orphanUsageRow) *service.OpenRouterRequestRecord {
	type indexedRow struct {
		row        orphanUsageRow
		hasParsed  bool
		parsedIdx  int
		orderIndex int
	}
	items := make([]indexedRow, len(rows))
	for i, r := range rows {
		parsed, ok := service.ParseOpenRouterRoundIndex(r.RequestID)
		items[i] = indexedRow{row: r, hasParsed: ok, parsedIdx: parsed, orderIndex: i}
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].hasParsed && items[j].hasParsed && items[i].parsedIdx != items[j].parsedIdx {
			return items[i].parsedIdx < items[j].parsedIdx
		}
		if !items[i].row.CreatedAt.Equal(items[j].row.CreatedAt) {
			return items[i].row.CreatedAt.Before(items[j].row.CreatedAt)
		}
		return items[i].row.ID < items[j].row.ID
	})

	first := items[0].row
	rec := &service.OpenRouterRequestRecord{
		RequestUID:       uid,
		UserID:           first.UserID,
		APIKeyID:         first.APIKeyID,
		RequestedModel:   first.RequestedModel,
		Stream:           first.Stream,
		StructuredOutput: len(items) > 1,
		RoundCount:       len(items),
		HTTPStatus:       200,
		TerminalType:     service.OpenRouterTerminalRecoveredAfterCrash,
		DebugLogged:      false,
		DebugExpired:     false,
		CreatedAt:        first.CreatedAt,
		Rounds:           make([]service.OpenRouterRequestRound, 0, len(items)),
	}
	if first.GroupID.Valid {
		gid := first.GroupID.Int64
		rec.GroupID = &gid
	}

	usedIndices := make(map[int]struct{}, len(items))
	for i, it := range items {
		r := it.row
		roundIdx := i
		if it.hasParsed {
			if _, dup := usedIndices[it.parsedIdx]; !dup {
				roundIdx = it.parsedIdx
			}
		}
		usedIndices[roundIdx] = struct{}{}

		baseAccCost := r.TotalCost
		if r.AccountStatsCost.Valid {
			baseAccCost = r.AccountStatsCost.Float64
		}
		mult := 1.0
		var multPtr *float64
		if r.AccountRateMultiplier.Valid {
			mult = r.AccountRateMultiplier.Float64
			v := mult
			multPtr = &v
		}
		accCost := baseAccCost * mult

		dur := 0
		if r.DurationMs.Valid {
			dur = int(r.DurationMs.Int64)
		}
		var firstTok *int
		if r.FirstTokenMs.Valid {
			v := int(r.FirstTokenMs.Int64)
			firstTok = &v
			if rec.FirstTokenMs == nil {
				vCopy := v
				rec.FirstTokenMs = &vCopy
			}
		}

		totalTok := r.InputTokens + r.OutputTokens + r.CacheCreationTokens + r.CacheReadTokens
		rec.TotalInputTokens += r.InputTokens
		rec.TotalOutputTokens += r.OutputTokens
		rec.TotalCacheCreationTokens += r.CacheCreationTokens
		rec.TotalCacheReadTokens += r.CacheReadTokens
		rec.TotalTokens += totalTok
		rec.TotalStandardCost += r.TotalCost
		rec.TotalActualCost += r.ActualCost
		rec.TotalAccountCost += accCost
		rec.TotalDurationMs += dur

		kind := service.OpenRouterRoundKindRecovered
		if roundIdx == 0 {
			kind = service.OpenRouterRoundKindInitial
		} else if roundIdx > 0 {
			kind = service.OpenRouterRoundKindRepair
		}

		accID := r.AccountID
		rd := service.OpenRouterRequestRound{
			RoundIndex:            roundIdx,
			RoundKind:             kind,
			AccountID:             &accID,
			HTTPStatus:            200,
			Status:                service.OpenRouterRoundStatusRecovered,
			InputTokens:           r.InputTokens,
			OutputTokens:          r.OutputTokens,
			CacheCreationTokens:   r.CacheCreationTokens,
			CacheReadTokens:       r.CacheReadTokens,
			TotalTokens:           totalTok,
			StandardCost:          r.TotalCost,
			ActualCost:            r.ActualCost,
			AccountRateMultiplier: multPtr,
			AccountCost:           accCost,
			DurationMs:            dur,
			FirstTokenMs:          firstTok,
			CreatedAt:             r.CreatedAt,
		}
		if r.RequestID != "" {
			reqID := r.RequestID
			rd.UsageLogRequestID = &reqID
		}
		if r.AccountName.Valid {
			v := r.AccountName.String
			rd.AccountName = &v
		}
		if r.Platform.Valid {
			v := r.Platform.String
			rd.Platform = &v
		}
		if r.ChannelID.Valid {
			v := r.ChannelID.Int64
			rd.ChannelID = &v
		}
		if r.UpstreamModel.Valid {
			v := r.UpstreamModel.String
			rd.UpstreamModel = &v
		}
		if r.UpstreamEndpoint.Valid {
			v := r.UpstreamEndpoint.String
			rd.UpstreamEndpoint = &v
		}
		rec.Rounds = append(rec.Rounds, rd)
	}
	return rec
}

func scanOpenRouterRequestSummary(scanner interface{ Scan(...any) error }) (service.OpenRouterRequestRecord, error) {
	var (
		rec        service.OpenRouterRequestRecord
		groupID    sql.NullInt64
		errSummary sql.NullString
		firstTok   sql.NullInt64
		debugExpAt sql.NullTime
		debugClnAt sql.NullTime
	)
	if err := scanner.Scan(
		&rec.ID, &rec.RequestUID, &rec.UserID, &rec.APIKeyID, &groupID,
		&rec.RequestedModel, &rec.Stream, &rec.StructuredOutput, &rec.ResponseFormatType,
		&rec.RoundCount, &rec.HTTPStatus, &rec.TerminalType, &errSummary,
		&rec.TotalInputTokens, &rec.TotalOutputTokens, &rec.TotalCacheCreationTokens, &rec.TotalCacheReadTokens, &rec.TotalTokens,
		&rec.TotalStandardCost, &rec.TotalActualCost, &rec.TotalAccountCost,
		&rec.TotalDurationMs, &firstTok,
		&rec.DebugLogged, &rec.DebugExpired, &debugExpAt, &debugClnAt,
		&rec.ClientRequestTruncated, &rec.ClientResponseTruncated, &rec.CreatedAt,
		&rec.UserEmail, &rec.Username, &rec.APIKeyName, &rec.GroupName,
	); err != nil {
		return service.OpenRouterRequestRecord{}, err
	}
	if groupID.Valid {
		v := groupID.Int64
		rec.GroupID = &v
	}
	if errSummary.Valid {
		v := errSummary.String
		rec.ErrorSummary = &v
	}
	if firstTok.Valid {
		v := int(firstTok.Int64)
		rec.FirstTokenMs = &v
	}
	if debugExpAt.Valid {
		t := debugExpAt.Time
		rec.DebugExpiresAt = &t
	}
	if debugClnAt.Valid {
		t := debugClnAt.Time
		rec.DebugCleanedAt = &t
	}
	return rec, nil
}

func scanOpenRouterRequestDetail(scanner interface{ Scan(...any) error }) (service.OpenRouterRequestRecord, error) {
	var (
		rec        service.OpenRouterRequestRecord
		groupID    sql.NullInt64
		errSummary sql.NullString
		firstTok   sql.NullInt64
		debugExpAt sql.NullTime
		debugClnAt sql.NullTime
		clientReq  sql.NullString
		clientResp sql.NullString
	)
	if err := scanner.Scan(
		&rec.ID, &rec.RequestUID, &rec.UserID, &rec.APIKeyID, &groupID,
		&rec.RequestedModel, &rec.Stream, &rec.StructuredOutput, &rec.ResponseFormatType,
		&rec.RoundCount, &rec.HTTPStatus, &rec.TerminalType, &errSummary,
		&rec.TotalInputTokens, &rec.TotalOutputTokens, &rec.TotalCacheCreationTokens, &rec.TotalCacheReadTokens, &rec.TotalTokens,
		&rec.TotalStandardCost, &rec.TotalActualCost, &rec.TotalAccountCost,
		&rec.TotalDurationMs, &firstTok,
		&rec.DebugLogged, &rec.DebugExpired, &debugExpAt, &debugClnAt,
		&clientReq, &rec.ClientRequestTruncated, &clientResp, &rec.ClientResponseTruncated, &rec.CreatedAt,
		&rec.UserEmail, &rec.Username, &rec.APIKeyName, &rec.GroupName,
	); err != nil {
		return service.OpenRouterRequestRecord{}, err
	}
	if groupID.Valid {
		v := groupID.Int64
		rec.GroupID = &v
	}
	if errSummary.Valid {
		v := errSummary.String
		rec.ErrorSummary = &v
	}
	if firstTok.Valid {
		v := int(firstTok.Int64)
		rec.FirstTokenMs = &v
	}
	if debugExpAt.Valid {
		t := debugExpAt.Time
		rec.DebugExpiresAt = &t
	}
	if debugClnAt.Valid {
		t := debugClnAt.Time
		rec.DebugCleanedAt = &t
	}
	if clientReq.Valid {
		v := clientReq.String
		rec.ClientRequestBody = &v
	}
	if clientResp.Valid {
		v := clientResp.String
		rec.ClientResponseBody = &v
	}
	return rec, nil
}

func scanOpenRouterRequestRound(scanner interface{ Scan(...any) error }) (service.OpenRouterRequestRound, error) {
	var (
		rd               service.OpenRouterRequestRound
		usageReqID       sql.NullString
		accountID        sql.NullInt64
		accountName      sql.NullString
		platform         sql.NullString
		channelID        sql.NullInt64
		upstreamModel    sql.NullString
		upstreamEndpoint sql.NullString
		valSummary       sql.NullString
		accRateMult      sql.NullFloat64
		firstTok         sql.NullInt64
		upReqBody        sql.NullString
		upRespBody       sql.NullString
	)
	if err := scanner.Scan(
		&rd.ID, &rd.OpenRouterRequestID, &rd.RoundIndex, &rd.RoundKind, &usageReqID,
		&accountID, &accountName, &platform, &channelID, &upstreamModel, &upstreamEndpoint,
		&rd.HTTPStatus, &rd.Status, &valSummary,
		&rd.InputTokens, &rd.OutputTokens, &rd.CacheCreationTokens, &rd.CacheReadTokens, &rd.TotalTokens,
		&rd.StandardCost, &rd.ActualCost, &accRateMult, &rd.AccountCost,
		&rd.DurationMs, &firstTok,
		&upReqBody, &rd.UpstreamRequestTruncated,
		&upRespBody, &rd.UpstreamResponseTruncated,
		&rd.CreatedAt,
	); err != nil {
		return service.OpenRouterRequestRound{}, err
	}
	if usageReqID.Valid {
		v := usageReqID.String
		rd.UsageLogRequestID = &v
	}
	if accountID.Valid {
		v := accountID.Int64
		rd.AccountID = &v
	}
	if accountName.Valid {
		v := accountName.String
		rd.AccountName = &v
	}
	if platform.Valid {
		v := platform.String
		rd.Platform = &v
	}
	if channelID.Valid {
		v := channelID.Int64
		rd.ChannelID = &v
	}
	if upstreamModel.Valid {
		v := upstreamModel.String
		rd.UpstreamModel = &v
	}
	if upstreamEndpoint.Valid {
		v := upstreamEndpoint.String
		rd.UpstreamEndpoint = &v
	}
	if valSummary.Valid {
		v := valSummary.String
		rd.ValidationSummary = &v
	}
	if accRateMult.Valid {
		v := accRateMult.Float64
		rd.AccountRateMultiplier = &v
	}
	if firstTok.Valid {
		v := int(firstTok.Int64)
		rd.FirstTokenMs = &v
	}
	if upReqBody.Valid {
		v := upReqBody.String
		rd.UpstreamRequestBody = &v
	}
	if upRespBody.Valid {
		v := upRespBody.String
		rd.UpstreamResponseBody = &v
	}
	return rd, nil
}

func nullTime(t *time.Time) sql.NullTime {
	if t == nil || t.IsZero() {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: *t, Valid: true}
}

func nullFloat64(v *float64) sql.NullFloat64 {
	if v == nil {
		return sql.NullFloat64{}
	}
	return sql.NullFloat64{Float64: *v, Valid: true}
}
