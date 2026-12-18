package openrouter

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strings"

	"github.com/shopspring/decimal"
)

// RedactUpstreamContext carries round-specific upstream identifiers so user-facing
// projections can restore requested_model and scrub exact upstream identifiers from error text.
type RedactUpstreamContext struct {
	RequestedModel   string
	UpstreamModel    string
	AccountName      string
	UpstreamEndpoint string
}

var (
	redactURLRe        = regexp.MustCompile(`https?://[^\s"'<>]+`)
	redactGCPProjectRe = regexp.MustCompile(`\bprojects/[A-Za-z0-9._-]+`)
	redactSecretRe     = regexp.MustCompile(`(?i)\b(?:Bearer\s+[A-Za-z0-9._~+/=-]{8,}|sk-[A-Za-z0-9_-]{8,}|AIza[0-9A-Za-z_-]{16,}|ghp_[A-Za-z0-9]{16,}|xox[baprs]-[A-Za-z0-9-]+)`)
	redactVendorIDRe   = regexp.MustCompile(`\b(org|proj|acct|account|channel|tenant|sub|cust)([_-])[A-Za-z0-9_-]{6,}\b`)

	claudeCodeSpoofPrefixes = []string{
		"You are Claude Code, Anthropic's official CLI for Claude",
		"You are a Claude agent, built on Anthropic's Claude Agent SDK",
		"You are a file search specialist for Claude Code, Anthropic's official CLI for Claude",
	}

	upstreamRequestStripKeys = map[string]struct{}{
		"authorization":     {},
		"x-api-key":         {},
		"api_key":           {},
		"apikey":            {},
		"access_token":      {},
		"refresh_token":     {},
		"headers":           {},
		"prompt_cache_key":  {},
		"safety_identifier": {},
		"project":           {},
		"project_id":        {},
		"projectid":         {},
		"account_id":        {},
		"accountid":         {},
		"channel_id":        {},
		"channelid":         {},
		"upstream_endpoint": {},
		"useragent":         {},
		"user_agent":        {},
		"requestid":         {},
		"request_id":        {},
		"requesttype":       {},
		"request_type":      {},
		"quotauser":         {},
		"quota_user":        {},
		"session_id":        {},
	}

	upstreamMetadataStripKeys = map[string]struct{}{
		"user_id":          {},
		"account_id":       {},
		"project_id":       {},
		"channel_id":       {},
		"session_id":       {},
		"prompt_cache_key": {},
		"api_key":          {},
		"authorization":    {},
	}

	upstreamResponseStripKeys = map[string]struct{}{
		"provider":            {},
		"provider_metadata":   {},
		"x_groq":              {},
		"x_provider":          {},
		"upstream_model":      {},
		"upstream_endpoint":   {},
		"upstream_request_id": {},
		"account_id":          {},
		"account_name":        {},
		"account_cost":        {},
		"account_stats_cost":  {},
		"channel_id":          {},
		"cost":                {},
		"total_cost":          {},
		"actual_cost":         {},
		"rate_multiplier":     {},
		"billing":             {},
		"debug":               {},
		"metadata":            {},
	}
)

// RedactUpstreamRequestForUser produces a deeply redacted user-safe view of stage ②
// (actual vendor-formatted outbound upstream request).
//
// Contract (ORLOG-03):
//   - Removes known auth/internal keys, Gemini/Antigravity wrapper fields (project, requestId,
//     userAgent, requestType), Claude OAuth spoofed Claude Code system prompts & x-anthropic-billing-header,
//     metadata.user_id, prompt_cache_key, and safety_identifier.
//   - Restores model to RequestedModel.
//   - Preserves user conversation messages, tools, response_format/schema, and repair instructions
//     verbatim without running broad text regexes over normal conversation bodies.
func RedactUpstreamRequestForUser(raw string, ctx RedactUpstreamContext) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}

	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var payload map[string]any
	if err := dec.Decode(&payload); err != nil || payload == nil {
		// Truncated or non-JSON outbound payload: scrub known identifiers and secrets only.
		return scrubSensitiveText(raw, ctx)
	}

	cleanUpstreamRequestMap(payload, ctx.RequestedModel)

	// Gemini/Antigravity Cloud Code Assist wrapper: {"model":"...", "project":"...", "request":{...}}
	if nestedReq, ok := payload["request"].(map[string]any); ok {
		cleanUpstreamRequestMap(nestedReq, ctx.RequestedModel)
	}

	out, err := json.Marshal(payload)
	if err != nil {
		return scrubSensitiveText(raw, ctx)
	}
	return string(out)
}

func cleanUpstreamRequestMap(m map[string]any, requestedModel string) {
	for k := range m {
		if _, strip := upstreamRequestStripKeys[strings.ToLower(k)]; strip {
			delete(m, k)
		}
	}

	if requestedModel != "" {
		if _, hasModel := m["model"]; hasModel {
			m["model"] = requestedModel
		}
	}

	if meta, ok := m["metadata"].(map[string]any); ok {
		for k := range meta {
			if _, strip := upstreamMetadataStripKeys[strings.ToLower(k)]; strip {
				delete(meta, k)
			}
		}
		if len(meta) == 0 {
			delete(m, "metadata")
		}
	}

	// Clean Anthropic / Claude OAuth system prompt spoofing and billing headers.
	if sysVal, exists := m["system"]; exists {
		cleaned, keep := cleanAnthropicSystemValue(sysVal)
		if !keep {
			delete(m, "system")
		} else {
			m["system"] = cleaned
		}
	}

	// Clean OpenAI Responses instructions if billing header or spoofed prefix is present.
	if instr, ok := m["instructions"].(string); ok {
		cleaned := cleanSpoofedSystemText(instr)
		if cleaned == "" {
			delete(m, "instructions")
		} else {
			m["instructions"] = cleaned
		}
	}

	// Clean Gemini systemInstruction / system_instruction parts if any spoofed prefix was injected.
	for _, sysKey := range []string{"systemInstruction", "system_instruction"} {
		if sysObj, ok := m[sysKey].(map[string]any); ok {
			if parts, ok := sysObj["parts"].([]any); ok {
				kept := make([]any, 0, len(parts))
				for _, part := range parts {
					partMap, ok := part.(map[string]any)
					if !ok {
						kept = append(kept, part)
						continue
					}
					if text, ok := partMap["text"].(string); ok {
						cleaned := cleanSpoofedSystemText(text)
						if cleaned == "" {
							continue
						}
						partMap["text"] = cleaned
					}
					kept = append(kept, partMap)
				}
				if len(kept) == 0 {
					delete(m, sysKey)
				} else {
					sysObj["parts"] = kept
				}
			}
		}
	}
}

func cleanAnthropicSystemValue(val any) (any, bool) {
	switch v := val.(type) {
	case string:
		cleaned := cleanSpoofedSystemText(v)
		if cleaned == "" {
			return nil, false
		}
		return cleaned, true
	case []any:
		kept := make([]any, 0, len(v))
		for _, elem := range v {
			switch item := elem.(type) {
			case string:
				cleaned := cleanSpoofedSystemText(item)
				if cleaned != "" {
					kept = append(kept, cleaned)
				}
			case map[string]any:
				if text, ok := item["text"].(string); ok {
					cleaned := cleanSpoofedSystemText(text)
					if cleaned == "" {
						continue
					}
					item["text"] = cleaned
				}
				kept = append(kept, item)
			default:
				kept = append(kept, elem)
			}
		}
		if len(kept) == 0 {
			return nil, false
		}
		return kept, true
	default:
		return val, true
	}
}

func cleanSpoofedSystemText(text string) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return ""
	}
	// Strip leading x-anthropic-billing-header: line(s)
	lines := strings.Split(trimmed, "\n")
	filtered := make([]string, 0, len(lines))
	for _, line := range lines {
		lineTrim := strings.TrimSpace(line)
		if strings.HasPrefix(strings.ToLower(lineTrim), "x-anthropic-billing-header:") {
			continue
		}
		filtered = append(filtered, line)
	}
	joined := strings.TrimSpace(strings.Join(filtered, "\n"))
	if joined == "" {
		return ""
	}
	for _, prefix := range claudeCodeSpoofPrefixes {
		if strings.HasPrefix(joined, prefix) {
			rest := strings.TrimSpace(strings.TrimPrefix(joined, prefix))
			rest = strings.TrimLeft(rest, ". \t\r\n")
			return strings.TrimSpace(rest)
		}
	}
	return joined
}

// RedactUpstreamResponseForUser produces a user-safe projection of stage ③ (upstream response).
//
// Contract (ORLOG-03):
//   - For HTTP >= 400: projects to structured error summary {"error":{"type","code","message","status"}},
//     dropping unknown nested vendor metadata/details blocks, and scrubs exact round identifiers
//     (endpoint URL, account name, mapped upstream model) plus fixed sensitive patterns.
//   - For HTTP < 400 (2xx): preserves standard choices/content/reasoning/tool_calls (or Anthropic/Gemini
//     output content), restores model to RequestedModel, whitelists usage via ProjectPublicUsage,
//     and strips provider/internal cost/account metadata fields.
func RedactUpstreamResponseForUser(raw string, httpStatus int, ctx RedactUpstreamContext) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if httpStatus >= 400 {
		return RedactUpstreamErrorForUser(trimmed, httpStatus, ctx)
	}

	// Handle HTTP 200 SSE error events (e.g. "data: {\"error\":...}")
	if ssePayload, ok := extractFirstSSEErrorJSON(trimmed); ok {
		return RedactUpstreamErrorForUser(ssePayload, httpStatus, ctx)
	}

	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var payload map[string]any
	if err := dec.Decode(&payload); err != nil || payload == nil {
		// Non-JSON or truncated 2xx payload: restore mapped model name if present, preserve text.
		return replaceExactModelOnly(raw, ctx)
	}

	// Pure error JSON delivered on HTTP 200 (e.g. unwrapped SSE error event).
	if _, hasErr := payload["error"]; hasErr {
		if _, hasChoices := payload["choices"]; !hasChoices {
			return RedactUpstreamErrorForUser(trimmed, httpStatus, ctx)
		}
		// Mid-stream SSE error merged into partial chat.completion: strictly whitelist & scrub error object.
		if rawErrBytes, err := json.Marshal(map[string]any{"error": payload["error"]}); err == nil {
			redactedErrJSON := RedactUpstreamErrorForUser(string(rawErrBytes), httpStatus, ctx)
			var errEnvelope map[string]any
			if json.Unmarshal([]byte(redactedErrJSON), &errEnvelope) == nil && errEnvelope["error"] != nil {
				payload["error"] = errEnvelope["error"]
			} else {
				delete(payload, "error")
			}
		} else {
			delete(payload, "error")
		}
	}

	for k := range payload {
		lower := strings.ToLower(k)
		if _, strip := upstreamResponseStripKeys[lower]; strip || strings.HasPrefix(lower, "upstream_") || strings.HasPrefix(lower, "account_") {
			delete(payload, k)
		}
	}

	if ctx.RequestedModel != "" {
		if _, hasModel := payload["model"]; hasModel {
			payload["model"] = ctx.RequestedModel
		}
	}

	if rawUsage, ok := payload["usage"].(map[string]any); ok {
		if pub := ProjectPublicUsage(rawUsage, false, decimal.Zero); pub != nil {
			payload["usage"] = pub
		} else {
			delete(payload, "usage")
		}
	}

	// Clean any nested response wrapper (e.g. Gemini Cloud Code Assist {"response":{...}})
	if nested, ok := payload["response"].(map[string]any); ok {
		if ctx.RequestedModel != "" {
			if _, hasModel := nested["modelVersion"]; hasModel {
				nested["modelVersion"] = ctx.RequestedModel
			}
		}
		delete(nested, "metadata")
	}

	out, err := json.Marshal(payload)
	if err != nil {
		return replaceExactModelOnly(raw, ctx)
	}
	return string(out)
}

func extractFirstSSEErrorJSON(trimmed string) (string, bool) {
	if !strings.HasPrefix(trimmed, "data:") {
		return "", false
	}
	for _, line := range strings.Split(trimmed, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		dec := json.NewDecoder(strings.NewReader(payload))
		dec.UseNumber()
		var obj map[string]any
		if err := dec.Decode(&obj); err == nil && obj != nil {
			if _, hasErr := obj["error"]; hasErr {
				return payload, true
			}
		}
	}
	return "", false
}

// RedactUpstreamErrorForUser projects an upstream HTTP >= 400 error body into a strictly
// whitelisted structured error object with exact-identifier and fixed-pattern redaction.
func RedactUpstreamErrorForUser(raw string, httpStatus int, ctx RedactUpstreamContext) string {
	summary := map[string]any{}
	if httpStatus > 0 {
		summary["status"] = httpStatus
	}

	dec := json.NewDecoder(strings.NewReader(strings.TrimSpace(raw)))
	dec.UseNumber()
	var payload map[string]any
	if err := dec.Decode(&payload); err == nil && payload != nil {
		errObj, _ := payload["error"].(map[string]any)
		if errObj == nil {
			errObj = payload
		}
		if v, ok := errObj["type"].(string); ok && strings.TrimSpace(v) != "" {
			summary["type"] = scrubSensitiveText(strings.TrimSpace(v), ctx)
		}
		if v, ok := errObj["code"]; ok && v != nil {
			switch cv := v.(type) {
			case string:
				if strings.TrimSpace(cv) != "" {
					summary["code"] = scrubSensitiveText(strings.TrimSpace(cv), ctx)
				}
			case json.Number:
				summary["code"] = cv.String()
			}
		}
		if v, ok := errObj["status"].(string); ok && strings.TrimSpace(v) != "" {
			summary["status_text"] = scrubSensitiveText(strings.TrimSpace(v), ctx)
		}
		if msg, ok := errObj["message"].(string); ok && strings.TrimSpace(msg) != "" {
			summary["message"] = scrubSensitiveText(strings.TrimSpace(msg), ctx)
		} else if errStr, ok := payload["error"].(string); ok && strings.TrimSpace(errStr) != "" {
			summary["message"] = scrubSensitiveText(strings.TrimSpace(errStr), ctx)
		}
	}

	if _, hasMsg := summary["message"]; !hasMsg {
		msg := strings.TrimSpace(raw)
		if len(msg) > 2048 {
			msg, _ = TruncateUTF8String(msg, 2048)
		}
		summary["message"] = scrubSensitiveText(msg, ctx)
	}

	out, err := json.Marshal(map[string]any{"error": summary})
	if err != nil {
		return `{"error":{"message":"upstream error"}}`
	}
	return string(out)
}

func replaceExactModelOnly(text string, ctx RedactUpstreamContext) string {
	if ctx.UpstreamModel != "" && ctx.RequestedModel != "" && ctx.UpstreamModel != ctx.RequestedModel {
		return strings.ReplaceAll(text, ctx.UpstreamModel, ctx.RequestedModel)
	}
	return text
}

// ScrubUserErrorText redacts round-specific upstream identifiers (endpoint URL, account name,
// mapped upstream model) and fixed sensitive patterns (URLs, secrets, GCP project paths, vendor IDs)
// from short user-facing error summaries.
func ScrubUserErrorText(text string, ctx RedactUpstreamContext) string {
	return scrubSensitiveText(text, ctx)
}

func scrubSensitiveText(text string, ctx RedactUpstreamContext) string {
	if text == "" {
		return ""
	}
	out := text

	// 1. Exact round-specific identifiers first
	if ep := strings.TrimSpace(ctx.UpstreamEndpoint); len(ep) >= 3 {
		out = strings.ReplaceAll(out, ep, "[redacted-endpoint]")
		if parsed, err := url.Parse(ep); err == nil && len(parsed.Host) >= 3 {
			out = strings.ReplaceAll(out, parsed.Host, "[redacted-host]")
		}
	}
	if acc := strings.TrimSpace(ctx.AccountName); len(acc) >= 3 {
		out = strings.ReplaceAll(out, acc, "[redacted-account]")
	}
	if ctx.UpstreamModel != "" && ctx.RequestedModel != "" && ctx.UpstreamModel != ctx.RequestedModel {
		out = strings.ReplaceAll(out, ctx.UpstreamModel, ctx.RequestedModel)
	}

	// 2. Fixed sensitive patterns
	out = redactSecretRe.ReplaceAllString(out, "[redacted-secret]")
	out = redactURLRe.ReplaceAllString(out, "[redacted-url]")
	out = redactGCPProjectRe.ReplaceAllString(out, "projects/[redacted]")
	out = redactVendorIDRe.ReplaceAllString(out, "${1}${2}[redacted]")
	return out
}
