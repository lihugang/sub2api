package service

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openrouter"
)

const openRouterObserverMaxReadBodyBytes = 8 * 1024 * 1024

type openRouterRoundObserverKey struct{}

// OpenRouterRoundObservation is an immutable snapshot of what actually happened
// on the final external upstream attempt within a single logical OpenRouter round.
type OpenRouterRoundObservation struct {
	UpstreamAttempts         int
	UpstreamURL              string
	UpstreamRequestBody      string
	UpstreamRequestTruncated bool
	UpstreamErrorStatus      int
	UpstreamErrorBody        string
	UpstreamErrorTruncated   bool
}

// OpenRouterRoundObserver is a lightweight, read-only per-round probe attached via context.
// It counts real external upstream HTTP calls and, when debug logging is enabled, captures
// stage ② (outbound vendor request body) and HTTP >= 400 raw upstream error bodies within the
// shared DebugCaptureBudget. Intra-round failover overwrites the previous attempt and immediately
// releases its reserved bytes back to the scope.
type OpenRouterRoundObserver struct {
	debugLogging bool
	scope        *openrouter.DebugCaptureScope
	maxBytes     int

	upstreamAttempts atomic.Int32

	mu                       sync.Mutex
	upstreamURL              string
	upstreamRequestBody      string
	upstreamRequestTruncated bool
	upstreamRequestReserved  int64
	upstreamErrorStatus      int
	upstreamErrorBody        string
	upstreamErrorTruncated   bool
	upstreamErrorReserved    int64
}

// NewOpenRouterRoundObserver creates a per-round observer.
func NewOpenRouterRoundObserver(debugLogging bool, scope *openrouter.DebugCaptureScope, maxBytes int) *OpenRouterRoundObserver {
	if maxBytes <= 0 {
		maxBytes = openrouter.DefaultDebugPayloadMaxBytes
	}
	return &OpenRouterRoundObserver{
		debugLogging: debugLogging,
		scope:        scope,
		maxBytes:     maxBytes,
	}
}

// WithOpenRouterRoundObserver attaches obs to ctx.
func WithOpenRouterRoundObserver(ctx context.Context, obs *OpenRouterRoundObserver) context.Context {
	if obs == nil {
		return ctx
	}
	return context.WithValue(ctx, openRouterRoundObserverKey{}, obs)
}

// OpenRouterRoundObserverFromContext extracts the per-round observer from ctx, if any.
func OpenRouterRoundObserverFromContext(ctx context.Context) *OpenRouterRoundObserver {
	if ctx == nil {
		return nil
	}
	obs, _ := ctx.Value(openRouterRoundObserverKey{}).(*OpenRouterRoundObserver)
	return obs
}

// UpstreamAttempts returns the number of actual external upstream HTTP calls observed in this round.
func (o *OpenRouterRoundObserver) UpstreamAttempts() int {
	if o == nil {
		return 0
	}
	return int(o.upstreamAttempts.Load())
}

// ObserveOpenRouterUpstreamRequest records an actual outbound upstream HTTP call.
// Fast-path is a single nil check when not inside an OpenRouter compatibility request.
// Credentials/headers are NEVER captured; URLs are sanitized via safeUpstreamURL.
func ObserveOpenRouterUpstreamRequest(ctx context.Context, req *http.Request, body []byte) {
	obs := OpenRouterRoundObserverFromContext(ctx)
	if obs == nil {
		return
	}
	obs.upstreamAttempts.Add(1)

	var urlStr string
	if req != nil && req.URL != nil {
		urlStr = safeUpstreamURL(req.URL.String())
	}

	if !obs.debugLogging {
		if urlStr != "" {
			obs.mu.Lock()
			obs.upstreamURL = urlStr
			obs.upstreamErrorStatus = 0
			obs.mu.Unlock()
		}
		return
	}

	obs.mu.Lock()
	defer obs.mu.Unlock()

	if urlStr != "" {
		obs.upstreamURL = urlStr
	}

	// Release any previous failover attempt's captured request & error payloads BEFORE
	// reserving or reading the new attempt so failover reuses freed budget headroom.
	if obs.upstreamRequestReserved > 0 && obs.scope != nil {
		obs.scope.Release(obs.upstreamRequestReserved)
		obs.upstreamRequestReserved = 0
	}
	if obs.upstreamErrorReserved > 0 && obs.scope != nil {
		obs.scope.Release(obs.upstreamErrorReserved)
		obs.upstreamErrorReserved = 0
	}
	obs.upstreamRequestBody = ""
	obs.upstreamRequestTruncated = false
	obs.upstreamErrorStatus = 0
	obs.upstreamErrorBody = ""
	obs.upstreamErrorTruncated = false

	if len(body) > 0 {
		text, truncated := openrouter.CapturePayloadWithBudget(obs.scope, body, obs.maxBytes)
		obs.upstreamRequestBody = text
		obs.upstreamRequestTruncated = truncated
		obs.upstreamRequestReserved = int64(len(text))
		return
	}

	if req != nil && req.GetBody != nil {
		if obs.scope != nil && !obs.scope.HasAvailableBudget() {
			obs.upstreamRequestTruncated = true
			return
		}
		if rc, err := req.GetBody(); err == nil && rc != nil {
			text, truncated := openrouter.CapturePayloadReaderWithBudget(obs.scope, rc, obs.maxBytes, openRouterObserverMaxReadBodyBytes)
			_ = rc.Close()
			obs.upstreamRequestBody = text
			obs.upstreamRequestTruncated = truncated
			obs.upstreamRequestReserved = int64(len(text))
		}
	}
}

// ObserveOpenRouterUpstreamError records an upstream HTTP >= 400 error body for the current attempt.
func ObserveOpenRouterUpstreamError(ctx context.Context, statusCode int, body []byte) {
	obs := OpenRouterRoundObserverFromContext(ctx)
	if obs == nil {
		return
	}

	obs.mu.Lock()
	defer obs.mu.Unlock()

	obs.upstreamErrorStatus = statusCode
	if !obs.debugLogging {
		return
	}
	if obs.upstreamErrorReserved > 0 && obs.scope != nil {
		obs.scope.Release(obs.upstreamErrorReserved)
		obs.upstreamErrorReserved = 0
	}
	obs.upstreamErrorBody = ""
	obs.upstreamErrorTruncated = false

	if len(body) > 0 {
		text, truncated := openrouter.CapturePayloadWithBudget(obs.scope, body, obs.maxBytes)
		obs.upstreamErrorBody = text
		obs.upstreamErrorTruncated = truncated
		obs.upstreamErrorReserved = int64(len(text))
	}
}

// Snapshot returns an immutable copy of the observed round metadata and captured payloads.
func (o *OpenRouterRoundObserver) Snapshot() OpenRouterRoundObservation {
	if o == nil {
		return OpenRouterRoundObservation{}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return OpenRouterRoundObservation{
		UpstreamAttempts:         int(o.upstreamAttempts.Load()),
		UpstreamURL:              o.upstreamURL,
		UpstreamRequestBody:      o.upstreamRequestBody,
		UpstreamRequestTruncated: o.upstreamRequestTruncated,
		UpstreamErrorStatus:      o.upstreamErrorStatus,
		UpstreamErrorBody:        o.upstreamErrorBody,
		UpstreamErrorTruncated:   o.upstreamErrorTruncated,
	}
}
