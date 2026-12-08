package agentloop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRunJournalledGateResumesWithoutRerunning drives a checkpointed coding
// mission to a green finish, then resumes it from the same journal with a
// provider that fails on any live call. The resumed run must replay every
// entry, classify as passed from the replayed finish, and must not re-run the
// final gate: the gate command counts its own executions.
func TestRunJournalledGateResumesWithoutRerunning(t *testing.T) {
	dir := t.TempDir()
	j := newMemJournal()
	gate := GateConfig{Commands: []GateCommand{
		{Name: "count", Argv: []string{"sh", "-c", "echo run >> gate-runs; exit 0"}},
	}}
	cfg := Config{
		Model:   "script-1",
		WorkDir: dir,
		Gate:    gate,
		Journal: j,
		RunID:   "r1",
		Budget:  Budget{MaxSteps: 20},
	}

	first := runScript(t, dir, cfg,
		toolStep("write", `{"path":"a.txt","content":"hello"}`),
		toolStep("finish", `{"status":"passed","summary":"wrote a.txt"}`),
	)
	if first.Status != StatusPassed || first.StopReason != StopFinished {
		t.Fatalf("first run: got %s/%s, want passed/finished (detail: %s)", first.Status, first.StopReason, first.Detail)
	}
	if _, ok := j.entry(4); !ok {
		t.Fatalf("journal has no entry at position 4: %+v", j.entries)
	}
	gateEntry, _ := j.entry(4)
	if gateEntry.Kind != EntryGate {
		t.Fatalf("position 4 kind = %q, want gate", gateEntry.Kind)
	}

	// Resume with a provider that errors on any live call: a full replay
	// never reaches it.
	cfg.Provider = &scriptProvider{err: errors.New("live model call on a fully replayed run")}
	second, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("resume returned infrastructure error: %v", err)
	}
	if second.Status != StatusPassed || second.StopReason != StopFinished {
		t.Fatalf("resumed run: got %s/%s, want passed/finished (detail: %s)", second.Status, second.StopReason, second.Detail)
	}
	if second.Summary != "wrote a.txt" {
		t.Fatalf("resumed summary = %q, want it rebuilt from the replayed finish", second.Summary)
	}
	if len(second.Changes) != 1 || second.Changes[0] != "a.txt" {
		t.Fatalf("resumed changes = %v, want [a.txt] rebuilt from replayed writes", second.Changes)
	}

	count, err := os.ReadFile(filepath.Join(dir, "gate-runs"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(count), "run\n"); got != 1 {
		t.Fatalf("gate ran %d times across both runs, want 1 (resume must replay the gate entry)", got)
	}
}
