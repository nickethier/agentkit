package codeexec

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// jsonNode is a parsed JSON value that keeps object key order.
type jsonNode struct {
	kind byte // 'o' object, 'a' array, 's' string, 'n' number, 'b' bool, 'z' null
	keys []string
	vals []*jsonNode // parallel to keys for objects; elements for arrays
	str  string      // string value, or raw number text
	b    bool
}

// parseJSONNode parses one JSON value, preserving object key order and the
// source text of numbers.
func parseJSONNode(data []byte) (*jsonNode, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	n, err := decodeJSONNode(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("codemode: trailing data after JSON value")
	}
	return n, nil
}

func decodeJSONNode(dec *json.Decoder) (*jsonNode, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch v := tok.(type) {
	case json.Delim:
		switch v {
		case '{':
			n := &jsonNode{kind: 'o'}
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, ok := keyTok.(string)
				if !ok {
					return nil, fmt.Errorf("codemode: unexpected object key %v", keyTok)
				}
				val, err := decodeJSONNode(dec)
				if err != nil {
					return nil, err
				}
				n.keys = append(n.keys, key)
				n.vals = append(n.vals, val)
			}
			_, err := dec.Token() // '}'
			return n, err
		case '[':
			n := &jsonNode{kind: 'a'}
			for dec.More() {
				val, err := decodeJSONNode(dec)
				if err != nil {
					return nil, err
				}
				n.vals = append(n.vals, val)
			}
			_, err := dec.Token() // ']'
			return n, err
		}
		return nil, fmt.Errorf("codemode: unexpected delimiter %v", v)
	case string:
		return &jsonNode{kind: 's', str: v}, nil
	case json.Number:
		return &jsonNode{kind: 'n', str: v.String()}, nil
	case bool:
		return &jsonNode{kind: 'b', b: v}, nil
	case nil:
		return &jsonNode{kind: 'z'}, nil
	}
	return nil, fmt.Errorf("codemode: unexpected JSON token %v", tok)
}

// get returns the value of key; nil when absent or n is not an object. With
// duplicate keys the last one wins, matching encoding/json.
func (n *jsonNode) get(key string) *jsonNode {
	if n == nil || n.kind != 'o' {
		return nil
	}
	for i := len(n.keys) - 1; i >= 0; i-- {
		if n.keys[i] == key {
			return n.vals[i]
		}
	}
	return nil
}

// pointer resolves a local JSON Pointer reference such as "#/$defs/A",
// unescaping ~1 and ~0. It returns nil when the reference is not local or
// does not resolve.
func (n *jsonNode) pointer(ref string) *jsonNode {
	rest, ok := strings.CutPrefix(ref, "#")
	if !ok {
		return nil
	}
	if rest == "" {
		return n
	}
	if !strings.HasPrefix(rest, "/") {
		return nil
	}
	cur := n
	for _, tok := range strings.Split(rest[1:], "/") {
		tok = strings.ReplaceAll(strings.ReplaceAll(tok, "~1", "/"), "~0", "~")
		switch {
		case cur == nil:
			return nil
		case cur.kind == 'o':
			cur = cur.get(tok)
		case cur.kind == 'a':
			idx, err := parseArrayIndex(tok)
			if err != nil || idx >= len(cur.vals) {
				return nil
			}
			cur = cur.vals[idx]
		default:
			return nil
		}
	}
	return cur
}

func parseArrayIndex(tok string) (int, error) {
	if tok == "" || (len(tok) > 1 && tok[0] == '0') {
		return 0, errors.New("invalid array index")
	}
	idx := 0
	for _, c := range tok {
		if c < '0' || c > '9' || idx > 1<<20 {
			return 0, errors.New("invalid array index")
		}
		idx = idx*10 + int(c-'0')
	}
	return idx, nil
}

// literal returns the compact JSON text of n, as used for enum, const, and
// default values.
func (n *jsonNode) literal() string {
	var b strings.Builder
	n.writeLiteral(&b)
	return b.String()
}

func (n *jsonNode) writeLiteral(b *strings.Builder) {
	switch n.kind {
	case 'o':
		b.WriteByte('{')
		for i, k := range n.keys {
			if i > 0 {
				b.WriteByte(',')
			}
			writeJSONString(b, k)
			b.WriteByte(':')
			n.vals[i].writeLiteral(b)
		}
		b.WriteByte('}')
	case 'a':
		b.WriteByte('[')
		for i, v := range n.vals {
			if i > 0 {
				b.WriteByte(',')
			}
			v.writeLiteral(b)
		}
		b.WriteByte(']')
	case 's':
		writeJSONString(b, n.str)
	case 'n':
		b.WriteString(n.str)
	case 'b':
		if n.b {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	default:
		b.WriteString("null")
	}
}

func writeJSONString(b *strings.Builder, s string) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s) // encoding a string cannot fail
	b.Write(bytes.TrimSuffix(buf.Bytes(), []byte("\n")))
}
