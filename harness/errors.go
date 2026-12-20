package harness

import "errors"

// ErrorCode classifies why an execution failed, so callers can decide on
// retry or escalation without parsing messages.
type ErrorCode string

// Error codes carried by ExecutionError.
const (
	// CodeInvalidRequest reports an Request the harness refused to run.
	CodeInvalidRequest ErrorCode = "INVALID_AGENT_REQUEST"
	// CodeModelProviderFailed reports a model call that failed unrecoverably.
	CodeModelProviderFailed ErrorCode = "MODEL_PROVIDER_FAILED"
	// CodeOutputValidation reports output that never satisfied the schema.
	CodeOutputValidation ErrorCode = "OUTPUT_VALIDATION_FAILED"
	// CodeBudgetExceeded reports exhaustion of a model-call or token budget.
	CodeBudgetExceeded ErrorCode = "BUDGET_EXCEEDED"
	// CodeContextLimit reports a conversation too large for the model context.
	CodeContextLimit ErrorCode = "CONTEXT_LIMIT"
	// CodeTimeout reports that a wall-time or script-duration limit elapsed.
	CodeTimeout ErrorCode = "EXECUTION_TIMEOUT"
	// CodeCancelled reports an execution stopped by Cancel.
	CodeCancelled ErrorCode = "EXECUTION_CANCELLED"
	// CodeReplayDiverged reports that recovery found history inconsistent
	// with re-execution.
	CodeReplayDiverged ErrorCode = "REPLAY_DIVERGED"
	// CodeTurnsExceeded reports that Limits.MaxTurns was reached.
	CodeTurnsExceeded ErrorCode = "TURNS_EXCEEDED"
	// CodeCorrectionsExceeded reports that Limits.MaxCorrections was reached.
	CodeCorrectionsExceeded ErrorCode = "CORRECTIONS_EXCEEDED"
	// CodeChildrenPending reports completion attempted while child
	// executions are still running.
	CodeChildrenPending ErrorCode = "CHILDREN_PENDING"
	// CodeNeedsReconciliation reports an execution whose child outcomes were
	// lost and need operator reconciliation.
	CodeNeedsReconciliation ErrorCode = "NEEDS_RECONCILIATION"
	// CodeInternal reports a host fault that fails the same way on every
	// attempt, such as journaled script limits the runtime rejects, so
	// resuming cannot help.
	CodeInternal ErrorCode = "INTERNAL_ERROR"
)

// ExecutionError is the failure returned by Execution.Wait. Message is
// sanitized so it is safe to surface to the caller.
type ExecutionError struct {
	ExecutionID string
	Code        ErrorCode
	Message     string
	Retryable   bool
}

// Error renders the failure as "<code>: <message>".
func (e *ExecutionError) Error() string {
	return string(e.Code) + ": " + e.Message
}

var (
	// ErrNotFound reports an execution ID the harness has never created.
	ErrNotFound = errors.New("harness: execution not found")
	// ErrExecutionConflict reports a Start whose request differs from the
	// existing execution with the same ID.
	ErrExecutionConflict = errors.New("harness: execution conflict")
	// ErrUnsupported reports a request feature the harness does not implement.
	ErrUnsupported = errors.New("harness: unsupported")
)
