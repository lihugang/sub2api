package openrouter

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestSanitizeChatCompletionsRequest_StrictWhitelistAndMappings(t *testing.T) {
	raw := `{
		"model": "gpt-4.1",
		"messages": [{"role": "user", "content": "hi"}],
		"stream": false,
		"tools": [{"type": "function", "function": {"name": "get_weather"}}],
		"tool_choice": "auto",
		"parallel_tool_calls": true,
		"max_tokens": 512,
		"max_completion_tokens": 1024,
		"temperature": 0.7,
		"top_p": 0.9,
		"top_k": 40,
		"min_p": 0.05,
		"top_a": 0.2,
		"repetition_penalty": 1.1,
		"presence_penalty": 0.5,
		"frequency_penalty": 0.3,
		"logit_bias": {"123": 1},
		"logprobs": true,
		"top_logprobs": 3,
		"seed": 42,
		"n": 2,
		"stop": ["END"],
		"verbosity": "high",
		"prediction": {"type": "content", "content": "abc"},
		"provider": {"order": ["OpenAI"]},
		"models": ["a", "b"],
		"route": "fallback",
		"transforms": ["middle-out"],
		"plugins": [{"id": "web"}],
		"user": "u-123",
		"reasoning": {"effort": "high", "exclude": true},
		"include_reasoning": true,
		"usage": {"include": true}
	}`

	res, err := SanitizeChatCompletionsRequest([]byte(raw))
	require.NoError(t, err)
	require.Equal(t, "gpt-4.1", res.Model)
	require.False(t, res.Stream)
	require.True(t, res.HasTools)
	require.True(t, res.IncludeUsage)
	require.True(t, res.ExcludeReasoning)
	require.Equal(t, "high", res.RequestedReasoningEffort)

	var out map[string]any
	require.NoError(t, json.Unmarshal(res.Body, &out))

	// Whitelisted keys preserved
	for _, kept := range []string{
		"model", "messages", "stream", "tools", "tool_choice",
		"parallel_tool_calls", "max_tokens", "max_completion_tokens", "reasoning_effort",
	} {
		require.Contains(t, out, kept, "expected key %s to be preserved", kept)
	}
	require.Equal(t, "high", out["reasoning_effort"])

	// All sampling/generation & non-supported OpenRouter keys stripped
	for _, stripped := range []string{
		"temperature", "top_p", "top_k", "min_p", "top_a", "repetition_penalty",
		"presence_penalty", "frequency_penalty", "logit_bias", "logprobs", "top_logprobs",
		"seed", "n", "stop", "verbosity", "prediction",
		"provider", "models", "route", "transforms", "plugins", "user",
		"reasoning", "include_reasoning", "usage", "response_format",
	} {
		require.NotContains(t, out, stripped, "expected key %s to be stripped", stripped)
	}

	// Headers stripped
	h := http.Header{}
	h.Set("HTTP-Referer", "https://example.com")
	h.Set("X-Title", "MyApp")
	h.Set("Authorization", "Bearer sk-test")
	SanitizeHeaders(h)
	require.Empty(t, h.Get("HTTP-Referer"))
	require.Empty(t, h.Get("X-Title"))
	require.Equal(t, "Bearer sk-test", h.Get("Authorization"))
}

func TestSanitizeChatCompletionsRequest_StreamRules(t *testing.T) {
	// stream: true + json_schema -> 400
	_, err := SanitizeChatCompletionsRequest([]byte(`{
		"model": "gpt-4.1",
		"stream": true,
		"messages": [{"role":"user","content":"x"}],
		"response_format": {
			"type": "json_schema",
			"json_schema": {"name": "s", "schema": {"type": "object"}}
		}
	}`))
	reqErr, ok := IsRequestError(err)
	require.True(t, ok)
	require.Equal(t, http.StatusBadRequest, reqErr.StatusCode)
	require.Equal(t, "STREAMING_STRUCTURED_OUTPUT_UNSUPPORTED", reqErr.Code)

	// stream: true + json_object -> 400
	_, err = SanitizeChatCompletionsRequest([]byte(`{
		"model": "gpt-4.1",
		"stream": true,
		"messages": [{"role":"user","content":"x"}],
		"response_format": {"type": "json_object"}
	}`))
	reqErr, ok = IsRequestError(err)
	require.True(t, ok)
	require.Equal(t, http.StatusBadRequest, reqErr.StatusCode)

	// stream: true + usage.include=true -> injects stream_options.include_usage=true
	res, err := SanitizeChatCompletionsRequest([]byte(`{
		"model": "gpt-4.1",
		"stream": true,
		"messages": [{"role":"user","content":"x"}],
		"usage": {"include": true}
	}`))
	require.NoError(t, err)
	require.True(t, res.Stream)
	require.True(t, res.IncludeUsage)
	var out map[string]any
	require.NoError(t, json.Unmarshal(res.Body, &out))
	so, ok := out["stream_options"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, true, so["include_usage"])
}

func TestExtractJSON_ConservativeLosslessAdversarialSet(t *testing.T) {
	t.Run("lossless_allowed_cases", func(t *testing.T) {
		cases := []struct {
			name   string
			input  string
			expect string
		}{
			{
				name:   "trailing_comma_outside_string",
				input:  `{"a": 1, "b": "keep,}", "c": [1, 2,],}`,
				expect: `{"a":1,"b":"keep,}","c":[1,2]}`,
			},
			{
				name:   "markdown_fence_with_prose",
				input:  "Sure, here is the JSON:\n```json\n{\"name\": \"alice\", \"id\": 9007199254740993}\n```\nDone.",
				expect: `{"name":"alice","id":9007199254740993}`,
			},
			{
				name:   "nested_markdown_fence_inside_string",
				input:  "```json\n{\"code\": \"```py\\nprint(1)\\n```\"}\n```",
				expect: `{"code":"` + "```py\\nprint(1)\\n```" + `"}`,
			},
			{
				name:   "prose_wrapped_single_object",
				input:  "Result:\n{\"ok\":true,\"val\":42}\nThanks!",
				expect: `{"ok":true,"val":42}`,
			},
			{
				name:   "bom_and_whitespace",
				input:  "\uFEFF  \n {\"x\": 10} \t ",
				expect: `{"x":10}`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				v, canon, err := ExtractJSON(tc.input, ParseOptions{})
				require.NoError(t, err)
				require.NotNil(t, v)
				require.Equal(t, tc.expect, string(canon))
			})
		}
	})

	t.Run("semantic_mutation_risk_rejected", func(t *testing.T) {
		cases := []struct {
			name  string
			input string
		}{
			{"truncated_object", `{"name": "alice", "items": [1, 2`},
			{"missing_value", `{"name": "alice", "score": }`},
			{"single_quotes", `{'name': 'alice'}`},
			{"python_literals", `{"ok": True, "err": None, "flag": False}`},
			{"duplicate_keys_root", `{"role": "user", "role": "admin"}`},
			{"duplicate_keys_nested", `{"outer": {"k": 1, "k": 2}}`},
			{"multi_object_ambiguity", `{"a": 1} and {"b": 2}`},
			{"unclosed_markdown_fence", "```json\n{\"a\": 1}\n"},
			{"empty", "   "},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, _, err := ExtractJSON(tc.input, ParseOptions{})
				require.Error(t, err, "case %s must be rejected instead of silently fabricating/mutating", tc.name)
			})
		}
	})
}

func TestSchemaValidation_Exact64BitAndDecimalPrecision(t *testing.T) {
	schemaJSON := `{
		"type": "json_schema",
		"json_schema": {
			"name": "precision_test",
			"schema": {
				"type": "object",
				"required": ["exact_const", "enum_id", "min_id", "max_id", "step_val", "nested_const"],
				"properties": {
					"exact_const": {"const": 9007199254740993},
					"enum_id": {"enum": [9007199254740993, 9007199254740995]},
					"min_id": {"type": "integer", "minimum": 9007199254740993},
					"max_id": {"type": "integer", "maximum": 9007199254740993},
					"step_val": {"type": "number", "multipleOf": 0.1},
					"nested_const": {"const": {"ids": [9007199254740993]}}
				}
			}
		}
	}`
	rf, err := CompileResponseFormat([]byte(schemaJSON))
	require.NoError(t, err)

	// Exact valid sample (including 0.3 multipleOf 0.1 and exact boundary 9007199254740993)
	validInst, err := ParseJSONStrict([]byte(`{
		"exact_const": 9007199254740993,
		"enum_id": 9007199254740993,
		"min_id": 9007199254740993,
		"max_id": 9007199254740993,
		"step_val": 0.3,
		"nested_const": {"ids": [9007199254740993]}
	}`), ParseOptions{})
	require.NoError(t, err)
	res := rf.Validate(validInst)
	require.True(t, res.Valid, "errors: %+v", res.Errors)

	// Adjacent 64-bit integer 9007199254740992 MUST fail const, enum, minimum, nested_const;
	// 9007199254740994 MUST fail maximum; 0.35 MUST fail multipleOf: 0.1.
	badInst, err := ParseJSONStrict([]byte(`{
		"exact_const": 9007199254740992,
		"enum_id": 9007199254740992,
		"min_id": 9007199254740992,
		"max_id": 9007199254740994,
		"step_val": 0.35,
		"nested_const": {"ids": [9007199254740992]}
	}`), ParseOptions{})
	require.NoError(t, err)
	badRes := rf.Validate(badInst)
	require.False(t, badRes.Valid)

	errPaths := make(map[string]string)
	for _, e := range badRes.Errors {
		errPaths[e.InstancePath] = e.Keyword
	}
	require.Equal(t, "const", errPaths["/exact_const"])
	require.Equal(t, "enum", errPaths["/enum_id"])
	require.Equal(t, "minimum", errPaths["/min_id"])
	require.Equal(t, "maximum", errPaths["/max_id"])
	require.Equal(t, "multipleOf", errPaths["/step_val"])
	require.Equal(t, "const", errPaths["/nested_const"])
}

func TestSchemaCompileGates_CyclesFanoutRefsAndUnsupportedCombinators(t *testing.T) {
	rejectCases := []struct {
		name   string
		schema string
	}{
		{
			name:   "duplicate_keys_in_schema",
			schema: `{"type":"json_schema","json_schema":{"name":"dup","schema":{"type":"object","type":"string"}}}`,
		},
		{
			name:   "multipleOf_zero",
			schema: `{"type":"json_schema","json_schema":{"name":"m0","schema":{"type":"number","multipleOf":0}}}`,
		},
		{
			name:   "multipleOf_negative",
			schema: `{"type":"json_schema","json_schema":{"name":"mneg","schema":{"type":"number","multipleOf":-0.5}}}`,
		},
		{
			name:   "remote_ref",
			schema: `{"type":"json_schema","json_schema":{"name":"rem","schema":{"$ref":"https://evil.example/schema.json"}}}`,
		},
		{
			name:   "dynamic_ref",
			schema: `{"type":"json_schema","json_schema":{"name":"dyn","schema":{"$dynamicRef":"#meta"}}}`,
		},
		{
			name:   "unguarded_self_cycle",
			schema: `{"type":"json_schema","json_schema":{"name":"cyc","schema":{"$defs":{"A":{"$ref":"#/$defs/A"}},"$ref":"#/$defs/A"}}}`,
		},
		{
			name:   "unguarded_anyof_cycle",
			schema: `{"type":"json_schema","json_schema":{"name":"cyc2","schema":{"$defs":{"A":{"anyOf":[{"$ref":"#/$defs/A"},{"type":"string"}]}},"$ref":"#/$defs/A"}}}`,
		},
		{
			name:   "high_precision_inside_not",
			schema: `{"type":"json_schema","json_schema":{"name":"not_hp","schema":{"not":{"const":9007199254740993}}}}`,
		},
		{
			name:   "high_precision_multipleOf_inside_if",
			schema: `{"type":"json_schema","json_schema":{"name":"if_hp","schema":{"if":{"multipleOf":0.1},"then":{"type":"number"}}}}`,
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := CompileResponseFormat([]byte(tc.schema))
			reqErr, ok := IsRequestError(err)
			require.True(t, ok, "expected RequestError for %s, got %v", tc.name, err)
			require.Equal(t, http.StatusBadRequest, reqErr.StatusCode)
		})
	}

	// Over-budget nested combinator fanout (4^5 = 1024 > 256)
	fanout := `{"type":"string"}`
	for i := 0; i < 5; i++ {
		fanout = `{"anyOf":[` + fanout + `,` + fanout + `,` + fanout + `,` + fanout + `]}`
	}
	_, err := CompileResponseFormat([]byte(`{"type":"json_schema","json_schema":{"name":"blowup","schema":` + fanout + `}}`))
	reqErr, ok := IsRequestError(err)
	require.True(t, ok)
	require.Equal(t, http.StatusBadRequest, reqErr.StatusCode)

	// Guarded structural recursion (linked list) MUST be allowed and validate properly!
	recSchema := `{
		"type": "json_schema",
		"json_schema": {
			"name": "linked_list",
			"schema": {
				"$defs": {
					"Node": {
						"type": "object",
						"required": ["val"],
						"properties": {
							"val": {"type": "integer"},
							"next": {"$ref": "#/$defs/Node"}
						}
					}
				},
				"$ref": "#/$defs/Node"
			}
		}
	}`
	rf, err := CompileResponseFormat([]byte(recSchema))
	require.NoError(t, err)

	goodList, err := ParseJSONStrict([]byte(`{"val":1,"next":{"val":2,"next":{"val":3}}}`), ParseOptions{})
	require.NoError(t, err)
	require.True(t, rf.Validate(goodList).Valid)

	badList, err := ParseJSONStrict([]byte(`{"val":1,"next":{"val":2,"next":{"val":"oops"}}}`), ParseOptions{})
	require.NoError(t, err)
	badRes := rf.Validate(badList)
	require.False(t, badRes.Valid)
	require.Len(t, badRes.Errors, 1)
	require.Equal(t, "/next/next/val", badRes.Errors[0].InstancePath)
}

func TestScopedMergePatch_PathProtectionAndNullableFallback(t *testing.T) {
	// Schema with nested object, array, and a required nullable field.
	schemaJSON := `{
		"type": "json_schema",
		"json_schema": {
			"name": "order",
			"schema": {
				"type": "object",
				"required": ["id", "customer", "items"],
				"properties": {
					"id": {"type": "integer"},
					"customer": {
						"type": "object",
						"required": ["name", "age"],
						"properties": {
							"name": {"type": "string"},
							"age": {"type": "integer", "minimum": 18}
						}
					},
					"items": {
						"type": "array",
						"items": {
							"type": "object",
							"required": ["sku", "price"],
							"properties": {
								"sku": {"type": "string"},
								"price": {"type": "number", "minimum": 1}
							}
						}
					}
				}
			}
		}
	}`
	rf, err := CompileResponseFormat([]byte(schemaJSON))
	require.NoError(t, err)

	base, err := ParseJSONStrict([]byte(`{
		"id": 9007199254740993,
		"customer": {"name": "Alice", "age": 12},
		"items": [{"sku": "A", "price": 10}, {"sku": "B", "price": -5}]
	}`), ParseOptions{})
	require.NoError(t, err)

	valRes := rf.Validate(base)
	require.False(t, valRes.Valid)
	canPatch, allowed := valRes.CanUseIncrementalPatch(base, rf.RootType == "object")
	require.True(t, canPatch)
	require.ElementsMatch(t, []string{"/customer/age", "/items"}, allowed)

	// Out-of-scope patch attempting to alter untouched /id MUST be rejected even though
	// the patch alone could produce a valid object!
	roguePatch, err := ParseJSONStrict([]byte(`{
		"id": 1,
		"customer": {"age": 25},
		"items": [{"sku": "A", "price": 10}, {"sku": "B", "price": 5}]
	}`), ParseOptions{})
	require.NoError(t, err)
	_, err = ApplyScopedMergePatch(base, roguePatch, allowed)
	require.ErrorIs(t, err, ErrPatchOutOfScope)

	// Scoped patch fixing only /customer/age and /items succeeds and preserves /id=9007199254740993 & /customer/name="Alice".
	goodPatch, err := ParseJSONStrict([]byte(`{
		"customer": {"age": 25},
		"items": [{"sku": "A", "price": 10}, {"sku": "B", "price": 5}]
	}`), ParseOptions{})
	require.NoError(t, err)
	merged, err := ApplyScopedMergePatch(base, goodPatch, allowed)
	require.NoError(t, err)
	require.True(t, rf.Validate(merged).Valid)
	canon, err := merged.MarshalBytes()
	require.NoError(t, err)
	require.Contains(t, string(canon), `"id":9007199254740993`)
	require.Contains(t, string(canon), `"name":"Alice"`)

	// Strict RFC 7396 null deletes key
	delPatch, err := ParseJSONStrict([]byte(`{"extra": null}`), ParseOptions{})
	require.NoError(t, err)
	baseWithExtra, err := ParseJSONStrict([]byte(`{"keep": 1, "extra": 2}`), ParseOptions{})
	require.NoError(t, err)
	afterDel, err := ApplyScopedMergePatch(baseWithExtra, delPatch, []string{"/extra"})
	require.NoError(t, err)
	_, stillThere := afterDel.Get("extra")
	require.False(t, stillThere)

	// Required nullable field missing -> MUST switch to full regeneration (cannot write null in RFC 7396)
	nullableSchema := `{
		"type": "json_schema",
		"json_schema": {
			"name": "nullable_req",
			"schema": {
				"type": "object",
				"required": ["note"],
				"properties": {
					"note": {"type": ["string", "null"]}
				}
			}
		}
	}`
	rfNull, err := CompileResponseFormat([]byte(nullableSchema))
	require.NoError(t, err)
	emptyObj, err := ParseJSONStrict([]byte(`{}`), ParseOptions{})
	require.NoError(t, err)
	nullValRes := rfNull.Validate(emptyObj)
	require.False(t, nullValRes.Valid)
	require.True(t, nullValRes.Errors[0].RequiresNullWrite)
	canPatchNull, _ := nullValRes.CanUseIncrementalPatch(emptyObj, true)
	require.False(t, canPatchNull)
}

func TestClassifyResponseAndPublicUsageProjection(t *testing.T) {
	// Refusal -> ClassRefusal
	parsed, err := ClassifyChatCompletionResponse([]byte(`{
		"choices": [{"finish_reason":"stop","message":{"role":"assistant","content":null,"refusal":"I cannot help with that."}}]
	}`))
	require.NoError(t, err)
	require.Equal(t, ClassRefusal, parsed.Classification)

	// content_filter WITH partial text -> ClassContentFilter
	parsedCF, err := ClassifyChatCompletionResponse([]byte(`{
		"choices": [{"finish_reason":"content_filter","message":{"role":"assistant","content":"{\"partial\":1"}}]
	}`))
	require.NoError(t, err)
	require.Equal(t, ClassContentFilter, parsedCF.Classification)

	// tool_calls -> ClassToolCalls
	parsedTC, err := ClassifyChatCompletionResponse([]byte(`{
		"choices": [{"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]}}]
	}`))
	require.NoError(t, err)
	require.Equal(t, ClassToolCalls, parsedTC.Classification)

	// Public usage projection strips upstream cost/internal fields and sums 8-scale decimals cleanly
	acc := &UsageAccumulator{}
	acc.AddRawUsage(map[string]any{
		"prompt_tokens":           json.Number("100"),
		"completion_tokens":       json.Number("20"),
		"total_tokens":            json.Number("120"),
		"cost":                    json.Number("99.99"),
		"total_cost":              json.Number("88.88"),
		"account_rate_multiplier": json.Number("0.5"),
		"account_stats_cost":      json.Number("44.44"),
		"total_account_cost":      json.Number("44.44"),
	})
	acc.AddActualCost(decimal.RequireFromString("0.000078125")) // rounds to 0.00007813
	acc.AddRawUsage(map[string]any{
		"prompt_tokens":     json.Number("50"),
		"completion_tokens": json.Number("10"),
		"total_tokens":      json.Number("60"),
	})
	acc.AddActualCost(decimal.RequireFromString("0.000000004")) // rounds to 0

	respBody := []byte(`{
		"id":"cmpl-1",
		"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"{\"ok\":true}","reasoning_content":"step 1"}}],
		"usage":{"prompt_tokens":50,"completion_tokens":10,"total_tokens":60,"cost":9.99,"total_cost":8.88,"account_stats_cost":4.44}
	}`)

	transformed, err := TransformChatCompletionResponse(respBody, ResponseTransformOptions{
		ExcludeReasoning: false,
		IncludeUsage:     true,
		AggregatedUsage:  acc,
	})
	require.NoError(t, err)
	var out map[string]any
	dec := json.NewDecoder(strings.NewReader(string(transformed)))
	dec.UseNumber()
	require.NoError(t, dec.Decode(&out))

	// reasoning mirrored
	ch0 := out["choices"].([]any)[0].(map[string]any)
	msg0 := ch0["message"].(map[string]any)
	require.Equal(t, "step 1", msg0["reasoning"])

	// usage strictly whitelisted with exact 8-scale cost
	u := out["usage"].(map[string]any)
	require.Equal(t, json.Number("150"), u["prompt_tokens"])
	require.Equal(t, json.Number("30"), u["completion_tokens"])
	require.Equal(t, json.Number("180"), u["total_tokens"])
	require.Equal(t, json.Number("0.00007813"), u["cost"])
	require.NotContains(t, u, "total_cost")
	require.NotContains(t, u, "account_rate_multiplier")
	require.NotContains(t, u, "account_stats_cost")
	require.NotContains(t, u, "total_account_cost")

	// When ExcludeReasoning=true and IncludeUsage=false, reasoning & cost are stripped!
	transformedHidden, err := TransformChatCompletionResponse(respBody, ResponseTransformOptions{
		ExcludeReasoning: true,
		IncludeUsage:     false,
	})
	require.NoError(t, err)
	var outHidden map[string]any
	require.NoError(t, json.Unmarshal(transformedHidden, &outHidden))
	msgHidden := outHidden["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	require.NotContains(t, msgHidden, "reasoning")
	require.NotContains(t, msgHidden, "reasoning_content")
	uHidden := outHidden["usage"].(map[string]any)
	require.NotContains(t, uHidden, "cost")
	require.NotContains(t, uHidden, "total_cost")
}

func TestPromptInjectionAndAppendOnlyRepair(t *testing.T) {
	rf, err := CompileResponseFormat([]byte(`{
		"type":"json_schema",
		"json_schema":{"name":"item","schema":{"type":"object","required":["a"],"properties":{"a":{"type":"integer"}}}}
	}`))
	require.NoError(t, err)

	req := []byte(`{"model":"gpt-4.1","messages":[{"role":"system","content":"Base prompt"},{"role":"user","content":"Give item"}]}`)
	injected, err := InjectStructuredOutputPrompt(req, rf)
	require.NoError(t, err)

	var m1 struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(injected, &m1))
	require.Len(t, m1.Messages, 2)
	require.Equal(t, "system", m1.Messages[0].Role)
	require.True(t, strings.HasPrefix(m1.Messages[0].Content, "Base prompt\n\n"))
	require.Contains(t, m1.Messages[0].Content, `"required":["a"]`)

	// Append repair turn MUST NOT modify messages[0] or messages[1]
	repaired, err := AppendRepairTurn(injected, `{"a":"bad"}`, "validation failed", &ValidationResult{
		Errors: []ValidationError{{InstancePath: "/a", Keyword: "type", Message: "expected integer", Localizable: true}},
	}, RepairModePatch, []string{"/a"})
	require.NoError(t, err)

	var m2 struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(repaired, &m2))
	require.Len(t, m2.Messages, 4)
	require.Equal(t, m1.Messages[0], m2.Messages[0])
	require.Equal(t, m1.Messages[1], m2.Messages[1])
	require.Equal(t, "assistant", m2.Messages[2].Role)
	require.Equal(t, `{"a":"bad"}`, m2.Messages[2].Content)
	require.Equal(t, "user", m2.Messages[3].Role)
	require.Contains(t, m2.Messages[3].Content, "RFC 7396")
	require.Contains(t, m2.Messages[3].Content, "/a")
}

// ============================================================================
// R1-4: Shared sibling Schema combinator semantics (patternProperties + additionalProperties,
// properties + unevaluatedProperties, anyOf + unevaluatedProperties, high-precision gate)
// ============================================================================

func TestSchemaCombinatorSiblingSemantics_R1_4(t *testing.T) {
	t.Run("patternProperties_with_additionalProperties_false", func(t *testing.T) {
		rf, err := CompileResponseFormat([]byte(`{
			"type":"json_schema",
			"json_schema":{
				"name":"tagged",
				"schema":{
					"type":"object",
					"properties":{"id":{"type":"integer"}},
					"patternProperties":{"^tag_":{"type":"string"}},
					"additionalProperties":false
				}
			}
		}`))
		require.NoError(t, err)

		// Valid: matches patternProperties ^tag_ and must NOT be rejected as additional property
		astOK, err := ParseJSONStrict([]byte(`{"id":1,"tag_name":"ok","tag_env":"prod"}`), ParseOptions{})
		require.NoError(t, err)
		resOK := rf.Validate(astOK)
		require.True(t, resOK.Valid, "expected valid, got errors: %+v", resOK.Errors)

		// Invalid: matches ^tag_ but wrong type (integer instead of string)
		astBadVal, err := ParseJSONStrict([]byte(`{"tag_name":123}`), ParseOptions{})
		require.NoError(t, err)
		resBadVal := rf.Validate(astBadVal)
		require.False(t, resBadVal.Valid)
		require.Equal(t, "/tag_name", resBadVal.Errors[0].InstancePath)

		// Invalid: matches neither properties nor patternProperties
		astExtra, err := ParseJSONStrict([]byte(`{"tag_name":"ok","other":"nope"}`), ParseOptions{})
		require.NoError(t, err)
		resExtra := rf.Validate(astExtra)
		require.False(t, resExtra.Valid)
		require.Equal(t, "/other", resExtra.Errors[0].InstancePath)
		require.Equal(t, "additionalProperties", resExtra.Errors[0].Keyword)
	})

	t.Run("patternProperties_exact_64bit_integer_precision", func(t *testing.T) {
		rf, err := CompileResponseFormat([]byte(`{
			"type":"json_schema",
			"json_schema":{
				"name":"exact_pattern",
				"schema":{
					"type":"object",
					"patternProperties":{"^id_":{"const":9007199254740993}},
					"additionalProperties":false
				}
			}
		}`))
		require.NoError(t, err)

		astMatch, _ := ParseJSONStrict([]byte(`{"id_a":9007199254740993}`), ParseOptions{})
		require.True(t, rf.Validate(astMatch).Valid)

		astNeighbor, _ := ParseJSONStrict([]byte(`{"id_a":9007199254740992}`), ParseOptions{})
		require.False(t, rf.Validate(astNeighbor).Valid)
	})

	t.Run("properties_with_unevaluatedProperties_false", func(t *testing.T) {
		rf, err := CompileResponseFormat([]byte(`{
			"type":"json_schema",
			"json_schema":{
				"name":"uneval",
				"schema":{
					"type":"object",
					"properties":{"name":{"type":"string"}},
					"required":["name"],
					"unevaluatedProperties":false
				}
			}
		}`))
		require.NoError(t, err)

		// Valid: "name" is evaluated by properties and must NOT be rejected by unevaluatedProperties
		astOK, err := ParseJSONStrict([]byte(`{"name":"ok"}`), ParseOptions{})
		require.NoError(t, err)
		resOK := rf.Validate(astOK)
		require.True(t, resOK.Valid, "expected valid, got errors: %+v", resOK.Errors)

		// Invalid: "extra" is unevaluated
		astExtra, err := ParseJSONStrict([]byte(`{"name":"ok","extra":1}`), ParseOptions{})
		require.NoError(t, err)
		require.False(t, rf.Validate(astExtra).Valid)
	})

	t.Run("anyOf_discriminator_with_unevaluatedProperties_false", func(t *testing.T) {
		rf, err := CompileResponseFormat([]byte(`{
			"type":"json_schema",
			"json_schema":{
				"name":"discriminated",
				"schema":{
					"type":"object",
					"anyOf":[
						{"properties":{"kind":{"const":"a"},"aVal":{"type":"string"}},"required":["kind","aVal"]},
						{"properties":{"kind":{"const":"b"},"bVal":{"type":"integer"}},"required":["kind","bVal"]}
					],
					"unevaluatedProperties":false
				}
			}
		}`))
		require.NoError(t, err)

		astA, _ := ParseJSONStrict([]byte(`{"kind":"a","aVal":"hello"}`), ParseOptions{})
		require.True(t, rf.Validate(astA).Valid)

		// Cross-branch field must be rejected as unevaluated
		astCross, _ := ParseJSONStrict([]byte(`{"kind":"a","aVal":"hello","bVal":42}`), ParseOptions{})
		require.False(t, rf.Validate(astCross).Valid)
	})

	t.Run("unevaluatedProperties_with_high_precision_anyOf_fails_closed_400", func(t *testing.T) {
		_, err := CompileResponseFormat([]byte(`{
			"type":"json_schema",
			"json_schema":{
				"name":"hp_uneval",
				"schema":{
					"type":"object",
					"anyOf":[
						{"properties":{"id":{"const":9007199254740993},"a":{"type":"string"}}},
						{"properties":{"id":{"const":9007199254740992},"b":{"type":"string"}}}
					],
					"unevaluatedProperties":false
				}
			}
		}`))
		require.Error(t, err)
		reqErr, ok := IsRequestError(err)
		require.True(t, ok)
		require.Equal(t, 400, reqErr.StatusCode)
	})
}

// ============================================================================
// R1-5: Lossless JSON extraction (outside-fence ambiguity & solitary commas)
// ============================================================================

func TestExtractJSON_FenceAmbiguityAndSolitaryCommas_R1_5(t *testing.T) {
	t.Run("bare_json_before_fenced_json_is_ambiguous", func(t *testing.T) {
		raw := "First draft: {\"name\":\"A\"}\n\n```json\n{\"name\":\"B\"}\n```"
		_, _, err := ExtractJSON(raw, ParseOptions{})
		require.ErrorIs(t, err, ErrExtractAmbiguous)
	})

	t.Run("fenced_json_followed_by_bare_json_is_ambiguous", func(t *testing.T) {
		raw := "```json\n{\"name\":\"A\"}\n```\nAlternative: {\"name\":\"B\"}"
		_, _, err := ExtractJSON(raw, ParseOptions{})
		require.ErrorIs(t, err, ErrExtractAmbiguous)
	})

	t.Run("normal_prose_around_single_fence_succeeds", func(t *testing.T) {
		raw := "Here is the final answer [see notes]:\n```json\n{\"name\":\"B\",\"items\":[1,2,]}\n```\nHope this helps!"
		ast, canon, err := ExtractJSON(raw, ParseOptions{})
		require.NoError(t, err)
		require.Equal(t, JSONObject, ast.Kind)
		require.Equal(t, `{"name":"B","items":[1,2]}`, string(canon))
	})

	t.Run("solitary_and_malformed_commas_rejected", func(t *testing.T) {
		for _, bad := range []string{
			`{,}`,
			`[,]`,
			`{ , }`,
			`[ , ]`,
			`{"a":,}`,
			`[1,,]`,
			`{"a":1,,}`,
		} {
			_, _, err := ExtractJSON(bad, ParseOptions{})
			require.Error(t, err, "malformed comma input %q must be rejected", bad)
		}
	})

	t.Run("valid_trailing_commas_after_all_json_value_types_accepted", func(t *testing.T) {
		raw := `{"s":"ok","n":42,"t":true,"f":false,"z":null,"arr":[1,{"k":"v",},],}`
		_, canon, err := ExtractJSON(raw, ParseOptions{})
		require.NoError(t, err)
		require.Equal(t, `{"s":"ok","n":42,"t":true,"f":false,"z":null,"arr":[1,{"k":"v"}]}`, string(canon))
	})
}

// ============================================================================
// R2-4: Full schema nullability check (allOf, $ref, conditional, empty schema)
// ============================================================================

func TestSchemaNullability_AllOfRefConditionalFullRegen_R2_4(t *testing.T) {
	t.Run("allOf_type_null_required_forces_full_regen", func(t *testing.T) {
		rf, err := CompileResponseFormat([]byte(`{
			"type":"json_schema",
			"json_schema":{
				"name":"allof_null",
				"schema":{
					"type":"object",
					"required":["x"],
					"properties":{"x":{"allOf":[{"type":"null"}]}}
				}
			}
		}`))
		require.NoError(t, err)

		// Verify {"x":null} is genuinely valid against this schema
		validAST, _ := ParseJSONStrict([]byte(`{"x":null}`), ParseOptions{})
		require.True(t, rf.Validate(validAST).Valid)

		// Missing required x must NOT choose RFC 7396 incremental patch (cannot write null)
		missingAST, _ := ParseJSONStrict([]byte(`{}`), ParseOptions{})
		valRes := rf.Validate(missingAST)
		require.False(t, valRes.Valid)
		canPatch, paths := valRes.CanUseIncrementalPatch(missingAST, true)
		require.False(t, canPatch, "allOf nullable required field must fall back to full regeneration")
		require.Empty(t, paths)
	})

	t.Run("allOf_with_ref_nullable_forces_full_regen", func(t *testing.T) {
		rf, err := CompileResponseFormat([]byte(`{
			"type":"json_schema",
			"json_schema":{
				"name":"allof_ref_null",
				"schema":{
					"$defs":{"MaybeStr":{"type":["string","null"]}},
					"type":"object",
					"required":["note"],
					"properties":{"note":{"allOf":[{"$ref":"#/$defs/MaybeStr"}]}}
				}
			}
		}`))
		require.NoError(t, err)

		missingAST, _ := ParseJSONStrict([]byte(`{}`), ParseOptions{})
		canPatch, _ := rf.Validate(missingAST).CanUseIncrementalPatch(missingAST, true)
		require.False(t, canPatch)

		invalidAST, _ := ParseJSONStrict([]byte(`{"note":123}`), ParseOptions{})
		canPatch2, _ := rf.Validate(invalidAST).CanUseIncrementalPatch(invalidAST, true)
		require.False(t, canPatch2)
	})

	t.Run("conditional_if_then_else_nullable_and_object_level_allOf_nullable_force_full_regen", func(t *testing.T) {
		// Property-level if/then/else that accepts null
		rfPropCond, err := CompileResponseFormat([]byte(`{
			"type":"json_schema",
			"json_schema":{
				"name":"prop_cond_null",
				"schema":{
					"type":"object",
					"required":["x"],
					"properties":{
						"x":{"if":{"type":"string"},"then":{"minLength":2},"else":{"type":"null"}}
					}
				}
			}
		}`))
		require.NoError(t, err)
		nullAST, _ := ParseJSONStrict([]byte(`{"x":null}`), ParseOptions{})
		require.True(t, rfPropCond.Validate(nullAST).Valid)
		emptyAST, _ := ParseJSONStrict([]byte(`{}`), ParseOptions{})
		canPatch, _ := rfPropCond.Validate(emptyAST).CanUseIncrementalPatch(emptyAST, true)
		require.False(t, canPatch)

		// Object-level required with property defined inside allOf as nullable
		rfObjAllOf, err := CompileResponseFormat([]byte(`{
			"type":"json_schema",
			"json_schema":{
				"name":"obj_allof_null",
				"schema":{
					"type":"object",
					"required":["x"],
					"allOf":[{"properties":{"x":{"type":["string","null"]}}}]
				}
			}
		}`))
		require.NoError(t, err)
		canPatchObj, _ := rfObjAllOf.Validate(emptyAST).CanUseIncrementalPatch(emptyAST, true)
		require.False(t, canPatchObj)
	})

	t.Run("allOf_intersection_excluding_null_still_allows_incremental_patch", func(t *testing.T) {
		rf, err := CompileResponseFormat([]byte(`{
			"type":"json_schema",
			"json_schema":{
				"name":"allof_non_null",
				"schema":{
					"type":"object",
					"required":["a","b"],
					"properties":{
						"a":{"type":"string"},
						"b":{"allOf":[{"type":["string","null"]},{"type":"string"}]}
					}
				}
			}
		}`))
		require.NoError(t, err)
		partialAST, _ := ParseJSONStrict([]byte(`{"a":"ok"}`), ParseOptions{})
		valRes := rf.Validate(partialAST)
		require.False(t, valRes.Valid)
		canPatch, paths := valRes.CanUseIncrementalPatch(partialAST, true)
		require.True(t, canPatch, "intersection that excludes null should still use incremental patch")
		require.Equal(t, []string{"/b"}, paths)
	})
}

// ============================================================================
// R2-5: Budgeted response transformation with reasoning_content mirroring
// ============================================================================

func TestTransformChatCompletionResponse_BudgetedReasoningMirror_R2_5(t *testing.T) {
	reasoning := strings.Repeat("r", 2048)
	raw := []byte(`{"id":"chatcmpl-1","object":"chat.completion","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ok","reasoning_content":"` + reasoning + `"}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)

	var cur, peak int64
	out, err := TransformChatCompletionResponse(raw, ResponseTransformOptions{
		ExcludeReasoning: false,
		IncludeUsage:     false,
		ReserveBytes: func(n int64) error {
			cur += n
			if cur > peak {
				peak = cur
			}
			return nil
		},
		ReleaseBytes: func(n int64) {
			cur -= n
		},
	})
	require.NoError(t, err)
	require.Greater(t, len(out), len(raw)+2000, "mirrored reasoning should nearly double payload size")
	require.GreaterOrEqual(t, peak, int64(len(raw)+len(out)), "peak reservation must cover both decode working memory and mirrored output")
	require.Equal(t, int64(len(out)), cur, "retained reservation after transform must match exact serialized output length")

	// Reject when remaining budget is below mirrored output + decode work (e.g. old underestimate len(raw)+512)
	errBudget := errors.New("budget exhausted")
	var used int64
	limit := int64(len(raw)) + 512
	_, err = TransformChatCompletionResponse(raw, ResponseTransformOptions{
		ExcludeReasoning: false,
		ReserveBytes: func(n int64) error {
			if used+n > limit {
				return errBudget
			}
			used += n
			return nil
		},
		ReleaseBytes: func(n int64) {
			used -= n
		},
	})
	require.ErrorIs(t, err, errBudget)
	require.Equal(t, int64(0), used, "failed transform must release all transient reservations")
}

// ============================================================================
// R3-3: Nullable required fields via patternProperties / additionalProperties
// and non-blocking AST/extractor/schema compile-time guards
// ============================================================================

func hasRequiresNullWrite(res *ValidationResult) bool {
	if res == nil {
		return false
	}
	for _, e := range res.Errors {
		if e.RequiresNullWrite {
			return true
		}
	}
	return false
}

func TestNullableRequiredViaPatternAndAdditionalProperties_R3_3(t *testing.T) {
	t.Run("patternProperties_invalid_existing_required_null_switches_to_full_regen", func(t *testing.T) {
		rf, err := CompileResponseFormat([]byte(`{
			"type":"json_schema",
			"json_schema":{
				"name":"pattern_null",
				"schema":{
					"type":"object",
					"required":["v"],
					"patternProperties":{
						"^v$":{"enum":[null]}
					}
				}
			}
		}`))
		require.NoError(t, err)
		inst, err := ParseJSONStrict([]byte(`{"v":"invalid"}`), ParseOptions{})
		require.NoError(t, err)
		valRes := rf.Validate(inst)
		require.False(t, valRes.Valid)
		require.True(t, hasRequiresNullWrite(valRes), "required field constrained by patternProperties allowing null must set RequiresNullWrite")
		canPatch, _ := valRes.CanUseIncrementalPatch(inst, true)
		require.False(t, canPatch, "RFC 7396 cannot write null to a required key without deleting it")
	})

	t.Run("additionalProperties_invalid_existing_required_null_switches_to_full_regen", func(t *testing.T) {
		rf, err := CompileResponseFormat([]byte(`{
			"type":"json_schema",
			"json_schema":{
				"name":"addprops_null",
				"schema":{
					"type":"object",
					"required":["v"],
					"additionalProperties":{"enum":[null]}
				}
			}
		}`))
		require.NoError(t, err)
		inst, err := ParseJSONStrict([]byte(`{"v":"invalid"}`), ParseOptions{})
		require.NoError(t, err)
		valRes := rf.Validate(inst)
		require.False(t, valRes.Valid)
		require.True(t, hasRequiresNullWrite(valRes), "required field constrained by additionalProperties allowing null must set RequiresNullWrite")
		canPatch, _ := valRes.CanUseIncrementalPatch(inst, true)
		require.False(t, canPatch)
	})

	t.Run("allOf_split_required_and_patternProperties_null_switches_to_full_regen", func(t *testing.T) {
		rf, err := CompileResponseFormat([]byte(`{
			"type":"json_schema",
			"json_schema":{
				"name":"allof_split_pattern_null",
				"schema":{
					"type":"object",
					"allOf":[
						{"required":["v"]},
						{"patternProperties":{"^v$":{"type":["string","null"],"minLength":3}}}
					]
				}
			}
		}`))
		require.NoError(t, err)
		inst, err := ParseJSONStrict([]byte(`{"v":"x"}`), ParseOptions{})
		require.NoError(t, err)
		valRes := rf.Validate(inst)
		require.False(t, valRes.Valid)
		require.True(t, hasRequiresNullWrite(valRes))
		canPatch, _ := valRes.CanUseIncrementalPatch(inst, true)
		require.False(t, canPatch)
	})

	t.Run("additionalProperties_false_unexpected_key_still_allows_incremental_patch", func(t *testing.T) {
		rf, err := CompileResponseFormat([]byte(`{
			"type":"json_schema",
			"json_schema":{
				"name":"addprops_false",
				"schema":{
					"type":"object",
					"required":["ok"],
					"properties":{"ok":{"type":"string"}},
					"additionalProperties":false
				}
			}
		}`))
		require.NoError(t, err)
		inst, err := ParseJSONStrict([]byte(`{"ok":"yes","extra":123}`), ParseOptions{})
		require.NoError(t, err)
		valRes := rf.Validate(inst)
		require.False(t, valRes.Valid)
		require.False(t, hasRequiresNullWrite(valRes))
		canPatch, paths := valRes.CanUseIncrementalPatch(inst, true)
		require.True(t, canPatch)
		require.Equal(t, []string{"/extra"}, paths)
	})
}

func TestStrictSurrogatesAdjacentScalarsAndSchemaCompileValidation(t *testing.T) {
	t.Run("utf16_surrogate_handling", func(t *testing.T) {
		// Valid surrogate pair decodes cleanly.
		okVal, err := ParseJSONStrict([]byte(`{"emoji":"\uD83D\uDE00"}`), ParseOptions{})
		require.NoError(t, err)
		emoji, ok := okVal.Get("emoji")
		require.True(t, ok)
		require.Equal(t, "😀", emoji.Str)

		// Broken surrogate followed by valid escape must NOT silently swallow 'a' or replace with U+FFFD.
		for _, sample := range []string{
			`{"x":"\ud800\u0061"}`,
			`{"x":"\ud800"}`,
			`{"x":"\udc00"}`,
			`{"x":"\ud800\ud800"}`,
		} {
			_, err := ParseJSONStrict([]byte(sample), ParseOptions{})
			require.ErrorIs(t, err, ErrJSONInvalidSyntax, "sample=%s", sample)
		}
	})

	t.Run("adjacent_standalone_json_scalars_rejected_while_prose_allowed", func(t *testing.T) {
		for _, sample := range []string{
			`{} null`,
			`null {}`,
			`{"a":1} true`,
			`{"a":1} 42`,
			`{"a":1} "extra"`,
		} {
			_, _, err := ExtractJSON(sample, ParseOptions{})
			require.ErrorIs(t, err, ErrExtractAmbiguous, "sample=%s", sample)
		}

		// Genuine surrounding prose remains accepted.
		ast, _, err := ExtractJSON("Here is the JSON:\n{\"a\": 1}\nHope this helps!", ParseOptions{})
		require.NoError(t, err)
		require.Equal(t, JSONObject, ast.Kind)
	})

	t.Run("compile_time_rejects_invalid_type_and_negative_length_keywords", func(t *testing.T) {
		_, err := CompileResponseFormat([]byte(`{
			"type":"json_schema",
			"json_schema":{"name":"typo_type","schema":{"type":"object","properties":{"x":{"type":"integre"}}}}
		}`))
		require.Error(t, err)
		reqErr, ok := IsRequestError(err)
		require.True(t, ok)
		require.Equal(t, 400, reqErr.StatusCode)

		_, err = CompileResponseFormat([]byte(`{
			"type":"json_schema",
			"json_schema":{"name":"neg_minlen","schema":{"type":"object","properties":{"x":{"type":"string","minLength":-1}}}}
		}`))
		require.Error(t, err)
		reqErr, ok = IsRequestError(err)
		require.True(t, ok)
		require.Equal(t, 400, reqErr.StatusCode)
	})
}
