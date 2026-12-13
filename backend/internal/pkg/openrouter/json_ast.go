package openrouter

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	DefaultMaxJSONDepth = 32
	DefaultMaxJSONNodes = 4096
	DefaultMaxJSONBytes = 2 * 1024 * 1024 // 2 MiB
)

var (
	ErrDuplicateJSONKey     = errors.New("duplicate JSON object key")
	ErrJSONDepthExceeded    = errors.New("JSON nesting depth limit exceeded")
	ErrJSONNodesExceeded    = errors.New("JSON node count limit exceeded")
	ErrJSONSizeExceeded     = errors.New("JSON byte size limit exceeded")
	ErrJSONInvalidSyntax    = errors.New("invalid JSON syntax")
	ErrNumericPrecisionLoss = errors.New("numeric value cannot be faithfully represented without precision loss")
)

type JSONKind uint8

const (
	JSONNull JSONKind = iota
	JSONBool
	JSONNumber
	JSONString
	JSONArray
	JSONObject
)

func (k JSONKind) String() string {
	switch k {
	case JSONNull:
		return "null"
	case JSONBool:
		return "boolean"
	case JSONNumber:
		return "number"
	case JSONString:
		return "string"
	case JSONArray:
		return "array"
	case JSONObject:
		return "object"
	default:
		return "unknown"
	}
}

type JSONMember struct {
	Key   string
	Value *JSONValue
}

// JSONValue is a lossless JSON AST node that preserves object key ordering,
// rejects duplicate keys during parsing, and retains exact numeric lexemes.
type JSONValue struct {
	Kind   JSONKind
	Bool   bool
	NumRaw string
	Str    string
	Array  []*JSONValue
	Object []JSONMember
}

type ParseOptions struct {
	MaxDepth int
	MaxNodes int
	MaxBytes int
}

func (o ParseOptions) withDefaults() ParseOptions {
	if o.MaxDepth <= 0 {
		o.MaxDepth = DefaultMaxJSONDepth
	}
	if o.MaxNodes <= 0 {
		o.MaxNodes = DefaultMaxJSONNodes
	}
	if o.MaxBytes <= 0 {
		o.MaxBytes = DefaultMaxJSONBytes
	}
	return o
}

// ParseJSONStrict parses RFC 8259 JSON into a lossless AST, rejecting duplicate
// keys at every nesting level and enforcing depth, node, and byte limits.
func ParseJSONStrict(data []byte, opts ParseOptions) (*JSONValue, error) {
	opts = opts.withDefaults()
	if len(data) > opts.MaxBytes {
		return nil, fmt.Errorf("%w: %d > %d", ErrJSONSizeExceeded, len(data), opts.MaxBytes)
	}
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("%w: invalid UTF-8", ErrJSONInvalidSyntax)
	}
	p := &jsonParser{
		src:      data,
		maxDepth: opts.MaxDepth,
		maxNodes: opts.MaxNodes,
	}
	p.skipWS()
	if p.pos >= len(p.src) {
		return nil, fmt.Errorf("%w: empty input", ErrJSONInvalidSyntax)
	}
	v, err := p.parseValue(0)
	if err != nil {
		return nil, err
	}
	p.skipWS()
	if p.pos != len(p.src) {
		return nil, fmt.Errorf("%w: unexpected trailing data at byte %d", ErrJSONInvalidSyntax, p.pos)
	}
	return v, nil
}

type jsonParser struct {
	src      []byte
	pos      int
	nodes    int
	maxDepth int
	maxNodes int
}

func (p *jsonParser) bumpNode() error {
	p.nodes++
	if p.nodes > p.maxNodes {
		return fmt.Errorf("%w: > %d", ErrJSONNodesExceeded, p.maxNodes)
	}
	return nil
}

func (p *jsonParser) skipWS() {
	for p.pos < len(p.src) {
		switch p.src[p.pos] {
		case ' ', '\t', '\r', '\n':
			p.pos++
		default:
			return
		}
	}
}

func (p *jsonParser) parseValue(depth int) (*JSONValue, error) {
	if err := p.bumpNode(); err != nil {
		return nil, err
	}
	p.skipWS()
	if p.pos >= len(p.src) {
		return nil, fmt.Errorf("%w: unexpected end of input", ErrJSONInvalidSyntax)
	}
	switch p.src[p.pos] {
	case '{':
		if depth >= p.maxDepth {
			return nil, fmt.Errorf("%w: > %d", ErrJSONDepthExceeded, p.maxDepth)
		}
		return p.parseObject(depth + 1)
	case '[':
		if depth >= p.maxDepth {
			return nil, fmt.Errorf("%w: > %d", ErrJSONDepthExceeded, p.maxDepth)
		}
		return p.parseArray(depth + 1)
	case '"':
		s, err := p.parseString()
		if err != nil {
			return nil, err
		}
		return &JSONValue{Kind: JSONString, Str: s}, nil
	case 't':
		if bytes.HasPrefix(p.src[p.pos:], []byte("true")) {
			p.pos += 4
			return &JSONValue{Kind: JSONBool, Bool: true}, nil
		}
		return nil, fmt.Errorf("%w: invalid literal at byte %d", ErrJSONInvalidSyntax, p.pos)
	case 'f':
		if bytes.HasPrefix(p.src[p.pos:], []byte("false")) {
			p.pos += 5
			return &JSONValue{Kind: JSONBool, Bool: false}, nil
		}
		return nil, fmt.Errorf("%w: invalid literal at byte %d", ErrJSONInvalidSyntax, p.pos)
	case 'n':
		if bytes.HasPrefix(p.src[p.pos:], []byte("null")) {
			p.pos += 4
			return &JSONValue{Kind: JSONNull}, nil
		}
		return nil, fmt.Errorf("%w: invalid literal at byte %d", ErrJSONInvalidSyntax, p.pos)
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		raw, err := p.parseNumber()
		if err != nil {
			return nil, err
		}
		return &JSONValue{Kind: JSONNumber, NumRaw: raw}, nil
	default:
		return nil, fmt.Errorf("%w: unexpected character %q at byte %d", ErrJSONInvalidSyntax, p.src[p.pos], p.pos)
	}
}

func (p *jsonParser) parseObject(depth int) (*JSONValue, error) {
	p.pos++ // skip '{'
	p.skipWS()
	out := &JSONValue{Kind: JSONObject}
	if p.pos < len(p.src) && p.src[p.pos] == '}' {
		p.pos++
		return out, nil
	}
	seen := make(map[string]struct{})
	for {
		p.skipWS()
		if p.pos >= len(p.src) || p.src[p.pos] != '"' {
			return nil, fmt.Errorf("%w: expected object key string at byte %d", ErrJSONInvalidSyntax, p.pos)
		}
		key, err := p.parseString()
		if err != nil {
			return nil, err
		}
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("%w: %q", ErrDuplicateJSONKey, key)
		}
		seen[key] = struct{}{}

		p.skipWS()
		if p.pos >= len(p.src) || p.src[p.pos] != ':' {
			return nil, fmt.Errorf("%w: expected ':' after key %q at byte %d", ErrJSONInvalidSyntax, key, p.pos)
		}
		p.pos++
		val, err := p.parseValue(depth)
		if err != nil {
			return nil, err
		}
		out.Object = append(out.Object, JSONMember{Key: key, Value: val})

		p.skipWS()
		if p.pos >= len(p.src) {
			return nil, fmt.Errorf("%w: unterminated object", ErrJSONInvalidSyntax)
		}
		if p.src[p.pos] == '}' {
			p.pos++
			return out, nil
		}
		if p.src[p.pos] != ',' {
			return nil, fmt.Errorf("%w: expected ',' or '}' in object at byte %d", ErrJSONInvalidSyntax, p.pos)
		}
		p.pos++
	}
}

func (p *jsonParser) parseArray(depth int) (*JSONValue, error) {
	p.pos++ // skip '['
	p.skipWS()
	out := &JSONValue{Kind: JSONArray}
	if p.pos < len(p.src) && p.src[p.pos] == ']' {
		p.pos++
		return out, nil
	}
	for {
		val, err := p.parseValue(depth)
		if err != nil {
			return nil, err
		}
		out.Array = append(out.Array, val)

		p.skipWS()
		if p.pos >= len(p.src) {
			return nil, fmt.Errorf("%w: unterminated array", ErrJSONInvalidSyntax)
		}
		if p.src[p.pos] == ']' {
			p.pos++
			return out, nil
		}
		if p.src[p.pos] != ',' {
			return nil, fmt.Errorf("%w: expected ',' or ']' in array at byte %d", ErrJSONInvalidSyntax, p.pos)
		}
		p.pos++
	}
}

func (p *jsonParser) parseString() (string, error) {
	if p.pos >= len(p.src) || p.src[p.pos] != '"' {
		return "", fmt.Errorf("%w: expected '\"' at byte %d", ErrJSONInvalidSyntax, p.pos)
	}
	p.pos++
	start := p.pos
	var buf bytes.Buffer
	hasEscape := false

	for p.pos < len(p.src) {
		c := p.src[p.pos]
		if c == '"' {
			if !hasEscape {
				s := string(p.src[start:p.pos])
				p.pos++
				return s, nil
			}
			buf.Write(p.src[start:p.pos])
			p.pos++
			return buf.String(), nil
		}
		if c < 0x20 {
			return "", fmt.Errorf("%w: unescaped control character 0x%02x in string at byte %d", ErrJSONInvalidSyntax, c, p.pos)
		}
		if c == '\\' {
			if !hasEscape {
				hasEscape = true
			}
			buf.Write(p.src[start:p.pos])
			p.pos++
			if p.pos >= len(p.src) {
				return "", fmt.Errorf("%w: unterminated escape sequence", ErrJSONInvalidSyntax)
			}
			esc := p.src[p.pos]
			p.pos++
			switch esc {
			case '"', '\\', '/':
				buf.WriteByte(esc)
			case 'b':
				buf.WriteByte('\b')
			case 'f':
				buf.WriteByte('\f')
			case 'n':
				buf.WriteByte('\n')
			case 'r':
				buf.WriteByte('\r')
			case 't':
				buf.WriteByte('\t')
			case 'u':
				r, err := p.parseHex4()
				if err != nil {
					return "", err
				}
				if utf16.IsSurrogate(r) {
					// Reject lone low surrogates, lone high surrogates, and broken pairs
					// instead of silently replacing with U+FFFD or swallowing following chars.
					if r < 0xD800 || r > 0xDBFF {
						return "", fmt.Errorf("%w: unexpected lone low UTF-16 surrogate \\u%04x", ErrJSONInvalidSyntax, r)
					}
					if p.pos+6 > len(p.src) || p.src[p.pos] != '\\' || p.src[p.pos+1] != 'u' {
						return "", fmt.Errorf("%w: lone high UTF-16 surrogate \\u%04x", ErrJSONInvalidSyntax, r)
					}
					p.pos += 2
					r2, err := p.parseHex4()
					if err != nil {
						return "", err
					}
					if r2 < 0xDC00 || r2 > 0xDFFF {
						return "", fmt.Errorf("%w: invalid UTF-16 surrogate pair \\u%04x\\u%04x", ErrJSONInvalidSyntax, r, r2)
					}
					buf.WriteRune(utf16.DecodeRune(r, r2))
				} else {
					buf.WriteRune(r)
				}
			default:
				return "", fmt.Errorf("%w: invalid escape \\%c at byte %d", ErrJSONInvalidSyntax, esc, p.pos-1)
			}
			start = p.pos
			continue
		}
		p.pos++
	}
	return "", fmt.Errorf("%w: unterminated string", ErrJSONInvalidSyntax)
}

func (p *jsonParser) parseHex4() (rune, error) {
	if p.pos+4 > len(p.src) {
		return 0, fmt.Errorf("%w: truncated \\u escape", ErrJSONInvalidSyntax)
	}
	v, err := strconv.ParseUint(string(p.src[p.pos:p.pos+4]), 16, 16)
	if err != nil {
		return 0, fmt.Errorf("%w: invalid \\u hex escape at byte %d", ErrJSONInvalidSyntax, p.pos)
	}
	p.pos += 4
	return rune(v), nil
}

func (p *jsonParser) parseNumber() (string, error) {
	start := p.pos
	if p.pos < len(p.src) && p.src[p.pos] == '-' {
		p.pos++
	}
	if p.pos >= len(p.src) {
		return "", fmt.Errorf("%w: invalid number at byte %d", ErrJSONInvalidSyntax, start)
	}
	if p.src[p.pos] == '0' {
		p.pos++
		if p.pos < len(p.src) && p.src[p.pos] >= '0' && p.src[p.pos] <= '9' {
			return "", fmt.Errorf("%w: leading zero in number at byte %d", ErrJSONInvalidSyntax, start)
		}
	} else if p.src[p.pos] >= '1' && p.src[p.pos] <= '9' {
		for p.pos < len(p.src) && p.src[p.pos] >= '0' && p.src[p.pos] <= '9' {
			p.pos++
		}
	} else {
		return "", fmt.Errorf("%w: invalid number at byte %d", ErrJSONInvalidSyntax, start)
	}

	if p.pos < len(p.src) && p.src[p.pos] == '.' {
		p.pos++
		if p.pos >= len(p.src) || p.src[p.pos] < '0' || p.src[p.pos] > '9' {
			return "", fmt.Errorf("%w: missing fractional digits at byte %d", ErrJSONInvalidSyntax, p.pos)
		}
		for p.pos < len(p.src) && p.src[p.pos] >= '0' && p.src[p.pos] <= '9' {
			p.pos++
		}
	}

	if p.pos < len(p.src) && (p.src[p.pos] == 'e' || p.src[p.pos] == 'E') {
		p.pos++
		if p.pos < len(p.src) && (p.src[p.pos] == '+' || p.src[p.pos] == '-') {
			p.pos++
		}
		if p.pos >= len(p.src) || p.src[p.pos] < '0' || p.src[p.pos] > '9' {
			return "", fmt.Errorf("%w: missing exponent digits at byte %d", ErrJSONInvalidSyntax, p.pos)
		}
		for p.pos < len(p.src) && p.src[p.pos] >= '0' && p.src[p.pos] <= '9' {
			p.pos++
		}
	}

	return string(p.src[start:p.pos]), nil
}

// Get looks up an object member by key.
func (v *JSONValue) Get(key string) (*JSONValue, bool) {
	if v == nil || v.Kind != JSONObject {
		return nil, false
	}
	for i := range v.Object {
		if v.Object[i].Key == key {
			return v.Object[i].Value, true
		}
	}
	return nil, false
}

// Set replaces an existing key in place or appends a new member.
func (v *JSONValue) Set(key string, val *JSONValue) {
	if v == nil || v.Kind != JSONObject {
		return
	}
	for i := range v.Object {
		if v.Object[i].Key == key {
			v.Object[i].Value = val
			return
		}
	}
	v.Object = append(v.Object, JSONMember{Key: key, Value: val})
}

// Delete removes a key from an object while preserving order of remaining keys.
func (v *JSONValue) Delete(key string) {
	if v == nil || v.Kind != JSONObject {
		return
	}
	for i := range v.Object {
		if v.Object[i].Key == key {
			v.Object = append(v.Object[:i], v.Object[i+1:]...)
			return
		}
	}
}

// Clone deep-copies the AST.
func (v *JSONValue) Clone() *JSONValue {
	if v == nil {
		return nil
	}
	cp := &JSONValue{
		Kind:   v.Kind,
		Bool:   v.Bool,
		NumRaw: v.NumRaw,
		Str:    v.Str,
	}
	if v.Kind == JSONArray && len(v.Array) > 0 {
		cp.Array = make([]*JSONValue, len(v.Array))
		for i, elem := range v.Array {
			cp.Array[i] = elem.Clone()
		}
	}
	if v.Kind == JSONObject && len(v.Object) > 0 {
		cp.Object = make([]JSONMember, len(v.Object))
		for i, m := range v.Object {
			cp.Object[i] = JSONMember{Key: m.Key, Value: m.Value.Clone()}
		}
	}
	return cp
}

// MarshalBytes serializes the AST losslessly into compact UTF-8 JSON bytes.
func (v *JSONValue) MarshalBytes() ([]byte, error) {
	var buf bytes.Buffer
	if err := v.writeTo(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (v *JSONValue) writeTo(buf *bytes.Buffer) error {
	if v == nil {
		buf.WriteString("null")
		return nil
	}
	switch v.Kind {
	case JSONNull:
		buf.WriteString("null")
	case JSONBool:
		if v.Bool {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case JSONNumber:
		buf.WriteString(v.NumRaw)
	case JSONString:
		b, err := marshalJSONStringNoEscapeHTML(v.Str)
		if err != nil {
			return err
		}
		buf.Write(b)
	case JSONArray:
		buf.WriteByte('[')
		for i, elem := range v.Array {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := elem.writeTo(buf); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	case JSONObject:
		buf.WriteByte('{')
		for i, m := range v.Object {
			if i > 0 {
				buf.WriteByte(',')
			}
			kb, err := marshalJSONStringNoEscapeHTML(m.Key)
			if err != nil {
				return err
			}
			buf.Write(kb)
			buf.WriteByte(':')
			if err := m.Value.writeTo(buf); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	default:
		return fmt.Errorf("unsupported JSON kind: %d", v.Kind)
	}
	return nil
}

func marshalJSONStringNoEscapeHTML(s string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return nil, err
	}
	b := buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	return b, nil
}

// ParseDecimalRat converts a valid JSON number lexeme into an exact *big.Rat.
// It rejects absurdly large exponents to prevent memory amplification.
func ParseDecimalRat(raw string) (*big.Rat, error) {
	if len(raw) == 0 || len(raw) > 256 {
		return nil, fmt.Errorf("%w: invalid number length", ErrJSONInvalidSyntax)
	}
	// Bound exponent magnitude to avoid huge big.Int allocations on e.g. 1e9999999.
	for i := 0; i < len(raw); i++ {
		if raw[i] == 'e' || raw[i] == 'E' {
			expVal, err := strconv.ParseInt(raw[i+1:], 10, 64)
			if err != nil || expVal > 308 || expVal < -308 {
				return nil, fmt.Errorf("%w: exponent out of supported range (%s)", ErrNumericPrecisionLoss, raw)
			}
			break
		}
	}
	r, ok := new(big.Rat).SetString(raw)
	if !ok {
		return nil, fmt.Errorf("%w: invalid decimal %q", ErrJSONInvalidSyntax, raw)
	}
	return r, nil
}

// JSONEqual compares two lossless JSON AST values using JSON Schema equality
// semantics (exact mathematical equality for numbers, order-independent keys for objects).
func JSONEqual(a, b *JSONValue) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Kind != b.Kind {
		return false
	}
	switch a.Kind {
	case JSONNull:
		return true
	case JSONBool:
		return a.Bool == b.Bool
	case JSONString:
		return a.Str == b.Str
	case JSONNumber:
		ra, errA := ParseDecimalRat(a.NumRaw)
		rb, errB := ParseDecimalRat(b.NumRaw)
		if errA != nil || errB != nil {
			return a.NumRaw == b.NumRaw
		}
		return ra.Cmp(rb) == 0
	case JSONArray:
		if len(a.Array) != len(b.Array) {
			return false
		}
		for i := range a.Array {
			if !JSONEqual(a.Array[i], b.Array[i]) {
				return false
			}
		}
		return true
	case JSONObject:
		if len(a.Object) != len(b.Object) {
			return false
		}
		for _, m := range a.Object {
			bv, ok := b.Get(m.Key)
			if !ok || !JSONEqual(m.Value, bv) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// ProjectForValidator projects a lossless JSON AST to Go native values compatible
// with google/jsonschema-go v0.4.2.
//   - Exact integers fitting in int64/uint64 are projected as int64/uint64 so v0.4.2
//     recognizes them as JSON integers without float64 rounding.
//   - Integers exceeding 64-bit range or fractional decimals that round to an integer
//     in float64 (or overflow to Inf/NaN) return ErrNumericPrecisionLoss so v0.4.2
//     never silently misclassifies them.
func (v *JSONValue) ProjectForValidator() (any, error) {
	if v == nil {
		return nil, nil
	}
	switch v.Kind {
	case JSONNull:
		return nil, nil
	case JSONBool:
		return v.Bool, nil
	case JSONString:
		return v.Str, nil
	case JSONNumber:
		rat, err := ParseDecimalRat(v.NumRaw)
		if err != nil {
			return nil, err
		}
		if rat.IsInt() {
			bi := rat.Num()
			if bi.IsInt64() {
				return bi.Int64(), nil
			}
			if bi.IsUint64() {
				return bi.Uint64(), nil
			}
			return nil, fmt.Errorf("%w: integer %s exceeds 64-bit range", ErrNumericPrecisionLoss, v.NumRaw)
		}
		f, _ := rat.Float64()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("%w: non-finite number %s", ErrNumericPrecisionLoss, v.NumRaw)
		}
		if math.Trunc(f) == f {
			return nil, fmt.Errorf("%w: decimal %s rounds to integer in float64", ErrNumericPrecisionLoss, v.NumRaw)
		}
		return f, nil
	case JSONArray:
		arr := make([]any, len(v.Array))
		for i, elem := range v.Array {
			p, err := elem.ProjectForValidator()
			if err != nil {
				return nil, err
			}
			arr[i] = p
		}
		return arr, nil
	case JSONObject:
		obj := make(map[string]any, len(v.Object))
		for _, m := range v.Object {
			p, err := m.Value.ProjectForValidator()
			if err != nil {
				return nil, err
			}
			obj[m.Key] = p
		}
		return obj, nil
	default:
		return nil, fmt.Errorf("unsupported JSON kind: %d", v.Kind)
	}
}

// EstimatedMemoryBytes returns a conservative estimate of the heap bytes retained
// by this AST subtree so cross-round retained ASTs can hold an accurate memory
// budget reservation until released.
func (v *JSONValue) EstimatedMemoryBytes() int64 {
	if v == nil {
		return 0
	}
	const nodeOverhead int64 = 64
	total := nodeOverhead
	switch v.Kind {
	case JSONString:
		total += int64(len(v.Str))
	case JSONNumber:
		total += int64(len(v.NumRaw))
	case JSONArray:
		total += int64(len(v.Array)) * 8
		for _, elem := range v.Array {
			total += elem.EstimatedMemoryBytes()
		}
	case JSONObject:
		for _, m := range v.Object {
			total += 32 + int64(len(m.Key)) + m.Value.EstimatedMemoryBytes()
		}
	}
	return total
}

// EscapeJSONPointerToken encodes a single RFC 6901 JSON Pointer reference token.
func EscapeJSONPointerToken(tok string) string {
	var buf bytes.Buffer
	buf.Grow(len(tok))
	for i := 0; i < len(tok); i++ {
		switch tok[i] {
		case '~':
			buf.WriteString("~0")
		case '/':
			buf.WriteString("~1")
		default:
			buf.WriteByte(tok[i])
		}
	}
	return buf.String()
}

// JoinJSONPointer appends a single reference token to an RFC 6901 JSON Pointer.
func JoinJSONPointer(base, token string) string {
	return base + "/" + EscapeJSONPointerToken(token)
}
