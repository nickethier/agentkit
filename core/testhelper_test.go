package core

import (
	"context"
	"encoding/json"
)

// textCompleter returns a fakeCompleter that always returns a single text response.
func textCompleter(text string, inputTokens, outputTokens int) *fakeCompleter {
	return &fakeCompleter{
		deltas: []Delta{&StreamTextDelta{Text: text}},
		resp: CompleteResponse{
			Content:    []ContentBlock{&TextBlock{Text: text}},
			StopReason: "end_turn",
			Usage:      Usage{InputTokens: inputTokens, OutputTokens: outputTokens},
		},
	}
}

// toolThenTextCompleter returns a fakeCompleter that returns a tool call on the
// first request and a text response on subsequent requests.
func toolThenTextCompleter(toolName, toolID string, toolInput json.RawMessage, finalText string, inputTokens, outputTokens int) Completer {
	callCount := 0
	return &dynamicCompleter{
		fn: func(_ []Message) ([]Delta, CompleteResponse, error) {
			callCount++
			if callCount == 1 {
				return nil, CompleteResponse{
					Content: []ContentBlock{
						&ToolCallBlock{ID: toolID, Name: toolName, Input: toolInput},
					},
					StopReason: "tool_use",
					Usage:      Usage{InputTokens: inputTokens, OutputTokens: outputTokens},
				}, nil
			}
			return []Delta{&StreamTextDelta{Text: finalText}},
				CompleteResponse{
					Content:    []ContentBlock{&TextBlock{Text: finalText}},
					StopReason: "end_turn",
					Usage:      Usage{InputTokens: inputTokens, OutputTokens: outputTokens},
				}, nil
		},
	}
}

// dynamicCompleter wraps a function that generates responses dynamically.
type dynamicCompleter struct {
	fn func([]Message) ([]Delta, CompleteResponse, error)
}

func (d *dynamicCompleter) Stream(ctx context.Context, params CompleteParams) (*StreamIter, error) {
	deltas, resp, err := d.fn(params.Messages)
	if err != nil {
		return nil, err
	}
	return NewStreamIter(deltas, resp, nil), nil
}

// blockingCompleter blocks in Stream until the context is cancelled.
type blockingCompleter struct{}

func (b *blockingCompleter) Stream(ctx context.Context, _ CompleteParams) (*StreamIter, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}
