// Package modelturn validates model responses and builds bounded corrective
// feedback for agent loops that drive a model one turn at a time.
package modelturn

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nickethier/agentkit/core"
)

// StopResponseSizeExceeded is the synthetic stop reason for an over-size stream.
const StopResponseSizeExceeded = "response_size_exceeded"

// ProtocolMarker is the assistant text used when a rejected response has no
// usable tool-call ID to attach feedback to.
const ProtocolMarker = "Response rejected."

// ErrTurnsExceeded and ErrCorrectionsExceeded report exhausted turn budgets,
// so callers can map each to their own terminal error.
var (
	ErrTurnsExceeded       = errors.New("model turns exceeded")
	ErrCorrectionsExceeded = errors.New("model corrections exceeded")
)

// ErrInvalidResponse reports a model response whose tool-call IDs cannot be
// safely replayed to the provider.
var ErrInvalidResponse = errors.New("invalid model response")

// Limits bounds one model response and the feedback built from it.
type Limits struct {
	MaxToolIDBytes   int
	MaxResponseBytes int
	MaxFeedbackBytes int
	MaxTurns         int
	MaxCorrections   int
}

// NextTurnError reports whether another model turn is allowed. It checks the
// correction budget first when the next turn would be a correction.
func NextTurnError(needsCorrection bool, turns, corrections int, l Limits) error {
	if needsCorrection && corrections >= l.MaxCorrections {
		return ErrCorrectionsExceeded
	}
	if turns >= l.MaxTurns {
		return ErrTurnsExceeded
	}
	return nil
}

// UsableProtocolString reports whether s is a nonblank, valid UTF-8 string of
// at most limit bytes without control characters, safe to echo to a provider.
func UsableProtocolString(s string, limit int) bool {
	if len(s) > limit || strings.TrimSpace(s) == "" || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// ValidateResponseIDs rejects responses with unusable or duplicate tool-call
// IDs, which would make feedback unattributable. It returns ErrInvalidResponse.
func ValidateResponseIDs(r core.CompleteResponse, l Limits) error {
	ids := make(map[string]bool)
	for _, b := range r.Content {
		if c, ok := b.(*core.ToolCallBlock); ok && c != nil {
			if !UsableProtocolString(c.ID, l.MaxToolIDBytes) || ids[c.ID] {
				return ErrInvalidResponse
			}
			ids[c.ID] = true
		}
	}
	return nil
}

// ProtocolCode extracts code from an input envelope that is exactly an object
// with one string "code" field. It reads the envelope token-by-token so
// duplicate keys are not silently overwritten.
func ProtocolCode(input json.RawMessage) (string, bool) {
	d := json.NewDecoder(strings.NewReader(string(input)))
	tok, err := d.Token()
	if err != nil || tok != json.Delim('{') {
		return "", false
	}
	seen := false
	code := ""
	for d.More() {
		key, e := d.Token()
		if e != nil || key != "code" || seen {
			return "", false
		}
		seen = true
		value, e := d.Token()
		if e != nil {
			return "", false
		}
		var valid bool
		code, valid = value.(string)
		if !valid {
			return "", false
		}
	}
	tok, err = d.Token()
	if err != nil || tok != json.Delim('}') || !seen || !utf8.ValidString(code) {
		return "", false
	}
	if _, err = d.Token(); err != io.EOF {
		return "", false
	}
	return code, true
}

// ResponseSize reports whether the response's encoded size exceeds limit.
func ResponseSize(r core.CompleteResponse, limit int) bool {
	// Measure without marshalling RawMessage: invalid/truncated JSON is recoverable.
	n := 2
	for index, b := range r.Content {
		if index > 0 {
			n++
		}
		var fields []string
		switch v := b.(type) {
		case *core.TextBlock:
			if v == nil {
				continue
			}
			fields = []string{v.Text}
			n += len(`{"Text":}`)
		case *core.ToolCallBlock:
			if v == nil {
				continue
			}
			fields = []string{v.ID, v.Name}
			n += len(`{"ID":,"Name":,"Input":}`)
			if len(v.Input) > limit-n {
				return true
			}
			n += len(v.Input)
		default:
			continue
		}
		for _, s := range fields {
			m, ok := ScalarEncodedSize([]string{s}, limit)
			if !ok || m > limit-n {
				return true
			}
			n += m
		}
		if n > limit {
			return true
		}
	}
	return n > limit
}

// ScalarEncodedSize returns the compact, HTML-escaped JSON string size of the
// concatenated parts, or ok=false if invalid UTF-8 or over limit. Prose is
// scanned before allocation so callers can encode into one exactly-sized buffer.
func ScalarEncodedSize(parts []string, limit int) (int, bool) {
	n := 2
	if n > limit {
		return 0, false
	}
	for _, s := range parts {
		if !utf8.ValidString(s) {
			return 0, false
		}
		for _, r := range s {
			size := utf8.RuneLen(r)
			switch r {
			case '"', '\\', '\n', '\r', '\t', '\b', '\f':
				size = 2
			default:
				if r < 0x20 || r == '<' || r == '>' || r == '&' || r == '\u2028' || r == '\u2029' {
					size = 6
				}
			}
			if size > limit-n {
				return 0, false
			}
			n += size
		}
	}
	return n, true
}

// AssistantCallsFit measures the same compact, HTML-escaped assistant envelope
// used for provider replay, without allocating its expanded representation.
// Unexecuted malformed inputs must be normalized to {} before this measurement.
func AssistantCallsFit(calls []core.ContentBlock, limit int) bool {
	n := len(`{"role":"assistant","content":[]}`)
	for index, block := range calls {
		c, ok := block.(*core.ToolCallBlock)
		if !ok || c == nil || len(c.Input) > limit {
			return false
		}
		if index > 0 {
			n++
		}
		n += len(`{"type":"tool_call","id":,"name":,"input":}`)
		for _, field := range []string{c.ID, c.Name} {
			size, valid := ScalarEncodedSize([]string{field}, limit)
			if !valid || size > limit-n {
				return false
			}
			n += size
		}
		var compact bytes.Buffer
		if json.Compact(&compact, c.Input) != nil {
			return false
		}
		input := compact.Bytes()
		for i := 0; i < len(input); i++ {
			size := 1
			switch input[i] {
			case '<', '>', '&':
				size = 6
			case 0xe2:
				if i+2 < len(input) && input[i+1] == 0x80 && (input[i+2] == 0xa8 || input[i+2] == 0xa9) {
					size = 6
					i += 2
				}
			}
			if size > limit-n {
				return false
			}
			n += size
		}
	}
	return n <= limit
}

// NormalizedFeedback builds the assistant/user message pair that replays the
// response's tool calls with feedback as each result, or falls back to a
// ProtocolMarker text pair. It returns nil when nothing fits the limits.
func NormalizedFeedback(r core.CompleteResponse, feedback string, executed, isError bool, l Limits) []core.Message {
	calls := []core.ContentBlock{}
	results := []core.ContentBlock{}
	for _, b := range r.Content {
		if c, ok := b.(*core.ToolCallBlock); ok && c != nil {
			if !UsableProtocolString(c.Name, l.MaxToolIDBytes) {
				calls = nil
				results = nil
				break
			}
			input := json.RawMessage(`{}`)
			if executed {
				input = c.Input
			}
			calls = append(calls, &core.ToolCallBlock{ID: c.ID, Name: c.Name, Input: input})
			results = append(results, &core.ToolResultBlock{ID: c.ID, Output: feedback, IsError: isError})
		}
	}
	if len(calls) > 0 {
		m := []core.Message{{Role: core.RoleAssistant, Content: calls}, {Role: core.RoleUser, Content: results}}
		result, resultErr := json.Marshal(m[1])
		if AssistantCallsFit(calls, l.MaxResponseBytes) && resultErr == nil && len(result) <= l.MaxFeedbackBytes {
			return m
		}
	}
	// An executed script must never be rewritten as a rejected model response.
	// Let the runner retry with bounded size feedback in the same call/result form.
	if executed {
		return nil
	}
	marker := []core.Message{{Role: core.RoleAssistant, Content: []core.ContentBlock{&core.TextBlock{Text: ProtocolMarker}}}, {Role: core.RoleUser, Content: []core.ContentBlock{&core.TextBlock{Text: feedback}}}}
	b, err := json.Marshal(marker)
	if err != nil || len(b) > l.MaxFeedbackBytes {
		return nil
	}
	return marker
}
