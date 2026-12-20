package codeexec

import (
	"context"
	_ "embed"
	"errors"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ValueLimits bounds each transport side independently, including duplicated subtrees.
// Work uses side-local JS visits/UTF-16 units or host bytes/values, not CPU or RSS units.
type ValueLimits struct{ Bytes, Depth, Nodes, Properties, Items, Work int }

// ErrInvalidValue reports a value the transport codec refuses: malformed JSON,
// duplicate keys, lone surrogates, nonfinite numbers, or a breach of ValueLimits.
var ErrInvalidValue = errors.New("codemode: unsupported or over-limit transport value")

// transportSource evaluates to a factory: (trusted ValueLimits) => {encode, parseFrozen}.
// Capture the returned factory before evaluating untrusted source; never publish it.
//
//go:embed transport.js
var transportSource string

// Snapshot is an immutable encoded transport value; decodeSnapshot verifies
// its construction so validators can trust its encoding.
type Snapshot struct{ encoded string }

func decodeSnapshot(ctx context.Context, encoded string, limits ValueLimits) (Snapshot, error) {
	_, err := scanTransport(ctx, encoded, limits, false)
	if err != nil {
		return Snapshot{}, err
	}
	return Snapshot{encoded: encoded}, nil
}
func decodeValue(ctx context.Context, encoded string, limits ValueLimits) (any, error) {
	return scanTransport(ctx, encoded, limits, true)
}

type transportScanner struct {
	ctx            context.Context
	text           string
	limits         ValueLimits
	i, nodes, work int
	decode         bool
	err            error
}

func transportInvalid() error { return ErrInvalidValue }
func scanTransport(ctx context.Context, text string, l ValueLimits, decode bool) (any, error) {
	if len(text) > l.Bytes || l.Bytes <= 0 || l.Depth <= 0 || l.Nodes <= 0 || l.Items <= 0 || l.Properties <= 0 || l.Work <= 0 {
		return nil, transportInvalid()
	}
	s := transportScanner{ctx: ctx, text: text, limits: l, decode: decode}
	s.space()
	v := s.value(1)
	s.space()
	if s.i != len(text) && s.err == nil {
		s.err = transportInvalid()
	}
	return v, s.err
}

// Every consumed byte and value visit is charged; context is checked at every charge.
func (s *transportScanner) charge(n int) bool {
	if s.err != nil {
		return false
	}
	if err := s.ctx.Err(); err != nil {
		s.err = err
		return false
	}
	if n > s.limits.Work-s.work {
		s.err = transportInvalid()
		return false
	}
	s.work += n
	return true
}
func (s *transportScanner) advance(n int) {
	if s.charge(n) {
		s.i += n
	}
}
func (s *transportScanner) bad() {
	if s.err == nil {
		s.err = transportInvalid()
	}
}
func (s *transportScanner) space() {
	for s.i < len(s.text) && s.err == nil {
		switch s.text[s.i] {
		case ' ', '\t', '\r', '\n':
			s.advance(1)
		default:
			return
		}
	}
}
func (s *transportScanner) take(c byte) bool {
	if s.err == nil && s.i < len(s.text) && s.text[s.i] == c {
		s.advance(1)
		return s.err == nil
	}
	s.bad()
	return false
}
func (s *transportScanner) value(depth int) any {
	if !s.charge(1) {
		return nil
	}
	s.nodes++
	if depth > s.limits.Depth || s.nodes > s.limits.Nodes || s.i >= len(s.text) {
		s.bad()
		return nil
	}
	switch s.text[s.i] {
	case '"':
		return s.stringValue(s.decode)
	case '{':
		return s.object(depth)
	case '[':
		return s.array(depth)
	case 'n':
		s.literal("null")
		return nil
	case 't':
		s.literal("true")
		return true
	case 'f':
		s.literal("false")
		return false
	default:
		return s.number()
	}
}
func (s *transportScanner) literal(word string) {
	if !strings.HasPrefix(s.text[s.i:], word) {
		s.bad()
		return
	}
	s.advance(len(word))
}
func (s *transportScanner) number() any {
	start := s.i
	if s.i < len(s.text) && s.text[s.i] == '-' {
		s.advance(1)
	}
	if s.err != nil || s.i >= len(s.text) {
		s.bad()
		return nil
	}
	if s.text[s.i] == '0' {
		s.advance(1)
	} else if s.text[s.i] >= '1' && s.text[s.i] <= '9' {
		s.digits()
	} else {
		s.bad()
		return nil
	}
	if s.i < len(s.text) && s.text[s.i] == '.' {
		s.advance(1)
		if !s.digits() {
			s.bad()
		}
	}
	if s.i < len(s.text) && (s.text[s.i] == 'e' || s.text[s.i] == 'E') {
		s.advance(1)
		if s.i < len(s.text) && (s.text[s.i] == '+' || s.text[s.i] == '-') {
			s.advance(1)
		}
		if !s.digits() {
			s.bad()
		}
	}
	if s.err != nil {
		return nil
	}
	n, e := strconv.ParseFloat(s.text[start:s.i], 64)
	if e != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		s.bad()
		return nil
	}
	return n
}
func (s *transportScanner) digits() bool {
	start := s.i
	for s.err == nil && s.i < len(s.text) && s.text[s.i] >= '0' && s.text[s.i] <= '9' {
		s.advance(1)
	}
	return s.i > start
}
func (s *transportScanner) hex() rune {
	if len(s.text)-s.i < 4 {
		s.bad()
		return 0
	}
	var n rune
	for range 4 {
		c := s.text[s.i]
		var d byte
		switch {
		case c >= '0' && c <= '9':
			d = c - '0'
		case c >= 'a' && c <= 'f':
			d = c - 'a' + 10
		case c >= 'A' && c <= 'F':
			d = c - 'A' + 10
		default:
			s.bad()
			return 0
		}
		n = n*16 + rune(d)
		s.advance(1)
		if s.err != nil {
			return 0
		}
	}
	return n
}

// Verification never builds scalar strings. Object keys alone must be decoded to
// detect equivalent escaped duplicate keys; their storage is property/work bounded.
func (s *transportScanner) stringValue(materialize bool) string {
	if !s.take('"') {
		return ""
	}
	start := s.i
	segment := start
	var b strings.Builder
	escaped := false
	for s.err == nil && s.i < len(s.text) {
		c := s.text[s.i]
		if c == '"' {
			end := s.i
			s.advance(1)
			if !materialize {
				return ""
			}
			if !escaped {
				return s.text[start:end]
			}
			b.WriteString(s.text[segment:end])
			return b.String()
		}
		if c == '\\' {
			if materialize {
				b.WriteString(s.text[segment:s.i])
			}
			escaped = true
			s.advance(1)
			if s.err != nil || s.i >= len(s.text) {
				s.bad()
				break
			}
			e := s.text[s.i]
			s.advance(1)
			var r rune
			switch e {
			case '"', '\\', '/':
				r = rune(e)
			case 'b':
				r = '\b'
			case 'f':
				r = '\f'
			case 'n':
				r = '\n'
			case 'r':
				r = '\r'
			case 't':
				r = '\t'
			case 'u':
				r = s.hex()
				if r >= 0xd800 && r <= 0xdbff {
					if !s.take('\\') || !s.take('u') {
						break
					}
					low := s.hex()
					if low < 0xdc00 || low > 0xdfff {
						s.bad()
						break
					}
					r = 0x10000 + (r-0xd800)*0x400 + low - 0xdc00
				} else if r >= 0xdc00 && r <= 0xdfff {
					s.bad()
				}
			default:
				s.bad()
			}
			if materialize && s.err == nil {
				b.WriteRune(r)
			}
			segment = s.i
			continue
		}
		if c < 0x20 {
			s.bad()
			break
		}
		_, size := utf8.DecodeRuneInString(s.text[s.i:])
		if size == 1 && c >= 0x80 {
			s.bad()
			break
		}
		s.advance(size)
	}
	s.bad()
	return ""
}
func (s *transportScanner) object(depth int) any {
	s.advance(1)
	s.space()
	keys := make(map[string]struct{})
	var out map[string]any
	if s.decode {
		out = make(map[string]any)
	}
	if s.i < len(s.text) && s.text[s.i] == '}' {
		s.advance(1)
		if s.decode {
			return out
		}
		return nil
	}
	count := 0
	for s.err == nil {
		count++
		if count > s.limits.Properties {
			s.bad()
			break
		}
		key := s.stringValue(true)
		if s.err != nil {
			break
		}
		if _, exists := keys[key]; exists {
			s.bad()
			break
		}
		keys[key] = struct{}{}
		s.space()
		if !s.take(':') {
			break
		}
		s.space()
		v := s.value(depth + 1)
		if s.decode {
			out[key] = v
		}
		s.space()
		if s.i < len(s.text) && s.text[s.i] == '}' {
			s.advance(1)
			break
		}
		if !s.take(',') {
			break
		}
		s.space()
	}
	if s.decode {
		return out
	}
	return nil
}
func (s *transportScanner) array(depth int) any {
	s.advance(1)
	s.space()
	var out []any
	if s.decode {
		out = make([]any, 0)
	}
	if s.i < len(s.text) && s.text[s.i] == ']' {
		s.advance(1)
		if s.decode {
			return out
		}
		return nil
	}
	count := 0
	for s.err == nil {
		count++
		if count > s.limits.Items {
			s.bad()
			break
		}
		v := s.value(depth + 1)
		if s.decode {
			out = append(out, v)
		}
		s.space()
		if s.i < len(s.text) && s.text[s.i] == ']' {
			s.advance(1)
			break
		}
		if !s.take(',') {
			break
		}
		s.space()
	}
	if s.decode {
		return out
	}
	return nil
}
