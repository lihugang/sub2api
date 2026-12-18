package openrouter

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"
)

const (
	// DefaultDebugPayloadMaxBytes is the per-segment hard byte cap (512 KiB).
	DefaultDebugPayloadMaxBytes = 512 * 1024
	// DefaultDebugCaptureBudgetBytes is the global concurrent debug capture memory budget (32 MiB).
	// It is intentionally separate from ingress httputil.BodyMemoryBudget so debug capture never
	// causes 503 rejections on business traffic.
	DefaultDebugCaptureBudgetBytes = 32 * 1024 * 1024
	// DefaultInlineBase64Threshold is the minimum base64 payload length replaced by a compact placeholder.
	DefaultInlineBase64Threshold = 256
	// maxDataURIPrefixLookback bounds backward scan from ";base64," to "data:<mime>".
	maxDataURIPrefixLookback = 128
	// maxJSONContextWindowBytes bounds backward/forward sibling scan around a JSON "data" key.
	maxJSONContextWindowBytes = 1024
	// debugReaderChunkBytes is the bounded chunk size used when reading from an io.Reader.
	debugReaderChunkBytes = 32 * 1024
	// maxSSELineBufferBytes bounds an unterminated SSE line inside StreamResponseAssembler.
	maxSSELineBufferBytes = 64 * 1024
)

var (
	dataURISemicolonMarker = []byte(";base64,")
	jsonDataKeyMarker      = []byte(`"data"`)
)

// DebugCaptureBudget bounds concurrent memory retained by OpenRouter debug payload capture,
// streaming response assembly, and in-flight asynchronous persistence snapshots.
type DebugCaptureBudget struct {
	mu    sync.Mutex
	limit int64
	used  int64
}

// NewDebugCaptureBudget creates a new global concurrent debug capture budget.
func NewDebugCaptureBudget(limit int64) *DebugCaptureBudget {
	if limit <= 0 {
		limit = DefaultDebugCaptureBudgetBytes
	}
	return &DebugCaptureBudget{limit: limit}
}

// Limit returns the configured byte ceiling.
func (b *DebugCaptureBudget) Limit() int64 {
	if b == nil {
		return 0
	}
	return b.limit
}

// Used returns the currently reserved bytes.
func (b *DebugCaptureBudget) Used() int64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

// Remaining returns the currently available bytes in the budget.
func (b *DebugCaptureBudget) Remaining() int64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.used >= b.limit {
		return 0
	}
	return b.limit - b.used
}

// Reserve attempts to reserve n bytes without blocking.
// Returns false when the budget would be exceeded.
func (b *DebugCaptureBudget) Reserve(n int64) bool {
	if b == nil || n <= 0 {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if n > b.limit-b.used {
		return false
	}
	b.used += n
	return true
}

// Release returns n previously reserved bytes to the budget.
func (b *DebugCaptureBudget) Release(n int64) {
	if b == nil || n <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if n >= b.used {
		b.used = 0
		return
	}
	b.used -= n
}

// NewScope creates an ownership scope tracking bytes reserved on this budget.
func (b *DebugCaptureBudget) NewScope() *DebugCaptureScope {
	return &DebugCaptureScope{budget: b}
}

// DebugCaptureScope tracks bytes reserved by a single request or async persistence task.
// All operations are concurrency-safe and ReleaseAll is idempotent.
type DebugCaptureScope struct {
	mu     sync.Mutex
	budget *DebugCaptureBudget
	bytes  int64
	closed bool
}

// Reserve reserves n additional bytes in this scope from the parent budget.
func (s *DebugCaptureScope) Reserve(n int64) bool {
	if s == nil || n <= 0 {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	if s.budget != nil && !s.budget.Reserve(n) {
		return false
	}
	s.bytes += n
	return true
}

// Release releases up to n bytes owned by this scope back to the parent budget.
func (s *DebugCaptureScope) Release(n int64) {
	if s == nil || n <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.bytes <= 0 {
		return
	}
	if n > s.bytes {
		n = s.bytes
	}
	s.bytes -= n
	if s.budget != nil {
		s.budget.Release(n)
	}
}

// Bytes returns the bytes currently held by this scope.
func (s *DebugCaptureScope) Bytes() int64 {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bytes
}

// HasAvailableBudget reports whether the scope is open and its parent budget has headroom.
func (s *DebugCaptureScope) HasAvailableBudget() bool {
	if s == nil {
		return true
	}
	s.mu.Lock()
	closed := s.closed
	budget := s.budget
	s.mu.Unlock()
	if closed {
		return false
	}
	if budget == nil {
		return true
	}
	return budget.Remaining() > 0
}

// ReleaseAll releases all bytes currently owned by this scope and closes it.
// Safe to call multiple times.
func (s *DebugCaptureScope) ReleaseAll() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	held := s.bytes
	s.bytes = 0
	s.closed = true
	budget := s.budget
	s.mu.Unlock()

	if budget != nil && held > 0 {
		budget.Release(held)
	}
}

// TransferAll atomically moves all bytes held by this scope into a newly returned scope
// and zeroes this scope so a deferred ReleaseAll on the original scope is a no-op.
// Used when handing off captured debug payloads to an asynchronous persistence task.
func (s *DebugCaptureScope) TransferAll() *DebugCaptureScope {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return &DebugCaptureScope{budget: s.budget, closed: true}
	}
	transferred := &DebugCaptureScope{
		budget: s.budget,
		bytes:  s.bytes,
	}
	s.bytes = 0
	return transferred
}

// CompactAndTruncateDebugPayload replaces oversized inline base64/multimedia data with compact
// placeholders and enforces a UTF-8 safe byte ceiling (default 512 KiB) in a single bounded pass
// without pinning any oversized backing slice or decoding multi-megabyte JSON into generic maps.
func CompactAndTruncateDebugPayload(raw []byte, maxBytes int) (string, bool) {
	return CapturePayloadWithBudget(nil, raw, maxBytes)
}

// CapturePayloadWithBudget compacts, truncates, and reserves bytes in scope BEFORE allocating
// output or temporary buffers. If the global concurrent debug budget is exhausted, it gracefully
// degrades by dropping the payload and marking truncated=true rather than blocking or failing.
func CapturePayloadWithBudget(scope *DebugCaptureScope, raw []byte, maxBytes int) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	if maxBytes <= 0 {
		maxBytes = DefaultDebugPayloadMaxBytes
	}
	if scope != nil && !scope.HasAvailableBudget() {
		return "", true
	}

	// Fast path: no inline base64 markers -> zero intermediate buffer.
	// Slice UTF-8 safely first, reserve exact byte count BEFORE allocating string (no backing-array pinning).
	if !mayContainInlineBase64(raw) {
		cut, truncated := truncateUTF8Bytes(raw, maxBytes)
		if len(cut) == 0 {
			return "", truncated
		}
		if scope != nil && !scope.Reserve(int64(len(cut))) {
			return "", true
		}
		return string(cut), truncated
	}

	return compactAndTruncateWithScope(scope, raw, maxBytes)
}

// CapturePayloadReaderWithBudget reads from r within scope's debug memory budget (reserving every
// temporary read buffer increment BEFORE allocation), compacts inline base64, and returns a
// bounded UTF-8 string whose exact length remains reserved in scope.
// For ordinary non-base64 payloads larger than maxBytes, reading stops immediately at maxBytes+4.
func CapturePayloadReaderWithBudget(scope *DebugCaptureScope, r io.Reader, maxBytes int, maxScanBytes int64) (string, bool) {
	if r == nil {
		return "", false
	}
	if maxBytes <= 0 {
		maxBytes = DefaultDebugPayloadMaxBytes
	}
	if maxScanBytes <= 0 {
		maxScanBytes = 8 * 1024 * 1024
	}
	if scope != nil && !scope.HasAvailableBudget() {
		return "", true
	}

	// Probe cap stops ordinary non-base64 large payloads after maxBytes+4 bytes.
	probeCap := int64(maxBytes) + 4
	if probeCap > maxScanBytes+1 {
		probeCap = maxScanBytes + 1
	}

	var (
		tempBuf      []byte
		tempReserved int64
		eof          bool
		readTrunc    bool
		chunk        [debugReaderChunkBytes]byte
	)
	releaseTemp := func() {
		if tempReserved > 0 && scope != nil {
			scope.Release(tempReserved)
			tempReserved = 0
		}
		tempBuf = nil
	}

	readUpTo := func(limit int64) bool {
		for int64(len(tempBuf)) < limit && !eof {
			want := int64(len(chunk))
			if rem := limit - int64(len(tempBuf)); rem < want {
				want = rem
			}
			n, err := r.Read(chunk[:want])
			if n > 0 {
				need := len(tempBuf) + n
				if need > cap(tempBuf) {
					newCap := cap(tempBuf) * 2
					if newCap < 1024 {
						newCap = 1024
					}
					if newCap < need {
						newCap = need
					}
					if int64(newCap) > limit {
						newCap = int(limit)
					}
					if scope != nil {
						delta := int64(newCap) - tempReserved
						if delta > 0 && !scope.Reserve(delta) {
							newCap = need
							delta = int64(newCap) - tempReserved
							if delta > 0 && !scope.Reserve(delta) {
								readTrunc = true
								return false
							}
						}
						tempReserved += delta
					}
					next := make([]byte, len(tempBuf), newCap)
					copy(next, tempBuf)
					tempBuf = next
				}
				tempBuf = append(tempBuf, chunk[:n]...)
			}
			if err == io.EOF {
				eof = true
				break
			}
			if err != nil {
				readTrunc = true
				break
			}
		}
		return true
	}

	if !readUpTo(probeCap) {
		// Budget ran out while reading into tempBuf.
		releaseTemp()
		return "", true
	}
	if len(tempBuf) == 0 {
		releaseTemp()
		return "", readTrunc
	}

	// Fast path: no inline base64 markers found in probe window -> stop reading immediately.
	if !mayContainInlineBase64(tempBuf) {
		cut, trunc := truncateUTF8Bytes(tempBuf, maxBytes)
		finalTrunc := trunc || readTrunc || !eof
		if len(cut) == 0 {
			releaseTemp()
			return "", finalTrunc
		}
		// tempReserved already covers len(cut) (since tempReserved >= cap(tempBuf) >= len(cut)).
		text := string(cut)
		if scope != nil {
			want := int64(len(text))
			if tempReserved > want {
				scope.Release(tempReserved - want)
			}
			tempReserved = 0
		}
		tempBuf = nil
		return text, finalTrunc
	}

	// Multimedia/base64 path: continue reading up to maxScanBytes within remaining budget.
	if !eof && int64(len(tempBuf)) < maxScanBytes {
		if !readUpTo(maxScanBytes) {
			readTrunc = true
		}
	}
	if !eof {
		// Check if there is at least 1 more byte beyond maxScanBytes.
		var one [1]byte
		if n, _ := r.Read(one[:]); n > 0 {
			readTrunc = true
		}
	}

	text, compTrunc := compactAndTruncateWithScope(scope, tempBuf, maxBytes)
	releaseTemp()
	if text == "" {
		return "", compTrunc || readTrunc || true
	}
	return text, compTrunc || readTrunc
}

// TruncateUTF8String truncates s to at most maxBytes bytes without splitting a UTF-8 rune.
func TruncateUTF8String(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 {
		maxBytes = DefaultDebugPayloadMaxBytes
	}
	if len(s) <= maxBytes {
		return s, false
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}

func truncateUTF8Bytes(raw []byte, maxBytes int) ([]byte, bool) {
	if maxBytes <= 0 {
		maxBytes = DefaultDebugPayloadMaxBytes
	}
	if len(raw) <= maxBytes {
		return raw, false
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(raw[cut]) {
		cut--
	}
	return raw[:cut], true
}

func mayContainInlineBase64(raw []byte) bool {
	return bytes.Contains(raw, dataURISemicolonMarker) || bytes.Contains(raw, jsonDataKeyMarker)
}

type boundedDebugWriter struct {
	scope     *DebugCaptureScope
	maxBytes  int
	buf       []byte
	reserved  int64
	truncated bool
	exhausted bool
}

func (w *boundedDebugWriter) releaseAll() {
	if w.reserved > 0 && w.scope != nil {
		w.scope.Release(w.reserved)
	}
	w.reserved = 0
	w.buf = nil
}

func (w *boundedDebugWriter) ensureCap(need int) bool {
	if need <= cap(w.buf) {
		return true
	}
	newCap := cap(w.buf) * 2
	if newCap < 1024 {
		newCap = 1024
	}
	if newCap < need {
		newCap = need
	}
	if newCap > w.maxBytes {
		newCap = w.maxBytes
	}
	if w.scope != nil {
		delta := int64(newCap) - w.reserved
		if delta > 0 && !w.scope.Reserve(delta) {
			// Fall back to exact need so tight budgets are not rejected by capacity rounding.
			newCap = need
			delta = int64(newCap) - w.reserved
			if delta > 0 && !w.scope.Reserve(delta) {
				w.exhausted = true
				w.truncated = true
				w.releaseAll()
				return false
			}
		}
		if delta > 0 {
			w.reserved += delta
		}
	}
	next := make([]byte, len(w.buf), newCap)
	copy(next, w.buf)
	w.buf = next
	return true
}

func (w *boundedDebugWriter) writeBytes(p []byte) bool {
	if len(p) == 0 {
		return !w.truncated && !w.exhausted
	}
	if w.truncated || w.exhausted {
		return false
	}
	remain := w.maxBytes - len(w.buf)
	if remain <= 0 {
		w.truncated = true
		return false
	}
	chunk := p
	if len(chunk) > remain {
		chunk, _ = truncateUTF8Bytes(chunk, remain)
		w.truncated = true
	}
	if len(chunk) == 0 {
		return false
	}
	if !w.ensureCap(len(w.buf) + len(chunk)) {
		return false
	}
	w.buf = append(w.buf, chunk...)
	return !w.truncated
}

func (w *boundedDebugWriter) writeString(s string) bool {
	if len(s) == 0 {
		return !w.truncated && !w.exhausted
	}
	if w.truncated || w.exhausted {
		return false
	}
	remain := w.maxBytes - len(w.buf)
	if remain <= 0 {
		w.truncated = true
		return false
	}
	chunk := s
	if len(chunk) > remain {
		chunk, _ = TruncateUTF8String(chunk, remain)
		w.truncated = true
	}
	if len(chunk) == 0 {
		return false
	}
	if !w.ensureCap(len(w.buf) + len(chunk)) {
		return false
	}
	w.buf = append(w.buf, chunk...)
	return !w.truncated
}

func (w *boundedDebugWriter) finish() (string, bool) {
	if w.exhausted || len(w.buf) == 0 {
		w.releaseAll()
		return "", w.truncated || w.exhausted
	}
	cut, extraTrunc := truncateUTF8Bytes(w.buf, w.maxBytes)
	text := string(cut)
	if w.scope != nil {
		want := int64(len(text))
		if w.reserved > want {
			w.scope.Release(w.reserved - want)
		} else if want > w.reserved {
			if !w.scope.Reserve(want - w.reserved) {
				w.releaseAll()
				return "", true
			}
		}
		w.reserved = 0
	}
	w.buf = nil
	return text, w.truncated || extraTrunc
}

// compactAndTruncateWithScope performs a single-pass SIMD-accelerated scan over raw,
// replacing oversized data URI, Anthropic base64 source, and Gemini inlineData/inline_data
// blobs with compact placeholders while enforcing maxBytes and scope budget BEFORE any
// buffer growth. Scanning stops immediately once maxBytes is reached or budget is exhausted.
func compactAndTruncateWithScope(scope *DebugCaptureScope, raw []byte, maxBytes int) (string, bool) {
	w := boundedDebugWriter{
		scope:    scope,
		maxBytes: maxBytes,
	}

	pos := 0
	chunkStart := 0
	for pos < len(raw) {
		relURI := bytes.Index(raw[pos:], dataURISemicolonMarker)
		relData := bytes.Index(raw[pos:], jsonDataKeyMarker)
		if relURI < 0 && relData < 0 {
			break
		}

		// Pick the earliest marker to examine next.
		checkURI := false
		if relURI >= 0 && (relData < 0 || relURI < relData) {
			checkURI = true
		}

		if checkURI {
			semiPos := pos + relURI
			if uriStart, endPos, mime, approxBytes, ok := matchDataURIBase64(raw, chunkStart, semiPos); ok {
				if !w.writeBytes(raw[chunkStart:uriStart]) {
					return w.finish()
				}
				placeholder := fmt.Sprintf("[omitted base64 %s: ~%d bytes]", mime, approxBytes)
				if !w.writeString(placeholder) {
					return w.finish()
				}
				chunkStart = endPos
				pos = endPos
				continue
			}
			pos = semiPos + len(dataURISemicolonMarker)
		} else {
			keyPos := pos + relData
			if valStart, valEnd, mime, approxBytes, ok := matchJSONBase64DataField(raw, keyPos); ok {
				if !w.writeBytes(raw[chunkStart:valStart]) {
					return w.finish()
				}
				placeholder := fmt.Sprintf("[omitted base64 %s: ~%d bytes]", mime, approxBytes)
				if !w.writeString(placeholder) {
					return w.finish()
				}
				chunkStart = valEnd
				pos = valEnd + 1
				continue
			}
			pos = keyPos + len(jsonDataKeyMarker)
		}

		// Periodically flush skipped plain bytes (keeping a 128-byte lookback margin for
		// "data:<mime>") so large non-base64 inputs stop immediately at maxBytes.
		if flushEnd := pos - maxDataURIPrefixLookback; flushEnd > chunkStart+4096 {
			if !w.writeBytes(raw[chunkStart:flushEnd]) {
				return w.finish()
			}
			chunkStart = flushEnd
		}
	}

	if chunkStart < len(raw) {
		w.writeBytes(raw[chunkStart:])
	}
	return w.finish()
}

func isBase64Byte(b byte) bool {
	return (b >= 'A' && b <= 'Z') ||
		(b >= 'a' && b <= 'z') ||
		(b >= '0' && b <= '9') ||
		b == '+' || b == '/' || b == '=' || b == '_' || b == '-'
}

func isMimeChar(b byte) bool {
	return (b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') ||
		b == '.' || b == '+' || b == '_' || b == '-'
}

func isValidMimeType(b []byte) bool {
	slash := bytes.IndexByte(b, '/')
	if slash <= 0 || slash >= len(b)-1 {
		return false
	}
	for i := 0; i < len(b); i++ {
		if i == slash {
			continue
		}
		if !isMimeChar(b[i]) {
			return false
		}
	}
	return true
}

// matchDataURIBase64 checks whether raw around semiPos (pointing to ";base64,") forms
// data:<mime>;base64,<b64> with payload length > DefaultInlineBase64Threshold.
func matchDataURIBase64(raw []byte, minStart, semiPos int) (uriStart, endPos int, mime string, approxBytes int, ok bool) {
	lookbackStart := semiPos - maxDataURIPrefixLookback
	if lookbackStart < minStart {
		lookbackStart = minStart
	}
	idx := bytes.LastIndex(raw[lookbackStart:semiPos], []byte("data:"))
	if idx < 0 {
		return 0, 0, "", 0, false
	}
	uriStart = lookbackStart + idx
	mimeBytes := raw[uriStart+5 : semiPos]
	if !isValidMimeType(mimeBytes) {
		return 0, 0, "", 0, false
	}
	b64Start := semiPos + len(dataURISemicolonMarker)
	j := b64Start
	for j < len(raw) && isBase64Byte(raw[j]) {
		j++
	}
	payloadLen := j - b64Start
	if payloadLen <= DefaultInlineBase64Threshold {
		return 0, 0, "", 0, false
	}
	return uriStart, j, string(mimeBytes), (payloadLen * 3) / 4, true
}

// matchJSONBase64DataField checks whether raw[keyPos:] is a JSON `"data": "<long base64>"`
// field inside an Anthropic base64 source or Gemini inlineData/inline_data object.
func matchJSONBase64DataField(raw []byte, keyPos int) (valStart, valEnd int, mime string, approxBytes int, ok bool) {
	// Skip escaped quotes inside JSON strings.
	if keyPos > 0 && raw[keyPos-1] == '\\' {
		return 0, 0, "", 0, false
	}
	p := keyPos + len(jsonDataKeyMarker)
	for p < len(raw) && isJSONSpace(raw[p]) {
		p++
	}
	if p >= len(raw) || raw[p] != ':' {
		return 0, 0, "", 0, false
	}
	p++
	for p < len(raw) && isJSONSpace(raw[p]) {
		p++
	}
	if p >= len(raw) || raw[p] != '"' {
		return 0, 0, "", 0, false
	}
	valStart = p + 1
	j := valStart
	b64Len := 0
	for j < len(raw) {
		ch := raw[j]
		if ch == '"' {
			break
		}
		if ch == '\\' {
			if j+1 < len(raw) && raw[j+1] == '/' {
				b64Len++
				j += 2
				continue
			}
			return 0, 0, "", 0, false
		}
		if !isBase64Byte(ch) {
			return 0, 0, "", 0, false
		}
		b64Len++
		j++
	}
	if j >= len(raw) || raw[j] != '"' || b64Len <= DefaultInlineBase64Threshold {
		return 0, 0, "", 0, false
	}

	mimeType, isMedia := inspectJSONBase64DataContext(raw, keyPos, j)
	if !isMedia {
		return 0, 0, "", 0, false
	}
	return valStart, j, mimeType, (b64Len * 3) / 4, true
}

func isJSONSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

// inspectJSONBase64DataContext inspects bounded sibling windows inside the enclosing JSON object
// (zero allocations) to confirm Anthropic base64 source or Gemini inlineData/inline_data and
// extract the media/mime type regardless of JSON key order.
func inspectJSONBase64DataContext(raw []byte, keyPos, valEndQuote int) (string, bool) {
	// Walk backward from keyPos to find enclosing '{'.
	objStart := -1
	depth := 0
	minScan := keyPos - maxJSONContextWindowBytes
	if minScan < 0 {
		minScan = 0
	}
	for i := keyPos - 1; i >= minScan; i-- {
		switch raw[i] {
		case '}':
			depth++
		case '{':
			if depth == 0 {
				objStart = i
				goto foundStart
			}
			depth--
		}
	}
foundStart:
	if objStart < 0 {
		return "", false
	}

	// Walk forward from valEndQuote+1 to find enclosing '}'.
	objEnd := valEndQuote + 1
	maxScan := valEndQuote + 1 + maxJSONContextWindowBytes
	if maxScan > len(raw) {
		maxScan = len(raw)
	}
	depth = 0
	for i := valEndQuote + 1; i < maxScan; i++ {
		switch raw[i] {
		case '{':
			depth++
		case '}':
			if depth == 0 {
				objEnd = i
				goto foundEnd
			}
			depth--
		}
	}
foundEnd:

	before := raw[objStart:keyPos]
	after := raw[valEndQuote+1 : objEnd]

	// Check Anthropic: {"type":"base64","media_type":"...","data":"..."}
	if typ, ok := extractJSONStringFieldBytes(before, "type"); ok && strings.EqualFold(typ, "base64") {
		if mt, ok := extractJSONStringFieldBytes(before, "media_type"); ok && mt != "" {
			return mt, true
		}
		if mt, ok := extractJSONStringFieldBytes(after, "media_type"); ok && mt != "" {
			return mt, true
		}
		return "application/octet-stream", true
	}
	if typ, ok := extractJSONStringFieldBytes(after, "type"); ok && strings.EqualFold(typ, "base64") {
		if mt, ok := extractJSONStringFieldBytes(before, "media_type"); ok && mt != "" {
			return mt, true
		}
		if mt, ok := extractJSONStringFieldBytes(after, "media_type"); ok && mt != "" {
			return mt, true
		}
		return "application/octet-stream", true
	}

	// Check Gemini: "inlineData":{...} or "inline_data":{...} immediately before objStart.
	prefixStart := objStart - 64
	if prefixStart < 0 {
		prefixStart = 0
	}
	parentPrefix := bytes.TrimRight(raw[prefixStart:objStart], " \t\r\n")
	if len(parentPrefix) > 0 && parentPrefix[len(parentPrefix)-1] == ':' {
		parentKeyPart := bytes.TrimRight(parentPrefix[:len(parentPrefix)-1], " \t\r\n")
		if bytes.HasSuffix(parentKeyPart, []byte(`"inlineData"`)) || bytes.HasSuffix(parentKeyPart, []byte(`"inline_data"`)) {
			for _, k := range []string{"mimeType", "mime_type"} {
				if mt, ok := extractJSONStringFieldBytes(before, k); ok && mt != "" {
					return mt, true
				}
				if mt, ok := extractJSONStringFieldBytes(after, k); ok && mt != "" {
					return mt, true
				}
			}
			return "application/octet-stream", true
		}
	}

	return "", false
}

func extractJSONStringFieldBytes(window []byte, key string) (string, bool) {
	needle := `"` + key + `"`
	search := window
	for len(search) > 0 {
		idx := bytes.Index(search, []byte(needle))
		if idx < 0 {
			return "", false
		}
		p := idx + len(needle)
		for p < len(search) && isJSONSpace(search[p]) {
			p++
		}
		if p < len(search) && search[p] == ':' {
			p++
			for p < len(search) && isJSONSpace(search[p]) {
				p++
			}
			if p < len(search) && search[p] == '"' {
				start := p + 1
				end := start
				for end < len(search) && search[end] != '"' && search[end] != '\\' {
					end++
				}
				if end < len(search) && search[end] == '"' {
					return string(search[start:end]), true
				}
			}
		}
		search = search[idx+len(needle):]
	}
	return "", false
}

type assembledToolCall struct {
	id        string
	callType  string
	name      strings.Builder
	arguments strings.Builder
}

type assembledChoice struct {
	role             string
	content          strings.Builder
	reasoning        strings.Builder
	reasoningContent strings.Builder
	refusal          strings.Builder
	finishReason     string
	toolCalls        map[int]*assembledToolCall
}

// StreamResponseAssembler incrementally parses OpenAI-compatible SSE chunks and assembles a
// readable standard chat.completion JSON object within strict per-stream and global memory bounds.
// All accumulation is O(N) via strings.Builder and never blocks or fails the live stream.
type StreamResponseAssembler struct {
	mu                sync.Mutex
	scope             *DebugCaptureScope
	maxBytes          int
	accumulatedBytes  int
	reservedBytes     int64
	truncated         bool
	closed            bool
	hasAnyChunk       bool
	lineBuf           bytes.Buffer
	lineOverLimit     bool
	id                string
	created           int64
	model             string
	systemFingerprint string
	choices           map[int]*assembledChoice
	usage             map[string]any
}

// NewStreamResponseAssembler creates a bounded SSE-to-chat.completion assembler backed by scope.
func NewStreamResponseAssembler(scope *DebugCaptureScope, maxBytes int) *StreamResponseAssembler {
	if maxBytes <= 0 {
		maxBytes = DefaultDebugPayloadMaxBytes
	}
	return &StreamResponseAssembler{
		scope:    scope,
		maxBytes: maxBytes,
		choices:  make(map[int]*assembledChoice, 1),
	}
}

// WriteChunk feeds raw bytes from an SSE stream into the assembler.
// It never returns an error and never blocks on budget exhaustion.
func (a *StreamResponseAssembler) WriteChunk(p []byte) {
	if a == nil || len(p) == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return
	}

	remaining := p
	for len(remaining) > 0 {
		nl := bytes.IndexByte(remaining, '\n')
		if nl < 0 {
			a.appendLineFragmentLocked(remaining)
			break
		}
		a.appendLineFragmentLocked(remaining[:nl])
		a.flushLineLocked()
		remaining = remaining[nl+1:]
	}
}

func (a *StreamResponseAssembler) appendLineFragmentLocked(frag []byte) {
	if len(frag) == 0 || a.lineOverLimit {
		return
	}
	if a.lineBuf.Len()+len(frag) > maxSSELineBufferBytes {
		// Drop oversized single line to keep memory strictly bounded.
		a.releaseLineBufLocked()
		a.lineOverLimit = true
		a.truncated = true
		return
	}
	if !a.reserveLocked(int64(len(frag))) {
		a.releaseLineBufLocked()
		a.lineOverLimit = true
		a.truncated = true
		return
	}
	_, _ = a.lineBuf.Write(frag)
}

func (a *StreamResponseAssembler) releaseLineBufLocked() {
	if a.lineBuf.Len() > 0 {
		a.releaseLocked(int64(a.lineBuf.Len()))
		a.lineBuf.Reset()
	}
}

func (a *StreamResponseAssembler) flushLineLocked() {
	if a.lineOverLimit {
		a.lineOverLimit = false
		return
	}
	if a.lineBuf.Len() == 0 {
		return
	}
	line := strings.TrimSpace(a.lineBuf.String())
	a.releaseLineBufLocked()
	if line == "" || strings.HasPrefix(line, ":") {
		return
	}
	if !strings.HasPrefix(line, "data:") {
		return
	}
	payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
	if payload == "" || payload == "[DONE]" {
		return
	}
	a.consumeSSEJSONLocked([]byte(payload))
}

func (a *StreamResponseAssembler) consumeSSEJSONLocked(raw []byte) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var chunk map[string]any
	if err := dec.Decode(&chunk); err != nil {
		return
	}
	a.hasAnyChunk = true

	if id, ok := chunk["id"].(string); ok && id != "" && a.id == "" {
		a.id = id
	}
	if model, ok := chunk["model"].(string); ok && model != "" {
		a.model = model
	}
	if fp, ok := chunk["system_fingerprint"].(string); ok && fp != "" {
		a.systemFingerprint = fp
	}
	if created, ok := asInt64(chunk["created"]); ok && created > 0 && a.created == 0 {
		a.created = created
	}
	if u, ok := chunk["usage"].(map[string]any); ok && len(u) > 0 {
		a.usage = u
	}

	choices, _ := chunk["choices"].([]any)
	for _, item := range choices {
		cMap, ok := item.(map[string]any)
		if !ok {
			continue
		}
		idx := 0
		if v, ok := asInt64(cMap["index"]); ok && v >= 0 {
			idx = int(v)
		}
		choice := a.choices[idx]
		if choice == nil {
			choice = &assembledChoice{role: "assistant"}
			a.choices[idx] = choice
		}
		if fr, ok := cMap["finish_reason"].(string); ok && fr != "" {
			choice.finishReason = fr
		}
		delta, _ := cMap["delta"].(map[string]any)
		if delta == nil {
			// Some gateways emit a final non-delta message object in SSE.
			delta, _ = cMap["message"].(map[string]any)
		}
		if delta == nil {
			continue
		}
		if role, ok := delta["role"].(string); ok && role != "" {
			choice.role = role
		}
		if s, ok := delta["content"].(string); ok && s != "" {
			a.appendBuilderLocked(&choice.content, s)
		}
		if s, ok := delta["reasoning"].(string); ok && s != "" {
			a.appendBuilderLocked(&choice.reasoning, s)
		}
		if s, ok := delta["reasoning_content"].(string); ok && s != "" {
			a.appendBuilderLocked(&choice.reasoningContent, s)
		}
		if s, ok := delta["refusal"].(string); ok && s != "" {
			a.appendBuilderLocked(&choice.refusal, s)
		}
		if tcs, ok := delta["tool_calls"].([]any); ok {
			if choice.toolCalls == nil {
				choice.toolCalls = make(map[int]*assembledToolCall, len(tcs))
			}
			for tcPos, tcRaw := range tcs {
				tcMap, ok := tcRaw.(map[string]any)
				if !ok {
					continue
				}
				tcIdx := tcPos
				if v, ok := asInt64(tcMap["index"]); ok && v >= 0 {
					tcIdx = int(v)
				}
				tc := choice.toolCalls[tcIdx]
				if tc == nil {
					tc = &assembledToolCall{callType: "function"}
					choice.toolCalls[tcIdx] = tc
				}
				if id, ok := tcMap["id"].(string); ok && id != "" {
					tc.id = id
				}
				if typ, ok := tcMap["type"].(string); ok && typ != "" {
					tc.callType = typ
				}
				if fn, ok := tcMap["function"].(map[string]any); ok {
					if name, ok := fn["name"].(string); ok && name != "" {
						a.appendBuilderLocked(&tc.name, name)
					}
					if args, ok := fn["arguments"].(string); ok && args != "" {
						a.appendBuilderLocked(&tc.arguments, args)
					}
				}
			}
		}
	}
}

func (a *StreamResponseAssembler) appendBuilderLocked(dst *strings.Builder, s string) {
	if s == "" {
		return
	}
	if a.accumulatedBytes >= a.maxBytes {
		a.truncated = true
		return
	}
	remain := a.maxBytes - a.accumulatedBytes
	toWrite := s
	if len(toWrite) > remain {
		toWrite, _ = TruncateUTF8String(toWrite, remain)
		a.truncated = true
	}
	if len(toWrite) == 0 {
		a.truncated = true
		return
	}
	if !a.reserveLocked(int64(len(toWrite))) {
		a.truncated = true
		return
	}
	_, _ = dst.WriteString(toWrite)
	a.accumulatedBytes += len(toWrite)
}

func (a *StreamResponseAssembler) reserveLocked(n int64) bool {
	if n <= 0 {
		return true
	}
	if a.scope != nil && !a.scope.Reserve(n) {
		return false
	}
	a.reservedBytes += n
	return true
}

func (a *StreamResponseAssembler) releaseLocked(n int64) {
	if n <= 0 {
		return
	}
	if n > a.reservedBytes {
		n = a.reservedBytes
	}
	a.reservedBytes -= n
	if a.scope != nil && n > 0 {
		a.scope.Release(n)
	}
}

// Finalize flushes any trailing line, builds the standard chat.completion JSON string,
// reconciles the scope reservation to the exact final byte size, and releases temporary state.
func (a *StreamResponseAssembler) Finalize(fallbackModel string) (string, bool) {
	if a == nil {
		return "", false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return "", a.truncated
	}
	a.flushLineLocked()
	a.closed = true

	if !a.hasAnyChunk {
		a.releaseLocked(a.reservedBytes)
		return "", a.truncated
	}

	model := a.model
	if model == "" {
		model = fallbackModel
	}
	obj := map[string]any{
		"object": "chat.completion",
		"model":  model,
	}
	if a.id != "" {
		obj["id"] = a.id
	}
	if a.created > 0 {
		obj["created"] = a.created
	}
	if a.systemFingerprint != "" {
		obj["system_fingerprint"] = a.systemFingerprint
	}

	choiceIndices := make([]int, 0, len(a.choices))
	for idx := range a.choices {
		choiceIndices = append(choiceIndices, idx)
	}
	sort.Ints(choiceIndices)

	choicesOut := make([]map[string]any, 0, len(choiceIndices))
	for _, idx := range choiceIndices {
		c := a.choices[idx]
		role := c.role
		if role == "" {
			role = "assistant"
		}
		msg := map[string]any{
			"role": role,
		}
		if c.content.Len() > 0 || (len(c.toolCalls) == 0 && c.refusal.Len() == 0) {
			msg["content"] = c.content.String()
		}
		if c.reasoning.Len() > 0 {
			msg["reasoning"] = c.reasoning.String()
		}
		if c.reasoningContent.Len() > 0 {
			msg["reasoning_content"] = c.reasoningContent.String()
		}
		if c.refusal.Len() > 0 {
			msg["refusal"] = c.refusal.String()
		}
		if len(c.toolCalls) > 0 {
			tcIndices := make([]int, 0, len(c.toolCalls))
			for tcIdx := range c.toolCalls {
				tcIndices = append(tcIndices, tcIdx)
			}
			sort.Ints(tcIndices)
			tcsOut := make([]map[string]any, 0, len(tcIndices))
			for _, tcIdx := range tcIndices {
				tc := c.toolCalls[tcIdx]
				tcsOut = append(tcsOut, map[string]any{
					"id":   tc.id,
					"type": tc.callType,
					"function": map[string]any{
						"name":      tc.name.String(),
						"arguments": tc.arguments.String(),
					},
				})
			}
			msg["tool_calls"] = tcsOut
		}
		choiceObj := map[string]any{
			"index":   idx,
			"message": msg,
		}
		if c.finishReason != "" {
			choiceObj["finish_reason"] = c.finishReason
		} else {
			choiceObj["finish_reason"] = nil
		}
		choicesOut = append(choicesOut, choiceObj)
	}
	obj["choices"] = choicesOut
	if len(a.usage) > 0 {
		obj["usage"] = a.usage
	}

	raw, err := json.Marshal(obj)
	if err != nil {
		a.releaseLocked(a.reservedBytes)
		return "", true
	}

	text, wasTrunc := CompactAndTruncateDebugPayload(raw, a.maxBytes)
	finalTrunc := a.truncated || wasTrunc

	// Reconcile reserved bytes with final string length so caller's scope accurately owns text.
	want := int64(len(text))
	if want > a.reservedBytes {
		delta := want - a.reservedBytes
		if !a.reserveLocked(delta) {
			// Budget exhausted for final JSON overhead: release everything and degrade gracefully.
			a.releaseLocked(a.reservedBytes)
			a.choices = nil
			a.usage = nil
			return "", true
		}
	} else if want < a.reservedBytes {
		a.releaseLocked(a.reservedBytes - want)
	}

	// Clear internal builders so GC can reclaim them immediately.
	a.choices = nil
	a.usage = nil
	// Ownership of a.reservedBytes stays in a.scope (released when the scope is released).
	a.reservedBytes = 0
	return text, finalTrunc
}

// Release releases all bytes held by an un-finalized assembler (e.g. on cancellation or early exit).
func (a *StreamResponseAssembler) Release() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.releaseLineBufLocked()
	a.releaseLocked(a.reservedBytes)
	a.choices = nil
	a.usage = nil
	a.closed = true
}
