package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/nickethier/agentkit/core"
)

// fakeTool is a deterministic tool that records calls.
type fakeTool struct {
	name, description, schema string
	calls                     *int
}

func (f fakeTool) Name() string        { return f.name }
func (f fakeTool) Description() string { return f.description }
func (f fakeTool) Schema() json.RawMessage {
	return json.RawMessage(f.schema)
}
func (f fakeTool) Execute(_ context.Context, in json.RawMessage) (string, error) {
	if f.calls != nil {
		*f.calls++
	}
	return f.name + ":" + string(in), nil
}

func tool(name, desc string) fakeTool {
	return fakeTool{name: name, description: desc, schema: `{"type":"object"}`}
}

func testGroups() []Group {
	return []Group{
		{Name: "prom", Description: "Query Prom time series.", Tags: []string{"metrics"},
			Tools: []core.Tool{tool("prom_query", "Run an Prom query."), tool("prom_tags", "List tag keys.")}},
		{Name: "batch", Description: "Inspect Batch jobs.", Tags: []string{"containers"},
			Tools: []core.Tool{tool("batch_job", "Get a Batch job."), tool("batch_logs", "Fetch task logs.")}},
		{Name: "slack", Description: "Read Slack.", Tools: []core.Tool{tool("slack_read", "Read a channel.")}},
	}
}

func mustNew(t *testing.T, g []Group) *Catalog {
	t.Helper()
	c, err := New(g)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

func names(ts []core.Tool) []string {
	out := make([]string, len(ts))
	for i, t := range ts {
		out[i] = t.Name()
	}
	return out
}

func TestNewRejectsInvalidRegistrations(t *testing.T) {
	ok := func() []Group { return testGroups() }
	cases := map[string]func() []Group{
		"empty group name":    func() []Group { g := ok(); g[0].Name = ""; return g },
		"empty group desc":    func() []Group { g := ok(); g[0].Description = " "; return g },
		"empty group":         func() []Group { g := ok(); g[2].Tools = nil; return g },
		"nil tool":            func() []Group { g := ok(); g[2].Tools = []core.Tool{nil}; return g },
		"empty tool name":     func() []Group { g := ok(); g[2].Tools = []core.Tool{tool("", "x")}; return g },
		"empty tool desc":     func() []Group { g := ok(); g[2].Tools = []core.Tool{tool("slack_x", "  ")}; return g },
		"duplicate group":     func() []Group { g := ok(); g[2].Name = "prom"; return g },
		"duplicate tool":      func() []Group { g := ok(); g[2].Tools = []core.Tool{tool("prom_query", "dup")}; return g },
		"tool named as group": func() []Group { g := ok(); g[2].Tools = []core.Tool{tool("batch", "clash")}; return g },
		"invalid schema JSON": func() []Group {
			g := ok()
			g[2].Tools = []core.Tool{fakeTool{name: "slack_bad", description: "bad", schema: `{"type":`}}
			return g
		},
	}
	for name, mk := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := New(mk()); err == nil || !strings.HasPrefix(err.Error(), "catalog: ") {
				t.Fatalf("New error = %v, want catalog: error", err)
			}
		})
	}
}

func TestNewAllowsEmptySchema(t *testing.T) {
	g := []Group{{Name: "g", Description: "d", Tools: []core.Tool{fakeTool{name: "t", description: "d"}}}}
	mustNew(t, g)
}

func TestNewCopiesInput(t *testing.T) {
	g := testGroups()
	c := mustNew(t, g)
	g[0].Tools[0] = tool("evil", "replaced")
	g[0].Tags[0] = "mutated"
	if _, ok := c.Lookup("evil"); ok {
		t.Fatal("catalog saw caller mutation of Tools")
	}
	es, err := c.Get([]string{"prom_query"})
	if err != nil {
		t.Fatal(err)
	}
	if es[0].Group != "prom" {
		t.Fatalf("group = %q", es[0].Group)
	}
	if got := c.Filter(func(ti ToolInfo) bool { return len(ti.Tags) > 0 && ti.Tags[0] == "metrics" }).Tools(); len(got) != 2 {
		t.Fatalf("tags mutated through caller slice: %v", names(got))
	}
}

func TestViewsExposeOnlyVisibleTools(t *testing.T) {
	root := mustNew(t, testGroups())
	view := root.Filter(InGroups("prom", "batch"))
	if got, want := strings.Join(names(view.Tools()), ","), "prom_query,prom_tags,batch_job,batch_logs"; got != want {
		t.Fatalf("Tools = %s, want %s", got, want)
	}
	if _, ok := view.Lookup("slack_read"); ok {
		t.Fatal("Lookup returned hidden tool")
	}
	var gs []string
	for _, g := range view.Groups() {
		gs = append(gs, g.Name)
	}
	if strings.Join(gs, ",") != "prom,batch" {
		t.Fatalf("Groups = %v", gs)
	}
	var nf *NotFoundError
	if _, err := view.Get([]string{"slack_read"}); !errors.As(err, &nf) || nf.ID != "slack_read" {
		t.Fatalf("Get hidden tool err = %v", err)
	}
	if _, err := view.Get([]string{"slack"}); !errors.As(err, &nf) {
		t.Fatalf("Get hidden group err = %v", err)
	}
	// Filter of a filter is a subset.
	inner := view.Filter(func(ti ToolInfo) bool { return ti.Name != "batch_logs" && ti.Name != "slack_read" })
	if got := strings.Join(names(inner.Tools()), ","); got != "prom_query,prom_tags,batch_job" {
		t.Fatalf("inner Tools = %s", got)
	}
	widen := view.Filter(func(ToolInfo) bool { return true })
	if len(widen.Tools()) != 4 {
		t.Fatal("filter widened a view")
	}
}

func TestGroupWithAllToolsHiddenDisappears(t *testing.T) {
	root := mustNew(t, testGroups())
	view := root.Filter(func(ti ToolInfo) bool { return ti.Name != "slack_read" })
	for _, g := range view.Groups() {
		if g.Name == "slack" {
			t.Fatal("empty group listed")
		}
	}
	if _, err := view.Get([]string{"slack"}); err == nil {
		t.Fatal("empty group gettable")
	}
}

func TestGroupToolCountReflectsView(t *testing.T) {
	root := mustNew(t, testGroups())
	view := root.Filter(func(ti ToolInfo) bool { return ti.Name != "prom_tags" })
	if g := view.Groups()[0]; g.Name != "prom" || g.ToolCount != 1 {
		t.Fatalf("prom group = %+v", g)
	}
}

func TestGetOrderAndDuplicates(t *testing.T) {
	c := mustNew(t, testGroups())
	es, err := c.Get([]string{"batch_job", "prom", "batch_job"})
	if err != nil {
		t.Fatal(err)
	}
	if len(es) != 2 || es[0].ID != "batch_job" || es[0].Kind != KindTool || es[1].ID != "prom" || es[1].Kind != KindGroup {
		t.Fatalf("Get = %+v", es)
	}
	if string(es[0].Schema) != `{"type":"object"}` || es[0].Group != "batch" {
		t.Fatalf("tool entry = %+v", es[0])
	}
	if len(es[1].Tools) != 2 || es[1].Tools[0].Name != "prom_query" || es[1].Group != "prom" {
		t.Fatalf("group entry = %+v", es[1])
	}
}

func TestRevision(t *testing.T) {
	a := mustNew(t, testGroups())
	b := mustNew(t, testGroups())
	if a.Revision() != b.Revision() || len(a.Revision()) != 64 {
		t.Fatalf("revision not deterministic: %s %s", a.Revision(), b.Revision())
	}
	if a.Filter(InGroups("prom")).Revision() == a.Revision() {
		t.Fatal("view revision equals root revision")
	}
	g := testGroups()
	g[0].Tools[0] = tool("prom_query", "Changed description.")
	if mustNew(t, g).Revision() == a.Revision() {
		t.Fatal("revision ignores description change")
	}
}

func TestZeroValueCatalogIsEmpty(t *testing.T) {
	c := &Catalog{}
	if gs := c.Groups(); len(gs) != 0 {
		t.Errorf("Groups = %v", gs)
	}
	if ts := c.Tools(); len(ts) != 0 {
		t.Errorf("Tools = %v", ts)
	}
	if _, ok := c.Lookup("x"); ok {
		t.Error("Lookup found a tool")
	}
	var nf *NotFoundError
	if _, err := c.Get([]string{"x"}); !errors.As(err, &nf) {
		t.Errorf("Get err = %v", err)
	}
	if es, err := c.Get(nil); err != nil || len(es) != 0 {
		t.Errorf("Get(nil) = %v, %v", es, err)
	}
	if u := c.Unvalidated(); len(u) != 0 {
		t.Errorf("Unvalidated = %v", u)
	}
	empty := mustNew(t, nil)
	if c.Revision() != empty.Revision() {
		t.Errorf("Revision = %q, want empty catalog's %q", c.Revision(), empty.Revision())
	}
	ms, err := c.Search("anything", SearchOptions{})
	if err != nil || ms == nil || len(ms) != 0 {
		t.Errorf("Search = %v, %v; want empty non-nil slice", ms, err)
	}
	if _, err := c.Search("", SearchOptions{}); !errors.Is(err, ErrInvalidQuery) {
		t.Errorf("Search empty query err = %v", err)
	}
	if v := c.Filter(func(ToolInfo) bool { return true }); len(v.Tools()) != 0 {
		t.Errorf("Filter Tools = %v", v.Tools())
	}
}

func TestRevisionCoversGroups(t *testing.T) {
	base := mustNew(t, testGroups()).Revision()
	g := testGroups()
	g[0].Description = "Changed group description."
	if mustNew(t, g).Revision() == base {
		t.Error("revision ignores group description change")
	}
	g = testGroups()
	g[0].Tags = []string{"changed"}
	if mustNew(t, g).Revision() == base {
		t.Error("revision ignores group tag change")
	}
	g = testGroups()
	g[0].Tags = []string{"a", "b"}
	h := testGroups()
	h[0].Tags = []string{"ab"}
	if mustNew(t, g).Revision() == mustNew(t, h).Revision() {
		t.Error("revision conflates tag boundaries")
	}
}
