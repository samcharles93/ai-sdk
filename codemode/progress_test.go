package codemode

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"testing"
	"time"
)

func TestExecuteReportsCallsAsTheyFinish(t *testing.T) {
	var mu sync.Mutex
	var seen []Call
	tools := []ToolSpec{
		echoTool("ok", 0),
		failTool("boom", errors.New("kaboom")),
	}

	res, err := New(tools, Config{Timeout: 10 * time.Second}).Execute(context.Background(), `
await tools.ok({ a: 1 });
try { await tools.boom(); } catch (e) {}
`, ExecOptions{OnCall: func(call Call) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, call)
	}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !res.OK {
		t.Fatalf("script failed: %v", res.Error)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 {
		t.Fatalf("want a progress report per call, got %d", len(seen))
	}
	statuses := []string{string(seen[0].Status), string(seen[1].Status)}
	sort.Strings(statuses)
	if statuses[0] != string(CallError) || statuses[1] != string(CallOK) {
		t.Fatalf("want one ok and one error report, got %v", statuses)
	}
	for _, call := range seen {
		if call.Name == "" {
			t.Fatalf("a progress report must name the tool: %+v", call)
		}
	}
}

// TestExecuteSurvivesPanickingProgressHook guards the coordinator: a frontend
// hook that panics must not take the process down mid-script.
func TestExecuteSurvivesPanickingProgressHook(t *testing.T) {
	res, err := New([]ToolSpec{echoTool("ok", 0)}, Config{Timeout: 10 * time.Second}).Execute(
		context.Background(),
		`return await tools.ok({});`,
		ExecOptions{OnCall: func(Call) { panic("frontend exploded") }},
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !res.OK {
		t.Fatalf("script should still succeed: %v", res.Error)
	}
}

// TestExecuteOnCallConcurrentFanOut checks the hook is called for every call
// of a parallel fan-out without losing or duplicating reports.
func TestExecuteOnCallConcurrentFanOut(t *testing.T) {
	var mu sync.Mutex
	count := 0
	res, err := New([]ToolSpec{echoTool("slow", 10*time.Millisecond)}, Config{Timeout: 10 * time.Second}).Execute(
		context.Background(),
		`return await Promise.all([tools.slow(1), tools.slow(2), tools.slow(3), tools.slow(4)]);`,
		ExecOptions{OnCall: func(Call) {
			mu.Lock()
			defer mu.Unlock()
			count++
		}},
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !res.OK {
		t.Fatalf("script failed: %v", res.Error)
	}
	mu.Lock()
	defer mu.Unlock()
	if count != 4 {
		t.Fatalf("want 4 progress reports, got %d", count)
	}
}

// TestExecuteOnCallMatchesResultCalls keeps the live stream and the final
// details in agreement: same calls, same outcomes.
func TestExecuteOnCallMatchesResultCalls(t *testing.T) {
	var mu sync.Mutex
	var streamed []Call
	res, err := New([]ToolSpec{echoTool("ok", 0)}, Config{Timeout: 10 * time.Second}).Execute(
		context.Background(),
		`await tools.ok({}); await tools.ok({});`,
		ExecOptions{OnCall: func(call Call) {
			mu.Lock()
			defer mu.Unlock()
			streamed = append(streamed, call)
		}},
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(streamed) != len(res.Calls) {
		t.Fatalf("streamed %d calls, result lists %d", len(streamed), len(res.Calls))
	}
	for i := range streamed {
		if streamed[i].Name != res.Calls[i].Name || streamed[i].Status != res.Calls[i].Status {
			t.Fatalf("report %d disagrees with the result: %+v vs %+v", i, streamed[i], res.Calls[i])
		}
	}
}

var _ = json.RawMessage(nil)
