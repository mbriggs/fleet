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

	run("ops", "keep", "--agent", "gs")
	run("ops", "keep", ref)
	policy := func() fleet.OpsPolicy {
		t.Helper()
		p, err := h.daemon.OpsPolicy(t.Context(), fleet.OperatorCaller())
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if p := policy(); len(p.HumanOnly) != 2 {
		t.Fatalf("%+v", p)
	}
	run("ops", "policy")
	run("ops", "unkeep", "--agent", "gs")
	run("ops", "unkeep", ref)
	for _, bad := range [][]string{{"ops", "keep"}, {"ops", "keep", "--agent", "nobody"}, {"ops", "allow", "everything"}, {"ops", "undo", "1"}, {"ops", "undo", "999"}} {
		if code, err := executeArgs(bad, h.paths); err == nil && code == 0 {
			t.Fatalf("fleet %v went through", bad)
		}
	}
	run("ops", "allow", "dismiss")
	if p := policy(); len(p.HumanOnly) != 0 || p.Level != fleet.OpsLevelDismiss {
		t.Fatalf("%+v", p)
	}

	if s, err = h.daemon.SendMessage(t.Context(), fleet.OperatorCaller(), "gs", "check again", new(fleet.HandoffAsk)); err != nil {
		t.Fatal(err)
	}
	if _, err = h.daemon.WaitForSession(t.Context(), s.ID); err != nil {
		t.Fatal(err)
	}
	if items, err = h.daemon.ListThreads(t.Context(), fleet.OperatorCaller(), fleet.ThreadFilter{NeedsReview: true}); err != nil || len(items) != 1 {
		t.Fatal(items, err)
	}
	ops := fleet.AgentCaller(fleet.SessionAuth{AgentID: "ops", SessionID: s.ID, ReviewOnly: true, Capabilities: []fleet.AgentCapability{fleet.CapDispatchAgents}})
	a, err := h.daemon.ReviewThread(t.Context(), ops, items[0].ID.String(), fleet.OpsReview{Revision: items[0].Revision, Action: "dismiss", Reason: "Answered", Evidence: "Done", Ground: fleet.GroundAnswered, RuledOut: fleet.OpsRisks})
	if err != nil || a.Held != "" {
		t.Fatal(a, err)
	}
	run("ops", "undo", "#"+strconv.FormatInt(a.ID, 10))
	if p := policy(); p.Level != fleet.OpsLevelOff || p.StoppedBy != a.ID {
		t.Fatalf("%+v", p)
	}
	run("ops", "policy")
}
