package codeexec

import (
	"strings"
	"testing"
	"time"
)

func TestTruncateOutputUnderLimit(t *testing.T) {
	if got := truncateOutput("abcd", 1); got != "abcd" {
		t.Fatalf("got %q", got)
	}
}

func TestTruncateOutputKeepsHeadAndTail(t *testing.T) {
	out := strings.Repeat("a", 10) + strings.Repeat("m", 100) + strings.Repeat("z", 10)
	got := truncateOutput(out, 5) // 20 characters kept
	want := strings.Repeat("a", 10) + "\n[... 100 characters omitted ...]\n" + strings.Repeat("z", 10)
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestTruncateOutputCountsRunes(t *testing.T) {
	out := strings.Repeat("é", 12)
	got := truncateOutput(out, 2) // 8 runes kept
	want := strings.Repeat("é", 4) + "\n[... 4 characters omitted ...]\n" + strings.Repeat("é", 4)
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestFormatResult(t *testing.T) {
	cases := []struct {
		out, errMsg, want string
	}{
		{"", "", "Script completed in 1.234s"},
		{"line", "", "Script completed in 1.234s\nline"},
		{"", "boom", "Script failed in 1.234s\nScript error: boom"},
		{"partial", "boom", "Script failed in 1.234s\npartial\nScript error: boom"},
	}
	for _, c := range cases {
		if got := formatResult(1234*time.Millisecond+400*time.Microsecond, c.out, c.errMsg); got != c.want {
			t.Errorf("formatResult(%q, %q) = %q, want %q", c.out, c.errMsg, got, c.want)
		}
	}
}
