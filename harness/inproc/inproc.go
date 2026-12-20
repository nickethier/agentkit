// Package inproc is the in-process agent harness. Each execution's state is a
// fold over its session journal stream: every state change is an append, and
// Resume rebuilds state only by folding the stream, so an execution survives
// a process restart wherever the journal does.
package inproc

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/nickethier/agentkit/budget"
	"github.com/nickethier/agentkit/catalog"
	"github.com/nickethier/agentkit/codemode"
	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/harness"
	"github.com/nickethier/agentkit/internal/codeexec"
	"github.com/nickethier/agentkit/journal"
	"github.com/nickethier/agentkit/state"
)

// Config wires a Harness to its model, journal and host limits.
type Config struct {
	// Completer serves model calls. It must honour ctx cancellation and
	// CompleteParams.MaxRetries, and bound its own response accumulation to
	// Session.MaxResponseBytes: the harness checks the size of the response
	// it receives, but cannot bound what the provider buffers before
	// returning it.
	Completer       core.Completer
	Model           string
	ReasoningEffort string
	// Decider is optional and exposed to scripts as classify().
	Decider core.Decider
	// Catalog is the tool catalog requests grant Filter views of.
	Catalog *catalog.Catalog
	Journal journal.Journal
	// Budget is the ledger every execution and child shares; nil gives the
	// harness one internal tree with no token or call limits and the
	// default child limits (depth 2, 4 active per parent, 8 active and 24
	// total per root). Request limits (MaxModelCalls, MaxInputTokens,
	// MaxOutputTokens) are enforced per execution in addition to the tree's
	// limits. The harness reserves each call's output cap itself, so the
	// tree's OutputAllowance must be 0.
	Budget     *budget.Tree
	Accounting budget.Accounting
	// Ceilings are host maxima; request limits are clamped to them field by
	// field, and a zero ceiling leaves that field unbounded.
	Ceilings harness.Limits
	Runtime  codemode.RuntimeLimits
	Session  SessionLimits
	// MaxResponseTokens is the output-token cap sent with each model call
	// (default 8192), lowered to the execution's remaining MaxOutputTokens
	// allowance when that limit is set.
	MaxResponseTokens int
	// CancelGrace bounds how long started calls may run after Cancel
	// (default 5s).
	CancelGrace time.Duration
	// Clock stamps journal events and measures deadlines (default time.Now).
	Clock func() time.Time
	// Seed supplies per-script PRNG seeds (default crypto/rand).
	Seed func() [16]byte
	// Children enables agents.*: executions may spawn child executions.
	// nil leaves agents.* out of every script.
	Children *ChildConfig
	// State opens each execution's state scope, named by its execution ID.
	// nil: scripts get no store/load or blob.
	State state.Provider
}

// SessionLimits bounds model responses, feedback and the assembled request.
// Zero fields take the defaults shown.
// The effective values are journaled in agent.created, so an execution is
// classified under the limits it started with.
type SessionLimits struct {
	MaxResponseBytes     int `json:"maxResponseBytes"`     // 1 << 20
	MaxSourceBytes       int `json:"maxSourceBytes"`       // 256 << 10
	MaxToolIDBytes       int `json:"maxToolIDBytes"`       // 256
	MaxFeedbackBytes     int `json:"maxFeedbackBytes"`     // 64 << 10 (journaled feedback per turn)
	MaxObservationBytes  int `json:"maxObservationBytes"`  // 32 << 10 (observation text before it becomes a correction)
	MaxConversationBytes int `json:"maxConversationBytes"` // 4 << 20 (JSON-encoded CompleteParams)
}

// defaultMaxResponseTokens is the per-call output cap when
// Config.MaxResponseTokens is unset.
const defaultMaxResponseTokens = 8192

// withDefaults fills unset fields.
func (s sessionSettings) withDefaults() sessionSettings {
	s.SessionLimits = s.SessionLimits.withDefaults()
	if s.MaxResponseTokens <= 0 {
		s.MaxResponseTokens = defaultMaxResponseTokens
	}
	return s
}

func (s SessionLimits) withDefaults() SessionLimits {
	def := func(v *int, d int) {
		if *v <= 0 {
			*v = d
		}
	}
	def(&s.MaxResponseBytes, 1<<20)
	def(&s.MaxSourceBytes, 256<<10)
	def(&s.MaxToolIDBytes, 256)
	def(&s.MaxFeedbackBytes, 64<<10)
	def(&s.MaxObservationBytes, 32<<10)
	def(&s.MaxConversationBytes, 4<<20)
	return s
}

// ErrClosed reports that the harness was closed: Start and Resume refuse new
// work, and Wait on an execution that had not finished returns it. Such
// executions stay INTERRUPTED in the journal and can be resumed.
var ErrClosed = errors.New("inproc: harness closed")

// requestValueLimits bounds the canonical encoding of an Request.
var requestValueLimits = codeexec.DefaultValueLimits

// Harness runs agent executions in this process. It implements
// harness.Harness.
type Harness struct {
	cfg     Config
	base    context.Context
	stop    context.CancelFunc
	wg      sync.WaitGroup
	mu      sync.Mutex
	closed  bool
	running map[string]*execution
	hooks   hooks
	// tree is the budget ledger every execution shares: Config.Budget, or
	// an internal tree with no token limits and default child limits.
	tree *budget.Tree
	// restoreMu serializes tree rebuilds; restored holds the roots whose
	// trees were rebuilt from the journal in this process. Rebuilds read
	// the journal without holding mu.
	restoreMu sync.Mutex
	restored  map[string]bool
	// watched holds the children a watcher goroutine is waiting on.
	watchMu sync.Mutex
	watched map[string]bool
}

// hooks are test seams around owner teardown and cancel delivery; both are
// nil outside tests.
type hooks struct {
	// ownerStopped runs after an owner stops, before it leaves running.
	ownerStopped func(id string)
	// cancelDelivered runs after Cancel hands a request to a live owner.
	cancelDelivered func(id string)
}

var _ harness.Harness = (*Harness)(nil)

// New validates cfg, fills defaults and returns a Harness. Accounting must
// estimate a minimal completion (and a minimal decision when Decider is
// set) without error or a negative estimate.
func New(cfg Config) (*Harness, error) {
	switch {
	case cfg.Completer == nil:
		return nil, errors.New("inproc: Completer is required")
	case cfg.Journal == nil:
		return nil, errors.New("inproc: Journal is required")
	case cfg.Accounting == nil:
		return nil, errors.New("inproc: Accounting is required")
	case cfg.Model == "":
		return nil, errors.New("inproc: Model is required")
	}
	if err := usableAccounting(cfg); err != nil {
		return nil, err
	}
	if cfg.Budget != nil && cfg.Budget.Limits().OutputAllowance != 0 {
		return nil, errors.New("inproc: inproc reserves model output itself; budget.Limits.OutputAllowance must be 0")
	}
	if err := validLimits(cfg.Ceilings); err != nil {
		return nil, fmt.Errorf("inproc: Ceilings: %w", err)
	}
	if err := codeexec.ValidateRuntimeLimits(toCodeexecLimits(cfg.Runtime)); err != nil {
		return nil, fmt.Errorf("inproc: Runtime: %w", err)
	}
	if cfg.CancelGrace <= 0 {
		cfg.CancelGrace = 5 * time.Second
	}
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	if cfg.Seed == nil {
		cfg.Seed = randomSeed
	}
	cfg.Session = cfg.Session.withDefaults()
	if cfg.MaxResponseTokens < 0 {
		return nil, errors.New("inproc: MaxResponseTokens must not be negative")
	}
	if cfg.MaxResponseTokens == 0 {
		cfg.MaxResponseTokens = defaultMaxResponseTokens
	}
	tree := cfg.Budget
	if tree == nil {
		tree = budget.NewTree(defaultChildLimits)
	}
	base, stop := context.WithCancel(context.Background())
	return &Harness{cfg: cfg, base: base, stop: stop, running: make(map[string]*execution), tree: tree, restored: map[string]bool{}, watched: map[string]bool{}}, nil
}

// usableAccounting refuses Accounting that cannot estimate a minimal
// completion, or a minimal decision when classify is enabled: such a
// configuration would fail every execution as BUDGET_EXCEEDED.
func usableAccounting(cfg Config) error {
	probe := core.CompleteParams{
		Model:     cfg.Model,
		Messages:  []core.Message{{Role: core.RoleUser, Content: []core.ContentBlock{&core.TextBlock{Text: "probe"}}}},
		MaxTokens: 1,
	}
	if n, err := cfg.Accounting.EstimateCompletion(probe); err != nil || n < 0 {
		return errors.New("inproc: Accounting cannot estimate a minimal completion (a conservative adapter needs a positive FixedOverhead)")
	}
	if cfg.Decider == nil {
		return nil
	}
	decision := core.DecisionInput{State: "probe", Questions: map[string]core.DecisionQuestion{"probe": &core.NoulQuestion{Instructions: "probe"}}}
	if n, err := cfg.Accounting.EstimateDecision(decision); err != nil || n < 0 {
		return errors.New("inproc: Accounting cannot estimate a minimal decision")
	}
	return nil
}

func randomSeed() [16]byte {
	var s [16]byte
	_, _ = rand.Read(s[:])
	return s
}

// Start creates or reattaches the execution named by req.ExecutionID. An
// equivalent request (equal request hash) returns the same execution; a
// differing one fails with harness.ErrExecutionConflict. Only a request that
// creates an execution must be admissible on this host (granted tools in
// the catalog, a supported output schema), so an accepted request can be
// reattached after the host's tools change.
func (h *Harness) Start(ctx context.Context, req harness.Request) (harness.Execution, error) {
	if err := validRequest(req); err != nil {
		return nil, err
	}
	canonical, hash, err := requestIdentity(ctx, req)
	if err != nil {
		return nil, invalidRequest(req.ExecutionID, "request is not encodable JSON")
	}
	return h.attach(ctx, req.ExecutionID, &startRequest{req: req, canonical: canonical, hash: hash})
}

// Resume reattaches an existing execution, running it from its journaled
// state if it is not terminal. harness.ErrNotFound if it was never created.
func (h *Harness) Resume(ctx context.Context, executionID string) (harness.Execution, error) {
	if !validID(executionID) {
		return nil, harness.ErrNotFound
	}
	return h.attach(ctx, executionID, nil)
}

// Cancel stops the execution, recording reason. It returns nil only once
// agent.cancel_requested is durable or the execution is terminal. An
// execution running in this process is cancelled by its session owner,
// which journals the request, lets started calls run until the recorded
// grace deadline and reports those still unsettled; Wait reports the
// outcome. If the owner stops before journaling the request (Close, or a
// failed append), or the execution has no live owner, Cancel records the
// cancellation directly in the journal. Cancelling a terminal execution is
// a no-op.
func (h *Harness) Cancel(ctx context.Context, executionID, reason string) error {
	if !validID(executionID) {
		return harness.ErrNotFound
	}
	for {
		h.mu.Lock()
		e := h.running[executionID]
		if e == nil {
			err := h.cancelStored(ctx, executionID, reason)
			h.mu.Unlock()
			return err
		}
		e.requestCancel(reason)
		h.mu.Unlock()
		if h.hooks.cancelDelivered != nil {
			h.hooks.cancelDelivered(executionID)
		}
		select {
		case <-e.cancelAcked:
			return nil
		case <-e.done:
			// The owner stopped without journaling the request; it has
			// left running, so the next pass sees the journal or a new
			// owner.
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// cancelStored cancels an execution with no live owner directly in the
// journal: it appends cancel_requested with CAS unless one is recorded,
// cancels the children of a script a crash left running, then closes that
// script's code stream and appends agent.cancelled. The caller holds h.mu;
// it is released while children are cancelled, because they may run on
// this harness, and cancelStored returns with it held. If an owner started
// meanwhile, it sees the recorded request and finishes the cancel.
func (h *Harness) cancelStored(ctx context.Context, executionID, reason string) error {
	f, err := h.load(ctx, executionID)
	if err != nil {
		return err
	}
	if f.head == 0 {
		return harness.ErrNotFound
	}
	if f.terminal != nil {
		return nil
	}
	if f.cancel == nil {
		requested := cancelRequested{Reason: reason, GraceDeadline: h.cfg.Clock().Add(h.cfg.CancelGrace)}
		if err := appendEvent(ctx, &h.cfg, executionID, f, "", kindCancelRequested, requested); err != nil {
			return err
		}
	}
	var lost []harness.OpRef
	if f.phase == phaseCode {
		h.mu.Unlock()
		var err error
		lost, err = reapChildren(ctx, h, f.code.CodeExecutionID, reapParentCanceled)
		h.mu.Lock()
		if err != nil {
			return err
		}
		if h.running[executionID] != nil {
			return nil
		}
		if f, err = h.load(ctx, executionID); err != nil {
			return err
		}
		if f.terminal != nil {
			return nil
		}
	}
	// No script runs without an owner: a script a crash interrupted is
	// finished from its code stream, without running it.
	uncertain, err := closeCodeStream(ctx, &h.cfg, f)
	if err != nil {
		return err
	}
	// A cancel always ends CANCELLED; a lost child's outcome is unknown.
	uncertain = append(uncertain, lost...)
	// The cancel makes the execution terminal, so its usage must be in the
	// tree before then; nothing else will restore it.
	if _, err := restoreLedger(ctx, &h.cfg, h.treeFor(), executionID, f); err != nil {
		return err
	}
	return appendEvent(ctx, &h.cfg, executionID, f, "", kindCancelled, cancelled{Reason: f.cancel.Reason, UncertainOps: uncertain})
}

// Status reports the execution's state: the live view if it runs in this
// process, otherwise the state folded from its journal.
func (h *Harness) Status(ctx context.Context, executionID string) (harness.Status, error) {
	if !validID(executionID) {
		return harness.Status{}, harness.ErrNotFound
	}
	h.mu.Lock()
	e := h.running[executionID]
	h.mu.Unlock()
	if e != nil {
		return e.status(), nil
	}
	f, err := h.load(ctx, executionID)
	if err != nil {
		return harness.Status{}, err
	}
	if f.head == 0 {
		return harness.Status{}, harness.ErrNotFound
	}
	st := f.status(executionID)
	if f.terminal == nil {
		st.State = harness.StateInterrupted
	}
	return st, nil
}

// Close stops running executions without terminating them; they stay
// INTERRUPTED in the journal and can be resumed. It waits for their owners
// to exit.
func (h *Harness) Close() error {
	h.mu.Lock()
	h.closed = true
	h.mu.Unlock()
	h.stop()
	h.wg.Wait()
	return nil
}

type startRequest struct {
	req       harness.Request
	canonical json.RawMessage
	hash      string
}

// attach is the shared Start/Resume path. It holds h.mu throughout, so
// concurrent attaches of one ID cannot both start an owner.
func (h *Harness) attach(ctx context.Context, id string, start *startRequest) (harness.Execution, error) {
	// The tree is rebuilt before an owner can exist, outside mu: it reads
	// the whole subtree and may ask a foreign child harness, which can call
	// back into this one.
	if err := h.restoreTree(ctx, id); err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, ErrClosed
	}
	if e := h.running[id]; e != nil {
		if start != nil && start.hash != e.requestHash {
			return nil, harness.ErrExecutionConflict
		}
		return e, nil
	}
	f, err := h.load(ctx, id)
	if err != nil {
		return nil, err
	}
	if f.head == 0 {
		if start == nil {
			return nil, harness.ErrNotFound
		}
		if err := h.admissible(ctx, start.req); err != nil {
			return nil, err
		}
		if f, err = h.create(ctx, id, start); err != nil {
			return nil, err
		}
	}
	if start != nil && start.hash != f.created.RequestHash {
		return nil, harness.ErrExecutionConflict
	}
	e := newExecution(id, f.created.RequestHash, f.status(id))
	if f.terminal != nil {
		// A terminal execution's usage still counts against a shared tree,
		// which may be fresh after a restart.
		if _, err := restoreLedger(ctx, &h.cfg, h.treeFor(), id, f); err != nil {
			return nil, err
		}
		result, outcome := f.outcome(id)
		e.finish(result, outcome)
		return e, nil
	}
	s := &session{cfg: &h.cfg, h: h, id: id, fold: f, exec: e, tree: h.treeFor()}
	h.running[id] = e
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		result, outcome := s.run(h.base)
		if h.hooks.ownerStopped != nil {
			h.hooks.ownerStopped(id)
		}
		h.mu.Lock()
		if h.running[id] == e {
			delete(h.running, id)
		}
		h.mu.Unlock()
		e.finish(result, outcome)
	}()
	return e, nil
}

// restoreTree rebuilds, once per process, the budget tree of the root
// execution id belongs to: every descendant's child registration (active
// unless terminal) and model usage, from the journal. A resumed parent
// then admits children against the counts the uncrashed tree had, and a
// resumed child knows its depth. It runs before attach takes h.mu, and an
// execution of a tree not yet rebuilt in this process has never been
// attached here, so none of its executions is running; restoreDescendants
// still skips any that is, keeping live usage. A root with no stream yet
// starts a new, empty tree.
func (h *Harness) restoreTree(ctx context.Context, id string) error {
	h.restoreMu.Lock()
	defer h.restoreMu.Unlock()
	root := h.tree.Root(id)
	if h.restored[root] {
		return nil
	}
	f, err := h.load(ctx, id)
	if err != nil {
		return err
	}
	if f.head == 0 && root == id {
		// Nothing stored under id: nothing to rebuild yet.
		return nil
	}
	if root == id {
		// Possibly an unregistered child: find its root through the journal.
		for parent := f.request.ParentExecutionID; parent != ""; {
			pf, err := h.load(ctx, parent)
			if err != nil {
				return err
			}
			if pf.head == 0 {
				break
			}
			root, parent = parent, pf.request.ParentExecutionID
		}
	}
	if h.restored[root] {
		return nil
	}
	if err := h.restoreDescendants(ctx, root); err != nil {
		return err
	}
	h.restored[root] = true
	return nil
}

// isRunning reports whether id has an owner in this process.
func (h *Harness) isRunning(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.running[id] != nil
}

// restoreDescendants registers every child the code streams of execution
// id created, with its usage, and recurses into it.
func (h *Harness) restoreDescendants(ctx context.Context, id string) error {
	f, err := h.load(ctx, id)
	if err != nil || f.head == 0 {
		return err
	}
	if !h.isRunning(id) {
		if _, err := restoreLedger(ctx, &h.cfg, h.tree, id, f); err != nil {
			return err
		}
	}
	for _, codeID := range f.codeIDs {
		c, err := readCodeStream(ctx, &h.cfg, codeID)
		if err != nil {
			return err
		}
		for _, n := range c.spawns {
			child := harness.ChildExecutionID(fmt.Sprintf("%s#%d", codeID, n))
			cf, err := h.load(ctx, child)
			if err != nil {
				return err
			}
			if cf.head == 0 {
				// Not in this journal: a child whose spawn delivered its ID
				// runs on a foreign child harness, which holds its record.
				// An undelivered spawn's child, if any, is registered when
				// the retried spawn reattaches it.
				if c.spawned[n] {
					if err := h.restoreForeignChild(ctx, id, child); err != nil {
						return err
					}
				}
				continue
			}
			if !h.isRunning(child) {
				h.tree.RestoreChild(id, child, cf.terminal == nil)
			}
			if err := h.restoreDescendants(ctx, child); err != nil {
				return err
			}
		}
	}
	return nil
}

// restoreForeignChild registers a child run by a foreign child harness,
// active unless terminal. Its usage and descendants are that harness's.
// With this harness as the child harness, the child was lost; reaping
// reports that.
func (h *Harness) restoreForeignChild(ctx context.Context, parent, child string) error {
	ch := childHarnessOf(h)
	if ch == harness.Harness(h) || h.isRunning(child) {
		return nil
	}
	st, err := ch.Status(ctx, child)
	switch {
	case errors.Is(err, harness.ErrNotFound):
		return nil
	case err != nil:
		return err
	}
	h.tree.RestoreChild(parent, child, st.State == harness.StateRunning || st.State == harness.StateInterrupted)
	return nil
}

// create appends agent.created at expected=0 and returns the folded stream.
// If another writer created the stream first, it returns that stream.
func (h *Harness) create(ctx context.Context, id string, start *startRequest) (*fold, error) {
	payload, err := json.Marshal(sessionCreated{
		Request:        start.canonical,
		RequestHash:    start.hash,
		Limits:         clampLimits(start.req.Limits, h.cfg.Ceilings),
		Session:        sessionSettings{SessionLimits: h.cfg.Session, MaxResponseTokens: h.cfg.MaxResponseTokens},
		Model:          h.cfg.Model,
		PromptVersion:  promptVersion,
		HostAPIVersion: codeexec.HostAPIVersion,
	})
	if err != nil {
		return nil, err
	}
	ev := journal.Event{Kind: kindCreated, At: h.cfg.Clock(), Payload: payload}
	if _, err := h.cfg.Journal.Append(ctx, sessionStream(id), 0, []journal.Event{ev}); err != nil && !errors.Is(err, journal.ErrConflict) {
		return nil, err
	}
	return h.load(ctx, id)
}

// load folds the execution's whole session stream.
func (h *Harness) load(ctx context.Context, id string) (*fold, error) {
	records, err := h.cfg.Journal.Range(ctx, sessionStream(id), 0, 0)
	if err != nil {
		return nil, err
	}
	f := &fold{}
	for _, r := range records {
		if err := f.apply(r); err != nil {
			return nil, err
		}
	}
	return f, nil
}

// treeFor returns the budget tree every execution shares. A tree bounds
// only the shared quota: each execution's own limits are enforced by its
// session from its journal (see limitUsage), so a shared tree with room to
// spare never lifts them. Without Config.Budget the tree has no token or
// call limits, so each root is bounded only by its own limits, and it
// enforces the default child limits.
func (h *Harness) treeFor() *budget.Tree { return h.tree }

func sessionStream(id string) string { return id + "/session" }

func invalidRequest(id, msg string) error {
	return &harness.ExecutionError{ExecutionID: id, Code: harness.CodeInvalidRequest, Message: msg}
}

// admissible reports whether this host can run a new execution of req:
// its granted tools are in the catalog and its output schema compiles.
func (h *Harness) admissible(ctx context.Context, req harness.Request) error {
	if err := h.validGrant(req.Tools); err != nil {
		return invalidRequest(req.ExecutionID, err.Error())
	}
	if _, err := compileOutputSchema(ctx, req.Output.Schema); err != nil {
		return invalidRequest(req.ExecutionID, "output schema is invalid or unsupported")
	}
	return nil
}

// validGrant rejects a grant naming tools the catalog does not hold.
func (h *Harness) validGrant(g harness.ToolGrant) error {
	for _, name := range g.Names {
		if h.cfg.Catalog == nil {
			return errors.New("tools granted without a catalog")
		}
		if _, ok := h.cfg.Catalog.Lookup(name); !ok {
			return fmt.Errorf("granted tool %q is not in the catalog", name)
		}
	}
	return nil
}

// validID reports whether id names a root or a child execution.
func validID(id string) bool {
	return harness.ValidExecutionID(id) || harness.ValidChildExecutionID(id)
}

func validRequest(req harness.Request) error {
	switch {
	case req.ParentExecutionID == "" && !harness.ValidExecutionID(req.ExecutionID):
		return invalidRequest(req.ExecutionID, "invalid execution ID")
	case req.ParentExecutionID != "" && !harness.ValidChildExecutionID(req.ExecutionID):
		return invalidRequest(req.ExecutionID, "a child execution needs a child execution ID")
	case req.ParentExecutionID != "" && !validID(req.ParentExecutionID):
		return invalidRequest(req.ExecutionID, "invalid parent execution ID")
	}
	if len(req.Output.RequiredArtifacts) > 0 {
		return fmt.Errorf("%w: required artifacts", harness.ErrUnsupported)
	}
	if req.Task == "" {
		return invalidRequest(req.ExecutionID, "task is required")
	}
	if len(req.Context) > 0 && !json.Valid(req.Context) {
		return invalidRequest(req.ExecutionID, "context is not valid JSON")
	}
	if err := validLimits(req.Limits); err != nil {
		return invalidRequest(req.ExecutionID, err.Error())
	}
	return nil
}

func validLimits(l harness.Limits) error {
	if l.MaxTurns < 0 || l.MaxCorrections < 0 || l.MaxModelCalls < 0 || l.MaxInputTokens < 0 ||
		l.MaxOutputTokens < 0 || l.MaxWallTime < 0 || l.MaxScriptDuration < 0 {
		return errors.New("limits must not be negative")
	}
	return nil
}

// requestIdentity returns the canonical JSON of req and its hash.
func requestIdentity(ctx context.Context, req harness.Request) (json.RawMessage, string, error) {
	data, err := json.Marshal(req)
	if err != nil {
		return nil, "", err
	}
	canonical, err := codeexec.CanonicalJSON(ctx, data, requestValueLimits)
	if err != nil {
		return nil, "", err
	}
	hash, err := codeexec.ArgsHash(ctx, canonical, requestValueLimits)
	if err != nil {
		return nil, "", err
	}
	return canonical, hash, nil
}

// clampLimits bounds each request field by its ceiling: a zero request field
// takes the ceiling, and a zero ceiling leaves the field as requested.
func clampLimits(req, ceil harness.Limits) harness.Limits {
	return harness.Limits{
		MaxTurns:          clamp(req.MaxTurns, ceil.MaxTurns),
		MaxCorrections:    clamp(req.MaxCorrections, ceil.MaxCorrections),
		MaxModelCalls:     clamp(req.MaxModelCalls, ceil.MaxModelCalls),
		MaxInputTokens:    clamp(req.MaxInputTokens, ceil.MaxInputTokens),
		MaxOutputTokens:   clamp(req.MaxOutputTokens, ceil.MaxOutputTokens),
		MaxWallTime:       clamp(req.MaxWallTime, ceil.MaxWallTime),
		MaxScriptDuration: clamp(req.MaxScriptDuration, ceil.MaxScriptDuration),
	}
}

func clamp[T int | int64 | time.Duration](req, ceil T) T {
	if ceil == 0 {
		return req
	}
	if req == 0 || req > ceil {
		return ceil
	}
	return req
}

// execution is the handle returned by Start and Resume.
type execution struct {
	id          string
	requestHash string
	done        chan struct{}
	// cancelled is closed by the first Cancel; the session owner acts on it.
	cancelled chan struct{}
	// cancelAcked is closed by the owner once it has journaled
	// cancel_requested.
	cancelAcked chan struct{}
	ackOnce     sync.Once

	mu           sync.Mutex
	live         harness.Status
	result       harness.Result
	err          error
	cancelReason string
}

func newExecution(id, hash string, st harness.Status) *execution {
	st.State = harness.StateRunning
	return &execution{id: id, requestHash: hash, done: make(chan struct{}), cancelled: make(chan struct{}), cancelAcked: make(chan struct{}), live: st}
}

// requestCancel signals the session owner; later requests keep the first
// reason.
func (e *execution) requestCancel(reason string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	select {
	case <-e.cancelled:
	default:
		e.cancelReason = reason
		close(e.cancelled)
	}
}

// ackCancel tells waiting Cancel calls that cancel_requested is durable and
// has reached the running model call or script.
func (e *execution) ackCancel() {
	e.ackOnce.Do(func() { close(e.cancelAcked) })
}

// cancelRequest reports whether Cancel was called, and its reason.
func (e *execution) cancelRequest() (string, bool) {
	select {
	case <-e.cancelled:
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.cancelReason, true
	default:
		return "", false
	}
}

// ID returns the execution's caller-assigned ID.
func (e *execution) ID() string { return e.id }

// Wait blocks until the execution ends or ctx ends. It returns ErrClosed if
// the harness closed first. A finished execution's outcome wins over an
// ended ctx, and each call returns its own copy of the outcome, so a caller
// changing it cannot change what other callers see.
func (e *execution) Wait(ctx context.Context) (harness.Result, error) {
	select {
	case <-e.done:
		return e.outcome()
	default:
	}
	select {
	case <-e.done:
		return e.outcome()
	case <-ctx.Done():
		select {
		case <-e.done:
			return e.outcome()
		default:
			return harness.Result{}, ctx.Err()
		}
	}
}

// outcome returns a detached copy of the stored outcome.
func (e *execution) outcome() (harness.Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return detachResult(e.result), detachError(e.err)
}

// detachResult copies every member of r that shares storage.
func detachResult(r harness.Result) harness.Result {
	if r.Output != nil {
		r.Output = slices.Clone(r.Output)
	}
	r.Artifacts = maps.Clone(r.Artifacts)
	return r
}

// detachError copies a structured execution error; other errors are
// immutable values.
func detachError(err error) error {
	var ae *harness.ExecutionError
	if errors.As(err, &ae) && err == error(ae) {
		c := *ae
		return &c
	}
	return err
}

func (e *execution) status() harness.Status {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := e.live
	st.UncertainOps = slices.Clone(st.UncertainOps)
	if st.Err != nil {
		c := *st.Err
		st.Err = &c
	}
	return st
}

func (e *execution) setStatus(st harness.Status) {
	e.mu.Lock()
	defer e.mu.Unlock()
	st.State = harness.StateRunning
	e.live = st
}

func (e *execution) finish(result harness.Result, err error) {
	e.mu.Lock()
	e.result, e.err = result, err
	e.mu.Unlock()
	close(e.done)
}

func toCodeexecLimits(l codemode.RuntimeLimits) codeexec.RuntimeLimits {
	return codeexec.RuntimeLimits{
		MemoryLimit:      l.MemoryLimit,
		MaxStackSize:     l.MaxStackSize,
		MaxOutputBytes:   l.MaxOutputBytes,
		MaxOpResultBytes: l.MaxOpResultBytes,
		MaxConcurrent:    l.MaxConcurrent,
		MaxPending:       l.MaxPending,
		Value: codeexec.ValueLimits{
			Bytes:      l.Value.Bytes,
			Depth:      l.Value.Depth,
			Nodes:      l.Value.Nodes,
			Properties: l.Value.Properties,
			Items:      l.Value.Items,
			Work:       l.Value.Work,
		},
		Classification: codeexec.ClassificationLimits{
			MaxActive:      l.Classification.MaxActive,
			MaxCalls:       l.Classification.MaxCalls,
			MaxQuestions:   l.Classification.MaxQuestions,
			MaxInputBytes:  l.Classification.MaxInputBytes,
			MaxResultBytes: l.Classification.MaxResultBytes,
		},
		State: codeexec.StateLimits{
			KVKeyBytes:     l.State.KVKeyBytes,
			KVValueBytes:   l.State.KVValueBytes,
			KVTotalBytes:   l.State.KVTotalBytes,
			KVKeys:         l.State.KVKeys,
			BlobWriteBytes: l.State.BlobWriteBytes,
			BlobReadBytes:  l.State.BlobReadBytes,
		},
	}
}
