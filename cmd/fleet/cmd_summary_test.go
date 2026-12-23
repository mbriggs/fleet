package main

import (
	"testing"

	"github.com/mbriggs/fleet/internal/fleet"
)

// Reading the summary in a terminal has to count, or Fleet sends what the operator already read.
func TestSummaryShowCountsAsRead(t *testing.T) {
	h := startLiveTestHarness(t)
	run := func(want int, args ...string) {
		t.Helper()
		if code, err := executeArgs(args, h.paths); (err != nil || code != 0) != (want != 0) {
			t.Fatalf("fleet %v = %d, %v", args, code, err)
		}
	}
	run(0, "summary", "show")
	run(1, "summary", "write", "Not from Ops.")
	ops := fleet.AgentCaller(fleet.SessionAuth{SessionID: fleet.NewSessionID(), AgentID: "ops", Capabilities: []fleet.AgentCapability{fleet.CapDispatchAgents}})
	if _, err := h.daemon.WriteSummary(t.Context(), ops, "Two fixes shipped."); err != nil {
		t.Fatal(err)
	}
	run(0, "summary", "show", "--json")
	run(0, "sessions", "--no-skips")
	s, err := h.daemon.LatestSummary(t.Context(), fleet.OperatorCaller())
	if err != nil || s.SeenAt == nil {
		t.Fatalf("got %+v, %v, want it read", s, err)
	}
}
