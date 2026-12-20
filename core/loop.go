package core

import (
	"context"
	"encoding/json"
	"fmt"
)

func (s *Session) run(ctx context.Context, cfg Config) {
	defer close(s.done)
	defer close(s.events)

	chain := buildChain(cfg.Hooks)
	state := &SessionState{Config: &cfg}

	var totalIn, totalOut, totalTurns int

	finish := func(err error) {
		end := &SessionEnd{
			TotalInputTokens:  totalIn,
			TotalOutputTokens: totalOut,
			TotalTurns:        totalTurns,
			Err:               err,
		}
		s.mu.Lock()
		s.result = end
		s.mu.Unlock()
		_ = chain.SessionEnd(ctx, state, func() error { return nil })
		s.emit(ctx, end)
	}

	s.emit(ctx, &SessionStart{})
	if err := chain.SessionStart(ctx, state, func() error { return nil }); err != nil {
		finish(fmt.Errorf("hook SessionStart: %w", err))
		return
	}

	messages := []Message{
		{Role: RoleUser, Content: []ContentBlock{&TextBlock{Text: cfg.Prompt}}},
	}

	toolDefs := ToolDefs(cfg.Tools)

	for {
		if ctx.Err() != nil {
			finish(ctx.Err())
			return
		}

		req := &Request{
			SystemPrompt: cfg.SystemPrompt,
			Tools:        cfg.Tools,
			MaxTokens:    cfg.MaxTokens,
		}
		if err := chain.BeforePromptSubmit(ctx, req, func() error { return nil }); err != nil {
			finish(fmt.Errorf("hook BeforePromptSubmit: %w", err))
			return
		}

		iter, err := cfg.Completer.Stream(ctx, CompleteParams{
			Model:        cfg.Model,
			SystemPrompt: cfg.SystemPrompt,
			Messages:     messages,
			Tools:        toolDefs,
			MaxTokens:    cfg.MaxTokens,
		})
		if err != nil {
			finish(fmt.Errorf("stream: %w", err))
			return
		}

		for iter.Next() {
			switch d := iter.Value().(type) {
			case *StreamTextDelta:
				s.emit(ctx, &TextDelta{Text: d.Text})
			case *StreamThinkingDelta:
				s.emit(ctx, &ThinkingDelta{Text: d.Text})
			}
		}
		if err := iter.Err(); err != nil {
			finish(fmt.Errorf("stream: %w", err))
			return
		}

		resp := iter.Response()

		totalIn += resp.Usage.InputTokens
		totalOut += resp.Usage.OutputTokens

		if err := validateCompleteResponse(resp); err != nil {
			s.emit(ctx, &Error{Err: err})
			finish(err)
			return
		}

		messages = append(messages, AssistantMessage(resp))
		totalTurns++

		hookResp := &Response{
			StopReason: resp.StopReason,
			Usage:      resp.Usage,
		}
		if err := chain.AfterPromptSubmit(ctx, req, hookResp, func() error { return nil }); err != nil {
			finish(fmt.Errorf("hook AfterPromptSubmit: %w", err))
			return
		}

		s.emit(ctx, &TurnComplete{
			StopReason: resp.StopReason,
			Usage:      resp.Usage,
		})

		var toolCalls []*ToolCallBlock
		for _, block := range resp.Content {
			if tc, ok := block.(*ToolCallBlock); ok {
				toolCalls = append(toolCalls, tc)
			}
		}
		if len(toolCalls) == 0 {
			finish(nil)
			return
		}

		var toolResults []ContentBlock
		for _, tc := range toolCalls {
			s.emit(ctx, &ToolCallStart{
				ID:    tc.ID,
				Name:  tc.Name,
				Input: tc.Input,
			})

			hookCall := &ToolCall{ID: tc.ID, Name: tc.Name, Input: tc.Input}
			if err := chain.BeforeToolCall(ctx, hookCall, func() error { return nil }); err != nil {
				finish(fmt.Errorf("hook BeforeToolCall: %w", err))
				return
			}

			var output string
			var toolErr error
			if hookCall.Denied() {
				output = hookCall.DenyReason()
				toolErr = fmt.Errorf("denied: %s", hookCall.DenyReason())
			} else {
				output, toolErr = ExecuteTool(ctx, cfg.Tools, tc.Name, tc.Input)
			}

			hookResult := &ToolResult{ID: tc.ID, Output: output, Err: toolErr}
			if err := chain.AfterToolCall(ctx, hookCall, hookResult, func() error { return nil }); err != nil {
				finish(fmt.Errorf("hook AfterToolCall: %w", err))
				return
			}

			s.emit(ctx, &ToolCallResult{
				ID:     tc.ID,
				Output: hookResult.Output,
				Err:    hookResult.Err,
			})

			isErr := hookResult.Err != nil
			resultOutput := hookResult.Output
			if isErr {
				resultOutput = hookResult.Err.Error()
			}
			toolResults = append(toolResults, &ToolResultBlock{
				ID:      tc.ID,
				Output:  resultOutput,
				IsError: isErr,
			})
		}

		messages = append(messages, Message{Role: RoleUser, Content: toolResults})

		s.drainUserMessages(&messages)
	}
}

func (s *Session) emit(ctx context.Context, evt Event) {
	select {
	case s.events <- evt:
	case <-ctx.Done():
	}
}

func ExecuteTool(ctx context.Context, tools []Tool, name string, input json.RawMessage) (string, error) {
	for _, t := range tools {
		if t.Name() == name {
			return t.Execute(ctx, input)
		}
	}
	return "", fmt.Errorf("unknown tool: %s", name)
}

func ToolDefs(tools []Tool) []ToolDef {
	if len(tools) == 0 {
		return nil
	}
	defs := make([]ToolDef, len(tools))
	for i, t := range tools {
		defs[i] = ToolDef{
			Name:        t.Name(),
			Description: t.Description(),
			Schema:      t.Schema(),
		}
	}
	return defs
}

func (s *Session) drainUserMessages(messages *[]Message) {
	for {
		select {
		case msg := <-s.userCh:
			*messages = append(*messages, Message{
				Role:    RoleUser,
				Content: []ContentBlock{&TextBlock{Text: msg}},
			})
		default:
			return
		}
	}
}
