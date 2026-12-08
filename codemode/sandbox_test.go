package codemode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// echoTool returns a tool that resolves with its arguments, after an optional
// delay, so tests can exercise fan-out.
func echoTool(name string, delay time.Duration) ToolSpec {
	return ToolSpec{
		Name:        name,
		Description: "Echo " + name,
		Execute: func(ctx context.Context, args json.RawMessage) (any, error) {
			if delay > 0 {
				select {
				case <-time.After(delay):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return string(args), nil
		},
	}
}

func failTool(name string, err error) ToolSpec {
	return ToolSpec{
		Name:        name,
		Description: "Fail " + name,
		Execute: func(context.Context, json.RawMessage) (any, error) {
			return nil, err
		},
	}
}

func runScript(t *testing.T, tools []ToolSpec, cfg Config, script string) Result {
	t.Helper()
	res, err := New(tools, cfg).Execute(context.Background(), script, ExecOptions{})
	if err != nil {
		t.Fatalf("Execute returned a transport error: %v", err)
	}
	return res
}

func TestExecuteFanOutRunsInParallel(t *testing.T) {
	tools := []ToolSpec{echoTool("slow", 100*time.Millisecond)}
	res := runScript(t, tools, Config{}, `return await Promise.all([tools.slow(1), tools.slow(2), tools.slow(3)]);`)

	if !res.OK {
		t.Fatalf("script failed: %v", res.Error)
	}
	if len(res.Calls) != 3 {
		t.Fatalf("want 3 calls, got %d", len(res.Calls))
	}
	// Three 100ms calls in parallel must finish in one window, not three.
	if res.Duration > 250*time.Millisecond {
		t.Fatalf("calls did not run in parallel: %s", res.Duration)
	}
}

func TestExecuteTimeoutInterruptsBusyLoop(t *testing.T) {
	for name, script := range map[string]string{
		"sync spin":  `while (true) {}`,
		"await spin": `while (true) await null`,
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			res := runScript(t, nil, Config{Timeout: 200 * time.Millisecond}, script)
			if res.OK {
				t.Fatal("script should have timed out")
			}
			if res.Error == nil || res.Error.Kind != ErrorKindTimeout {
				t.Fatalf("want a timeout error, got %v", res.Error)
			}
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Fatalf("deadline took %s to take effect", elapsed)
			}
		})
	}
}

func TestExecuteDeepRecursionIsAnError(t *testing.T) {
	done := make(chan Result, 1)
	go func() {
		done <- runScript(t, nil, Config{Timeout: 5 * time.Second, MaxCallStack: 256}, `function f(){ return f() } f()`)
	}()
	select {
	case res := <-done:
		if res.OK {
			t.Fatal("recursion should have failed")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("deep recursion hung instead of raising a stack overflow")
	}
}

func TestExecuteToolErrorIsCatchable(t *testing.T) {
	tools := []ToolSpec{echoTool("ok", 0), failTool("boom", errors.New("kaboom"))}
	res := runScript(t, tools, Config{}, `
let caught = "";
try { await tools.boom(); } catch (e) { caught = e.message; }
const settled = await Promise.allSettled([tools.ok("a"), tools.boom()]);
return { caught, statuses: settled.map(s => s.status) };
`)
	if !res.OK {
		t.Fatalf("script failed: %v", res.Error)
	}
	got := fmt.Sprint(res.Value)
	if !strings.Contains(got, "kaboom") {
		t.Fatalf("caught message missing: %s", got)
	}
	if !strings.Contains(got, "fulfilled") || !strings.Contains(got, "rejected") {
		t.Fatalf("allSettled statuses missing: %s", got)
	}
}

func TestExecuteCancellation(t *testing.T) {
	tools := []ToolSpec{echoTool("slow", 5*time.Second)}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()

	res, err := New(tools, Config{Timeout: 30 * time.Second}).Execute(ctx, `await tools.slow()`, ExecOptions{})
	if err != nil {
		t.Fatalf("unexpected transport error: %v", err)
	}
	if res.OK {
		t.Fatal("cancelled script should not report success")
	}
	if res.Error == nil || res.Error.Kind != ErrorKindAborted {
		t.Fatalf("want an aborted error, got %v", res.Error)
	}
	if len(res.Calls) != 1 || res.Calls[0].Status != CallCancelled {
		t.Fatalf("want the in-flight call cancelled, got %+v", res.Calls)
	}
}

func TestExecuteCallCap(t *testing.T) {
	tools := []ToolSpec{echoTool("echo", 0)}
	res := runScript(t, tools, Config{MaxCalls: 2}, `
let failures = 0;
for (let i = 0; i < 5; i++) {
  try { await tools.echo(i); } catch (e) { failures++; }
}
return failures;
`)
	if !res.OK {
		t.Fatalf("script failed: %v", res.Error)
	}
	if res.Value != int64(3) && res.Value != 3 {
		t.Fatalf("want 3 refused calls, got %v", res.Value)
	}
	if len(res.Calls) != 2 {
		t.Fatalf("want 2 recorded calls, got %d", len(res.Calls))
	}
}

func TestExecuteOutputCaps(t *testing.T) {
	res := runScript(t, nil, Config{MaxOutputItems: 3}, `
for (let i = 0; i < 10; i++) text(i);
`)
	if res.OK {
		t.Fatal("script should have failed at the item cap")
	}
	if len(res.Output) != 3 {
		t.Fatalf("want 3 output items kept, got %d", len(res.Output))
	}
	if res.Error == nil || res.Error.Name != "RangeError" {
		t.Fatalf("want a RangeError, got %+v", res.Error)
	}
}

func TestExecuteOutputOrderAndConsole(t *testing.T) {
	res := runScript(t, nil, Config{}, `
text("first");
console.log("logged", 2);
text("second");
return "returned";
`)
	if !res.OK {
		t.Fatalf("script failed: %v", res.Error)
	}
	text, truncated := res.Format(1000)
	if truncated {
		t.Fatal("small output should not be truncated")
	}
	for _, want := range []string{
		"Script completed in",
		"==> text 1/3 <==",
		"first",
		"==> text 2/3 <==",
		"second",
		"==> text 3/3 <==",
		"returned",
		"<console_output>",
		"logged 2",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("formatted output missing %q:\n%s", want, text)
		}
	}
	if strings.Index(text, "logged 2") < strings.Index(text, "returned") {
		t.Fatal("console output should follow the script output")
	}
}

func TestExecuteExitKeepsOutput(t *testing.T) {
	res := runScript(t, nil, Config{}, `
text("before exit");
exit();
text("after exit");
`)
	if !res.OK {
		t.Fatalf("exit should end the script successfully: %v", res.Error)
	}
	if len(res.Output) != 1 || res.Output[0].Text != "before exit" {
		t.Fatalf("want only the pre-exit output, got %+v", res.Output)
	}
}

func TestExecuteToolNameForms(t *testing.T) {
	tools := []ToolSpec{echoTool("mcp__dev-radius__search", 0)}
	res := runScript(t, tools, Config{}, `
const a = await tools["mcp__dev-radius__search"]({ q: 1 });
const b = await tools.mcp__dev_radius__search({ q: 1 });
return [a, b];
`)
	if !res.OK {
		t.Fatalf("script failed: %v", res.Error)
	}
	if len(res.Calls) != 2 {
		t.Fatalf("both name forms should reach the tool, got %d calls", len(res.Calls))
	}
}

func TestExecuteDiscoveryGlobals(t *testing.T) {
	tools := []ToolSpec{
		{Name: "read", Description: "Read a file from disk"},
		{Name: "grep", Description: "Search file contents"},
	}
	res := runScript(t, tools, Config{}, `
const bySearch = searchTools("file", { limit: 5 }).map(t => t.name);
const described = describeTool("read");
const missing = describeTool("nope");
return {
  all: ALL_TOOLS.map(t => t.name),
  bySearch,
  describedName: described.name,
  hasDeclaration: described.declaration.includes("read(args:"),
  missingIsUndefined: missing === undefined,
};
`)
	if !res.OK {
		t.Fatalf("script failed: %v", res.Error)
	}
	got := fmt.Sprint(res.Value)
	for _, want := range []string{"read", "grep", "describedName:read", "hasDeclaration:true", "missingIsUndefined:true"} {
		if !strings.Contains(got, want) {
			t.Fatalf("discovery result missing %q: %s", want, got)
		}
	}
}

func TestExecuteStore(t *testing.T) {
	initial := map[string]json.RawMessage{"counter": json.RawMessage("1")}
	res, err := New(nil, Config{}).Execute(context.Background(), `
const n = (load("counter") ?? 0) + 1;
store("counter", n);
store("note", { text: "hi" });
store("gone", undefined);
return n;
`, ExecOptions{Store: initial})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !res.OK {
		t.Fatalf("script failed: %v", res.Error)
	}
	if res.StoreWrites == nil {
		t.Fatal("want store writes")
	}
	if got := string(res.StoreWrites.Set["counter"]); got != "2" {
		t.Fatalf("want counter=2, got %s", got)
	}
	if len(res.StoreWrites.Delete) != 0 {
		t.Fatalf("deleting a missing key should not record a delete: %+v", res.StoreWrites.Delete)
	}
}

func TestExecuteFailedScriptDropsStoreWrites(t *testing.T) {
	res := runScript(t, nil, Config{}, `
store("kept", 1);
throw new Error("boom");
`)
	if res.OK {
		t.Fatal("script should have failed")
	}
	if res.StoreWrites != nil {
		t.Fatalf("failed scripts must not report store writes: %+v", res.StoreWrites)
	}
}

func TestExecuteStoreValueCap(t *testing.T) {
	res := runScript(t, nil, Config{StoreValueChars: 16}, `store("big", "x".repeat(64)); return "unreachable";`)
	if res.OK {
		t.Fatal("over-cap store write should fail the script")
	}
	if res.Error == nil || res.Error.Name != "RangeError" {
		t.Fatalf("want a RangeError, got %+v", res.Error)
	}
}

func TestExecuteHasNoHostCapabilities(t *testing.T) {
	res := runScript(t, nil, Config{}, `
return ["require", "process", "fetch", "setTimeout", "setInterval", "WebAssembly", "Deno", "Bun", "XMLHttpRequest"]
  .filter(name => typeof globalThis[name] !== "undefined");
`)
	if !res.OK {
		t.Fatalf("script failed: %v", res.Error)
	}
	if got := fmt.Sprint(res.Value); got != "[]" {
		t.Fatalf("sandbox leaked host capabilities: %s", got)
	}
}

func TestExecuteRejectsBadSource(t *testing.T) {
	for name, script := range map[string]string{
		"empty":         "   ",
		"bad options":   `// @options: {oops}` + "\nreturn 1;",
		"unknown field": `// @options: {"nope": 1}` + "\nreturn 1;",
		"only options":  `// @options: {"timeout_ms": 1000}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := New(nil, Config{}).Execute(context.Background(), script, ExecOptions{}); err == nil {
				t.Fatal("want a source error")
			}
		})
	}
}

func TestExecuteOversizeScript(t *testing.T) {
	if _, err := New(nil, Config{MaxScriptBytes: 16}).Execute(context.Background(), `return "0123456789012345678901";`, ExecOptions{}); err == nil {
		t.Fatal("want a size error")
	}
}

func TestFormatTruncatesOnBudget(t *testing.T) {
	res := runScript(t, nil, Config{}, `return "x".repeat(4000);`)
	if !res.OK {
		t.Fatalf("script failed: %v", res.Error)
	}
	text, truncated := res.Format(50)
	if !truncated {
		t.Fatal("want truncation")
	}
	if !strings.Contains(text, "characters omitted") {
		t.Fatalf("want an omission marker:\n%s", text)
	}
	if len(text) > 50*4+200 {
		t.Fatalf("truncated output is too long: %d bytes", len(text))
	}
}

func TestExecuteScriptMayShadowGlobals(t *testing.T) {
	// The prelude installs globals on globalThis, never as wrapper parameters,
	// so a script that redeclares them with const/let must parse and run.
	res := runScript(t, nil, Config{}, `
const tools = 1;
let console = "x";
const text = 2;
return [tools, console, text].join(",");
`)
	if !res.OK {
		t.Fatalf("script failed: %v", res.Error)
	}
	if got := res.Values(); got != "1,x,2" {
		t.Fatalf("want local bindings to win, got %q", got)
	}
}

func TestExecuteOptionsLineOffFirstLineFailsBeforeVM(t *testing.T) {
	called := false
	tools := []ToolSpec{{
		Name: "probe",
		Execute: func(context.Context, json.RawMessage) (any, error) {
			called = true
			return nil, nil
		},
	}}
	_, err := New(tools, Config{}).Execute(context.Background(), "\n// @options: {\"timeout_ms\": 5000}\nreturn tools.probe();", ExecOptions{})
	if err == nil {
		t.Fatal("want a source error for an options line on line 2")
	}
	if called {
		t.Fatal("VM must not start when the options line is rejected")
	}
}

func TestAdmissionCountsLiveWorkers(t *testing.T) {
	release := make(chan struct{})
	// The tool ignores its context, like a non-interruptible built-in: the
	// worker stays wedged until release closes.
	block := ToolSpec{
		Name: "block",
		Execute: func(context.Context, json.RawMessage) (any, error) {
			<-release
			return "done", nil
		},
	}
	cfg := Config{Executions: 1, AdmissionWait: 300 * time.Millisecond, JoinGrace: 50 * time.Millisecond, Timeout: 200 * time.Millisecond}
	s := New([]ToolSpec{block}, cfg)

	// First script blocks inside the tool; its deadline expires but the worker
	// only exits when the tool returns, so the slot stays held.
	r1, err := s.Execute(context.Background(), `return await tools.block();`, ExecOptions{})
	if err != nil {
		t.Fatalf("first execute: %v", err)
	}
	if r1.OK {
		t.Fatal("first script should have timed out")
	}
	if got := s.Stats().Live; got != 1 {
		t.Fatalf("leaked worker must keep its slot: Live=%d", got)
	}
	if got := s.Stats().Leaked; got != 1 {
		t.Fatalf("want 1 leaked worker counted, got %d", got)
	}

	// At the cap, a second script queues for AdmissionWait then fails with an
	// explicit capacity error rather than hanging or growing without bound.
	_, err = s.Execute(context.Background(), `return 1;`, ExecOptions{})
	if !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("want ErrNoCapacity, got %v", err)
	}

	// Once the wedged worker exits, the slot frees.
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for s.Stats().Live != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := s.Stats().Live; got != 0 {
		t.Fatalf("slot not released after worker exit: Live=%d", got)
	}
	r2, err := s.Execute(context.Background(), `return 1;`, ExecOptions{})
	if err != nil || !r2.OK {
		t.Fatalf("sandbox should accept work again: %v %v", r2, err)
	}
}

func TestAdmissionWaitEnvOverride(t *testing.T) {
	t.Setenv("AI_SDK_CODEMODE_MAX_WORKERS", "7")
	s := New(nil, Config{})
	if got := s.Config().Executions; got != 7 {
		t.Fatalf("env override not applied: Executions=%d", got)
	}
}

func BenchmarkManyTextCalls(b *testing.B) {
	s := New(nil, Config{MaxOutputItems: 0, MaxOutputChars: 0})
	script := `for (let i = 0; i < 100000; i++) text("x");`
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := s.Execute(context.Background(), script, ExecOptions{})
		if err != nil || !res.OK {
			b.Fatalf("execute: %v %v", res.Error, err)
		}
	}
}

func TestNonFiniteNumbersRender(t *testing.T) {
	res := runScript(t, nil, Config{}, `
text(NaN);
console.log(Infinity, -Infinity);
return NaN;
`)
	if !res.OK {
		t.Fatalf("script failed: %v", res.Error)
	}
	out := res.Render()
	for _, want := range []string{"NaN", "Infinity", "-Infinity"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output should contain %q, not null:\n%s", want, out)
		}
	}
	if strings.Contains(out, "null") && !strings.Contains(res.Values(), "NaN") {
		t.Fatalf("NaN rendered as null: %q", res.Values())
	}
}

func TestThrownNonErrorRendersValue(t *testing.T) {
	res := runScript(t, nil, Config{}, `throw {value: -Infinity};`)
	if res.OK || res.Error == nil {
		t.Fatal("want a script error")
	}
	if !strings.Contains(res.Error.Message, "-Infinity") {
		t.Fatalf("thrown non-Error should print its own form, got %q", res.Error.Message)
	}
}

// TestCallIndexDeterministicOrder guards that ToolSpec.Execute receives the
// deterministic JS call-start index on ctx even under concurrent Promise.all
// with reversed completion delays, and that CallIndex returns (0, false) on
// contexts outside a tool call.
func TestCallIndexDeterministicOrder(t *testing.T) {
	if idx, ok := CallIndex(context.Background()); ok || idx != 0 {
		t.Fatalf("CallIndex(Background) = (%d, %v), want (0, false)", idx, ok)
	}

	type fetchArgs struct {
		ID      string `json:"id"`
		DelayMS int    `json:"delayMs"`
	}
	fetchTool := ToolSpec{
		Name: "fetch",
		Execute: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var a fetchArgs
			if err := json.Unmarshal(raw, &a); err != nil {
				return nil, err
			}
			if a.DelayMS > 0 {
				select {
				case <-time.After(time.Duration(a.DelayMS) * time.Millisecond):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			idx, ok := CallIndex(ctx)
			return map[string]any{"id": a.ID, "idx": idx, "ok": ok}, nil
		},
	}

	script := `return await Promise.all([
		tools.fetch({id: "a", delayMs: 60}),
		tools.fetch({id: "b", delayMs: 40}),
		tools.fetch({id: "c", delayMs: 20}),
		tools.fetch({id: "d", delayMs: 0}),
	]);`

	engines := map[string]Engine{
		"quickjs": newDefaultEngine(),
		"goja":    GojaEngine,
	}
	for name, engine := range engines {
		t.Run(name, func(t *testing.T) {
			s := NewWithEngine([]ToolSpec{fetchTool}, Config{MaxConcurrency: 4}, engine)
			res, err := s.Execute(context.Background(), script, ExecOptions{})
			if err != nil {
				t.Fatalf("transport error: %v", err)
			}
			if !res.OK {
				t.Fatalf("script failed: %v", res.Error)
			}
			raw, err := json.Marshal(res.Value)
			if err != nil {
				t.Fatalf("marshal result: %v", err)
			}
			var got []struct {
				ID  string `json:"id"`
				Idx int    `json:"idx"`
				OK  bool   `json:"ok"`
			}
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatalf("unmarshal result %s: %v", raw, err)
			}
			wantIDs := []string{"a", "b", "c", "d"}
			if len(got) != len(wantIDs) {
				t.Fatalf("got %d results, want %d: %s", len(got), len(wantIDs), raw)
			}
			for i, item := range got {
				if !item.OK || item.ID != wantIDs[i] || item.Idx != i {
					t.Errorf("result[%d] = %+v, want {ID:%q Idx:%d OK:true}", i, item, wantIDs[i], i)
				}
			}
		})
	}
}
