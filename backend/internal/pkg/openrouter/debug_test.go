package openrouter

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

func TestCompactAndTruncateDebugPayload_UTF8AndBase64(t *testing.T) {
	t.Run("truncates UTF-8 safely at 512 KiB boundary", func(t *testing.T) {
		// Multi-byte Chinese characters (3 bytes each)
		input := strings.Repeat("你", 200000) // 600,000 bytes > 512 KiB
		out, truncated := CompactAndTruncateDebugPayload([]byte(input), DefaultDebugPayloadMaxBytes)
		require.True(t, truncated)
		require.LessOrEqual(t, len(out), DefaultDebugPayloadMaxBytes)
		require.True(t, utf8.ValidString(out), "truncated string must stay valid UTF-8")
	})

	t.Run("replaces data URI base64 with placeholder", func(t *testing.T) {
		b64 := strings.Repeat("A", 1024)
		raw := `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + b64 + `"}}]}]}`
		out, truncated := CompactAndTruncateDebugPayload([]byte(raw), DefaultDebugPayloadMaxBytes)
		require.False(t, truncated)
		require.NotContains(t, out, b64)
		require.Contains(t, out, "[omitted base64 image/png:")
	})

	t.Run("replaces Anthropic source base64 and Gemini inlineData", func(t *testing.T) {
		b64 := strings.Repeat("B", 512)
		raw := `{"anthropic":{"type":"base64","media_type":"image/jpeg","data":"` + b64 + `"},"gemini":{"inlineData":{"mimeType":"image/webp","data":"` + b64 + `"}}}`
		out, truncated := CompactAndTruncateDebugPayload([]byte(raw), DefaultDebugPayloadMaxBytes)
		require.False(t, truncated)
		require.NotContains(t, out, b64)
		require.Contains(t, out, "[omitted base64 image/jpeg:")
		require.Contains(t, out, "[omitted base64 image/webp:")
	})
}

func TestDebugCaptureBudget_SaturationAndZeroLeak(t *testing.T) {
	budget := NewDebugCaptureBudget(1024)

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			scope := budget.NewScope()
			defer scope.ReleaseAll()

			payload := []byte(strings.Repeat("x", 300))
			text, trunc := CapturePayloadWithBudget(scope, payload, 512)
			if text == "" {
				require.True(t, trunc, "exhausted budget must degrade with truncated=true")
			}
			// Simulate async transfer on half of workers
			transferred := scope.TransferAll()
			if transferred != nil {
				transferred.ReleaseAll()
			}
		}()
	}
	wg.Wait()
	require.Equal(t, int64(0), budget.Used(), "budget must return to exactly 0 bytes with no leaks")
}

func TestStreamResponseAssembler_AssemblesAndRespectsBudget(t *testing.T) {
	t.Run("assembles content, reasoning, tool_calls, and usage", func(t *testing.T) {
		budget := NewDebugCaptureBudget(1024 * 1024)
		scope := budget.NewScope()
		defer scope.ReleaseAll()

		asm := NewStreamResponseAssembler(scope, DefaultDebugPayloadMaxBytes)
		asm.WriteChunk([]byte("data: {\"id\":\"chatcmpl-1\",\"created\":1700000000,\"model\":\"gpt-5\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"reasoning\":\"step 1 \",\"content\":\"Hel\"}}]}\n\n"))
		asm.WriteChunk([]byte("data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning\":\"step 2\",\"content\":\"lo\",\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"get_weather\",\"arguments\":\"{\\\"city\\\":\"}}]}}]}\n\n"))
		asm.WriteChunk([]byte("data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"\\\"Tokyo\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n"))
		asm.WriteChunk([]byte("data: [DONE]\n\n"))

		out, truncated := asm.Finalize("fallback")
		require.False(t, truncated)

		var parsed map[string]any
		require.NoError(t, json.Unmarshal([]byte(out), &parsed))
		require.Equal(t, "chat.completion", parsed["object"])
		require.Equal(t, "gpt-5", parsed["model"])
		choices := parsed["choices"].([]any)
		require.Len(t, choices, 1)
		c0 := choices[0].(map[string]any)
		require.Equal(t, "tool_calls", c0["finish_reason"])
		msg := c0["message"].(map[string]any)
		require.Equal(t, "Hello", msg["content"])
		require.Equal(t, "step 1 step 2", msg["reasoning"])
		tcs := msg["tool_calls"].([]any)
		require.Len(t, tcs, 1)
		fn := tcs[0].(map[string]any)["function"].(map[string]any)
		require.Equal(t, "get_weather", fn["name"])
		require.Equal(t, `{"city":"Tokyo"}`, fn["arguments"])

		require.Equal(t, int64(len(out)), budget.Used())
		scope.ReleaseAll()
		require.Equal(t, int64(0), budget.Used())
	})

	t.Run("degrades gracefully when budget exhausted and releases cleanly on cancel", func(t *testing.T) {
		budget := NewDebugCaptureBudget(40)
		scope := budget.NewScope()
		asm := NewStreamResponseAssembler(scope, DefaultDebugPayloadMaxBytes)
		asm.WriteChunk([]byte("data: {\"id\":\"c1\",\"model\":\"m1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"" + strings.Repeat("Z", 200) + "\"}}]}\n\n"))
		out, truncated := asm.Finalize("m1")
		require.True(t, truncated)
		require.Empty(t, out)
		scope.ReleaseAll()
		require.Equal(t, int64(0), budget.Used())

		// Unfinalized cancel release
		scope2 := budget.NewScope()
		asm2 := NewStreamResponseAssembler(scope2, DefaultDebugPayloadMaxBytes)
		asm2.WriteChunk([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n"))
		asm2.Release()
		scope2.ReleaseAll()
		require.Equal(t, int64(0), budget.Used())
	})
}

func TestRedactUpstreamRequestForUser(t *testing.T) {
	ctx := RedactUpstreamContext{
		RequestedModel:   "openai/gpt-5",
		UpstreamModel:    "gpt-5-2026-internal",
		AccountName:      "prod-oauth-01",
		UpstreamEndpoint: "https://internal.vendor.example/v1/responses",
	}

	t.Run("strips Claude OAuth spoofing, billing header, metadata.user_id, prompt_cache_key and restores model while keeping messages", func(t *testing.T) {
		raw := `{
			"model": "claude-sonnet-4-6-internal",
			"prompt_cache_key": "pc_secret_123",
			"safety_identifier": "safe_999",
			"metadata": {"user_id": "user_hash_abc", "custom_tag": "keep"},
			"system": [
				{"type": "text", "text": "x-anthropic-billing-header: cc_version=2.1.271.4bf; cc_entrypoint=cli;"},
				{"type": "text", "text": "You are Claude Code, Anthropic's official CLI for Claude."},
				{"type": "text", "text": "Return valid JSON matching schema for https://docs.example.com/api"}
			],
			"messages": [
				{"role": "user", "content": "Analyze projects/demo-1 and account_id=123 in my dataset"}
			]
		}`
		redacted := RedactUpstreamRequestForUser(raw, ctx)
		var out map[string]any
		require.NoError(t, json.Unmarshal([]byte(redacted), &out))
		require.Equal(t, "openai/gpt-5", out["model"])
		require.NotContains(t, out, "prompt_cache_key")
		require.NotContains(t, out, "safety_identifier")
		meta := out["metadata"].(map[string]any)
		require.NotContains(t, meta, "user_id")
		require.Equal(t, "keep", meta["custom_tag"])

		sys := out["system"].([]any)
		require.Len(t, sys, 1)
		require.Equal(t, "Return valid JSON matching schema for https://docs.example.com/api", sys[0].(map[string]any)["text"])

		// Conversation body must NOT be mangled by broad regexes!
		msgs := out["messages"].([]any)
		require.Equal(t, "Analyze projects/demo-1 and account_id=123 in my dataset", msgs[0].(map[string]any)["content"])
	})

	t.Run("strips Gemini/Antigravity project wrapper fields", func(t *testing.T) {
		raw := `{
			"project": "projects/my-secret-gcp-123",
			"requestId": "req-internal-99",
			"userAgent": "antigravity/1.0",
			"requestType": "agent",
			"model": "gemini-3-internal",
			"request": {
				"contents": [{"role": "user", "parts": [{"text": "Hello"}]}]
			}
		}`
		redacted := RedactUpstreamRequestForUser(raw, ctx)
		var out map[string]any
		require.NoError(t, json.Unmarshal([]byte(redacted), &out))
		require.Equal(t, "openai/gpt-5", out["model"])
		require.NotContains(t, out, "project")
		require.NotContains(t, out, "requestId")
		require.NotContains(t, out, "userAgent")
		require.NotContains(t, out, "requestType")
		require.Contains(t, out, "request")
	})
}

func TestRedactUpstreamResponseForUser(t *testing.T) {
	ctx := RedactUpstreamContext{
		RequestedModel:   "openai/gpt-5",
		UpstreamModel:    "gpt-5-2026-internal",
		AccountName:      "prod-oauth-01",
		UpstreamEndpoint: "https://internal.vendor.example/v1/responses",
	}

	t.Run("2xx response whitelists usage, restores model, strips internal metadata, keeps reasoning and content", func(t *testing.T) {
		raw := `{
			"id": "chatcmpl-123",
			"object": "chat.completion",
			"model": "gpt-5-2026-internal",
			"provider": "secret-vendor",
			"upstream_request_id": "up-req-1",
			"account_id": 42,
			"total_cost": 0.123,
			"choices": [{"index": 0, "message": {"role": "assistant", "reasoning": "thinking...", "content": "{\"ok\":true}"}, "finish_reason": "stop"}],
			"usage": {"prompt_tokens": 100, "completion_tokens": 50, "total_tokens": 150, "cost": 0.99, "account_stats_cost": 0.5}
		}`
		redacted := RedactUpstreamResponseForUser(raw, 200, ctx)
		var out map[string]any
		require.NoError(t, json.Unmarshal([]byte(redacted), &out))
		require.Equal(t, "openai/gpt-5", out["model"])
		require.NotContains(t, out, "provider")
		require.NotContains(t, out, "upstream_request_id")
		require.NotContains(t, out, "account_id")
		require.NotContains(t, out, "total_cost")

		usage := out["usage"].(map[string]any)
		require.EqualValues(t, 100, usage["prompt_tokens"])
		require.NotContains(t, usage, "cost")
		require.NotContains(t, usage, "account_stats_cost")

		msg := out["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
		require.Equal(t, "thinking...", msg["reasoning"])
		require.Equal(t, `{"ok":true}`, msg["content"])
	})

	t.Run("HTTP >= 400 projects to structured error summary, drops unknown metadata, scrubs exact identifiers and patterns", func(t *testing.T) {
		raw := `{
			"error": {
				"type": "upstream_rate_limit",
				"code": "rate_limit_exceeded",
				"message": "Account prod-oauth-01 on https://internal.vendor.example/v1/responses failed for gpt-5-2026-internal in projects/secret-proj-42 org_abcdef12345 with key sk-secret12345678",
				"metadata": {"provider_name": "secret-vendor", "account_email": "ops@secret.com", "raw_headers": {"x-acct": "1"}}
			},
			"vendor_debug": {"trace": "internal"}
		}`
		redacted := RedactUpstreamResponseForUser(raw, 429, ctx)
		var out map[string]any
		require.NoError(t, json.Unmarshal([]byte(redacted), &out))
		require.NotContains(t, out, "vendor_debug")

		errObj := out["error"].(map[string]any)
		require.Equal(t, "upstream_rate_limit", errObj["type"])
		require.Equal(t, "rate_limit_exceeded", errObj["code"])
		require.EqualValues(t, 429, errObj["status"])
		require.NotContains(t, errObj, "metadata")

		msg := errObj["message"].(string)
		require.NotContains(t, msg, "prod-oauth-01")
		require.NotContains(t, msg, "internal.vendor.example")
		require.NotContains(t, msg, "gpt-5-2026-internal")
		require.NotContains(t, msg, "secret-proj-42")
		require.NotContains(t, msg, "org_abcdef12345")
		require.NotContains(t, msg, "sk-secret12345678")
		require.Contains(t, msg, "openai/gpt-5")
		require.Contains(t, msg, "[redacted-account]")
		require.Contains(t, msg, "[redacted-endpoint]")
		require.Contains(t, msg, "projects/[redacted]")
		require.Contains(t, msg, "org_[redacted]")
		require.Contains(t, msg, "[redacted-secret]")
	})

	t.Run("HTTP 200 SSE error event is strictly redacted for regular users", func(t *testing.T) {
		raw := "data: {\"error\":{\"type\":\"overloaded_error\",\"message\":\"Account prod-oauth-01 on https://internal.vendor.example/v1/responses failed for gpt-5-2026-internal\",\"metadata\":{\"secret\":\"leaked\"}}}\n\n"
		redacted := RedactUpstreamResponseForUser(raw, 200, ctx)
		var out map[string]any
		require.NoError(t, json.Unmarshal([]byte(redacted), &out))
		errObj := out["error"].(map[string]any)
		require.Equal(t, "overloaded_error", errObj["type"])
		require.NotContains(t, errObj, "metadata")
		msg := errObj["message"].(string)
		require.NotContains(t, msg, "prod-oauth-01")
		require.NotContains(t, msg, "internal.vendor.example")
		require.NotContains(t, msg, "gpt-5-2026-internal")
		require.Contains(t, msg, "openai/gpt-5")
	})

	t.Run("HTTP 200 mid-stream partial completion with merged error keeps content and redacts error", func(t *testing.T) {
		raw := `{
			"object": "chat.completion",
			"model": "gpt-5-2026-internal",
			"choices": [{"index": 0, "message": {"role": "assistant", "content": "Partial output"}, "finish_reason": null}],
			"error": {"type": "server_error", "message": "prod-oauth-01 failed at https://internal.vendor.example/v1/responses", "metadata": {"node": "secret-node"}}
		}`
		redacted := RedactUpstreamResponseForUser(raw, 200, ctx)
		var out map[string]any
		require.NoError(t, json.Unmarshal([]byte(redacted), &out))
		require.Equal(t, "openai/gpt-5", out["model"])
		choices := out["choices"].([]any)
		require.Len(t, choices, 1)
		msg := choices[0].(map[string]any)["message"].(map[string]any)
		require.Equal(t, "Partial output", msg["content"])
		errObj := out["error"].(map[string]any)
		require.Equal(t, "server_error", errObj["type"])
		require.NotContains(t, errObj, "metadata")
		require.NotContains(t, errObj["message"], "prod-oauth-01")
		require.NotContains(t, errObj["message"], "internal.vendor.example")
	})
}

type countingReader struct {
	r    io.Reader
	read int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read += int64(n)
	return n, err
}

func TestCapturePayloadWithBudget_PreReserveAndBoundedAllocations(t *testing.T) {
	t.Run("oversized >512KiB plain JSON reserves before allocating and never allocates full input", func(t *testing.T) {
		// 2 MiB plain JSON without base64 or "data"
		largePlain := []byte(`{"messages":[{"role":"user","content":"` + strings.Repeat("a", 2*1024*1024) + `"}]}`)

		// 1. Exhausted budget -> zero-allocation fast degrade
		fullBudget := NewDebugCaptureBudget(16)
		holder := fullBudget.NewScope()
		require.True(t, holder.Reserve(16))
		scopeExhausted := fullBudget.NewScope()

		resExhausted := testing.Benchmark(func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				text, trunc := CapturePayloadWithBudget(scopeExhausted, largePlain, DefaultDebugPayloadMaxBytes)
				if text != "" || !trunc {
					b.Fatalf("expected empty truncated degradation, got len=%d trunc=%v", len(text), trunc)
				}
			}
		})
		require.Equal(t, int64(0), resExhausted.AllocedBytesPerOp(), "exhausted budget must degrade with 0 allocations")
		holder.ReleaseAll()
		scopeExhausted.ReleaseAll()
		require.Equal(t, int64(0), fullBudget.Used())

		// 2. Tight budget (< 512 KiB) -> pre-reserve fails BEFORE copying 512 KiB or 2 MiB
		tightBudget := NewDebugCaptureBudget(200 * 1024)
		tightScope := tightBudget.NewScope()
		resTight := testing.Benchmark(func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				text, trunc := CapturePayloadWithBudget(tightScope, largePlain, DefaultDebugPayloadMaxBytes)
				if text != "" || !trunc {
					b.Fatalf("expected empty truncated degradation on tight budget")
				}
			}
		})
		require.Equal(t, int64(0), resTight.AllocedBytesPerOp(), "insufficient budget must fail before allocating string copy")
		tightScope.ReleaseAll()
		require.Equal(t, int64(0), tightBudget.Used())

		// 3. Sufficient budget -> allocates <= 600 KiB (not 2 MiB) and reserves exact output length
		okBudget := NewDebugCaptureBudget(2 * 1024 * 1024)
		resOK := testing.Benchmark(func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				sc := okBudget.NewScope()
				text, trunc := CapturePayloadWithBudget(sc, largePlain, DefaultDebugPayloadMaxBytes)
				if len(text) != DefaultDebugPayloadMaxBytes || !trunc {
					b.Fatalf("unexpected capture len=%d trunc=%v", len(text), trunc)
				}
				sc.ReleaseAll()
			}
		})
		require.Less(t, resOK.AllocedBytesPerOp(), int64(600*1024), "plain 2 MiB JSON must not allocate a 2 MiB temporary string")
		require.Equal(t, int64(0), okBudget.Used())
	})

	t.Run("oversized >512KiB multimedia JSON compacts all formats in single pass with tiny allocation", func(t *testing.T) {
		b64A := strings.Repeat("A", 1024*1024) // 1 MiB data URI
		b64B := strings.Repeat("B", 1024*1024) // 1 MiB Anthropic (data BEFORE media_type & type)
		b64C := strings.Repeat("C", 1024*1024) // 1 MiB Gemini inline_data (data BEFORE mime_type)
		raw := []byte(
			`{"img":"data:image/png;base64,` + b64A + `",` +
				`"anth":{"data":"` + b64B + `","media_type":"image/jpeg","type":"base64"},` +
				`"gem":{"inline_data":{"data":"` + b64C + `","mime_type":"image/webp"}},` +
				`"prompt":"keep trailing prompt intact"}`,
		)

		budget := NewDebugCaptureBudget(1024 * 1024)
		sc := budget.NewScope()
		out, trunc := CapturePayloadWithBudget(sc, raw, DefaultDebugPayloadMaxBytes)
		require.False(t, trunc, "compacted multimedia JSON fits easily under 512 KiB")
		require.Contains(t, out, "[omitted base64 image/png:")
		require.Contains(t, out, "[omitted base64 image/jpeg:")
		require.Contains(t, out, "[omitted base64 image/webp:")
		require.Contains(t, out, "keep trailing prompt intact")
		require.NotContains(t, out, strings.Repeat("A", 300))
		require.NotContains(t, out, strings.Repeat("B", 300))
		require.NotContains(t, out, strings.Repeat("C", 300))
		require.Equal(t, int64(len(out)), budget.Used())
		// Verify output remains valid JSON
		var parsed map[string]any
		require.NoError(t, json.Unmarshal([]byte(out), &parsed))
		sc.ReleaseAll()
		require.Equal(t, int64(0), budget.Used())

		// Verify allocation stays orders of magnitude smaller than the 3 MiB raw input
		resMedia := testing.Benchmark(func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				s := budget.NewScope()
				_, _ = CapturePayloadWithBudget(s, raw, DefaultDebugPayloadMaxBytes)
				s.ReleaseAll()
			}
		})
		require.Less(t, resMedia.AllocedBytesPerOp(), int64(32*1024), "3 MiB multimedia compaction must not copy raw or decode JSON AST")
	})

	t.Run("oversized >512KiB JSON with non-media data field stops scanning at 512KiB and honors tight budget", func(t *testing.T) {
		raw := []byte(`{"data":"not base64 prose with spaces","body":"` + strings.Repeat("你", 400000) + `"}`)

		budget := NewDebugCaptureBudget(2 * 1024 * 1024)
		sc := budget.NewScope()
		out, trunc := CapturePayloadWithBudget(sc, raw, DefaultDebugPayloadMaxBytes)
		require.True(t, trunc)
		require.LessOrEqual(t, len(out), DefaultDebugPayloadMaxBytes)
		require.True(t, utf8.ValidString(out))
		require.Contains(t, out, "not base64 prose with spaces")
		require.Equal(t, int64(len(out)), budget.Used())
		sc.ReleaseAll()
		require.Equal(t, int64(0), budget.Used())

		// Tight 64 KiB budget stops growth before exceeding budget and releases cleanly
		tight := NewDebugCaptureBudget(64 * 1024)
		scTight := tight.NewScope()
		outTight, truncTight := CapturePayloadWithBudget(scTight, raw, DefaultDebugPayloadMaxBytes)
		require.True(t, truncTight)
		require.Empty(t, outTight)
		require.Equal(t, int64(0), tight.Used())
		scTight.ReleaseAll()
	})

	t.Run("high-concurrency saturation with >512KiB plain and multimedia inputs never exceeds budget or leaks", func(t *testing.T) {
		largePlain := []byte(`{"text":"` + strings.Repeat("x", 700*1024) + `"}`)
		largeMedia := []byte(`{"img":"data:image/png;base64,` + strings.Repeat("M", 900*1024) + `","tail":"` + strings.Repeat("y", 128*1024) + `"}`)

		budget := NewDebugCaptureBudget(1024 * 1024) // 1 MiB shared cap
		var wg sync.WaitGroup
		for i := 0; i < 24; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				sc := budget.NewScope()
				defer sc.ReleaseAll()

				input := largePlain
				if idx%2 == 1 {
					input = largeMedia
				}
				text, trunc := CapturePayloadWithBudget(sc, input, DefaultDebugPayloadMaxBytes)
				if text == "" {
					require.True(t, trunc)
				}
				require.LessOrEqual(t, budget.Used(), budget.Limit())
			}(i)
		}
		wg.Wait()
		require.Equal(t, int64(0), budget.Used())
	})

	t.Run("CapturePayloadReaderWithBudget stops reading plain large streams near 512KiB and skips when exhausted", func(t *testing.T) {
		largePlain := []byte(`{"text":"` + strings.Repeat("z", 2*1024*1024) + `"}`)

		budget := NewDebugCaptureBudget(2 * 1024 * 1024)
		sc := budget.NewScope()
		cr := &countingReader{r: bytes.NewReader(largePlain)}
		out, trunc := CapturePayloadReaderWithBudget(sc, cr, DefaultDebugPayloadMaxBytes, 8*1024*1024)
		require.True(t, trunc)
		require.Equal(t, DefaultDebugPayloadMaxBytes, len(out))
		require.Less(t, cr.read, int64(600*1024), "reader must stop shortly after 512 KiB for non-base64 payloads")
		require.Equal(t, int64(len(out)), budget.Used())
		sc.ReleaseAll()
		require.Equal(t, int64(0), budget.Used())

		// Exhausted budget reads 0 bytes from reader
		tinyBudget := NewDebugCaptureBudget(10)
		holder := tinyBudget.NewScope()
		require.True(t, holder.Reserve(10))
		sc2 := tinyBudget.NewScope()
		cr2 := &countingReader{r: bytes.NewReader(largePlain)}
		out2, trunc2 := CapturePayloadReaderWithBudget(sc2, cr2, DefaultDebugPayloadMaxBytes, 8*1024*1024)
		require.True(t, trunc2)
		require.Empty(t, out2)
		require.Equal(t, int64(0), cr2.read)
		holder.ReleaseAll()
		sc2.ReleaseAll()
		require.Equal(t, int64(0), tinyBudget.Used())
	})
}
