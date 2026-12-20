package codeexec

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
)

// CanonicalJSON re-encodes JSON per RFC 8785 (JCS). Input must be valid JSON
// within l; otherwise ErrInvalidValue. Canonical bytes make hashes of the same
// value stable across encoders, key orders and whitespace.
func CanonicalJSON(ctx context.Context, in json.RawMessage, l ValueLimits) ([]byte, error) {
	v, err := decodeValue(ctx, string(in), l)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	b.Grow(len(in))
	writeCanonical(&b, v)
	return []byte(b.String()), nil
}

// ArgsHash is "sha256:" + hex(sha256(CanonicalJSON(args))). It identifies a
// call's arguments independently of how the caller serialized them.
func ArgsHash(ctx context.Context, args json.RawMessage, l ValueLimits) (string, error) {
	canonical, err := CanonicalJSON(ctx, args, l)
	if err != nil {
		return "", err
	}
	return canonicalHash(canonical), nil
}

// canonicalHash is "sha256:" + hex(sha256(canonical)).
func canonicalHash(canonical []byte) string {
	sum := sha256.Sum256(canonical)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// writeCanonical emits a value produced by decodeValue.
func writeCanonical(b *strings.Builder, v any) {
	switch v := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		b.WriteString(strconv.FormatBool(v))
	case float64:
		b.WriteString(canonicalNumber(v))
	case string:
		writeCanonicalString(b, v)
	case []any:
		b.WriteByte('[')
		for i, item := range v {
			if i > 0 {
				b.WriteByte(',')
			}
			writeCanonical(b, item)
		}
		b.WriteByte(']')
	case map[string]any:
		type entry struct {
			key   string
			units []uint16
		}
		entries := make([]entry, 0, len(v))
		for k := range v {
			entries = append(entries, entry{key: k, units: utf16.Encode([]rune(k))})
		}
		slices.SortFunc(entries, func(a, b entry) int { return slices.Compare(a.units, b.units) })
		b.WriteByte('{')
		for i, e := range entries {
			if i > 0 {
				b.WriteByte(',')
			}
			writeCanonicalString(b, e.key)
			b.WriteByte(':')
			writeCanonical(b, v[e.key])
		}
		b.WriteByte('}')
	}
}

// writeCanonicalString applies the JCS minimal escapes: quote, backslash and
// C0 controls only; controls without a short form use lowercase \u00xx.
func writeCanonicalString(b *strings.Builder, s string) {
	const digits = "0123456789abcdef"
	b.WriteByte('"')
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x20 && c != '"' && c != '\\' {
			continue
		}
		b.WriteString(s[start:i])
		switch c {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case '\b':
			b.WriteString(`\b`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		default:
			b.WriteString(`\u00`)
			b.WriteByte(digits[c>>4])
			b.WriteByte(digits[c&15])
		}
		start = i + 1
	}
	b.WriteString(s[start:])
	b.WriteByte('"')
}

// canonicalNumber renders a finite float64 as ECMAScript Number::toString does
// (ECMA-262 §6.1.6.1.20), which RFC 8785 §3.2.2.3 requires.
func canonicalNumber(f float64) string {
	if f == 0 {
		return "0" // includes -0
	}
	if f < 0 {
		return "-" + canonicalNumber(-f)
	}
	// Shortest round-trip digits: d[.ddd]e±x.
	e := strconv.FormatFloat(f, 'e', -1, 64)
	mantissa, exp, _ := strings.Cut(e, "e")
	digits := strings.Replace(mantissa, ".", "", 1)
	x, _ := strconv.Atoi(exp)
	k, n := len(digits), x+1 // n is the decimal point position
	switch {
	case k <= n && n <= 21:
		return digits + strings.Repeat("0", n-k)
	case 0 < n && n <= 21:
		return digits[:n] + "." + digits[n:]
	case -6 < n && n <= 0:
		return "0." + strings.Repeat("0", -n) + digits
	}
	out := digits[:1]
	if k > 1 {
		out += "." + digits[1:]
	}
	if n-1 >= 0 {
		return out + "e+" + strconv.Itoa(n-1)
	}
	return out + "e-" + strconv.Itoa(1-n)
}
