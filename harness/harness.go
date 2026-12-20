package harness

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"
	"time"
)

// Harness runs agent executions identified by caller-assigned IDs.
type Harness interface {
	// Start creates or reattaches the execution named by req.ExecutionID.
	// Repeating Start with the same ID and an equivalent request returns the
	// same execution; a differing request fails with ErrExecutionConflict.
	Start(ctx context.Context, req Request) (Execution, error)
	// Resume reattaches an existing execution. ErrNotFound if never created.
	Resume(ctx context.Context, executionID string) (Execution, error)
	// Cancel asks the execution to stop; reason is recorded for diagnosis.
	Cancel(ctx context.Context, executionID, reason string) error
	// Status reports the execution's current state without blocking.
	Status(ctx context.Context, executionID string) (Status, error)
}

// Execution is a handle on one running or finished execution.
type Execution interface {
	// ID returns the execution's caller-assigned ID.
	ID() string
	// Wait blocks until the execution is terminal, the harness stops it, or
	// ctx ends, and never returns a partial Result. A terminal failure
	// returns *ExecutionError. ctx's error means only that this Wait
	// stopped and says nothing about the execution's state; check Status. A
	// closed harness (inproc's ErrClosed) or an infrastructure error such as
	// a journal failure means the owner stopped without a terminal event,
	// leaving the execution INTERRUPTED and resumable.
	Wait(ctx context.Context) (Result, error)
}

// Run starts req on h and waits for its result, for callers that need no
// handle on the execution.
func Run(ctx context.Context, h Harness, req Request) (Result, error) {
	exec, err := h.Start(ctx, req)
	if err != nil {
		return Result{}, err
	}
	return exec.Wait(ctx)
}

var executionIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

// ValidExecutionID reports whether id is a legal caller-assigned execution ID
// (^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$, not starting with "c-").
func ValidExecutionID(id string) bool {
	return executionIDPattern.MatchString(id) && !strings.HasPrefix(id, "c-")
}

var childExecutionIDPattern = regexp.MustCompile(`^c-[0-9a-f]{32}$`)

// ChildExecutionID returns the ID a parent assigns the child created by its
// dispatch operation parentOpID ("<codeExecID>#<ordinal>"): "c-" and the
// first 32 hex digits of the operation ID's SHA-256. The operation ID
// already names the parent, so the ID is unique per dispatch across a tree,
// and its fixed length fits the ID limit at any depth.
func ChildExecutionID(parentOpID string) string {
	sum := sha256.Sum256([]byte(parentOpID))
	return "c-" + hex.EncodeToString(sum[:16])
}

// ValidChildExecutionID reports whether id has the form ChildExecutionID
// returns.
func ValidChildExecutionID(id string) bool {
	return childExecutionIDPattern.MatchString(id)
}

// Request describes one agent execution.
type Request struct {
	ExecutionID       string          // caller-assigned, stable
	ParentExecutionID string          // set by a parent harness, with a child ExecutionID; empty for root
	Task              string          // what the agent must accomplish
	Context           json.RawMessage // bounded JSON; P5 adds artifact grants
	Tools             ToolGrant
	Output            OutputDefinition
	Limits            Limits
}

// ToolGrant selects tools from the harness's catalog. It is enforced where
// tools execute (the runtime can only invoke bound tools).
type ToolGrant struct {
	All   bool
	Names []string
}

// OutputDefinition constrains what a successful execution returns.
type OutputDefinition struct {
	Schema            json.RawMessage
	RequiredArtifacts map[string]RequiredArtifact // P5; non-empty → ErrUnsupported until then
}

// RequiredArtifact names an artifact the execution must produce.
type RequiredArtifact struct{ Description, MediaType string }

// Limits bounds an execution's work; zero fields take the harness default.
type Limits struct {
	MaxTurns          int           `json:"maxTurns"`
	MaxCorrections    int           `json:"maxCorrections"`
	MaxModelCalls     int           `json:"maxModelCalls"`
	MaxInputTokens    int64         `json:"maxInputTokens"`
	MaxOutputTokens   int64         `json:"maxOutputTokens"`
	MaxWallTime       time.Duration `json:"maxWallTime"`       // absolute from creation
	MaxScriptDuration time.Duration `json:"maxScriptDuration"` // absolute from script start
}

// Result is the immutable outcome of a successful execution.
type Result struct {
	Output    json.RawMessage
	Artifacts map[string]ArtifactRef // empty until P5
	Metadata  Metadata
}

// ArtifactRef identifies a stored artifact produced by an execution.
type ArtifactRef struct {
	ID, Name, MediaType, Digest string
	Size                        int64
}

// Metadata describes how an execution ran.
type Metadata struct {
	ExecutionID        string    `json:"executionID"`
	ParentExecutionID  string    `json:"parentExecutionID"`
	StartedAt          time.Time `json:"startedAt"`
	CompletedAt        time.Time `json:"completedAt"`
	Turns              int       `json:"turns"`
	Usage              Usage     `json:"usage"`
	ReissuedModelCalls int       `json:"reissuedModelCalls"` // re-sent after a crash; possible duplicates
}

// Usage totals the model work an execution consumed.
type Usage struct {
	ModelCalls   int64 `json:"modelCalls"`
	InputTokens  int64 `json:"inputTokens"`
	OutputTokens int64 `json:"outputTokens"`
}

// State is an execution's lifecycle state.
type State string

// Execution states. Start creates and starts in one step, so there is no
// observable created state.
const (
	StateRunning             State = "RUNNING"
	StateInterrupted         State = "INTERRUPTED" // non-terminal, no live owner
	StateCompleted           State = "COMPLETED"
	StateFailed              State = "FAILED"
	StateCancelled           State = "CANCELLED"
	StateNeedsReconciliation State = "NEEDS_RECONCILIATION" // terminal: a child outcome was lost
)

// Status is a point-in-time view of an execution.
type Status struct {
	ExecutionID  string
	State        State
	Turn         int
	Usage        Usage
	UncertainOps []OpRef // calls whose outcome is unknown
	Err          *ExecutionError
}

// OpRef identifies one operation an execution issued.
type OpRef struct{ ID, Kind, Target, ArgsHash string }
