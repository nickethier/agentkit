// Package router dispatches core.Completer calls to one of several backends
// based on a longest-prefix match against the model ID. For example, route
// Claude models through provider/anthropic while sending other models to
// provider/openai or another OpenAI-compatible backend.
package router

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/nickethier/agentkit/core"
)

// ErrNoBackend is returned when no prefix matches and no fallback is set.
var ErrNoBackend = errors.New("router: no backend for model")

// Completer dispatches by model-ID prefix to a registered backend.
//
// Backends is a map of model-ID prefix → completer. Longest-prefix match wins.
// Fallback handles unknown prefixes; if nil, an unknown model returns
// ErrNoBackend.
type Completer struct {
	prefixes []string // sorted longest-first for fast longest-match
	backends map[string]core.Completer
	fallback core.Completer
}

var _ core.Completer = (*Completer)(nil)

// New constructs a Completer. Panics if any backend is nil — programmer error,
// not a runtime condition.
func New(backends map[string]core.Completer, fallback core.Completer) *Completer {
	for prefix, b := range backends {
		if b == nil {
			panic(fmt.Sprintf("router: nil backend for prefix %q", prefix))
		}
	}
	prefixes := make([]string, 0, len(backends))
	for p := range backends {
		prefixes = append(prefixes, p)
	}
	// Sort longest first so the first match wins. Tie-break alphabetically so
	// dispatch is deterministic when two registered prefixes have equal length.
	sort.Slice(prefixes, func(i, j int) bool {
		if len(prefixes[i]) != len(prefixes[j]) {
			return len(prefixes[i]) > len(prefixes[j])
		}
		return prefixes[i] < prefixes[j]
	})
	return &Completer{
		prefixes: prefixes,
		backends: backends,
		fallback: fallback,
	}
}

// Stream picks the backend whose registered prefix is the longest match for
// params.Model, or the fallback. Returns ErrNoBackend if neither applies.
func (c *Completer) Stream(ctx context.Context, params core.CompleteParams) (*core.StreamIter, error) {
	for _, p := range c.prefixes {
		if strings.HasPrefix(params.Model, p) {
			return c.backends[p].Stream(ctx, params)
		}
	}
	if c.fallback != nil {
		return c.fallback.Stream(ctx, params)
	}
	return nil, fmt.Errorf("%w: %q", ErrNoBackend, params.Model)
}
