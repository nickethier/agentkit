package codeexec

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode"
	"unicode/utf8"
)

// tsDetail selects how much documentation a declaration carries.
type tsDetail int

const (
	tsSummary tsDetail = iota
	tsFull
)

const (
	tsMaxDepth          = 8    // nested schema levels rendered before falling back to unknown
	tsToolDescRunes     = 2000 // tool description cap in tsFull
	tsPropertyDescRunes = 300  // property description cap
)

// tsTool is one tool as the renderer sees it.
type tsTool struct {
	Ident       string          // script identifier from jsIdent
	Description string          // full tool description
	Schema      json.RawMessage // input schema; may be empty
	Validated   bool            // false renders args as unknown (unless schema empty)
}

// renderSignature returns the one-line summary signature, e.g.
// `atlas_query(args: { q: string; step?: string }): Promise<unknown>`.
func renderSignature(t tsTool) string {
	return t.Ident + "(" + renderArgs(t, nil) + "): Promise<unknown>"
}

// renderDeclaration returns `declare namespace tools { ... }` containing
// every tool's documented function declaration, in the given order.
func renderDeclaration(tools []tsTool, d tsDetail) string {
	var b strings.Builder
	b.WriteString("declare namespace tools {\n")
	for i, t := range tools {
		if i > 0 {
			b.WriteByte('\n')
		}
		desc := t.Description
		if d == tsSummary {
			desc = firstLine(desc)
		}
		desc = capRunes(desc, tsToolDescRunes)
		writeDocComment(&b, "  ", docLines(desc))
		ml := &tsMultiline{indent: "  ", full: d == tsFull}
		b.WriteString("  function " + t.Ident + "(" + renderArgs(t, ml) + "): Promise<unknown>;\n")
	}
	b.WriteString("}")
	return b.String()
}

// tsMultiline configures declaration-form rendering: objects span lines and
// indent is the indentation of the line holding the object's opening brace.
type tsMultiline struct {
	indent string
	full   bool // property doc comments
}

func (m *tsMultiline) nested() *tsMultiline {
	if m == nil {
		return nil
	}
	return &tsMultiline{indent: m.indent + "  ", full: m.full}
}

// renderArgs renders the args parameter. ml is nil for the single-line form.
func renderArgs(t tsTool, ml *tsMultiline) string {
	if len(bytes.TrimSpace(t.Schema)) == 0 {
		return "args?: object"
	}
	if !t.Validated {
		return "args: unknown"
	}
	root, err := parseJSONNode(t.Schema)
	if err != nil {
		return "args: unknown"
	}
	r := &tsRenderer{root: root, expanding: map[string]bool{}}
	typ := r.render(root, 0, ml)
	if eff := r.resolve(root); isObjectSchema(eff) && !hasRequired(eff) {
		return "args?: " + typ
	}
	return "args: " + typ
}

// tsRenderer renders schemas within one root document. expanding holds the
// $refs being expanded on the current path, so re-entering one is a cycle.
type tsRenderer struct {
	root      *jsonNode
	expanding map[string]bool
}

// resolve follows local $refs from n to the schema they name, returning nil
// for an unresolvable or cyclic chain.
func (r *tsRenderer) resolve(n *jsonNode) *jsonNode {
	seen := map[string]bool{}
	for {
		ref := n.get("$ref")
		if ref == nil {
			return n
		}
		if ref.kind != 's' || seen[ref.str] || len(seen) > tsMaxDepth {
			return nil
		}
		seen[ref.str] = true
		n = r.root.pointer(ref.str)
	}
}

func (r *tsRenderer) render(n *jsonNode, depth int, ml *tsMultiline) string {
	if n == nil || n.kind != 'o' || depth > tsMaxDepth {
		return "unknown"
	}
	if ref := n.get("$ref"); ref != nil {
		target := (*jsonNode)(nil)
		if ref.kind == 's' {
			target = r.root.pointer(ref.str)
		}
		if target == nil || r.expanding[ref.str] {
			return "unknown"
		}
		r.expanding[ref.str] = true
		defer delete(r.expanding, ref.str)
		return r.render(target, depth+1, ml)
	}
	if c := n.get("const"); c != nil {
		return c.literal()
	}
	if e := n.get("enum"); e != nil {
		if e.kind != 'a' || len(e.vals) == 0 {
			return "unknown"
		}
		literals := make([]string, len(e.vals))
		for i, v := range e.vals {
			literals[i] = v.literal()
		}
		return strings.Join(literals, " | ")
	}
	for _, key := range []string{"anyOf", "oneOf"} {
		if u := n.get(key); u != nil {
			return r.union(u, depth, ml)
		}
	}
	switch typ := n.get("type"); {
	case typ != nil && typ.kind == 's':
		return r.typeName(n, typ.str, depth, ml)
	case typ != nil && typ.kind == 'a' && len(typ.vals) > 0:
		members := make([]string, len(typ.vals))
		for i, v := range typ.vals {
			if v.kind != 's' {
				return "unknown"
			}
			members[i] = r.typeName(n, v.str, depth, ml)
		}
		return strings.Join(members, " | ")
	case typ == nil && n.get("properties") != nil:
		return r.object(n, depth, ml)
	}
	return "unknown"
}

func (r *tsRenderer) union(u *jsonNode, depth int, ml *tsMultiline) string {
	if u.kind != 'a' || len(u.vals) == 0 {
		return "unknown"
	}
	members := make([]string, len(u.vals))
	for i, v := range u.vals {
		members[i] = r.render(v, depth+1, ml)
	}
	return strings.Join(members, " | ")
}

func (r *tsRenderer) typeName(n *jsonNode, name string, depth int, ml *tsMultiline) string {
	switch name {
	case "string":
		return "string"
	case "number", "integer":
		return "number"
	case "boolean":
		return "boolean"
	case "null":
		return "null"
	case "object":
		return r.object(n, depth, ml)
	case "array":
		items := n.get("items")
		if items == nil {
			return "unknown[]"
		}
		elem := r.render(items, depth+1, ml)
		if strings.Contains(elem, " | ") {
			elem = "(" + elem + ")"
		}
		return elem + "[]"
	}
	return "unknown"
}

func (r *tsRenderer) object(n *jsonNode, depth int, ml *tsMultiline) string {
	props := n.get("properties")
	if props != nil && props.kind != 'o' {
		props = nil
	}
	required := map[string]bool{}
	if req := n.get("required"); req != nil && req.kind == 'a' {
		for _, v := range req.vals {
			if v.kind == 's' {
				required[v.str] = true
			}
		}
	}
	hasProps := props != nil && len(props.keys) > 0

	index := ""
	ap := n.get("additionalProperties")
	switch {
	case ap == nil, ap.kind == 'b' && !ap.b:
	case ap.kind == 'o' && !hasProps:
		index = r.render(ap, depth+1, ml.nested())
	default:
		index = "unknown"
	}

	if !hasProps && index == "" {
		if ap != nil && ap.kind == 'b' && !ap.b {
			return "{}"
		}
		return "Record<string, unknown>"
	}

	type member struct {
		doc  []string
		text string
	}
	var members []member
	inner := ml.nested()
	if hasProps {
		for i, key := range props.keys {
			if props.get(key) != props.vals[i] {
				continue // duplicate key: the last occurrence wins
			}
			opt := "?"
			if required[key] {
				opt = ""
			}
			m := member{text: propertyName(key) + opt + ": " + r.render(props.vals[i], depth+1, inner)}
			if ml != nil && ml.full {
				m.doc = propertyDoc(r.docSource(props.vals[i]))
			}
			members = append(members, m)
		}
	}
	if index != "" {
		members = append(members, member{text: "[key: string]: " + index})
	}

	var b strings.Builder
	if ml == nil {
		b.WriteString("{ ")
		for i, m := range members {
			if i > 0 {
				b.WriteString("; ")
			}
			b.WriteString(m.text)
		}
		b.WriteString(" }")
		return b.String()
	}
	b.WriteString("{\n")
	for _, m := range members {
		writeDocComment(&b, inner.indent, m.doc)
		b.WriteString(inner.indent + m.text + ";\n")
	}
	b.WriteString(ml.indent + "}")
	return b.String()
}

// docSource returns the node whose description and tags document a
// property: the property itself, or the target of its $ref when the property
// has no description of its own.
func (r *tsRenderer) docSource(n *jsonNode) *jsonNode {
	if n.get("$ref") == nil || n.get("description") != nil {
		return n
	}
	if target := r.resolve(n); target != nil {
		return target
	}
	return n
}

// isObjectSchema reports whether n describes an object: type "object", a
// type array containing "object", or no type with properties.
func isObjectSchema(n *jsonNode) bool {
	if n == nil {
		return false
	}
	typ := n.get("type")
	switch {
	case typ == nil:
		return n.get("properties") != nil
	case typ.kind == 's':
		return typ.str == "object"
	case typ.kind == 'a':
		for _, v := range typ.vals {
			if v.kind == 's' && v.str == "object" {
				return true
			}
		}
	}
	return false
}

func hasRequired(n *jsonNode) bool {
	req := n.get("required")
	return req != nil && req.kind == 'a' && len(req.vals) > 0
}

// propertyName renders a property key bare when it is a valid identifier,
// otherwise as a JSON string.
func propertyName(key string) string {
	if key != "" && jsIdent(key) == key && (key[0] < '0' || key[0] > '9') {
		return key
	}
	var b strings.Builder
	writeJSONString(&b, key)
	return b.String()
}

// propertyDoc returns the doc comment lines for a property schema: its capped
// description followed by validation tags.
func propertyDoc(n *jsonNode) []string {
	if n == nil || n.kind != 'o' {
		return nil
	}
	var lines []string
	if d := n.get("description"); d != nil && d.kind == 's' {
		lines = docLines(capRunes(d.str, tsPropertyDescRunes))
	}
	for _, tag := range []string{"format", "pattern", "minimum", "maximum", "minLength", "maxLength", "default"} {
		v := n.get(tag)
		if v == nil {
			continue
		}
		text := v.literal()
		if v.kind == 's' && tag != "default" {
			text = v.str
		}
		for i, l := range docLines(text) {
			if i == 0 {
				l = "@" + tag + " " + l
			}
			lines = append(lines, l)
		}
	}
	return lines
}

// firstLine returns the first non-blank line of s.
func firstLine(s string) string {
	for line := range strings.SplitSeq(s, "\n") {
		if strings.TrimSpace(line) != "" {
			return line
		}
	}
	return ""
}

// capRunes truncates s to limit runes, marking the cut with an ellipsis.
func capRunes(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	runes := []rune(s)
	return string(runes[:limit]) + "…"
}

// docLines sanitizes text for a doc comment and splits it into lines: control
// characters other than newline are dropped, `*/` cannot close the comment,
// trailing whitespace is trimmed, and surrounding blank lines are removed.
func docLines(text string) []string {
	text = strings.Map(func(r rune) rune {
		if r != '\n' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, text)
	text = strings.ReplaceAll(text, "*/", "*\\/")
	text = strings.Trim(text, "\n")
	if strings.TrimSpace(text) == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRightFunc(l, unicode.IsSpace)
	}
	return lines
}

// writeDocComment writes lines as a JSDoc block at indent; nothing when empty.
func writeDocComment(b *strings.Builder, indent string, lines []string) {
	switch len(lines) {
	case 0:
		return
	case 1:
		b.WriteString(indent + "/** " + lines[0] + " */\n")
		return
	}
	b.WriteString(indent + "/**\n")
	for _, l := range lines {
		if l == "" {
			b.WriteString(indent + " *\n")
		} else {
			b.WriteString(indent + " * " + l + "\n")
		}
	}
	b.WriteString(indent + " */\n")
}
