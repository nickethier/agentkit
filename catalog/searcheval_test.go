package catalog

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// Search-quality evaluation over deterministic synthetic catalogs. Each tool
// name and description is built from a domain, verb and object. Each target
// tool gets a lexical query that reuses its vocabulary and a paraphrase query
// that uses synonyms, so the report shows both ranking quality and how much
// is lost to vocabulary mismatch.

type evalDomain struct {
	name, description string
	tags              []string
}

type evalTerm struct {
	token, phrase, paraphrase string
}

var evalDomains = []evalDomain{
	{"metrics", "Query time series metrics and dashboards.", []string{"observability", "telemetry"}},
	{"logs", "Search and fetch application logs.", []string{"observability"}},
	{"k8s", "Read Kubernetes clusters, pods, and events.", []string{"kubernetes", "containers"}},
	{"jobs", "Inspect batch jobs and container tasks.", []string{"containers", "compute"}},
	{"deploys", "Track deployments, rollouts, and pipelines.", []string{"delivery"}},
	{"alerts", "Manage alerts, incidents, and pages.", []string{"oncall"}},
	{"traces", "Look up distributed traces and spans.", []string{"observability", "tracing"}},
	{"db", "Inspect database clusters, tables, and queries.", []string{"storage"}},
	{"chat", "Read chat channels, threads, and messages.", []string{"communication"}},
	{"tickets", "Search and update issue tickets.", []string{"tracking"}},
}

var evalVerbs = []evalTerm{
	{"get", "Get", "fetch"},
	{"list", "List", "show all"},
	{"search", "Search", "find"},
	{"describe", "Describe", "explain"},
	{"create", "Create", "open a new"},
	{"delete", "Delete", "remove"},
	{"restart", "Restart", "bounce"},
	{"update", "Update", "change"},
}

var evalObjects = []evalTerm{
	{"cluster", "a cluster", "cluster"},
	{"pod", "a pod", "pod"},
	{"job", "a job", "batch job"},
	{"task", "a task", "container task"},
	{"deployment", "a deployment", "rollout"},
	{"alert", "an alert", "alarm"},
	{"trace", "a trace", "request trace"},
	{"table", "a table", "table"},
	{"channel", "a channel", "chat room"},
	{"ticket", "a ticket", "issue"},
	{"dashboard", "a dashboard", "graph board"},
	{"metric", "a metric", "time series"},
	{"span", "a span", "trace span"},
	{"namespace", "a namespace", "namespace"},
	{"pipeline", "a pipeline", "pipeline"},
	{"page", "a page", "page"},
	{"query", "a query", "query"},
	{"message", "a message", "chat message"},
	{"event", "an event", "event"},
	{"rollout", "a rollout", "release"},
	{"node", "a node", "host"},
	{"secret", "a secret", "credential"},
	{"config", "a config", "setting"},
	{"user", "a user", "person"},
	{"log", "a log stream", "logs"},
}

// evalQuery is a query and the name of the one tool relevant to it.
type evalQuery struct {
	text, want string
}

// Query styles. Lexical queries reuse the target tool's vocabulary;
// paraphrase queries use synonyms the lexical index cannot match.
const (
	styleLexical    = "lexical"
	styleParaphrase = "paraphrase"
)

var evalStyles = []string{styleLexical, styleParaphrase}

const maxEvalQueries = 50

// evalTool records how a synthetic tool was built so queries can describe it.
type evalTool struct {
	name      string
	domain    int
	verb, obj evalTerm
}

// evalCatalog builds the synthetic catalog of n tools.
func evalCatalog(n int) ([]Group, []evalTool) {
	groups := make([]Group, len(evalDomains))
	for d, dom := range evalDomains {
		groups[d] = Group{Name: dom.name, Description: dom.description, Tags: dom.tags}
	}
	seen := make(map[string]bool, n)
	tools := make([]evalTool, 0, n)
	for i := range n {
		d, v, o := i%len(evalDomains), (i/10)%len(evalVerbs), (i/80)%len(evalObjects)
		dom, verb, obj := evalDomains[d], evalVerbs[v], evalObjects[o]
		name := fmt.Sprintf("%s_%s_%s", dom.name, verb.token, obj.token)
		if seen[name] {
			name = fmt.Sprintf("%s_%d", name, i)
		}
		seen[name] = true
		domDesc := strings.TrimSuffix(dom.description, ".")
		domDesc = strings.ToLower(domDesc[:1]) + domDesc[1:]
		desc := fmt.Sprintf("%s %s in %s.", verb.phrase, obj.phrase, domDesc)
		groups[d].Tools = append(groups[d].Tools, tool(name, desc))
		tools = append(tools, evalTool{name: name, domain: d, verb: verb, obj: obj})
	}
	return groups, tools
}

// evalTargets picks min(50, n/2) distinct tool indexes spread across domains:
// k*n/q walks the catalog in blocks of ten and k%10 picks the domain within
// the block, so every domain is hit once q ≥ 10.
func evalTargets(n int) []int {
	q := min(maxEvalQueries, n/2)
	targets := make([]int, q)
	for k := range q {
		targets[k] = ((k*n/q)/10)*10 + k%10
	}
	return targets
}

// evalQueryText forms the query for tool t in the given style.
func evalQueryText(t evalTool, style string) string {
	dom := evalDomains[t.domain]
	if style == styleLexical {
		noun := t.obj.phrase
		for _, article := range []string{"a ", "an "} {
			noun = strings.TrimPrefix(noun, article)
		}
		return fmt.Sprintf("%s %s %s", strings.ToLower(t.verb.phrase), noun, dom.name)
	}
	return fmt.Sprintf("%s %s %s", t.verb.paraphrase, t.obj.paraphrase, dom.tags[0])
}

type evalResult struct {
	tools                      int
	style                      string
	queries                    int
	recall1, recall5, recall20 float64
	mrr20                      float64
}

func evaluateSearch(t *testing.T, c *Catalog, n int, style string, queries []evalQuery) evalResult {
	t.Helper()
	r := evalResult{tools: n, style: style, queries: len(queries)}
	for _, q := range queries {
		ms, err := c.Search(q.text, SearchOptions{Kind: KindTool, Limit: 20})
		if err != nil {
			t.Fatalf("Search(%q): %v", q.text, err)
		}
		for rank, m := range ms {
			if m.ID != q.want {
				continue
			}
			if rank < 1 {
				r.recall1++
			}
			if rank < 5 {
				r.recall5++
			}
			r.recall20++
			r.mrr20 += 1 / float64(rank+1)
			break
		}
	}
	qn := float64(len(queries))
	r.recall1 /= qn
	r.recall5 /= qn
	r.recall20 /= qn
	r.mrr20 /= qn
	return r
}

// evaluateSize builds the n-tool catalog, checks its query targets, and
// evaluates every query style.
func evaluateSize(t *testing.T, n int) []evalResult {
	t.Helper()
	groups, tools := evalCatalog(n)
	c := mustNew(t, groups)
	if got := len(c.Tools()); got != n {
		t.Fatalf("catalog has %d tools, want %d", got, n)
	}
	targets := evalTargets(n)
	seen := make(map[int]bool, len(targets))
	domains := make(map[int]bool, len(evalDomains))
	for _, i := range targets {
		if seen[i] {
			t.Fatalf("%d tools: duplicate query target %d", n, i)
		}
		seen[i] = true
		domains[tools[i].domain] = true
	}
	wantDomains := len(evalDomains)
	if n < 200 {
		wantDomains = 5
	}
	if len(domains) < wantDomains {
		t.Fatalf("%d tools: queries target %d domains, want >= %d", n, len(domains), wantDomains)
	}
	var results []evalResult
	for _, style := range evalStyles {
		queries := make([]evalQuery, len(targets))
		for k, i := range targets {
			queries[k] = evalQuery{text: evalQueryText(tools[i], style), want: tools[i].name}
		}
		results = append(results, evaluateSearch(t, c, n, style, queries))
	}
	return results
}

func TestSearchQualityReport(t *testing.T) {
	var b strings.Builder
	b.WriteString("# Catalog search quality\n\n")
	b.WriteString("Deterministic synthetic catalogs; see searcheval_test.go. Regenerate with `go test ./catalog/ -run TestSearchQualityReport -update`.\n\n")
	b.WriteString("Lexical queries reuse tool vocabulary; paraphrase queries use synonyms the lexical index cannot match (informational).\n\n")
	b.WriteString("| Tools | Style | Queries | Recall@1 | Recall@5 | Recall@20 | MRR@20 |\n")
	b.WriteString("|---:|---|---:|---:|---:|---:|---:|\n")
	var results []evalResult
	for _, n := range []int{20, 200, 2000} {
		for _, r := range evaluateSize(t, n) {
			results = append(results, r)
			fmt.Fprintf(&b, "| %d | %s | %d | %.3f | %.3f | %.3f | %.3f |\n",
				r.tools, r.style, r.queries, r.recall1, r.recall5, r.recall20, r.mrr20)
		}
	}

	path := "testdata/searcheval/report.md"
	if *update {
		if err := os.MkdirAll("testdata/searcheval", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read report (run with -update): %v", err)
	}
	if b.String() != string(want) {
		t.Errorf("search-quality report changed:\n%s\nwant:\n%s", b.String(), want)
	}
	// The floor catches gross ranking regressions on lexical queries; the
	// golden report tracks smaller changes. Paraphrase rows are informational.
	for _, r := range results {
		if r.style == styleLexical && r.recall20 < 0.5 {
			t.Errorf("%d tools: lexical recall@20 = %.3f, want >= 0.5", r.tools, r.recall20)
		}
	}
}
