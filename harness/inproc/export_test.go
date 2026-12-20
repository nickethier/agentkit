package inproc

import "github.com/nickethier/agentkit/harness"

// Test-only aliases for unexported journal wire types used by inproc_test.
type (
	SessionCreated  = sessionCreated
	SessionSettings = sessionSettings
	ModelRequested  = modelRequested
	ModelCommitted  = modelCommitted
	CodeStarted     = codeStarted
	TurnCommitted   = turnCommitted
	CancelRequested = cancelRequested
	Completed       = completed
	Failed          = failed
	Cancelled       = cancelled
	WireBlock       = wireBlock
)

// FromResponse exposes fromResponse to inproc_test.
var FromResponse = fromResponse

// SetTeardownHooks installs test seams on h: ownerStopped runs after an
// execution's owner stops and before it is removed from the running set, and
// cancelDelivered runs after Cancel hands a request to a live owner. Either
// may be nil.
func SetTeardownHooks(h *Harness, ownerStopped, cancelDelivered func(id string)) {
	h.hooks = hooks{ownerStopped: ownerStopped, cancelDelivered: cancelDelivered}
}

// SetChildHarness makes h run children on ch, for child harnesses that
// must refer to h itself.
func SetChildHarness(h *Harness, ch harness.Harness) {
	c := *h.cfg.Children
	c.Harness = ch
	h.cfg.Children = &c
}
