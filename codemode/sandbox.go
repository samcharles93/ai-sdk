package codemode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dop251/goja"
)

// Sandbox runs scripts against a tool set.
type Sandbox struct {
	mu    sync.RWMutex
	tools []ToolSpec
	cfg   Config
	slots chan struct{}
	// leaked counts workers that outlived their join grace period. It is a
	// metric, not a control: the admission cap already bounds the damage.
	leaked atomic.Int64
}

// New returns a sandbox for the given tools. Config fields left zero take the
// package defaults, so a caller only sets what it means to change.
func New(tools []ToolSpec, cfg Config) *Sandbox {
	cfg = withDefaults(cfg)
	return &Sandbox{
		tools: tools,
		cfg:   cfg,
		slots: make(chan struct{}, cfg.Executions),
	}
}

// Stats reports worker accounting: Live workers hold an admission slot (a
// cancelled worker keeps its slot until its VM goroutine exits), and Leaked
// counts workers that outlived their join grace period.
type Stats struct {
	Live   int
	Leaked int64
}

// Stats returns the sandbox's worker accounting.
func (s *Sandbox) Stats() Stats {
	return Stats{Live: len(s.slots), Leaked: s.leaked.Load()}
}

// Config returns the sandbox's effective configuration.
func (s *Sandbox) Config() Config { return s.cfg }

// Tools returns a copy of the sandbox's tool set.
func (s *Sandbox) Tools() []ToolSpec {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ToolSpec, len(s.tools))
	copy(out, s.tools)
	return out
}

// SetTools replaces the tool set for subsequent executions. A host that
// registers tools at runtime calls this between executions; an execution that
// has already started keeps the set it began with.
func (s *Sandbox) SetTools(tools []ToolSpec) {
	provided := make([]ToolSpec, len(tools))
	copy(provided, tools)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tools = provided
}

func withDefaults(cfg Config) Config {
	set := func(dst *int, def int) {
		if *dst <= 0 {
			*dst = def
		}
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	set(&cfg.MaxCalls, DefaultMaxCalls)
	set(&cfg.MaxConcurrency, DefaultMaxConcurrency)
	set(&cfg.MaxOutputChars, DefaultMaxOutputChars)
	set(&cfg.MaxOutputItems, DefaultMaxOutputItems)
	set(&cfg.MaxScriptBytes, DefaultMaxScriptBytes)
	set(&cfg.MaxCallStack, DefaultMaxCallStack)
	set(&cfg.Executions, DefaultExecutions)
	set(&cfg.StoreValueChars, DefaultStoreValueChars)
	set(&cfg.StoreTotalChars, DefaultStoreTotalChars)
	if cfg.AdmissionWait <= 0 {
		cfg.AdmissionWait = DefaultAdmissionWait
	}
	if cfg.JoinGrace <= 0 {
		cfg.JoinGrace = DefaultJoinGrace
	}
	// The environment overrides the configured worker cap, so a host can tune
	// admission without a rebuild.
	if v := os.Getenv("AI_SDK_CODEMODE_MAX_WORKERS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.Executions = n
		}
	}
	return cfg
}

// Execute runs one script. It returns an error only for failures outside the
// script's control, such as a malformed source, a cancelled caller or a
// sandbox unavailable for admission. A script that throws, times out or is
// cancelled comes back as a Result with OK false and an Error describing why.
func (s *Sandbox) Execute(ctx context.Context, script string, opts ExecOptions) (Result, error) {
	src, err := ParseSource(script)
	if err != nil {
		return Result{}, err
	}
	if len(src.Code) > s.cfg.MaxScriptBytes {
		return Result{}, &SourceError{Message: fmt.Sprintf("script is %d bytes, over the %d byte limit", len(src.Code), s.cfg.MaxScriptBytes)}
	}

	if err := s.acquire(ctx); err != nil {
		return Result{}, err
	}
	// The slot is released by the VM goroutine when it exits, not here: a
	// worker interrupted past its join grace is still running and must keep
	// its slot until it actually stops.

	timeout := s.cfg.Timeout
	if src.Options.TimeoutMS > 0 {
		timeout = time.Duration(src.Options.TimeoutMS) * time.Millisecond
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	r := newRun(s, src.Code, opts)
	return r.execute(runCtx), nil
}

func (s *Sandbox) acquire(ctx context.Context) error {
	timer := time.NewTimer(s.cfg.AdmissionWait)
	defer timer.Stop()
	select {
	case s.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("codemode: waiting for a free worker: %w", ctx.Err())
	case <-timer.C:
		return fmt.Errorf("%w: no worker free within %s", ErrNoCapacity, s.cfg.AdmissionWait)
	}
}

func (s *Sandbox) release() { <-s.slots }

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
