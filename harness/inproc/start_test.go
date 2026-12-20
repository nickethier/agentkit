package inproc_test

import (
	"context"
	"errors"
	"testing"

	"github.com/nickethier/agentkit/harness"
)

// grantedRequest runs a request granting the search tool by name to
// completion on a harness with a catalog holding it.
func grantedRequest(t *testing.T, id string) (*fixture, harness.Request) {
	t.Helper()
	f := newFixture(newCompleter(script("call_1", `agent.complete(1)`)))
	f.cfg.Catalog = newCatalog(t, searchTool())
	req := request(id, harness.Limits{MaxTurns: 3})
	req.Tools = harness.ToolGrant{Names: []string{"search"}}
	if _, err := runToEnd(t, f, req); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	return f, req
}

// Repeating an accepted Start reattaches its execution without the current
// host still offering the granted tools.
func TestStartReattachesAfterCatalogRemoval(t *testing.T) {
	f, req := grantedRequest(t, "start-after-catalog-removal")
	f.cfg.Catalog = nil
	e, err := f.harness(t).Start(context.Background(), req)
	if err != nil {
		t.Fatalf("repeated Start without the catalog: %v", err)
	}
	r, err := wait(t, e)
	if err != nil || string(r.Output) != "1" {
		t.Fatalf("Wait = %s, %v; want the stored result 1", r.Output, err)
	}
	if n := len(f.events(t, req.ExecutionID, kindCreated)); n != 1 {
		t.Fatalf("agent.created events = %d, want 1", n)
	}
}

// A differing request for an existing ID conflicts, even when the new
// request would not be admissible on this host.
func TestStartConflictBeforeAdmission(t *testing.T) {
	f, req := grantedRequest(t, "start-conflict-before-admission")
	other := req
	other.Tools = harness.ToolGrant{Names: []string{"no-such-tool"}}
	if _, err := f.harness(t).Start(context.Background(), other); !errors.Is(err, harness.ErrExecutionConflict) {
		t.Fatalf("Start with a differing, inadmissible request = %v, want ErrExecutionConflict", err)
	}
}
