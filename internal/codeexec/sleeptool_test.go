package codeexec

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/nickethier/agentkit/core"
)

// sleepArgs is the input of the sleep test tool.
type sleepArgs struct {
	Ms    int    `json:"ms"`
	Value string `json:"value"`
}

// sleepTool returns {"echo": value} after ms milliseconds, or the context's
// error if it ends first. When cancelled is not nil it receives one value per
// call that the context ended.
func sleepTool(cancelled chan<- struct{}) core.Tool {
	return core.NewTool("sleep", "Sleep then echo.\nSecond line.", func(ctx context.Context, a sleepArgs) (string, error) {
		select {
		case <-time.After(time.Duration(a.Ms) * time.Millisecond):
			b, err := json.Marshal(map[string]string{"echo": a.Value})
			return string(b), err
		case <-ctx.Done():
			if cancelled != nil {
				cancelled <- struct{}{}
			}
			return "", ctx.Err()
		}
	})
}

// expiringContext is a context whose deadline passes when expire is called,
// so a test chooses the point at which the script times out instead of
// racing a real timer against the work that must happen first.
type expiringContext struct {
	context.Context
	done chan struct{}
	once sync.Once
}

func newExpiringContext() *expiringContext {
	return &expiringContext{Context: context.Background(), done: make(chan struct{})}
}

func (c *expiringContext) Done() <-chan struct{} { return c.done }

func (c *expiringContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func (c *expiringContext) expire() { c.once.Do(func() { close(c.done) }) }
