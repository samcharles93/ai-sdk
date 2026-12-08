package codemode

import (
	"context"
	"strings"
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
