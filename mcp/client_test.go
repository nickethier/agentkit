package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"testing"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/nickethier/agentkit/core"
)

// testServerBinary builds the test server and returns the path to the binary.
func testServerBinary(t *testing.T) string {
	t.Helper()

	binary := t.TempDir() + "/echoserver"
	cmd := exec.Command("go", "build", "-o", binary, "./testdata/echoserver/")
	cmd.Dir = "."
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("build test server: %v\n%s", err, out)
	}
	return binary
}

func TestClient_Stdio_Tools(t *testing.T) {
	binary := testServerBinary(t)

	client, err := New(context.Background(), Config{
		Name:      "test-echo",
		Transport: Stdio,
		Command:   binary,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = client.Close() }()

	tools := client.Tools()
	if len(tools) != 2 {
		t.Fatalf("got %d tools, want 2", len(tools))
	}

	// Verify tool names exist.
	names := make(map[string]bool)
	for _, tool := range tools {
		names[tool.Name()] = true
	}
	if !names["echo"] {
		t.Error("missing echo tool")
	}
	if !names["add"] {
		t.Error("missing add tool")
	}
}

func TestClient_Stdio_Execute(t *testing.T) {
	binary := testServerBinary(t)

	client, err := New(context.Background(), Config{
		Name:      "test-echo",
		Transport: Stdio,
		Command:   binary,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = client.Close() }()

	echo := findTool(t, client.Tools(), "echo")

	got, err := echo.Execute(context.Background(), []byte(`{"message":"hello from test"}`))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got != "hello from test" {
		t.Errorf("Execute = %q, want %q", got, "hello from test")
	}
}

func TestClient_Stdio_Execute_Add(t *testing.T) {
	binary := testServerBinary(t)

	client, err := New(context.Background(), Config{
		Name:      "test-echo",
		Transport: Stdio,
		Command:   binary,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = client.Close() }()

	add := findTool(t, client.Tools(), "add")

	got, err := add.Execute(context.Background(), []byte(`{"a":2,"b":3}`))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got != "5" {
		t.Errorf("Execute = %q, want %q", got, "5")
	}
}

func TestClient_Stdio_BadCommand(t *testing.T) {
	_, err := New(context.Background(), Config{
		Name:      "bad",
		Transport: Stdio,
		Command:   "/nonexistent/binary",
	})
	if err == nil {
		t.Fatal("expected error for bad command")
	}
}

func TestClient_Close(t *testing.T) {
	binary := testServerBinary(t)

	client, err := New(context.Background(), Config{
		Name:      "test-echo",
		Transport: Stdio,
		Command:   binary,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Calling a tool after close should fail.
	echo := findTool(t, client.Tools(), "echo")
	_, err = echo.Execute(context.Background(), []byte(`{"message":"hi"}`))
	if err == nil {
		t.Error("expected error calling tool after close")
	}
}

// findTool locates a tool by name in a slice.
func findTool(t *testing.T, tools []core.Tool, name string) core.Tool {
	t.Helper()
	for _, tool := range tools {
		if tool.Name() == name {
			return tool
		}
	}
	t.Fatalf("tool %q not found", name)
	return nil
}

// startHTTPServer creates an MCP server with an echo tool, wraps it in an
// httptest server, and returns the URL. The server is cleaned up when the
// test ends.
func startHTTPServer(t *testing.T) string {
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

	handler := gomcp.NewStreamableHTTPHandler(
		func(r *http.Request) *gomcp.Server { return server },
		nil,
	)

	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return ts.URL
}

func TestClient_HTTP_Tools(t *testing.T) {
	url := startHTTPServer(t)

	client, err := New(context.Background(), Config{
		Name:      "test-http",
		Transport: StreamableHTTP,
		URL:       url,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = client.Close() }()

	tools := client.Tools()
	if len(tools) != 1 {
		t.Fatalf("got %d tools, want 1", len(tools))
	}
	if tools[0].Name() != "echo" {
		t.Errorf("tool name = %q, want %q", tools[0].Name(), "echo")
	}
}

func TestClient_HTTP_Execute(t *testing.T) {
	url := startHTTPServer(t)

	client, err := New(context.Background(), Config{
		Name:      "test-http",
		Transport: StreamableHTTP,
		URL:       url,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = client.Close() }()

	echo := findTool(t, client.Tools(), "echo")

	got, err := echo.Execute(context.Background(), []byte(`{"message":"hello http"}`))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got != "hello http" {
		t.Errorf("Execute = %q, want %q", got, "hello http")
	}
}

func TestClient_HTTP_ReconnectAfterSessionDrop(t *testing.T) {
	url := startHTTPServer(t)

	client, err := New(context.Background(), Config{
		Name:      "test-http",
		Transport: StreamableHTTP,
		URL:       url,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = client.Close() }()

	echo := findTool(t, client.Tools(), "echo")

	// Verify it works initially.
	got, err := echo.Execute(context.Background(), []byte(`{"message":"before"}`))
	if err != nil {
		t.Fatalf("before: %v", err)
	}
	if got != "before" {
		t.Errorf("before = %q", got)
	}

	// Simulate connection drop by closing the session directly.
	client.mu.Lock()
	_ = client.session.Close()
	client.mu.Unlock()

	// Tool call should reconnect transparently and succeed.
	got, err = echo.Execute(context.Background(), []byte(`{"message":"after"}`))
	if err != nil {
		t.Fatalf("after reconnect: %v", err)
	}
	if got != "after" {
		t.Errorf("after reconnect = %q, want %q", got, "after")
	}
}

func TestClient_NoReconnectAfterExplicitClose(t *testing.T) {
	url := startHTTPServer(t)

	client, err := New(context.Background(), Config{
		Name:      "test-http",
		Transport: StreamableHTTP,
		URL:       url,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	echo := findTool(t, client.Tools(), "echo")

	// Explicit close — should NOT reconnect.
	_ = client.Close()

	_, err = echo.Execute(context.Background(), []byte(`{"message":"hi"}`))
	if err == nil {
		t.Fatal("expected error after explicit Close")
	}
}
