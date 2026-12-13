package openrouter

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
)

var (
	ErrExtractEmpty     = errors.New("assistant response is empty")
	ErrExtractAmbiguous = errors.New("response contains multiple top-level JSON candidates")
	ErrExtractTruncated = errors.New("JSON appears truncated or unbalanced")
	ErrExtractNotFound  = errors.New("no valid JSON object or array found in response")
)

// ExtractJSON conservatively extracts a single lossless JSON value from model output.
//
// Only strictly semantics-preserving syntax normalizations are permitted:
//  1. UTF-8 BOM and outer whitespace trimming.
//  2. Unwrapping a single unambiguous Markdown code fence (``` or ```json).
//  3. String-aware extraction of a single balanced top-level {...} or [...] container
//     surrounded by prose (rejecting multi-object ambiguity or unbalanced truncation).
//  4. String-aware removal of trailing commas before '}' or ']'.
//
// It NEVER closes truncated structures, fabricates missing values, converts single quotes
// or Python literals (True/False/None), or collapses duplicate keys.
func ExtractJSON(raw string, opts ParseOptions) (*JSONValue, []byte, error) {
	opts = opts.withDefaults()
	trimmed := strings.TrimPrefix(raw, "\uFEFF")
	trimmed = strings.TrimSpace(trimmed)
	if trimmed == "" {
		return nil, nil, ErrExtractEmpty
	}
	if len(trimmed) > opts.MaxBytes {
		return nil, nil, fmt.Errorf("%w: %d > %d", ErrJSONSizeExceeded, len(trimmed), opts.MaxBytes)
	}

	// Attempt 1: direct strict parse (with optional trailing-comma cleanup).
	if candidate, ok := tryParseCandidate(trimmed, opts); ok {
		return candidate.val, candidate.canonical, nil
	} else if candidate.fatalErr != nil {
		return nil, nil, candidate.fatalErr
	}

	// Attempt 2: unwrap a single unambiguous Markdown fenced code block,
	// ONLY if there are no competing structured JSON candidates outside the fence.
	if fenced, outside, found, err := extractSingleMarkdownFence(trimmed); err != nil {
		return nil, nil, err
	} else if found {
		if hasCompetingOutsideJSONCandidate(outside, opts) {
			return nil, nil, ErrExtractAmbiguous
		}
		res, ok := tryParseCandidate(fenced, opts)
		if ok {
			return res.val, res.canonical, nil
		}
		if res.fatalErr != nil {
			return nil, nil, res.fatalErr
		}
		// Inside the fence, try single balanced container extraction before failing.
		inner, innerErr := extractSingleBalancedContainer(fenced)
		if innerErr != nil {
			return nil, nil, innerErr
		}
		res2, ok2 := tryParseCandidate(inner, opts)
		if ok2 {
			return res2.val, res2.canonical, nil
		}
		if res2.fatalErr != nil {
			return nil, nil, res2.fatalErr
		}
		return nil, nil, res2.parseErr
	}

	// Attempt 3: extract a single balanced outer {...} or [...] container surrounded by prose.
	container, err := extractSingleBalancedContainer(trimmed)
	if err != nil {
		return nil, nil, err
	}
	res, ok := tryParseCandidate(container, opts)
	if ok {
		return res.val, res.canonical, nil
	}
	if res.fatalErr != nil {
		return nil, nil, res.fatalErr
	}
	return nil, nil, res.parseErr
}

type parseCandidateResult struct {
	val       *JSONValue
	canonical []byte
	fatalErr  error // e.g. ErrDuplicateJSONKey, depth/node/size limit
	parseErr  error
}

func tryParseCandidate(s string, opts ParseOptions) (parseCandidateResult, bool) {
	cleaned := stripTrailingCommasOutsideStrings([]byte(s))
	val, err := ParseJSONStrict(cleaned, opts)
	if err == nil {
		canon, mErr := val.MarshalBytes()
		if mErr != nil {
			return parseCandidateResult{fatalErr: mErr}, false
		}
		return parseCandidateResult{val: val, canonical: canon}, true
	}
	if errors.Is(err, ErrDuplicateJSONKey) ||
		errors.Is(err, ErrJSONDepthExceeded) ||
		errors.Is(err, ErrJSONNodesExceeded) ||
		errors.Is(err, ErrJSONSizeExceeded) {
		return parseCandidateResult{fatalErr: err}, false
	}
	return parseCandidateResult{parseErr: err}, false
}

// extractSingleMarkdownFence unwraps a Markdown fenced code block if present,
// returning both the fenced content and the surrounding outside text so callers
// can verify there are no competing structured JSON candidates outside the fence.
// To safely handle JSON strings containing literal "```" sequences (nested code blocks),
// it scans line-by-line for opening fences at line start and only treats closing "```"
// lines outside of active JSON strings.
func extractSingleMarkdownFence(s string) (string, string, bool, error) {
	lines := strings.Split(s, "\n")
	type fenceSpan struct {
		openLine  int
		startLine int
		endLine   int
	}

	var spans []fenceSpan
	inFence := false
	fenceOpen := -1
	fenceStart := -1
	inJSONString := false
	escaped := false

	for i, rawLine := range lines {
		line := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
		if !inFence {
			if strings.HasPrefix(line, "```") {
				tag := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(line, "```")))
				if tag == "" || tag == "json" || tag == "jsonc" {
					inFence = true
					fenceOpen = i
					fenceStart = i + 1
					inJSONString = false
					escaped = false
				}
			}
			continue
		}

		// A closing fence line must be exactly "```" and must NOT appear inside a JSON string.
		if !inJSONString && line == "```" {
			spans = append(spans, fenceSpan{openLine: fenceOpen, startLine: fenceStart, endLine: i})
			inFence = false
			fenceOpen = -1
			fenceStart = -1
			continue
		}

		// Track JSON string state across lines to avoid breaking on nested ``` inside strings.
		for j := 0; j < len(rawLine); j++ {
			ch := rawLine[j]
			if inJSONString {
				if escaped {
					escaped = false
					continue
				}
				if ch == '\\' {
					escaped = true
					continue
				}
				if ch == '"' {
					inJSONString = false
				}
			} else if ch == '"' {
				inJSONString = true
			}
		}
	}

	if inFence {
		// Unclosed fence indicates truncated response.
		return "", "", false, ErrExtractTruncated
	}
	if len(spans) == 0 {
		return "", "", false, nil
	}
	if len(spans) > 1 {
		return "", "", false, ErrExtractAmbiguous
	}
	span := spans[0]
	content := strings.TrimSpace(strings.Join(lines[span.startLine:span.endLine], "\n"))
	var outsideParts []string
	if span.openLine > 0 {
		outsideParts = append(outsideParts, strings.Join(lines[:span.openLine], "\n"))
	}
	if span.endLine+1 < len(lines) {
		outsideParts = append(outsideParts, strings.Join(lines[span.endLine+1:], "\n"))
	}
	outside := strings.TrimSpace(strings.Join(outsideParts, "\n"))
	return content, outside, true, nil
}

// hasCompetingOutsideJSONCandidate reports whether prose outside a Markdown code fence
// contains a top-level balanced JSON object/array candidate that parses as structured JSON.
func hasCompetingOutsideJSONCandidate(outside string, opts ParseOptions) bool {
	if strings.TrimSpace(outside) == "" {
		return false
	}
	candidates, _ := findBalancedContainers(outside)
	for _, cand := range candidates {
		res, ok := tryParseCandidate(cand, opts)
		if ok || res.fatalErr != nil {
			return true
		}
	}
	return false
}

// extractSingleBalancedContainer finds top-level balanced {...} or [...] spans using
// a string-aware scanner. Rejects truncated/unbalanced containers, multiple containers,
// and adjacent standalone JSON scalar literals (e.g. `{} null` or `{"a":1} 42`).
func extractSingleBalancedContainer(s string) (string, error) {
	spans, truncated := findBalancedContainerSpans(s)
	if truncated {
		return "", ErrExtractTruncated
	}
	if len(spans) == 0 {
		return "", ErrExtractNotFound
	}
	if len(spans) > 1 {
		return "", ErrExtractAmbiguous
	}
	sp := spans[0]
	before := strings.TrimSpace(s[:sp.start])
	after := strings.TrimSpace(s[sp.end:])
	if isStandaloneJSONScalar(before) || isStandaloneJSONScalar(after) {
		return "", ErrExtractAmbiguous
	}
	return s[sp.start:sp.end], nil
}

type containerSpan struct {
	start int
	end   int
}

func isStandaloneJSONScalar(s string) bool {
	if s == "" {
		return false
	}
	val, err := ParseJSONStrict([]byte(s), ParseOptions{MaxDepth: 2, MaxNodes: 4})
	if err != nil || val == nil {
		return false
	}
	return val.Kind == JSONNull || val.Kind == JSONBool || val.Kind == JSONNumber || val.Kind == JSONString
}

func findBalancedContainers(s string) ([]string, bool) {
	spans, truncated := findBalancedContainerSpans(s)
	candidates := make([]string, len(spans))
	for i, sp := range spans {
		candidates[i] = s[sp.start:sp.end]
	}
	return candidates, truncated
}

func findBalancedContainerSpans(s string) ([]containerSpan, bool) {
	var spans []containerSpan
	inString := false
	escaped := false
	stack := make([]byte, 0, 16)
	startIdx := -1

	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inString = false
			}
			continue
		}

		if len(stack) > 0 && ch == '"' {
			inString = true
			continue
		}

		switch ch {
		case '{', '[':
			if len(stack) == 0 {
				startIdx = i
			}
			stack = append(stack, ch)
		case '}':
			if len(stack) == 0 || stack[len(stack)-1] != '{' {
				if len(stack) > 0 {
					return spans, true
				}
				continue
			}
			stack = stack[:len(stack)-1]
			if len(stack) == 0 {
				spans = append(spans, containerSpan{start: startIdx, end: i + 1})
				startIdx = -1
			}
		case ']':
			if len(stack) == 0 || stack[len(stack)-1] != '[' {
				if len(stack) > 0 {
					return spans, true
				}
				continue
			}
			stack = stack[:len(stack)-1]
			if len(stack) == 0 {
				spans = append(spans, containerSpan{start: startIdx, end: i + 1})
				startIdx = -1
			}
		}
	}

	if len(stack) > 0 || inString {
		return spans, true
	}
	return spans, false
}

// canPrecedeTrailingComma reports whether prevNonWS can legally terminate a JSON
// member value or array element immediately before a trailing comma.
// Rejects '{', '[', ',', ':', and start-of-input so solitary commas like `{,}` or `[,]`
// are never silently turned into empty containers.
func canPrecedeTrailingComma(prevNonWS byte) bool {
	return prevNonWS == '"' ||
		prevNonWS == '}' ||
		prevNonWS == ']' ||
		(prevNonWS >= '0' && prevNonWS <= '9') ||
		prevNonWS == 'e' || // true / false
		prevNonWS == 'l' // null
}

// stripTrailingCommasOutsideStrings removes commas that follow a complete value/member
// and are immediately followed (ignoring JSON whitespace) by '}' or ']', strictly outside
// JSON string literals.
func stripTrailingCommasOutsideStrings(src []byte) []byte {
	var out bytes.Buffer
	out.Grow(len(src))
	inString := false
	escaped := false
	var prevNonWS byte

	for i := 0; i < len(src); i++ {
		c := src[i]
		if inString {
			out.WriteByte(c)
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				inString = false
				prevNonWS = '"'
			}
			continue
		}
		if c == '"' {
			inString = true
			out.WriteByte(c)
			continue
		}
		if c == ',' && canPrecedeTrailingComma(prevNonWS) {
			j := i + 1
			for j < len(src) && (src[j] == ' ' || src[j] == '\t' || src[j] == '\r' || src[j] == '\n') {
				j++
			}
			if j < len(src) && (src[j] == '}' || src[j] == ']') {
				// Skip trailing comma; preserve subsequent whitespace/closer.
				continue
			}
		}
		out.WriteByte(c)
		if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			prevNonWS = c
		}
	}
	return out.Bytes()
}
