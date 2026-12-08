package codemode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/dop251/goja"
)

// preludeSource installs the two globals that need JavaScript rather than a Go
// function: exit(), which ends a script successfully by throwing a private
// sentinel, and the rejection handler that recognises that sentinel.
const preludeSource = `"use strict";
(function (g) {
	var EXIT = {};
	g.exit = function exit() { throw EXIT; };
	g.__cm_handle = function (reason) {
		if (reason === EXIT) { g.__cm_done(undefined); return; }
		g.__cm_fail(reason);
	};
})(globalThis);
`

// wrapScript turns a script into an async function body and attaches the
// success and rejection handlers. The body starts on line 2, so a stack frame
// line N in the script is line N+1 in the compiled source.
func wrapScript(code string) string {
	return "(async () => {\n" + code + "\n})().then(globalThis.__cm_done, globalThis.__cm_handle);"
}

// drainProgram is run after every tool result to let the VM process the promise
// reactions that result queued. An empty program is enough: goja drains its job
// queue whenever it returns from a top-level run.
var drainProgram = goja.MustCompile("drain.js", "", false)

// setGlobal installs a global on the VM. Setting a global only fails when the
// global object has been made read-only, which the sandbox never does, so a
// failure here is a programming error worth panicking on rather than ignoring.
func setGlobal(vm *goja.Runtime, name string, value any) {
	if err := vm.Set(name, value); err != nil {
		panic(fmt.Sprintf("codemode: installing global %q: %v", name, err))
	}
}

// install wires the script-facing globals onto the VM. Everything is a Go
// function except exit and the rejection handler, which the prelude adds.
func (r *run) install(ctx context.Context) {
	r.installOutput()
	r.installStore()
	r.installTools(ctx)
	r.installDiscovery()
	setGlobal(r.vm, "__cm_done", func(call goja.FunctionCall) goja.Value {
		r.done(call.Argument(0))
		return goja.Undefined()
	})
	setGlobal(r.vm, "__cm_fail", func(call goja.FunctionCall) goja.Value {
		r.failed(call.Argument(0))
		return goja.Undefined()
	})
}

// installOutput installs text() and console.*.
func (r *run) installOutput() {
	vm := r.vm
	setGlobal(vm, "text", func(call goja.FunctionCall) goja.Value {
		r.appendText(stringifyValue(vm, call.Argument(0)), false)
		return goja.Undefined()
	})

	console := vm.NewObject()
	for _, level := range []string{"log", "info", "warn", "error", "debug"} {
		if err := console.Set(level, func(call goja.FunctionCall) goja.Value {
			parts := make([]string, 0, len(call.Arguments))
			for _, arg := range call.Arguments {
				parts = append(parts, stringifyValue(vm, arg))
			}
			r.appendText(strings.Join(parts, " "), true)
			return goja.Undefined()
		}); err != nil {
			panic(fmt.Sprintf("codemode: installing console.%s: %v", level, err))
		}
	}
	setGlobal(vm, "console", console)
}

// installStore installs store(key, value) and load(key).
func (r *run) installStore() {
	vm := r.vm
	setGlobal(vm, "store", func(call goja.FunctionCall) goja.Value {
		key := call.Argument(0).String()
		if key == "" {
			panic(newJSError(vm, "TypeError", "store: key is required"))
		}
		value := call.Argument(1)
		if isAbsent(value) {
			r.store.remove(key)
			return goja.Undefined()
		}
		raw, err := json.Marshal(value.Export())
		if err != nil {
			panic(newJSError(vm, "TypeError", "store: value must be JSON-serialisable: "+err.Error()))
		}
		if err := r.store.set(key, raw); err != nil {
			panic(newJSError(vm, "RangeError", err.Error()))
		}
		return goja.Undefined()
	})
	setGlobal(vm, "load", func(call goja.FunctionCall) goja.Value {
		raw, ok := r.store.get(call.Argument(0).String())
		if !ok {
			return goja.Undefined()
		}
		var decoded any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			return goja.Undefined()
		}
		return vm.ToValue(decoded)
	})
}

// installTools installs the tools object. Each tool is reachable by its own
// name and by its identifier form, both pointing at the same function.
func (r *run) installTools(ctx context.Context) {
	vm := r.vm
	tools := vm.NewObject()
	for _, spec := range r.tools {
		fn := func(call goja.FunctionCall) goja.Value { return r.startCall(ctx, spec, call) }
		if err := tools.Set(spec.Name, fn); err != nil {
			panic(fmt.Sprintf("codemode: installing tool %q: %v", spec.Name, err))
		}
		if id := ToIdentifier(spec.Name); id != spec.Name {
			if err := tools.Set(id, fn); err != nil {
				panic(fmt.Sprintf("codemode: installing tool %q: %v", id, err))
			}
		}
	}
	setGlobal(vm, "tools", tools)
}

// installDiscovery installs ALL_TOOLS, searchTools and describeTool, so a
// script can find a tool the description doesn't list.
func (r *run) installDiscovery() {
	vm := r.vm
	all := make([]any, 0, len(r.tools))
	for _, spec := range r.tools {
		all = append(all, map[string]any{
			"name":        ToIdentifier(spec.Name),
			"description": spec.Description,
		})
	}
	setGlobal(vm, "ALL_TOOLS", vm.ToValue(all))

	setGlobal(vm, "searchTools", func(call goja.FunctionCall) goja.Value {
		return vm.ToValue(SearchTools(r.tools, call.Argument(0).String(), searchLimit(call.Argument(1))))
	})

	setGlobal(vm, "describeTool", func(call goja.FunctionCall) goja.Value {
		spec, ok := FindTool(r.tools, call.Argument(0).String())
		if !ok {
			return goja.Undefined()
		}
		return vm.ToValue(map[string]any{
			"name":        ToIdentifier(spec.Name),
			"description": spec.Description,
			"declaration": RenderToolDeclaration(spec),
		})
	})
}

// searchLimit reads the limit from searchTools' options object.
func searchLimit(opts goja.Value) int {
	const defaultSearchLimit = 8
	if isAbsent(opts) {
		return defaultSearchLimit
	}
	obj, ok := opts.(*goja.Object)
	if !ok {
		return defaultSearchLimit
	}
	if v := obj.Get("limit"); !isAbsent(v) {
		if n := int(v.ToInteger()); n > 0 {
			return n
		}
	}
	return defaultSearchLimit
}

// startCall turns a script's tool call into a promise and hands the work to a
// worker. Nothing here touches the VM from the worker goroutine: the result is
// posted back to the VM goroutine, which is the only one allowed to resolve a
// promise.
func (r *run) startCall(ctx context.Context, spec ToolSpec, call goja.FunctionCall) goja.Value {
	vm := r.vm
	idx, ok := r.recorder.begin(spec, r.sandbox.cfg.MaxCalls)
	if !ok {
		return r.rejectedCall(fmt.Sprintf(
			"codemode: tool call limit of %d reached for this script; return what you have instead of calling more tools",
			r.sandbox.cfg.MaxCalls,
		))
	}

	args, err := marshalArgs(call.Argument(0))
	if err != nil {
		r.finishCall(idx, CallError, 0, err.Error())
		return r.rejectedCall("codemode: arguments must be JSON-serialisable: " + err.Error())
	}

	promise, resolve, reject := vm.NewPromise()
	started := time.Now()

	r.toolWG.Add(1)
	go func() {
		defer r.toolWG.Done()
		select {
		case r.callSlots <- struct{}{}:
			defer func() { <-r.callSlots }()
		case <-ctx.Done():
			msg := "codemode: execution stopped before this call ran"
			r.finishCall(idx, CallCancelled, time.Since(started), msg)
			r.post(ctx, func() { _ = reject(newJSValue(vm, "Error", msg)) })
			return
		}

		value, execErr := runTool(ctx, spec, args)
		elapsed := time.Since(started)
		if execErr != nil {
			// A tool that failed because the execution is over reports as
			// cancelled, not as a tool error: the script never sees it.
			if ctx.Err() != nil {
				r.finishCall(idx, CallCancelled, elapsed, execErr.Error())
				return
			}
			r.finishCall(idx, CallError, elapsed, execErr.Error())
			msg := execErr.Error()
			r.post(ctx, func() { _ = reject(newJSValue(vm, "Error", msg)) })
			return
		}
		r.finishCall(idx, CallOK, elapsed, "")
		r.post(ctx, func() { _ = resolve(value) })
	}()

	return vm.ToValue(promise)
}

// runTool calls a tool, converting a panic into an error so one misbehaving
// tool can't take the coordinator down.
func runTool(ctx context.Context, spec ToolSpec, args json.RawMessage) (value any, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			value = nil
			err = fmt.Errorf("tool panicked: %v", rec)
		}
	}()
	return spec.Execute(ctx, args)
}

// finishCall records a call's outcome and reports it to the caller's progress
// hook, so a frontend can show nested calls as they happen instead of only
// when the script returns.
//
// Called from worker goroutines, so the hook must be safe for concurrent use.
// A panicking hook is contained: it must not take the coordinator down.
func (r *run) finishCall(idx int, status CallStatus, took time.Duration, errMsg string) {
	call, ok := r.recorder.complete(idx, status, took, errMsg)
	if !ok || r.opts.OnCall == nil {
		return
	}
	defer func() { _ = recover() }()
	r.opts.OnCall(call)
}

// post runs fn on the VM goroutine, unless the execution has already ended.
func (r *run) post(ctx context.Context, fn func()) {
	select {
	case r.jobs <- fn:
	case <-ctx.Done():
	case <-r.finished:
	}
}

// rejectedCall returns a promise rejected with a JS Error carrying msg, for
// failures the sandbox itself raises before a tool runs.
func (r *run) rejectedCall(msg string) goja.Value {
	promise, _, reject := r.vm.NewPromise()
	_ = reject(newJSValue(r.vm, "Error", msg))
	return r.vm.ToValue(promise)
}

// appendText adds a text item, enforcing the output caps.
func (r *run) appendText(text string, console bool) {
	cfg := r.sandbox.cfg
	if len(r.output) >= cfg.MaxOutputItems {
		r.fail(fmt.Sprintf("codemode: output reached the %d item limit", cfg.MaxOutputItems))
	}
	if r.outputLen+len(text) > cfg.MaxOutputChars {
		msg := fmt.Sprintf("codemode: output reached the %d character limit", cfg.MaxOutputChars)
		r.fail(msg + "; filter it or write it with a tool")
	}
	r.outputLen += len(text)
	r.output = append(r.output, OutputItem{Text: text, Console: console})
}

// fail throws a script-visible RangeError out of a Go function. Panicking with
// a goja Value is how a Go function throws in goja.
func (r *run) fail(msg string) {
	panic(newJSError(r.vm, "RangeError", msg))
}

// marshalArgs converts a script's argument value into JSON for the tool.
func marshalArgs(v goja.Value) (json.RawMessage, error) {
	if isAbsent(v) {
		return json.RawMessage("null"), nil
	}
	raw, err := json.Marshal(v.Export())
	if err != nil {
		return nil, err
	}
	return raw, nil
}

// isAbsent reports whether a JS value is missing, undefined or null.
func isAbsent(v goja.Value) bool {
	return v == nil || goja.IsUndefined(v) || goja.IsNull(v)
}

// stringifyValue renders a JS value for output text: strings as they are,
// everything else as JSON where possible and as its JS string form otherwise.
func stringifyValue(vm *goja.Runtime, v goja.Value) string {
	if v == nil || goja.IsUndefined(v) {
		return "undefined"
	}
	if goja.IsNull(v) {
		return "null"
	}
	if s, ok := v.Export().(string); ok {
		return s
	}
	// JSON has no representation for non-finite numbers and would render them
	// as null, which a model cannot tell apart from a missing value. Sanitise
	// them to their names before encoding.
	if raw, err := json.Marshal(sanitizeValue(v.Export())); err == nil {
		return string(raw)
	}
	return v.String()
}

// sanitizeValue replaces non-finite floats with their JS names so JSON
// encoding cannot turn them into null.
func sanitizeValue(v any) any {
	switch t := v.(type) {
	case float64:
		if math.IsNaN(t) {
			return "NaN"
		}
		if math.IsInf(t, 1) {
			return "Infinity"
		}
		if math.IsInf(t, -1) {
			return "-Infinity"
		}
		return t
	case map[string]any:
		for k, item := range t {
			t[k] = sanitizeValue(item)
		}
		return t
	case []any:
		for i, item := range t {
			t[i] = sanitizeValue(item)
		}
		return t
	default:
		return v
	}
}

// newJSError builds an error object of the named built-in type, for throwing
// from a Go function by panicking with it.
func newJSError(vm *goja.Runtime, name, msg string) goja.Value {
	return newJSValue(vm, name, msg)
}

// newJSValue constructs an instance of the named global built-in, falling back
// to a plain Error when the name isn't constructible.
func newJSValue(vm *goja.Runtime, name, msg string) goja.Value {
	if ctor, ok := goja.AssertConstructor(vm.Get(name)); ok {
		if obj, err := ctor(nil, vm.ToValue(msg)); err == nil && obj != nil {
			return obj
		}
	}
	return vm.NewGoError(errors.New(msg))
}
