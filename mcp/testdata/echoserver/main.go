package main

import (
	"context"
	"fmt"
	"log"
	"strconv"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type echoInput struct {
	Message string `json:"message"`
}

type addInput struct {
	A float64 `json:"a"`
	B float64 `json:"b"`
}

func main() {
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "echoserver",
		Version: "v0.0.1",
	}, nil)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "echo",
		Description: "Returns the input message.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, args echoInput) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: args.Message}},
		}, nil, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "add",
		Description: "Adds two numbers.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, args addInput) (*mcp.CallToolResult, any, error) {
		sum := args.A + args.B
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: strconv.FormatFloat(sum, 'f', -1, 64)}},
		}, nil, nil
	})

	if err := server.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		log.Fatal(fmt.Errorf("server run: %w", err))
	}
}
