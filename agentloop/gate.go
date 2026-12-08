package agentloop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"strings"

	"github.com/samcharles93/ai-sdk/core"
	"github.com/samcharles93/ai-sdk/toolkit"
)

// GateCommand is one command in the quality gate, run in the work
// directory. ExpectFailure inverts success: the command must exit
// nonzero (a TDD repro stage requires the new tests to FAIL before the
// fix is written).
type GateCommand struct {
	Name          string
	Argv          []string
	ExpectFailure bool
}

// GateConfig is the quality gate for a run: the command list that must
// pass at explicit checkpoints and successful completion. Consecutive failing
// checkpoints eventually park the run.
type GateConfig struct {
	Commands []GateCommand
	// MaxConsecutiveFailures parks the run after N failing gate cycles
	// in a row. Zero means the default of 5.
	MaxConsecutiveFailures int
}

func (g GateConfig) maxFailures() int {
	if g.MaxConsecutiveFailures > 0 {
		return g.MaxConsecutiveFailures
	}
	return 5
}

// gateState tracks failed checkpoints across tool calls.
type gateState struct {
	consecutiveFails int
	parked           bool
	lastFailure      string
}

// gateOutputLimit bounds how much failing command output is fed back to
// the model per gate cycle.
const gateOutputLimit = 4096

// ProtectPathsHook returns a [core.ToolHook] that denies write/edit tool
// calls whose resolved path matches the supplied predicate, surfacing the
// refusal as an in-band [core.Skip] (the same shape as a tool error). The
// predicate receives the canonical WorkDir-relative path (see
// [toolkit.CanonicalPath]), so every spelling of one file reaches the same
// decision. Other tools and non-matching calls pass through unmodified.
//
// This is the hook equivalent of the prior protectedToolSet wrapper —
// the same policy is now expressed declaratively on
// [core.GenerateOptions.ToolHooks] rather than by hand-wrapping every
// Tool.Execute closure in the toolset.
func ProtectPathsHook(workdir string, protect func(string) bool) core.ToolHook {
	return core.ToolHookFuncs(
		func(_ context.Context, call *core.ToolCall) (*core.Skip, error) {
			if call.ToolName != "write" && call.ToolName != "edit" {
				return nil, nil
			}
			path := toolkit.CanonicalPath(workdir, pathFromArgs(call.Input))
			if path != "" && protect(path) {
				return &core.Skip{
					Error: "blocked: " + path + " is protected in this stage and must not be modified. It is part of the mission's specification — change the code it exercises instead.",
				}, nil
			}
			return nil, nil
		},
		nil,
	)
}

// changeTrackedToolSet records the touched path of every successful
// write/edit, independently of whether a gate is configured.
func changeTrackedToolSet(set core.ToolSet, state *runState) core.ToolSet {
	out := make(core.ToolSet, len(set))
	for name, tool := range set {
		if name != "write" && name != "edit" {
			out[name] = tool
			continue
		}
		inner := tool.Execute
		wrapped := *tool
		wrapped.Execute = func(ctx context.Context, input string) (string, error) {
			res, err := inner(ctx, input)
			if err == nil {
				if path := pathFromArgs(input); path != "" {
					state.recordChange(path)
				}
			}
			return res, err
		}
		out[name] = &wrapped
	}
	return out
}

// checkTool lets the model validate a coordinated edit before continuing.
func checkTool(g *gateState, cfg GateConfig, workdir string, log *slog.Logger) *core.Tool {
	return core.NewTool("check", "Run the quality gate after completing a coherent set of edits. A failed check reports what needs fixing.",
		jsontext.Value(`{"type":"object","properties":{}}`),
		func(ctx context.Context, _ string) (string, error) {
			out, err := runGate(ctx, cfg.Commands, workdir)
			if err == nil {
				g.consecutiveFails = 0
				g.lastFailure = ""
				return "[gate] all gate commands passed", nil
			}
			g.consecutiveFails++
			g.lastFailure = out
			g.parked = g.consecutiveFails >= cfg.maxFailures()
			log.Warn("gate cycle failed", "consecutive", g.consecutiveFails, "max", cfg.maxFailures(), "failure", out)
			return fmt.Sprintf("[gate] FAILED (cycle %d of %d before the run parks):\n%s", g.consecutiveFails, cfg.maxFailures(), out), nil
		})
}

// pathFromArgs extracts the "path" argument shared by the write and edit
// tool schemas. Empty on parse failure — recording changes is best-effort;
// the caller's git diff is the ground truth.
func pathFromArgs(input string) string {
	var args struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal([]byte(input), &args); err != nil {
		return ""
	}
	return args.Path
}

// runGate executes the gate commands in order and returns the first
// violation's output as the error text. All commands passing returns
// ("", nil).
func runGate(ctx context.Context, cmds []GateCommand, workdir string) (string, error) {
	for _, gc := range cmds {
		if len(gc.Argv) == 0 {
			continue
		}
		cmd := exec.CommandContext(ctx, gc.Argv[0], gc.Argv[1:]...)
		cmd.Dir = workdir
		out, err := cmd.CombinedOutput()
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		switch {
		case gc.ExpectFailure && err == nil:
			msg := fmt.Sprintf("[%s] expected this command to FAIL (e.g. reproducing tests for an unfixed bug), but it passed:\n%s",
				gc.Name, truncateOutput(out))
			return msg, fmt.Errorf("gate %s: expected failure but command passed", gc.Name)
		case gc.ExpectFailure && !exited(err):
			// The command never ran: a missing executable is an
			// infrastructure fault, and letting it satisfy an inverted
			// gate would report a repro that produced nothing.
			msg := fmt.Sprintf("[%s] %s could not run:\n%s", gc.Name, strings.Join(gc.Argv, " "), truncateOutput(out))
			return msg, fmt.Errorf("gate %s: %w", gc.Name, err)
		case !gc.ExpectFailure && err != nil:
			msg := fmt.Sprintf("[%s] %s\n%s", gc.Name, strings.Join(gc.Argv, " "), truncateOutput(out))
			return msg, fmt.Errorf("gate %s: %w", gc.Name, err)
		}
	}
	return "", nil
}

// exited reports whether err is a command that started and finished, as
// opposed to one that could not be started at all.
func exited(err error) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr)
}

// digestGate hashes the gate command list, so a replayed gate entry can be
// checked against the gate the run is configured with.
func digestGate(cfg GateConfig) string {
	b, err := json.Marshal(cfg.Commands, json.Deterministic(true))
	if err != nil {
		b = []byte(fmt.Sprintf("%v", cfg.Commands))
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// runFinalGate runs the quality gate once more after a finish call, at the
// journal position pos. When cfg.Journal is set the outcome is recorded as
// an EntryGate and replayed on resume, so a run killed at the gate does not
// re-run it against a working tree that has since changed. Output is the
// gate's violation text; err is non-nil when the gate failed.
func runFinalGate(ctx context.Context, cfg Config, pos int64) (string, error) {
	if cfg.Journal == nil {
		return runGate(ctx, cfg.Gate.Commands, cfg.WorkDir)
	}
	digest := digestGate(cfg.Gate)
	entry, err := cfg.Journal.Lookup(ctx, pos)
	if err != nil {
		return "", fmt.Errorf("agentloop: journal lookup at position %d: %w", pos, err)
	}
	if entry != nil {
		if entry.Kind != EntryGate || entry.Digest != digest {
			return "", &DivergenceError{
				Position: pos, Held: entry.Kind, HeldDigest: entry.Digest,
				Want: EntryGate, WantDigest: digest,
			}
		}
		if entry.Error != "" {
			return entry.Output, errors.New(entry.Error)
		}
		return entry.Output, nil
	}
	out, err := runGate(ctx, cfg.Gate.Commands, cfg.WorkDir)
	rec := Entry{Position: pos, Kind: EntryGate, Digest: digest, Output: out}
	if err != nil {
		rec.Error = err.Error()
	}
	if rerr := cfg.Journal.Record(ctx, rec); rerr != nil {
		return out, &JournalRejectedError{Position: pos, Err: rerr}
	}
	return out, err
}

func truncateOutput(out []byte) string {
	s := strings.TrimSpace(string(out))
	if len(s) <= gateOutputLimit {
		return s
	}
	return s[:gateOutputLimit/2] + "\n...[truncated]...\n" + s[len(s)-gateOutputLimit/2:]
}
