package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ip"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openrouter"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"go.uber.org/zap"
)

const (
	openRouterMaxSingleBodyBytes    int64 = 8 * 1024 * 1024 // 8 MiB per intermediate/sanitized body
	openRouterStreamMaxLineBytes    int   = 4 * 1024 * 1024 // 4 MiB bounded SSE line buffer
	openRouterSyncSettlementTimeout       = 15 * time.Second
)

// openRouterMemReservation tracks an active reservation against the shared ingress
// BodyMemoryBudget so callers can reserve a conservative upper bound BEFORE allocating
// intermediate copies, reconcile to exact bytes afterward, and release idempotently.
type openRouterMemReservation struct {
	ctx       context.Context
	maxSingle int64
	mu        sync.Mutex
	reserved  int64
}

func openRouterMaxSingleBody(cfg *config.Config) int64 {
	maxSingle := openRouterMaxSingleBodyBytes
	if cfg != nil && cfg.Gateway.MaxBodySize > 0 && cfg.Gateway.MaxBodySize < maxSingle {
		maxSingle = cfg.Gateway.MaxBodySize
	}
	return maxSingle
}

func openRouterHardDeadline(cfg *config.Config) time.Duration {
	if cfg != nil && cfg.Gateway.OpenRouterHardDeadlineSeconds > 0 {
		return time.Duration(cfg.Gateway.OpenRouterHardDeadlineSeconds) * time.Second
	}
	return service.DefaultOpenRouterHardDeadline
}

// reserveOpenRouterBodyUpperBound reserves a conservative upper bound BEFORE allocating
// a copy in the shared ingress BodyMemoryBudget, distinguishing per-request size limits (413)
// from transient shared memory budget exhaustion (503).
func reserveOpenRouterBodyUpperBound(ctx context.Context, cfg *config.Config, minRequired, upperBound int64) (*openRouterMemReservation, int, string, error) {
	maxSingle := openRouterMaxSingleBody(cfg)
	if minRequired > maxSingle {
		return nil, http.StatusRequestEntityTooLarge, "request_too_large", fmt.Errorf("request body size %d exceeds maximum allowed %d bytes", minRequired, maxSingle)
	}
	reserveBytes := upperBound
	if reserveBytes < minRequired {
		reserveBytes = minRequired
	}
	if reserveBytes > maxSingle {
		reserveBytes = maxSingle
	}
	if reserveBytes > 0 {
		if err := pkghttputil.ReserveRequestBodyMemory(ctx, reserveBytes); err != nil {
			if errors.Is(err, pkghttputil.ErrRequestBodyMemoryBudget) {
				return nil, http.StatusServiceUnavailable, "server_error", err
			}
			return nil, http.StatusInternalServerError, "server_error", err
		}
	}
	return &openRouterMemReservation{
		ctx:       ctx,
		maxSingle: maxSingle,
		reserved:  reserveBytes,
	}, 0, "", nil
}

// Reconcile adjusts the reservation from its conservative pre-allocation estimate to
// actualBytes, releasing excess immediately or reserving any remaining delta.
func (r *openRouterMemReservation) Reconcile(actualBytes int64) (int, string, error) {
	if r == nil {
		return 0, "", nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if actualBytes > r.maxSingle {
		if r.reserved > 0 {
			pkghttputil.ReleaseRequestBodyMemory(r.ctx, r.reserved)
			r.reserved = 0
		}
		return http.StatusRequestEntityTooLarge, "request_too_large", fmt.Errorf("request body size %d exceeds maximum allowed %d bytes", actualBytes, r.maxSingle)
	}
	if actualBytes < r.reserved {
		pkghttputil.ReleaseRequestBodyMemory(r.ctx, r.reserved-actualBytes)
		r.reserved = actualBytes
		return 0, "", nil
	}
	if actualBytes > r.reserved {
		delta := actualBytes - r.reserved
		if err := pkghttputil.ReserveRequestBodyMemory(r.ctx, delta); err != nil {
			if r.reserved > 0 {
				pkghttputil.ReleaseRequestBodyMemory(r.ctx, r.reserved)
				r.reserved = 0
			}
			if errors.Is(err, pkghttputil.ErrRequestBodyMemoryBudget) {
				return http.StatusServiceUnavailable, "server_error", err
			}
			return http.StatusInternalServerError, "server_error", err
		}
		r.reserved = actualBytes
	}
	return 0, "", nil
}

// Release idempotently returns all reserved bytes to the shared ingress BodyMemoryBudget.
func (r *openRouterMemReservation) Release() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.reserved > 0 {
		n := r.reserved
		r.reserved = 0
		r.mu.Unlock()
		pkghttputil.ReleaseRequestBodyMemory(r.ctx, n)
		return
	}
	r.mu.Unlock()
}

// reserveOpenRouterBodyBytes reserves exact bytes for an intermediate OpenRouter request copy
// in the shared ingress BodyMemoryBudget, distinguishing per-request size limit (413)
// from transient shared memory budget exhaustion (503).
func reserveOpenRouterBodyBytes(ctx context.Context, cfg *config.Config, n int64) (func(), int, string, error) {
	res, status, errType, err := reserveOpenRouterBodyUpperBound(ctx, cfg, n, n)
	if err != nil {
		return func() {}, status, errType, err
	}
	return res.Release, 0, "", nil
}

func prepareOpenRouterChatRequest(c *gin.Context, cfg *config.Config, body []byte) (*openrouter.SanitizedRequest, func(), int, string, string) {
	openrouter.SanitizeHeaders(c.Request.Header)
	// Reserve conservative upper bound BEFORE allocating the sanitized copy so
	// concurrent memory exhaustion (503) or oversized requests (413) fail prior to allocation.
	minReq := int64(len(body))
	upper := minReq + 256
	res, status, errType, memErr := reserveOpenRouterBodyUpperBound(c.Request.Context(), cfg, minReq, upper)
	if memErr != nil {
		if status == http.StatusServiceUnavailable {
			c.Header("Retry-After", "1")
			return nil, func() {}, status, errType, "Server memory budget temporarily exhausted, please retry shortly"
		}
		return nil, func() {}, status, errType, memErr.Error()
	}

	sanitized, err := openrouter.SanitizeChatCompletionsRequest(body)
	if err != nil {
		res.Release()
		if reqErr, ok := openrouter.IsRequestError(err); ok {
			return nil, func() {}, reqErr.StatusCode, "invalid_request_error", reqErr.Message
		}
		return nil, func() {}, http.StatusBadRequest, "invalid_request_error", err.Error()
	}

	if rStatus, rErrType, rErr := res.Reconcile(int64(len(sanitized.Body))); rErr != nil {
		if rStatus == http.StatusServiceUnavailable {
			c.Header("Retry-After", "1")
			return nil, func() {}, rStatus, rErrType, "Server memory budget temporarily exhausted, please retry shortly"
		}
		return nil, func() {}, rStatus, rErrType, rErr.Error()
	}
	return sanitized, res.Release, 0, "", ""
}

// prepareOpenRouterStructuredRound0Body reserves a conservative upper bound BEFORE
// injecting the structured output schema prompt into messages, then reconciles to exact bytes.
func prepareOpenRouterStructuredRound0Body(c *gin.Context, cfg *config.Config, sanitized *openrouter.SanitizedRequest) ([]byte, func(), int, string, string) {
	if sanitized == nil || sanitized.ResponseFormat == nil {
		return nil, func() {}, 0, "", ""
	}
	instruction := openrouter.BuildStructuredOutputInstruction(sanitized.ResponseFormat)
	minReq := int64(len(sanitized.Body)) + int64(len(instruction))
	// Factor 2 accounts for JSON string escaping (quotes, newlines) of the instruction.
	upper := int64(len(sanitized.Body)) + int64(len(instruction))*2 + 512
	res, status, errType, memErr := reserveOpenRouterBodyUpperBound(c.Request.Context(), cfg, minReq, upper)
	if memErr != nil {
		if status == http.StatusServiceUnavailable {
			c.Header("Retry-After", "1")
			return nil, func() {}, status, errType, "Server memory budget temporarily exhausted, please retry shortly"
		}
		return nil, func() {}, status, errType, memErr.Error()
	}

	injectedBody, err := openrouter.InjectStructuredOutputPrompt(sanitized.Body, sanitized.ResponseFormat)
	if err != nil {
		res.Release()
		return nil, func() {}, http.StatusBadRequest, "invalid_request_error", "Failed to inject structured output schema: " + err.Error()
	}

	if rStatus, rErrType, rErr := res.Reconcile(int64(len(injectedBody))); rErr != nil {
		if rStatus == http.StatusServiceUnavailable {
			c.Header("Retry-After", "1")
			return nil, func() {}, rStatus, rErrType, "Server memory budget temporarily exhausted, please retry shortly"
		}
		return nil, func() {}, rStatus, rErrType, rErr.Error()
	}
	return injectedBody, res.Release, 0, "", ""
}

// ============================================================================
// Streaming SSE Explicit Terminal State Machine Writer (OR-02)
// ============================================================================

type openRouterStreamState uint8

const (
	orStreamActive openRouterStreamState = iota
	orStreamDoneObserved
	orStreamErrorObserved
	orStreamClientDisconnected
)

type openRouterStreamWriter struct {
	gin.ResponseWriter
	excludeReasoning bool
	includeUsage     bool

	state              openRouterStreamState
	statusCode         int
	headerWritten      bool
	lineBuf            bytes.Buffer
	lastID             string
	lastModel          string
	lastCreated        int64
	lastRawUsage       map[string]any
	sawFinishReason    bool
	sawUpstreamError   bool
	lineBudgetExceeded bool

	// Optional bounded debug capture (allocated only when apiKey.OpenRouterDebugLogging=true)
	debugLogging              bool
	debugScope                *openrouter.DebugCaptureScope
	upstreamAssembler         *openrouter.StreamResponseAssembler
	clientAssembler           *openrouter.StreamResponseAssembler
	upstreamSSEErrorBuf       bytes.Buffer
	upstreamSSEErrorReserved  int64
	upstreamSSEErrorTruncated bool
	rawErrorBuf               bytes.Buffer
	rawErrorReserved          int64
	rawErrorTruncated         bool
}

func newOpenRouterStreamWriter(base gin.ResponseWriter, excludeReasoning, includeUsage bool) *openRouterStreamWriter {
	return &openRouterStreamWriter{
		ResponseWriter:   base,
		excludeReasoning: excludeReasoning,
		includeUsage:     includeUsage,
		statusCode:       http.StatusOK,
	}
}

func (w *openRouterStreamWriter) EnableDebugCapture(scope *openrouter.DebugCaptureScope) {
	if w == nil {
		return
	}
	w.debugLogging = true
	w.debugScope = scope
	w.upstreamAssembler = openrouter.NewStreamResponseAssembler(scope, openrouter.DefaultDebugPayloadMaxBytes)
	w.clientAssembler = openrouter.NewStreamResponseAssembler(scope, openrouter.DefaultDebugPayloadMaxBytes)
}

func (w *openRouterStreamWriter) ReleaseDebug() {
	if w == nil {
		return
	}
	if w.upstreamAssembler != nil {
		w.upstreamAssembler.Release()
	}
	if w.clientAssembler != nil {
		w.clientAssembler.Release()
	}
	if w.upstreamSSEErrorReserved > 0 && w.debugScope != nil {
		w.debugScope.Release(w.upstreamSSEErrorReserved)
		w.upstreamSSEErrorReserved = 0
	}
	w.upstreamSSEErrorBuf.Reset()
	if w.rawErrorReserved > 0 && w.debugScope != nil {
		w.debugScope.Release(w.rawErrorReserved)
		w.rawErrorReserved = 0
	}
	w.rawErrorBuf.Reset()
}

func (w *openRouterStreamWriter) FinalizeDebug(fallbackModel string) (upBody string, upTrunc bool, clientBody string, clientTrunc bool) {
	if w == nil || !w.debugLogging {
		return "", false, "", false
	}
	if w.upstreamAssembler != nil {
		upBody, upTrunc = w.upstreamAssembler.Finalize(fallbackModel)
	}
	if w.clientAssembler != nil {
		clientBody, clientTrunc = w.clientAssembler.Finalize(fallbackModel)
	}

	var upSSEErrBytes []byte
	if w.upstreamSSEErrorBuf.Len() > 0 {
		upSSEErrBytes = append([]byte(nil), w.upstreamSSEErrorBuf.Bytes()...)
	}
	if w.upstreamSSEErrorReserved > 0 && w.debugScope != nil {
		w.debugScope.Release(w.upstreamSSEErrorReserved)
		w.upstreamSSEErrorReserved = 0
	}
	w.upstreamSSEErrorBuf.Reset()

	var rawClientErrBytes []byte
	if w.rawErrorBuf.Len() > 0 {
		rawClientErrBytes = append([]byte(nil), w.rawErrorBuf.Bytes()...)
	}
	if w.rawErrorReserved > 0 && w.debugScope != nil {
		w.debugScope.Release(w.rawErrorReserved)
		w.rawErrorReserved = 0
	}
	w.rawErrorBuf.Reset()

	// Preserve HTTP 200 SSE upstream error event in stage ③ (both immediate and mid-stream).
	if w.sawUpstreamError && len(upSSEErrBytes) > 0 {
		if upBody == "" {
			var trunc bool
			upBody, trunc = openrouter.CapturePayloadWithBudget(w.debugScope, upSSEErrBytes, openrouter.DefaultDebugPayloadMaxBytes)
			upTrunc = upTrunc || w.upstreamSSEErrorTruncated || trunc
		} else {
			var trunc bool
			upBody, trunc = attachSSEErrorToAssembledBody(w.debugScope, upBody, upSSEErrBytes)
			upTrunc = upTrunc || w.upstreamSSEErrorTruncated || trunc
		}
	}

	// Preserve HTTP >= 400 or SSE error event in stage ④ (client response body).
	if len(rawClientErrBytes) > 0 {
		if clientBody == "" {
			var trunc bool
			clientBody, trunc = openrouter.CapturePayloadWithBudget(w.debugScope, rawClientErrBytes, openrouter.DefaultDebugPayloadMaxBytes)
			clientTrunc = clientTrunc || w.rawErrorTruncated || trunc
		} else if w.sawUpstreamError {
			var trunc bool
			clientBody, trunc = attachSSEErrorToAssembledBody(w.debugScope, clientBody, rawClientErrBytes)
			clientTrunc = clientTrunc || w.rawErrorTruncated || trunc
		}
	}

	return upBody, upTrunc, clientBody, clientTrunc
}

func (w *openRouterStreamWriter) captureBoundedErrorBytes(buf *bytes.Buffer, reserved *int64, truncated *bool, p []byte) {
	if !w.debugLogging || len(p) == 0 {
		return
	}
	remain := openrouter.DefaultDebugPayloadMaxBytes - buf.Len()
	if remain <= 0 {
		*truncated = true
		return
	}
	chunk := p
	if len(chunk) > remain {
		chunk = chunk[:remain]
		*truncated = true
	}
	if w.debugScope != nil && !w.debugScope.Reserve(int64(len(chunk))) {
		*truncated = true
		return
	}
	*reserved += int64(len(chunk))
	_, _ = buf.Write(chunk)
}

func (w *openRouterStreamWriter) captureUpstreamSSEErrorBytes(p []byte) {
	w.captureBoundedErrorBytes(&w.upstreamSSEErrorBuf, &w.upstreamSSEErrorReserved, &w.upstreamSSEErrorTruncated, p)
}

func (w *openRouterStreamWriter) captureRawErrorBytes(p []byte) {
	w.captureBoundedErrorBytes(&w.rawErrorBuf, &w.rawErrorReserved, &w.rawErrorTruncated, p)
}

// attachSSEErrorToAssembledBody merges a mid-stream SSE error event into an already-assembled
// partial chat.completion JSON payload while keeping scope reservations strictly accurate.
func attachSSEErrorToAssembledBody(scope *openrouter.DebugCaptureScope, existingBody string, rawErrBytes []byte) (string, bool) {
	if scope != nil && len(existingBody) > 0 {
		scope.Release(int64(len(existingBody)))
	}

	var obj map[string]any
	if err := json.Unmarshal([]byte(existingBody), &obj); err != nil || obj == nil {
		// Fallback: capture raw error event directly if existingBody wasn't a JSON object.
		return openrouter.CapturePayloadWithBudget(scope, rawErrBytes, openrouter.DefaultDebugPayloadMaxBytes)
	}

	errVal := extractSSEErrorValue(rawErrBytes)
	obj["error"] = errVal

	merged, err := json.Marshal(obj)
	if err != nil {
		return openrouter.CapturePayloadWithBudget(scope, rawErrBytes, openrouter.DefaultDebugPayloadMaxBytes)
	}
	return openrouter.CapturePayloadWithBudget(scope, merged, openrouter.DefaultDebugPayloadMaxBytes)
}

func extractSSEErrorValue(raw []byte) any {
	trimmed := bytes.TrimSpace(raw)
	for _, line := range bytes.Split(trimmed, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
		if len(payload) == 0 {
			continue
		}
		dec := json.NewDecoder(bytes.NewReader(payload))
		dec.UseNumber()
		var parsed map[string]any
		if err := dec.Decode(&parsed); err == nil && parsed != nil {
			if errObj, ok := parsed["error"]; ok && errObj != nil {
				return errObj
			}
		}
	}
	return map[string]any{"raw": string(trimmed)}
}

func (w *openRouterStreamWriter) WriteHeader(code int) {
	w.statusCode = code
	w.headerWritten = true
	if code >= 400 {
		w.state = orStreamErrorObserved
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *openRouterStreamWriter) Status() int {
	return w.statusCode
}

func (w *openRouterStreamWriter) WriteString(s string) (int, error) {
	return w.Write([]byte(s))
}

func (w *openRouterStreamWriter) Write(p []byte) (int, error) {
	if !w.headerWritten {
		w.WriteHeader(http.StatusOK)
	}
	// Non-200 or already errored/disconnected: pass through directly if not disconnected.
	if w.statusCode >= 400 || w.state == orStreamErrorObserved {
		if w.sawUpstreamError && w.statusCode < 400 {
			w.captureUpstreamSSEErrorBytes(p)
		}
		w.captureRawErrorBytes(p)
		n, err := w.ResponseWriter.Write(p)
		if err != nil {
			w.state = orStreamClientDisconnected
		}
		return n, err
	}
	if w.state == orStreamClientDisconnected {
		return 0, errors.New("client disconnected")
	}

	consumed := 0
	for len(p) > 0 {
		if w.state == orStreamErrorObserved {
			if w.sawUpstreamError && w.statusCode < 400 {
				w.captureUpstreamSSEErrorBytes(p)
			}
			w.captureRawErrorBytes(p)
			n, err := w.ResponseWriter.Write(p)
			consumed += n
			if err != nil {
				w.state = orStreamClientDisconnected
			}
			return consumed, err
		}
		idx := bytes.IndexByte(p, '\n')
		if idx < 0 {
			if w.lineBuf.Len()+len(p) > openRouterStreamMaxLineBytes {
				w.lineBudgetExceeded = true
				w.state = orStreamErrorObserved
				return consumed, errors.New("SSE line exceeded maximum buffer size")
			}
			w.lineBuf.Write(p)
			consumed += len(p)
			return consumed, nil
		}
		seg := p[:idx+1]
		p = p[idx+1:]
		consumed += len(seg)

		var fullLine []byte
		if w.lineBuf.Len() > 0 {
			if w.lineBuf.Len()+len(seg) > openRouterStreamMaxLineBytes {
				w.lineBudgetExceeded = true
				w.state = orStreamErrorObserved
				return consumed, errors.New("SSE line exceeded maximum buffer size")
			}
			w.lineBuf.Write(seg)
			fullLine = append([]byte(nil), w.lineBuf.Bytes()...)
			w.lineBuf.Reset()
		} else {
			fullLine = seg
		}

		if err := w.processLine(fullLine); err != nil {
			w.state = orStreamClientDisconnected
			return consumed, err
		}
	}
	return consumed, nil
}

func (w *openRouterStreamWriter) processLine(rawLine []byte) error {
	trimmed := bytes.TrimSpace(rawLine)
	if len(trimmed) == 0 {
		if w.state == orStreamDoneObserved {
			return nil
		}
		_, err := w.ResponseWriter.Write(rawLine)
		return err
	}

	if !bytes.HasPrefix(trimmed, []byte("data:")) {
		if w.state == orStreamDoneObserved {
			return nil
		}
		_, err := w.ResponseWriter.Write(rawLine)
		return err
	}

	payload := bytes.TrimSpace(bytes.TrimPrefix(trimmed, []byte("data:")))
	if bytes.Equal(payload, []byte("[DONE]")) {
		// Hold [DONE] until Finish() so authoritative final usage + settled cost chunk
		// can be emitted cleanly immediately before [DONE].
		w.state = orStreamDoneObserved
		return nil
	}

	transformed, meta, suppressed, err := openrouter.TransformStreamChunkData(payload, w.excludeReasoning, w.includeUsage)
	if err != nil {
		// Unparseable JSON chunk: forward verbatim without corrupting stream.
		_, wErr := w.ResponseWriter.Write(rawLine)
		return wErr
	}
	if meta.ID != "" {
		w.lastID = meta.ID
	}
	if meta.Model != "" {
		w.lastModel = meta.Model
	}
	if meta.Created > 0 {
		w.lastCreated = meta.Created
	}
	if meta.FinishReason != "" {
		w.sawFinishReason = true
	}
	if meta.HasUsage && len(meta.RawUsage) > 0 {
		w.lastRawUsage = meta.RawUsage
	}
	if meta.HasError {
		w.sawUpstreamError = true
		w.state = orStreamErrorObserved
		w.captureUpstreamSSEErrorBytes(rawLine)
		w.captureRawErrorBytes(rawLine)
		_, wErr := w.ResponseWriter.Write(rawLine)
		if wErr == nil {
			w.ResponseWriter.Flush()
		}
		return wErr
	}
	if w.upstreamAssembler != nil {
		w.upstreamAssembler.WriteChunk(rawLine)
	}
	if suppressed {
		return nil
	}

	out := make([]byte, 0, len(transformed)+7)
	out = append(out, "data: "...)
	out = append(out, transformed...)
	out = append(out, '\n')
	if w.clientAssembler != nil {
		w.clientAssembler.WriteChunk(out)
	}
	_, wErr := w.ResponseWriter.Write(out)
	return wErr
}

type openRouterStreamTermination struct {
	VerifiedComplete   bool
	Truncated          bool
	ClientDisconnected bool
}

// Finish emits the final authoritative usage chunk (when includeUsage=true) and
// the held [DONE] sentinel ONLY when the stream terminated cleanly with [DONE]
// (never fabricating [DONE] from finish_reason alone without verified adapter completion).
func (w *openRouterStreamWriter) Finish(forwardErr error, settlement *service.UsageSettlementResult, settled bool, model string) {
	w.FinishWithStatus(forwardErr, openRouterStreamTermination{}, settlement, settled, model)
}

// FinishWithStatus emits the final authoritative usage chunk (when includeUsage=true)
// and [DONE] ONLY when the protocol adapter and writer agree the stream completed cleanly
// without error, truncation, or client disconnect.
func (w *openRouterStreamWriter) FinishWithStatus(
	forwardErr error,
	term openRouterStreamTermination,
	settlement *service.UsageSettlementResult,
	settled bool,
	model string,
) {
	if w.state == orStreamClientDisconnected ||
		w.state == orStreamErrorObserved ||
		w.statusCode >= 400 ||
		w.sawUpstreamError ||
		w.lineBudgetExceeded ||
		term.Truncated ||
		term.ClientDisconnected {
		return
	}
	if forwardErr != nil {
		// Never fabricate [DONE] on truncated/failed streams.
		return
	}
	if w.state != orStreamDoneObserved {
		// Only accept finish_reason without [DONE] when the protocol adapter explicitly
		// verified normal end-of-stream (e.g. raw CC upstream that closed cleanly after finish_reason).
		if !w.sawFinishReason || !term.VerifiedComplete {
			return
		}
	}

	if w.includeUsage {
		actualCost := decimal.Zero
		if settled && settlement != nil && settlement.Applied {
			actualCost = settlement.ActualCostDecimal
		}
		pubUsage := openrouter.ProjectPublicUsage(w.lastRawUsage, true, actualCost)
		useModel := w.lastModel
		if useModel == "" {
			useModel = model
		}
		created := w.lastCreated
		if created == 0 {
			created = time.Now().Unix()
		}
		chunkBytes, err := openrouter.BuildFinalUsageStreamChunk(w.lastID, useModel, created, pubUsage)
		if err == nil {
			if w.clientAssembler != nil {
				line := make([]byte, 0, len(chunkBytes)+7)
				line = append(line, "data: "...)
				line = append(line, chunkBytes...)
				line = append(line, '\n')
				w.clientAssembler.WriteChunk(line)
			}
			_, _ = w.ResponseWriter.Write([]byte("data: "))
			_, _ = w.ResponseWriter.Write(chunkBytes)
			_, _ = w.ResponseWriter.Write([]byte("\n\n"))
		}
	}

	_, _ = w.ResponseWriter.Write([]byte("data: [DONE]\n\n"))
	w.ResponseWriter.Flush()
}

// ============================================================================
// Bounded Non-Streaming Capture ResponseWriter
// ============================================================================

type openRouterCaptureWriter struct {
	gin.ResponseWriter
	budget        *service.BufferedResponseBudget
	headers       http.Header
	statusCode    int
	headerWritten bool
	body          bytes.Buffer
	budgetErr     error
}

func newOpenRouterCaptureWriter(base gin.ResponseWriter, budget *service.BufferedResponseBudget) *openRouterCaptureWriter {
	return &openRouterCaptureWriter{
		ResponseWriter: base,
		budget:         budget,
		headers:        make(http.Header),
		statusCode:     http.StatusOK,
	}
}

func (w *openRouterCaptureWriter) Header() http.Header {
	return w.headers
}

func (w *openRouterCaptureWriter) WriteHeader(code int) {
	if !w.headerWritten {
		w.statusCode = code
		w.headerWritten = true
	}
}

func (w *openRouterCaptureWriter) WriteHeaderNow() {
	if !w.headerWritten {
		w.statusCode = http.StatusOK
		w.headerWritten = true
	}
}

func (w *openRouterCaptureWriter) Status() int {
	return w.statusCode
}

func (w *openRouterCaptureWriter) Size() int {
	if !w.headerWritten && w.body.Len() == 0 {
		return -1
	}
	return w.body.Len()
}

func (w *openRouterCaptureWriter) Written() bool {
	return w.headerWritten || w.body.Len() > 0
}

func (w *openRouterCaptureWriter) Flush() {}

func (w *openRouterCaptureWriter) WriteString(s string) (int, error) {
	return w.Write([]byte(s))
}

func (w *openRouterCaptureWriter) Write(p []byte) (int, error) {
	if !w.headerWritten {
		w.WriteHeader(http.StatusOK)
	}
	if w.budgetErr != nil {
		return 0, w.budgetErr
	}
	if w.budget != nil && len(p) > 0 {
		if err := w.budget.Reserve(int64(len(p))); err != nil {
			w.budgetErr = err
			return 0, err
		}
	}
	return w.body.Write(p)
}

func copyHeadersToWriter(dst http.Header, src http.Header) {
	for k, vals := range src {
		if strings.EqualFold(k, "Content-Length") {
			continue
		}
		dst[k] = append([]string(nil), vals...)
	}
}

func deriveRoundClientRequestID(baseCtx context.Context, round int) string {
	baseID := ""
	if baseCtx != nil {
		if v, _ := baseCtx.Value(ctxkey.ClientRequestID).(string); strings.TrimSpace(v) != "" {
			baseID = strings.TrimSpace(v)
		} else if v, _ := baseCtx.Value(ctxkey.RequestID).(string); strings.TrimSpace(v) != "" {
			baseID = strings.TrimSpace(v)
		}
	}
	if baseID == "" {
		baseID = uuid.NewString()
	}
	return fmt.Sprintf("%s:or-r%d", baseID, round)
}

type openRouterRequestUIDKey struct{}

func withOpenRouterRequestUID(ctx context.Context, uid string) context.Context {
	if uid == "" {
		return ctx
	}
	return context.WithValue(ctx, openRouterRequestUIDKey{}, uid)
}

func openRouterRequestUIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	uid, _ := ctx.Value(openRouterRequestUIDKey{}).(string)
	return uid
}

// ============================================================================
// Unified Cross-Platform OpenRouter Orchestrator
// ============================================================================

type openRouterRoundOutcome struct {
	AccountID              int64
	AccountName            string
	Platform               string
	ChannelID              *int64
	UpstreamModel          string
	UpstreamEndpoint       string
	Settlement             *service.UsageSettlementResult
	SettleErr              error
	ForwardErr             error
	CyberBlocked           bool
	StreamTruncated        bool
	ClientDisconnect       bool
	StreamVerifiedComplete bool
	UpstreamSafetyReason   string
}

type openRouterPlatformAdapter struct {
	cfg                      *config.Config
	billingCacheService      *service.BillingCacheService
	openRouterRequestService *service.OpenRouterRequestService
	apiKey                   *service.APIKey
	subject                  middleware2.AuthSubject
	subscription             *service.UserSubscription
	quotaPlatform            string
	reqModel                 string
	rawRequestBody           []byte
	requestStart             time.Time
	submitMandatoryTask      func(parent context.Context, task service.UsageRecordTask)
	errorWriter              func(c *gin.Context, status int, errType, message string)
	initialBody              []byte
	initialBodyRelease       func()
	initialInflightRelease   func()
	checkRoundSecurity       func(c *gin.Context, roundBody []byte) bool // returns true if allowed, false if already wrote error
	reserveInflight          func(c *gin.Context, roundBody []byte) (func(), error)
	runRound                 func(c *gin.Context, roundBody []byte) openRouterRoundOutcome
}

type openRouterRequestTracker struct {
	svc                     *service.OpenRouterRequestService
	submitMandatoryTask     func(parent context.Context, task service.UsageRecordTask)
	requestUID              string
	apiKey                  *service.APIKey
	userID                  int64
	requestedModel          string
	stream                  bool
	structuredOutput        bool
	responseFormatType      string
	requestStart            time.Time
	debugLogging            bool
	debugScope              *openrouter.DebugCaptureScope
	clientRequestBody       string
	clientRequestTruncated  bool
	httpStatus              int
	terminalType            string
	errorSummary            string
	clientResponseBody      string
	clientResponseTruncated bool
	clientResponseSet       bool
	rounds                  []service.OpenRouterRequestRound
	flushed                 bool
}

func newOpenRouterRequestTracker(sanitized *openrouter.SanitizedRequest, adapter openRouterPlatformAdapter) *openRouterRequestTracker {
	start := adapter.requestStart
	if start.IsZero() {
		start = time.Now()
	}
	debugLogging := adapter.apiKey != nil && adapter.apiKey.OpenRouterDebugLogging
	var debugScope *openrouter.DebugCaptureScope
	if debugLogging && adapter.openRouterRequestService != nil {
		debugScope = adapter.openRouterRequestService.DebugBudget().NewScope()
	}
	var userID int64
	if adapter.apiKey != nil {
		userID = adapter.apiKey.UserID
	}
	if userID == 0 {
		userID = adapter.subject.UserID
	}
	reqModel := adapter.reqModel
	if reqModel == "" && sanitized != nil {
		reqModel = sanitized.Model
	}
	respFormatType := ""
	structured := false
	if sanitized != nil && sanitized.ResponseFormat != nil {
		structured = true
		respFormatType = sanitized.ResponseFormat.Type
	}
	t := &openRouterRequestTracker{
		svc:                 adapter.openRouterRequestService,
		submitMandatoryTask: adapter.submitMandatoryTask,
		requestUID:          uuid.NewString(),
		apiKey:              adapter.apiKey,
		userID:              userID,
		requestedModel:      reqModel,
		stream:              sanitized != nil && sanitized.Stream,
		structuredOutput:    structured,
		responseFormatType:  respFormatType,
		requestStart:        start,
		debugLogging:        debugLogging,
		debugScope:          debugScope,
		httpStatus:          http.StatusOK,
		terminalType:        service.OpenRouterTerminalCompleted,
	}
	if debugLogging && len(adapter.rawRequestBody) > 0 {
		t.clientRequestBody, t.clientRequestTruncated = openrouter.CapturePayloadWithBudget(
			debugScope, adapter.rawRequestBody, openrouter.DefaultDebugPayloadMaxBytes,
		)
	}
	return t
}

func (t *openRouterRequestTracker) ReleaseScope() {
	if t != nil && t.debugScope != nil {
		t.debugScope.ReleaseAll()
	}
}

func (t *openRouterRequestTracker) SetTerminalBytes(httpStatus int, terminalType, errSummary string, clientRespBytes []byte) {
	if t == nil {
		return
	}
	t.httpStatus = httpStatus
	if terminalType != "" {
		t.terminalType = terminalType
	}
	t.errorSummary = truncateErrorSummary(errSummary)
	if t.debugLogging && !t.clientResponseSet && len(clientRespBytes) > 0 {
		t.clientResponseBody, t.clientResponseTruncated = openrouter.CapturePayloadWithBudget(
			t.debugScope, clientRespBytes, openrouter.DefaultDebugPayloadMaxBytes,
		)
		t.clientResponseSet = true
	}
}

func (t *openRouterRequestTracker) SetTerminalCaptured(httpStatus int, terminalType, errSummary, clientResp string, clientRespTrunc bool) {
	if t == nil {
		return
	}
	t.httpStatus = httpStatus
	if terminalType != "" {
		t.terminalType = terminalType
	}
	t.errorSummary = truncateErrorSummary(errSummary)
	if t.debugLogging {
		t.clientResponseBody = clientResp
		t.clientResponseTruncated = clientRespTrunc
		t.clientResponseSet = true
	}
}

func (t *openRouterRequestTracker) AddRound(
	roundIdx int,
	obs service.OpenRouterRoundObservation,
	outcome openRouterRoundOutcome,
	httpStatus int,
	status string,
	roundDurMs int,
	upstreamRespBody string,
	upstreamRespTrunc bool,
	validationSummary string,
) int {
	if t == nil || (obs.UpstreamAttempts <= 0 && outcome.Settlement == nil) {
		return -1
	}
	kind := service.OpenRouterRoundKindInitial
	if roundIdx > 0 {
		kind = service.OpenRouterRoundKindRepair
	}
	rd := service.OpenRouterRequestRound{
		RoundIndex: roundIdx,
		RoundKind:  kind,
		HTTPStatus: httpStatus,
		Status:     status,
		DurationMs: roundDurMs,
		CreatedAt:  time.Now().UTC(),
	}
	if outcome.AccountID > 0 {
		id := outcome.AccountID
		rd.AccountID = &id
	}
	if outcome.AccountName != "" {
		v := outcome.AccountName
		rd.AccountName = &v
	}
	if outcome.Platform != "" {
		v := outcome.Platform
		rd.Platform = &v
	}
	if outcome.ChannelID != nil {
		v := *outcome.ChannelID
		rd.ChannelID = &v
	}
	if outcome.UpstreamModel != "" {
		v := outcome.UpstreamModel
		rd.UpstreamModel = &v
	}
	if obs.UpstreamURL != "" {
		v := obs.UpstreamURL
		rd.UpstreamEndpoint = &v
	} else if outcome.UpstreamEndpoint != "" {
		v := outcome.UpstreamEndpoint
		rd.UpstreamEndpoint = &v
	}
	if outcome.Settlement != nil {
		s := outcome.Settlement
		if s.BillingRequestID != "" {
			v := s.BillingRequestID
			rd.UsageLogRequestID = &v
		}
		rd.InputTokens = s.InputTokens
		rd.OutputTokens = s.OutputTokens
		rd.CacheCreationTokens = s.CacheCreationTokens
		rd.CacheReadTokens = s.CacheReadTokens
		rd.TotalTokens = s.InputTokens + s.OutputTokens + s.CacheCreationTokens + s.CacheReadTokens
		rd.StandardCost = s.StandardCost
		if s.Applied {
			rd.ActualCost = s.ActualCost
		}
		if s.AccountRateMultiplier != nil {
			v := *s.AccountRateMultiplier
			rd.AccountRateMultiplier = &v
		}
		rd.AccountCost = s.AccountCost
		if s.DurationMs > 0 {
			rd.DurationMs = s.DurationMs
		}
		if s.FirstTokenMs != nil {
			v := *s.FirstTokenMs
			rd.FirstTokenMs = &v
		}
		if rd.UpstreamModel == nil && s.UpstreamModel != "" {
			v := s.UpstreamModel
			rd.UpstreamModel = &v
		}
		if rd.UpstreamEndpoint == nil && s.UpstreamEndpoint != "" {
			v := s.UpstreamEndpoint
			rd.UpstreamEndpoint = &v
		}
		if rd.ChannelID == nil && s.ChannelID != nil {
			v := *s.ChannelID
			rd.ChannelID = &v
		}
	}
	if validationSummary != "" {
		v := truncateErrorSummary(validationSummary)
		rd.ValidationSummary = &v
	}
	if t.debugLogging {
		if obs.UpstreamRequestBody != "" {
			v := obs.UpstreamRequestBody
			rd.UpstreamRequestBody = &v
		}
		rd.UpstreamRequestTruncated = obs.UpstreamRequestTruncated
		if upstreamRespBody != "" {
			v := upstreamRespBody
			rd.UpstreamResponseBody = &v
		}
		rd.UpstreamResponseTruncated = upstreamRespTrunc
	}
	t.rounds = append(t.rounds, rd)
	return len(t.rounds) - 1
}

func (t *openRouterRequestTracker) UpdateRoundValidation(idx int, status, summary string) {
	if t == nil || idx < 0 || idx >= len(t.rounds) {
		return
	}
	if status != "" {
		t.rounds[idx].Status = status
	}
	if summary != "" {
		v := truncateErrorSummary(summary)
		t.rounds[idx].ValidationSummary = &v
	}
}

func (t *openRouterRequestTracker) Flush(parentCtx context.Context) {
	if t == nil || t.flushed {
		return
	}
	t.flushed = true
	if t.svc == nil || len(t.rounds) == 0 {
		t.ReleaseScope()
		return
	}

	now := time.Now().UTC()
	var apiKeyID int64
	var groupID *int64
	if t.apiKey != nil {
		apiKeyID = t.apiKey.ID
		if t.apiKey.GroupID != nil {
			gid := *t.apiKey.GroupID
			groupID = &gid
		}
	}

	record := &service.OpenRouterRequestRecord{
		RequestUID:              t.requestUID,
		UserID:                  t.userID,
		APIKeyID:                apiKeyID,
		GroupID:                 groupID,
		RequestedModel:          t.requestedModel,
		Stream:                  t.stream,
		StructuredOutput:        t.structuredOutput,
		ResponseFormatType:      t.responseFormatType,
		RoundCount:              len(t.rounds),
		HTTPStatus:              t.httpStatus,
		TerminalType:            t.terminalType,
		TotalDurationMs:         int(time.Since(t.requestStart).Milliseconds()),
		DebugLogged:             t.debugLogging,
		DebugExpired:            false,
		ClientRequestTruncated:  t.clientRequestTruncated,
		ClientResponseTruncated: t.clientResponseTruncated,
		CreatedAt:               now,
		Rounds:                  append([]service.OpenRouterRequestRound(nil), t.rounds...),
	}
	if t.errorSummary != "" {
		v := t.errorSummary
		record.ErrorSummary = &v
	}
	if t.debugLogging {
		retentionDays := service.DefaultOpenRouterDebugRetentionDays
		if t.apiKey != nil {
			retentionDays = t.apiKey.EffectiveOpenRouterDebugRetentionDays()
		}
		exp := now.AddDate(0, 0, retentionDays)
		record.DebugExpiresAt = &exp
		if t.clientRequestBody != "" {
			v := t.clientRequestBody
			record.ClientRequestBody = &v
		}
		if t.clientResponseBody != "" {
			v := t.clientResponseBody
			record.ClientResponseBody = &v
		}
	}

	for i := range record.Rounds {
		rd := &record.Rounds[i]
		record.TotalInputTokens += rd.InputTokens
		record.TotalOutputTokens += rd.OutputTokens
		record.TotalCacheCreationTokens += rd.CacheCreationTokens
		record.TotalCacheReadTokens += rd.CacheReadTokens
		record.TotalTokens += rd.TotalTokens
		record.TotalStandardCost += rd.StandardCost
		record.TotalActualCost += rd.ActualCost
		record.TotalAccountCost += rd.AccountCost
		if record.FirstTokenMs == nil && rd.FirstTokenMs != nil {
			v := *rd.FirstTokenMs
			record.FirstTokenMs = &v
		}
	}

	asyncScope := t.debugScope.TransferAll()
	submitOpenRouterRecordTask(parentCtx, t.submitMandatoryTask, t.svc, record, asyncScope)
}

func submitOpenRouterRecordTask(
	parentCtx context.Context,
	submit func(parent context.Context, task service.UsageRecordTask),
	svc *service.OpenRouterRequestService,
	record *service.OpenRouterRequestRecord,
	scope *openrouter.DebugCaptureScope,
) {
	task := func(ctx context.Context) {
		defer scope.ReleaseAll()
		_ = svc.Create(ctx, record)
	}
	if submit != nil {
		submit(parentCtx, task)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parentCtx), openRouterSyncSettlementTimeout)
	defer cancel()
	task(ctx)
}

func truncateErrorSummary(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= 1024 {
		return s
	}
	out, _ := openrouter.TruncateUTF8String(s, 1024)
	return out
}

func classifyOpenRouterTerminal(httpStatus int, forwardErr error, clientDisconnect, streamTruncated bool) string {
	switch {
	case clientDisconnect || errors.Is(forwardErr, context.Canceled) || httpStatus == 499:
		return service.OpenRouterTerminalClientCanceled
	case streamTruncated || errors.Is(forwardErr, service.ErrUpstreamStreamTruncated):
		return service.OpenRouterTerminalStreamError
	case httpStatus == http.StatusUnprocessableEntity:
		return service.OpenRouterTerminalSchemaExhausted
	case httpStatus >= 400 || forwardErr != nil:
		return service.OpenRouterTerminalUpstreamError
	default:
		return service.OpenRouterTerminalCompleted
	}
}

func runOpenRouterChatCompletions(
	c *gin.Context,
	sanitized *openrouter.SanitizedRequest,
	adapter openRouterPlatformAdapter,
) {
	// Ensure initial inflight balance reservation is always released on exit even if
	// Branch A/B or an early error path returns before round 0 completes.
	if adapter.initialInflightRelease != nil {
		defer adapter.initialInflightRelease()
	}

	parentCtx := c.Request.Context()
	tracker := newOpenRouterRequestTracker(sanitized, adapter)
	defer tracker.ReleaseScope()
	defer tracker.Flush(parentCtx)

	// Branch A: Streaming (ResponseFormat is guaranteed nil by sanitizer)
	if sanitized.Stream {
		origWriter := c.Writer
		streamWriter := newOpenRouterStreamWriter(origWriter, sanitized.ExcludeReasoning, sanitized.IncludeUsage)
		if tracker.debugLogging {
			streamWriter.EnableDebugCapture(tracker.debugScope)
			defer streamWriter.ReleaseDebug()
		}
		c.Writer = streamWriter

		compatBaseCtx := service.WithOpenRouterCompat(parentCtx)
		roundObs := service.NewOpenRouterRoundObserver(tracker.debugLogging, tracker.debugScope, openrouter.DefaultDebugPayloadMaxBytes)
		roundCtx := context.WithValue(compatBaseCtx, ctxkey.ClientRequestID, deriveRoundClientRequestID(compatBaseCtx, 0))
		roundCtx = withOpenRouterRequestUID(roundCtx, tracker.requestUID)
		roundCtx = service.WithOpenRouterRoundObserver(roundCtx, roundObs)
		origReq := c.Request
		c.Request = origReq.WithContext(roundCtx)

		roundStart := time.Now()
		outcome := adapter.runRound(c, sanitized.Body)
		roundDurMs := int(time.Since(roundStart).Milliseconds())

		c.Request = origReq
		c.Writer = origWriter

		streamWriter.FinishWithStatus(
			outcome.ForwardErr,
			openRouterStreamTermination{
				VerifiedComplete:   outcome.StreamVerifiedComplete,
				Truncated:          outcome.StreamTruncated,
				ClientDisconnected: outcome.ClientDisconnect,
			},
			outcome.Settlement,
			outcome.Settlement != nil && outcome.SettleErr == nil,
			sanitized.Model,
		)

		obs := roundObs.Snapshot()
		upBody, upTrunc, cliBody, cliTrunc := streamWriter.FinalizeDebug(sanitized.Model)
		finalStatus := streamWriter.statusCode
		if finalStatus == 0 {
			finalStatus = http.StatusOK
		}
		if obs.UpstreamErrorStatus >= 400 && finalStatus < 400 && outcome.ForwardErr != nil {
			finalStatus = obs.UpstreamErrorStatus
		}
		if finalStatus >= 400 && obs.UpstreamErrorBody != "" {
			upBody = obs.UpstreamErrorBody
			upTrunc = obs.UpstreamErrorTruncated
		}
		errMsg := ""
		if outcome.ForwardErr != nil {
			errMsg = outcome.ForwardErr.Error()
		} else if streamWriter.sawUpstreamError {
			errMsg = "upstream SSE error event"
		}
		termType := classifyOpenRouterTerminal(finalStatus, outcome.ForwardErr, outcome.ClientDisconnect || streamWriter.state == orStreamClientDisconnected, outcome.StreamTruncated)
		if streamWriter.sawUpstreamError && termType == service.OpenRouterTerminalCompleted {
			termType = service.OpenRouterTerminalUpstreamError
		}
		roundStatus := service.OpenRouterRoundStatusCompleted
		if termType == service.OpenRouterTerminalStreamError {
			roundStatus = service.OpenRouterRoundStatusStreamError
		} else if termType != service.OpenRouterTerminalCompleted {
			roundStatus = service.OpenRouterRoundStatusUpstreamError
		}
		tracker.AddRound(0, obs, outcome, finalStatus, roundStatus, roundDurMs, upBody, upTrunc, errMsg)
		tracker.SetTerminalCaptured(finalStatus, termType, errMsg, cliBody, cliTrunc)
		return
	}

	// Branch B: Non-streaming plain request (no json_schema / json_object)
	if sanitized.ResponseFormat == nil {
		origWriter := c.Writer
		origReq := c.Request
		baseCtx := service.WithOpenRouterCompat(parentCtx)

		budgetCtx, respBudget, releaseRespBudget := service.WithBufferedResponseBudget(baseCtx, service.DefaultOpenRouterMaxBufferedResponseBytes)
		defer releaseRespBudget()
		roundObs := service.NewOpenRouterRoundObserver(tracker.debugLogging, tracker.debugScope, openrouter.DefaultDebugPayloadMaxBytes)
		roundCtx := context.WithValue(budgetCtx, ctxkey.ClientRequestID, deriveRoundClientRequestID(baseCtx, 0))
		roundCtx = withOpenRouterRequestUID(roundCtx, tracker.requestUID)
		roundCtx = service.WithOpenRouterRoundObserver(roundCtx, roundObs)
		c.Request = origReq.WithContext(roundCtx)

		capture := newOpenRouterCaptureWriter(origWriter, respBudget)
		c.Writer = capture

		roundStart := time.Now()
		outcome := adapter.runRound(c, sanitized.Body)
		roundDurMs := int(time.Since(roundStart).Milliseconds())

		c.Request = origReq
		c.Writer = origWriter

		obs := roundObs.Snapshot()
		capturedBytes := capture.body.Bytes()
		upBody, upTrunc := captureNonStreamUpstreamDebug(tracker, obs, capture.statusCode, capturedBytes)

		if capture.budgetErr != nil {
			writeOpenRouterBudgetError(c, adapter.errorWriter, capture.budgetErr)
			tracker.AddRound(0, obs, outcome, http.StatusBadGateway, service.OpenRouterRoundStatusUpstreamError, roundDurMs, upBody, upTrunc, capture.budgetErr.Error())
			tracker.SetTerminalBytes(http.StatusBadGateway, service.OpenRouterTerminalUpstreamError, capture.budgetErr.Error(), nil)
			return
		}
		if outcome.ForwardErr != nil && !capture.Written() {
			writeOpenRouterExecutionError(c, adapter.errorWriter, outcome.ForwardErr)
			st := statusFromOpenRouterExecErr(outcome.ForwardErr)
			term := classifyOpenRouterTerminal(st, outcome.ForwardErr, errors.Is(outcome.ForwardErr, context.Canceled), errors.Is(outcome.ForwardErr, service.ErrUpstreamStreamTruncated))
			tracker.AddRound(0, obs, outcome, st, service.OpenRouterRoundStatusUpstreamError, roundDurMs, upBody, upTrunc, outcome.ForwardErr.Error())
			tracker.SetTerminalBytes(st, term, outcome.ForwardErr.Error(), nil)
			return
		}
		if capture.statusCode != http.StatusOK || outcome.ForwardErr != nil {
			copyHeadersToWriter(origWriter.Header(), capture.headers)
			origWriter.WriteHeader(capture.statusCode)
			_, _ = origWriter.Write(capturedBytes)
			errMsg := ""
			if outcome.ForwardErr != nil {
				errMsg = outcome.ForwardErr.Error()
			}
			term := classifyOpenRouterTerminal(capture.statusCode, outcome.ForwardErr, false, false)
			tracker.AddRound(0, obs, outcome, capture.statusCode, service.OpenRouterRoundStatusUpstreamError, roundDurMs, upBody, upTrunc, errMsg)
			tracker.SetTerminalBytes(capture.statusCode, term, errMsg, capturedBytes)
			return
		}

		actualCost := decimal.Zero
		if outcome.Settlement != nil && outcome.Settlement.Applied && outcome.SettleErr == nil {
			actualCost = outcome.Settlement.ActualCostDecimal
		}
		transformed, err := openrouter.TransformChatCompletionResponse(capturedBytes, openrouter.ResponseTransformOptions{
			ExcludeReasoning: sanitized.ExcludeReasoning,
			IncludeUsage:     sanitized.IncludeUsage,
			ActualCost:       actualCost,
			ReserveBytes:     respBudget.Reserve,
			ReleaseBytes:     respBudget.Release,
		})
		if err != nil {
			if errors.Is(err, service.ErrBufferedResponseMemoryBudgetExhausted) || errors.Is(err, service.ErrBufferedResponseTooLarge) {
				writeOpenRouterBudgetError(c, adapter.errorWriter, err)
				st := statusFromOpenRouterExecErr(err)
				tracker.AddRound(0, obs, outcome, st, service.OpenRouterRoundStatusUpstreamError, roundDurMs, upBody, upTrunc, err.Error())
				tracker.SetTerminalBytes(st, service.OpenRouterTerminalUpstreamError, err.Error(), nil)
				return
			}
			// Fallback to raw response if upstream payload wasn't standard JSON
			copyHeadersToWriter(origWriter.Header(), capture.headers)
			origWriter.WriteHeader(capture.statusCode)
			_, _ = origWriter.Write(capturedBytes)
			tracker.AddRound(0, obs, outcome, capture.statusCode, service.OpenRouterRoundStatusCompleted, roundDurMs, upBody, upTrunc, "")
			tracker.SetTerminalBytes(capture.statusCode, service.OpenRouterTerminalCompleted, "", capturedBytes)
			return
		}
		copyHeadersToWriter(origWriter.Header(), capture.headers)
		origWriter.Header().Set("Content-Type", "application/json; charset=utf-8")
		origWriter.WriteHeader(http.StatusOK)
		_, _ = origWriter.Write(transformed)
		tracker.AddRound(0, obs, outcome, http.StatusOK, service.OpenRouterRoundStatusCompleted, roundDurMs, upBody, upTrunc, "")
		tracker.SetTerminalBytes(http.StatusOK, service.OpenRouterTerminalCompleted, "", transformed)
		return
	}

	// Branch C: Structured Output Multi-Round Engine (json_schema / json_object)
	currentBody := adapter.initialBody
	currentBodyRelease := adapter.initialBodyRelease
	if len(currentBody) == 0 {
		injectedBody, releaseInjected, memStatus, memErrType, memErrMsg := prepareOpenRouterStructuredRound0Body(c, adapter.cfg, sanitized)
		if memStatus != 0 {
			adapter.errorWriter(c, memStatus, memErrType, memErrMsg)
			return
		}
		currentBody = injectedBody
		currentBodyRelease = releaseInjected
	}
	defer func() {
		if currentBodyRelease != nil {
			currentBodyRelease()
		}
	}()

	maxRetries := adapter.apiKey.EffectiveOpenRouterSchemaMaxRetries()
	maxRounds := 1 + maxRetries

	baseCtx := service.WithOpenRouterCompat(parentCtx)
	execBudget := service.UpstreamExecutionBudgetFromContext(baseCtx)
	if execBudget == nil {
		maxAttempts := maxRounds * 2
		if maxAttempts < service.DefaultOpenRouterMaxUpstreamAttempts {
			maxAttempts = service.DefaultOpenRouterMaxUpstreamAttempts
		}
		execBudget = service.NewUpstreamExecutionBudget(
			maxAttempts,
			time.Now().Add(openRouterHardDeadline(adapter.cfg)),
			service.DefaultOpenRouterLateUsageDrainTimeout,
		)
		baseCtx = service.WithUpstreamExecutionBudget(baseCtx, execBudget)
	}

	usageAcc := &openrouter.UsageAccumulator{}
	var firstAccountID int64
	var lastValidBaseAST *openrouter.JSONValue
	var lastValidBaseASTRes *openRouterMemReservation
	releaseBaseAST := func() {
		lastValidBaseAST = nil
		if lastValidBaseASTRes != nil {
			lastValidBaseASTRes.Release()
			lastValidBaseASTRes = nil
		}
	}
	defer releaseBaseAST()
	var lastSettlement *service.UsageSettlementResult
	var lastValidationResult *openrouter.ValidationResult
	var lastFailureReason string
	currentRepairMode := openrouter.RepairModeFull
	var currentAllowedPaths []string

	origWriter := c.Writer
	origReq := c.Request

	var activeRespRelease func()
	releaseActiveResp := func() {
		if activeRespRelease != nil {
			activeRespRelease()
			activeRespRelease = nil
		}
	}
	defer releaseActiveResp()

	for round := 0; round < maxRounds; round++ {
		// 1. Execution budget & client cancellation check before any dispatch.
		if err := execBudget.CheckBeforeDispatch(baseCtx); err != nil {
			writeOpenRouterExecutionError(c, adapter.errorWriter, err)
			st := statusFromOpenRouterExecErr(err)
			tracker.SetTerminalBytes(st, classifyOpenRouterTerminal(st, err, errors.Is(err, context.Canceled), false), err.Error(), nil)
			return
		}

		// 2. Per-round security audit & cyber policy gate BEFORE billing reservation,
		// account selection, or upstream dispatch.
		if round > 0 && adapter.checkRoundSecurity != nil {
			if !adapter.checkRoundSecurity(c, currentBody) {
				tracker.SetTerminalBytes(http.StatusForbidden, service.OpenRouterTerminalUpstreamError, "Repair round blocked by security audit", nil)
				return
			}
		}

		// 3. Inter-round DB-authoritative billing check (never consumes RPM) & per-round inflight reservation.
		var roundInflightRelease func()
		if round == 0 {
			// Take ownership of the round-0 inflight reservation so it is released
			// immediately after round 0's synchronous settlement (before round 1 checks balance).
			roundInflightRelease = adapter.initialInflightRelease
		} else {
			if adapter.billingCacheService != nil {
				if err := adapter.billingCacheService.CheckInterRoundBillingEligibility(
					baseCtx,
					adapter.apiKey.User,
					adapter.apiKey,
					adapter.apiKey.Group,
					adapter.subscription,
					adapter.quotaPlatform,
					lastSettlement,
				); err != nil {
					status, code, message, retryAfter := billingErrorDetails(err)
					if retryAfter > 0 {
						c.Header("Retry-After", strconv.Itoa(retryAfter))
					}
					adapter.errorWriter(c, status, code, message)
					tracker.SetTerminalBytes(status, service.OpenRouterTerminalUpstreamError, message, nil)
					return
				}
			}
			if adapter.reserveInflight != nil {
				rel, err := adapter.reserveInflight(c, currentBody)
				if err != nil {
					status, code, message, retryAfter := billingErrorDetails(err)
					if retryAfter > 0 {
						c.Header("Retry-After", strconv.Itoa(retryAfter))
					}
					adapter.errorWriter(c, status, code, message)
					tracker.SetTerminalBytes(status, service.OpenRouterTerminalUpstreamError, message, nil)
					return
				}
				roundInflightRelease = rel
			}
		}

		// 4. Per-round memory scope, unique ClientRequestID, and preferred account locking.
		roundBudgetCtx, respBudget, releaseRespBudget := service.WithBufferedResponseBudget(baseCtx, service.DefaultOpenRouterMaxBufferedResponseBytes)
		activeRespRelease = releaseRespBudget
		roundObs := service.NewOpenRouterRoundObserver(tracker.debugLogging, tracker.debugScope, openrouter.DefaultDebugPayloadMaxBytes)
		roundCtx := context.WithValue(roundBudgetCtx, ctxkey.ClientRequestID, deriveRoundClientRequestID(baseCtx, round))
		roundCtx = withOpenRouterRequestUID(roundCtx, tracker.requestUID)
		roundCtx = service.WithOpenRouterRoundObserver(roundCtx, roundObs)
		if firstAccountID > 0 {
			roundCtx = service.WithRequestPreferredAccountID(roundCtx, firstAccountID)
		}

		capture := newOpenRouterCaptureWriter(origWriter, respBudget)
		c.Request = origReq.WithContext(roundCtx)
		c.Writer = capture

		roundStart := time.Now()
		outcome := adapter.runRound(c, currentBody)
		roundDurMs := int(time.Since(roundStart).Milliseconds())

		// Always restore gin context & release per-round inflight balance reservation
		// immediately after synchronous settlement completes (R1-3).
		c.Request = origReq
		c.Writer = origWriter
		if roundInflightRelease != nil {
			roundInflightRelease()
		}

		// Borrow capture.body.Bytes() directly without allocating a full duplicate copy;
		// keep respBudget held across classification, extraction, validation, transformation,
		// and writeout / next-round construction (R1-8).
		capturedStatus := capture.statusCode
		capturedHeaders := capture.headers
		capturedWritten := capture.Written()
		captureBudgetErr := capture.budgetErr
		capturedBytes := capture.body.Bytes()

		obs := roundObs.Snapshot()
		upBody, upTrunc := captureNonStreamUpstreamDebug(tracker, obs, capturedStatus, capturedBytes)
		roundRecIdx := tracker.AddRound(round, obs, outcome, capturedStatus, service.OpenRouterRoundStatusCompleted, roundDurMs, upBody, upTrunc, "")

		// 5. Record round settlement (authoritative 8-scale monetary single source).
		if outcome.Settlement != nil {
			s := *outcome.Settlement
			lastSettlement = &s
			if s.Applied && outcome.SettleErr == nil {
				usageAcc.AddActualCost(s.ActualCostDecimal)
			}
		}

		// Apply failure -> stop retrying immediately (ActualCost=0, never dispatch unpaid rounds).
		if outcome.SettleErr != nil {
			adapter.errorWriter(c, http.StatusServiceUnavailable, "server_error", "Billing settlement failed; aborting structured output retries")
			tracker.UpdateRoundValidation(roundRecIdx, service.OpenRouterRoundStatusUpstreamError, outcome.SettleErr.Error())
			tracker.SetTerminalBytes(http.StatusServiceUnavailable, service.OpenRouterTerminalUpstreamError, outcome.SettleErr.Error(), nil)
			return
		}

		if captureBudgetErr != nil {
			writeOpenRouterBudgetError(c, adapter.errorWriter, captureBudgetErr)
			st := statusFromOpenRouterExecErr(captureBudgetErr)
			tracker.UpdateRoundValidation(roundRecIdx, service.OpenRouterRoundStatusUpstreamError, captureBudgetErr.Error())
			tracker.SetTerminalBytes(st, service.OpenRouterTerminalUpstreamError, captureBudgetErr.Error(), nil)
			return
		}
		if outcome.ForwardErr != nil && !capturedWritten {
			writeOpenRouterExecutionError(c, adapter.errorWriter, outcome.ForwardErr)
			st := statusFromOpenRouterExecErr(outcome.ForwardErr)
			term := classifyOpenRouterTerminal(st, outcome.ForwardErr, errors.Is(outcome.ForwardErr, context.Canceled), errors.Is(outcome.ForwardErr, service.ErrUpstreamStreamTruncated))
			tracker.UpdateRoundValidation(roundRecIdx, service.OpenRouterRoundStatusUpstreamError, outcome.ForwardErr.Error())
			tracker.SetTerminalBytes(st, term, outcome.ForwardErr.Error(), nil)
			return
		}
		if outcome.ForwardErr != nil || capturedStatus != http.StatusOK || outcome.CyberBlocked {
			if errors.Is(outcome.ForwardErr, service.ErrBufferedResponseMemoryBudgetExhausted) ||
				errors.Is(outcome.ForwardErr, service.ErrBufferedResponseTooLarge) ||
				errors.Is(outcome.ForwardErr, service.ErrUpstreamHardDeadlineExceeded) ||
				errors.Is(outcome.ForwardErr, service.ErrUpstreamAttemptBudgetExceeded) ||
				errors.Is(outcome.ForwardErr, service.ErrUpstreamStreamTruncated) {
				writeOpenRouterExecutionError(c, adapter.errorWriter, outcome.ForwardErr)
				st := statusFromOpenRouterExecErr(outcome.ForwardErr)
				tracker.UpdateRoundValidation(roundRecIdx, service.OpenRouterRoundStatusUpstreamError, outcome.ForwardErr.Error())
				tracker.SetTerminalBytes(st, classifyOpenRouterTerminal(st, outcome.ForwardErr, false, errors.Is(outcome.ForwardErr, service.ErrUpstreamStreamTruncated)), outcome.ForwardErr.Error(), nil)
				return
			}
			copyHeadersToWriter(origWriter.Header(), capturedHeaders)
			origWriter.WriteHeader(capturedStatus)
			_, _ = origWriter.Write(capturedBytes)
			errMsg := ""
			if outcome.ForwardErr != nil {
				errMsg = outcome.ForwardErr.Error()
			}
			tracker.UpdateRoundValidation(roundRecIdx, service.OpenRouterRoundStatusUpstreamError, errMsg)
			tracker.SetTerminalBytes(capturedStatus, classifyOpenRouterTerminal(capturedStatus, outcome.ForwardErr, false, false), errMsg, capturedBytes)
			return
		}

		if firstAccountID == 0 && outcome.AccountID > 0 {
			firstAccountID = outcome.AccountID
		}

		// 6. Classify response BEFORE any JSON extraction (OR-15 / R1-7).
		classifyWork := int64(len(capturedBytes))
		if classifyWork > 0 {
			if err := respBudget.Reserve(classifyWork); err != nil {
				writeOpenRouterBudgetError(c, adapter.errorWriter, err)
				st := statusFromOpenRouterExecErr(err)
				tracker.SetTerminalBytes(st, service.OpenRouterTerminalUpstreamError, err.Error(), nil)
				return
			}
		}
		parsed, parseErr := openrouter.ClassifyChatCompletionResponse(capturedBytes)
		if classifyWork > 0 {
			respBudget.Release(classifyWork)
		}
		if parseErr != nil {
			adapter.errorWriter(c, http.StatusBadGateway, "upstream_error", "Upstream returned malformed chat completion response")
			tracker.UpdateRoundValidation(roundRecIdx, service.OpenRouterRoundStatusUpstreamError, parseErr.Error())
			tracker.SetTerminalBytes(http.StatusBadGateway, service.OpenRouterTerminalUpstreamError, parseErr.Error(), nil)
			return
		}
		if parsed.Usage != nil {
			usageAcc.AddRawUsage(parsed.Usage)
		}

		// Non-retryable safety terminal states (upstream native safety reason / refusal / content_filter)
		// and tool_calls passthrough (only when request actually declared tools and response has valid tool_calls).
		isSafetyTerminal := outcome.UpstreamSafetyReason != "" ||
			parsed.Classification == openrouter.ClassRefusal ||
			parsed.Classification == openrouter.ClassContentFilter
		isValidToolPassthrough := sanitized.HasTools &&
			parsed.Classification == openrouter.ClassToolCalls &&
			parsed.HasToolCalls
		if isSafetyTerminal || isValidToolPassthrough {
			transformed, err := openrouter.TransformChatCompletionResponse(capturedBytes, openrouter.ResponseTransformOptions{
				ExcludeReasoning: sanitized.ExcludeReasoning,
				IncludeUsage:     sanitized.IncludeUsage,
				AggregatedUsage:  usageAcc,
				ReserveBytes:     respBudget.Reserve,
				ReleaseBytes:     respBudget.Release,
			})
			if err != nil {
				if errors.Is(err, service.ErrBufferedResponseMemoryBudgetExhausted) || errors.Is(err, service.ErrBufferedResponseTooLarge) {
					writeOpenRouterBudgetError(c, adapter.errorWriter, err)
					st := statusFromOpenRouterExecErr(err)
					tracker.SetTerminalBytes(st, service.OpenRouterTerminalUpstreamError, err.Error(), nil)
					return
				}
				transformed = capturedBytes
			}
			copyHeadersToWriter(origWriter.Header(), capturedHeaders)
			origWriter.Header().Set("Content-Type", "application/json; charset=utf-8")
			origWriter.WriteHeader(http.StatusOK)
			_, _ = origWriter.Write(transformed)
			tracker.SetTerminalBytes(http.StatusOK, service.OpenRouterTerminalCompleted, "", transformed)
			return
		}

		// 7. Reserve extraction/AST working memory BEFORE parsing, then extract losslessly,
		// apply scoped RFC 7396 merge if in patch mode, and validate (R2-5).
		extractWork := int64(len(parsed.Content))*2 + 512
		if err := respBudget.Reserve(extractWork); err != nil {
			writeOpenRouterBudgetError(c, adapter.errorWriter, err)
			st := statusFromOpenRouterExecErr(err)
			tracker.SetTerminalBytes(st, service.OpenRouterTerminalUpstreamError, err.Error(), nil)
			return
		}
		candidateAST, canonBytes, extractErr := openrouter.ExtractJSON(parsed.Content, openrouter.ParseOptions{})
		if extractErr != nil {
			respBudget.Release(extractWork)
			lastFailureReason = "JSON extraction failed: " + extractErr.Error()
			lastValidationResult = nil
			releaseBaseAST()
			currentRepairMode = openrouter.RepairModeFull
			currentAllowedPaths = nil
			tracker.UpdateRoundValidation(roundRecIdx, service.OpenRouterRoundStatusValidationFailed, lastFailureReason)
		} else {
			astAndCanonBytes := candidateAST.EstimatedMemoryBytes() + int64(len(canonBytes))
			if astAndCanonBytes < extractWork {
				respBudget.Release(extractWork - astAndCanonBytes)
			} else if astAndCanonBytes > extractWork {
				if err := respBudget.Reserve(astAndCanonBytes - extractWork); err != nil {
					writeOpenRouterBudgetError(c, adapter.errorWriter, err)
					st := statusFromOpenRouterExecErr(err)
					tracker.SetTerminalBytes(st, service.OpenRouterTerminalUpstreamError, err.Error(), nil)
					return
				}
			}
			mergeFailed := false
			if round > 0 && currentRepairMode == openrouter.RepairModePatch && lastValidBaseAST != nil {
				mergeWork := lastValidBaseAST.EstimatedMemoryBytes() + candidateAST.EstimatedMemoryBytes() + 512
				if err := respBudget.Reserve(mergeWork); err != nil {
					writeOpenRouterBudgetError(c, adapter.errorWriter, err)
					st := statusFromOpenRouterExecErr(err)
					tracker.SetTerminalBytes(st, service.OpenRouterTerminalUpstreamError, err.Error(), nil)
					return
				}
				mergedAST, mergeErr := openrouter.ApplyScopedMergePatch(lastValidBaseAST, candidateAST, currentAllowedPaths)
				if mergeErr != nil {
					respBudget.Release(mergeWork)
					mergeFailed = true
					lastFailureReason = "Incremental patch rejected: " + mergeErr.Error()
					lastValidationResult = nil
					releaseBaseAST()
					currentRepairMode = openrouter.RepairModeFull
					currentAllowedPaths = nil
					tracker.UpdateRoundValidation(roundRecIdx, service.OpenRouterRoundStatusValidationFailed, lastFailureReason)
				} else {
					candidateAST = mergedAST
					canonBytes, _ = candidateAST.MarshalBytes()
					mergedBytes := candidateAST.EstimatedMemoryBytes() + int64(len(canonBytes))
					if mergedBytes < mergeWork {
						respBudget.Release(mergeWork - mergedBytes)
					} else if mergedBytes > mergeWork {
						if err := respBudget.Reserve(mergedBytes - mergeWork); err != nil {
							writeOpenRouterBudgetError(c, adapter.errorWriter, err)
							st := statusFromOpenRouterExecErr(err)
							tracker.SetTerminalBytes(st, service.OpenRouterTerminalUpstreamError, err.Error(), nil)
							return
						}
					}
				}
			}

			if !mergeFailed {
				valRes := sanitized.ResponseFormat.Validate(candidateAST)
				if valRes.Valid {
					transformed, err := openrouter.TransformChatCompletionResponse(capturedBytes, openrouter.ResponseTransformOptions{
						ExcludeReasoning: sanitized.ExcludeReasoning,
						IncludeUsage:     sanitized.IncludeUsage,
						CanonicalContent: canonBytes,
						AggregatedUsage:  usageAcc,
						ReserveBytes:     respBudget.Reserve,
						ReleaseBytes:     respBudget.Release,
					})
					if err != nil {
						if errors.Is(err, service.ErrBufferedResponseMemoryBudgetExhausted) || errors.Is(err, service.ErrBufferedResponseTooLarge) {
							writeOpenRouterBudgetError(c, adapter.errorWriter, err)
							st := statusFromOpenRouterExecErr(err)
							tracker.SetTerminalBytes(st, service.OpenRouterTerminalUpstreamError, err.Error(), nil)
							return
						}
						adapter.errorWriter(c, http.StatusInternalServerError, "server_error", "Failed to serialize validated response")
						tracker.SetTerminalBytes(http.StatusInternalServerError, service.OpenRouterTerminalUpstreamError, err.Error(), nil)
						return
					}
					copyHeadersToWriter(origWriter.Header(), capturedHeaders)
					origWriter.Header().Set("Content-Type", "application/json; charset=utf-8")
					origWriter.WriteHeader(http.StatusOK)
					_, _ = origWriter.Write(transformed)
					tracker.UpdateRoundValidation(roundRecIdx, service.OpenRouterRoundStatusCompleted, "")
					tracker.SetTerminalBytes(http.StatusOK, service.OpenRouterTerminalCompleted, "", transformed)
					return
				}

				lastValidationResult = valRes
				lastFailureReason = "Response JSON did not conform to schema"
				tracker.UpdateRoundValidation(roundRecIdx, service.OpenRouterRoundStatusValidationFailed, formatRoundValidationSummary(lastFailureReason, valRes))
				if canPatch, allowed := valRes.CanUseIncrementalPatch(candidateAST, sanitized.ResponseFormat.RootType == "object"); canPatch {
					// Hold an independent budget reservation on baseCtx for the cross-round
					// retained AST so it stays accounted for after releaseActiveResp() frees
					// this round's response buffer (R2-5).
					astBytes := candidateAST.EstimatedMemoryBytes()
					astRes, astStatus, astErrType, astMemErr := reserveOpenRouterBodyUpperBound(baseCtx, adapter.cfg, astBytes, astBytes)
					if astMemErr != nil {
						if astStatus == http.StatusServiceUnavailable {
							c.Header("Retry-After", "1")
							adapter.errorWriter(c, astStatus, astErrType, "Server memory budget temporarily exhausted, please retry shortly")
							tracker.SetTerminalBytes(astStatus, service.OpenRouterTerminalUpstreamError, astMemErr.Error(), nil)
							return
						}
						// Oversized AST for cross-round retention -> drop base AST and fall back to full repair.
						releaseBaseAST()
						currentRepairMode = openrouter.RepairModeFull
						currentAllowedPaths = nil
					} else {
						releaseBaseAST()
						lastValidBaseAST = candidateAST
						lastValidBaseASTRes = astRes
						currentRepairMode = openrouter.RepairModePatch
						currentAllowedPaths = allowed
					}
				} else {
					releaseBaseAST()
					currentRepairMode = openrouter.RepairModeFull
					currentAllowedPaths = nil
				}
			}
		}

		// 8. Retries exhausted -> return explicit HTTP 422 with concrete validation details.
		if round == maxRounds-1 {
			errPayload := gin.H{
				"type":             "schema_validation_error",
				"message":          fmt.Sprintf("Structured output failed schema validation after %d round(s): %s", maxRounds, lastFailureReason),
				"rounds_attempted": maxRounds,
				"failure_reason":   lastFailureReason,
			}
			if lastValidationResult != nil && len(lastValidationResult.Errors) > 0 {
				errPayload["validation_errors"] = lastValidationResult.Errors
			}
			envelope := gin.H{"error": errPayload}
			raw422, mErr := json.Marshal(envelope)
			if mErr == nil {
				c.Data(http.StatusUnprocessableEntity, "application/json; charset=utf-8", raw422)
			} else {
				c.JSON(http.StatusUnprocessableEntity, envelope)
			}
			tracker.SetTerminalBytes(http.StatusUnprocessableEntity, service.OpenRouterTerminalSchemaExhausted, formatRoundValidationSummary(lastFailureReason, lastValidationResult), raw422)
			return
		}

		// 9. Reserve conservative upper bound BEFORE allocating append-only repair body (R1-8).
		transcriptBound := int64(len(parsed.Content))
		if transcriptBound > openrouter.MaxRepairTranscriptBytes {
			transcriptBound = openrouter.MaxRepairTranscriptBytes
		}
		minNextBytes := int64(len(currentBody)) + transcriptBound + 256
		upperNextBytes := int64(len(currentBody)) + transcriptBound*2 + int64(openrouter.MaxRepairErrorSummaryBytes)*2 + 1024
		nextRes, nextStatus, nextErrType, nextMemErr := reserveOpenRouterBodyUpperBound(baseCtx, adapter.cfg, minNextBytes, upperNextBytes)
		if nextMemErr != nil {
			if nextStatus == http.StatusServiceUnavailable {
				c.Header("Retry-After", "1")
				adapter.errorWriter(c, nextStatus, nextErrType, "Server memory budget temporarily exhausted, please retry shortly")
				tracker.SetTerminalBytes(nextStatus, service.OpenRouterTerminalUpstreamError, nextMemErr.Error(), nil)
				return
			}
			adapter.errorWriter(c, nextStatus, nextErrType, nextMemErr.Error())
			tracker.SetTerminalBytes(nextStatus, service.OpenRouterTerminalUpstreamError, nextMemErr.Error(), nil)
			return
		}

		nextBody, appendErr := openrouter.AppendRepairTurn(
			currentBody,
			parsed.Content,
			lastFailureReason,
			lastValidationResult,
			currentRepairMode,
			currentAllowedPaths,
		)
		if appendErr != nil {
			nextRes.Release()
			adapter.errorWriter(c, http.StatusInternalServerError, "server_error", "Failed to build structured output repair prompt")
			tracker.SetTerminalBytes(http.StatusInternalServerError, service.OpenRouterTerminalUpstreamError, appendErr.Error(), nil)
			return
		}
		if rStatus, rErrType, rErr := nextRes.Reconcile(int64(len(nextBody))); rErr != nil {
			if rStatus == http.StatusServiceUnavailable {
				c.Header("Retry-After", "1")
				adapter.errorWriter(c, rStatus, rErrType, "Server memory budget temporarily exhausted, please retry shortly")
				tracker.SetTerminalBytes(rStatus, service.OpenRouterTerminalUpstreamError, rErr.Error(), nil)
				return
			}
			adapter.errorWriter(c, rStatus, rErrType, rErr.Error())
			tracker.SetTerminalBytes(rStatus, service.OpenRouterTerminalUpstreamError, rErr.Error(), nil)
			return
		}

		// Release previous round's response buffer and request body only after nextBody is ready.
		releaseActiveResp()
		if currentBodyRelease != nil {
			currentBodyRelease()
		}
		currentBody = nextBody
		currentBodyRelease = nextRes.Release
	}
}

func captureNonStreamUpstreamDebug(tracker *openRouterRequestTracker, obs service.OpenRouterRoundObservation, statusCode int, capturedBytes []byte) (string, bool) {
	if tracker == nil || !tracker.debugLogging {
		return "", false
	}
	if statusCode >= 400 && obs.UpstreamErrorBody != "" {
		return obs.UpstreamErrorBody, obs.UpstreamErrorTruncated
	}
	if len(capturedBytes) == 0 {
		return "", false
	}
	return openrouter.CapturePayloadWithBudget(tracker.debugScope, capturedBytes, openrouter.DefaultDebugPayloadMaxBytes)
}

func statusFromOpenRouterExecErr(err error) int {
	switch {
	case errors.Is(err, service.ErrBufferedResponseMemoryBudgetExhausted):
		return http.StatusServiceUnavailable
	case errors.Is(err, service.ErrUpstreamHardDeadlineExceeded), errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout
	case errors.Is(err, context.Canceled):
		return 499
	default:
		return http.StatusBadGateway
	}
}

func formatRoundValidationSummary(reason string, res *openrouter.ValidationResult) string {
	if res == nil || len(res.Errors) == 0 {
		return reason
	}
	parts := make([]string, 0, min(len(res.Errors), 3))
	for i := 0; i < len(res.Errors) && i < 3; i++ {
		e := res.Errors[i]
		if e.InstancePath != "" {
			parts = append(parts, fmt.Sprintf("%s: %s", e.InstancePath, e.Message))
		} else {
			parts = append(parts, e.Message)
		}
	}
	return fmt.Sprintf("%s (%s)", reason, strings.Join(parts, "; "))
}

func writeOpenRouterBudgetError(c *gin.Context, errorWriter func(*gin.Context, int, string, string), err error) {
	if errors.Is(err, service.ErrBufferedResponseMemoryBudgetExhausted) {
		c.Header("Retry-After", "1")
		errorWriter(c, http.StatusServiceUnavailable, "server_error", "Server response memory budget temporarily exhausted, please retry shortly")
		return
	}
	if errors.Is(err, service.ErrBufferedResponseTooLarge) {
		errorWriter(c, http.StatusBadGateway, "upstream_error", "Upstream response exceeded maximum buffered size")
		return
	}
	errorWriter(c, http.StatusBadGateway, "upstream_error", err.Error())
}

func writeOpenRouterExecutionError(c *gin.Context, errorWriter func(*gin.Context, int, string, string), err error) {
	switch {
	case errors.Is(err, service.ErrBufferedResponseMemoryBudgetExhausted):
		c.Header("Retry-After", "1")
		errorWriter(c, http.StatusServiceUnavailable, "server_error", "Server response memory budget temporarily exhausted, please retry shortly")
	case errors.Is(err, service.ErrBufferedResponseTooLarge):
		errorWriter(c, http.StatusBadGateway, "upstream_error", "Upstream response exceeded maximum buffered size")
	case errors.Is(err, service.ErrUpstreamHardDeadlineExceeded):
		errorWriter(c, http.StatusGatewayTimeout, "timeout_error", "Structured output execution deadline exceeded")
	case errors.Is(err, context.DeadlineExceeded):
		errorWriter(c, http.StatusGatewayTimeout, "timeout_error", "Upstream request deadline exceeded")
	case errors.Is(err, service.ErrUpstreamAttemptBudgetExceeded):
		errorWriter(c, http.StatusBadGateway, "upstream_error", "Upstream execution attempt budget exceeded")
	case errors.Is(err, service.ErrUpstreamStreamTruncated):
		errorWriter(c, http.StatusBadGateway, "upstream_error", "Upstream stream ended before completion")
	case errors.Is(err, context.Canceled):
		errorWriter(c, 499, "client_canceled", "Request canceled by client")
	default:
		errorWriter(c, http.StatusBadGateway, "upstream_error", err.Error())
	}
}

// ============================================================================
// GatewayHandler (Anthropic / Gemini / Antigravity) OpenRouter Entry
// ============================================================================

func (h *GatewayHandler) handleOpenRouterChatCompletions(
	c *gin.Context,
	apiKey *service.APIKey,
	subject middleware2.AuthSubject,
	reqLog *zap.Logger,
	requestStart time.Time,
	rawBody []byte,
) {
	sanitized, releaseSanitized, status, errType, errMsg := prepareOpenRouterChatRequest(c, h.cfg, rawBody)
	if status != 0 {
		h.chatCompletionsErrorResponse(c, status, errType, errMsg)
		return
	}
	defer releaseSanitized()

	body := sanitized.Body
	if strings.TrimSpace(sanitized.Model) == "" {
		h.chatCompletionsErrorResponse(c, http.StatusBadRequest, "invalid_request_error", "model is required")
		return
	}
	reqModel := sanitized.Model
	reqStream := sanitized.Stream

	bindRequestedReasoningEffort(c, body, reqModel)
	ensureCompositeTargetPlatform(c, apiKey, reqModel)
	if !compositeTargetPlatformResolved(c, apiKey, reqModel) {
		h.chatCompletionsErrorResponse(c, http.StatusBadRequest, "invalid_request_error", "Model is not supported by composite groups")
		return
	}
	if rejectSystemOneOnlyPlatform(c, apiKey, h.chatCompletionsErrorResponse) {
		return
	}
	if cappedBody, changed, err := applyOpenAIReasoningEffortPolicyForRequest(c, apiKey, body); err != nil {
		respondOpenAIReasoningEffortPolicyError(c, err, h.chatCompletionsErrorResponse)
		return
	} else if changed {
		sanitized.Body = cappedBody
		body = cappedBody
	}
	if service.IsGPTImageGenerationModel(reqModel) {
		h.chatCompletionsErrorResponse(c, http.StatusBadRequest, "invalid_request_error", "This model is not supported on the Chat Completions endpoint")
		return
	}

	reqLog = reqLog.With(zap.String("model", reqModel), zap.Bool("stream", reqStream), zap.Bool("openrouter_compat", true))
	setOpsRequestContext(c, reqModel, reqStream)
	setOpsEndpointContext(c, "", int16(service.RequestTypeFromLegacy(reqStream, false)))
	pricingCtx, pricingAt := service.WithGatewayTokenRequestPricing(c.Request.Context())
	c.Request = c.Request.WithContext(pricingCtx)

	channelMapping, _ := h.gatewayService.ResolveChannelMappingAndRestrict(c.Request.Context(), apiKey.GroupID, reqModel)
	if apiKey.Group != nil && apiKey.Group.ClaudeCodeOnly && apiKey.Group.FallbackGroupID == nil {
		h.chatCompletionsErrorResponse(c, http.StatusForbidden, "permission_error",
			"This group is restricted to Claude Code clients (/v1/messages only)")
		return
	}
	if geminiImageGenerationRejected(c, apiKey, nil, reqModel, channelMapping.MappedModel) {
		h.chatCompletionsErrorResponse(c, http.StatusBadRequest, "invalid_request_error", service.ImageGenerationPermissionMessage())
		return
	}

	// Prepare structured round-0 body BEFORE round-0 security audit & billing estimation so
	// round-0 audits the exact final outbound payload (including injected schema instructions)
	// and sanitized.Body memory can be released immediately.
	round0Body := body
	var round0BodyRelease func()
	if sanitized.ResponseFormat != nil {
		injectedBody, relInjected, memStatus, memErrType, memErrMsg := prepareOpenRouterStructuredRound0Body(c, h.cfg, sanitized)
		if memStatus != 0 {
			h.chatCompletionsErrorResponse(c, memStatus, memErrType, memErrMsg)
			return
		}
		round0Body = injectedBody
		round0BodyRelease = relInjected
		defer round0BodyRelease()
		releaseSanitized()
	}

	// Initial security audit gate (round 0, auditing final outbound payload).
	if decision := h.checkSecurityAudit(c, reqLog, apiKey, subject, service.ContentModerationProtocolOpenAIChat, reqModel, round0Body); decision != nil && !decision.AllowNextStage {
		h.openAISecurityAuditError(c, decision)
		return
	}

	if h.errorPassthroughService != nil {
		service.BindErrorPassthroughService(c, h.errorPassthroughService)
	}

	subscription, _ := middleware2.GetSubscriptionFromContext(c)
	service.SetOpsLatencyMs(c, service.OpsAuthLatencyMsKey, time.Since(requestStart).Milliseconds())

	streamStarted := false
	userReleaseFunc, err := h.concurrencyHelper.AcquireUserSlotWithWait(c, subject.UserID, subject.Concurrency, reqStream, &streamStarted)
	if err != nil {
		reqLog.Warn("gateway.cc.openrouter.user_slot_acquire_failed", zap.Error(err))
		h.handleConcurrencyError(c, err, "user", streamStarted)
		return
	}
	userReleaseFunc = wrapReleaseOnDone(c.Request.Context(), userReleaseFunc)
	if userReleaseFunc != nil {
		defer userReleaseFunc()
	}

	quotaPlatform := service.QuotaPlatform(c.Request.Context(), apiKey)
	if err := h.billingCacheService.CheckBillingEligibility(c.Request.Context(), apiKey.User, apiKey, apiKey.Group, subscription, quotaPlatform); err != nil {
		reqLog.Info("gateway.cc.openrouter.billing_check_failed", zap.Error(err))
		status, code, message, retryAfter := billingErrorDetails(err)
		if retryAfter > 0 {
			c.Header("Retry-After", strconv.Itoa(retryAfter))
		}
		h.chatCompletionsErrorResponse(c, status, code, message)
		return
	}

	inflightRelease, err := reserveInflightBalance(c, h.billingCacheService, h.gatewayService, apiKey, subscription, tokenInflightEstimate(reqModel, round0Body))
	if err != nil {
		reqLog.Info("gateway.cc.openrouter.inflight_reservation_rejected", zap.Error(err))
		status, code, message, retryAfter := billingErrorDetails(err)
		if retryAfter > 0 {
			c.Header("Retry-After", strconv.Itoa(retryAfter))
		}
		h.chatCompletionsErrorResponse(c, status, code, message)
		return
	}
	var inflightOnce sync.Once
	releaseInitialInflight := func() {
		inflightOnce.Do(func() {
			if inflightRelease != nil {
				inflightRelease()
			}
		})
	}
	defer releaseInitialInflight()

	// Freeze stable sessionHash across all rounds so Prompt Cache / stickiness stays stable.
	bodyRef := service.NewRequestBodyRef(round0Body)
	parsedReq, _ := service.ParseGatewayRequestValidated(bodyRef, "chat_completions")
	if parsedReq == nil {
		parsedReq = &service.ParsedRequest{Model: reqModel, Stream: reqStream, Body: bodyRef}
	}
	parsedReq.SessionContext = &service.SessionContext{
		ClientIP:  ip.GetClientIP(c),
		UserAgent: c.GetHeader("User-Agent"),
		APIKeyID:  apiKey.ID,
	}
	sessionHash := h.gatewayService.GenerateSessionHash(parsedReq)
	groupPlatform := effectiveAPIKeyPlatform(c, apiKey)
	selectionSessionHash := sessionHash
	if groupPlatform == service.PlatformGemini && selectionSessionHash != "" {
		selectionSessionHash = "gemini:" + selectionSessionHash
	}
	previousSessionAccountID, _ := h.gatewayService.GetCachedSessionAccountID(c.Request.Context(), apiKey.GroupID, selectionSessionHash)

	runOpenRouterChatCompletions(c, sanitized, openRouterPlatformAdapter{
		cfg:                      h.cfg,
		billingCacheService:      h.billingCacheService,
		openRouterRequestService: h.openRouterRequestService,
		apiKey:                   apiKey,
		subject:                  subject,
		subscription:             subscription,
		quotaPlatform:            quotaPlatform,
		reqModel:                 reqModel,
		rawRequestBody:           rawBody,
		requestStart:             requestStart,
		submitMandatoryTask:      h.submitMandatoryUsageRecordTask,
		errorWriter:              h.chatCompletionsErrorResponse,
		initialBody:              round0Body,
		initialBodyRelease:       round0BodyRelease,
		initialInflightRelease:   releaseInitialInflight,
		checkRoundSecurity: func(c *gin.Context, roundBody []byte) bool {
			// Use non-cached stage "openrouter_repair" so every repair round receives an
			// independent audit decision on its final serialized payload (R1-2).
			if decision := h.checkSecurityAuditStage(c, reqLog, apiKey, subject, service.ContentModerationProtocolOpenAIChat, reqModel, roundBody, "openrouter_repair"); decision != nil && !decision.AllowNextStage {
				h.openAISecurityAuditError(c, decision)
				return false
			}
			return true
		},
		reserveInflight: func(c *gin.Context, roundBody []byte) (func(), error) {
			return reserveInflightBalance(c, h.billingCacheService, h.gatewayService, apiKey, subscription, tokenInflightEstimate(reqModel, roundBody))
		},
		runRound: func(c *gin.Context, roundBody []byte) openRouterRoundOutcome {
			return h.runOpenRouterGatewayRound(
				c, apiKey, subject, subscription, reqLog, reqModel, reqStream,
				groupPlatform, selectionSessionHash, previousSessionAccountID,
				pricingAt, quotaPlatform, channelMapping, roundBody,
			)
		},
	})
}

func (h *GatewayHandler) runOpenRouterGatewayRound(
	c *gin.Context,
	apiKey *service.APIKey,
	subject middleware2.AuthSubject,
	subscription *service.UserSubscription,
	reqLog *zap.Logger,
	reqModel string,
	reqStream bool,
	groupPlatform string,
	selectionSessionHash string,
	previousSessionAccountID int64,
	pricingAt time.Time,
	quotaPlatform string,
	channelMapping service.ChannelMappingResult,
	roundBody []byte,
) openRouterRoundOutcome {
	streamStarted := false
	fs := NewFailoverState(h.maxAccountSwitches, false)
	if groupPlatform == service.PlatformGemini {
		fs = NewFailoverState(h.maxAccountSwitchesGemini, false)
	}

	roundBodyRef := service.NewRequestBodyRef(roundBody)
	roundParsedReq, _ := service.ParseGatewayRequestValidated(roundBodyRef, "chat_completions")
	if roundParsedReq == nil {
		roundParsedReq = &service.ParsedRequest{Model: reqModel, Stream: reqStream, Body: roundBodyRef}
	}
	roundParsedReq.SessionContext = &service.SessionContext{
		ClientIP:  ip.GetClientIP(c),
		UserAgent: c.GetHeader("User-Agent"),
		APIKeyID:  apiKey.ID,
	}

	orReqUID := openRouterRequestUIDFromContext(c.Request.Context())
	var lastAttemptAccount *service.Account

	for {
		if failoverClientGone(c) {
			return openRouterRoundOutcome{ForwardErr: context.Canceled}
		}
		selection, err := h.gatewayService.SelectAccountWithLoadAwareness(c.Request.Context(), apiKey.GroupID, selectionSessionHash, reqModel, fs.FailedAccountIDs, "", int64(0))
		if err != nil {
			if failoverClientGone(c) {
				return openRouterRoundOutcome{ForwardErr: context.Canceled}
			}
			if len(fs.FailedAccountIDs) == 0 {
				cls := classifyNoAccountErrorFromGin(c, h.gatewayService, apiKey, reqModel, reqModel, groupPlatform)
				cls = classifySelectionFailureError(err, cls)
				if !cls.ModelNotFound {
					markOpsRoutingCapacityLimitedIfNoAvailable(c, err)
				}
				message := cls.Message
				if !cls.ModelNotFound {
					message = "No available accounts: " + err.Error()
				}
				h.chatCompletionsErrorResponse(c, cls.Status, cls.ErrType, message)
				return openRouterRoundOutcome{ForwardErr: err}
			}
			action := fs.HandleSelectionExhausted(c.Request.Context())
			switch action {
			case FailoverContinue:
				continue
			case FailoverCanceled:
				failoverClientGone(c)
				return openRouterRoundOutcome{ForwardErr: context.Canceled}
			default:
				if fs.LastFailoverErr != nil {
					h.handleCCFailoverExhausted(c, fs.LastFailoverErr, streamStarted)
				} else {
					h.chatCompletionsErrorResponse(c, http.StatusBadGateway, "server_error", "All available accounts exhausted")
				}
				out := openRouterRoundOutcome{ForwardErr: err}
				if lastAttemptAccount != nil {
					out.AccountID = lastAttemptAccount.ID
					out.AccountName = lastAttemptAccount.Name
					out.Platform = lastAttemptAccount.Platform
				}
				return out
			}
		}
		account := selection.Account
		lastAttemptAccount = account
		setOpsSelectedAccount(c, account.ID, account.Platform)
		service.SetGatewayAccountNotice(c, service.GatewayAccountNoticeOpenAIChat, previousSessionAccountID, account, service.ModelRoutingNoticeModeDisabled)

		accountReleaseFunc := selection.ReleaseFunc
		if !selection.Acquired {
			if selection.WaitPlan == nil {
				markOpsRoutingCapacityLimited(c)
				h.chatCompletionsErrorResponse(c, http.StatusServiceUnavailable, "api_error", "No available accounts")
				return openRouterRoundOutcome{ForwardErr: service.ErrNoAvailableAccounts}
			}
			accountReleaseFunc, err = h.concurrencyHelper.AcquireAccountSlotWithWaitTimeout(
				c, account.ID, selection.WaitPlan.MaxConcurrency, selection.WaitPlan.Timeout, reqStream, &streamStarted,
			)
			if err != nil {
				h.handleConcurrencyError(c, err, "account", streamStarted)
				return openRouterRoundOutcome{ForwardErr: err}
			}
		}
		admissionCtx := service.ContextWithSelectionProfitGate(c.Request.Context(), selection)
		latest, vetoed, _ := h.gatewayService.GatewayProfitControlVetoLatest(admissionCtx, account)
		if vetoed {
			if accountReleaseFunc != nil {
				accountReleaseFunc()
			}
			if fs.RecordProfitVeto(account.ID) == FailoverExhausted {
				h.chatCompletionsErrorResponse(c, http.StatusServiceUnavailable, "api_error", profitVetoExhaustedMessage)
				return openRouterRoundOutcome{ForwardErr: errors.New(profitVetoExhaustedMessage)}
			}
			continue
		}
		account = latest
		selection.Account = latest
		if selection.ProfitGateActive() {
			_ = h.gatewayService.BindStickySessionAfterProfitAdmission(admissionCtx, apiKey.GroupID, selectionSessionHash, account.ID)
		}
		accountReleaseFunc = wrapReleaseOnDone(c.Request.Context(), accountReleaseFunc)

		if groupPlatform == service.PlatformGemini && account.Platform != service.PlatformGemini {
			if accountReleaseFunc != nil {
				accountReleaseFunc()
			}
			fs.FailedAccountIDs[account.ID] = struct{}{}
			continue
		}

		writerSizeBeforeForward := c.Writer.Size()
		forwardBody := roundBody
		if channelMapping.Mapped {
			forwardBody = h.gatewayService.ReplaceModelInBody(roundBody, channelMapping.MappedModel)
		}

		var result *service.ForwardResult
		setActualUpstreamEndpoint(c, "")
		if account.Platform == service.PlatformGemini {
			if h.geminiCompatService == nil {
				if accountReleaseFunc != nil {
					accountReleaseFunc()
				}
				h.chatCompletionsErrorResponse(c, http.StatusBadGateway, "upstream_error", "Gemini compatibility service is not configured")
				return openRouterRoundOutcome{ForwardErr: errors.New("gemini compatibility service not configured")}
			}
			result, err = h.geminiCompatService.ForwardAsChatCompletions(c.Request.Context(), c, account, forwardBody)
		} else if shouldUseAntigravityCompat(account) {
			if h.antigravityGatewayService == nil {
				if accountReleaseFunc != nil {
					accountReleaseFunc()
				}
				h.chatCompletionsErrorResponse(c, http.StatusBadGateway, "upstream_error", "Antigravity compatibility service is not configured")
				return openRouterRoundOutcome{ForwardErr: errors.New("antigravity compatibility service not configured")}
			}
			setActualUpstreamEndpoint(c, EndpointAntigravityGenerateContent)
			result, err = h.antigravityGatewayService.ForwardAsChatCompletions(c.Request.Context(), c, account, forwardBody, roundParsedReq)
		} else {
			result, err = h.gatewayService.ForwardAsChatCompletions(c.Request.Context(), c, account, forwardBody, roundParsedReq)
		}

		if accountReleaseFunc != nil {
			accountReleaseFunc()
		}

		settleSync := func(res *service.ForwardResult) (*service.UsageSettlementResult, error) {
			if res == nil {
				return nil, nil
			}
			stampForwardRequestedReasoningEffort(res, service.RequestedReasoningEffortFromContext(c.Request.Context()))
			settleCtx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), openRouterSyncSettlementTimeout)
			defer cancel()
			settled, sErr := h.gatewayService.RecordUsageWithSettlement(settleCtx, &service.RecordUsageInput{
				Result:              res,
				QuotaPlatform:       quotaPlatform,
				OpenRouterRequestID: orReqUID,
				APIKey:              apiKey,
				User:                apiKey.User,
				Account:             account,
				Subscription:        subscription,
				PricingAt:           pricingAt,
				InboundEndpoint:     GetInboundEndpoint(c),
				UpstreamEndpoint:    GetUpstreamEndpoint(c, account.Platform),
				UserAgent:           c.GetHeader("User-Agent"),
				IPAddress:           ip.GetClientIP(c),
				RequestPayloadHash:  service.HashUsageRequestPayload(roundBody),
				APIKeyService:       h.apiKeyService,
				SessionID:           service.ExtractClientSessionID(c),
				ChannelUsageFields:  clientRequestedUsageFields(c, channelMapping, reqModel, res.UpstreamModel),
			})
			if sErr != nil {
				reqLog.Error("gateway.cc.openrouter.settlement_failed", zap.Int64("account_id", account.ID), zap.Error(sErr))
			} else if settled.UsageLogErr != nil {
				reqLog.Warn("gateway.cc.openrouter.usage_log_failed_after_settlement", zap.Int64("account_id", account.ID), zap.Error(settled.UsageLogErr))
			}
			return &settled, sErr
		}

		if err != nil {
			if errors.Is(err, service.ErrUpstreamAttemptBudgetExceeded) ||
				errors.Is(err, service.ErrUpstreamHardDeadlineExceeded) ||
				errors.Is(err, service.ErrUpstreamStreamTruncated) ||
				errors.Is(err, service.ErrBufferedResponseMemoryBudgetExhausted) ||
				errors.Is(err, service.ErrBufferedResponseTooLarge) ||
				errors.Is(err, context.Canceled) ||
				errors.Is(err, context.DeadlineExceeded) {
				settlement, sErr := settleSync(result)
				return openRouterRoundOutcome{AccountID: account.ID, AccountName: account.Name, Platform: account.Platform, Settlement: settlement, SettleErr: sErr, ForwardErr: err}
			}
			var failoverErr *service.UpstreamFailoverError
			if errors.As(err, &failoverErr) {
				var partialSettlement *service.UsageSettlementResult
				var partialSettleErr error
				if gatewayForwardResultHasUsage(result) {
					partialSettlement, partialSettleErr = settleSync(result)
					if partialSettleErr != nil {
						return openRouterRoundOutcome{AccountID: account.ID, AccountName: account.Name, Platform: account.Platform, Settlement: partialSettlement, SettleErr: partialSettleErr, ForwardErr: err}
					}
					if partialSettlement != nil && (partialSettlement.APIKeyQuotaExhausted || partialSettlement.BalanceOverdrafted) {
						h.handleCCFailoverExhausted(c, failoverErr, streamStarted)
						return openRouterRoundOutcome{AccountID: account.ID, AccountName: account.Name, Platform: account.Platform, Settlement: partialSettlement, ForwardErr: err}
					}
					if execBudget := service.UpstreamExecutionBudgetFromContext(c.Request.Context()); execBudget != nil {
						if bErr := execBudget.CheckBeforeDispatch(c.Request.Context()); bErr != nil {
							return openRouterRoundOutcome{AccountID: account.ID, AccountName: account.Name, Platform: account.Platform, Settlement: partialSettlement, ForwardErr: bErr}
						}
					}
				}
				if c.Writer.Size() != writerSizeBeforeForward {
					h.handleCCFailoverExhausted(c, failoverErr, true)
					return openRouterRoundOutcome{AccountID: account.ID, AccountName: account.Name, Platform: account.Platform, Settlement: partialSettlement, ForwardErr: err}
				}
				action := fs.HandleFailoverError(c.Request.Context(), h.gatewayService, account.ID, account.Platform, account.GetPoolModeRetryCount(), failoverErr)
				switch action {
				case FailoverContinue:
					if partialSettlement != nil {
						// Do not lose billed partial settlement cost or collide idempotency keys on retry.
						h.handleCCFailoverExhausted(c, failoverErr, streamStarted)
						return openRouterRoundOutcome{AccountID: account.ID, AccountName: account.Name, Platform: account.Platform, Settlement: partialSettlement, ForwardErr: err}
					}
					continue
				case FailoverExhausted:
					h.handleCCFailoverExhausted(c, fs.LastFailoverErr, streamStarted)
					return openRouterRoundOutcome{AccountID: account.ID, AccountName: account.Name, Platform: account.Platform, Settlement: partialSettlement, ForwardErr: err}
				case FailoverCanceled:
					failoverClientGone(c)
					return openRouterRoundOutcome{AccountID: account.ID, AccountName: account.Name, Platform: account.Platform, Settlement: partialSettlement, ForwardErr: context.Canceled}
				}
			}
			upstreamErrorAlreadyCommunicated := gatewayForwardErrorAlreadyCommunicated(c, writerSizeBeforeForward, err)
			if !upstreamErrorAlreadyCommunicated {
				h.ensureForwardErrorResponse(c, streamStarted)
			}
			h.gatewayService.ReleaseStickySessionAfterCommittedNoContent(context.WithoutCancel(c.Request.Context()), apiKey.GroupID, selectionSessionHash, account.ID, err)
			settlement, sErr := settleSync(result)
			return openRouterRoundOutcome{AccountID: account.ID, AccountName: account.Name, Platform: account.Platform, Settlement: settlement, SettleErr: sErr, ForwardErr: err}
		}

		settlement, sErr := settleSync(result)
		streamTruncated := result != nil && result.StreamTruncated
		clientDisconnect := result != nil && result.ClientDisconnect
		safetyReason := ""
		if result != nil {
			safetyReason = result.UpstreamSafetyReason
		}
		return openRouterRoundOutcome{
			AccountID:              account.ID,
			AccountName:            account.Name,
			Platform:               account.Platform,
			UpstreamEndpoint:       GetUpstreamEndpoint(c, account.Platform),
			Settlement:             settlement,
			SettleErr:              sErr,
			StreamTruncated:        streamTruncated,
			ClientDisconnect:       clientDisconnect,
			StreamVerifiedComplete: reqStream && !streamTruncated && !clientDisconnect,
			UpstreamSafetyReason:   safetyReason,
		}
	}
}

// ============================================================================
// OpenAIGatewayHandler (OpenAI / Grok / Multi-protocol) OpenRouter Entry
// ============================================================================

func (h *OpenAIGatewayHandler) handleOpenRouterChatCompletions(
	c *gin.Context,
	apiKey *service.APIKey,
	subject middleware2.AuthSubject,
	reqLog *zap.Logger,
	requestStart time.Time,
	rawBody []byte,
) {
	sanitized, releaseSanitized, status, errType, errMsg := prepareOpenRouterChatRequest(c, h.cfg, rawBody)
	if status != 0 {
		h.errorResponse(c, status, errType, errMsg)
		return
	}
	defer releaseSanitized()

	body := sanitized.Body
	if strings.TrimSpace(sanitized.Model) == "" {
		h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "model is required")
		return
	}
	reqModel := sanitized.Model
	reqStream := sanitized.Stream

	ensureCompositeTargetPlatform(c, apiKey, reqModel)
	if !openAICompatibleTextTargetAllowed(c, apiKey, reqModel) {
		h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "Model is not supported by this OpenAI-compatible endpoint for composite groups")
		return
	}
	if cappedBody, changed, err := applyOpenAIReasoningEffortPolicyForRequest(c, apiKey, body); err != nil {
		respondOpenAIReasoningEffortPolicyError(c, err, h.errorResponse)
		return
	} else if changed {
		sanitized.Body = cappedBody
		body = cappedBody
	}
	if service.IsGPTImageGenerationModel(reqModel) {
		h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "This model is not supported on the Chat Completions endpoint")
		return
	}

	reqLog = reqLog.With(zap.String("model", reqModel), zap.Bool("stream", reqStream), zap.Bool("openrouter_compat", true))
	setOpsRequestContext(c, reqModel, reqStream)
	setOpsEndpointContext(c, "", int16(service.RequestTypeFromLegacy(reqStream, false)))

	// Prepare structured round-0 body BEFORE round-0 security audit & billing estimation so
	// round-0 audits the exact final outbound payload (including injected schema instructions)
	// and sanitized.Body memory can be released immediately.
	round0Body := body
	var round0BodyRelease func()
	if sanitized.ResponseFormat != nil {
		injectedBody, relInjected, memStatus, memErrType, memErrMsg := prepareOpenRouterStructuredRound0Body(c, h.cfg, sanitized)
		if memStatus != 0 {
			h.errorResponse(c, memStatus, memErrType, memErrMsg)
			return
		}
		round0Body = injectedBody
		round0BodyRelease = relInjected
		defer round0BodyRelease()
		releaseSanitized()
	}

	// Initial security audit & cyber session check (round 0, auditing final outbound payload).
	if decision := h.checkSecurityAudit(c, reqLog, apiKey, subject, service.ContentModerationProtocolOpenAIChat, reqModel, round0Body); decision != nil && !decision.AllowNextStage {
		h.openAISecurityAuditError(c, decision)
		return
	}
	if h.rejectIfCyberSessionBlocked(c, apiKey, round0Body, reqModel, cyberBlockFormatChat) {
		return
	}

	channelMapping, _ := h.gatewayService.ResolveChannelMappingAndRestrict(c.Request.Context(), apiKey.GroupID, reqModel)
	forwardModel := openAIChannelForwardModel(channelMapping, reqModel)

	if h.errorPassthroughService != nil {
		service.BindErrorPassthroughService(c, h.errorPassthroughService)
	}

	subscription, _ := middleware2.GetSubscriptionFromContext(c)
	requestPlatform := openAICompatibleRequestPlatform(c.Request.Context(), apiKey)
	service.SetOpsLatencyMs(c, service.OpsAuthLatencyMsKey, time.Since(requestStart).Milliseconds())

	streamStarted := false
	userReleaseFunc, acquired := h.acquireResponsesUserSlot(c, subject.UserID, subject.Concurrency, reqStream, &streamStarted, reqLog)
	if !acquired {
		return
	}
	if userReleaseFunc != nil {
		defer userReleaseFunc()
	}

	quotaPlatform := service.QuotaPlatform(c.Request.Context(), apiKey)
	if err := h.billingCacheService.CheckBillingEligibility(c.Request.Context(), apiKey.User, apiKey, apiKey.Group, subscription, quotaPlatform); err != nil {
		reqLog.Info("openai_chat_completions.openrouter.billing_eligibility_check_failed", zap.Error(err))
		status, code, message, retryAfter := billingErrorDetails(err)
		if retryAfter > 0 {
			c.Header("Retry-After", strconv.Itoa(retryAfter))
		}
		h.handleStreamingAwareError(c, status, code, message, streamStarted)
		return
	}

	inflightRelease, err := reserveInflightBalance(c, h.billingCacheService, h.gatewayService, apiKey, subscription, tokenInflightEstimate(reqModel, round0Body))
	if err != nil {
		reqLog.Info("openai_chat_completions.openrouter.inflight_reservation_rejected", zap.Error(err))
		status, code, message, retryAfter := billingErrorDetails(err)
		if retryAfter > 0 {
			c.Header("Retry-After", strconv.Itoa(retryAfter))
		}
		h.handleStreamingAwareError(c, status, code, message, streamStarted)
		return
	}
	var inflightOnce sync.Once
	releaseInitialInflight := func() {
		inflightOnce.Do(func() {
			if inflightRelease != nil {
				inflightRelease()
			}
		})
	}
	defer releaseInitialInflight()

	// Freeze stable sessionHash & promptCacheKey from round-0 body for Prompt Cache stability across all repair rounds.
	sessionHash := h.gatewayService.GenerateSessionHash(c, round0Body)
	promptCacheKey := h.gatewayService.ExtractSessionID(c, round0Body)
	if strings.TrimSpace(promptCacheKey) == "" && strings.TrimSpace(sessionHash) != "" {
		promptCacheKey = sessionHash
	}
	previousSessionAccountID, _ := h.gatewayService.GetStickySessionAccountID(c.Request.Context(), apiKey.GroupID, sessionHash)

	ccPricingCtx, pricingAt := h.gatewayService.WithOpenAIRequestPricingContext(c.Request.Context(), apiKey.GroupID)
	c.Request = c.Request.WithContext(ccPricingCtx)

	runOpenRouterChatCompletions(c, sanitized, openRouterPlatformAdapter{
		cfg:                      h.cfg,
		billingCacheService:      h.billingCacheService,
		openRouterRequestService: h.openRouterRequestService,
		apiKey:                   apiKey,
		subject:                  subject,
		subscription:             subscription,
		quotaPlatform:            quotaPlatform,
		reqModel:                 reqModel,
		rawRequestBody:           rawBody,
		requestStart:             requestStart,
		submitMandatoryTask:      h.submitMandatoryUsageRecordTask,
		errorWriter:              h.errorResponse,
		initialBody:              round0Body,
		initialBodyRelease:       round0BodyRelease,
		initialInflightRelease:   releaseInitialInflight,
		checkRoundSecurity: func(c *gin.Context, roundBody []byte) bool {
			// Use non-cached stage "openrouter_repair" so every repair round receives an
			// independent audit decision on its final serialized payload (R1-2).
			if decision := h.checkSecurityAuditStage(c, reqLog, apiKey, subject, service.ContentModerationProtocolOpenAIChat, reqModel, roundBody, "openrouter_repair"); decision != nil && !decision.AllowNextStage {
				h.openAISecurityAuditError(c, decision)
				return false
			}
			if h.rejectIfCyberSessionBlocked(c, apiKey, roundBody, reqModel, cyberBlockFormatChat) {
				return false
			}
			return true
		},
		reserveInflight: func(c *gin.Context, roundBody []byte) (func(), error) {
			return reserveInflightBalance(c, h.billingCacheService, h.gatewayService, apiKey, subscription, tokenInflightEstimate(reqModel, roundBody))
		},
		runRound: func(c *gin.Context, roundBody []byte) openRouterRoundOutcome {
			return h.runOpenRouterOpenAIRound(
				c, apiKey, subject, subscription, reqLog, reqModel, forwardModel, reqStream,
				requestPlatform, sessionHash, promptCacheKey, previousSessionAccountID,
				pricingAt, quotaPlatform, channelMapping, roundBody,
			)
		},
	})
}

func (h *OpenAIGatewayHandler) runOpenRouterOpenAIRound(
	c *gin.Context,
	apiKey *service.APIKey,
	subject middleware2.AuthSubject,
	subscription *service.UserSubscription,
	reqLog *zap.Logger,
	reqModel string,
	forwardModel string,
	reqStream bool,
	requestPlatform string,
	sessionHash string,
	promptCacheKey string,
	previousSessionAccountID int64,
	pricingAt time.Time,
	quotaPlatform string,
	channelMapping service.ChannelMappingResult,
	roundBody []byte,
) openRouterRoundOutcome {
	streamStarted := false
	maxAccountSwitches := h.maxAccountSwitches
	switchCount := 0
	profitVetoCount := 0
	failedAccountIDs := make(map[int64]struct{})
	sameAccountRetryCount := make(map[int64]int)
	var lastFailoverErr *service.UpstreamFailoverError
	var oauth429FailoverState service.OpenAIOAuth429FailoverState
	orReqUID := openRouterRequestUIDFromContext(c.Request.Context())
	var lastAttemptAccount *service.Account
	routingStart := time.Now()

	for {
		if failoverClientGone(c) {
			return openRouterRoundOutcome{ForwardErr: context.Canceled}
		}
		selection, _, err := h.gatewayService.SelectAccountWithSchedulerForCapability(
			c.Request.Context(),
			apiKey.GroupID,
			"",
			sessionHash,
			forwardModel,
			failedAccountIDs,
			service.OpenAIUpstreamTransportAny,
			service.OpenAIEndpointCapabilityChatCompletions,
			false,
			false,
			true,
			requestPlatform,
		)
		if err != nil {
			if failoverClientGone(c) {
				return openRouterRoundOutcome{ForwardErr: context.Canceled}
			}
			if len(failedAccountIDs) == 0 {
				cls := classifyOpenAICompatibleNoAccountErrorFromGin(c, h.gatewayService, apiKey, reqModel, reqModel)
				cls = classifySelectionFailureError(err, cls)
				if !cls.ModelNotFound {
					markOpsRoutingCapacityLimitedIfNoAvailable(c, err)
				}
				h.handleStreamingAwareError(c, cls.Status, cls.ErrType, cls.Message, streamStarted)
				return openRouterRoundOutcome{ForwardErr: err}
			}
			if lastFailoverErr != nil {
				h.handleFailoverExhausted(c, lastFailoverErr, streamStarted)
			} else {
				h.handleStreamingAwareError(c, http.StatusBadGateway, "api_error", "Upstream request failed", streamStarted)
			}
			out := openRouterRoundOutcome{ForwardErr: err}
			if lastAttemptAccount != nil {
				out.AccountID = lastAttemptAccount.ID
				out.AccountName = lastAttemptAccount.Name
				out.Platform = lastAttemptAccount.Platform
			}
			return out
		}
		if selection == nil || selection.Account == nil {
			cls := classifyOpenAICompatibleNoAccountErrorFromGin(c, h.gatewayService, apiKey, reqModel, reqModel)
			if !cls.ModelNotFound {
				markOpsRoutingCapacityLimited(c)
			}
			h.handleStreamingAwareError(c, cls.Status, cls.ErrType, cls.Message, streamStarted)
			return openRouterRoundOutcome{ForwardErr: service.ErrNoAvailableAccounts}
		}

		account := selection.Account
		lastAttemptAccount = account
		effectiveSessionHash := ensureOpenAIPoolModeSessionHash(sessionHash, account)
		setOpsSelectedAccount(c, account.ID, account.Platform)
		service.SetGatewayAccountNotice(c, service.GatewayAccountNoticeOpenAIChat, previousSessionAccountID, account, service.ModelRoutingNoticeModeDisabled)

		accountReleaseFunc, slotResult := h.acquireResponsesAccountSlot(c, apiKey.GroupID, effectiveSessionHash, selection, reqStream, &streamStarted, reqLog)
		if slotResult == openAISlotAcquireProfitVetoed {
			if !recordOpenAIProfitVeto(failedAccountIDs, account.ID, &profitVetoCount) {
				h.handleOpenAIProfitVetoExhausted(c, streamStarted, reqLog, profitVetoCount)
				return openRouterRoundOutcome{ForwardErr: errors.New(profitVetoExhaustedMessage)}
			}
			continue
		}
		if slotResult != openAISlotAcquireOK {
			return openRouterRoundOutcome{ForwardErr: errors.New("account slot acquisition failed")}
		}

		service.SetOpsLatencyMs(c, service.OpsRoutingLatencyMsKey, time.Since(routingStart).Milliseconds())
		forwardBody := roundBody
		if channelMapping.Mapped {
			forwardBody = h.gatewayService.ReplaceModelInBody(roundBody, channelMapping.MappedModel)
		}

		writerSizeBeforeForward := c.Writer.Size()
		result, err := func() (*service.OpenAIForwardResult, error) {
			defer func() {
				if accountReleaseFunc != nil {
					accountReleaseFunc()
				}
			}()
			return h.gatewayService.ForwardAsChatCompletions(c.Request.Context(), c, account, forwardBody, promptCacheKey, "")
		}()

		cyberMarked := service.GetOpsCyberPolicy(c) != nil
		var cyberBlockBody []byte
		if cyberMarked {
			cyberBlockBody = roundBody
		}
		h.recordCyberPolicyIfMarked(c, apiKey, account, subscription, reqModel, err != nil, cyberBlockBody, clientRequestedUsageFields(c, channelMapping, reqModel, ""), service.HashUsageRequestPayload(roundBody))

		settleSync := func(res *service.OpenAIForwardResult) (*service.UsageSettlementResult, error) {
			if res == nil {
				return nil, nil
			}
			stampOpenAIRequestedReasoningEffort(res, c)
			settleCtx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), openRouterSyncSettlementTimeout)
			defer cancel()
			settled, sErr := h.gatewayService.RecordUsageWithSettlement(settleCtx, &service.OpenAIRecordUsageInput{
				Result:              res,
				APIKey:              apiKey,
				User:                apiKey.User,
				Account:             account,
				Subscription:        subscription,
				InboundEndpoint:     GetInboundEndpoint(c),
				UpstreamEndpoint:    resolveOpenAIUpstreamEndpoint(c, account, res),
				UserAgent:           c.GetHeader("User-Agent"),
				IPAddress:           ip.GetClientIP(c),
				APIKeyService:       h.apiKeyService,
				QuotaPlatform:       quotaPlatform,
				OpenRouterRequestID: orReqUID,
				SessionID:           service.ExtractClientSessionID(c),
				RequestPayloadHash:  service.HashUsageRequestPayload(roundBody),
				ChannelUsageFields:  clientRequestedUsageFields(c, channelMapping, reqModel, res.UpstreamModel),
				PricingAt:           pricingAt,
				CyberBlocked:        cyberMarked,
			})
			if sErr != nil {
				reqLog.Error("openai_chat_completions.openrouter.settlement_failed", zap.Int64("account_id", account.ID), zap.Error(sErr))
			} else if settled.UsageLogErr != nil {
				reqLog.Warn("openai_chat_completions.openrouter.usage_log_failed_after_settlement", zap.Int64("account_id", account.ID), zap.Error(settled.UsageLogErr))
			}
			return &settled, sErr
		}

		if err != nil {
			if errors.Is(err, service.ErrUpstreamAttemptBudgetExceeded) ||
				errors.Is(err, service.ErrUpstreamHardDeadlineExceeded) ||
				errors.Is(err, service.ErrUpstreamStreamTruncated) ||
				errors.Is(err, service.ErrBufferedResponseMemoryBudgetExhausted) ||
				errors.Is(err, service.ErrBufferedResponseTooLarge) ||
				errors.Is(err, context.Canceled) ||
				errors.Is(err, context.DeadlineExceeded) {
				settlement, sErr := settleSync(result)
				return openRouterRoundOutcome{AccountID: account.ID, AccountName: account.Name, Platform: account.Platform, Settlement: settlement, SettleErr: sErr, ForwardErr: err, CyberBlocked: cyberMarked}
			}

			var failoverErr *service.UpstreamFailoverError
			if errors.As(err, &failoverErr) {
				var partialSettlement *service.UsageSettlementResult
				var partialSettleErr error
				if openAIForwardResultHasUsage(result) {
					// Synchronously settle observed usage from this outbound call BEFORE
					// deciding error response or whether failover is allowed (R3-1).
					partialSettlement, partialSettleErr = settleSync(result)
					if partialSettleErr != nil {
						return openRouterRoundOutcome{AccountID: account.ID, AccountName: account.Name, Platform: account.Platform, Settlement: partialSettlement, SettleErr: partialSettleErr, ForwardErr: err, CyberBlocked: cyberMarked}
					}
					if partialSettlement != nil && (partialSettlement.APIKeyQuotaExhausted || partialSettlement.BalanceOverdrafted) {
						h.handleFailoverExhausted(c, failoverErr, streamStarted)
						return openRouterRoundOutcome{AccountID: account.ID, AccountName: account.Name, Platform: account.Platform, Settlement: partialSettlement, ForwardErr: err, CyberBlocked: cyberMarked}
					}
					if execBudget := service.UpstreamExecutionBudgetFromContext(c.Request.Context()); execBudget != nil {
						if bErr := execBudget.CheckBeforeDispatch(c.Request.Context()); bErr != nil {
							return openRouterRoundOutcome{AccountID: account.ID, AccountName: account.Name, Platform: account.Platform, Settlement: partialSettlement, ForwardErr: bErr, CyberBlocked: cyberMarked}
						}
					}
				}
				if failoverClientGone(c) {
					return openRouterRoundOutcome{AccountID: account.ID, AccountName: account.Name, Platform: account.Platform, Settlement: partialSettlement, ForwardErr: context.Canceled, CyberBlocked: cyberMarked}
				}
				if c.Writer.Size() != writerSizeBeforeForward {
					h.gatewayService.ObserveOpenAIAccountHealthFailure(c.Request.Context(), account, err)
					h.handleFailoverExhausted(c, failoverErr, true)
					return openRouterRoundOutcome{AccountID: account.ID, AccountName: account.Name, Platform: account.Platform, Settlement: partialSettlement, ForwardErr: err, CyberBlocked: cyberMarked}
				}
				if failoverErr.ShouldReportAccountScheduleFailure() {
					h.gatewayService.ReportOpenAIAccountScheduleResult(account, openAIAccountScheduleModel(c, account, reqModel, false, nil), false, nil, err)
				}
				// An outbound call that already produced billable usage must not silently
				// switch to another account without explicit user/client retry; stop here
				// after settling once so no duplicate/untracked upstream call is dispatched.
				if partialSettlement != nil || !failoverErr.ShouldRetryNextAccount() {
					h.handleFailoverExhausted(c, failoverErr, streamStarted)
					return openRouterRoundOutcome{AccountID: account.ID, AccountName: account.Name, Platform: account.Platform, Settlement: partialSettlement, ForwardErr: err, CyberBlocked: cyberMarked}
				}
				if failoverErr.RetryableOnSameAccount {
					retryLimit := effectiveSameAccountRetryLimit(failoverErr, account)
					if sameAccountRetryAllowed(failoverErr, sameAccountRetryCount[account.ID], retryLimit) {
						sameAccountRetryCount[account.ID]++
						retryDelay := sameAccountRetryDelayFor(failoverErr, sameAccountRetryCount[account.ID])
						select {
						case <-c.Request.Context().Done():
							return openRouterRoundOutcome{AccountID: account.ID, AccountName: account.Name, Platform: account.Platform, ForwardErr: context.Canceled}
						case <-time.After(retryDelay):
						}
						continue
					}
				}
				h.gatewayService.RecordOpenAIAccountSwitch()
				failedAccountIDs[account.ID] = struct{}{}
				lastFailoverErr = failoverErr
				if switchCount >= maxAccountSwitches {
					h.handleFailoverExhausted(c, failoverErr, streamStarted)
					return openRouterRoundOutcome{AccountID: account.ID, AccountName: account.Name, Platform: account.Platform, ForwardErr: err}
				}
				switchCount++
				if h.gatewayService.ShouldStopOpenAIOAuth429Failover(account, failoverErr.StatusCode, switchCount, &oauth429FailoverState) {
					h.handleFailoverExhausted(c, failoverErr, streamStarted)
					return openRouterRoundOutcome{AccountID: account.ID, AccountName: account.Name, Platform: account.Platform, ForwardErr: err}
				}
				continue
			}

			h.gatewayService.ReportOpenAIAccountScheduleResult(account, openAIAccountScheduleModel(c, account, reqModel, false, nil), false, nil, err)
			upstreamErrorAlreadyCommunicated := openAIForwardErrorAlreadyCommunicated(c, writerSizeBeforeForward, err)
			if !upstreamErrorAlreadyCommunicated {
				if !h.ensureOpenAIStreamReadErrorResponse(c, err, streamStarted) {
					h.ensureForwardErrorResponse(c, streamStarted)
				}
			}
			settlement, sErr := settleSync(result)
			return openRouterRoundOutcome{AccountID: account.ID, AccountName: account.Name, Platform: account.Platform, Settlement: settlement, SettleErr: sErr, ForwardErr: err, CyberBlocked: cyberMarked}
		}

		if result != nil {
			h.gatewayService.ReportOpenAIAccountScheduleResult(account, openAIAccountScheduleModel(c, account, reqModel, false, result), true, result.FirstTokenMs)
		} else {
			h.gatewayService.ReportOpenAIAccountScheduleResult(account, openAIAccountScheduleModel(c, account, reqModel, false, result), true, nil)
		}

		settlement, sErr := settleSync(result)
		streamTruncated := result != nil && result.StreamTruncated
		clientDisconnect := result != nil && result.ClientDisconnect
		return openRouterRoundOutcome{
			AccountID:              account.ID,
			AccountName:            account.Name,
			Platform:               account.Platform,
			UpstreamEndpoint:       resolveOpenAIUpstreamEndpoint(c, account, result),
			Settlement:             settlement,
			SettleErr:              sErr,
			CyberBlocked:           cyberMarked,
			StreamTruncated:        streamTruncated,
			ClientDisconnect:       clientDisconnect,
			StreamVerifiedComplete: reqStream && !streamTruncated && !clientDisconnect,
		}
	}
}

func gatewayForwardResultHasUsage(res *service.ForwardResult) bool {
	if res == nil {
		return false
	}
	return res.Usage.InputTokens > 0 ||
		res.Usage.OutputTokens > 0 ||
		res.Usage.CacheReadInputTokens > 0 ||
		res.Usage.CacheCreationInputTokens > 0 ||
		res.ImageCount > 0
}

func openAIForwardResultHasUsage(res *service.OpenAIForwardResult) bool {
	if res == nil {
		return false
	}
	return res.Usage.InputTokens > 0 ||
		res.Usage.OutputTokens > 0 ||
		res.Usage.CacheReadInputTokens > 0 ||
		res.Usage.CacheCreationInputTokens > 0 ||
		res.SearchCount > 0 ||
		res.ImageCount > 0
}
