package codeexec

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strconv"
	"strings"
)

// SchemaLimits bounds schema compilation and validation work.
type SchemaLimits struct {
	MaxSchemaBytes, MaxSchemaDepth, MaxSchemaNodes, MaxValidationIssues int
	Value                                                               ValueLimits // bounds on the validated value
}

// schemaDecodeLimits bounds decoding the schema document itself: the schema's
// own size, depth and node caps, with the value's per-container and work caps.
func (l SchemaLimits) schemaDecodeLimits() ValueLimits {
	v := l.Value
	v.Bytes = l.MaxSchemaBytes
	v.Depth = l.MaxSchemaDepth
	v.Nodes = l.MaxSchemaNodes
	return v
}

// ErrInvalidSchema reports a schema outside the supported subset or limits.
var ErrInvalidSchema = errors.New("codemode: unsupported or over-limit output schema")

// ValidationIssue is one bounded, value-free description of a schema mismatch.
// Path is a JSON Pointer into the value; Keyword names the failed constraint.
type ValidationIssue struct {
	Path     string `json:"path"`
	Keyword  string `json:"keyword"`
	Expected string `json:"expected,omitempty"`
}

// ValidationResult reports whether a value satisfies an OutputSchema. Issues
// is capped by SchemaLimits.MaxValidationIssues; Valid never depends on the cap.
type ValidationResult struct {
	Valid  bool              `json:"valid"`
	Issues []ValidationIssue `json:"issues"`
}

type validationResult struct {
	ValidationResult
	// Context termination is not a validation outcome and never crosses JSON.
	err error
}

// OutputSchema is a compiled output contract over the supported JSON Schema
// subset. It is immutable and safe for concurrent Validate calls.
type OutputSchema struct {
	contract *outputContract
}

// CompileOutputSchema compiles schema under l. A schema outside the supported
// subset, or exceeding l, yields ErrInvalidSchema; context errors pass through.
func CompileOutputSchema(ctx context.Context, schema json.RawMessage, l SchemaLimits) (*OutputSchema, error) {
	if l.MaxSchemaBytes <= 0 || l.MaxSchemaDepth <= 0 || l.MaxSchemaNodes <= 0 || l.MaxValidationIssues <= 0 {
		return nil, ErrInvalidSchema
	}
	v, err := decodeSchema(ctx, string(schema), l)
	if err != nil {
		return nil, err
	}
	// Limits admit the caller's document; its canonical form may be longer and
	// is generated output, so it is not re-admitted.
	var canonical strings.Builder
	writeCanonical(&canonical, v)
	// Issue count alone bounds feedback; each issue is bounded by the value.
	c, err := compileSchemaTree(ctx, Snapshot{encoded: canonical.String()}, v, l, math.MaxInt)
	if err != nil {
		return nil, err
	}
	return &OutputSchema{contract: c}, nil
}

// Validate checks value against the schema. A value the transport codec
// refuses yields one issue {Keyword: "transport", Expected: "json"}; exhausting
// the work budget appends {Keyword: "work", Expected: "budget"}; context
// termination yields one issue {Keyword: "context", Expected: "cancelled"}.
func (s *OutputSchema) Validate(ctx context.Context, value json.RawMessage) ValidationResult {
	r := s.contract.Validate(ctx, Snapshot{encoded: string(value)})
	if r.err != nil {
		return ValidationResult{Issues: []ValidationIssue{{Keyword: "context", Expected: "cancelled"}}}
	}
	return r.ValidationResult
}

// Schema returns the compiled schema's canonical JSON.
func (s *OutputSchema) Schema() json.RawMessage {
	return json.RawMessage(s.contract.schema.encoded)
}

// All tree/data storage is private, decoded afresh from immutable Snapshot authority,
// and never modified after admission. A contract is safe for concurrent Validate calls.
type outputContract struct {
	schema        Snapshot
	root          *schemaNode
	limits        SchemaLimits
	feedbackBytes int // cap on the JSON issues array, brackets and commas included
}
type schemaNode struct {
	kind       string
	properties map[string]*schemaNode
	required   []string
	additional bool
	items      *schemaNode
	enum       []any
	bounds     map[string]float64
}

type schemaWork struct {
	ctx       context.Context
	remaining int
	err       error
	exhausted bool
}

func (w *schemaWork) step() bool {
	if w.err != nil || w.exhausted {
		return false
	}
	if e := w.ctx.Err(); e != nil {
		w.err = e
		return false
	}
	if w.remaining <= 0 {
		w.exhausted = true
		return false
	}
	w.remaining--
	return true
}

// compileContract returns ErrInvalidSchema for unsupported or over-limit
// schemas and context errors unchanged.
func compileContract(ctx context.Context, schema Snapshot, l SchemaLimits, feedbackBytes int) (*outputContract, error) {
	v, err := decodeSchema(ctx, schema.encoded, l)
	if err != nil {
		return nil, err
	}
	return compileSchemaTree(ctx, schema, v, l, feedbackBytes)
}

// decodeSchema admits a schema document under l's schema limits. It returns
// ErrInvalidSchema for refused documents and context errors unchanged.
func decodeSchema(ctx context.Context, schema string, l SchemaLimits) (any, error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	v, e := decodeValue(ctx, schema, l.schemaDecodeLimits())
	if e != nil {
		if ce := ctx.Err(); ce != nil {
			return nil, ce
		}
		return nil, ErrInvalidSchema
	}
	return v, nil
}

// compileSchemaTree compiles an admitted schema tree v; schema is the
// serialization the contract retains.
func compileSchemaTree(ctx context.Context, schema Snapshot, v any, l SchemaLimits, feedbackBytes int) (*outputContract, error) {
	w := schemaWork{ctx: ctx, remaining: l.Value.Work}
	n, ok := compileSchemaNode(&w, v)
	if w.err != nil {
		return nil, w.err
	}
	if !ok || w.exhausted {
		return nil, ErrInvalidSchema
	}
	return &outputContract{schema: schema, root: n, limits: l, feedbackBytes: feedbackBytes}, nil
}
func schemaKeys(w *schemaWork, m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		if !w.step() {
			return nil
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
func compileSchemaNode(w *schemaWork, v any) (*schemaNode, bool) {
	if !w.step() {
		return nil, false
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, false
	}
	n := &schemaNode{additional: true, bounds: make(map[string]float64)}
	for _, k := range schemaKeys(w, m) {
		if !w.step() {
			return nil, false
		}
		v := m[k]
		switch k {
		case "$schema":
			if v != "https://json-schema.org/draft/2020-12/schema" {
				return nil, false
			}
		case "type":
			s, ok := v.(string)
			if !ok {
				return nil, false
			}
			switch s {
			case "null", "boolean", "string", "number", "integer", "object", "array":
				n.kind = s
			default:
				return nil, false
			}
		case "title", "description":
			if _, ok := v.(string); !ok {
				return nil, false
			}
		case "properties":
			p, ok := v.(map[string]any)
			if !ok {
				return nil, false
			}
			n.properties = make(map[string]*schemaNode, len(p))
			for _, key := range schemaKeys(w, p) {
				if !w.step() {
					return nil, false
				}
				child, ok := compileSchemaNode(w, p[key])
				if !ok {
					return nil, false
				}
				n.properties[key] = child
			}
		case "required":
			a, ok := v.([]any)
			if !ok {
				return nil, false
			}
			seen := make(map[string]bool, len(a))
			for _, v := range a {
				if !w.step() {
					return nil, false
				}
				s, ok := v.(string)
				if !ok || seen[s] {
					return nil, false
				}
				seen[s] = true
				n.required = append(n.required, s)
			}
			sort.Strings(n.required)
		case "additionalProperties":
			b, ok := v.(bool)
			if !ok {
				return nil, false
			}
			n.additional = b
		case "items":
			child, ok := compileSchemaNode(w, v)
			if !ok {
				return nil, false
			}
			n.items = child
		case "enum":
			a, ok := v.([]any)
			if !ok || len(a) == 0 {
				return nil, false
			}
			for _, item := range a {
				if !schemaDataWork(w, item) {
					return nil, false
				}
			}
			n.enum = a
		case "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "minLength", "maxLength", "minItems", "maxItems":
			b, ok := v.(float64)
			// The strict scanner has already excluded nonfinite numbers.
			if !ok {
				return nil, false
			}
			switch k {
			case "minLength", "maxLength", "minItems", "maxItems":
				if b < 0 || math.Trunc(b) != b {
					return nil, false
				}
			}
			n.bounds[k] = b
		default:
			return nil, false
		}
	}
	for _, pair := range [][2]string{{"minLength", "maxLength"}, {"minItems", "maxItems"}, {"minimum", "maximum"}, {"minimum", "exclusiveMaximum"}, {"exclusiveMinimum", "maximum"}, {"exclusiveMinimum", "exclusiveMaximum"}} {
		lo, lok := n.bounds[pair[0]]
		hi, hok := n.bounds[pair[1]]
		if lok && hok && (lo > hi || (lo == hi && (strings.HasPrefix(pair[0], "exclusive") || strings.HasPrefix(pair[1], "exclusive")))) {
			return nil, false
		}
	}
	return n, true
}

// Enum values are data, not schema nodes. Account every data visit, including
// Unicode scans, without treating object keys as schema keywords.
func schemaDataWork(w *schemaWork, v any) bool {
	if !w.step() {
		return false
	}
	switch v := v.(type) {
	case string:
		for range v {
			if !w.step() {
				return false
			}
		}
	case []any:
		for _, x := range v {
			if !schemaDataWork(w, x) {
				return false
			}
		}
	case map[string]any:
		for _, k := range schemaKeys(w, v) {
			if !w.step() || !schemaDataWork(w, v[k]) {
				return false
			}
		}
	}
	return true
}

type outputWalk struct {
	schemaWork
	result        validationResult
	limits        SchemaLimits
	feedbackBytes int
	issueBytes    int
}

// Feedback policy caps the JSON issues ARRAY (including brackets/commas), not
// the {valid,issues} envelope. A cap smaller than [] may emit zero issues; validity
// remains independent of feedback truncation. Only bounded issues are marshaled.
// outputPath borrows raw key references and indices from admitted data. Cached
// rawBytes is a lower bound on JSON-encoded pointer bytes, not a rendered path.
// Stack-local links remain live only while their descendants are traversed.
type outputPath struct {
	parent   *outputPath
	key      string
	index    int // -1 means property key
	rawBytes int
}

func propertyPath(parent *outputPath, key string) outputPath {
	bytes := 1 + len(key)
	if parent != nil {
		bytes += parent.rawBytes
	}
	return outputPath{parent: parent, key: key, index: -1, rawBytes: bytes}
}
func itemPath(parent *outputPath, index int) outputPath {
	digits := 1
	for i := index; i >= 10; i /= 10 {
		digits++
	}
	bytes := 1 + digits
	if parent != nil {
		bytes += parent.rawBytes
	}
	return outputPath{parent: parent, index: index, rawBytes: bytes}
}
func (p *outputPath) segment() string {
	if p.index >= 0 {
		return strconv.Itoa(p.index)
	}
	return p.key
}

// Only issues that might fit can scan/render their paths. Pointer escaping is
// preflighted under the same context/work ledger, before bounded allocation.
func (w *outputWalk) renderPath(path *outputPath, allowance int) (string, bool) {
	size := 0
	for p := path; p != nil; p = p.parent {
		if !w.step() {
			return "", false
		}
		size++
		segment := p.segment()
		for i := 0; i < len(segment); i++ {
			b := segment[i]
			if !w.step() {
				return "", false
			}
			size++
			if b == '~' || b == '/' {
				size++
			}
			if size > allowance {
				return "", false
			}
		}
	}
	var b strings.Builder
	b.Grow(size)
	var render func(*outputPath) bool
	render = func(p *outputPath) bool {
		if p == nil {
			return true
		}
		if !render(p.parent) || !w.step() {
			return false
		}
		b.WriteByte('/')
		segment := p.segment()
		for i := 0; i < len(segment); i++ {
			if !w.step() {
				return false
			}
			switch segment[i] {
			case '~':
				b.WriteString("~0")
			case '/':
				b.WriteString("~1")
			default:
				b.WriteByte(segment[i])
			}
		}
		return true
	}
	if !render(path) {
		return "", false
	}
	return b.String(), true
}
func (w *outputWalk) issue(path *outputPath, keyword, expected string) {
	w.result.Valid = false
	if len(w.result.Issues) >= w.limits.MaxValidationIssues {
		return
	}
	remaining := w.feedbackBytes - w.issueBytes
	if len(w.result.Issues) > 0 {
		remaining--
	}
	// Keywords/categories are fixed ASCII identifiers, never candidate values.
	fixed := len(`{"path":"","keyword":""}`) + len(keyword)
	if expected != "" {
		fixed += len(`,"expected":""`) + len(expected)
	}
	rawBytes := 0
	if path != nil {
		rawBytes = path.rawBytes
	}
	if fixed > remaining || rawBytes > remaining-fixed {
		return
	}
	rendered, ok := w.renderPath(path, remaining-fixed)
	if !ok {
		return
	}
	issue := ValidationIssue{Path: rendered, Keyword: keyword, Expected: expected}
	b, e := json.Marshal(issue)
	if e != nil || len(b) > remaining {
		return
	}
	size := len(b)
	if len(w.result.Issues) > 0 {
		size++
	}
	w.issueBytes += size
	w.result.Issues = append(w.result.Issues, issue)
}
func (c *outputContract) newWalk(ctx context.Context) outputWalk {
	return outputWalk{schemaWork: schemaWork{ctx: ctx, remaining: c.limits.Value.Work}, limits: c.limits, feedbackBytes: c.feedbackBytes, issueBytes: 2, result: validationResult{ValidationResult: ValidationResult{Valid: true, Issues: []ValidationIssue{}}}}
}

// transportFailure also serves local JS encoding refusal before a Snapshot
// exists. It uses the exact same bounded issue producer as host decode refusal.
func (c *outputContract) transportFailure(ctx context.Context) validationResult {
	if e := ctx.Err(); e != nil {
		return validationResult{err: e}
	}
	w := c.newWalk(ctx)
	w.issue(nil, "transport", "json")
	if w.err != nil {
		return validationResult{err: w.err}
	}
	return w.result
}
func (c *outputContract) Validate(ctx context.Context, value Snapshot) validationResult {
	w := c.newWalk(ctx)
	if e := ctx.Err(); e != nil {
		return validationResult{err: e}
	}
	v, e := decodeValue(ctx, value.encoded, c.limits.Value)
	if e != nil {
		return c.transportFailure(ctx)
	}
	w.walk(c.root, v, nil)
	if w.err != nil {
		return validationResult{err: w.err}
	}
	if w.exhausted {
		w.issue(nil, "work", "budget")
	}
	return w.result
}
func instanceKind(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case float64:
		return "number"
	case map[string]any:
		return "object"
	case []any:
		return "array"
	}
	return ""
}
func (w *outputWalk) bound(n *schemaNode, path *outputPath, key, kind string, value float64, exclusive, lower bool) {
	b, ok := n.bounds[key]
	if !ok {
		return
	}
	bad := value > b
	if lower {
		bad = value < b
	}
	if exclusive && value == b {
		bad = true
	}
	if bad {
		w.issue(path, key, kind)
	}
}
func (w *outputWalk) walk(n *schemaNode, v any, path *outputPath) {
	if !w.step() {
		return
	}
	if n != nil {
		kind := instanceKind(v)
		matches := n.kind == "" || n.kind == kind
		if n.kind == "integer" {
			f, ok := v.(float64)
			matches = ok && math.Trunc(f) == f
		}
		if !matches {
			w.issue(path, "type", n.kind)
		}
		if n.enum != nil {
			matched := false
			for _, candidate := range n.enum {
				if !w.step() {
					return
				}
				if w.equal(v, candidate) {
					matched = true
					break
				}
				if w.err != nil || w.exhausted {
					return
				}
			}
			if !matched {
				w.issue(path, "enum", "enum")
			}
		}
	}
	switch v := v.(type) {
	case float64:
		if n != nil {
			w.bound(n, path, "minimum", "number", v, false, true)
			w.bound(n, path, "maximum", "number", v, false, false)
			w.bound(n, path, "exclusiveMinimum", "number", v, true, true)
			w.bound(n, path, "exclusiveMaximum", "number", v, true, false)
		}
	case string:
		length := 0
		for range v {
			if !w.step() {
				return
			}
			length++
		}
		if n != nil {
			w.bound(n, path, "minLength", "length", float64(length), false, true)
			w.bound(n, path, "maxLength", "length", float64(length), false, false)
		}
	case []any:
		var child *schemaNode
		if n != nil {
			w.bound(n, path, "minItems", "items", float64(len(v)), false, true)
			w.bound(n, path, "maxItems", "items", float64(len(v)), false, false)
			child = n.items
		}
		for i, item := range v {
			if !w.step() {
				return
			}
			childPath := itemPath(path, i)
			w.walk(child, item, &childPath)
			if w.err != nil || w.exhausted {
				return
			}
		}
	case map[string]any:
		if n != nil {
			for _, key := range n.required {
				if !w.step() {
					return
				}
				if _, ok := v[key]; !ok {
					childPath := propertyPath(path, key)
					w.issue(&childPath, "required", "property")
				}
			}
		}
		for _, key := range schemaKeys(&w.schemaWork, v) {
			if !w.step() {
				return
			}
			var child *schemaNode
			if n != nil {
				var known bool
				child, known = n.properties[key]
				if !known && !n.additional {
					childPath := propertyPath(path, key)
					w.issue(&childPath, "additionalProperties", "property")
				}
			}
			childPath := propertyPath(path, key)
			w.walk(child, v[key], &childPath)
			if w.err != nil || w.exhausted {
				return
			}
		}
	}
}

// The same work/context ledger covers enum comparison recursively. No reflect,
// serialization equality, or unbounded second validator is used.
func (w *outputWalk) equal(a, b any) bool {
	if !w.step() {
		return false
	}
	switch a := a.(type) {
	case nil:
		return b == nil
	case bool:
		v, ok := b.(bool)
		return ok && a == v
	case float64:
		v, ok := b.(float64)
		return ok && a == v
	case string:
		v, ok := b.(string)
		if !ok || len(a) != len(v) {
			return false
		}
		for i := 0; i < len(a); i++ {
			if !w.step() {
				return false
			}
			if a[i] != v[i] {
				return false
			}
		}
		return true
	case []any:
		v, ok := b.([]any)
		if !ok || len(a) != len(v) {
			return false
		}
		for i, x := range a {
			if !w.step() || !w.equal(x, v[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		v, ok := b.(map[string]any)
		if !ok || len(a) != len(v) {
			return false
		}
		for _, key := range schemaKeys(&w.schemaWork, a) {
			if !w.step() {
				return false
			}
			x, ok := v[key]
			if !ok || !w.equal(a[key], x) {
				return false
			}
		}
		return true
	}
	return false
}
