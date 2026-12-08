package agentloop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/samcharles93/ai-sdk/chat"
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

// TestRunJournalledResumeAfterMutations verifies that a checkpointed Run with
// PreloadFiles, Preflight and Notes resumes cleanly after modifying a preloaded
// file and writing a note, without re-evaluating position 0 into ErrJournalDiverged,
// while a changed Mission still triggers ErrJournalDiverged.
func TestRunJournalledResumeAfterMutations(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n// v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	notes := FileNotesStore{Path: filepath.Join(dir, "AGENT_NOTES.md")}
	j := newMemJournal()

	baseCfg := Config{
		Model:        "script-1",
		WorkDir:      dir,
		Mission:      "update main.go and finish",
		PreloadFiles: []string{"main.go"},
		Preflight:    []GateCommand{{Name: "cat-main", Argv: []string{"cat", "main.go"}}},
		Notes:        notes,
		Journal:      j,
		RunID:        "r-mutate",
		Budget:       Budget{MaxSteps: 3},
	}

	// First attempt reads and overwrites main.go and appends a note, then exhausts MaxSteps=3.
	p1 := &scriptProvider{steps: []chat.Response{
		toolStep("read", `{"path":"main.go"}`),
		toolStep("write", `{"path":"main.go","content":"package main\n// v2\n","overwrite":true}`),
		toolStep("write_note", `{"note":"updated main.go","verified_by":"test"}`),
	}}
	cfg1 := baseCfg
	cfg1.Provider = p1
	first, err := Run(context.Background(), cfg1)
	if err != nil {
		t.Fatalf("first run returned error: %v", err)
	}
	if first.Status != StatusParked || first.StopReason != StopBudgetExhausted {
		t.Fatalf("first run: got %s/%s, want parked/budget_exhausted", first.Status, first.StopReason)
	}
	if len(first.Changes) != 1 || first.Changes[0] != "main.go" {
		t.Fatalf("first changes = %v, want [main.go]", first.Changes)
	}

	// Resume with a higher step budget and a provider that only handles the next step.
	p2 := &scriptProvider{steps: []chat.Response{
		toolStep("finish", `{"status":"passed","summary":"updated main.go and finished"}`),
	}}
	cfg2 := baseCfg
	cfg2.Provider = p2
	cfg2.Budget.MaxSteps = 10
	second, err := Run(context.Background(), cfg2)
	if err != nil {
		t.Fatalf("resumed run returned error: %v", err)
	}
	if second.Status != StatusPassed || second.StopReason != StopFinished {
		t.Fatalf("resumed run: got %s/%s, want passed/finished (detail: %s)", second.Status, second.StopReason, second.Detail)
	}
	if len(p2.requests) != 1 {
		t.Fatalf("resumed provider calls = %d, want 1 (prior steps replayed)", len(p2.requests))
	}
	if len(second.Changes) != 1 || second.Changes[0] != "main.go" {
		t.Fatalf("resumed changes = %v, want [main.go]", second.Changes)
	}

	// Resuming with a different mission must still diverge at position 0.
	cfgDiverge := baseCfg
	cfgDiverge.Provider = &scriptProvider{}
	cfgDiverge.Mission = "completely different mission"
	_, err = Run(context.Background(), cfgDiverge)
	if !errors.Is(err, ErrJournalDiverged) {
		t.Fatalf("changed mission error = %v, want ErrJournalDiverged", err)
	}
}
