package codemode

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

// quickjs.wasm is vercel-labs/quickjs-wasi v3.6.2 (MIT, see
// quickjs-wasi.LICENSE), vendored with the maintainer's approval so the engine
// works without a network fetch at build or run time.
//
//go:embed quickjs.wasm
var quickjsWasm []byte

const qjsMaxStackSize = 512 * 1024

// quickjsEngine runs scripts on quickjs-wasi under wazero. Guest memory is
// capped with qjs_set_memory_limit, and the deadline is enforced by a
// wall-clock check inside the host_interrupt callback, so an infinite loop
// stops with InternalError: interrupted and an over-allocating script with
// InternalError: out of memory, catchable by the script.
type quickjsEngine struct{}

// qjsCache holds the process-wide wazero compilation cache warmed once with
// quickjs.wasm. Compiling 637 KB of wasm per execution costs ~200 ms, while
// sharing a single wazero.Runtime collides on the per-execution "env" host
// module; sharing only the compilation cache keeps each execution isolated
// without recompiling the module.
var qjsCache struct {
	once  sync.Once
	cache wazero.CompilationCache
	err   error
}

func (e *quickjsEngine) compilationCache() (wazero.CompilationCache, error) {
	qjsCache.once.Do(func() {
		cache := wazero.NewCompilationCache()
		ctx := context.Background()
		rt := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfig().WithCompilationCache(cache))
		_, err := rt.CompileModule(ctx, quickjsWasm)
		_ = rt.Close(ctx)
		if err != nil {
			_ = cache.Close(ctx)
			qjsCache.err = err
			return
		}
		qjsCache.cache = cache
	})
	return qjsCache.cache, qjsCache.err
}

func (e *quickjsEngine) execute(ctx context.Context, s *Sandbox, src Source, opts ExecOptions) Result {
	started := time.Now()
	cache, err := e.compilationCache()
	if err != nil {
		s.release()
		return Result{Duration: time.Since(started), Error: &ScriptError{Kind: ErrorKindSandbox, Message: "codemode: compile quickjs.wasm: " + err.Error()}}
	}
	r := newQjsRun(s, src, opts)
	r.ctx = ctx
	if d, ok := ctx.Deadline(); ok {
		r.deadline = d
	}
	vm, err := e.boot(ctx, cache, r)
	if err != nil {
		s.release()
		return Result{Duration: time.Since(started), Error: &ScriptError{Kind: ErrorKindSandbox, Message: err.Error()}}
	}
	r.vm = vm

	// The admission slot frees only after the VM has closed and every tool
	// worker has exited. Registered before vm.close() so LIFO order closes the
	// runtime first.
	defer func() {
		close(r.closed)
		switch {
		case r.toolsExited:
			s.release()
		case r.toolsDone != nil:
			go func() {
				<-r.toolsDone
				s.release()
			}()
		default:
			go func() {
				r.toolWG.Wait()
				s.release()
			}()
		}
	}()
	defer vm.close()

	for _, name := range []string{
		"__cm_text", "__cm_console", "__cm_store_set", "__cm_store_del", "__cm_store_get",
		"__cm_search", "__cm_describe", "__cm_tool", "__cm_done", "__cm_fail", "__cm_exit",
	} {
		vm.installHostFunc(name)
	}
	preludePtr, serr := vm.evalErr(qjsPrelude(r.preluedata()))
	if serr != nil {
		vm.free(preludePtr)
		return r.finish(ctx, started, serr)
	}
	vm.free(preludePtr)
	resPtr, serr := vm.evalErr(qjsWrapScript(src.Code))
	if serr != nil {
		vm.free(resPtr)
		return r.finish(ctx, started, serr)
	}
	vm.free(resPtr)

	for {
		if err := vm.drainJobs(); err != nil {
			return r.finish(ctx, started, err)
		}
		if r.isDone() {
			return r.finish(ctx, started, nil)
		}
		if ctx.Err() != nil {
			return r.abort(ctx, started)
		}
		select {
		case c := <-r.completions:
			vm.settle(r, c)
		case <-ctx.Done():
			return r.abort(ctx, started)
		}
	}
}

// abort waits up to JoinGrace for in-flight tool workers to exit after
// cancellation, counting the execution as leaked only if a worker outlives the
// grace period.
func (r *qjsRun) abort(ctx context.Context, started time.Time) Result {
	toolsDone := make(chan struct{})
	r.toolsDone = toolsDone
	go func() {
		r.toolWG.Wait()
		close(toolsDone)
	}()
	timer := time.NewTimer(r.sandbox.cfg.JoinGrace)
	defer timer.Stop()
	select {
	case <-toolsDone:
		r.toolsExited = true
	case <-timer.C:
		r.sandbox.leaked.Add(1)
	}
	return r.finish(ctx, started, qjsAbortError(ctx))
}

// qjsAbortError classifies a context end as timeout or cancellation.
func qjsAbortError(ctx context.Context) *ScriptError {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return &ScriptError{Kind: ErrorKindTimeout, Message: "script exceeded its deadline"}
	}
	return &ScriptError{Kind: ErrorKindAborted, Message: "script was cancelled"}
}

// qjsVM is one isolated wazero runtime with an instantiated quickjs.wasm module.
type qjsVM struct {
	rt   wazero.Runtime
	inst api.Module
	mem  api.Memory
	f    map[string]api.Function
}

func (e *quickjsEngine) boot(ctx context.Context, cache wazero.CompilationCache, r *qjsRun) (*qjsVM, error) {
	rt := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfig().WithCompilationCache(cache))
	cleanup := func() { _ = rt.Close(context.Background()) }
	if _, err := wasi_snapshot_preview1.Instantiate(ctx, rt); err != nil {
		cleanup()
		return nil, fmt.Errorf("codemode: instantiate wasi: %w", err)
	}
	i32 := api.ValueTypeI32
	// The six env.* imports the wasm declares. Only host_call and
	// host_interrupt do real work; the rest are stubs for features the sandbox
	// does not expose (modules, timezones, unhandled rejections).
	hostCall := api.GoModuleFunc(func(ctx context.Context, m api.Module, stack []uint64) {
		namePtr, nameLen := uint32(stack[0]), uint32(stack[1])
		argc, argvPtr := uint32(stack[3]), uint32(stack[4])
		name := readMem(m.Memory(), namePtr, nameLen)
		stack[0] = uint64(r.dispatchHost(name, m, argc, argvPtr))
	})
	stub := func(ret uint64) api.GoModuleFunc {
		return func(ctx context.Context, m api.Module, stack []uint64) { stack[0] = ret }
	}
	// The guest runtime polls host_interrupt while executing; returning 1 past
	// the deadline makes it throw InternalError: interrupted, even inside an
	// infinite loop.
	hostInterrupt := api.GoModuleFunc(func(ctx context.Context, m api.Module, stack []uint64) {
		if r.ctx.Err() != nil || (!r.deadline.IsZero() && time.Now().After(r.deadline)) {
			stack[0] = 1
			return
		}
		stack[0] = 0
	})
	if _, err := rt.NewHostModuleBuilder("env").
		NewFunctionBuilder().WithGoModuleFunction(hostCall, []api.ValueType{i32, i32, i32, i32, i32}, []api.ValueType{i32}).Export("host_call").
		NewFunctionBuilder().WithGoModuleFunction(hostInterrupt, []api.ValueType{}, []api.ValueType{i32}).Export("host_interrupt").
		NewFunctionBuilder().WithGoModuleFunction(stub(0), []api.ValueType{i32, i32}, []api.ValueType{i32}).Export("host_get_timezone_offset").
		NewFunctionBuilder().WithGoModuleFunction(stub(0), []api.ValueType{i32, i32}, []api.ValueType{i32}).Export("host_module_load").
		NewFunctionBuilder().WithGoModuleFunction(stub(0), []api.ValueType{i32, i32}, []api.ValueType{i32}).Export("host_module_normalize").
		NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(ctx context.Context, m api.Module, stack []uint64) {}), []api.ValueType{i32, i32, i32}, []api.ValueType{}).Export("host_promise_rejection").
		Instantiate(ctx); err != nil {
		cleanup()
		return nil, fmt.Errorf("codemode: build env module: %w", err)
	}
	inst, err := rt.InstantiateWithConfig(ctx, quickjsWasm, wazero.NewModuleConfig())
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("codemode: instantiate quickjs.wasm: %w", err)
	}
	vm := &qjsVM{rt: rt, inst: inst, mem: inst.ExportedMemory("memory"), f: map[string]api.Function{}}
	for _, name := range []string{
		"_initialize", "qjs_init", "qjs_set_memory_limit", "qjs_set_max_stack_size",
		"qjs_set_interrupt_handler", "qjs_eval", "qjs_get_exception", "qjs_is_exception",
		"qjs_is_job_pending", "qjs_execute_pending_job", "qjs_new_host_function",
		"qjs_new_promise", "qjs_call", "qjs_get_global", "qjs_set_prop_string",
		"qjs_get_prop_string", "qjs_new_string", "qjs_get_string_len", "qjs_free_cstring",
		"qjs_is_string", "qjs_is_bool", "qjs_get_bool", "qjs_is_number", "qjs_get_float64", "qjs_get_undefined", "qjs_dup_value",
		"qjs_free_value", "qjs_throw", "qjs_new_error", "wasm_malloc", "wasm_free",
	} {
		fn := inst.ExportedFunction(name)
		if fn == nil {
			cleanup()
			return nil, fmt.Errorf("codemode: quickjs.wasm export %q missing", name)
		}
		vm.f[name] = fn
	}
	ctx2 := context.Background()
	if _, err := vm.f["_initialize"].Call(ctx2); err != nil {
		cleanup()
		return nil, fmt.Errorf("codemode: WASI reactor init: %w", err)
	}
	if res, err := vm.f["qjs_init"].Call(ctx2); err != nil || res[0] != 0 {
		cleanup()
		return nil, fmt.Errorf("codemode: qjs_init failed: %v %w", res, err)
	}
	// Memory cap in bytes (i32 on wasm32) and stack cap; the interrupt handler
	// is enabled so host_interrupt is polled by the guest runtime.
	cfg := r.sandbox.cfg
	if _, err := vm.f["qjs_set_memory_limit"].Call(ctx2, uint64(uint32(cfg.MemoryBytes))); err != nil {
		cleanup()
		return nil, err
	}
	if _, err := vm.f["qjs_set_max_stack_size"].Call(ctx2, qjsMaxStackSize); err != nil {
		cleanup()
		return nil, err
	}
	if _, err := vm.f["qjs_set_interrupt_handler"].Call(ctx2, 1); err != nil {
		cleanup()
		return nil, err
	}
	return vm, nil
}

func (vm *qjsVM) close() {
	_ = vm.rt.Close(context.Background())
}

func (vm *qjsVM) call(name string, params ...uint64) (uint64, error) {
	res, err := vm.f[name].Call(context.Background(), params...)
	if err != nil {
		return 0, err
	}
	if len(res) == 0 {
		return 0, nil
	}
	return res[0], nil
}

// writeString copies s into guest memory and returns a guest string value.
// The returned pointer is a fresh reference the caller owns.
func (vm *qjsVM) newString(s string) uint32 {
	buf, err := vm.call("wasm_malloc", uint64(len(s)+1))
	if err != nil || buf == 0 {
		return uint32(vm.mustCall0("qjs_get_undefined"))
	}
	if !vm.mem.Write(uint32(buf), append([]byte(s), 0)) {
		return uint32(vm.mustCall0("qjs_get_undefined"))
	}
	ptr, err := vm.call("qjs_new_string", buf, uint64(len(s)))
	_, _ = vm.call("wasm_free", buf)
	if err != nil {
		return uint32(vm.mustCall0("qjs_get_undefined"))
	}
	return uint32(ptr)
}

func (vm *qjsVM) mustCall0(name string) uint64 {
	res, err := vm.f[name].Call(context.Background())
	if err != nil {
		panic(err)
	}
	return res[0]
}

// readString reads a guest string value as a Go string.
func (vm *qjsVM) readString(ptr uint32) string {
	if ptr == 0 || vm.mustCall1("qjs_is_string", uint64(ptr)) == 0 {
		return ""
	}
	lenOut, _ := vm.call("wasm_malloc", 4)
	cstr, err := vm.call("qjs_get_string_len", uint64(ptr), lenOut)
	if err != nil || cstr == 0 {
		_, _ = vm.call("wasm_free", lenOut)
		return ""
	}
	n, ok := vm.mem.ReadUint32Le(uint32(lenOut))
	if !ok {
		n = 0
	}
	b, ok := vm.mem.Read(uint32(cstr), n)
	s := string(b)
	_, _ = vm.call("qjs_free_cstring", cstr)
	_, _ = vm.call("wasm_free", lenOut)
	return s
}

func (vm *qjsVM) mustCall1(name string, p uint64) uint64 {
	res, err := vm.f[name].Call(context.Background(), p)
	if err != nil {
		panic(err)
	}
	return res[0]
}

func (vm *qjsVM) free(ptr uint32) {
	if ptr != 0 {
		_, _ = vm.call("qjs_free_value", uint64(ptr))
	}
}

// eval compiles and runs source, returning the result value pointer (an
// exception pointer when the script threw).
func (vm *qjsVM) eval(code string) (uint32, error) {
	codePtr, err := vm.call("wasm_malloc", uint64(len(code)+1))
	if err != nil {
		return 0, err
	}
	vm.mem.Write(uint32(codePtr), append([]byte(code), 0))
	fnPtr, _ := vm.call("wasm_malloc", uint64(len(defaultScriptSourceName)+1))
	vm.mem.Write(uint32(fnPtr), append([]byte(defaultScriptSourceName), 0))
	res, err := vm.call("qjs_eval", codePtr, uint64(len(code)), fnPtr, 0)
	_, _ = vm.call("wasm_free", codePtr)
	_, _ = vm.call("wasm_free", fnPtr)
	if err != nil {
		return 0, err
	}
	return uint32(res), nil
}

// evalErr evaluates and converts an exception result into a ScriptError.
func (vm *qjsVM) evalErr(code string) (uint32, *ScriptError) {
	ptr, err := vm.eval(code)
	if err != nil {
		return 0, &ScriptError{Kind: ErrorKindSandbox, Message: err.Error()}
	}
	if vm.mustCall1("qjs_is_exception", uint64(ptr)) != 0 {
		return ptr, vm.exception()
	}
	return ptr, nil
}

// exception reads the pending guest exception.
func (vm *qjsVM) exception() *ScriptError {
	exc, err := vm.call("qjs_get_exception")
	if err != nil || exc == 0 {
		return &ScriptError{Kind: ErrorKindScript, Message: "script failed"}
	}
	out := &ScriptError{Kind: ErrorKindScript, Message: vm.propString(uint32(exc), "message")}
	if name := vm.propString(uint32(exc), "name"); name != "" {
		out.Name = name
	}
	out.Stack = vm.propString(uint32(exc), "stack")
	vm.free(uint32(exc))
	if out.Message == "" {
		out.Message = "script failed"
	}
	return out
}

func (vm *qjsVM) propString(obj uint32, name string) string {
	namePtr, _ := vm.call("wasm_malloc", uint64(len(name)+1))
	vm.mem.Write(uint32(namePtr), append([]byte(name), 0))
	v, err := vm.call("qjs_get_prop_string", uint64(obj), namePtr)
	_, _ = vm.call("wasm_free", namePtr)
	if err != nil || v == 0 {
		return ""
	}
	s := vm.readString(uint32(v))
	vm.free(uint32(v))
	return s
}

// drainJobs runs all pending promise jobs, returning a ScriptError on failure.
func (vm *qjsVM) drainJobs() *ScriptError {
	for vm.mustCall0("qjs_is_job_pending") != 0 {
		res, err := vm.call("qjs_execute_pending_job")
		if err != nil {
			return &ScriptError{Kind: ErrorKindSandbox, Message: err.Error()}
		}
		if int32(res) < 0 || vm.mustCall1("qjs_is_exception", res) != 0 {
			return vm.exception()
		}
		vm.free(uint32(res))
	}
	return nil
}

// throw raises a guest Error with msg and returns 0, the host_call convention
// for "an exception was thrown".
func (vm *qjsVM) throw(msg string) uint32 { return vm.throwNamed("Error", msg) }

// throwNamed raises a guest error of the named built-in type, so cap failures
// surface as RangeError like the other engine does.
func (vm *qjsVM) throwNamed(name, msg string) uint32 {
	exc, _ := vm.call("qjs_new_error")
	setProp := func(key, val string) {
		kp, _ := vm.call("wasm_malloc", uint64(len(key)+1))
		vm.mem.Write(uint32(kp), append([]byte(key), 0))
		vp := vm.newString(val)
		_, _ = vm.call("qjs_set_prop_string", exc, kp, uint64(vp))
		_, _ = vm.call("wasm_free", kp)
		vm.free(vp)
	}
	setProp("message", msg)
	setProp("name", name)
	_, _ = vm.call("qjs_throw", exc)
	vm.free(uint32(exc))
	return 0
}

// installHostFunc registers a host function under a global name.
func (vm *qjsVM) installHostFunc(name string) {
	namePtr, _ := vm.call("wasm_malloc", uint64(len(name)+1))
	vm.mem.Write(uint32(namePtr), append([]byte(name), 0))
	fn, err := vm.call("qjs_new_host_function", namePtr, uint64(len(name)), 0)
	_, _ = vm.call("wasm_free", namePtr)
	if err != nil {
		panic(err)
	}
	global := vm.mustCall0("qjs_get_global")
	cname, _ := vm.call("wasm_malloc", uint64(len(name)+1))
	vm.mem.Write(uint32(cname), append([]byte(name), 0))
	_, _ = vm.call("qjs_set_prop_string", global, cname, fn)
	_, _ = vm.call("wasm_free", cname)
	vm.free(uint32(fn))
	vm.free(uint32(global))
}

// settle resolves or rejects a pending tool promise with a string payload.
func (vm *qjsVM) settle(r *qjsRun, c qjsCompletion) {
	p, ok := r.pending[c.idx]
	if !ok {
		return
	}
	delete(r.pending, c.idx)
	fnPtr := p.resolve
	payload := c.valueJSON
	if c.errMsg != "" {
		fnPtr = p.reject
		payload = c.errMsg
	}
	val := vm.newString(payload)
	argv, _ := vm.call("wasm_malloc", 4)
	vm.mem.WriteUint32Le(uint32(argv), val)
	thisPtr := vm.mustCall0("qjs_get_undefined")
	res, err := vm.call("qjs_call", uint64(fnPtr), thisPtr, 1, argv)
	_, _ = vm.call("wasm_free", argv)
	vm.free(val)
	if err == nil {
		vm.free(uint32(res))
	}
	vm.free(p.resolve)
	vm.free(p.reject)
}

// qjsRun is the host-side state of one quickjs execution. Everything except the
// worker bookkeeping is touched only on the VM goroutine.
type qjsRun struct {
	sandbox  *Sandbox
	opts     ExecOptions
	tools    []ToolSpec
	store    *scriptStore
	recorder *callRecorder

	output    []OutputItem
	outputLen int

	completions chan qjsCompletion
	closed      chan struct{}
	toolsDone   chan struct{}
	toolsExited bool
	callSlots   chan struct{}
	toolWG      sync.WaitGroup
	pending     map[int]*qjsPending

	vm  *qjsVM
	ctx context.Context
	// deadline is the wall-clock end of this execution, checked by the
	// host_interrupt callback.
	deadline time.Time

	done       bool
	valueJSON  string
	valueUndef bool
	failErr    *ScriptError
	// failNow is set when an output cap is exceeded; the next host call throws.
	failNow string
}

type qjsPending struct {
	resolve uint32
	reject  uint32
}

type qjsCompletion struct {
	idx       int
	valueJSON string
	errMsg    string
}

func newQjsRun(s *Sandbox, src Source, opts ExecOptions) *qjsRun {
	return &qjsRun{
		sandbox:     s,
		opts:        opts,
		tools:       s.Tools(),
		store:       newScriptStore(opts.Store, s.cfg.StoreValueChars, s.cfg.StoreTotalChars),
		recorder:    newCallRecorder(),
		completions: make(chan qjsCompletion, 64),
		closed:      make(chan struct{}),
		callSlots:   make(chan struct{}, s.cfg.MaxConcurrency),
		pending:     map[int]*qjsPending{},
	}
}

// sendCompletion delivers a tool result to the VM loop unless the execution
// has already been cancelled or closed.
func (r *qjsRun) sendCompletion(c qjsCompletion) {
	select {
	case r.completions <- c:
	case <-r.ctx.Done():
	case <-r.closed:
	}
}

func (r *qjsRun) isDone() bool { return r.done || r.failErr != nil }

// preluedata builds the JSON blobs injected into the prelude.
func (r *qjsRun) preluedata() string {
	names := make([]string, 0, len(r.tools))
	all := make([]any, 0, len(r.tools))
	for _, spec := range r.tools {
		names = append(names, spec.Name)
		all = append(all, map[string]any{"name": ToIdentifier(spec.Name), "description": spec.Description})
	}
	namesJSON, _ := json.Marshal(names)
	allJSON, _ := json.Marshal(all)
	return string(namesJSON) + "\n" + string(allJSON)
}

// dispatchHost handles one guest call into a host function. It runs on the VM
// goroutine and must not block; tool calls hand off to a worker goroutine.
// Returns the result value pointer, or 0 after qjs_throw.
func (r *qjsRun) dispatchHost(name string, m api.Module, argc, argvPtr uint32) uint32 {
	vm := r.vm
	arg := func(i int) uint32 {
		if uint32(i) >= argc {
			return uint32(vm.mustCall0("qjs_get_undefined"))
		}
		p, ok := vm.mem.ReadUint32Le(uint32(argvPtr) + uint32(i)*4)
		if !ok {
			return uint32(vm.mustCall0("qjs_get_undefined"))
		}
		return p
	}
	argStr := func(i int) string { return vm.readString(arg(i)) }

	switch name {
	case "__cm_text":
		if !r.appendText(argStr(0), false) {
			return vm.throwNamed("RangeError", r.failNow)
		}
		return uint32(vm.mustCall0("qjs_get_undefined"))
	case "__cm_console":
		if !r.appendText(argStr(0), true) {
			return vm.throwNamed("RangeError", r.failNow)
		}
		return uint32(vm.mustCall0("qjs_get_undefined"))
	case "__cm_store_set":
		key, val := argStr(0), json.RawMessage(argStr(1))
		if err := r.store.set(key, val); err != nil {
			return vm.throwNamed("RangeError", err.Error())
		}
		return uint32(vm.mustCall0("qjs_get_undefined"))
	case "__cm_store_del":
		r.store.remove(argStr(0))
		return uint32(vm.mustCall0("qjs_get_undefined"))
	case "__cm_store_get":
		raw, ok := r.store.get(argStr(0))
		if !ok {
			return uint32(vm.mustCall0("qjs_get_undefined"))
		}
		return vm.newString(string(raw))
	case "__cm_search":
		limit := 8
		if vm.mustCall1("qjs_is_number", uint64(arg(1))) != 0 {
			res, _ := vm.f["qjs_get_float64"].Call(context.Background(), uint64(arg(1)))
			if res[0] > 0 {
				limit = int(res[0])
			}
		}
		out, _ := json.Marshal(SearchTools(r.tools, argStr(0), limit))
		return vm.newString(string(out))
	case "__cm_describe":
		spec, ok := FindTool(r.tools, argStr(0))
		if !ok {
			return uint32(vm.mustCall0("qjs_get_undefined"))
		}
		out, _ := json.Marshal(map[string]any{
			"name":        ToIdentifier(spec.Name),
			"description": spec.Description,
			"declaration": RenderToolDeclaration(spec),
		})
		return vm.newString(string(out))
	case "__cm_done":
		r.done = true
		r.valueUndef = vm.mustCall1("qjs_is_bool", uint64(arg(1))) != 0 && vm.mustCall1("qjs_get_bool", uint64(arg(1))) != 0
		if !r.valueUndef {
			r.valueJSON = argStr(0)
		}
		return uint32(vm.mustCall0("qjs_get_undefined"))
	case "__cm_fail":
		r.failErr = &ScriptError{Kind: ErrorKindScript, Message: argStr(0), Stack: argStr(1), Name: argStr(2)}
		return uint32(vm.mustCall0("qjs_get_undefined"))
	case "__cm_exit":
		r.done = true
		r.valueUndef = true
		return uint32(vm.mustCall0("qjs_get_undefined"))
	case "__cm_tool":
		return r.startToolCall(argStr(0), argStr(1))
	}
	return vm.throw("unknown host function " + name)
}

// startToolCall creates the guest promise for a tool call and hands the work to
// a worker goroutine. Runs on the VM goroutine; never blocks.
func (r *qjsRun) startToolCall(name, argsJSON string) uint32 {
	vm := r.vm
	spec, ok := FindTool(r.tools, name)
	if !ok {
		return vm.throw("no tool named " + name)
	}
	idx, ok := r.recorder.begin(spec, r.sandbox.cfg.MaxCalls)
	if !ok {
		return vm.throw(fmt.Sprintf("codemode: tool call limit of %d reached for this script; return what you have instead of calling more tools", r.sandbox.cfg.MaxCalls))
	}
	resolveOut, _ := vm.call("wasm_malloc", 4)
	rejectOut, _ := vm.call("wasm_malloc", 4)
	promise, err := vm.call("qjs_new_promise", resolveOut, rejectOut)
	if err != nil || promise == 0 {
		_, _ = vm.call("wasm_free", resolveOut)
		_, _ = vm.call("wasm_free", rejectOut)
		return vm.throw("codemode: could not create tool promise")
	}
	resolvePtr, ok1 := vm.mem.ReadUint32Le(uint32(resolveOut))
	rejectPtr, ok2 := vm.mem.ReadUint32Le(uint32(rejectOut))
	_, _ = vm.call("wasm_free", resolveOut)
	_, _ = vm.call("wasm_free", rejectOut)
	if !ok1 || !ok2 {
		vm.free(uint32(promise))
		return vm.throw("codemode: could not create tool promise")
	}
	r.pending[idx] = &qjsPending{resolve: resolvePtr, reject: rejectPtr}
	ctx := r.ctx
	r.toolWG.Go(func() {
		started := time.Now()
		select {
		case r.callSlots <- struct{}{}:
			defer func() { <-r.callSlots }()
		case <-ctx.Done():
			r.finishCall(idx, CallCancelled, time.Since(started), "codemode: execution stopped before this call ran")
			return
		}
		value, execErr := runTool(withCallIndex(ctx, idx), spec, json.RawMessage(argsJSON))
		elapsed := time.Since(started)
		if execErr != nil {
			if ctx.Err() != nil {
				r.finishCall(idx, CallCancelled, elapsed, execErr.Error())
				return
			}
			r.finishCall(idx, CallError, elapsed, execErr.Error())
			r.sendCompletion(qjsCompletion{idx: idx, errMsg: execErr.Error()})
			return
		}
		raw, err := json.Marshal(value)
		if err != nil {
			r.finishCall(idx, CallError, elapsed, err.Error())
			r.sendCompletion(qjsCompletion{idx: idx, errMsg: "codemode: tool result must be JSON-serialisable: " + err.Error()})
			return
		}
		r.finishCall(idx, CallOK, elapsed, "")
		r.sendCompletion(qjsCompletion{idx: idx, valueJSON: string(raw)})
	})
	return uint32(promise)
}

// finishCall records a call's outcome and reports it to the progress hook.
func (r *qjsRun) finishCall(idx int, status CallStatus, took time.Duration, errMsg string) {
	call, ok := r.recorder.complete(idx, status, took, errMsg)
	if !ok || r.opts.OnCall == nil {
		return
	}
	defer func() { _ = recover() }()
	r.opts.OnCall(call)
}

// appendText adds an output item, enforcing the caps. Runs on the VM goroutine.
// It reports false when a cap was exceeded; the caller throws into the guest.
func (r *qjsRun) appendText(text string, console bool) bool {
	cfg := r.sandbox.cfg
	if len(r.output) >= cfg.MaxOutputItems {
		r.failNow = fmt.Sprintf("codemode: output reached the %d item limit", cfg.MaxOutputItems)
		return false
	}
	if r.outputLen+len(text) > cfg.MaxOutputChars {
		r.failNow = fmt.Sprintf("codemode: output reached the %d character limit; filter it or write it with a tool", cfg.MaxOutputChars)
		return false
	}
	r.outputLen += len(text)
	r.output = append(r.output, OutputItem{Text: text, Console: console})
	return true
}

// finish assembles the caller-facing Result.
func (r *qjsRun) finish(ctx context.Context, started time.Time, err *ScriptError) Result {
	res := Result{
		Output:          r.output,
		Calls:           r.recorder.snapshot(true),
		Duration:        time.Since(started),
		MaxOutputTokens: r.opts.MaxOutputTokens,
	}
	if err == nil && r.failErr != nil {
		err = r.failErr
	}
	if r.failNow != "" && err == nil {
		err = &ScriptError{Kind: ErrorKindScript, Name: "RangeError", Message: r.failNow}
	}
	switch {
	case err != nil:
		res.Error = err
		// A guest interrupt surfaces as InternalError: interrupted; classify it
		// by the deadline, not ctx.Err(), which can lag the interrupt callback
		// by a timer tick.
		if err.Kind == ErrorKindScript && strings.Contains(err.Message, "interrupted") {
			switch {
			case !r.deadline.IsZero() && time.Now().After(r.deadline):
				res.Error = &ScriptError{Kind: ErrorKindTimeout, Message: "script exceeded its deadline"}
			case errors.Is(ctx.Err(), context.DeadlineExceeded):
				res.Error = &ScriptError{Kind: ErrorKindTimeout, Message: "script exceeded its deadline"}
			default:
				res.Error = &ScriptError{Kind: ErrorKindAborted, Message: "script was cancelled"}
			}
		}
	case r.done:
		res.OK = true
		if !r.valueUndef && r.valueJSON != "" {
			res.Value = decodeJSONValue(r.valueJSON)
		}
		res.StoreWrites = r.store.writes()
	}
	return res
}

// qjsPrelude installs the script-facing globals. Tool arguments and results
// cross the boundary as JSON strings, so the host only ever handles strings.
func qjsPrelude(data string) string {
	namesJSON, allJSON, _ := strings.Cut(data, "\n")
	return `"use strict";
(function (g) {
	var __cm_names = ` + namesJSON + `;
	function __cm_stringify(v) {
		if (typeof v === "string") return v;
		if (v === undefined) return "undefined";
		if (typeof v === "number" && !isFinite(v)) return isNaN(v) ? "NaN" : (v > 0 ? "Infinity" : "-Infinity");
		var s = JSON.stringify(v, function (k, x) {
			if (typeof x === "number" && !isFinite(x)) return isNaN(x) ? "NaN" : (x > 0 ? "Infinity" : "-Infinity");
			return x;
		});
		return s === undefined ? String(v) : s;
	}
	g.__cm_stringify = __cm_stringify;
	g.text = function (v) { __cm_text(__cm_stringify(v)); };
	var con = {};
	for (const lvl of ["log", "info", "warn", "error", "debug"]) {
		con[lvl] = function () {
			var parts = [];
			for (var i = 0; i < arguments.length; i++) parts.push(__cm_stringify(arguments[i]));
			__cm_console(parts.join(" "));
		};
	}
	g.console = con;
	g.store = function (k, v) {
		if (v === undefined) { __cm_store_del(k); return; }
		__cm_store_set(k, JSON.stringify(v));
	};
	g.load = function (k) {
		var v = __cm_store_get(k);
		return v === undefined ? undefined : JSON.parse(v);
	};
	var tools = {};
	for (const n of __cm_names) {
		tools[n] = function (args) {
			return __cm_tool(n, JSON.stringify(args === undefined ? null : args)).then(
				function (s) { return JSON.parse(s); },
				function (e) { throw new Error(typeof e === "string" ? e : String(e)); });
		};
		var id = n.replace(/[^A-Za-z0-9_$]/g, "_").replace(/^[0-9]/, "_$&");
		if (id !== n && tools[id] === undefined) tools[id] = tools[n];
	}
	g.tools = tools;
	g.ALL_TOOLS = ` + allJSON + `;
	g.searchTools = function (q, opts) {
		var r = __cm_search(String(q === undefined ? "" : q), (opts && opts.limit) | 0);
		return r === undefined ? [] : JSON.parse(r);
	};
	g.describeTool = function (n) {
		var r = __cm_describe(String(n));
		return r === undefined ? undefined : JSON.parse(r);
	};
	var EXIT = {};
	g.__cm_EXIT = EXIT;
	g.exit = function () { throw EXIT; };
})(globalThis);
`
}

// qjsWrapScript turns a script into an async function body whose settlement
// reports through the host. The body starts on line 2, so a stack frame line N
// in the script is line N+1 in the evaluated source.
func qjsWrapScript(code string) string {
	return "(async function () {\n" + code + "\n})().then(" +
		"function (v) { if (v === undefined) { __cm_done(undefined, true); return; } __cm_done(JSON.stringify(v), false); }," +
		"function (e) { if (e === globalThis.__cm_EXIT) { __cm_done(undefined, true); return; } __cm_fail(__cm_stringify(e && e.message !== undefined ? (e.name ? e.name + ': ' : '') + e.message : e), String(e && e.stack || ''), String(e && e.name || 'Error')); });"
}

// decodeJSONValue unmarshals the script's JSON return value, keeping integral
// numbers as int64 so callers see the same types the goja engine produces.
func decodeJSONValue(raw string) any {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil
	}
	return normalizeJSONNumbers(v)
}

func normalizeJSONNumbers(v any) any {
	switch t := v.(type) {
	case json.Number:
		if n, err := t.Int64(); err == nil {
			return n
		}
		f, _ := t.Float64()
		return f
	case map[string]any:
		for k, item := range t {
			t[k] = normalizeJSONNumbers(item)
		}
		return t
	case []any:
		for i, item := range t {
			t[i] = normalizeJSONNumbers(item)
		}
		return t
	default:
		return v
	}
}

// readMem reads len bytes at ptr from guest memory.
func readMem(mem api.Memory, ptr, length uint32) string {
	b, ok := mem.Read(ptr, length)
	if !ok {
		return ""
	}
	return string(b)
}
