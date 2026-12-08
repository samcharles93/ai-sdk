package codemode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/dop251/goja"
)

// gojaEngine executes scripts on goja. It is the fallback engine: goja has no
// heap limit, so the default engine is quickjs-wasi under wazero.
type gojaEngine struct{}

func (gojaEngine) execute(ctx context.Context, s *Sandbox, src Source, opts ExecOptions) Result {
	r := newRun(s, src.Code, opts)
	return r.execute(ctx)
}

// run is one script execution. Everything touching the VM runs on the VM
// goroutine; everything else coordinates through channels and the recorder.
type run struct {
	sandbox  *Sandbox
	code     string
	tools    []ToolSpec
	opts     ExecOptions
	started  time.Time
	vm       *goja.Runtime
	jobs     chan func()
	finished chan struct{}
	finish   sync.Once
	// callSlots bounds in-flight tool calls for this execution.
	callSlots chan struct{}
	// toolWG tracks tool worker goroutines, so the admission slot is held
	// until the last one exits.
	toolWG sync.WaitGroup

	// output is only touched on the VM goroutine.
	output    []OutputItem
	outputLen int
	exitValue any
	store     *scriptStore

	recorder *callRecorder
	// err carries a VM-side failure back to the caller goroutine.
	errMu  sync.Mutex
	errVal *ScriptError

	abortReason ErrorKind
}

// abortKind reports why this execution is being stopped, if it is.
func (r *run) abortKind() ErrorKind {
	r.errMu.Lock()
	defer r.errMu.Unlock()
	return r.abortReason
}

func newRun(s *Sandbox, code string, opts ExecOptions) *run {
	vm := goja.New()
	vm.SetMaxCallStackSize(s.cfg.MaxCallStack)
	return &run{
		vm:        vm,
		sandbox:   s,
		code:      code,
		tools:     s.Tools(),
		opts:      opts,
		started:   time.Now(),
		jobs:      make(chan func(), 64),
		finished:  make(chan struct{}),
		callSlots: make(chan struct{}, s.cfg.MaxConcurrency),
		recorder:  newCallRecorder(),
		store:     newScriptStore(opts.Store, s.cfg.StoreValueChars, s.cfg.StoreTotalChars),
	}
}

// execute starts the VM goroutine and owns the deadline. The VM goroutine must
// never own the deadline: a script that spins would starve the timer that is
// supposed to interrupt it.
func (r *run) execute(ctx context.Context) Result {
	vmDone := make(chan struct{})
	go func() {
		defer close(vmDone)
		r.loop(ctx)
	}()
	// The admission slot is released only when the VM goroutine and every tool
	// worker have actually exited, so a cancelled-but-running worker still
	// occupies its slot.
	allDone := make(chan struct{})
	go func() {
		<-vmDone
		r.toolWG.Wait()
		close(allDone)
		r.sandbox.release()
	}()

	select {
	case <-r.finished:
	case <-ctx.Done():
		r.markAbort(abortKind(ctx))
		// Release the drain loop first: a script waiting on a tool promise is
		// parked in that loop, not running JS, so an interrupt alone would
		// leave it waiting until the join grace expired.
		r.finishOnce()
		r.vm.Interrupt("codemode: execution stopped")
		select {
		case <-allDone:
		case <-time.After(r.sandbox.cfg.JoinGrace):
			// goja only checks interrupts at loop edges and call boundaries, so
			// a long uninterruptible builtin can outlive the deadline. Stop
			// waiting rather than block the coordinator; the worker exits on
			// its own once the builtin returns, and keeps its slot until then.
			r.sandbox.leaked.Add(1)
		}
	}

	return r.result()
}

// abortKind classifies why the caller's context ended.
func abortKind(ctx context.Context) ErrorKind {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return ErrorKindTimeout
	}
	return ErrorKindAborted
}

func (r *run) markAbort(kind ErrorKind) {
	r.errMu.Lock()
	if r.errVal == nil {
		r.abortReason = kind
	}
	r.errMu.Unlock()
}

func (r *run) setErr(err *ScriptError) {
	r.errMu.Lock()
	if r.errVal == nil {
		r.errVal = err
	}
	r.errMu.Unlock()
}

func (r *run) recordedErr() *ScriptError {
	r.errMu.Lock()
	defer r.errMu.Unlock()
	if r.errVal != nil {
		return r.errVal
	}
	switch r.abortReason {
	case ErrorKindTimeout:
		return &ScriptError{Kind: ErrorKindTimeout, Message: "script exceeded its deadline"}
	case ErrorKindAborted:
		return &ScriptError{Kind: ErrorKindAborted, Message: "script was cancelled"}
	}
	return nil
}

func (r *run) finishOnce() { r.finish.Do(func() { close(r.finished) }) }

// loop runs the VM: the prelude, then the script, then a drain loop that
// applies tool results and lets the script continue past each await.
func (r *run) loop(ctx context.Context) {
	r.install(ctx)

	if _, err := r.vm.RunScript(defaultScriptSourceName, preludeSource); err != nil {
		r.setErr(r.scriptError(err))
		r.finishOnce()
		return
	}
	if _, err := r.vm.RunScript(defaultScriptSourceName, wrapScript(r.code)); err != nil {
		r.setErr(r.scriptError(err))
		r.finishOnce()
		return
	}

	for {
		select {
		case <-r.finished:
			return
		case fn := <-r.jobs:
			fn()
			if _, err := r.vm.RunProgram(drainProgram); err != nil {
				r.setErr(r.scriptError(err))
				r.finishOnce()
				return
			}
		}
	}
}

// scriptError turns a VM-level Go error into a ScriptError, distinguishing a
// deadline or cancellation from a genuine script failure.
func (r *run) scriptError(err error) *ScriptError {
	if interrupted, ok := errors.AsType[*goja.InterruptedError](err); ok {
		kind := r.abortKind()
		return &ScriptError{Kind: kind, Message: interrupted.Error()}
	}
	if exception, ok := errors.AsType[*goja.Exception](err); ok {
		out := &ScriptError{Kind: ErrorKindScript, Message: exception.Error(), Stack: exception.String()}
		if name, ok := jsErrorName(r.vm, exception.Value()); ok {
			out.Name = name
		}
		return out
	}
	return &ScriptError{Kind: ErrorKindSandbox, Message: err.Error()}
}

// jsErrorName reads an error object's name, for reporting the kind of script
// failure without parsing the message.
func jsErrorName(vm *goja.Runtime, value goja.Value) (string, bool) {
	if vm == nil || value == nil {
		return "", false
	}
	obj, ok := value.(*goja.Object)
	if !ok {
		return "", false
	}
	name := obj.Get("name")
	if name == nil || goja.IsUndefined(name) || goja.IsNull(name) {
		return "", false
	}
	return name.String(), true
}

// result assembles the caller-facing Result.
func (r *run) result() Result {
	res := Result{
		Output:          r.output,
		Calls:           r.recorder.snapshot(true),
		Duration:        time.Since(r.started),
		MaxOutputTokens: r.opts.MaxOutputTokens,
	}
	if err := r.recordedErr(); err != nil {
		res.Error = err
		return res
	}
	res.OK = true
	res.Value = r.exitValue
	res.StoreWrites = r.store.writes()
	return res
}

// done is called from the script's then() handler on success.
func (r *run) done(value goja.Value) {
	r.exitValue = exportValue(value)
	r.finishOnce()
}

// failed is called from the script's rejection handler.
func (r *run) failed(reason goja.Value) {
	r.setErr(scriptFailure(r.vm, reason))
	r.finishOnce()
}

// scriptFailure describes a rejected script, reading the name and stack off an
// Error object when the script threw one.
func scriptFailure(vm *goja.Runtime, reason goja.Value) *ScriptError {
	err := &ScriptError{Kind: ErrorKindScript, Message: "script failed"}
	if isAbsent(reason) {
		return err
	}
	// A thrown non-Error value renders as its own string form, not as JSON
	// (which would print non-finite numbers as null) or as [object Object].
	if _, ok := reason.(*goja.Object); !ok {
		err.Message = stringifyValue(vm, reason)
		return err
	}
	if name, ok := jsErrorName(vm, reason); !ok || name == "" {
		err.Message = stringifyValue(vm, reason)
		return err
	}
	err.Message = reason.String()
	obj, ok := reason.(*goja.Object)
	if !ok {
		return err
	}
	if st := obj.Get("stack"); !isAbsent(st) {
		err.Stack = st.String()
	}
	if name, ok := jsErrorName(vm, reason); ok {
		err.Name = name
	}
	return err
}

// exportValue converts a JS value into a plain Go value for the caller.
func exportValue(v goja.Value) any {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return nil
	}
	return v.Export()
}

// stringify renders a value for the model: strings as they are, everything
// else as JSON.
func stringify(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}
