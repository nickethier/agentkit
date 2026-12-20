package inproc

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/nickethier/agentkit/budget"
	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/harness"
	"github.com/nickethier/agentkit/internal/codeexec"
)

// Session stream event kinds.
const (
	kindCreated         = "agent.created.v1"
	kindModelRequested  = "agent.model.requested.v1"
	kindModelCommitted  = "agent.model.committed.v1"
	kindCodeStarted     = "agent.code.started.v1"
	kindTurnCommitted   = "agent.turn.committed.v1"
	kindCancelRequested = "agent.cancel_requested.v1"
	kindCompleted       = "agent.completed.v1"
	kindFailed          = "agent.failed.v1"
	kindCancelled       = "agent.cancelled.v1"
)

// Model call statuses recorded in modelCommitted.Status.
const (
	modelStatusOK     = "ok"
	modelStatusFailed = "failed"
)

// Turn kinds recorded in turnCommitted.Kind.
const (
	turnObservation = "observation"
	turnCorrection  = "correction"
	turnScriptError = "script_error"
	turnValidation  = "validation"
)

// sessionCreated is the agent.created payload: the execution's identity and
// the limits it runs under, fixed for its whole life.
type sessionCreated struct {
	// Request is the canonical JSON of the Request as submitted.
	Request json.RawMessage `json:"request"`
	// RequestHash identifies Request; an equal hash is an equivalent request.
	RequestHash string `json:"requestHash"`
	// Limits are the request limits clamped to the host ceilings.
	Limits harness.Limits `json:"limits"`
	// Session is the host's effective session configuration, so resume
	// classifies and replays under the values the execution started with.
	Session        sessionSettings `json:"session"`
	Model          string          `json:"model"`
	PromptVersion  string          `json:"promptVersion"`
	HostAPIVersion string          `json:"hostAPIVersion"`
}

// sessionSettings is the session configuration journaled in agent.created.
type sessionSettings struct {
	SessionLimits
	// MaxResponseTokens is the per-call output-token cap before the
	// remaining MaxOutputTokens allowance lowers it.
	MaxResponseTokens int `json:"maxResponseTokens"`
}

// modelRequested is the agent.model.requested payload, written after budget
// admission and before the provider is called, so a crash mid-call is
// visible as an uncommitted attempt.
type modelRequested struct {
	Turn    int `json:"turn"`
	Attempt int `json:"attempt"`
	// RequestHash identifies the exact CompleteParams sent.
	RequestHash string `json:"requestHash"`
	// Reissue reports that this attempt re-sends an uncommitted earlier one,
	// so the provider may have served the request twice.
	Reissue bool `json:"reissue"`
	// Reservation is the admitted budget units for this attempt.
	Reservation int64 `json:"reservation"`
	// InputEstimate is the attempt's admitted input estimate, which counts
	// against MaxInputTokens until a successful commit reports the input.
	InputEstimate int64 `json:"inputEstimate"`
}

// modelCommitted is the agent.model.committed payload: the model's response
// in wire form and what the call cost, including provider failures.
type modelCommitted struct {
	Status string `json:"status"`
	// ErrorCode is a sanitized failure class, set when Status is "failed".
	ErrorCode  string        `json:"errorCode,omitempty"`
	Content    []wireBlock   `json:"content"`
	StopReason string        `json:"stopReason"`
	Usage      core.Usage    `json:"usage"`
	Charge     budget.Charge `json:"charge"`
}

// ToResponse rebuilds the response the live path classified, so resume
// classifies it identically.
func (c modelCommitted) ToResponse() core.CompleteResponse {
	blocks := make([]core.ContentBlock, 0, len(c.Content))
	for _, b := range c.Content {
		switch b.Type {
		case wireText:
			blocks = append(blocks, &core.TextBlock{Text: b.Text})
		case wireToolCall:
			blocks = append(blocks, &core.ToolCallBlock{ID: b.ID, Name: b.Name, Input: json.RawMessage(b.InputBytes)})
		}
	}
	return core.CompleteResponse{Content: blocks, StopReason: c.StopReason, Usage: c.Usage}
}

// codeStarted is the agent.code.started payload, the turn's script manifest,
// written before the script starts so the run can be identified, and
// replayed under the same source, seed, clock start and pins, from the
// journal alone. CodeExecutionID is "<execID>/t<turn>"; op IDs are
// "<CodeExecutionID>#<ordinal>". Its ClockStart is the event's timestamp and
// its Deadline is in Config.Clock time.
type codeStarted struct {
	codeexec.Manifest
}

// turnCommitted is the agent.turn.committed payload: the feedback the model
// sees for the turn, journaled verbatim so a later build's wording never
// rewrites a running execution's history.
type turnCommitted struct {
	Kind     string `json:"kind"`
	Feedback string `json:"feedback"`
	// IsError marks feedback that asks the model to correct itself; such
	// turns count toward MaxCorrections.
	IsError bool `json:"isError"`
	// Executed reports that the turn's script ran, so its call input is
	// replayed verbatim rather than normalized to {}.
	Executed      bool                `json:"executed"`
	DecisionUsage *core.DecisionUsage `json:"decisionUsage,omitempty"`
}

// cancelRequested is the agent.cancel_requested payload.
type cancelRequested struct {
	Reason        string    `json:"reason"`
	GraceDeadline time.Time `json:"graceDeadline"`
}

// completed is the terminal agent.completed payload.
type completed struct {
	Output   json.RawMessage  `json:"output"`
	Metadata harness.Metadata `json:"metadata"`
}

// failed is the terminal agent.failed payload.
type failed struct {
	Code      harness.ErrorCode `json:"code"`
	Message   string            `json:"message"`
	Retryable bool              `json:"retryable"`
}

// cancelled is the terminal agent.cancelled payload.
type cancelled struct {
	Reason       string          `json:"reason"`
	UncertainOps []harness.OpRef `json:"uncertainOps"`
}

// Wire block types.
const (
	wireText     = "text"
	wireToolCall = "tool_call"
)

// wireBlock is one block of journaled model content. Tool-call input is kept
// as a verbatim string because a truncated or malformed input is not valid
// JSON and must still be journaled and classified.
type wireBlock struct {
	Type       string `json:"type"`
	Text       string `json:"text,omitempty"`
	ID         string `json:"id,omitempty"`
	Name       string `json:"name,omitempty"`
	InputBytes string `json:"inputBytes,omitempty"`
}

// errUnsupportedContent reports a response block the session cannot
// journal or classify.
var errUnsupportedContent = errors.New("unsupported model content block")

// fromResponse converts response content to wire form. It fails on nil or
// non-text, non-tool-call blocks, which no valid model response contains.
func fromResponse(r core.CompleteResponse) ([]wireBlock, error) {
	out := make([]wireBlock, 0, len(r.Content))
	for _, b := range r.Content {
		switch v := b.(type) {
		case *core.TextBlock:
			if v == nil {
				return nil, errUnsupportedContent
			}
			out = append(out, wireBlock{Type: wireText, Text: v.Text})
		case *core.ToolCallBlock:
			if v == nil {
				return nil, errUnsupportedContent
			}
			out = append(out, wireBlock{Type: wireToolCall, ID: v.ID, Name: v.Name, InputBytes: string(v.Input)})
		default:
			return nil, errUnsupportedContent
		}
	}
	return out, nil
}
