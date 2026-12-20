package main

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/mbriggs/fleet/internal/fleet"
)

func TestOpsReviewCLI(t *testing.T) {
	h := startLiveTestHarness(t)
	run := func(args ...string) {
		t.Helper()
		if code, err := executeArgs(args, h.paths); err != nil || code != 0 {
			t.Fatalf("fleet %v = %d, %v", args, code, err)
		}
	}
	run("agent", "init", "ops", "--template", "ops", "--harness", "script")
	run("routine", "init", "ops:review", "--template", "thread-review")
	dir := filepath.Join(h.paths.AgentsDir, "gs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "agent.md"), []byte("---\nname: gs\nharness: script\nworkspace: readonly\ndelivery: report\n---\necho FLEET_SUMMARY=done\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := h.daemon.SendMessage(t.Context(), fleet.OperatorCaller(), "gs", "check", new(fleet.HandoffAsk))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.daemon.WaitForSession(t.Context(), s.ID); err != nil {
		t.Fatal(err)
	}
	items, err := h.daemon.ListThreads(t.Context(), fleet.OperatorCaller(), fleet.ThreadFilter{NeedsReview: true})
	if err != nil || len(items) != 1 {
		t.Fatal(items, err)
	}
	run("thread", "list", "--needs-review", "--json")
	ref := items[0].ID.String()
	run("thread", "review", ref, "--revision", strconv.FormatInt(items[0].Revision, 10), "--verdict", "watching", "--revisit", "latency increases", "Below budget")
	run("ops", "log", "--thread", ref, "--json")
	run("ops", "log")
}
