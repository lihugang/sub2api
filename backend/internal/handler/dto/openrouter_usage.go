package dto

import (
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openrouter"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// UserOpenRouterRequestSummary is the strictly cost- and upstream-redacted user view of an
// aggregated OpenRouter request. It exposes only actual_cost and never includes standard cost,
// account cost/multiplier, upstream account, platform, channel, or upstream endpoints.
type UserOpenRouterRequestSummary struct {
	ID                       int64      `json:"id"`
	RequestUID               string     `json:"request_uid"`
	APIKeyID                 int64      `json:"api_key_id"`
	APIKeyName               string     `json:"api_key_name,omitempty"`
	GroupID                  *int64     `json:"group_id,omitempty"`
	GroupName                string     `json:"group_name,omitempty"`
	RequestedModel           string     `json:"requested_model"`
	Stream                   bool       `json:"stream"`
	StructuredOutput         bool       `json:"structured_output"`
	ResponseFormatType       string     `json:"response_format_type,omitempty"`
	RoundCount               int        `json:"round_count"`
	HTTPStatus               int        `json:"http_status"`
	TerminalType             string     `json:"terminal_type"`
	ErrorSummary             *string    `json:"error_summary,omitempty"`
	TotalInputTokens         int        `json:"total_input_tokens"`
	TotalOutputTokens        int        `json:"total_output_tokens"`
	TotalCacheCreationTokens int        `json:"total_cache_creation_tokens"`
	TotalCacheReadTokens     int        `json:"total_cache_read_tokens"`
	TotalTokens              int        `json:"total_tokens"`
	TotalActualCost          float64    `json:"total_actual_cost"`
	TotalDurationMs          int        `json:"total_duration_ms"`
	FirstTokenMs             *int       `json:"first_token_ms,omitempty"`
	DebugLogged              bool       `json:"debug_logged"`
	DebugExpired             bool       `json:"debug_expired"`
	DebugExpiresAt           *time.Time `json:"debug_expires_at,omitempty"`
	DebugCleanedAt           *time.Time `json:"debug_cleaned_at,omitempty"`
	ClientRequestTruncated   bool       `json:"client_request_truncated"`
	ClientResponseTruncated  bool       `json:"client_response_truncated"`
	CreatedAt                time.Time  `json:"created_at"`
}

// UserOpenRouterRequestRound is the user-safe logical round projection with deeply redacted ②③ payloads.
type UserOpenRouterRequestRound struct {
	RoundIndex                int       `json:"round_index"`
	RoundKind                 string    `json:"round_kind"`
	HTTPStatus                int       `json:"http_status"`
	Status                    string    `json:"status"`
	ValidationSummary         *string   `json:"validation_summary,omitempty"`
	InputTokens               int       `json:"input_tokens"`
	OutputTokens              int       `json:"output_tokens"`
	CacheCreationTokens       int       `json:"cache_creation_tokens"`
	CacheReadTokens           int       `json:"cache_read_tokens"`
	TotalTokens               int       `json:"total_tokens"`
	ActualCost                float64   `json:"actual_cost"`
	DurationMs                int       `json:"duration_ms"`
	FirstTokenMs              *int      `json:"first_token_ms,omitempty"`
	UpstreamRequestBody       *string   `json:"upstream_request_body,omitempty"`
	UpstreamRequestTruncated  bool      `json:"upstream_request_truncated"`
	UpstreamResponseBody      *string   `json:"upstream_response_body,omitempty"`
	UpstreamResponseTruncated bool      `json:"upstream_response_truncated"`
	CreatedAt                 time.Time `json:"created_at"`
}

// UserOpenRouterRequestDetail is the user-safe detail & export view containing ①④ and redacted ②③.
type UserOpenRouterRequestDetail struct {
	UserOpenRouterRequestSummary
	ClientRequestBody  *string                      `json:"client_request_body,omitempty"`
	ClientResponseBody *string                      `json:"client_response_body,omitempty"`
	Rounds             []UserOpenRouterRequestRound `json:"rounds"`
}

// AdminOpenRouterRequestSummary includes all user summary fields plus user identity and admin cost metrics.
type AdminOpenRouterRequestSummary struct {
	ID                       int64      `json:"id"`
	RequestUID               string     `json:"request_uid"`
	UserID                   int64      `json:"user_id"`
	UserEmail                string     `json:"user_email,omitempty"`
	Username                 string     `json:"username,omitempty"`
	APIKeyID                 int64      `json:"api_key_id"`
	APIKeyName               string     `json:"api_key_name,omitempty"`
	GroupID                  *int64     `json:"group_id,omitempty"`
	GroupName                string     `json:"group_name,omitempty"`
	RequestedModel           string     `json:"requested_model"`
	Stream                   bool       `json:"stream"`
	StructuredOutput         bool       `json:"structured_output"`
	ResponseFormatType       string     `json:"response_format_type,omitempty"`
	RoundCount               int        `json:"round_count"`
	HTTPStatus               int        `json:"http_status"`
	TerminalType             string     `json:"terminal_type"`
	ErrorSummary             *string    `json:"error_summary,omitempty"`
	TotalInputTokens         int        `json:"total_input_tokens"`
	TotalOutputTokens        int        `json:"total_output_tokens"`
	TotalCacheCreationTokens int        `json:"total_cache_creation_tokens"`
	TotalCacheReadTokens     int        `json:"total_cache_read_tokens"`
	TotalTokens              int        `json:"total_tokens"`
	TotalStandardCost        float64    `json:"total_standard_cost"`
	TotalActualCost          float64    `json:"total_actual_cost"`
	TotalAccountCost         float64    `json:"total_account_cost"`
	TotalDurationMs          int        `json:"total_duration_ms"`
	FirstTokenMs             *int       `json:"first_token_ms,omitempty"`
	DebugLogged              bool       `json:"debug_logged"`
	DebugExpired             bool       `json:"debug_expired"`
	DebugExpiresAt           *time.Time `json:"debug_expires_at,omitempty"`
	DebugCleanedAt           *time.Time `json:"debug_cleaned_at,omitempty"`
	ClientRequestTruncated   bool       `json:"client_request_truncated"`
	ClientResponseTruncated  bool       `json:"client_response_truncated"`
	CreatedAt                time.Time  `json:"created_at"`
}

// AdminOpenRouterRequestRound exposes full unredacted ②③ payloads and upstream account/billing details.
type AdminOpenRouterRequestRound struct {
	RoundIndex                int       `json:"round_index"`
	RoundKind                 string    `json:"round_kind"`
	UsageLogRequestID         *string   `json:"usage_log_request_id,omitempty"`
	AccountID                 *int64    `json:"account_id,omitempty"`
	AccountName               *string   `json:"account_name,omitempty"`
	Platform                  *string   `json:"platform,omitempty"`
	ChannelID                 *int64    `json:"channel_id,omitempty"`
	UpstreamModel             *string   `json:"upstream_model,omitempty"`
	UpstreamEndpoint          *string   `json:"upstream_endpoint,omitempty"`
	HTTPStatus                int       `json:"http_status"`
	Status                    string    `json:"status"`
	ValidationSummary         *string   `json:"validation_summary,omitempty"`
	InputTokens               int       `json:"input_tokens"`
	OutputTokens              int       `json:"output_tokens"`
	CacheCreationTokens       int       `json:"cache_creation_tokens"`
	CacheReadTokens           int       `json:"cache_read_tokens"`
	TotalTokens               int       `json:"total_tokens"`
	StandardCost              float64   `json:"standard_cost"`
	ActualCost                float64   `json:"actual_cost"`
	AccountRateMultiplier     *float64  `json:"account_rate_multiplier,omitempty"`
	AccountCost               float64   `json:"account_cost"`
	DurationMs                int       `json:"duration_ms"`
	FirstTokenMs              *int      `json:"first_token_ms,omitempty"`
	UpstreamRequestBody       *string   `json:"upstream_request_body,omitempty"`
	UpstreamRequestTruncated  bool      `json:"upstream_request_truncated"`
	UpstreamResponseBody      *string   `json:"upstream_response_body,omitempty"`
	UpstreamResponseTruncated bool      `json:"upstream_response_truncated"`
	CreatedAt                 time.Time `json:"created_at"`
}

// AdminOpenRouterRequestDetail exposes complete unredacted ①②③④ payloads and round billing details.
type AdminOpenRouterRequestDetail struct {
	AdminOpenRouterRequestSummary
	ClientRequestBody  *string                       `json:"client_request_body,omitempty"`
	ClientResponseBody *string                       `json:"client_response_body,omitempty"`
	Rounds             []AdminOpenRouterRequestRound `json:"rounds"`
}

func UserOpenRouterRequestSummaryFromService(r *service.OpenRouterRequestRecord) *UserOpenRouterRequestSummary {
	if r == nil {
		return nil
	}
	var errSummary *string
	if r.ErrorSummary != nil && *r.ErrorSummary != "" {
		scrubbed := openrouter.ScrubUserErrorText(*r.ErrorSummary, openrouter.RedactUpstreamContext{
			RequestedModel: r.RequestedModel,
		})
		for i := range r.Rounds {
			scrubbed = openrouter.ScrubUserErrorText(scrubbed, redactCtxForRound(r.RequestedModel, &r.Rounds[i]))
		}
		errSummary = &scrubbed
	}
	return &UserOpenRouterRequestSummary{
		ID:                       r.ID,
		RequestUID:               r.RequestUID,
		APIKeyID:                 r.APIKeyID,
		APIKeyName:               r.APIKeyName,
		GroupID:                  r.GroupID,
		GroupName:                r.GroupName,
		RequestedModel:           r.RequestedModel,
		Stream:                   r.Stream,
		StructuredOutput:         r.StructuredOutput,
		ResponseFormatType:       r.ResponseFormatType,
		RoundCount:               r.RoundCount,
		HTTPStatus:               r.HTTPStatus,
		TerminalType:             r.TerminalType,
		ErrorSummary:             errSummary,
		TotalInputTokens:         r.TotalInputTokens,
		TotalOutputTokens:        r.TotalOutputTokens,
		TotalCacheCreationTokens: r.TotalCacheCreationTokens,
		TotalCacheReadTokens:     r.TotalCacheReadTokens,
		TotalTokens:              r.TotalTokens,
		TotalActualCost:          r.TotalActualCost,
		TotalDurationMs:          r.TotalDurationMs,
		FirstTokenMs:             r.FirstTokenMs,
		DebugLogged:              r.DebugLogged,
		DebugExpired:             r.DebugExpired,
		DebugExpiresAt:           r.DebugExpiresAt,
		DebugCleanedAt:           r.DebugCleanedAt,
		ClientRequestTruncated:   r.ClientRequestTruncated,
		ClientResponseTruncated:  r.ClientResponseTruncated,
		CreatedAt:                r.CreatedAt,
	}
}

func UserOpenRouterRequestDetailFromService(r *service.OpenRouterRequestRecord) *UserOpenRouterRequestDetail {
	if r == nil {
		return nil
	}
	summary := UserOpenRouterRequestSummaryFromService(r)
	rounds := make([]UserOpenRouterRequestRound, 0, len(r.Rounds))
	for i := range r.Rounds {
		rd := &r.Rounds[i]
		rctx := redactCtxForRound(r.RequestedModel, rd)

		var valSummary *string
		if rd.ValidationSummary != nil && *rd.ValidationSummary != "" {
			v := openrouter.ScrubUserErrorText(*rd.ValidationSummary, rctx)
			valSummary = &v
		}
		var upReq *string
		if rd.UpstreamRequestBody != nil && *rd.UpstreamRequestBody != "" {
			v := openrouter.RedactUpstreamRequestForUser(*rd.UpstreamRequestBody, rctx)
			upReq = &v
		}
		var upResp *string
		if rd.UpstreamResponseBody != nil && *rd.UpstreamResponseBody != "" {
			v := openrouter.RedactUpstreamResponseForUser(*rd.UpstreamResponseBody, rd.HTTPStatus, rctx)
			upResp = &v
		}
		rounds = append(rounds, UserOpenRouterRequestRound{
			RoundIndex:                rd.RoundIndex,
			RoundKind:                 rd.RoundKind,
			HTTPStatus:                rd.HTTPStatus,
			Status:                    rd.Status,
			ValidationSummary:         valSummary,
			InputTokens:               rd.InputTokens,
			OutputTokens:              rd.OutputTokens,
			CacheCreationTokens:       rd.CacheCreationTokens,
			CacheReadTokens:           rd.CacheReadTokens,
			TotalTokens:               rd.TotalTokens,
			ActualCost:                rd.ActualCost,
			DurationMs:                rd.DurationMs,
			FirstTokenMs:              rd.FirstTokenMs,
			UpstreamRequestBody:       upReq,
			UpstreamRequestTruncated:  rd.UpstreamRequestTruncated,
			UpstreamResponseBody:      upResp,
			UpstreamResponseTruncated: rd.UpstreamResponseTruncated,
			CreatedAt:                 rd.CreatedAt,
		})
	}
	return &UserOpenRouterRequestDetail{
		UserOpenRouterRequestSummary: *summary,
		ClientRequestBody:            r.ClientRequestBody,
		ClientResponseBody:           r.ClientResponseBody,
		Rounds:                       rounds,
	}
}

func AdminOpenRouterRequestSummaryFromService(r *service.OpenRouterRequestRecord) *AdminOpenRouterRequestSummary {
	if r == nil {
		return nil
	}
	return &AdminOpenRouterRequestSummary{
		ID:                       r.ID,
		RequestUID:               r.RequestUID,
		UserID:                   r.UserID,
		UserEmail:                r.UserEmail,
		Username:                 r.Username,
		APIKeyID:                 r.APIKeyID,
		APIKeyName:               r.APIKeyName,
		GroupID:                  r.GroupID,
		GroupName:                r.GroupName,
		RequestedModel:           r.RequestedModel,
		Stream:                   r.Stream,
		StructuredOutput:         r.StructuredOutput,
		ResponseFormatType:       r.ResponseFormatType,
		RoundCount:               r.RoundCount,
		HTTPStatus:               r.HTTPStatus,
		TerminalType:             r.TerminalType,
		ErrorSummary:             r.ErrorSummary,
		TotalInputTokens:         r.TotalInputTokens,
		TotalOutputTokens:        r.TotalOutputTokens,
		TotalCacheCreationTokens: r.TotalCacheCreationTokens,
		TotalCacheReadTokens:     r.TotalCacheReadTokens,
		TotalTokens:              r.TotalTokens,
		TotalStandardCost:        r.TotalStandardCost,
		TotalActualCost:          r.TotalActualCost,
		TotalAccountCost:         r.TotalAccountCost,
		TotalDurationMs:          r.TotalDurationMs,
		FirstTokenMs:             r.FirstTokenMs,
		DebugLogged:              r.DebugLogged,
		DebugExpired:             r.DebugExpired,
		DebugExpiresAt:           r.DebugExpiresAt,
		DebugCleanedAt:           r.DebugCleanedAt,
		ClientRequestTruncated:   r.ClientRequestTruncated,
		ClientResponseTruncated:  r.ClientResponseTruncated,
		CreatedAt:                r.CreatedAt,
	}
}

func AdminOpenRouterRequestDetailFromService(r *service.OpenRouterRequestRecord) *AdminOpenRouterRequestDetail {
	if r == nil {
		return nil
	}
	summary := AdminOpenRouterRequestSummaryFromService(r)
	rounds := make([]AdminOpenRouterRequestRound, 0, len(r.Rounds))
	for i := range r.Rounds {
		rd := &r.Rounds[i]
		rounds = append(rounds, AdminOpenRouterRequestRound{
			RoundIndex:                rd.RoundIndex,
			RoundKind:                 rd.RoundKind,
			UsageLogRequestID:         rd.UsageLogRequestID,
			AccountID:                 rd.AccountID,
			AccountName:               rd.AccountName,
			Platform:                  rd.Platform,
			ChannelID:                 rd.ChannelID,
			UpstreamModel:             rd.UpstreamModel,
			UpstreamEndpoint:          rd.UpstreamEndpoint,
			HTTPStatus:                rd.HTTPStatus,
			Status:                    rd.Status,
			ValidationSummary:         rd.ValidationSummary,
			InputTokens:               rd.InputTokens,
			OutputTokens:              rd.OutputTokens,
			CacheCreationTokens:       rd.CacheCreationTokens,
			CacheReadTokens:           rd.CacheReadTokens,
			TotalTokens:               rd.TotalTokens,
			StandardCost:              rd.StandardCost,
			ActualCost:                rd.ActualCost,
			AccountRateMultiplier:     rd.AccountRateMultiplier,
			AccountCost:               rd.AccountCost,
			DurationMs:                rd.DurationMs,
			FirstTokenMs:              rd.FirstTokenMs,
			UpstreamRequestBody:       rd.UpstreamRequestBody,
			UpstreamRequestTruncated:  rd.UpstreamRequestTruncated,
			UpstreamResponseBody:      rd.UpstreamResponseBody,
			UpstreamResponseTruncated: rd.UpstreamResponseTruncated,
			CreatedAt:                 rd.CreatedAt,
		})
	}
	return &AdminOpenRouterRequestDetail{
		AdminOpenRouterRequestSummary: *summary,
		ClientRequestBody:             r.ClientRequestBody,
		ClientResponseBody:            r.ClientResponseBody,
		Rounds:                        rounds,
	}
}

func redactCtxForRound(requestedModel string, rd *service.OpenRouterRequestRound) openrouter.RedactUpstreamContext {
	ctx := openrouter.RedactUpstreamContext{
		RequestedModel: requestedModel,
	}
	if rd == nil {
		return ctx
	}
	if rd.UpstreamModel != nil {
		ctx.UpstreamModel = *rd.UpstreamModel
	}
	if rd.AccountName != nil {
		ctx.AccountName = *rd.AccountName
	}
	if rd.UpstreamEndpoint != nil {
		ctx.UpstreamEndpoint = *rd.UpstreamEndpoint
	}
	return ctx
}
