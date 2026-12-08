package codemode

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Sandbox runs scripts against a tool set.
type Sandbox struct {
	mu     sync.RWMutex
	tools  []ToolSpec
	cfg    Config
	slots  chan struct{}
	engine Engine
	// leaked counts workers that outlived their join grace period. It is a
	// metric, not a control: the admission cap already bounds the damage.
	leaked atomic.Int64
}

// New returns a sandbox for the given tools, running scripts on the default
// engine (quickjs-wasi under wazero). Config fields left zero take the package
// defaults, so a caller only sets what it means to change.
func New(tools []ToolSpec, cfg Config) *Sandbox {
	return NewWithEngine(tools, cfg, newDefaultEngine())
}

// NewWithEngine returns a sandbox that runs scripts on the given engine.
func NewWithEngine(tools []ToolSpec, cfg Config, engine Engine) *Sandbox {
	cfg = withDefaults(cfg)
	return &Sandbox{
		tools:  tools,
		cfg:    cfg,
		slots:  make(chan struct{}, cfg.Executions),
		engine: engine,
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
	if cfg.MemoryBytes <= 0 {
		cfg.MemoryBytes = DefaultMemoryBytes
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

	return s.engine.execute(runCtx, s, src, opts), nil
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
