package mcp

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"sync"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/nickethier/agentkit/core"
)

// Client manages a connection to a single MCP server.
// It automatically reconnects on transport failures.
type Client struct {
	cfg     Config
	mu      sync.Mutex
	session *gomcp.ClientSession
	tools   []core.Tool
	closed  bool
}

// New connects to an MCP server, performs the protocol handshake,
// and discovers available tools.
func New(ctx context.Context, cfg Config) (*Client, error) {
	session, err := dial(ctx, cfg)
	if err != nil {
		return nil, err
	}

	result, err := session.ListTools(ctx, nil)
	if err != nil {
		_ = session.Close()
		return nil, fmt.Errorf("mcp %s: list tools: %w", cfg.Name, err)
	}

	c := &Client{cfg: cfg, session: session}
	c.tools = adaptTools(c, result.Tools)
	return c, nil
}

// dial creates a transport, connects, and returns a session.
func dial(ctx context.Context, cfg Config) (*gomcp.ClientSession, error) {
	clientName := cfg.ClientName
	if clientName == "" {
		clientName = "agentkit"
	}
	clientVersion := cfg.ClientVersion
	if clientVersion == "" {
		clientVersion = "v0.1.0"
	}
	mcpClient := gomcp.NewClient(&gomcp.Implementation{
		Name:    clientName,
		Version: clientVersion,
	}, nil)

	transport, err := newTransport(cfg)
	if err != nil {
		return nil, fmt.Errorf("mcp %s: create transport: %w", cfg.Name, err)
	}

	session, err := mcpClient.Connect(ctx, transport, nil)
	if err != nil {
		return nil, fmt.Errorf("mcp %s: connect: %w", cfg.Name, err)
	}
	return session, nil
}

// callTool calls a tool on the current session. If the call fails,
// it reconnects once and retries. Explicit Close() disables reconnection.
func (c *Client) callTool(ctx context.Context, params *gomcp.CallToolParams) (*gomcp.CallToolResult, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, fmt.Errorf("mcp %s: client is closed", c.cfg.Name)
	}
	sess := c.session
	c.mu.Unlock()

	result, err := sess.CallTool(ctx, params)
	if err == nil {
		return result, nil
	}

	// First call failed — try reconnecting once.
	if reconnErr := c.reconnect(ctx, sess); reconnErr != nil {
		// Reconnect failed; return the original error.
		return nil, err
	}

	c.mu.Lock()
	sess = c.session
	c.mu.Unlock()

	return sess.CallTool(ctx, params)
}

// reconnect replaces the session with a fresh connection. If another
// goroutine already reconnected (session pointer differs), this is a no-op.
func (c *Client) reconnect(ctx context.Context, failedSession *gomcp.ClientSession) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return fmt.Errorf("client is closed")
	}

	// Another goroutine already reconnected.
	if c.session != failedSession {
		return nil
	}

	slog.Warn("MCP connection lost, reconnecting", "server", c.cfg.Name)

	// Close the dead session (best-effort).
	_ = c.session.Close()

	session, err := dial(ctx, c.cfg)
	if err != nil {
		return err
	}
	c.session = session
	return nil
}

// Tools returns the server's tools as core.Tool implementations.
func (c *Client) Tools() []core.Tool {
	return c.tools
}

// Close shuts down the MCP connection. After Close, tool calls will
// fail without attempting reconnection.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	return c.session.Close()
}

// newTransport creates the appropriate MCP transport for the config.
func newTransport(cfg Config) (gomcp.Transport, error) {
	transport := cfg.Transport
	if transport == TransportUnknown {
		switch {
		case cfg.Command != "" && cfg.URL == "":
			transport = Stdio
		case cfg.URL != "" && cfg.Command == "":
			transport = StreamableHTTP
		case cfg.Command != "" && cfg.URL != "":
			return nil, fmt.Errorf("transport is required when both command and url are set")
		default:
			return nil, fmt.Errorf("transport is required")
		}
	}
	switch transport {
	case Stdio:
		if cfg.Command == "" {
			return nil, fmt.Errorf("command is required for stdio transport")
		}
		cmd := exec.Command(cfg.Command, cfg.Args...)
		if len(cfg.Env) > 0 {
			cmd.Env = append(os.Environ(), cfg.Env...)
		}
		return &gomcp.CommandTransport{Command: cmd}, nil
	case StreamableHTTP:
		if cfg.URL == "" {
			return nil, fmt.Errorf("url is required for streamable http transport")
		}
		t := &gomcp.StreamableClientTransport{Endpoint: cfg.URL}
		if cfg.HTTPClient != nil {
			t.HTTPClient = cfg.HTTPClient
		}
		return t, nil
	default:
		return nil, fmt.Errorf("unknown transport: %d", cfg.Transport)
	}
}
