package codeexec

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nickethier/agentkit/catalog"
	"github.com/nickethier/agentkit/core"
)

// catTool is a catalog test tool that counts calls and echoes its input.
type catTool struct {
	name, description, schema string
	calls                     *atomic.Int32
}

func newCatTool(name, description, schema string) catTool {
	return catTool{name: name, description: description, schema: schema, calls: new(atomic.Int32)}
}

func (c catTool) Name() string            { return c.name }
func (c catTool) Description() string     { return c.description }
func (c catTool) Schema() json.RawMessage { return json.RawMessage(c.schema) }
func (c catTool) Execute(_ context.Context, in json.RawMessage) (string, error) {
	c.calls.Add(1)
	return string(in), nil
}

// catFixture is the three-group catalog the catalog-mode tests share.
type catFixture struct {
	root                *catalog.Catalog
	promQuery, batchJob catTool
}

func newCatFixture(t *testing.T) catFixture {
	t.Helper()
	f := catFixture{
		promQuery: newCatTool("prom_query", "Query Prom for a time series.\nMore detail.", promSchema),
		batchJob:  newCatTool("batch_job", "Describe a Batch job by id.", `{"type":"object","properties":{"id":{"type":"integer"}},"required":["id"]}`),
	}
	root, err := catalog.New([]catalog.Group{
		{Name: "prom", Description: "Prom metrics.", Tags: []string{"metrics"}, Tools: []core.Tool{
			f.promQuery,
			newCatTool("prom_tags", "List Prom tag keys.", `{"type":"object","properties":{"prefix":{"type":"string"}}}`),
		}},
		{Name: "batch", Description: "Batch container platform.", Tools: []core.Tool{f.batchJob}},
		{Name: "slack", Description: "Slack messages.", Tools: []core.Tool{
			newCatTool("slack_read", "Read a Slack channel.", `{"type":"object","properties":{"channel":{"type":"string"}},"required":["channel"]}`),
		}},
	})
	if err != nil {
		t.Fatalf("catalog.New: %v", err)
	}
	f.root = root
	return f
}

// scriptOutput runs code and returns the script output without the status line.
func scriptOutput(t *testing.T, cm core.Tool, code string) string {
	t.Helper()
	res, err := execute(t, context.Background(), cm, code)
	if err != nil {
		t.Fatalf("script failed: %v", err)
	}
	_, out, _ := strings.Cut(res, "\n")
	return out
}

func TestCatalogDescriptionListsGroupsNotTools(t *testing.T) {
	cm := newTool(t, Options{Catalog: newCatFixture(t).root})
	d := cm.Description()
	for _, want := range []string{"Tool groups", "- prom (2 tools):", "- batch (1 tool):", "declare function searchTools"} {
		if !strings.Contains(d, want) {
			t.Errorf("description lacks %q:\n%s", want, d)
		}
	}
	for _, unwanted := range []string{"prom_query", "ALL_TOOLS:", "describeTool(name)"} {
		if strings.Contains(d, unwanted) {
			t.Errorf("description contains %q:\n%s", unwanted, d)
		}
	}
}

func TestCatalogSearchDescribeReturn(t *testing.T) {
	cm := newTool(t, Options{Catalog: newCatFixture(t).root})
	out := scriptOutput(t, cm, `const m = await searchTools("prom query time series", {kind: "tool"}); const d = await describeTools([m[0].id]); return {id: m[0].id, sig: m[0].signature, decl: d[0].declaration};`)
	var got struct{ ID, Sig, Decl string }
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	if got.ID != "prom_query" {
		t.Errorf("id = %q", got.ID)
	}
	if got.Sig != "prom_query(args: { q: string; step?: string }): Promise<unknown>" {
		t.Errorf("signature = %q", got.Sig)
	}
	if !strings.Contains(got.Decl, "function prom_query(args: {") {
		t.Errorf("declaration = %s", got.Decl)
	}
}

func TestCatalogDescribeGroup(t *testing.T) {
	cm := newTool(t, Options{Catalog: newCatFixture(t).root})
	out := scriptOutput(t, cm, `const d = await describeTools(["prom"], {detail: "summary"}); return d[0].declaration;`)
	for _, want := range []string{"function prom_query", "function prom_tags"} {
		if !strings.Contains(out, want) {
			t.Errorf("declaration lacks %q:\n%s", want, out)
		}
	}
}

func TestCatalogCallValidTool(t *testing.T) {
	f := newCatFixture(t)
	cm := newTool(t, Options{Catalog: f.root})
	out := scriptOutput(t, cm, `return await tools.batch_job({id: 7})`)
	if out != `{"id":7}` {
		t.Errorf("output = %q", out)
	}
	if n := f.batchJob.calls.Load(); n != 1 {
		t.Errorf("calls = %d", n)
	}
}

func TestCatalogInvalidArgsRejectWithCode(t *testing.T) {
	f := newCatFixture(t)
	cm := newTool(t, Options{Catalog: f.root})
	out := scriptOutput(t, cm, `try { await tools.batch_job({id: "7"}) } catch (e) { return {code: e.code, msg: e.message} }`)
	var got struct{ Code, Msg string }
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	if got.Code != "SCHEMA_VALIDATION_FAILED" || !strings.Contains(got.Msg, "/properties/id") {
		t.Errorf("got %+v", got)
	}
	if n := f.batchJob.calls.Load(); n != 0 {
		t.Errorf("calls = %d", n)
	}
}

func TestCatalogViewHidesTools(t *testing.T) {
	view := newCatFixture(t).root.Filter(catalog.InGroups("prom"))
	cm := newTool(t, Options{Catalog: view})
	out := scriptOutput(t, cm, `
const m = await searchTools("batch job");
let code;
try { await describeTools(["batch_job"]); } catch (e) { code = e.code; }
return {ids: m.map((x) => x.id), code, typ: typeof tools.batch_job};`)
	var got struct {
		IDs  []string
		Code string
		Typ  string
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	for _, id := range got.IDs {
		if id == "batch_job" {
			t.Errorf("search found hidden tool: %v", got.IDs)
		}
	}
	if got.Code != "NOT_FOUND" || got.Typ != "undefined" {
		t.Errorf("got %+v", got)
	}
	if strings.Contains(cm.Description(), "batch") {
		t.Errorf("description mentions batch:\n%s", cm.Description())
	}
}

func TestCatalogDiscoveryErrorCodes(t *testing.T) {
	cm := newTool(t, Options{Catalog: newCatFixture(t).root})
	out := scriptOutput(t, cm, `
const code = async (f) => { try { await f(); return "resolved"; } catch (e) { return e.code; } };
return [
  await code(() => searchTools("")),
  await code(() => searchTools("x", {limit: 21})),
  await code(() => searchTools("x", {limit: -1e300})),
  await code(() => searchTools("x", {kind: "module"})),
  await code(() => describeTools(Array(11).fill("prom"))),
  await code(() => describeTools(["prom"], {detail: "huge"})),
];`)
	want := `["INVALID_QUERY","LIMIT_EXCEEDED","LIMIT_EXCEEDED","INVALID_QUERY","LIMIT_EXCEEDED","INVALID_QUERY"]`
	if out != want {
		t.Errorf("got  %s\nwant %s", out, want)
	}
}

func TestCatalogDescribeTooLarge(t *testing.T) {
	var props []string
	for i := range 60 {
		props = append(props, fmt.Sprintf(`"p%d":{"type":"string","description":%q}`, i, strings.Repeat("d", 300)))
	}
	schema := `{"type":"object","properties":{` + strings.Join(props, ",") + `}}`
	var tools []core.Tool
	for i := range 10 {
		tools = append(tools, newCatTool(fmt.Sprintf("big_%d", i), strings.Repeat("é", 1900), schema))
	}
	c, err := catalog.New([]catalog.Group{{Name: "big", Description: "Big tools.", Tools: tools}})
	if err != nil {
		t.Fatal(err)
	}
	cm := newTool(t, Options{Catalog: c})
	out := scriptOutput(t, cm, `try { await describeTools(["big"]); return "resolved"; } catch (e) { return {code: e.code, msg: e.message}; }`)
	var got struct{ Code, Msg string }
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	if got.Code != "RESULT_TOO_LARGE" || !strings.Contains(got.Msg, "over the 65536-byte limit") {
		t.Errorf("got %+v", got)
	}
}

func TestCatalogGlobalsAbsent(t *testing.T) {
	cm := newTool(t, Options{Catalog: newCatFixture(t).root})
	if out := scriptOutput(t, cm, `return [typeof ALL_TOOLS, typeof describeTool]`); out != `["undefined","undefined"]` {
		t.Errorf("output = %s", out)
	}
}

func TestCatalogDiscoveryUsesNoCallSlots(t *testing.T) {
	f := newCatFixture(t)
	cm := newTool(t, Options{Catalog: f.root})
	out := scriptOutput(t, cm, `
const all = await Promise.all(Array.from({length: 2000}, () => searchTools("prom")));
const r = await tools.batch_job({id: 1});
return [all.length, r.id];`)
	if out != `[2000,1]` {
		t.Errorf("output = %s", out)
	}
}

func TestCatalogAndToolsBothRejected(t *testing.T) {
	_, err := New([]core.Tool{plainTool()}, Options{Catalog: newCatFixture(t).root})
	if err == nil || !strings.Contains(err.Error(), "not both") {
		t.Fatalf("err = %v", err)
	}
}

func TestEagerModeUnchanged(t *testing.T) {
	tools := []core.Tool{sleepTool(nil), failTool()}
	cm := newTool(t, Options{}, tools...)
	if want := buildDescription(DefaultName, bind(t, tools...), DefaultInlineBudget); cm.Description() != want {
		t.Errorf("description changed:\n%s\nwant:\n%s", cm.Description(), want)
	}
	out := scriptOutput(t, cm, `
const d = await describeTool("sleep");
let err;
try { await tools.fail({}); } catch (e) { err = {msg: e.message, code: typeof e.code}; }
return {n: ALL_TOOLS.length, name: d.name, err};`)
	want := `{"n":2,"name":"sleep","err":{"msg":"tool exploded","code":"undefined"}}`
	if out != want {
		t.Errorf("got  %s\nwant %s", out, want)
	}
}

func TestCatalogUnsupportedDraftIsUnvalidated(t *testing.T) {
	old := newCatTool("old_tool", "Uses a draft-04 schema.", `{"$schema":"http://json-schema.org/draft-04/schema#","type":"object","properties":{"n":{"type":"integer"}},"required":["n"]}`)
	c, err := catalog.New([]catalog.Group{{Name: "old", Description: "Old tools.", Tools: []core.Tool{old}}})
	if err != nil {
		t.Fatal(err)
	}
	if u := c.Unvalidated(); len(u) != 1 || u[0] != "old_tool" {
		t.Fatalf("Unvalidated = %v", u)
	}
	cm := newTool(t, Options{Catalog: c})
	out := scriptOutput(t, cm, `const d = await describeTools(["old_tool"]); const r = await tools.old_tool({n: "not a number", extra: true}); return {decl: d[0].declaration, r};`)
	var got struct {
		Decl string
		R    map[string]any
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	if !strings.Contains(got.Decl, "args: unknown") {
		t.Errorf("declaration = %s", got.Decl)
	}
	if got.R["n"] != "not a number" || got.R["extra"] != true {
		t.Errorf("tool saw %v", got.R)
	}
	if n := old.calls.Load(); n != 1 {
		t.Errorf("calls = %d", n)
	}
}

// newDottedCatalog has one tool whose name is not a JavaScript identifier.
func newDottedCatalog(t *testing.T) (*catalog.Catalog, catTool) {
	t.Helper()
	get := newCatTool("k8s.get", "Get a Kubernetes resource.", `{"type":"object","properties":{"name":{"type":"string"}},"required":["name"]}`)
	c, err := catalog.New([]catalog.Group{{Name: "k8s", Description: "Kubernetes.", Tools: []core.Tool{get}}})
	if err != nil {
		t.Fatalf("catalog.New: %v", err)
	}
	return c, get
}

func TestCatalogGroupShadowingToolIdentifierRejected(t *testing.T) {
	other := newCatTool("other_tool", "Other.", `{"type":"object"}`)
	get := newCatTool("k8s.get", "Get a Kubernetes resource.", `{"type":"object"}`)
	c, err := catalog.New([]catalog.Group{
		{Name: "k8s_get", Description: "Shadowing group.", Tools: []core.Tool{other}},
		{Name: "k8s", Description: "Kubernetes.", Tools: []core.Tool{get}},
	})
	if err != nil {
		t.Fatalf("catalog.New: %v", err)
	}
	if _, err := New(nil, Options{Catalog: c}); err == nil || !strings.Contains(err.Error(), "collides") {
		t.Fatalf("err = %v", err)
	}
}

func TestCatalogDiscoveryIDIsScriptIdentifier(t *testing.T) {
	c, get := newDottedCatalog(t)
	cm := newTool(t, Options{Catalog: c})
	out := scriptOutput(t, cm, `
const m = (await searchTools("k8s get", {kind: "tool"}))[0];
const d = await describeTools([m.id]);
return {id: m.id, declId: d[0].id, decl: d[0].declaration, out: await tools[m.id]({name: "pod"})};`)
	var got struct {
		ID, DeclID, Decl string
		Out              json.RawMessage
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	if got.ID != "k8s_get" || got.DeclID != "k8s_get" || string(got.Out) != `{"name":"pod"}` {
		t.Errorf("got %+v", got)
	}
	if !strings.Contains(got.Decl, "function k8s_get(") {
		t.Errorf("declaration = %s", got.Decl)
	}
	if n := get.calls.Load(); n != 1 {
		t.Errorf("calls = %d", n)
	}
}

func TestCatalogDescribeAcceptsRawName(t *testing.T) {
	c, _ := newDottedCatalog(t)
	cm := newTool(t, Options{Catalog: c})
	out := scriptOutput(t, cm, `const d = await describeTools(["k8s.get"]); return d.map((x) => x.id);`)
	if out != `["k8s_get"]` {
		t.Errorf("ids = %s", out)
	}
}

func TestCatalogDescribeDedupesAfterResolution(t *testing.T) {
	c, _ := newDottedCatalog(t)
	cm := newTool(t, Options{Catalog: c})
	out := scriptOutput(t, cm, `const d = await describeTools(["k8s_get", "k8s.get"]); return d.map((x) => x.id);`)
	if out != `["k8s_get"]` {
		t.Errorf("ids = %s", out)
	}
}

func TestCatalogDescribeNotFoundKeepsPassedID(t *testing.T) {
	c, _ := newDottedCatalog(t)
	cm := newTool(t, Options{Catalog: c})
	out := scriptOutput(t, cm, `try { await describeTools(["k8s.nope"]); } catch (e) { return e.message; }`)
	if out != `no tool or group named "k8s.nope"` {
		t.Errorf("message = %s", out)
	}
}
