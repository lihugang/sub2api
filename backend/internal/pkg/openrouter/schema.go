package openrouter

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"
)

const (
	MaxSchemaBytes      = 256 * 1024 // 256 KiB
	MaxSchemaDepth      = 24
	MaxSchemaNodes      = 2048
	MaxCompileSteps     = 4096
	MaxCombinatorFanout = 256
	MaxValidateSteps    = 8192

	// Safe IEEE-754 float64 integer boundary (2^53 - 1).
	maxSafeFloat64Int = int64(9007199254740991)
)

// RequestError represents a client-facing validation error (e.g. HTTP 400).
type RequestError struct {
	StatusCode int
	Code       string
	Message    string
}

func (e *RequestError) Error() string {
	return e.Message
}

func badRequestErr(code, msg string) *RequestError {
	return &RequestError{
		StatusCode: http.StatusBadRequest,
		Code:       code,
		Message:    msg,
	}
}

// ValidationError describes a single schema validation failure with an RFC 6901 instance path.
type ValidationError struct {
	InstancePath      string `json:"instance_path"`
	Keyword           string `json:"keyword"`
	Message           string `json:"message"`
	Localizable       bool   `json:"localizable"`
	RequiresNullWrite bool   `json:"requires_null_write,omitempty"`
}

// ValidationResult summarizes lossless schema validation of an instance AST.
type ValidationResult struct {
	Valid              bool              `json:"valid"`
	Errors             []ValidationError `json:"errors,omitempty"`
	WorkBudgetExceeded bool              `json:"work_budget_exceeded,omitempty"`
}

// CanUseIncrementalPatch reports whether errors can safely be repaired via a
// scoped RFC 7396 merge patch instead of regenerating the full JSON document.
func (r *ValidationResult) CanUseIncrementalPatch(instance *JSONValue, rootIsObject bool) (bool, []string) {
	if r == nil || r.Valid || r.WorkBudgetExceeded || len(r.Errors) == 0 {
		return false, nil
	}
	if !rootIsObject || instance == nil || instance.Kind != JSONObject {
		return false, nil
	}

	seen := make(map[string]struct{}, len(r.Errors))
	paths := make([]string, 0, len(r.Errors))
	for _, e := range r.Errors {
		if !e.Localizable || e.RequiresNullWrite || e.InstancePath == "" {
			return false, nil
		}
		target := resolvePatchTargetPath(instance, e.InstancePath)
		if target == "" {
			return false, nil
		}
		if _, exists := seen[target]; !exists {
			seen[target] = struct{}{}
			paths = append(paths, target)
		}
	}
	if len(paths) == 0 {
		return false, nil
	}
	return true, paths
}

// resolvePatchTargetPath maps an RFC 6901 instance error path to the narrowest
// RFC 7396 patchable path: if any ancestor along the path is a JSON array,
// RFC 7396 replaces arrays wholesale, so the target path stops at that array.
func resolvePatchTargetPath(root *JSONValue, pointer string) string {
	if pointer == "" || !strings.HasPrefix(pointer, "/") {
		return ""
	}
	tokens := splitJSONPointer(pointer)
	cur := root
	built := ""
	for _, tok := range tokens {
		built = JoinJSONPointer(built, tok)
		if cur == nil {
			// Missing intermediate/leaf property inside an object: keep full pointer.
			continue
		}
		switch cur.Kind {
		case JSONObject:
			next, ok := cur.Get(tok)
			if !ok {
				cur = nil
			} else {
				cur = next
				if cur.Kind == JSONArray {
					return built
				}
			}
		case JSONArray:
			// Already inside an array; should have returned on entering the array.
			return built
		default:
			// Trying to descend into a scalar: replace that scalar at current built path.
			return built
		}
	}
	return built
}

func splitJSONPointer(pointer string) []string {
	if pointer == "" || pointer == "/" {
		return nil
	}
	parts := strings.Split(strings.TrimPrefix(pointer, "/"), "/")
	out := make([]string, len(parts))
	for i, p := range parts {
		p = strings.ReplaceAll(p, "~1", "/")
		p = strings.ReplaceAll(p, "~0", "~")
		out[i] = p
	}
	return out
}

type compiledPatternProp struct {
	pattern string
	re      *regexp.Regexp
	schema  *JSONValue
}

// CompiledResponseFormat holds a compiled json_schema or json_object specification.
type CompiledResponseFormat struct {
	Type           string
	Name           string
	Description    string
	Strict         bool
	RawSchemaBytes []byte
	SchemaAST      *JSONValue
	RootType       string
	Defs           map[string]*JSONValue // key: "#/$defs/<k>" or "#/definitions/<k>"
	ResidualCache  map[*JSONValue]*jsonschema.Resolved
	PatternCache   map[*JSONValue][]compiledPatternProp
}

// CompileResponseFormat validates and compiles an OpenAI/OpenRouter response_format JSON object.
func CompileResponseFormat(raw []byte) (*CompiledResponseFormat, error) {
	if len(raw) > MaxSchemaBytes {
		return nil, badRequestErr("INVALID_RESPONSE_FORMAT", fmt.Sprintf("response_format exceeds maximum size of %d bytes", MaxSchemaBytes))
	}
	rfAST, err := ParseJSONStrict(raw, ParseOptions{
		MaxDepth: MaxSchemaDepth + 4,
		MaxNodes: MaxSchemaNodes + 64,
		MaxBytes: MaxSchemaBytes,
	})
	if err != nil {
		return nil, badRequestErr("INVALID_RESPONSE_FORMAT", "invalid response_format JSON: "+err.Error())
	}
	if rfAST.Kind != JSONObject {
		return nil, badRequestErr("INVALID_RESPONSE_FORMAT", "response_format must be a JSON object")
	}

	typeVal, ok := rfAST.Get("type")
	if !ok || typeVal.Kind != JSONString {
		return nil, badRequestErr("INVALID_RESPONSE_FORMAT", "response_format.type must be a string")
	}

	switch typeVal.Str {
	case "text":
		return nil, nil
	case "json_object":
		return &CompiledResponseFormat{
			Type:     "json_object",
			RootType: "object",
		}, nil
	case "json_schema":
		return compileJSONSchemaFormat(rfAST)
	default:
		return nil, badRequestErr("INVALID_RESPONSE_FORMAT", fmt.Sprintf("unsupported response_format.type %q", typeVal.Str))
	}
}

func compileJSONSchemaFormat(rfAST *JSONValue) (*CompiledResponseFormat, error) {
	jsVal, ok := rfAST.Get("json_schema")
	if !ok || jsVal.Kind != JSONObject {
		return nil, badRequestErr("INVALID_RESPONSE_FORMAT", "response_format.json_schema must be a JSON object")
	}

	name := "response"
	if n, ok := jsVal.Get("name"); ok {
		if n.Kind != JSONString || strings.TrimSpace(n.Str) == "" {
			return nil, badRequestErr("INVALID_RESPONSE_FORMAT", "response_format.json_schema.name must be a non-empty string")
		}
		name = strings.TrimSpace(n.Str)
	}
	description := ""
	if d, ok := jsVal.Get("description"); ok && d.Kind == JSONString {
		description = d.Str
	}
	strict := false
	if st, ok := jsVal.Get("strict"); ok && st.Kind == JSONBool {
		strict = st.Bool
	}

	schemaAST, ok := jsVal.Get("schema")
	if !ok || schemaAST.Kind != JSONObject {
		return nil, badRequestErr("INVALID_RESPONSE_FORMAT", "response_format.json_schema.schema must be a JSON object")
	}

	rawSchemaBytes, err := schemaAST.MarshalBytes()
	if err != nil {
		return nil, badRequestErr("INVALID_RESPONSE_FORMAT", "failed to serialize json_schema.schema: "+err.Error())
	}
	if len(rawSchemaBytes) > MaxSchemaBytes {
		return nil, badRequestErr("INVALID_RESPONSE_FORMAT", fmt.Sprintf("json_schema.schema exceeds maximum size of %d bytes", MaxSchemaBytes))
	}

	// Verify schema depth and node limits explicitly on the schema subtree itself.
	if err := checkASTBounds(schemaAST, MaxSchemaDepth, MaxSchemaNodes); err != nil {
		return nil, badRequestErr("INVALID_JSON_SCHEMA", err.Error())
	}

	defs := make(map[string]*JSONValue)
	collectDefs(schemaAST, "$defs", defs)
	collectDefs(schemaAST, "definitions", defs)

	compiled := &CompiledResponseFormat{
		Type:           "json_schema",
		Name:           name,
		Description:    description,
		Strict:         strict,
		RawSchemaBytes: rawSchemaBytes,
		SchemaAST:      schemaAST,
		Defs:           defs,
		ResidualCache:  make(map[*JSONValue]*jsonschema.Resolved),
		PatternCache:   make(map[*JSONValue][]compiledPatternProp),
	}

	// Run compile-time security & soundness gates:
	//  - local-only $ref, no $dynamicRef/$recursiveRef
	//  - unguarded recursion cycle detection
	//  - combinator fanout budget
	//  - multipleOf > 0 & high-precision numeric gate inside unsupported combinators
	//  - compile per-node residual google/jsonschema-go v0.4.2 validators
	compiler := &schemaCompiler{
		cf:         compiled,
		activeRefs: make(map[string]int),
	}
	if err := compiler.inspect(schemaAST, 0, false, 1); err != nil {
		return nil, err
	}

	// Sanity-check full neutralized shadow schema via google/jsonschema-go v0.4.2 to
	// catch malformed schema syntax (e.g. invalid regex, unknown draft features) at HTTP 400.
	shadowAST := buildNeutralizedShadowSchema(schemaAST, false)
	shadowBytes, err := shadowAST.MarshalBytes()
	if err != nil {
		return nil, badRequestErr("INVALID_JSON_SCHEMA", "failed to construct shadow schema: "+err.Error())
	}
	var rootSchema jsonschema.Schema
	if err := json.Unmarshal(shadowBytes, &rootSchema); err != nil {
		return nil, badRequestErr("INVALID_JSON_SCHEMA", "invalid JSON Schema: "+err.Error())
	}
	if _, err := rootSchema.Resolve(nil); err != nil {
		return nil, badRequestErr("INVALID_JSON_SCHEMA", "invalid JSON Schema: "+err.Error())
	}

	compiled.RootType = inferRootType(compiled, schemaAST, 0)
	return compiled, nil
}

func checkASTBounds(v *JSONValue, maxDepth, maxNodes int) error {
	nodes := 0
	var walk func(n *JSONValue, depth int) error
	walk = func(n *JSONValue, depth int) error {
		nodes++
		if nodes > maxNodes {
			return fmt.Errorf("schema node count exceeds limit %d", maxNodes)
		}
		if depth > maxDepth {
			return fmt.Errorf("schema nesting depth exceeds limit %d", maxDepth)
		}
		switch n.Kind {
		case JSONArray:
			for _, elem := range n.Array {
				if err := walk(elem, depth+1); err != nil {
					return err
				}
			}
		case JSONObject:
			for _, m := range n.Object {
				if err := walk(m.Value, depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return walk(v, 0)
}

func collectDefs(root *JSONValue, containerKey string, out map[string]*JSONValue) {
	defsNode, ok := root.Get(containerKey)
	if !ok || defsNode.Kind != JSONObject {
		return
	}
	for _, m := range defsNode.Object {
		ptr := "#/" + containerKey + "/" + EscapeJSONPointerToken(m.Key)
		out[ptr] = m.Value
	}
}

func inferRootType(cf *CompiledResponseFormat, node *JSONValue, depth int) string {
	if node == nil || depth > 8 || node.Kind != JSONObject {
		return ""
	}
	if refNode, ok := node.Get("$ref"); ok && refNode.Kind == JSONString {
		if target := cf.resolveRef(refNode.Str); target != nil {
			return inferRootType(cf, target, depth+1)
		}
	}
	if tNode, ok := node.Get("type"); ok && tNode.Kind == JSONString {
		return tNode.Str
	}
	if _, ok := node.Get("properties"); ok {
		return "object"
	}
	if _, ok := node.Get("required"); ok {
		return "object"
	}
	if _, ok := node.Get("items"); ok {
		return "array"
	}
	if _, ok := node.Get("prefixItems"); ok {
		return "array"
	}
	return ""
}

func (cf *CompiledResponseFormat) resolveRef(ref string) *JSONValue {
	if ref == "#" {
		return cf.SchemaAST
	}
	return cf.Defs[ref]
}

var residualKeywords = map[string]bool{
	"pattern":               true,
	"format":                true,
	"not":                   true,
	"if":                    true,
	"then":                  true,
	"else":                  true,
	"dependentSchemas":      true,
	"contains":              true,
	"minContains":           true,
	"maxContains":           true,
	"propertyNames":         true,
	"unevaluatedProperties": true,
	"unevaluatedItems":      true,
}

var unsupportedHighPrecisionCombinators = map[string]bool{
	"not":              true,
	"if":               true,
	"then":             true,
	"else":             true,
	"dependentSchemas": true,
	"contains":         true,
}

type schemaCompiler struct {
	cf             *CompiledResponseFormat
	steps          int
	totalCombinats int
	activeRefs     map[string]int // ref -> structuralDepth at entry
}

func (c *schemaCompiler) inspect(node *JSONValue, structDepth int, inUnsupportedCombinator bool, fanout int) error {
	if node == nil {
		return nil
	}
	c.steps++
	if c.steps > MaxCompileSteps {
		return badRequestErr("SCHEMA_COMPLEXITY_EXCEEDED", "json_schema exceeds compile-time complexity budget")
	}
	if fanout > MaxCombinatorFanout {
		return badRequestErr("SCHEMA_COMPLEXITY_EXCEEDED", "json_schema combinator fanout exceeds budget")
	}
	if node.Kind == JSONBool {
		return nil
	}
	if node.Kind != JSONObject {
		return badRequestErr("INVALID_JSON_SCHEMA", "subschema must be an object or boolean")
	}

	// Reject dynamic/recursive ref keywords outright.
	for _, forbidden := range []string{"$dynamicRef", "$recursiveRef", "$dynamicAnchor", "$recursiveAnchor"} {
		if _, exists := node.Get(forbidden); exists {
			return badRequestErr("UNSUPPORTED_JSON_SCHEMA", fmt.Sprintf("keyword %q is not supported", forbidden))
		}
	}

	// Validate primitive `type` keyword at compile time so typos (e.g. "integre") fail fast with HTTP 400.
	if tNode, ok := node.Get("type"); ok {
		if err := validateSchemaTypeKeyword(tNode); err != nil {
			return err
		}
	}

	// Validate non-negative integer length/count keywords at compile time (e.g. minLength: -1 -> HTTP 400).
	for _, countKey := range []string{"minLength", "maxLength", "minItems", "maxItems", "minProperties", "maxProperties", "minContains", "maxContains"} {
		if cNode, ok := node.Get(countKey); ok {
			if err := validateNonNegativeSchemaInt(countKey, cNode); err != nil {
				return err
			}
		}
	}

	// Validate numeric keywords.
	if mNode, ok := node.Get("multipleOf"); ok {
		if mNode.Kind != JSONNumber {
			return badRequestErr("INVALID_JSON_SCHEMA", "multipleOf must be a positive number")
		}
		rat, err := ParseDecimalRat(mNode.NumRaw)
		if err != nil || rat.Sign() <= 0 {
			return badRequestErr("INVALID_JSON_SCHEMA", "multipleOf must be strictly greater than zero")
		}
		if inUnsupportedCombinator && isHighPrecisionNumber(mNode.NumRaw) {
			return badRequestErr("UNSUPPORTED_HIGH_PRECISION_COMBINATOR", "high-precision multipleOf inside unsupported combinator is not allowed")
		}
	}

	for _, boundKey := range []string{"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum"} {
		if bNode, ok := node.Get(boundKey); ok {
			if bNode.Kind != JSONNumber {
				return badRequestErr("INVALID_JSON_SCHEMA", boundKey+" must be a number")
			}
			if _, err := ParseDecimalRat(bNode.NumRaw); err != nil {
				return badRequestErr("INVALID_JSON_SCHEMA", "invalid "+boundKey+": "+err.Error())
			}
			if inUnsupportedCombinator && isHighPrecisionNumber(bNode.NumRaw) {
				return badRequestErr("UNSUPPORTED_HIGH_PRECISION_COMBINATOR", fmt.Sprintf("high-precision %s inside unsupported combinator is not allowed", boundKey))
			}
		}
	}

	if inUnsupportedCombinator {
		if cNode, ok := node.Get("const"); ok && astContainsHighPrecisionNumber(cNode) {
			return badRequestErr("UNSUPPORTED_HIGH_PRECISION_COMBINATOR", "high-precision const inside unsupported combinator is not allowed")
		}
		if eNode, ok := node.Get("enum"); ok && astContainsHighPrecisionNumber(eNode) {
			return badRequestErr("UNSUPPORTED_HIGH_PRECISION_COMBINATOR", "high-precision enum inside unsupported combinator is not allowed")
		}
	}

	// Validate $ref.
	if refNode, ok := node.Get("$ref"); ok {
		if refNode.Kind != JSONString {
			return badRequestErr("INVALID_JSON_SCHEMA", "$ref must be a string")
		}
		ref := refNode.Str
		if ref != "#" && !strings.HasPrefix(ref, "#/$defs/") && !strings.HasPrefix(ref, "#/definitions/") {
			return badRequestErr("UNSUPPORTED_JSON_SCHEMA", fmt.Sprintf("only local #/$defs/ and #/definitions/ references are allowed; got %q", ref))
		}
		target := c.cf.resolveRef(ref)
		if target == nil {
			return badRequestErr("INVALID_JSON_SCHEMA", fmt.Sprintf("unresolved local $ref %q", ref))
		}
		if entryDepth, active := c.activeRefs[ref]; active {
			if structDepth <= entryDepth {
				return badRequestErr("SCHEMA_UNGUARDED_CYCLE", fmt.Sprintf("unguarded recursive $ref cycle detected for %q", ref))
			}
			// Guarded structural recursion (e.g. via properties/items): terminate static walk here.
		} else {
			c.activeRefs[ref] = structDepth
			err := c.inspect(target, structDepth, inUnsupportedCombinator, fanout)
			delete(c.activeRefs, ref)
			if err != nil {
				return err
			}
		}
	}

	// Compile residual google/jsonschema-go v0.4.2 validator for this node if needed.
	hasResidual := false
	for _, m := range node.Object {
		if residualKeywords[m.Key] {
			hasResidual = true
			break
		}
	}
	if hasResidual {
		if _, exists := c.cf.ResidualCache[node]; !exists {
			resolved, err := c.compileResidualNode(node)
			if err != nil {
				return err
			}
			c.cf.ResidualCache[node] = resolved
		}
	}

	// Inspect structural children (increment structDepth, reset local fanout product).
	if props, ok := node.Get("properties"); ok && props.Kind == JSONObject {
		for _, m := range props.Object {
			if err := c.inspect(m.Value, structDepth+1, inUnsupportedCombinator, 1); err != nil {
				return err
			}
		}
	}
	if ap, ok := node.Get("additionalProperties"); ok && ap.Kind == JSONObject {
		if err := c.inspect(ap, structDepth+1, inUnsupportedCombinator, 1); err != nil {
			return err
		}
	}
	if items, ok := node.Get("items"); ok {
		if items.Kind == JSONObject {
			if err := c.inspect(items, structDepth+1, inUnsupportedCombinator, 1); err != nil {
				return err
			}
		} else if items.Kind == JSONArray {
			for _, elem := range items.Array {
				if err := c.inspect(elem, structDepth+1, inUnsupportedCombinator, 1); err != nil {
					return err
				}
			}
		}
	}
	if pi, ok := node.Get("prefixItems"); ok && pi.Kind == JSONArray {
		for _, elem := range pi.Array {
			if err := c.inspect(elem, structDepth+1, inUnsupportedCombinator, 1); err != nil {
				return err
			}
		}
	}

	// Compile patternProperties natively so properties + patternProperties + additionalProperties
	// share one evaluation context with exact big.Rat numeric validation.
	if ppNode, ok := node.Get("patternProperties"); ok {
		if ppNode.Kind != JSONObject {
			return badRequestErr("INVALID_JSON_SCHEMA", "patternProperties must be an object")
		}
		if _, exists := c.cf.PatternCache[node]; !exists {
			compiledPatterns := make([]compiledPatternProp, 0, len(ppNode.Object))
			for _, m := range ppNode.Object {
				re, err := regexp.Compile(m.Key)
				if err != nil {
					return badRequestErr("INVALID_JSON_SCHEMA", fmt.Sprintf("invalid patternProperties regex %q: %v", m.Key, err))
				}
				compiledPatterns = append(compiledPatterns, compiledPatternProp{
					pattern: m.Key,
					re:      re,
					schema:  m.Value,
				})
			}
			c.cf.PatternCache[node] = compiledPatterns
		}
		for _, m := range ppNode.Object {
			if err := c.inspect(m.Value, structDepth+1, inUnsupportedCombinator, 1); err != nil {
				return err
			}
		}
	}

	// Track annotation-dependent Draft 2020-12 keywords (unevaluatedProperties/unevaluatedItems).
	_, hasUnevalProps := node.Get("unevaluatedProperties")
	_, hasUnevalItems := node.Get("unevaluatedItems")
	hasUnevaluated := hasUnevalProps || hasUnevalItems
	if hasUnevalProps {
		if up, ok := node.Get("unevaluatedProperties"); ok {
			if err := c.inspect(up, structDepth+1, true, 1); err != nil {
				return err
			}
		}
	}
	if hasUnevalItems {
		if ui, ok := node.Get("unevaluatedItems"); ok {
			if err := c.inspect(ui, structDepth+1, true, 1); err != nil {
				return err
			}
		}
	}

	// Inspect logical combinators at the SAME structDepth (tracks fanout amplification).
	// When unevaluatedProperties/unevaluatedItems is present on this node, combinator branch
	// selection determines which keys/items are evaluated in the shared shadow validator, so
	// high-precision numeric constraints inside those branches must fail-closed at compile time.
	combInUnsupported := inUnsupportedCombinator || hasUnevaluated
	for _, combKey := range []string{"allOf", "anyOf", "oneOf"} {
		if arr, ok := node.Get(combKey); ok {
			if arr.Kind != JSONArray || len(arr.Array) == 0 {
				return badRequestErr("INVALID_JSON_SCHEMA", combKey+" must be a non-empty array")
			}
			c.totalCombinats += len(arr.Array)
			if c.totalCombinats > MaxCombinatorFanout {
				return badRequestErr("SCHEMA_COMPLEXITY_EXCEEDED", "json_schema total combinator branches exceed budget")
			}
			nextFanout := fanout * len(arr.Array)
			if nextFanout > MaxCombinatorFanout {
				return badRequestErr("SCHEMA_COMPLEXITY_EXCEEDED", "json_schema nested combinator fanout exceeds budget")
			}
			for _, branch := range arr.Array {
				if err := c.inspect(branch, structDepth, combInUnsupported, nextFanout); err != nil {
					return err
				}
			}
		}
	}

	// Inspect unsupported combinators with inUnsupportedCombinator=true.
	for _, uk := range []string{"not", "if", "then", "else", "contains"} {
		if sub, ok := node.Get(uk); ok {
			nextDepth := structDepth
			if uk == "contains" {
				nextDepth++
			}
			if err := c.inspect(sub, nextDepth, true, fanout); err != nil {
				return err
			}
		}
	}
	if depSchemas, ok := node.Get("dependentSchemas"); ok && depSchemas.Kind == JSONObject {
		for _, m := range depSchemas.Object {
			if err := c.inspect(m.Value, structDepth, true, fanout); err != nil {
				return err
			}
		}
	}

	return nil
}

func (c *schemaCompiler) compileResidualNode(node *JSONValue) (*jsonschema.Resolved, error) {
	_, hasUnevalProps := node.Get("unevaluatedProperties")
	_, hasUnevalItems := node.Get("unevaluatedItems")

	var residual *JSONValue
	if hasUnevalProps || hasUnevalItems {
		// Annotation-dependent keywords MUST share an evaluation context with sibling
		// properties/patternProperties/items/prefixItems/combinators/$ref so evaluated
		// keys and items are tracked accurately while exact numeric keywords remain
		// neutralized in the shadow validator and enforced by our big.Rat AST pass.
		residual = buildNeutralizedShadowSchema(node, false)
	} else {
		residual = &JSONValue{Kind: JSONObject}
		for _, m := range node.Object {
			if residualKeywords[m.Key] {
				residual.Set(m.Key, m.Value.Clone())
			}
		}
	}
	if sv, ok := c.cf.SchemaAST.Get("$schema"); ok {
		if _, exists := residual.Get("$schema"); !exists {
			residual.Set("$schema", sv.Clone())
		}
	}
	if defs, ok := c.cf.SchemaAST.Get("$defs"); ok {
		if _, exists := residual.Get("$defs"); !exists {
			residual.Set("$defs", buildNeutralizedShadowSchema(defs, false))
		}
	}
	if defs, ok := c.cf.SchemaAST.Get("definitions"); ok {
		if _, exists := residual.Get("definitions"); !exists {
			residual.Set("definitions", buildNeutralizedShadowSchema(defs, false))
		}
	}
	b, err := residual.MarshalBytes()
	if err != nil {
		return nil, badRequestErr("INVALID_JSON_SCHEMA", "failed to serialize residual schema: "+err.Error())
	}
	var s jsonschema.Schema
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, badRequestErr("INVALID_JSON_SCHEMA", "invalid residual JSON Schema: "+err.Error())
	}
	resolved, err := s.Resolve(nil)
	if err != nil {
		return nil, badRequestErr("INVALID_JSON_SCHEMA", "invalid residual JSON Schema: "+err.Error())
	}
	return resolved, nil
}

func buildNeutralizedShadowSchema(node *JSONValue, insideUnsupported bool) *JSONValue {
	if node == nil || node.Kind != JSONObject {
		return node.Clone()
	}
	out := &JSONValue{Kind: JSONObject}
	for _, m := range node.Object {
		if !insideUnsupported {
			switch m.Key {
			case "const", "enum":
				if astContainsHighPrecisionNumber(m.Value) {
					continue
				}
			case "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf":
				if m.Value.Kind == JSONNumber && isHighPrecisionNumber(m.Value.NumRaw) {
					continue
				}
			}
		}
		if unsupportedHighPrecisionCombinators[m.Key] {
			out.Object = append(out.Object, JSONMember{Key: m.Key, Value: m.Value.Clone()})
			continue
		}
		switch m.Key {
		case "properties", "patternProperties", "$defs", "definitions":
			if m.Value.Kind == JSONObject {
				sub := &JSONValue{Kind: JSONObject}
				for _, pm := range m.Value.Object {
					sub.Object = append(sub.Object, JSONMember{
						Key:   pm.Key,
						Value: buildNeutralizedShadowSchema(pm.Value, insideUnsupported),
					})
				}
				out.Object = append(out.Object, JSONMember{Key: m.Key, Value: sub})
				continue
			}
		case "additionalProperties", "items":
			if m.Value.Kind == JSONObject {
				out.Object = append(out.Object, JSONMember{Key: m.Key, Value: buildNeutralizedShadowSchema(m.Value, insideUnsupported)})
				continue
			}
			if m.Value.Kind == JSONArray {
				arr := &JSONValue{Kind: JSONArray, Array: make([]*JSONValue, len(m.Value.Array))}
				for i, elem := range m.Value.Array {
					arr.Array[i] = buildNeutralizedShadowSchema(elem, insideUnsupported)
				}
				out.Object = append(out.Object, JSONMember{Key: m.Key, Value: arr})
				continue
			}
		case "allOf", "anyOf", "oneOf", "prefixItems":
			if m.Value.Kind == JSONArray {
				arr := &JSONValue{Kind: JSONArray, Array: make([]*JSONValue, len(m.Value.Array))}
				for i, elem := range m.Value.Array {
					arr.Array[i] = buildNeutralizedShadowSchema(elem, insideUnsupported)
				}
				out.Object = append(out.Object, JSONMember{Key: m.Key, Value: arr})
				continue
			}
		}
		out.Object = append(out.Object, JSONMember{Key: m.Key, Value: m.Value.Clone()})
	}
	return out
}

func isHighPrecisionNumber(raw string) bool {
	rat, err := ParseDecimalRat(raw)
	if err != nil {
		return true
	}
	if rat.IsInt() {
		bi := rat.Num()
		if !bi.IsInt64() {
			return true
		}
		iv := bi.Int64()
		return iv > maxSafeFloat64Int || iv < -maxSafeFloat64Int
	}
	f, exact := rat.Float64()
	if !exact || math.IsNaN(f) || math.IsInf(f, 0) {
		return true
	}
	return false
}

func astContainsHighPrecisionNumber(v *JSONValue) bool {
	if v == nil {
		return false
	}
	switch v.Kind {
	case JSONNumber:
		return isHighPrecisionNumber(v.NumRaw)
	case JSONArray:
		for _, elem := range v.Array {
			if astContainsHighPrecisionNumber(elem) {
				return true
			}
		}
	case JSONObject:
		for _, m := range v.Object {
			if astContainsHighPrecisionNumber(m.Value) {
				return true
			}
		}
	}
	return false
}

// Validate validates a lossless JSONValue instance synchronously with bounded work steps
// and returns RFC 6901 instance JSON Pointer errors.
func (cf *CompiledResponseFormat) Validate(instance *JSONValue) *ValidationResult {
	if cf == nil || instance == nil {
		return &ValidationResult{Valid: false, Errors: []ValidationError{{
			InstancePath: "",
			Keyword:      "type",
			Message:      "instance is empty",
			Localizable:  false,
		}}}
	}
	if cf.Type == "json_object" {
		if instance.Kind != JSONObject {
			return &ValidationResult{
				Valid: false,
				Errors: []ValidationError{{
					InstancePath: "",
					Keyword:      "type",
					Message:      fmt.Sprintf("expected object, got %s", instance.Kind),
					Localizable:  false,
				}},
			}
		}
		return &ValidationResult{Valid: true}
	}

	v := &astValidator{
		cf:       cf,
		maxSteps: MaxValidateSteps,
	}
	errs := v.validateNode(instance, cf.SchemaAST, "", 0)
	if v.budgetExceeded {
		return &ValidationResult{
			Valid:              false,
			WorkBudgetExceeded: true,
			Errors: []ValidationError{{
				InstancePath: "",
				Keyword:      "work_budget",
				Message:      "schema validation work step budget exceeded",
				Localizable:  false,
			}},
		}
	}
	return &ValidationResult{
		Valid:  len(errs) == 0,
		Errors: errs,
	}
}

type astValidator struct {
	cf             *CompiledResponseFormat
	steps          int
	maxSteps       int
	budgetExceeded bool
}

func (v *astValidator) tick() bool {
	v.steps++
	if v.steps > v.maxSteps {
		v.budgetExceeded = true
		return false
	}
	return true
}

func (v *astValidator) validateNode(inst *JSONValue, schema *JSONValue, path string, depth int) []ValidationError {
	if !v.tick() {
		return nil
	}
	if depth > DefaultMaxJSONDepth+16 {
		v.budgetExceeded = true
		return nil
	}
	if schema == nil {
		return nil
	}
	if schema.Kind == JSONBool {
		if !schema.Bool {
			return []ValidationError{{
				InstancePath: path,
				Keyword:      "false_schema",
				Message:      "value is disallowed by schema",
				Localizable:  path != "",
			}}
		}
		return nil
	}
	if schema.Kind != JSONObject {
		return nil
	}

	var errs []ValidationError

	// $ref
	if refNode, ok := schema.Get("$ref"); ok && refNode.Kind == JSONString {
		if target := v.cf.resolveRef(refNode.Str); target != nil {
			errs = append(errs, v.validateNode(inst, target, path, depth+1)...)
			if v.budgetExceeded {
				return nil
			}
		}
	}

	// type
	if typeNode, ok := schema.Get("type"); ok {
		if !matchesSchemaType(inst, typeNode) {
			errs = append(errs, ValidationError{
				InstancePath: path,
				Keyword:      "type",
				Message:      fmt.Sprintf("value at %q does not match required type %s (got %s)", displayPath(path), formatTypeNode(typeNode), inst.Kind),
				Localizable:  path != "",
			})
		}
	}

	// const (lossless exact equality)
	if constNode, ok := schema.Get("const"); ok {
		if !JSONEqual(inst, constNode) {
			expectedBytes, _ := constNode.MarshalBytes()
			errs = append(errs, ValidationError{
				InstancePath:      path,
				Keyword:           "const",
				Message:           fmt.Sprintf("value at %q must equal %s", displayPath(path), string(expectedBytes)),
				Localizable:       path != "",
				RequiresNullWrite: constNode.Kind == JSONNull,
			})
		}
	}

	// enum (lossless exact equality)
	if enumNode, ok := schema.Get("enum"); ok && enumNode.Kind == JSONArray {
		matched := false
		for _, candidate := range enumNode.Array {
			if JSONEqual(inst, candidate) {
				matched = true
				break
			}
		}
		if !matched {
			errs = append(errs, ValidationError{
				InstancePath: path,
				Keyword:      "enum",
				Message:      fmt.Sprintf("value at %q is not one of the allowed enum values", displayPath(path)),
				Localizable:  path != "",
			})
		}
	}

	// Exact big.Rat numeric keywords
	if inst.Kind == JSONNumber {
		instRat, err := ParseDecimalRat(inst.NumRaw)
		if err != nil {
			errs = append(errs, ValidationError{
				InstancePath: path,
				Keyword:      "number",
				Message:      fmt.Sprintf("invalid number at %q: %v", displayPath(path), err),
				Localizable:  path != "",
			})
		} else {
			if minNode, ok := schema.Get("minimum"); ok && minNode.Kind == JSONNumber {
				if bound, err := ParseDecimalRat(minNode.NumRaw); err == nil && instRat.Cmp(bound) < 0 {
					errs = append(errs, ValidationError{
						InstancePath: path,
						Keyword:      "minimum",
						Message:      fmt.Sprintf("value %s at %q must be >= %s", inst.NumRaw, displayPath(path), minNode.NumRaw),
						Localizable:  path != "",
					})
				}
			}
			if maxNode, ok := schema.Get("maximum"); ok && maxNode.Kind == JSONNumber {
				if bound, err := ParseDecimalRat(maxNode.NumRaw); err == nil && instRat.Cmp(bound) > 0 {
					errs = append(errs, ValidationError{
						InstancePath: path,
						Keyword:      "maximum",
						Message:      fmt.Sprintf("value %s at %q must be <= %s", inst.NumRaw, displayPath(path), maxNode.NumRaw),
						Localizable:  path != "",
					})
				}
			}
			if exMinNode, ok := schema.Get("exclusiveMinimum"); ok && exMinNode.Kind == JSONNumber {
				if bound, err := ParseDecimalRat(exMinNode.NumRaw); err == nil && instRat.Cmp(bound) <= 0 {
					errs = append(errs, ValidationError{
						InstancePath: path,
						Keyword:      "exclusiveMinimum",
						Message:      fmt.Sprintf("value %s at %q must be > %s", inst.NumRaw, displayPath(path), exMinNode.NumRaw),
						Localizable:  path != "",
					})
				}
			}
			if exMaxNode, ok := schema.Get("exclusiveMaximum"); ok && exMaxNode.Kind == JSONNumber {
				if bound, err := ParseDecimalRat(exMaxNode.NumRaw); err == nil && instRat.Cmp(bound) >= 0 {
					errs = append(errs, ValidationError{
						InstancePath: path,
						Keyword:      "exclusiveMaximum",
						Message:      fmt.Sprintf("value %s at %q must be < %s", inst.NumRaw, displayPath(path), exMaxNode.NumRaw),
						Localizable:  path != "",
					})
				}
			}
			if mulNode, ok := schema.Get("multipleOf"); ok && mulNode.Kind == JSONNumber {
				if div, err := ParseDecimalRat(mulNode.NumRaw); err == nil && div.Sign() > 0 {
					quot := new(big.Rat).Quo(instRat, div)
					if !quot.IsInt() {
						errs = append(errs, ValidationError{
							InstancePath: path,
							Keyword:      "multipleOf",
							Message:      fmt.Sprintf("value %s at %q must be a multiple of %s", inst.NumRaw, displayPath(path), mulNode.NumRaw),
							Localizable:  path != "",
						})
					}
				}
			}
		}
	}

	// String length constraints
	if inst.Kind == JSONString {
		runeLen := utf8.RuneCountInString(inst.Str)
		if minL, ok := getSchemaInt(schema, "minLength"); ok && runeLen < minL {
			errs = append(errs, ValidationError{
				InstancePath: path,
				Keyword:      "minLength",
				Message:      fmt.Sprintf("string length %d at %q must be >= %d", runeLen, displayPath(path), minL),
				Localizable:  path != "",
			})
		}
		if maxL, ok := getSchemaInt(schema, "maxLength"); ok && runeLen > maxL {
			errs = append(errs, ValidationError{
				InstancePath: path,
				Keyword:      "maxLength",
				Message:      fmt.Sprintf("string length %d at %q must be <= %d", runeLen, displayPath(path), maxL),
				Localizable:  path != "",
			})
		}
	}

	// Object constraints
	if inst.Kind == JSONObject {
		if minP, ok := getSchemaInt(schema, "minProperties"); ok && len(inst.Object) < minP {
			errs = append(errs, ValidationError{
				InstancePath: path,
				Keyword:      "minProperties",
				Message:      fmt.Sprintf("object at %q has %d properties; minimum is %d", displayPath(path), len(inst.Object), minP),
				Localizable:  false,
			})
		}
		if maxP, ok := getSchemaInt(schema, "maxProperties"); ok && len(inst.Object) > maxP {
			errs = append(errs, ValidationError{
				InstancePath: path,
				Keyword:      "maxProperties",
				Message:      fmt.Sprintf("object at %q has %d properties; maximum is %d", displayPath(path), len(inst.Object), maxP),
				Localizable:  false,
			})
		}

		propsNode, _ := schema.Get("properties")
		requiredSet := make(map[string]bool)
		if reqNode, ok := schema.Get("required"); ok && reqNode.Kind == JSONArray {
			for _, elem := range reqNode.Array {
				if elem.Kind != JSONString {
					continue
				}
				reqKey := elem.Str
				requiredSet[reqKey] = true
				if _, exists := inst.Get(reqKey); !exists {
					propPath := JoinJSONPointer(path, reqKey)
					nullable := v.cf.objectPropertyMayAcceptNull(schema, propsNode, reqKey, 0)
					errs = append(errs, ValidationError{
						InstancePath:      propPath,
						Keyword:           "required",
						Message:           fmt.Sprintf("missing required property %q at %q", reqKey, propPath),
						Localizable:       true,
						RequiresNullWrite: nullable,
					})
				}
			}
		}

		if depReq, ok := schema.Get("dependentRequired"); ok && depReq.Kind == JSONObject {
			for _, dm := range depReq.Object {
				if _, exists := inst.Get(dm.Key); exists && dm.Value.Kind == JSONArray {
					for _, reqElem := range dm.Value.Array {
						if reqElem.Kind == JSONString {
							if _, hasDep := inst.Get(reqElem.Str); !hasDep {
								errs = append(errs, ValidationError{
									InstancePath: JoinJSONPointer(path, reqElem.Str),
									Keyword:      "dependentRequired",
									Message:      fmt.Sprintf("property %q requires %q at %q", dm.Key, reqElem.Str, displayPath(path)),
									Localizable:  false,
								})
							}
						}
					}
				}
			}
		}

		addProps, hasAddProps := schema.Get("additionalProperties")
		compiledPatterns := v.cf.PatternCache[schema]
		for _, m := range inst.Object {
			propPath := JoinJSONPointer(path, m.Key)
			matched := false
			var propErrs []ValidationError
			if propsNode != nil && propsNode.Kind == JSONObject {
				if ps, defined := propsNode.Get(m.Key); defined {
					matched = true
					propErrs = append(propErrs, v.validateNode(m.Value, ps, propPath, depth+1)...)
					if v.budgetExceeded {
						return nil
					}
				}
			}
			for _, pp := range compiledPatterns {
				if pp.re.MatchString(m.Key) {
					matched = true
					propErrs = append(propErrs, v.validateNode(m.Value, pp.schema, propPath, depth+1)...)
					if v.budgetExceeded {
						return nil
					}
				}
			}
			if !matched && hasAddProps {
				if addProps.Kind == JSONBool && !addProps.Bool {
					errs = append(errs, ValidationError{
						InstancePath: propPath,
						Keyword:      "additionalProperties",
						Message:      fmt.Sprintf("unexpected additional property %q at %q", m.Key, propPath),
						Localizable:  true,
					})
				} else if addProps.Kind == JSONObject {
					propErrs = append(propErrs, v.validateNode(m.Value, addProps, propPath, depth+1)...)
					if v.budgetExceeded {
						return nil
					}
				}
			}
			if len(propErrs) > 0 && (requiredSet[m.Key] || v.cf.objectMayRequireKey(schema, m.Key, 0)) && v.cf.objectPropertyMayAcceptNull(schema, propsNode, m.Key, 0) {
				for i := range propErrs {
					propErrs[i].RequiresNullWrite = true
				}
			}
			errs = append(errs, propErrs...)
		}
	}

	// Array constraints
	if inst.Kind == JSONArray {
		if minI, ok := getSchemaInt(schema, "minItems"); ok && len(inst.Array) < minI {
			errs = append(errs, ValidationError{
				InstancePath: path,
				Keyword:      "minItems",
				Message:      fmt.Sprintf("array at %q has %d items; minimum is %d", displayPath(path), len(inst.Array), minI),
				Localizable:  path != "",
			})
		}
		if maxI, ok := getSchemaInt(schema, "maxItems"); ok && len(inst.Array) > maxI {
			errs = append(errs, ValidationError{
				InstancePath: path,
				Keyword:      "maxItems",
				Message:      fmt.Sprintf("array at %q has %d items; maximum is %d", displayPath(path), len(inst.Array), maxI),
				Localizable:  path != "",
			})
		}
		if uniqNode, ok := schema.Get("uniqueItems"); ok && uniqNode.Kind == JSONBool && uniqNode.Bool {
		outerUniq:
			for i := 0; i < len(inst.Array); i++ {
				for j := i + 1; j < len(inst.Array); j++ {
					if !v.tick() {
						return nil
					}
					if JSONEqual(inst.Array[i], inst.Array[j]) {
						errs = append(errs, ValidationError{
							InstancePath: path,
							Keyword:      "uniqueItems",
							Message:      fmt.Sprintf("array at %q contains duplicate items at indices %d and %d", displayPath(path), i, j),
							Localizable:  path != "",
						})
						break outerUniq
					}
				}
			}
		}

		prefixCount := 0
		if piNode, ok := schema.Get("prefixItems"); ok && piNode.Kind == JSONArray {
			prefixCount = len(piNode.Array)
			for i := 0; i < len(inst.Array) && i < prefixCount; i++ {
				itemPath := JoinJSONPointer(path, strconv.Itoa(i))
				errs = append(errs, v.validateNode(inst.Array[i], piNode.Array[i], itemPath, depth+1)...)
				if v.budgetExceeded {
					return nil
				}
			}
		}
		if itemsNode, ok := schema.Get("items"); ok {
			if itemsNode.Kind == JSONArray {
				// Draft-07 tuple validation
				for i := 0; i < len(inst.Array) && i < len(itemsNode.Array); i++ {
					itemPath := JoinJSONPointer(path, strconv.Itoa(i))
					errs = append(errs, v.validateNode(inst.Array[i], itemsNode.Array[i], itemPath, depth+1)...)
					if v.budgetExceeded {
						return nil
					}
				}
				if addItems, ok := schema.Get("additionalItems"); ok {
					for i := len(itemsNode.Array); i < len(inst.Array); i++ {
						itemPath := JoinJSONPointer(path, strconv.Itoa(i))
						errs = append(errs, v.validateNode(inst.Array[i], addItems, itemPath, depth+1)...)
						if v.budgetExceeded {
							return nil
						}
					}
				}
			} else {
				for i := prefixCount; i < len(inst.Array); i++ {
					itemPath := JoinJSONPointer(path, strconv.Itoa(i))
					errs = append(errs, v.validateNode(inst.Array[i], itemsNode, itemPath, depth+1)...)
					if v.budgetExceeded {
						return nil
					}
				}
			}
		}
	}

	// Logical combinators: allOf, anyOf, oneOf
	if allOf, ok := schema.Get("allOf"); ok && allOf.Kind == JSONArray {
		for _, sub := range allOf.Array {
			errs = append(errs, v.validateNode(inst, sub, path, depth+1)...)
			if v.budgetExceeded {
				return nil
			}
		}
		if inst.Kind == JSONObject && len(errs) > 0 {
			propsNode, _ := schema.Get("properties")
			for _, m := range inst.Object {
				propPath := JoinJSONPointer(path, m.Key)
				hasUnmarked := false
				for i := range errs {
					if errs[i].InstancePath == propPath && !errs[i].RequiresNullWrite && errs[i].Keyword != "additionalProperties" {
						hasUnmarked = true
						break
					}
				}
				if hasUnmarked && v.cf.objectMayRequireKey(schema, m.Key, 0) && v.cf.objectPropertyMayAcceptNull(schema, propsNode, m.Key, 0) {
					for i := range errs {
						if errs[i].InstancePath == propPath && errs[i].Keyword != "additionalProperties" {
							errs[i].RequiresNullWrite = true
						}
					}
				}
			}
		}
	}
	if anyOf, ok := schema.Get("anyOf"); ok && anyOf.Kind == JSONArray {
		matched := false
		for _, sub := range anyOf.Array {
			subErrs := v.validateNode(inst, sub, path, depth+1)
			if v.budgetExceeded {
				return nil
			}
			if len(subErrs) == 0 {
				matched = true
				break
			}
		}
		if !matched {
			errs = append(errs, ValidationError{
				InstancePath: path,
				Keyword:      "anyOf",
				Message:      fmt.Sprintf("value at %q did not match any schema in anyOf", displayPath(path)),
				Localizable:  false,
			})
		}
	}
	if oneOf, ok := schema.Get("oneOf"); ok && oneOf.Kind == JSONArray {
		matches := 0
		for _, sub := range oneOf.Array {
			subErrs := v.validateNode(inst, sub, path, depth+1)
			if v.budgetExceeded {
				return nil
			}
			if len(subErrs) == 0 {
				matches++
			}
		}
		if matches != 1 {
			errs = append(errs, ValidationError{
				InstancePath: path,
				Keyword:      "oneOf",
				Message:      fmt.Sprintf("value at %q matched %d schemas in oneOf (expected exactly 1)", displayPath(path), matches),
				Localizable:  false,
			})
		}
	}

	// Residual validation delegated to google/jsonschema-go v0.4.2 (pattern, format, not, if/then/else, etc.)
	if residual, ok := v.cf.ResidualCache[schema]; ok && residual != nil {
		projected, projErr := inst.ProjectForValidator()
		if projErr != nil {
			errs = append(errs, ValidationError{
				InstancePath: path,
				Keyword:      "precision",
				Message:      fmt.Sprintf("numeric precision error at %q: %v", displayPath(path), projErr),
				Localizable:  false,
			})
		} else if valErr := residual.Validate(projected); valErr != nil {
			errs = append(errs, ValidationError{
				InstancePath: path,
				Keyword:      "schema",
				Message:      fmt.Sprintf("value at %q failed constraint: %v", displayPath(path), valErr),
				Localizable:  false,
			})
		}
	}

	return errs
}

const maxNullabilityCheckSteps = 512

// schemaAcceptsNull evaluates whether JSON null is accepted by the full property
// schema using the real bounded astValidator (covering $ref, allOf, anyOf, oneOf,
// not, if/then/else, const/enum, and empty schemas). If the step budget is exceeded
// or nullability cannot be disproven, it conservatively returns true so the caller
// falls back to full JSON regeneration instead of an RFC 7396 patch.
func (cf *CompiledResponseFormat) schemaAcceptsNull(schema *JSONValue) bool {
	if schema == nil {
		return true
	}
	v := &astValidator{
		cf:       cf,
		maxSteps: maxNullabilityCheckSteps,
	}
	errs := v.validateNode(&JSONValue{Kind: JSONNull}, schema, "", 0)
	if v.budgetExceeded {
		return true
	}
	return len(errs) == 0
}

// objectPropertyMayAcceptNull reports whether key on an object constrained by
// objSchema might accept JSON null. Because sibling keywords in JSON Schema
// combine via logical AND, any unconditionally-active constraint (properties[key],
// matching patternProperties, $ref, allOf, or standalone additionalProperties)
// that definitively rejects null proves null is disallowed; otherwise it
// conservatively returns true so RFC 7396 merge patch is not chosen when null
// might need to be written.
func (cf *CompiledResponseFormat) objectPropertyMayAcceptNull(objSchema *JSONValue, propsNode *JSONValue, key string, depth int) bool {
	if objSchema == nil || depth > 8 {
		return true
	}
	if objSchema.Kind == JSONBool {
		return objSchema.Bool
	}
	if objSchema.Kind != JSONObject {
		return true
	}

	if refNode, ok := objSchema.Get("$ref"); ok && refNode.Kind == JSONString {
		if target := cf.resolveRef(refNode.Str); target != nil {
			targetProps, _ := target.Get("properties")
			if !cf.objectPropertyMayAcceptNull(target, targetProps, key, depth+1) {
				return false
			}
		} else {
			return true
		}
	}

	matchedDirect := false
	if propsNode != nil && propsNode.Kind == JSONObject {
		if ps, hasPS := propsNode.Get(key); hasPS {
			matchedDirect = true
			if !cf.schemaAcceptsNull(ps) {
				return false
			}
		}
	}

	for _, pp := range cf.PatternCache[objSchema] {
		if pp.re.MatchString(key) {
			matchedDirect = true
			if !cf.schemaAcceptsNull(pp.schema) {
				return false
			}
		}
	}

	if allOf, ok := objSchema.Get("allOf"); ok && allOf.Kind == JSONArray {
		for _, sub := range allOf.Array {
			subProps, _ := sub.Get("properties")
			if !cf.objectPropertyMayAcceptNull(sub, subProps, key, depth+1) {
				return false
			}
		}
	}

	if !matchedDirect {
		if addProps, hasAdd := objSchema.Get("additionalProperties"); hasAdd {
			if !cf.schemaAcceptsNull(addProps) {
				// additionalProperties rejects null (e.g. false or {"type":"string"}).
				// Unless an outer/sibling combinator can declare the key differently
				// in an uneven schema, null cannot satisfy this schema.
				if !hasObjectCombinators(objSchema) {
					return false
				}
			}
		}
	}

	return true
}

func hasObjectCombinators(objSchema *JSONValue) bool {
	for _, kw := range []string{"anyOf", "oneOf", "if", "then", "else", "dependentSchemas", "not"} {
		if _, ok := objSchema.Get(kw); ok {
			return true
		}
	}
	return false
}

func (cf *CompiledResponseFormat) objectMayRequireKey(objSchema *JSONValue, key string, depth int) bool {
	if objSchema == nil || objSchema.Kind != JSONObject || depth > 8 {
		return false
	}
	if reqNode, ok := objSchema.Get("required"); ok && reqNode.Kind == JSONArray {
		for _, elem := range reqNode.Array {
			if elem.Kind == JSONString && elem.Str == key {
				return true
			}
		}
	}
	if refNode, ok := objSchema.Get("$ref"); ok && refNode.Kind == JSONString {
		if target := cf.resolveRef(refNode.Str); target != nil {
			if cf.objectMayRequireKey(target, key, depth+1) {
				return true
			}
		}
	}
	for _, comb := range []string{"allOf", "anyOf", "oneOf"} {
		if arr, ok := objSchema.Get(comb); ok && arr.Kind == JSONArray {
			for _, sub := range arr.Array {
				if cf.objectMayRequireKey(sub, key, depth+1) {
					return true
				}
			}
		}
	}
	for _, kw := range []string{"then", "else"} {
		if sub, ok := objSchema.Get(kw); ok {
			if cf.objectMayRequireKey(sub, key, depth+1) {
				return true
			}
		}
	}
	if depSchemas, ok := objSchema.Get("dependentSchemas"); ok && depSchemas.Kind == JSONObject {
		for _, m := range depSchemas.Object {
			if cf.objectMayRequireKey(m.Value, key, depth+1) {
				return true
			}
		}
	}
	return false
}

func (cf *CompiledResponseFormat) schemaAllowsNull(schema *JSONValue, _ int) bool {
	return cf.schemaAcceptsNull(schema)
}

func matchesSchemaType(inst *JSONValue, typeNode *JSONValue) bool {
	checkOne := func(t string) bool {
		switch t {
		case "null":
			return inst.Kind == JSONNull
		case "boolean":
			return inst.Kind == JSONBool
		case "string":
			return inst.Kind == JSONString
		case "array":
			return inst.Kind == JSONArray
		case "object":
			return inst.Kind == JSONObject
		case "number":
			return inst.Kind == JSONNumber
		case "integer":
			if inst.Kind != JSONNumber {
				return false
			}
			rat, err := ParseDecimalRat(inst.NumRaw)
			return err == nil && rat.IsInt()
		default:
			return false
		}
	}

	if typeNode.Kind == JSONString {
		return checkOne(typeNode.Str)
	}
	if typeNode.Kind == JSONArray {
		for _, elem := range typeNode.Array {
			if elem.Kind == JSONString && checkOne(elem.Str) {
				return true
			}
		}
	}
	return false
}

func formatTypeNode(typeNode *JSONValue) string {
	if typeNode.Kind == JSONString {
		return typeNode.Str
	}
	if typeNode.Kind == JSONArray {
		parts := make([]string, 0, len(typeNode.Array))
		for _, elem := range typeNode.Array {
			if elem.Kind == JSONString {
				parts = append(parts, elem.Str)
			}
		}
		return "[" + strings.Join(parts, ", ") + "]"
	}
	return "unknown"
}

func getSchemaInt(schema *JSONValue, key string) (int, bool) {
	node, ok := schema.Get(key)
	if !ok || node.Kind != JSONNumber {
		return 0, false
	}
	rat, err := ParseDecimalRat(node.NumRaw)
	if err != nil || !rat.IsInt() || !rat.Num().IsInt64() {
		return 0, false
	}
	v := rat.Num().Int64()
	if v < 0 || v > math.MaxInt32 {
		return 0, false
	}
	return int(v), true
}

func displayPath(path string) string {
	if path == "" {
		return "/"
	}
	return path
}

// IsRequestError extracts *RequestError if present.
func IsRequestError(err error) (*RequestError, bool) {
	var re *RequestError
	if errors.As(err, &re) {
		return re, true
	}
	return nil, false
}

var validJSONSchemaPrimitiveTypes = map[string]bool{
	"null":    true,
	"boolean": true,
	"object":  true,
	"array":   true,
	"number":  true,
	"string":  true,
	"integer": true,
}

func validateSchemaTypeKeyword(tNode *JSONValue) error {
	switch tNode.Kind {
	case JSONString:
		if !validJSONSchemaPrimitiveTypes[tNode.Str] {
			return badRequestErr("INVALID_JSON_SCHEMA", fmt.Sprintf("unknown JSON Schema type %q", tNode.Str))
		}
		return nil
	case JSONArray:
		if len(tNode.Array) == 0 {
			return badRequestErr("INVALID_JSON_SCHEMA", "type array must not be empty")
		}
		seen := make(map[string]bool, len(tNode.Array))
		for _, elem := range tNode.Array {
			if elem.Kind != JSONString || !validJSONSchemaPrimitiveTypes[elem.Str] {
				return badRequestErr("INVALID_JSON_SCHEMA", "type array elements must be valid JSON Schema primitive types")
			}
			if seen[elem.Str] {
				return badRequestErr("INVALID_JSON_SCHEMA", fmt.Sprintf("duplicate type %q in type array", elem.Str))
			}
			seen[elem.Str] = true
		}
		return nil
	default:
		return badRequestErr("INVALID_JSON_SCHEMA", "type must be a valid JSON Schema type string or array of type strings")
	}
}

func validateNonNegativeSchemaInt(key string, node *JSONValue) error {
	if node.Kind != JSONNumber {
		return badRequestErr("INVALID_JSON_SCHEMA", fmt.Sprintf("%s must be a non-negative integer", key))
	}
	rat, err := ParseDecimalRat(node.NumRaw)
	if err != nil || !rat.IsInt() || !rat.Num().IsInt64() {
		return badRequestErr("INVALID_JSON_SCHEMA", fmt.Sprintf("%s must be a non-negative integer", key))
	}
	v := rat.Num().Int64()
	if v < 0 || v > math.MaxInt32 {
		return badRequestErr("INVALID_JSON_SCHEMA", fmt.Sprintf("%s must be a non-negative integer within range", key))
	}
	return nil
}
