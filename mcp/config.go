// Package mcp connects to Model Context Protocol servers and adapts their
// tools to core.Tool.
package mcp

import "net/http"

// Transport identifies how to connect to an MCP server.
type Transport int

const (
	// TransportUnknown lets New infer the transport from Command or URL.
	TransportUnknown Transport = iota

	// Stdio spawns a subprocess and communicates over stdin/stdout.
	Stdio

	// StreamableHTTP connects over HTTP using the MCP streamable HTTP transport.
	StreamableHTTP
)

// Config defines how to connect to a single MCP server.
type Config struct {
	// Name identifies this server in logs and error messages.
	Name      string
	Transport Transport

	// ClientName and ClientVersion identify this client in the MCP handshake.
	// Empty values default to "agentkit" and "v0.1.0".
	ClientName    string
	ClientVersion string

	// Stdio fields.
	Command string   // path or name of the executable
	Args    []string // command-line arguments
	Env     []string // environment variables ("KEY=VALUE" format)

	// StreamableHTTP fields.
	URL        string            // server URL (e.g. "http://localhost:8080/mcp")
	Headers    map[string]string // extra HTTP headers
	HTTPClient *http.Client      // optional HTTP client for StreamableHTTP transport

	// TrustEffectHints maps the server's readOnlyHint, idempotentHint and
	// destructiveHint tool annotations to declared tool effects (see
	// toolEffects), which let a host retry an interrupted call. The hints
	// are server-declared and unverified, so set it only for a server whose
	// annotations you trust. When false, no tool declares effects and every
	// call is treated as an unsafe write; a host can still mark individual
	// tools with core.WithEffects.
	TrustEffectHints bool
}
