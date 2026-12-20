package catalog

import (
	"strings"
	"unicode"
)

// stopwords are common English words dropped from queries and documents
// because they match nearly everything.
var stopwords = map[string]bool{
	"a": true, "an": true, "and": true, "are": true, "as": true, "at": true,
	"be": true, "by": true, "for": true, "from": true, "in": true, "is": true,
	"it": true, "of": true, "on": true, "or": true, "the": true, "to": true,
	"with": true,
}

// tokenize splits text into lowercase search terms. Runs of letters and
// digits are further split at camelCase, acronym and letter/digit
// boundaries so identifiers such as atlas_listTagKeys match prose queries.
func tokenize(s string) []string {
	var out []string
	emit := func(rs []rune) {
		tok := strings.ToLower(string(rs))
		if !stopwords[tok] {
			out = append(out, tok)
		}
	}
	runes := []rune(s)
	start := -1
	for i, r := range runes {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			if start >= 0 {
				emit(runes[start:i])
				start = -1
			}
			continue
		}
		if start < 0 {
			start = i
			continue
		}
		if isTokenBoundary(runes, i) {
			emit(runes[start:i])
			start = i
		}
	}
	if start >= 0 {
		emit(runes[start:])
	}
	return out
}

// isTokenBoundary reports whether a new token starts at runes[i], given that
// runes[i-1] and runes[i] are both letters or digits.
func isTokenBoundary(runes []rune, i int) bool {
	prev, cur := runes[i-1], runes[i]
	if unicode.IsDigit(prev) != unicode.IsDigit(cur) {
		return true
	}
	if unicode.IsLower(prev) && unicode.IsUpper(cur) {
		return true
	}
	// Split an acronym from the word after it: HTTPServer -> HTTP, Server.
	return unicode.IsUpper(prev) && unicode.IsUpper(cur) &&
		i+1 < len(runes) && unicode.IsLower(runes[i+1])
}
