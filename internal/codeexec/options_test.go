package codeexec

import (
	"strings"
	"testing"
)

func TestParseScriptOptionsAbsent(t *testing.T) {
	for _, code := range []string{"", "return 1;", "text(1);\n// @options: {\"timeout_ms\": 5}"} {
		opts, err := parseScriptOptions(code)
		if err != nil || opts.MaxOutputTokens != nil || opts.TimeoutMs != nil {
			t.Errorf("parseScriptOptions(%q) = %+v, %v", code, opts, err)
		}
	}
}

func TestParseScriptOptionsValues(t *testing.T) {
	opts, err := parseScriptOptions("  // @options: {\"max_output_tokens\": 2000, \"timeout_ms\": 60000}\nreturn 1;")
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if opts.MaxOutputTokens == nil || *opts.MaxOutputTokens != 2000 {
		t.Errorf("MaxOutputTokens = %v", opts.MaxOutputTokens)
	}
	if opts.TimeoutMs == nil || *opts.TimeoutMs != 60000 {
		t.Errorf("TimeoutMs = %v", opts.TimeoutMs)
	}
}

func TestParseScriptOptionsErrors(t *testing.T) {
	cases := map[string]string{
		`// @options: {"timeout": 5}`:                             "unknown field",
		`// @options: {"timeout_ms": 0}`:                          "timeout_ms must be between 1 and 9223372036854",
		`// @options: {"timeout_ms": 9223372036855}`:              "timeout_ms must be between 1 and 9223372036854",
		`// @options: {"max_output_tokens": 2097153}`:             "max_output_tokens must be between 1 and 2097152",
		`// @options: {"max_output_tokens": 4611686018427387903}`: "max_output_tokens must be between 1 and 2097152",
		`// @options: {"max_output_tokens": -1}`:                  "max_output_tokens must be between 1 and 2097152",
		`// @options: {"timeout_ms": "5"}`:                        "invalid @options line",
		`// @options: not json`:                                   "invalid @options line",
		`// @options: {"timeout_ms": 5} {"timeout_ms": 6}`:        "trailing data",
		`// @options: {"timeout_ms": 5} ]`:                        "trailing data",
		`// @options: {"timeout_ms": 5} }`:                        "trailing data",
		`// @options: null`:                                       "expected a JSON object",
		`// @options: [1]`:                                        "invalid @options line",
		`// @options: {"TIMEOUT_MS": 5}`:                          `unknown field "TIMEOUT_MS"`,
	}
	for code, want := range cases {
		_, err := parseScriptOptions(code)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("parseScriptOptions(%q) err = %v, want containing %q", code, err, want)
		}
	}
}
