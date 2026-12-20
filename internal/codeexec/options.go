package codeexec

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"time"
)

// optionsPrefix starts the optional first line of a script that sets
// per-script options.
const optionsPrefix = "// @options:"

// maxTimeoutMs is the largest timeout_ms that fits in a time.Duration.
const maxTimeoutMs = math.MaxInt64 / int64(time.Millisecond)

// scriptOptions are the per-script options. A nil field was not set.
type scriptOptions struct {
	MaxOutputTokens *int `json:"max_output_tokens"`
	TimeoutMs       *int `json:"timeout_ms"`
}

// parseScriptOptions reads the `// @options: {...}` line when it is the first
// line of code. Unknown keys and non-positive values are errors.
func parseScriptOptions(code string) (scriptOptions, error) {
	var opts scriptOptions
	first, _, _ := strings.Cut(code, "\n")
	first = strings.TrimSpace(first)
	if !strings.HasPrefix(first, optionsPrefix) {
		return opts, nil
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(strings.TrimPrefix(first, optionsPrefix))))
	var fields map[string]json.RawMessage
	if err := dec.Decode(&fields); err != nil {
		return scriptOptions{}, fmt.Errorf("invalid @options line: %w", err)
	}
	if fields == nil {
		return scriptOptions{}, errors.New("invalid @options line: expected a JSON object")
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		return scriptOptions{}, errors.New("invalid @options line: trailing data after the JSON object")
	}
	for key, value := range fields {
		switch key {
		case "max_output_tokens":
			if err := json.Unmarshal(value, &opts.MaxOutputTokens); err != nil {
				return scriptOptions{}, fmt.Errorf("invalid @options line: %s: %w", key, err)
			}
		case "timeout_ms":
			if err := json.Unmarshal(value, &opts.TimeoutMs); err != nil {
				return scriptOptions{}, fmt.Errorf("invalid @options line: %s: %w", key, err)
			}
		default:
			return scriptOptions{}, fmt.Errorf("invalid @options line: unknown field %q", key)
		}
	}
	if opts.MaxOutputTokens != nil && (*opts.MaxOutputTokens <= 0 || *opts.MaxOutputTokens > maxOutputTokensLimit) {
		return scriptOptions{}, fmt.Errorf("invalid @options line: max_output_tokens must be between 1 and %d", maxOutputTokensLimit)
	}
	if opts.TimeoutMs != nil && (*opts.TimeoutMs <= 0 || int64(*opts.TimeoutMs) > maxTimeoutMs) {
		return scriptOptions{}, fmt.Errorf("invalid @options line: timeout_ms must be between 1 and %d", maxTimeoutMs)
	}
	return opts, nil
}
