package core

import (
	"errors"
	"fmt"
)

// CompletionErrorKind classifies provider completion failures so callers can
// decide how to react (retry, shrink context, fail closed) without parsing
// provider-specific error strings.
type CompletionErrorKind string

const (
	// KindInterrupted indicates the stream or response terminated before a
	// validated terminal event or completed item.
	KindInterrupted CompletionErrorKind = "interrupted"
	// KindTransient indicates a retryable upstream failure such as HTTP 429,
	// 5xx, rate limits, or transport interruptions.
	KindTransient CompletionErrorKind = "transient"
	// KindTokenLimit indicates the response hit a token or byte ceiling
	// (max_tokens, max_output_tokens, response_size_exceeded, context length).
	KindTokenLimit CompletionErrorKind = "token_limit"
	// KindRejected indicates a non-retryable rejection such as a model
	// refusal, content filter, or permanent HTTP 4xx error.
	KindRejected CompletionErrorKind = "rejected"
	// KindUnsupportedOutput indicates the provider returned an output item or
	// content part type that the adapter cannot represent safely.
	KindUnsupportedOutput CompletionErrorKind = "unsupported_output"
	// KindInvalidProposal indicates a malformed tool call proposal or invalid
	// provider replay state.
	KindInvalidProposal CompletionErrorKind = "invalid_proposal"
)

// Sentinel errors matching CompletionError.Kind via errors.Is.
var (
	ErrInterrupted       = errors.New("core: completion interrupted")
	ErrTransient         = errors.New("core: transient completion failure")
	ErrTokenLimit        = errors.New("core: completion token limit reached")
	ErrRejected          = errors.New("core: completion rejected")
	ErrUnsupportedOutput = errors.New("core: unsupported completion output")
	ErrInvalidProposal   = errors.New("core: invalid completion proposal")
)

// CompletionError is the structured error returned by completion providers
// and Complete. Callers can match its Kind with errors.Is against the
// ErrInterrupted..ErrInvalidProposal sentinels or inspect fields with
// errors.As.
type CompletionError struct {
	Kind       CompletionErrorKind
	Provider   string
	Code       string
	StatusCode int
	Message    string
	Err        error
}

func (e *CompletionError) Error() string {
	prefix := "completion"
	if e.Provider != "" {
		prefix = e.Provider
	}
	kind := string(e.Kind)
	if kind == "" {
		kind = "error"
	}
	switch {
	case e.StatusCode != 0 && e.Code != "" && e.Message != "":
		return fmt.Sprintf("%s: %s (%d %s): %s", prefix, kind, e.StatusCode, e.Code, e.Message)
	case e.StatusCode != 0 && e.Message != "":
		return fmt.Sprintf("%s: %s (%d): %s", prefix, kind, e.StatusCode, e.Message)
	case e.Code != "" && e.Message != "":
		return fmt.Sprintf("%s: %s (%s): %s", prefix, kind, e.Code, e.Message)
	case e.Message != "":
		return fmt.Sprintf("%s: %s: %s", prefix, kind, e.Message)
	case e.Code != "":
		return fmt.Sprintf("%s: %s (%s)", prefix, kind, e.Code)
	case e.StatusCode != 0:
		return fmt.Sprintf("%s: %s (%d)", prefix, kind, e.StatusCode)
	case e.Err != nil:
		return fmt.Sprintf("%s: %s: %v", prefix, kind, e.Err)
	default:
		return fmt.Sprintf("%s: %s", prefix, kind)
	}
}

func (e *CompletionError) Unwrap() error { return e.Err }

func (e *CompletionError) Is(target error) bool {
	switch target {
	case ErrInterrupted:
		return e.Kind == KindInterrupted
	case ErrTransient:
		return e.Kind == KindTransient
	case ErrTokenLimit:
		return e.Kind == KindTokenLimit
	case ErrRejected:
		return e.Kind == KindRejected
	case ErrUnsupportedOutput:
		return e.Kind == KindUnsupportedOutput
	case ErrInvalidProposal:
		return e.Kind == KindInvalidProposal
	}
	var other *CompletionError
	if errors.As(target, &other) && other.Kind != "" {
		return e.Kind == other.Kind
	}
	return false
}
