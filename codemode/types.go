package codemode

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// ToolSpec is one capability a script can call.
type ToolSpec struct {
	// Name is the tool's name. A script reaches it as tools["<name>"] and, with
	// characters invalid in an identifier replaced by '_', as tools.<identifier>.
	Name string
	// Description is shown in ALL_TOOLS and by describeTool.
	Description string
	// InputSchema is the tool's argument JSON Schema. It only renders
	// declarations; arguments are never validated against it.
	InputSchema json.RawMessage
	// OutputSchema is the schema of the resolved value, used to render the
	// declaration's promise type.
	OutputSchema json.RawMessage
	// Execute runs the tool. args is the script's argument after a JSON round
	// trip; the returned value must be JSON-serialisable. A returned error is
	// thrown into the script as an Error with the same message.
	//
	// ctx carries the call's deterministic 0-based index (readable via
	// CallIndex) and is cancelled when the script finishes, times out, is
	// cancelled, or the sandbox closes, so a tool that outlives it stops and
	// reports a cancelled call.
	Execute func(ctx context.Context, args json.RawMessage) (any, error)
}

type callIndexKey struct{}

func withCallIndex(ctx context.Context, idx int) context.Context {
	return context.WithValue(ctx, callIndexKey{}, idx)
}

// CallIndex returns the deterministic 0-based tool call index assigned by the
// sandbox when a script invokes a tool, matching the call's position in
// Result.Calls regardless of concurrent execution or completion order.
//
// It returns (0, false) when ctx was not passed to a ToolSpec.Execute call.
func CallIndex(ctx context.Context) (int, bool) {
	if ctx == nil {
		return 0, false
	}
	idx, ok := ctx.Value(callIndexKey{}).(int)
	return idx, ok
}

// Config bounds one sandbox's execution. A zero field takes the package
// default; every value is set from tau's config at the call site.
type Config struct {
	// Timeout is the default deadline for one script, including time spent in
	// tools. Zero means DefaultTimeout.
	Timeout time.Duration
	// MaxCalls caps tool calls per script. Zero means DefaultMaxCalls.
	MaxCalls int
	// MaxConcurrency caps in-flight tool calls per script. Zero means
	// DefaultMaxConcurrency.
	MaxConcurrency int
	// MaxOutputChars caps accumulated text and image data per script. Zero
	// means DefaultMaxOutputChars.
	MaxOutputChars int
	// MaxOutputItems caps text(), image() and console calls per script. Zero
	// means DefaultMaxOutputItems.
	MaxOutputItems int
	// MaxScriptBytes caps the script source length. Zero means
	// DefaultMaxScriptBytes.
	MaxScriptBytes int
	// MaxCallStack caps JavaScript call depth. Zero means
	// DefaultMaxCallStack. It is not optional: without a cap, deep synchronous
	// recursion grows the Go stack instead of throwing.
	MaxCallStack int
	// Executions caps concurrent scripts across this sandbox. Zero means
	// DefaultExecutions. The AI_SDK_CODEMODE_MAX_WORKERS environment variable
	// overrides it for hosts that tune without a rebuild.
	Executions int
	// AdmissionWait caps how long a script queues for a free worker before
	// failing with ErrNoCapacity. Zero means DefaultAdmissionWait.
	AdmissionWait time.Duration
	// JoinGrace is how long Execute waits for an interrupted VM goroutine to
	// exit before returning anyway. The worker keeps its admission slot until
	// it actually exits. Zero means DefaultJoinGrace.
	JoinGrace time.Duration
	// MemoryBytes caps the guest VM's heap. Only engines that can bound memory
	// (quickjs-wasi) enforce it; goja ignores it. Zero means
	// DefaultMemoryBytes.
	MemoryBytes int64
	// StoreValueChars caps one store() value. Zero means
	// DefaultStoreValueChars.
	StoreValueChars int
	// StoreTotalChars caps all store values together. Zero means
	// DefaultStoreTotalChars.
	StoreTotalChars int
}

// Default limits, used when a Config field is zero. These are sandbox safety
// bounds, not user policy: operator-facing defaults live in tau's config.
const (
	DefaultTimeout         = 120 * time.Second
	DefaultMaxCalls        = 100
	DefaultMaxConcurrency  = 4
	DefaultMaxOutputChars  = 16 << 20
	DefaultMaxOutputItems  = 100000
	DefaultMaxScriptBytes  = 256 << 10
	DefaultMaxCallStack    = 2048
	DefaultExecutions      = 2
	DefaultStoreValueChars = 256 << 10
	DefaultStoreTotalChars = 1 << 20
	// DefaultAdmissionWait is how long a script queues for a free worker.
	DefaultAdmissionWait = 60 * time.Second
	// DefaultJoinGrace is how long Execute waits for a wedged VM goroutine.
	DefaultJoinGrace = 5 * time.Second
	// DefaultMemoryBytes caps the guest VM heap at 64 MiB.
	DefaultMemoryBytes int64 = 64 << 20

	defaultScriptSourceName = "codemode.js"
)

// ErrNoCapacity is returned when no worker slot frees up within
// Config.AdmissionWait.
var ErrNoCapacity = errors.New("codemode: no worker capacity")

// ExecOptions are per-execution inputs.
type ExecOptions struct {
	// Store is the value map scripts read with load(). The sandbox never
	// persists it: a successful script reports its changes in
	// Result.StoreWrites and the caller decides what to keep.
	Store map[string]json.RawMessage
	// MaxOutputTokens is recorded for the caller's formatter. The sandbox
	// itself does not truncate to a token budget, only to its character cap.
	MaxOutputTokens int
	// OnCall, when set, is called once per nested tool call as that call
	// finishes, with its outcome. Calls run concurrently, so it may be called
	// from several goroutines at once and must be safe for that.
	//
	// A call still running when the execution ends is not reported here: the
	// execution has already returned by then. It is still reported as
	// cancelled in Result.Calls, which is the authoritative record.
	OnCall func(Call)
}

// OutputItem is one item of a script's output, in the order it was produced.
// Images are absent on purpose: a tau tool result carries text only, so an
// image item would have nowhere to go (see the image-bearing results issue).
type OutputItem struct {
	// Text is the item's text.
	Text string
	// Console marks items produced by console.* rather than text().
	Console bool
}

// CallStatus is how one nested tool call ended.
type CallStatus string

const (
	// CallOK means the tool returned without an error.
	CallOK CallStatus = "ok"
	// CallError means the tool returned an error, or its arguments were
	// invalid.
	CallError CallStatus = "error"
	// CallCancelled means the call was still running when the script ended,
	// timed out, or was cancelled.
	CallCancelled CallStatus = "cancelled"
)

// Call records one nested tool call the script made.
type Call struct {
	Name       string
	Status     CallStatus
	Duration   time.Duration
	Error      string
	Identifier string
}

// ErrorKind classifies a failed execution.
type ErrorKind string

const (
	// ErrorKindScript means the script threw or failed to parse.
	ErrorKindScript ErrorKind = "script"
	// ErrorKindTimeout means the deadline expired or the call stack limit was
	// exceeded.
	ErrorKindTimeout ErrorKind = "timeout"
	// ErrorKindAborted means the caller cancelled, or the sandbox closed.
	ErrorKindAborted ErrorKind = "aborted"
	// ErrorKindSandbox means the VM or the host failed outside the script's
	// control.
	ErrorKindSandbox ErrorKind = "sandbox"
)

// ScriptError describes a failed execution.
type ScriptError struct {
	Kind    ErrorKind
	Name    string
	Message string
	Stack   string
}

func (e *ScriptError) Error() string {
	if e == nil {
		return ""
	}
	return string(e.Kind) + ": " + e.Message
}

// StoreWrites are the store changes a successful script made.
type StoreWrites struct {
	// Set holds the values written, by key.
	Set map[string]json.RawMessage
	// Delete holds the keys the script stored undefined for.
	Delete []string
}

// Result is the outcome of one script. Output is kept for failed executions
// too, up to the failure.
type Result struct {
	OK       bool
	Value    any
	Output   []OutputItem
	Calls    []Call
	Error    *ScriptError
	Duration time.Duration
	// StoreWrites is nil unless the script succeeded.
	StoreWrites *StoreWrites
	// MaxOutputTokens is the budget the caller asked for, echoed for the
	// formatter.
	MaxOutputTokens int
}

// Values returns the script's returned value rendered as text, or "" when it
// returned nothing.
func (r Result) Values() string {
	if !r.OK || r.Value == nil {
		return ""
	}
	return stringify(r.Value)
}
