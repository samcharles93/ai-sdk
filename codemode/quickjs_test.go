package codemode

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// The memory cap is the property goja could not provide: a script that
// allocates past its budget fails with a script-visible error and the host
// process survives.
func TestQuickjsMemoryLimitStopsRunawayAllocation(t *testing.T) {
	s := New(nil, Config{MemoryBytes: 16 << 20, Timeout: 10 * time.Second})
	res, err := s.Execute(context.Background(), `return "x".repeat(64 << 20);`, ExecOptions{})
	if err != nil {
		t.Fatalf("transport error: %v", err)
	}
	if res.OK {
		t.Fatal("over-budget allocation should fail the script")
	}
	if res.Error == nil || !strings.Contains(res.Error.Message, "out of memory") {
		t.Fatalf("want an out-of-memory script error, got %+v", res.Error)
	}
	// The host survives: the next script runs fine.
	res2, err := s.Execute(context.Background(), `return 1 + 1;`, ExecOptions{})
	if err != nil || !res2.OK || res2.Value != int64(2) {
		t.Fatalf("sandbox should still work after an OOM: %v %+v", err, res2.Error)
	}
}

func TestQuickjsDeadlineIsWallClock(t *testing.T) {
	s := New(nil, Config{Timeout: 150 * time.Millisecond})
	start := time.Now()
	res, _ := s.Execute(context.Background(), `while (true) {}`, ExecOptions{})
	if res.Error == nil || res.Error.Kind != ErrorKindTimeout {
		t.Fatalf("want a timeout, got %+v", res.Error)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("wall-clock deadline took %s to fire", elapsed)
	}
}

// TestEngineParity runs the same scripts through both engines and expects the
// same outcome, so the engine swap cannot silently change behaviour.
func TestEngineParity(t *testing.T) {
	scripts := map[string]string{
		"return value":   `return {a: 1, b: [1, 2, 3]};`,
		"text and value": `text("hello"); return 42;`,
		"throw":          `throw new Error("nope");`,
		"shadow globals": "const tools = 1; return tools;",
		"store":          `store("k", {v: 1}); return load("k");`,
		"search":         `return searchTools("read", {limit: 3}).length >= 0;`,
	}
	tools := []ToolSpec{echoTool("echo", 0)}
	for name, script := range scripts {
		t.Run(name, func(t *testing.T) {
			q := runScript(t, tools, Config{}, script)
			g, err := NewWithEngine(tools, Config{}, GojaEngine).Execute(context.Background(), script, ExecOptions{})
			if err != nil {
				t.Fatalf("goja transport error: %v", err)
			}
			if q.OK != g.OK {
				t.Fatalf("OK mismatch: quickjs=%v (%+v) goja=%v (%+v)", q.OK, q.Error, g.OK, g.Error)
			}
			if q.OK && q.Values() != g.Values() {
				t.Fatalf("value mismatch: quickjs=%q goja=%q", q.Values(), g.Values())
			}
			if !q.OK && (q.Error == nil || g.Error == nil || q.Error.Kind != g.Error.Kind) {
				t.Fatalf("error kind mismatch: quickjs=%+v goja=%+v", q.Error, g.Error)
			}
		})
	}
}

func BenchmarkExecuteQuickjs(b *testing.B) {
	s := New(nil, Config{})
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := s.Execute(context.Background(), `return 1 + 1;`, ExecOptions{})
		if err != nil || !res.OK {
			b.Fatalf("execute: %v %v", res.Error, err)
		}
	}
}

func BenchmarkExecuteGoja(b *testing.B) {
	s := NewWithEngine(nil, Config{}, GojaEngine)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := s.Execute(context.Background(), `return 1 + 1;`, ExecOptions{})
		if err != nil || !res.OK {
			b.Fatalf("execute: %v %v", res.Error, err)
		}
	}
}

// TestQuickjsConcurrentExecutions guards against shared wazero runtime
// collisions on the "env" host module when multiple scripts run concurrently.
func TestQuickjsConcurrentExecutions(t *testing.T) {
	const workers = 4
	s := New([]ToolSpec{echoTool("echo", 10*time.Millisecond)}, Config{Executions: workers})

	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, workers)

	for i := range workers {
		wg.Go(func() {
			<-start
			script := fmt.Sprintf(`return await tools.echo(%d);`, i)
			res, err := s.Execute(context.Background(), script, ExecOptions{})
			if err != nil {
				errs <- fmt.Errorf("worker %d transport error: %w", i, err)
				return
			}
			if !res.OK {
				errs <- fmt.Errorf("worker %d script error: %v", i, res.Error)
				return
			}
			want := fmt.Sprintf("%d", i)
			if res.Values() != want {
				errs <- fmt.Errorf("worker %d value = %q, want %q", i, res.Values(), want)
			}
		})
	}

	close(start)
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Error(err)
	}
}

// TestQuickjsCancellationMidTool guards against cancelling an execution while
// a tool is running or queued stalling for JoinGrace and misreporting Leaked.
func TestQuickjsCancellationMidTool(t *testing.T) {
	// Warm the compilation cache so timing assertions measure cancellation,
	// not first-time wasm compilation.
	if res, err := New(nil, Config{}).Execute(context.Background(), `return 1;`, ExecOptions{}); err != nil || !res.OK {
		t.Fatalf("warmup failed: %v %v", err, res.Error)
	}

	t.Run("responsive tool exits promptly without leaking", func(t *testing.T) {
		started := make(chan struct{}, 1)
		tool := ToolSpec{
			Name: "wait",
			Execute: func(ctx context.Context, _ json.RawMessage) (any, error) {
				select {
				case started <- struct{}{}:
				default:
				}
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}
		s := New([]ToolSpec{tool}, Config{
			Timeout:        30 * time.Second,
			JoinGrace:      2 * time.Second,
			MaxConcurrency: 1,
		})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		go func() {
			<-started
			cancel()
		}()

		start := time.Now()
		res, err := s.Execute(ctx, `return await Promise.all([tools.wait(1), tools.wait(2)]);`, ExecOptions{})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("transport error: %v", err)
		}
		if res.OK || res.Error == nil || res.Error.Kind != ErrorKindAborted {
			t.Fatalf("want aborted error, got OK=%v err=%+v", res.OK, res.Error)
		}
		if elapsed >= 500*time.Millisecond {
			t.Fatalf("cancellation stalled for %s (JoinGrace=2s)", elapsed)
		}
		if got := s.Stats().Leaked; got != 0 {
			t.Fatalf("want Leaked=0, got %d", got)
		}
		deadline := time.Now().Add(500 * time.Millisecond)
		for s.Stats().Live != 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if got := s.Stats().Live; got != 0 {
			t.Fatalf("want Live=0 after settlement, got %d", got)
		}
	})

	t.Run("tool self-cancelling execution ctx exits promptly", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		tool := ToolSpec{
			Name: "abort",
			Execute: func(ctx context.Context, _ json.RawMessage) (any, error) {
				cancel()
				return nil, ctx.Err()
			},
		}
		s := New([]ToolSpec{tool}, Config{
			Timeout:   30 * time.Second,
			JoinGrace: 2 * time.Second,
		})

		start := time.Now()
		res, err := s.Execute(ctx, `return await tools.abort();`, ExecOptions{})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("transport error: %v", err)
		}
		if res.OK || res.Error == nil || res.Error.Kind != ErrorKindAborted {
			t.Fatalf("want aborted error, got OK=%v err=%+v", res.OK, res.Error)
		}
		if elapsed >= 500*time.Millisecond {
			t.Fatalf("self-cancellation stalled for %s (JoinGrace=2s)", elapsed)
		}
		if got := s.Stats().Leaked; got != 0 {
			t.Fatalf("want Leaked=0, got %d", got)
		}
		deadline := time.Now().Add(500 * time.Millisecond)
		for s.Stats().Live != 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if got := s.Stats().Live; got != 0 {
			t.Fatalf("want Live=0 after settlement, got %d", got)
		}
	})

	t.Run("wedged tool respects JoinGrace and reports Leaked", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		defer close(release)

		tool := ToolSpec{
			Name: "wedged",
			Execute: func(context.Context, json.RawMessage) (any, error) {
				close(started)
				<-release
				return "done", nil
			},
		}
		const grace = 100 * time.Millisecond
		s := New([]ToolSpec{tool}, Config{
			Timeout:   30 * time.Second,
			JoinGrace: grace,
		})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		go func() {
			<-started
			cancel()
		}()

		start := time.Now()
		res, err := s.Execute(ctx, `return await tools.wedged();`, ExecOptions{})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("transport error: %v", err)
		}
		if res.OK || res.Error == nil || res.Error.Kind != ErrorKindAborted {
			t.Fatalf("want aborted error, got OK=%v err=%+v", res.OK, res.Error)
		}
		if elapsed < grace {
			t.Fatalf("returned before JoinGrace (%s < %s)", elapsed, grace)
		}
		if got := s.Stats().Leaked; got != 1 {
			t.Fatalf("want Leaked=1, got %d", got)
		}
		if got := s.Stats().Live; got != 1 {
			t.Fatalf("want Live=1 while wedged, got %d", got)
		}
	})
}
