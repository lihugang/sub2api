package openrouter

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

const (
	MaxRepairTranscriptBytes   = 32 * 1024 // 32 KiB
	MaxRepairErrorSummaryBytes = 4 * 1024  // 4 KiB
	MaxRepairErrorsListed      = 16
)

type RepairMode uint8

const (
	RepairModeFull RepairMode = iota
	RepairModePatch
)

// BuildStructuredOutputInstruction builds a deterministic system instruction for
// json_schema or json_object so identical templates + schemas preserve Prompt Cache prefixes.
func BuildStructuredOutputInstruction(rf *CompiledResponseFormat) string {
	if rf == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("You must respond strictly with a single valid JSON value and nothing else.\n")
	b.WriteString("Rules:\n")
	b.WriteString("- Output raw JSON only: do not wrap in Markdown code fences, explanations, or extra text.\n")
	b.WriteString("- Do not include comments, trailing commas, or duplicate object keys.\n")
	if rf.Type == "json_object" {
		b.WriteString("- The root value MUST be a valid JSON object ({...}).\n")
		return b.String()
	}
	b.WriteString("- Your JSON output MUST strictly conform to the following JSON Schema")
	if rf.Name != "" {
		b.WriteString(" (name: ")
		b.WriteString(rf.Name)
		b.WriteString(")")
	}
	b.WriteString(":\n")
	if rf.Description != "" {
		b.WriteString("Description: ")
		b.WriteString(rf.Description)
		b.WriteString("\n")
	}
	b.Write(rf.RawSchemaBytes)
	return b.String()
}

// InjectStructuredOutputPrompt appends the deterministic structured-output constraint
// to the end of the last system message (or prepends a new system message if none exists).
// Existing user/assistant messages remain untouched to maximize Prompt Cache reuse.
func InjectStructuredOutputPrompt(reqBody []byte, rf *CompiledResponseFormat) ([]byte, error) {
	if rf == nil {
		return reqBody, nil
	}
	instruction := BuildStructuredOutputInstruction(rf)
	if instruction == "" {
		return reqBody, nil
	}

	var payload map[string]json.RawMessage
	if err := json.Unmarshal(reqBody, &payload); err != nil {
		return nil, fmt.Errorf("decode request body: %w", err)
	}

	var messages []json.RawMessage
	if rawMsgs, ok := payload["messages"]; ok && len(rawMsgs) > 0 {
		if err := json.Unmarshal(rawMsgs, &messages); err != nil {
			return nil, fmt.Errorf("decode messages: %w", err)
		}
	}

	lastSystemIdx := -1
	for i := len(messages) - 1; i >= 0; i-- {
		var meta struct {
			Role string `json:"role"`
		}
		if err := json.Unmarshal(messages[i], &meta); err == nil && meta.Role == "system" {
			lastSystemIdx = i
			break
		}
	}

	if lastSystemIdx >= 0 {
		updated, err := appendInstructionToMessage(messages[lastSystemIdx], instruction)
		if err != nil {
			return nil, err
		}
		messages[lastSystemIdx] = updated
	} else {
		sysMsg, err := marshalCompactNoEscapeHTML(map[string]any{
			"role":    "system",
			"content": instruction,
		})
		if err != nil {
			return nil, err
		}
		newMsgs := make([]json.RawMessage, 0, len(messages)+1)
		newMsgs = append(newMsgs, json.RawMessage(sysMsg))
		newMsgs = append(newMsgs, messages...)
		messages = newMsgs
	}

	encodedMsgs, err := marshalCompactNoEscapeHTML(messages)
	if err != nil {
		return nil, err
	}
	payload["messages"] = json.RawMessage(encodedMsgs)
	return marshalCompactNoEscapeHTML(payload)
}

func appendInstructionToMessage(rawMsg json.RawMessage, instruction string) (json.RawMessage, error) {
	var msg map[string]json.RawMessage
	if err := json.Unmarshal(rawMsg, &msg); err != nil {
		return nil, err
	}
	contentRaw, hasContent := msg["content"]
	if !hasContent || bytes.Equal(bytes.TrimSpace(contentRaw), []byte("null")) {
		b, err := marshalCompactNoEscapeHTML(instruction)
		if err != nil {
			return nil, err
		}
		msg["content"] = json.RawMessage(b)
		return marshalCompactNoEscapeHTML(msg)
	}

	var contentStr string
	if err := json.Unmarshal(contentRaw, &contentStr); err == nil {
		combined := instruction
		if strings.TrimSpace(contentStr) != "" {
			combined = contentStr + "\n\n" + instruction
		}
		b, err := marshalCompactNoEscapeHTML(combined)
		if err != nil {
			return nil, err
		}
		msg["content"] = json.RawMessage(b)
		return marshalCompactNoEscapeHTML(msg)
	}

	var contentParts []json.RawMessage
	if err := json.Unmarshal(contentRaw, &contentParts); err == nil {
		part, err := marshalCompactNoEscapeHTML(map[string]any{
			"type": "text",
			"text": "\n\n" + instruction,
		})
		if err != nil {
			return nil, err
		}
		contentParts = append(contentParts, json.RawMessage(part))
		b, err := marshalCompactNoEscapeHTML(contentParts)
		if err != nil {
			return nil, err
		}
		msg["content"] = json.RawMessage(b)
		return marshalCompactNoEscapeHTML(msg)
	}

	// Fallback if content is an unexpected JSON shape.
	b, err := marshalCompactNoEscapeHTML(instruction)
	if err != nil {
		return nil, err
	}
	msg["content"] = json.RawMessage(b)
	return marshalCompactNoEscapeHTML(msg)
}

// AppendRepairTurn strictly appends [assistant: prevAssistantRaw] and [user: repairInstruction]
// to the tail of messages without modifying any prior message, preserving Prompt Cache prefixes.
func AppendRepairTurn(
	reqBody []byte,
	prevAssistantRaw string,
	failureReason string,
	valResult *ValidationResult,
	mode RepairMode,
	allowedPaths []string,
) ([]byte, error) {
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(reqBody, &payload); err != nil {
		return nil, fmt.Errorf("decode request body: %w", err)
	}

	var messages []json.RawMessage
	if rawMsgs, ok := payload["messages"]; ok && len(rawMsgs) > 0 {
		if err := json.Unmarshal(rawMsgs, &messages); err != nil {
			return nil, fmt.Errorf("decode messages: %w", err)
		}
	}

	boundedPrev := truncateUTF8(prevAssistantRaw, MaxRepairTranscriptBytes)
	assistantMsg, err := marshalCompactNoEscapeHTML(map[string]any{
		"role":    "assistant",
		"content": boundedPrev,
	})
	if err != nil {
		return nil, err
	}

	userPrompt := buildRepairUserPrompt(failureReason, valResult, mode, allowedPaths)
	userMsg, err := marshalCompactNoEscapeHTML(map[string]any{
		"role":    "user",
		"content": userPrompt,
	})
	if err != nil {
		return nil, err
	}

	messages = append(messages, json.RawMessage(assistantMsg), json.RawMessage(userMsg))
	encodedMsgs, err := marshalCompactNoEscapeHTML(messages)
	if err != nil {
		return nil, err
	}
	payload["messages"] = json.RawMessage(encodedMsgs)
	return marshalCompactNoEscapeHTML(payload)
}

func buildRepairUserPrompt(failureReason string, valResult *ValidationResult, mode RepairMode, allowedPaths []string) string {
	var b strings.Builder
	b.WriteString("Your previous JSON response failed validation.\n")
	if failureReason != "" {
		b.WriteString("Error: ")
		b.WriteString(truncateUTF8(failureReason, 512))
		b.WriteString("\n")
	}

	if valResult != nil && len(valResult.Errors) > 0 {
		b.WriteString("Validation errors:\n")
		limit := len(valResult.Errors)
		if limit > MaxRepairErrorsListed {
			limit = MaxRepairErrorsListed
		}
		summaryBytes := 0
		for i := 0; i < limit; i++ {
			e := valResult.Errors[i]
			line := fmt.Sprintf("- path=%s keyword=%s: %s\n", displayPath(e.InstancePath), e.Keyword, e.Message)
			if summaryBytes+len(line) > MaxRepairErrorSummaryBytes {
				b.WriteString("- (additional errors omitted)\n")
				break
			}
			b.WriteString(line)
			summaryBytes += len(line)
		}
		if len(valResult.Errors) > limit {
			b.WriteString(fmt.Sprintf("- (%d more errors omitted)\n", len(valResult.Errors)-limit))
		}
	}

	if mode == RepairModePatch && len(allowedPaths) > 0 {
		b.WriteString("\nOutput ONLY a minimal RFC 7396 JSON Merge Patch object containing ONLY the missing or invalid fields listed below. ")
		b.WriteString("Do NOT include or modify any already-valid fields outside these paths:\n")
		for _, p := range allowedPaths {
			b.WriteString("- ")
			b.WriteString(p)
			b.WriteString("\n")
		}
		b.WriteString("Return raw JSON object only, with no markdown fences or commentary.")
	} else {
		b.WriteString("\nOutput the COMPLETE, valid JSON value conforming strictly to the schema. ")
		b.WriteString("Return raw JSON only, with no markdown fences, comments, duplicate keys, or extra text.")
	}
	return b.String()
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && (s[n]&0xC0) == 0x80 {
		n--
	}
	return s[:n] + "...[truncated]"
}

func marshalCompactNoEscapeHTML(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	b := buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	return b, nil
}
