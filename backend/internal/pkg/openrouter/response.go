package openrouter

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/shopspring/decimal"
)

const MonetaryScale = 8

type ResponseClassification uint8

const (
	ClassNormalText ResponseClassification = iota
	ClassToolCalls
	ClassRefusal
	ClassContentFilter
)

// ParsedChatResponse holds classified fields from a non-streaming Chat Completions response.
type ParsedChatResponse struct {
	Classification ResponseClassification
	FinishReason   string
	Content        string
	Refusal        string
	HasToolCalls   bool
	Usage          map[string]any
}

// ClassifyChatCompletionResponse classifies a Chat Completions JSON response BEFORE any
// JSON extraction or schema validation.
//
// Safety precedence:
//  1. finish_reason == "content_filter" -> ClassContentFilter (non-retryable, even with partial text)
//  2. message.refusal != "" -> ClassRefusal (non-retryable)
//  3. tool_calls present or finish_reason == "tool_calls" -> ClassToolCalls (passthrough)
//  4. otherwise -> ClassNormalText
func ClassifyChatCompletionResponse(body []byte) (*ParsedChatResponse, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var payload map[string]any
	if err := dec.Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode chat completion response: %w", err)
	}

	out := &ParsedChatResponse{
		Classification: ClassNormalText,
	}
	if u, ok := payload["usage"].(map[string]any); ok {
		out.Usage = u
	}

	choices, _ := payload["choices"].([]any)
	if len(choices) == 0 {
		return out, nil
	}
	choice0, _ := choices[0].(map[string]any)
	if choice0 == nil {
		return out, nil
	}

	if fr, ok := choice0["finish_reason"].(string); ok {
		out.FinishReason = strings.TrimSpace(fr)
	}
	msg, _ := choice0["message"].(map[string]any)
	if msg != nil {
		if c, ok := msg["content"].(string); ok {
			out.Content = c
		}
		if r, ok := msg["refusal"].(string); ok {
			out.Refusal = strings.TrimSpace(r)
		}
		if tcs, ok := msg["tool_calls"].([]any); ok && len(tcs) > 0 {
			out.HasToolCalls = true
		}
		if fc, ok := msg["function_call"].(map[string]any); ok && len(fc) > 0 {
			out.HasToolCalls = true
		}
	}

	switch {
	case out.FinishReason == "content_filter":
		out.Classification = ClassContentFilter
	case out.Refusal != "":
		out.Classification = ClassRefusal
	case out.HasToolCalls || out.FinishReason == "tool_calls":
		out.Classification = ClassToolCalls
	default:
		out.Classification = ClassNormalText
	}
	return out, nil
}

// UsageAccumulator aggregates OpenAI-compatible usage metrics and exact 8-scale
// monetary actual cost across one or more upstream rounds.
type UsageAccumulator struct {
	HasTokens                bool
	PromptTokens             int64
	CompletionTokens         int64
	TotalTokens              int64
	CachedTokens             int64
	PromptAudioTokens        int64
	ReasoningTokens          int64
	CompletionAudioTokens    int64
	AcceptedPredictionTokens int64
	RejectedPredictionTokens int64
	HasPromptDetails         bool
	HasCompletionDetails     bool
	ActualCostDecimal        decimal.Decimal
}

// AddRawUsage merges token counts from a single upstream response's usage map.
func (a *UsageAccumulator) AddRawUsage(u map[string]any) {
	if a == nil || len(u) == 0 {
		return
	}
	p, hasP := asInt64(u["prompt_tokens"])
	c, hasC := asInt64(u["completion_tokens"])
	t, hasT := asInt64(u["total_tokens"])
	if hasP || hasC || hasT {
		a.HasTokens = true
		a.PromptTokens += p
		a.CompletionTokens += c
		if hasT {
			a.TotalTokens += t
		} else {
			a.TotalTokens += p + c
		}
	}
	if pd, ok := u["prompt_tokens_details"].(map[string]any); ok {
		if v, ok := asInt64(pd["cached_tokens"]); ok {
			a.CachedTokens += v
			a.HasPromptDetails = true
		}
		if v, ok := asInt64(pd["audio_tokens"]); ok {
			a.PromptAudioTokens += v
			a.HasPromptDetails = true
		}
	}
	if cd, ok := u["completion_tokens_details"].(map[string]any); ok {
		if v, ok := asInt64(cd["reasoning_tokens"]); ok {
			a.ReasoningTokens += v
			a.HasCompletionDetails = true
		}
		if v, ok := asInt64(cd["audio_tokens"]); ok {
			a.CompletionAudioTokens += v
			a.HasCompletionDetails = true
		}
		if v, ok := asInt64(cd["accepted_prediction_tokens"]); ok {
			a.AcceptedPredictionTokens += v
			a.HasCompletionDetails = true
		}
		if v, ok := asInt64(cd["rejected_prediction_tokens"]); ok {
			a.RejectedPredictionTokens += v
			a.HasCompletionDetails = true
		}
	}
}

// AddActualCost adds a single round's settled 8-scale actual cost.
func (a *UsageAccumulator) AddActualCost(cost decimal.Decimal) {
	if a == nil {
		return
	}
	a.ActualCostDecimal = a.ActualCostDecimal.Add(cost.Round(MonetaryScale)).Round(MonetaryScale)
}

// ToPublicUsageMap produces a strictly whitelisted OpenAI/OpenRouter usage object.
// When includeCost is true, cost is emitted as an exact JSON number from ActualCostDecimal.
func (a *UsageAccumulator) ToPublicUsageMap(includeCost bool) map[string]any {
	if a == nil {
		return nil
	}
	raw := make(map[string]any)
	if a.HasTokens || includeCost {
		raw["prompt_tokens"] = a.PromptTokens
		raw["completion_tokens"] = a.CompletionTokens
		total := a.TotalTokens
		if total == 0 && (a.PromptTokens > 0 || a.CompletionTokens > 0) {
			total = a.PromptTokens + a.CompletionTokens
		}
		raw["total_tokens"] = total
	}
	if a.HasPromptDetails {
		pd := map[string]any{}
		if a.CachedTokens > 0 {
			pd["cached_tokens"] = a.CachedTokens
		}
		if a.PromptAudioTokens > 0 {
			pd["audio_tokens"] = a.PromptAudioTokens
		}
		if len(pd) > 0 {
			raw["prompt_tokens_details"] = pd
		}
	}
	if a.HasCompletionDetails {
		cd := map[string]any{}
		if a.ReasoningTokens > 0 {
			cd["reasoning_tokens"] = a.ReasoningTokens
		}
		if a.CompletionAudioTokens > 0 {
			cd["audio_tokens"] = a.CompletionAudioTokens
		}
		if a.AcceptedPredictionTokens > 0 {
			cd["accepted_prediction_tokens"] = a.AcceptedPredictionTokens
		}
		if a.RejectedPredictionTokens > 0 {
			cd["rejected_prediction_tokens"] = a.RejectedPredictionTokens
		}
		if len(cd) > 0 {
			raw["completion_tokens_details"] = cd
		}
	}
	return ProjectPublicUsage(raw, includeCost, a.ActualCostDecimal)
}

// ProjectPublicUsage strictly whitelists public usage fields, stripping any upstream
// cost, total_cost, actual_cost, or account_* multiplier/cost fields.
// Only when includeCost is true does it inject "cost" from actualCostDecimal (8-scale).
func ProjectPublicUsage(rawUsage map[string]any, includeCost bool, actualCostDecimal decimal.Decimal) map[string]any {
	if len(rawUsage) == 0 && !includeCost {
		return nil
	}
	out := make(map[string]any, 6)
	if v, ok := rawUsage["prompt_tokens"]; ok {
		out["prompt_tokens"] = v
	}
	if v, ok := rawUsage["completion_tokens"]; ok {
		out["completion_tokens"] = v
	}
	if v, ok := rawUsage["total_tokens"]; ok {
		out["total_tokens"] = v
	}
	if pd, ok := rawUsage["prompt_tokens_details"].(map[string]any); ok {
		projectedPD := make(map[string]any, 2)
		if v, ok := pd["cached_tokens"]; ok {
			projectedPD["cached_tokens"] = v
		}
		if v, ok := pd["audio_tokens"]; ok {
			projectedPD["audio_tokens"] = v
		}
		if len(projectedPD) > 0 {
			out["prompt_tokens_details"] = projectedPD
		}
	}
	if cd, ok := rawUsage["completion_tokens_details"].(map[string]any); ok {
		projectedCD := make(map[string]any, 4)
		for _, k := range []string{
			"reasoning_tokens",
			"audio_tokens",
			"accepted_prediction_tokens",
			"rejected_prediction_tokens",
		} {
			if v, ok := cd[k]; ok {
				projectedCD[k] = v
			}
		}
		if len(projectedCD) > 0 {
			out["completion_tokens_details"] = projectedCD
		}
	}

	if includeCost {
		if _, ok := out["prompt_tokens"]; !ok {
			out["prompt_tokens"] = int64(0)
		}
		if _, ok := out["completion_tokens"]; !ok {
			out["completion_tokens"] = int64(0)
		}
		if _, ok := out["total_tokens"]; !ok {
			out["total_tokens"] = int64(0)
		}
		out["cost"] = FormatCostJSONNumber(actualCostDecimal)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// FormatCostJSONNumber formats an 8-scale monetary decimal as an exact JSON number
// without float64 precision drift.
func FormatCostJSONNumber(d decimal.Decimal) json.Number {
	rounded := d.Round(MonetaryScale)
	if rounded.Sign() <= 0 {
		return json.Number("0")
	}
	return json.Number(rounded.String())
}

// ResponseTransformOptions configures post-processing of a non-streaming Chat Completions response.
type ResponseTransformOptions struct {
	ExcludeReasoning bool
	IncludeUsage     bool
	CanonicalContent []byte              // If non-nil, replaces choices[0].message.content
	AggregatedUsage  *UsageAccumulator   // If non-nil, replaces usage with aggregated multi-round projection
	ActualCost       decimal.Decimal     // Used when AggregatedUsage is nil
	ReserveBytes     func(n int64) error // Optional budget callback invoked before decode, mirroring, and encoding growth
	ReleaseBytes     func(n int64)       // Optional budget callback invoked to release transient work memory or excess pre-reservation
}

// TransformChatCompletionResponse applies OpenRouter reasoning mirroring/exclusion,
// optional lossless canonical JSON content replacement, and strict public usage projection.
func TransformChatCompletionResponse(body []byte, opts ResponseTransformOptions) ([]byte, error) {
	// Account for decoded object working memory BEFORE allocating map[string]any.
	decodeWork := int64(len(body))
	if opts.ReserveBytes != nil && decodeWork > 0 {
		if err := opts.ReserveBytes(decodeWork); err != nil {
			return nil, err
		}
		if opts.ReleaseBytes != nil {
			defer opts.ReleaseBytes(decodeWork)
		}
	}

	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var payload map[string]any
	if err := dec.Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	var mirroredBytes int64
	if choices, ok := payload["choices"].([]any); ok {
		for i, ch := range choices {
			choiceMap, ok := ch.(map[string]any)
			if !ok {
				continue
			}
			msg, ok := choiceMap["message"].(map[string]any)
			if !ok {
				continue
			}
			mirroredBytes += applyReasoningProjection(msg, opts.ExcludeReasoning)
			if i == 0 && opts.CanonicalContent != nil {
				msg["content"] = string(opts.CanonicalContent)
			}
		}
	}

	if opts.AggregatedUsage != nil {
		if pub := opts.AggregatedUsage.ToPublicUsageMap(opts.IncludeUsage); pub != nil {
			payload["usage"] = pub
		} else {
			delete(payload, "usage")
		}
	} else {
		rawUsage, _ := payload["usage"].(map[string]any)
		if pub := ProjectPublicUsage(rawUsage, opts.IncludeUsage, opts.ActualCost); pub != nil {
			payload["usage"] = pub
		} else {
			delete(payload, "usage")
		}
	}

	// Pre-reserve an upper bound covering field mirroring and canonical replacement,
	// then stream JSON encoding through a budget-aware writer so any encoding expansion
	// (e.g. escaping) is also accounted for incrementally before buffer growth.
	preOutput := int64(len(body)) + mirroredBytes + int64(len(opts.CanonicalContent)) + 512
	if opts.ReserveBytes != nil && preOutput > 0 {
		if err := opts.ReserveBytes(preOutput); err != nil {
			return nil, err
		}
	} else {
		preOutput = 0
	}

	out, reservedOut, err := marshalCompactNoEscapeHTMLBudgeted(payload, preOutput, opts.ReserveBytes)
	if err != nil {
		if opts.ReleaseBytes != nil && reservedOut > 0 {
			opts.ReleaseBytes(reservedOut)
		}
		return nil, err
	}
	if opts.ReleaseBytes != nil && reservedOut > int64(len(out)) {
		opts.ReleaseBytes(reservedOut - int64(len(out)))
	}
	return out, nil
}

type budgetedBufferWriter struct {
	buf      bytes.Buffer
	reserved int64
	written  int64
	reserve  func(n int64) error
}

func (w *budgetedBufferWriter) Write(p []byte) (int, error) {
	next := w.written + int64(len(p))
	if w.reserve != nil && next > w.reserved {
		delta := next - w.reserved
		if err := w.reserve(delta); err != nil {
			return 0, err
		}
		w.reserved += delta
	}
	n, err := w.buf.Write(p)
	w.written += int64(n)
	return n, err
}

func marshalCompactNoEscapeHTMLBudgeted(v any, preReserved int64, reserve func(n int64) error) ([]byte, int64, error) {
	bw := &budgetedBufferWriter{
		reserved: preReserved,
		reserve:  reserve,
	}
	enc := json.NewEncoder(bw)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, bw.reserved, err
	}
	b := bw.buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	return b, bw.reserved, nil
}

func applyReasoningProjection(obj map[string]any, exclude bool) int64 {
	if obj == nil {
		return 0
	}
	if exclude {
		delete(obj, "reasoning")
		delete(obj, "reasoning_content")
		delete(obj, "reasoning_details")
		return 0
	}
	if rc, ok := obj["reasoning_content"].(string); ok && rc != "" {
		if existing, exists := obj["reasoning"]; !exists || existing == nil || existing == "" {
			obj["reasoning"] = rc
			return int64(len(rc)) + int64(len(`,"reasoning":""`))
		}
	}
	return 0
}

// StreamChunkMeta summarizes telemetry inspected from a single SSE data chunk.
type StreamChunkMeta struct {
	ID           string
	Model        string
	Created      int64
	HasError     bool
	HasUsage     bool
	RawUsage     map[string]any
	FinishReason string
}

// TransformStreamChunkData applies reasoning mirror/exclude and strips non-public usage fields
// (including any upstream-injected cost) from a single SSE JSON payload.
// When stripUsageForFinalEmission is true, any usage field is removed from the chunk so
// the stream terminator can emit one authoritative usage chunk with settled cost after Forward.
func TransformStreamChunkData(data []byte, excludeReasoning bool, stripUsageForFinalEmission bool) ([]byte, StreamChunkMeta, bool, error) {
	var meta StreamChunkMeta
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var payload map[string]any
	if err := dec.Decode(&payload); err != nil {
		return data, meta, false, err
	}

	if _, hasErr := payload["error"]; hasErr {
		meta.HasError = true
		return data, meta, false, nil
	}
	if id, ok := payload["id"].(string); ok {
		meta.ID = id
	}
	if model, ok := payload["model"].(string); ok {
		meta.Model = model
	}
	if created, ok := asInt64(payload["created"]); ok {
		meta.Created = created
	}

	modified := false
	hasChoiceContent := false
	if choices, ok := payload["choices"].([]any); ok && len(choices) > 0 {
		hasChoiceContent = true
		for _, ch := range choices {
			choiceMap, ok := ch.(map[string]any)
			if !ok {
				continue
			}
			if fr, ok := choiceMap["finish_reason"].(string); ok && fr != "" {
				meta.FinishReason = fr
			}
			if delta, ok := choiceMap["delta"].(map[string]any); ok {
				beforeRC := delta["reasoning_content"]
				beforeR := delta["reasoning"]
				beforeRD := delta["reasoning_details"]
				applyReasoningProjection(delta, excludeReasoning)
				if delta["reasoning_content"] != beforeRC || delta["reasoning"] != beforeR || delta["reasoning_details"] != beforeRD {
					modified = true
				}
			}
		}
	}

	if rawUsage, ok := payload["usage"].(map[string]any); ok && len(rawUsage) > 0 {
		meta.HasUsage = true
		meta.RawUsage = rawUsage
		if stripUsageForFinalEmission {
			if !hasChoiceContent {
				// Pure usage-only chunk: suppress now; terminator will emit authoritative chunk with settled cost.
				return nil, meta, true, nil
			}
			delete(payload, "usage")
			modified = true
		} else {
			payload["usage"] = ProjectPublicUsage(rawUsage, false, decimal.Zero)
			modified = true
		}
	}

	if !modified {
		return data, meta, false, nil
	}
	out, err := marshalCompactNoEscapeHTML(payload)
	if err != nil {
		return data, meta, false, err
	}
	return out, meta, false, nil
}

// BuildFinalUsageStreamChunk synthesizes a standards-compliant final OpenAI/OpenRouter
// SSE usage chunk (choices: [], usage: <projected public usage + settled cost>).
func BuildFinalUsageStreamChunk(id, model string, created int64, usage map[string]any) ([]byte, error) {
	if id == "" {
		id = "chatcmpl-usage"
	}
	payload := map[string]any{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   model,
		"choices": []any{},
		"usage":   usage,
	}
	return marshalCompactNoEscapeHTML(payload)
}

func asInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case int:
		return int64(x), true
	case float64:
		return int64(x), true
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i, true
		}
		if f, err := x.Float64(); err == nil {
			return int64(f), true
		}
	}
	return 0, false
}
