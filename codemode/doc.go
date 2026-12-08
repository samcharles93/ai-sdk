// Package codemode runs model-written JavaScript in a sandbox whose only
// capability is calling tools the host injects.
//
// A script is the body of an async function, so top-level await and return
// both work. Inside it, tools.name(args) returns a promise that resolves with
// the tool's result, and text(), console, store/load and the discovery
// globals mirror the surface pi's codemode uses, so the same script idioms
// work in both tools.
//
// The sandbox has no filesystem, network, timers, modules or process access.
// Everything a script can reach is a tool. It runs in this process, on one
// goroutine per execution, with a deadline, a guest memory cap, a call cap, a
// concurrency cap and output caps.
//
// The default engine is quickjs-wasi (vendored quickjs.wasm, see
// quickjs-wasi.LICENSE) under wazero, so guest memory is capped and the
// deadline is a wall-clock check in the interrupt callback. GojaEngine is
// kept as a fallback; it has no heap limit. Engines sit behind the sealed
// Engine interface.
//
// This package is its own Go module so the engine's dependencies stay out of
// the core module's graph.
package codemode
