package codeexec

import (
	"fmt"
	"strings"
	"time"
)

// charsPerToken estimates tokens from characters for output limits.
const charsPerToken = 4

// maxOutputBytes caps the output a script may produce before truncation, so
// the output held in Go stays small whatever the VM memory limit is.
const maxOutputBytes = 8 << 20

// maxOutputTokensLimit is the largest output cap a script or Options may set.
const maxOutputTokensLimit = maxOutputBytes / charsPerToken

// truncateOutput keeps the start and end of out when it exceeds maxTokens
// estimated tokens, joined by a marker that says how much was omitted.
func truncateOutput(out string, maxTokens int) string {
	runes := []rune(out)
	maxChars := maxTokens * charsPerToken
	if len(runes) <= maxChars {
		return out
	}
	head := maxChars / 2
	tail := maxChars - head
	omitted := len(runes) - head - tail
	return string(runes[:head]) +
		fmt.Sprintf("\n[... %d characters omitted ...]\n", omitted) +
		string(runes[len(runes)-tail:])
}

// formatResult renders the text the model sees for one script run. errMsg is
// empty when the script succeeded.
func formatResult(wall time.Duration, out, errMsg string) string {
	var b strings.Builder
	if errMsg == "" {
		b.WriteString("Script completed in ")
	} else {
		b.WriteString("Script failed in ")
	}
	b.WriteString(wall.Round(time.Millisecond).String())
	if out != "" {
		b.WriteString("\n")
		b.WriteString(out)
	}
	if errMsg != "" {
		b.WriteString("\nScript error: ")
		b.WriteString(errMsg)
	}
	return b.String()
}
