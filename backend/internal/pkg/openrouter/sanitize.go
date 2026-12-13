package openrouter

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// strictAllowedRequestFields defines the ONLY top-level Chat Completions keys
// permitted to pass through to upstreams in OpenRouter compatibility mode.
// All sampling/generation parameters (temperature, top_p, top_k, min_p, top_a,
// repetition_penalty, presence_penalty, frequency_penalty, logit_bias, logprobs,
// top_logprobs, seed, n, stop, verbosity, prediction, etc.) and non-whitelisted
// OpenRouter fields (provider, models, route, transforms, plugins, user, etc.) are stripped.
var strictAllowedRequestFields = map[string]bool{
	"model":                 true,
	"messages":              true,
	"stream":                true,
	"stream_options":        true,
	"tools":                 true,
	"tool_choice":           true,
	"parallel_tool_calls":   true,
	"max_tokens":            true,
	"max_completion_tokens": true,
	"reasoning_effort":      true,
}

// SanitizedRequest holds the strictly cleaned Chat Completions payload and
// extracted OpenRouter control directives.
type SanitizedRequest struct {
	Body                     []byte
	Model                    string
	Stream                   bool
	HasTools                 bool
	IncludeUsage             bool
	ExcludeReasoning         bool
	RequestedReasoningEffort string
	ResponseFormat           *CompiledResponseFormat
}

// SanitizeHeaders strips OpenRouter attribution headers that must not leak upstream.
func SanitizeHeaders(h http.Header) {
	if h == nil {
		return
	}
	h.Del("HTTP-Referer")
	h.Del("X-Title")
}

// SanitizeChatCompletionsRequest parses and strictly whitelists an OpenRouter-compatible
// Chat Completions request body, consuming response_format, reasoning/include_reasoning,
// and usage directives.
func SanitizeChatCompletionsRequest(body []byte) (*SanitizedRequest, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, badRequestErr("INVALID_REQUEST", "request body is empty")
	}

	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(body, &rawMap); err != nil {
		return nil, badRequestErr("INVALID_JSON", "invalid JSON request body: "+err.Error())
	}
	if rawMap == nil {
		return nil, badRequestErr("INVALID_JSON", "request body must be a JSON object")
	}

	res := &SanitizedRequest{}
	out := make(map[string]json.RawMessage, len(strictAllowedRequestFields))

	for k, v := range rawMap {
		if strictAllowedRequestFields[k] {
			out[k] = v
		}
	}

	if rawModel, ok := out["model"]; ok {
		var m string
		if err := json.Unmarshal(rawModel, &m); err == nil {
			res.Model = m
		}
	}
	if rawStream, ok := out["stream"]; ok {
		var st bool
		if err := json.Unmarshal(rawStream, &st); err != nil {
			return nil, badRequestErr("INVALID_REQUEST", "stream must be a boolean")
		}
		res.Stream = st
	}
	if rawTools, ok := out["tools"]; ok {
		var tools []json.RawMessage
		if err := json.Unmarshal(rawTools, &tools); err == nil && len(tools) > 0 {
			res.HasTools = true
		}
	}

	// Consume & strip usage directive (usage.include=true).
	if rawUsage, ok := rawMap["usage"]; ok && !isJSONNull(rawUsage) {
		var usageObj struct {
			Include bool `json:"include"`
		}
		if err := json.Unmarshal(rawUsage, &usageObj); err != nil {
			return nil, badRequestErr("INVALID_REQUEST", "usage must be a JSON object")
		}
		res.IncludeUsage = usageObj.Include
	}

	// Consume & strip reasoning / include_reasoning and map to reasoning_effort.
	effort, excludeReasoning, err := resolveReasoningDirectives(rawMap, out["reasoning_effort"])
	if err != nil {
		return nil, err
	}
	res.ExcludeReasoning = excludeReasoning
	res.RequestedReasoningEffort = effort
	if effort != "" {
		b, err := marshalCompactNoEscapeHTML(effort)
		if err != nil {
			return nil, err
		}
		out["reasoning_effort"] = json.RawMessage(b)
	} else {
		delete(out, "reasoning_effort")
	}

	// Consume & strip response_format; enforce stream:false for json_schema/json_object.
	if rawRF, ok := rawMap["response_format"]; ok && !isJSONNull(rawRF) {
		compiled, err := CompileResponseFormat(rawRF)
		if err != nil {
			return nil, err
		}
		if compiled != nil {
			if res.Stream {
				return nil, badRequestErr(
					"STREAMING_STRUCTURED_OUTPUT_UNSUPPORTED",
					fmt.Sprintf("response_format type %q does not support stream: true; please set stream: false", compiled.Type),
				)
			}
			res.ResponseFormat = compiled
		}
	}

	// When streaming with usage.include=true, inject stream_options.include_usage=true
	// so OpenAI / Gemini / Anthropic upstreams emit final usage telemetry.
	if res.Stream && res.IncludeUsage {
		so := map[string]any{}
		if rawSO, ok := out["stream_options"]; ok && !isJSONNull(rawSO) {
			if err := json.Unmarshal(rawSO, &so); err != nil {
				so = map[string]any{}
			}
		}
		so["include_usage"] = true
		b, err := marshalCompactNoEscapeHTML(so)
		if err != nil {
			return nil, err
		}
		out["stream_options"] = json.RawMessage(b)
	}

	sanitizedBody, err := marshalCompactNoEscapeHTML(out)
	if err != nil {
		return nil, err
	}
	res.Body = sanitizedBody
	return res, nil
}

func resolveReasoningDirectives(rawMap map[string]json.RawMessage, existingEffortRaw json.RawMessage) (effort string, exclude bool, err error) {
	if len(existingEffortRaw) > 0 && !isJSONNull(existingEffortRaw) {
		var s string
		if err := json.Unmarshal(existingEffortRaw, &s); err != nil {
			return "", false, badRequestErr("INVALID_REQUEST", "reasoning_effort must be a string")
		}
		effort = normalizeReasoningEffort(s)
	}

	var reasoningExcludeSet bool
	var reasoningEnabled *bool
	if rawReasoning, ok := rawMap["reasoning"]; ok && !isJSONNull(rawReasoning) {
		var r struct {
			Effort    string `json:"effort"`
			Enabled   *bool  `json:"enabled"`
			Exclude   *bool  `json:"exclude"`
			MaxTokens *int   `json:"max_tokens"`
		}
		if err := json.Unmarshal(rawReasoning, &r); err != nil {
			return "", false, badRequestErr("INVALID_REQUEST", "reasoning must be a JSON object")
		}
		if r.Exclude != nil {
			exclude = *r.Exclude
			reasoningExcludeSet = true
		}
		reasoningEnabled = r.Enabled
		if strings.TrimSpace(r.Effort) != "" {
			effort = normalizeReasoningEffort(r.Effort)
		} else if r.MaxTokens != nil && *r.MaxTokens > 0 && effort == "" {
			switch {
			case *r.MaxTokens <= 2048:
				effort = "low"
			case *r.MaxTokens <= 8192:
				effort = "medium"
			default:
				effort = "high"
			}
		} else if r.Enabled != nil && effort == "" {
			if *r.Enabled {
				effort = "medium"
			} else {
				effort = "none"
			}
		}
	}

	if rawInc, ok := rawMap["include_reasoning"]; ok && !isJSONNull(rawInc) {
		var inc bool
		if err := json.Unmarshal(rawInc, &inc); err != nil {
			return "", false, badRequestErr("INVALID_REQUEST", "include_reasoning must be a boolean")
		}
		if inc {
			if effort == "" && (reasoningEnabled == nil || *reasoningEnabled) {
				effort = "medium"
			}
		} else if !reasoningExcludeSet {
			exclude = true
		}
	}

	return effort, exclude, nil
}

func normalizeReasoningEffort(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	switch s {
	case "none", "minimal", "low", "medium", "high", "xhigh":
		return s
	default:
		return s
	}
}

func isJSONNull(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}
