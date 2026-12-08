package codemode

import "context"

// Engine executes one parsed script against a sandbox's tool set. The default
// engine is quickjs-wasi under wazero (quickjs.go), which bounds guest memory
// and enforces the deadline from a wall-clock interrupt callback. GojaEngine
// is kept as the fallback and for engine comparisons.
//
// The interface is sealed: implementations live in this package.
type Engine interface {
	execute(ctx context.Context, s *Sandbox, src Source, opts ExecOptions) Result
}

// GojaEngine runs scripts on goja. It has no heap limit; use the default
// quickjs engine unless comparing engines.
var GojaEngine Engine = gojaEngine{}

// newDefaultEngine returns the engine New uses.
func newDefaultEngine() Engine { return &quickjsEngine{} }
