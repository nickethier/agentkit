package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/nickethier/agentkit/catalog"
	"github.com/nickethier/agentkit/core"
)

// testImpl is the MCP implementation metadata for tests.
var testImpl = &gomcp.Implementation{Name: "test", Version: "v0.0.1"}

// echoInput is the input schema for the test echo tool.
type echoInput struct {
	Message string `json:"message"`
}

// startTestServer creates an in-memory MCP server with an echo tool and
// returns a connected client session. The caller must close the session.
func startTestServer(t *testing.T) *gomcp.ClientSession {
	t.Helper()

	server := gomcp.NewServer(testImpl, nil)
	gomcp.AddTool(server, &gomcp.Tool{
		Name:        "echo",
		Description: "Returns the input message.",
	}, func(ctx context.Context, req *gomcp.CallToolRequest, args echoInput) (*gomcp.CallToolResult, any, error) {
		return &gomcp.CallToolResult{
			Content: []gomcp.Content{&gomcp.TextContent{Text: args.Message}},
		}, nil, nil
	})
	gomcp.AddTool(server, &gomcp.Tool{
		Name:        "fail",
		Description: "Always returns an error.",
	}, func(ctx context.Context, req *gomcp.CallToolRequest, args struct{}) (*gomcp.CallToolResult, any, error) {
		return &gomcp.CallToolResult{
			Content: []gomcp.Content{&gomcp.TextContent{Text: "something went wrong"}},
			IsError: true,
		}, nil, nil
	})

	t1, t2 := gomcp.NewInMemoryTransports()
	ctx := context.Background()

	// Server must connect before client.
	_, err := server.Connect(ctx, t1, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}

	client := gomcp.NewClient(testImpl, nil)
	session, err := client.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}

	t.Cleanup(func() { _ = session.Close() })
	return session
}

func TestExtractText_SingleBlock(t *testing.T) {
	content := []gomcp.Content{
		&gomcp.TextContent{Text: "hello"},
	}
	got := extractText(content)
	if got != "hello" {
		t.Errorf("extractText = %q, want %q", got, "hello")
	}
}

func TestExtractText_MultipleBlocks(t *testing.T) {
	content := []gomcp.Content{
		&gomcp.TextContent{Text: "line 1"},
		&gomcp.TextContent{Text: "line 2"},
	}
	got := extractText(content)
	want := "line 1\nline 2"
	if got != want {
		t.Errorf("extractText = %q, want %q", got, want)
	}
}

func TestExtractText_IgnoresNonText(t *testing.T) {
	content := []gomcp.Content{
		&gomcp.TextContent{Text: "text"},
		&gomcp.ImageContent{Data: []byte("fake"), MIMEType: "image/png"},
	}
	got := extractText(content)
	if got != "text" {
		t.Errorf("extractText = %q, want %q", got, "text")
	}
}

func TestExtractText_Empty(t *testing.T) {
	got := extractText(nil)
	if got != "" {
		t.Errorf("extractText = %q, want empty", got)
	}
}

func testClientFromSession(session *gomcp.ClientSession) *Client {
	return &Client{session: session}
}

func TestAdaptTools_Metadata(t *testing.T) {
	session := startTestServer(t)

	result, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}

	tools := adaptTools(testClientFromSession(session), result.Tools)
	if len(tools) != 2 {
		t.Fatalf("got %d tools, want 2", len(tools))
	}

	// Find echo tool.
	var echo core.Tool
	for _, tool := range tools {
		if tool.Name() == "echo" {
			echo = tool
			break
		}
	}
	if echo == nil {
		t.Fatal("echo tool not found")
	}
	if echo.Description() != "Returns the input message." {
		t.Errorf("description = %q, want %q", echo.Description(), "Returns the input message.")
	}

	// Schema should be valid JSON.
	var schema map[string]any
	if err := json.Unmarshal(echo.Schema(), &schema); err != nil {
		t.Fatalf("schema is not valid JSON: %v", err)
	}
}

func TestAdaptTools_Execute(t *testing.T) {
	session := startTestServer(t)
	result, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	tools := adaptTools(testClientFromSession(session), result.Tools)

	// Find echo tool.
	var echo core.Tool
	for _, tool := range tools {
		if tool.Name() == "echo" {
			echo = tool
			break
		}
	}
	if echo == nil {
		t.Fatal("echo tool not found")
	}

	got, err := echo.Execute(context.Background(), []byte(`{"message":"hi"}`))
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if got != "hi" {
		t.Errorf("Execute = %q, want %q", got, "hi")
	}
}

func TestAdaptTools_ExecuteError(t *testing.T) {
	session := startTestServer(t)
	result, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	tools := adaptTools(testClientFromSession(session), result.Tools)

	// Find fail tool.
	var fail core.Tool
	for _, tool := range tools {
		if tool.Name() == "fail" {
			fail = tool
			break
		}
	}
	if fail == nil {
		t.Fatal("fail tool not found")
	}

	_, err = fail.Execute(context.Background(), []byte(`{}`))
	if err == nil {
		t.Fatal("expected error from fail tool")
	}
	if !strings.Contains(err.Error(), "something went wrong") {
		t.Errorf("error = %q, want it to contain %q", err.Error(), "something went wrong")
	}
}

func boolPtr(b bool) *bool { return &b }

// annotatedTools are server tools covering the annotation combinations the
// effects mapping distinguishes, with the effects a trusting client maps
// each to.
var annotatedTools = []struct {
	name        string
	annotations *gomcp.ToolAnnotations
	want        core.ToolEffects
}{
	{"none", nil, core.ToolEffects{}},
	{"empty", &gomcp.ToolAnnotations{}, core.ToolEffects{}},
	{"read_only", &gomcp.ToolAnnotations{ReadOnlyHint: true}, core.ToolEffects{ReadOnly: true}},
	{"read_only_not_destructive", &gomcp.ToolAnnotations{ReadOnlyHint: true, DestructiveHint: boolPtr(false)}, core.ToolEffects{ReadOnly: true}},
	// Read-only and destructive contradict each other: unknown, so unsafe.
	{"read_only_destructive", &gomcp.ToolAnnotations{ReadOnlyHint: true, DestructiveHint: boolPtr(true)}, core.ToolEffects{}},
	{"idempotent", &gomcp.ToolAnnotations{IdempotentHint: true}, core.ToolEffects{Idempotent: true}},
	// An idempotent destructive update (delete by ID) is safe to repeat.
	{"idempotent_destructive", &gomcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: boolPtr(true)}, core.ToolEffects{Idempotent: true}},
	// idempotentHint is meaningful only when the tool is not read-only.
	{"read_only_idempotent", &gomcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true}, core.ToolEffects{ReadOnly: true}},
	{"destructive", &gomcp.ToolAnnotations{DestructiveHint: boolPtr(true)}, core.ToolEffects{}},
	{"closed_world", &gomcp.ToolAnnotations{OpenWorldHint: boolPtr(false)}, core.ToolEffects{}},
}

// startAnnotatedServer serves annotatedTools in memory.
func startAnnotatedServer(t *testing.T) *gomcp.ClientSession {
	t.Helper()
	server := gomcp.NewServer(testImpl, nil)
	for _, at := range annotatedTools {
		gomcp.AddTool(server, &gomcp.Tool{Name: at.name, Description: "Annotated tool " + at.name + ".", Annotations: at.annotations},
			func(context.Context, *gomcp.CallToolRequest, struct{}) (*gomcp.CallToolResult, any, error) {
				return &gomcp.CallToolResult{Content: []gomcp.Content{&gomcp.TextContent{Text: "ok"}}}, nil, nil
			})
	}
	t1, t2 := gomcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := server.Connect(ctx, t1, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	session, err := gomcp.NewClient(testImpl, nil).Connect(ctx, t2, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// TestAdaptTools_Effects maps server annotations to tool effects as they
// reach codemode bindings through a catalog. Hints are server-declared and
// untrusted: a client that does not trust them declares no effects, so
// every tool is treated as an unsafe write.
func TestAdaptTools_Effects(t *testing.T) {
	session := startAnnotatedServer(t)
	result, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	for _, trust := range []bool{false, true} {
		c := &Client{cfg: Config{Name: "annotated", TrustEffectHints: trust}, session: session}
		cat, err := catalog.New([]catalog.Group{{Name: "annotated", Description: "Annotated tools.", Tools: adaptTools(c, result.Tools)}})
		if err != nil {
			t.Fatalf("catalog: %v", err)
		}
		got := map[string]core.ToolEffects{}
		for _, tool := range cat.Tools() {
			got[tool.Name()] = core.EffectsOf(tool)
		}
		for _, at := range annotatedTools {
			want := at.want
			if !trust {
				want = core.ToolEffects{}
			}
			if got[at.name] != want {
				t.Errorf("trust %v: %s effects = %+v, want %+v", trust, at.name, got[at.name], want)
			}
		}
	}
}
