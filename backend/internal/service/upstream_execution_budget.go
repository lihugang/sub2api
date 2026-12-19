package service

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
)

const (
	DefaultOpenRouterMaxUpstreamAttempts      = 6
	DefaultOpenRouterHardDeadline             = 600 * time.Second
	DefaultOpenRouterLateUsageDrainTimeout    = 5 * time.Second
	DefaultOpenRouterMaxBufferedResponseBytes = 8 * 1024 * 1024 // 8 MiB
)

var (
	ErrUpstreamAttemptBudgetExceeded         = errors.New("upstream execution attempt budget exceeded")
	ErrUpstreamHardDeadlineExceeded          = errors.New("upstream execution hard deadline exceeded")
	ErrUpstreamStreamTruncated               = errors.New("upstream SSE stream ended before terminal signal")
	ErrBufferedResponseMemoryBudgetExhausted = errors.New("shared response body memory budget exhausted")
	ErrBufferedResponseTooLarge              = errors.New("buffered upstream response exceeds per-response limit")
)

// UpstreamExecutionBudget bounds total outbound HTTP attempts across rounds,
// failovers, internal retries, and protocol fallbacks, and enforces an absolute
// request hard deadline that penetrates detachUpstreamContext while preserving
// a bounded late-usage drain window on client cancellation.
type UpstreamExecutionBudget struct {
	maxAttempts  int64
	usedAttempts atomic.Int64
	hardDeadline time.Time
	drainTimeout time.Duration
}

// NewUpstreamExecutionBudget creates a request-scoped upstream execution budget.
func NewUpstreamExecutionBudget(maxAttempts int, hardDeadline time.Time, drainTimeout time.Duration) *UpstreamExecutionBudget {
	if maxAttempts <= 0 {
		maxAttempts = DefaultOpenRouterMaxUpstreamAttempts
	}
	if hardDeadline.IsZero() {
		hardDeadline = time.Now().Add(DefaultOpenRouterHardDeadline)
	}
	if drainTimeout <= 0 {
		drainTimeout = DefaultOpenRouterLateUsageDrainTimeout
	}
	return &UpstreamExecutionBudget{
		maxAttempts:  int64(maxAttempts),
		hardDeadline: hardDeadline,
		drainTimeout: drainTimeout,
	}
}

type upstreamExecutionBudgetKey struct{}
type openRouterCompatContextKey struct{}

// WithOpenRouterCompat marks ctx as an active OpenRouter compatibility request so
// downstream adapters can opt into OpenRouter-specific strict stream terminal and
// partial-usage contracts without altering legacy behavior for normal API keys.
func WithOpenRouterCompat(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, openRouterCompatContextKey{}, true)
}

// IsOpenRouterCompatContext reports whether ctx belongs to an OpenRouter compat
// request (explicitly marked via WithOpenRouterCompat, or carrying an OpenRouter
// execution/buffered response budget).
func IsOpenRouterCompatContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	if v, _ := ctx.Value(openRouterCompatContextKey{}).(bool); v {
		return true
	}
	return UpstreamExecutionBudgetFromContext(ctx) != nil || BufferedResponseBudgetFromContext(ctx) != nil
}

// WithUpstreamExecutionBudget attaches a shared execution budget to ctx.
func WithUpstreamExecutionBudget(ctx context.Context, budget *UpstreamExecutionBudget) context.Context {
	if budget == nil {
		return ctx
	}
	return context.WithValue(ctx, upstreamExecutionBudgetKey{}, budget)
}

// UpstreamExecutionBudgetFromContext extracts the execution budget if attached.
func UpstreamExecutionBudgetFromContext(ctx context.Context) *UpstreamExecutionBudget {
	if ctx == nil {
		return nil
	}
	b, _ := ctx.Value(upstreamExecutionBudgetKey{}).(*UpstreamExecutionBudget)
	return b
}

// UsedAttempts returns the number of outbound HTTP attempts consumed so far.
func (b *UpstreamExecutionBudget) UsedAttempts() int64 {
	if b == nil {
		return 0
	}
	return b.usedAttempts.Load()
}

// MaxAttempts returns the configured maximum outbound HTTP attempts.
func (b *UpstreamExecutionBudget) MaxAttempts() int64 {
	if b == nil {
		return 0
	}
	return b.maxAttempts
}

// HardDeadline returns the absolute hard deadline for this request.
func (b *UpstreamExecutionBudget) HardDeadline() time.Time {
	if b == nil {
		return time.Time{}
	}
	return b.hardDeadline
}

// Remaining returns the remaining time until the hard deadline.
func (b *UpstreamExecutionBudget) Remaining() time.Duration {
	if b == nil || b.hardDeadline.IsZero() {
		return 0
	}
	return time.Until(b.hardDeadline)
}

// CheckBeforeDispatch verifies the request has not expired or exhausted attempts
// without consuming a slot.
func (b *UpstreamExecutionBudget) CheckBeforeDispatch(ctx context.Context) error {
	if b == nil {
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if !b.hardDeadline.IsZero() && !time.Now().Before(b.hardDeadline) {
		return ErrUpstreamHardDeadlineExceeded
	}
	if b.usedAttempts.Load() >= b.maxAttempts {
		return ErrUpstreamAttemptBudgetExceeded
	}
	return nil
}

// ConsumeUpstreamAttempt atomically consumes one outbound HTTP attempt slot if a
// budget is attached to ctx. Non-OpenRouter requests without a budget incur zero overhead.
func ConsumeUpstreamAttempt(ctx context.Context) error {
	b := UpstreamExecutionBudgetFromContext(ctx)
	if b == nil {
		return nil
	}
	if !b.hardDeadline.IsZero() && !time.Now().Before(b.hardDeadline) {
		return ErrUpstreamHardDeadlineExceeded
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	for {
		cur := b.usedAttempts.Load()
		if cur >= b.maxAttempts {
			return ErrUpstreamAttemptBudgetExceeded
		}
		if b.usedAttempts.CompareAndSwap(cur, cur+1) {
			return nil
		}
	}
}

// BindUpstreamAttemptHardDeadline binds the request execution budget's absolute hard
// deadline onto a detached upstreamCtx so detachUpstreamContext cannot strip it.
// If parentCtx is already canceled before dispatch, boundCtx is canceled immediately
// (no drain window is granted to an undispatched attempt).
// If parentCtx is canceled after dispatch, upstreamCtx is granted at most b.drainTimeout
// (capped by b.hardDeadline) to finish collecting late billing usage before aborting.
func BindUpstreamAttemptHardDeadline(parentCtx, upstreamCtx context.Context) (context.Context, func()) {
	b := UpstreamExecutionBudgetFromContext(parentCtx)
	if b == nil {
		b = UpstreamExecutionBudgetFromContext(upstreamCtx)
	}
	if b == nil {
		return upstreamCtx, func() {}
	}
	if upstreamCtx == nil {
		upstreamCtx = context.Background()
	}

	var boundCtx context.Context
	var cancel context.CancelFunc
	if !b.hardDeadline.IsZero() {
		boundCtx, cancel = context.WithDeadline(upstreamCtx, b.hardDeadline)
	} else {
		boundCtx, cancel = context.WithCancel(upstreamCtx)
	}

	if parentCtx == nil || parentCtx.Done() == nil {
		return boundCtx, cancel
	}
	if parentCtx.Err() != nil {
		cancel()
		return boundCtx, cancel
	}

	stop := context.AfterFunc(parentCtx, func() {
		if b.drainTimeout <= 0 {
			cancel()
			return
		}
		timer := time.AfterFunc(b.drainTimeout, cancel)
		go func() {
			<-boundCtx.Done()
			timer.Stop()
		}()
	})

	var once sync.Once
	release := func() {
		once.Do(func() {
			stop()
			cancel()
		})
	}
	return boundCtx, release
}

// wrapReadCloserWithCleanup ensures release runs when an HTTP response body is closed.
type cleanupReadCloser struct {
	io.ReadCloser
	once    sync.Once
	cleanup func()
}

func wrapReadCloserWithCleanup(rc io.ReadCloser, cleanup func()) io.ReadCloser {
	if rc == nil || cleanup == nil {
		return rc
	}
	return &cleanupReadCloser{ReadCloser: rc, cleanup: cleanup}
}

func (c *cleanupReadCloser) Close() error {
	err := c.ReadCloser.Close()
	c.once.Do(c.cleanup)
	return err
}

// BufferedResponseBudget enforces both a per-response byte ceiling and the shared
// ingress BodyMemoryBudget across incremental aggregation buffers (Anthropic SSE,
// OpenAI Responses buffered terminal, OpenAI raw JSON, Gemini non-stream/OAuth SSE).
type BufferedResponseBudget struct {
	mu             sync.Mutex
	scopeCtx       context.Context
	scopeRelease   func()
	maxSingleBytes int64
	used           int64
	released       bool
}

type bufferedResponseBudgetKey struct{}

// WithBufferedResponseBudget opens a nested body-memory scope and attaches a
// BufferedResponseBudget to ctx. Callers must invoke the returned release function
// at the end of the round to immediately return all reserved bytes.
func WithBufferedResponseBudget(ctx context.Context, maxSingleBytes int64) (context.Context, *BufferedResponseBudget, func()) {
	if maxSingleBytes <= 0 {
		maxSingleBytes = DefaultOpenRouterMaxBufferedResponseBytes
	}
	scopeCtx, scopeRelease := pkghttputil.WithRequestBodyMemoryScope(ctx)
	b := &BufferedResponseBudget{
		scopeCtx:       scopeCtx,
		scopeRelease:   scopeRelease,
		maxSingleBytes: maxSingleBytes,
	}
	wrappedCtx := context.WithValue(scopeCtx, bufferedResponseBudgetKey{}, b)
	return wrappedCtx, b, b.ReleaseAll
}

// BufferedResponseBudgetFromContext extracts the active BufferedResponseBudget if attached.
func BufferedResponseBudgetFromContext(ctx context.Context) *BufferedResponseBudget {
	if ctx == nil {
		return nil
	}
	b, _ := ctx.Value(bufferedResponseBudgetKey{}).(*BufferedResponseBudget)
	return b
}

// Reserve accounts for n additional bytes before growing an aggregation buffer.
// Distinguishes shared memory budget exhaustion (ErrBufferedResponseMemoryBudgetExhausted -> 503)
// from single-response size violations (ErrBufferedResponseTooLarge -> 502/413).
func (b *BufferedResponseBudget) Reserve(n int64) error {
	if b == nil || n <= 0 {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.released {
		return ErrBufferedResponseMemoryBudgetExhausted
	}
	if b.used+n > b.maxSingleBytes {
		return ErrBufferedResponseTooLarge
	}
	if err := pkghttputil.ReserveRequestBodyMemory(b.scopeCtx, n); err != nil {
		if errors.Is(err, pkghttputil.ErrRequestBodyMemoryBudget) {
			return ErrBufferedResponseMemoryBudgetExhausted
		}
		return err
	}
	b.used += n
	return nil
}

// Release returns up to n bytes of transient work memory back to the shared
// BodyMemoryBudget while keeping the remaining active bytes reserved.
func (b *BufferedResponseBudget) Release(n int64) {
	if b == nil || n <= 0 {
		return
	}
	b.mu.Lock()
	if b.released || b.used <= 0 {
		b.mu.Unlock()
		return
	}
	if n > b.used {
		n = b.used
	}
	b.used -= n
	scopeCtx := b.scopeCtx
	b.mu.Unlock()
	pkghttputil.ReleaseRequestBodyMemory(scopeCtx, n)
}

// Used returns the bytes currently reserved by this buffered response.
func (b *BufferedResponseBudget) Used() int64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

// ReleaseAll releases all reserved bytes back to the shared BodyMemoryBudget.
func (b *BufferedResponseBudget) ReleaseAll() {
	if b == nil {
		return
	}
	b.mu.Lock()
	if b.released {
		b.mu.Unlock()
		return
	}
	b.released = true
	b.used = 0
	release := b.scopeRelease
	b.mu.Unlock()
	if release != nil {
		release()
	}
}

const (
	anthropicContentBlockStructOverhead int64 = 128
	anthropicMessageStructOverhead      int64 = 32
)

// anthropicContentBlockEstimatedBytes returns the conservative retained memory
// footprint (struct overhead + all string/raw fields) of one Anthropic content block.
func anthropicContentBlockEstimatedBytes(block *apicompat.AnthropicContentBlock) int64 {
	if block == nil {
		return 0
	}
	n := anthropicContentBlockStructOverhead
	n += int64(len(block.Type) + len(block.ID) + len(block.Name) +
		len(block.Text) + len(block.Thinking) + len(block.Signature) +
		len(block.Data) + len(block.Input) + len(block.ToolUseID) +
		len(block.Content) + len(block.ToolName))
	if block.Source != nil {
		n += 64 + int64(len(block.Source.Type)+len(block.Source.MediaType)+len(block.Source.Data))
	}
	return n
}

// anthropicMessageStartEstimatedBytes returns the conservative retained memory
// footprint of a message_start envelope including any initial content blocks.
func anthropicMessageStartEstimatedBytes(msg *apicompat.AnthropicResponse) int64 {
	if msg == nil {
		return 0
	}
	n := anthropicMessageStructOverhead + int64(len(msg.ID)+len(msg.Model)+len(msg.Role))
	for i := range msg.Content {
		n += anthropicContentBlockEstimatedBytes(&msg.Content[i])
	}
	return n
}

// estimatedChatCompletionsJSONBytes returns a conservative pre-marshal estimate of
// the JSON byte size of a ChatCompletionsResponse for BufferedResponseBudget reservation.
func estimatedChatCompletionsJSONBytes(resp *apicompat.ChatCompletionsResponse) int64 {
	if resp == nil {
		return 0
	}
	n := int64(256 + len(resp.ID) + len(resp.Model) + len(resp.SystemFingerprint) + len(resp.ServiceTier))
	for i := range resp.Choices {
		ch := &resp.Choices[i]
		n += 96 + int64(len(ch.FinishReason)+len(ch.Message.Role)+len(ch.Message.Content)+
			len(ch.Message.Refusal)+len(ch.Message.ReasoningContent)+len(ch.Message.Reasoning)+
			len(ch.Message.Name)+len(ch.Message.ToolCallID))
		for j := range ch.Message.ToolCalls {
			tc := &ch.Message.ToolCalls[j]
			n += 64 + int64(len(tc.ID)+len(tc.Type)+len(tc.Function.Name)+len(tc.Function.Arguments))
		}
		if ch.Message.FunctionCall != nil {
			n += 64 + int64(len(ch.Message.FunctionCall.Name)+len(ch.Message.FunctionCall.Arguments))
		}
	}
	return n
}
