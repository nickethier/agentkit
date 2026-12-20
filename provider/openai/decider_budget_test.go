package openai

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/nickethier/agentkit/core"
)

func TestDecisionTimeoutIncludesPreparation(t *testing.T) {
	in := core.DecisionInput{
		State: json.RawMessage(`"` + strings.Repeat("x", 16<<20) + `"`),
		Questions: map[string]core.DecisionQuestion{
			"q": &core.NoulQuestion{Instructions: json.RawMessage(`"synthetic"`)},
		},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()
	d, err := NewDecider("test-key", DeciderOptions{Model: "synthetic", BaseURL: server.URL, Timeout: 5 * time.Millisecond, MaxAttempts: 1, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	var connections atomic.Int64
	ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{GetConn: func(string) { connections.Add(1) }})
	_, err = d.Decide(ctx, in)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("preparation exceeded budget: got %v, want deadline", err)
	}
	if got := connections.Load(); got != 0 {
		t.Fatalf("transport began after preparation exhausted budget: %d connections", got)
	}
}

func TestDecisionRetryRefusedAndPipe(t *testing.T) {
	for _, tc := range []struct {
		name string
		code syscall.Errno
		op   string
	}{
		{"refused", syscall.ECONNREFUSED, "dial"},
		{"pipe", syscall.EPIPE, "write"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !decisionRetryTransport(tc.code) {
				t.Fatalf("%s must retry", tc.name)
			}
			wrapped := &url.Error{Op: "Post", URL: "http://synthetic.invalid/responses", Err: &net.OpError{Op: tc.op, Net: "tcp", Err: &os.SyscallError{Syscall: tc.op, Err: tc.code}}}
			if !decisionRetryTransport(wrapped) {
				t.Fatalf("wrapped %s must retry", tc.name)
			}
		})
	}
}

func TestDecisionRefusedUsesAttemptBudget(t *testing.T) {
	var dials atomic.Int64
	transport := &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		dials.Add(1)
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}}
	defer transport.CloseIdleConnections()
	// Port zero cannot identify a listening service.
	d, err := NewDecider("test-key", DeciderOptions{Model: "synthetic", BaseURL: "http://127.0.0.1:0", Timeout: 3 * time.Second, MaxAttempts: 3, HTTPClient: &http.Client{Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}
	in, _, _ := loadDecisionCase(t)
	result, err := d.Decide(context.Background(), in)
	assertDecisionFailure(t, result, err, "transport", nil)
	if got := dials.Load(); got != 3 {
		t.Fatalf("connection refusal used %d attempts, want 3", got)
	}
}

func TestDecisionBackoffBounds(t *testing.T) {
	for _, tc := range []struct {
		name    string
		attempt int
		upper   bool
		draw    int64
		want    time.Duration
	}{
		{"first-zero", 1, false, 0, 0},
		{"first-middle", 1, false, 50000000, 50 * time.Millisecond},
		{"first-upper", 1, true, 0, 100 * time.Millisecond},
		{"second-zero", 2, false, 0, 0},
		{"second-middle", 2, false, 100000000, 100 * time.Millisecond},
		{"second-upper", 2, true, 0, 200 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			draw := func(bound int64) int64 {
				if tc.upper {
					return bound - 1
				}
				return tc.draw
			}
			if got := decisionBackoff(tc.attempt, draw); got != tc.want {
				t.Fatalf("backoff=%s, want %s", got, tc.want)
			}
		})
	}
}
