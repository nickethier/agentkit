package catalog

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/nickethier/agentkit/core"
)

var update = flag.Bool("update", false, "rewrite golden files")

func searchGroups() []Group {
	return []Group{
		{Name: "prom", Description: "Query Prom time series and metric metadata.", Tags: []string{"metrics", "observability"},
			Tools: []core.Tool{
				tool("prom_query", "Run an PromQL query and return time series."),
				tool("prom_listTagKeys", "List tag keys for a metric name."),
				tool("prom_list_metrics", "List metric names matching a prefix."),
			}},
		{Name: "batch", Description: "Inspect Batch jobs, tasks, and container logs.", Tags: []string{"containers", "compute"},
			Tools: []core.Tool{
				tool("batch_get_job", "Get a Batch job by ID."),
				tool("batch_task_logs", "Fetch stdout and stderr logs for a Batch task."),
				tool("batch_list_tasks", "List tasks for a job."),
			}},
		{Name: "k8s", Description: "Read Kubernetes resources and pod logs.", Tags: []string{"kubernetes", "containers"},
			Tools: []core.Tool{
				tool("k8s_get", "Get a Kubernetes resource by kind and name."),
				tool("k8s_pod_logs", "Fetch logs for a pod container."),
				tool("k8s_events", "List events for a namespace."),
			}},
		{Name: "slack", Description: "Read Slack channels and threads.", Tags: []string{"chat"},
			Tools: []core.Tool{
				tool("slack_read_thread", "Read messages in a Slack thread."),
				tool("slack_search", "Search Slack messages."),
			}},
	}
}

var goldenQueries = []string{
	"fetch logs for a pod",
	"container logs",
	"metric tag keys",
	"listTagKeys",
	"time series query",
	"batch job",
	"search messages",
	"kubernetes events namespace",
	"metrics",
	"nonexistent thing",
}

func formatMatches(ms []Match) string {
	var b strings.Builder
	for _, m := range ms {
		fmt.Fprintf(&b, "  %-5s %-20s %.4f\n", m.Kind, m.ID, m.Score)
	}
	return b.String()
}

func TestSearchRankingGolden(t *testing.T) {
	c := mustNew(t, searchGroups())
	var b strings.Builder
	for _, q := range goldenQueries {
		ms, err := c.Search(q, SearchOptions{Limit: 5})
		if err != nil {
			t.Fatalf("Search(%q): %v", q, err)
		}
		fmt.Fprintf(&b, "%s\n%s", q, formatMatches(ms))
	}
	path := "testdata/search_ranking.golden"
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden (run with -update): %v", err)
	}
	if b.String() != string(want) {
		t.Fatalf("ranking changed:\n%s\nwant:\n%s", b.String(), want)
	}
}

func TestSearchExpectations(t *testing.T) {
	c := mustNew(t, searchGroups())
	top := func(q string, kind Kind) string {
		ms, err := c.Search(q, SearchOptions{Kind: kind})
		if err != nil || len(ms) == 0 {
			t.Fatalf("Search(%q) = %v, %v", q, ms, err)
		}
		return ms[0].ID
	}
	if got := top("fetch logs for a pod", KindTool); got != "k8s_pod_logs" {
		t.Errorf("pod logs top = %s", got)
	}
	if got := top("list tag keys", KindTool); got != "prom_listTagKeys" {
		t.Errorf("camelCase top = %s", got)
	}
	if got := top("observability", ""); got != "prom" {
		t.Errorf("tag query top = %s, want group prom", got)
	}
	// Group vocabulary reaches tools whose descriptions omit it.
	ms, _ := c.Search("kubernetes", SearchOptions{Kind: KindTool, Limit: 20})
	if len(ms) != 3 {
		t.Errorf("kubernetes tool matches = %d, want 3", len(ms))
	}
}

func TestSearchOrderingAndShape(t *testing.T) {
	c := mustNew(t, searchGroups())
	ms, err := c.Search("logs", SearchOptions{Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i < len(ms); i++ {
		a, b := ms[i-1], ms[i]
		if a.Score < b.Score || (a.Score == b.Score && a.ID > b.ID) {
			t.Fatalf("not sorted: %+v before %+v", a, b)
		}
	}
	for _, m := range ms {
		if m.Score <= 0 || strings.Contains(m.Description, "\n") {
			t.Fatalf("bad match %+v", m)
		}
	}
	def, _ := c.Search("logs", SearchOptions{})
	if len(def) != DefaultSearchLimit && len(def) != len(ms) {
		t.Fatalf("default limit returned %d", len(def))
	}
	g, _ := c.Search("logs", SearchOptions{Kind: KindGroup, Limit: 20})
	for _, m := range g {
		if m.Kind != KindGroup || m.Group != m.ID {
			t.Fatalf("group match %+v", m)
		}
	}
	none, err := c.Search("the of and", SearchOptions{})
	if err != nil || none == nil || len(none) != 0 {
		t.Fatalf("stopword query = %v, %v", none, err)
	}
}

func TestSearchErrors(t *testing.T) {
	c := mustNew(t, searchGroups())
	cases := []struct {
		q    string
		opts SearchOptions
		want error
	}{
		{"", SearchOptions{}, ErrInvalidQuery},
		{" \t", SearchOptions{}, ErrInvalidQuery},
		{strings.Repeat("a", MaxQueryBytes+1), SearchOptions{}, ErrLimitExceeded},
		{"logs", SearchOptions{Limit: MaxSearchLimit + 1}, ErrLimitExceeded},
		{"logs", SearchOptions{Limit: -1}, ErrLimitExceeded},
		{"logs", SearchOptions{Kind: "module"}, ErrInvalidQuery},
	}
	for _, tc := range cases {
		if _, err := c.Search(tc.q, tc.opts); !errors.Is(err, tc.want) {
			t.Errorf("Search(%.10q, %+v) err = %v, want %v", tc.q, tc.opts, err, tc.want)
		}
	}
}

// groupsMatching rebuilds the input groups keeping only tools keep accepts,
// dropping groups left empty.
func groupsMatching(gs []Group, keep func(ToolInfo) bool) []Group {
	var out []Group
	for _, g := range gs {
		var ts []core.Tool
		for _, tl := range g.Tools {
			if keep(ToolInfo{Name: tl.Name(), Group: g.Name, Description: tl.Description(), Tags: g.Tags}) {
				ts = append(ts, tl)
			}
		}
		if len(ts) > 0 {
			g.Tools = ts
			out = append(out, g)
		}
	}
	return out
}

func TestViewSearchEqualsDirectCatalog(t *testing.T) {
	gs := searchGroups()
	root := mustNew(t, gs)
	f1 := InGroups("batch", "k8s", "slack")
	f2 := func(ti ToolInfo) bool { return !strings.HasSuffix(ti.Name, "_logs") }
	views := map[string]struct {
		view   *Catalog
		direct []Group
	}{
		"filter":           {root.Filter(f1), groupsMatching(gs, f1)},
		"filter of filter": {root.Filter(f1).Filter(f2), groupsMatching(groupsMatching(gs, f1), f2)},
	}
	for name, v := range views {
		direct := mustNew(t, v.direct)
		for _, q := range goldenQueries {
			got, err1 := v.view.Search(q, SearchOptions{Limit: 20})
			want, err2 := direct.Search(q, SearchOptions{Limit: 20})
			if err1 != nil || err2 != nil {
				t.Fatalf("%s %q: %v %v", name, q, err1, err2)
			}
			if formatMatches(got) != formatMatches(want) {
				t.Errorf("%s %q:\nview:\n%sdirect:\n%s", name, q, formatMatches(got), formatMatches(want))
			}
			for _, m := range got {
				if m.ID == "prom" || strings.HasPrefix(m.ID, "prom_") {
					t.Errorf("%s %q returned hidden %s", name, q, m.ID)
				}
			}
		}
	}
}

func TestSearchCapsMatchDescription(t *testing.T) {
	desc := "needle " + strings.Repeat("é", 5000)
	c := mustNew(t, []Group{{Name: "g", Description: "group", Tools: []core.Tool{tool("long_tool", desc)}}})
	ms, err := c.Search("needle", SearchOptions{Kind: KindTool})
	if err != nil || len(ms) != 1 {
		t.Fatalf("Search = %v, %v", ms, err)
	}
	d := ms[0].Description
	if n := utf8.RuneCountInString(d); n > 301 || !strings.HasSuffix(d, "…") {
		t.Fatalf("description is %d runes (suffix ellipsis %v)", n, strings.HasSuffix(d, "…"))
	}
}
