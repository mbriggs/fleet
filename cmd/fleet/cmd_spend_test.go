package main

import (
	"strings"
	"testing"

	"github.com/mbriggs/fleet/internal/fleet"
)

// A run without a cost must not pass for a free one.
func TestSpendAddsUpDaysAndCountsUnpricedRuns(t *testing.T) {
	var out strings.Builder
	rows := []fleet.SpendRow{
		{Day: "2026-12-23", AgentID: "web", Runs: 1, InputTokens: 100, OutputTokens: 10, CostUSD: 1.25},
		{Day: "2026-12-22", AgentID: "web", Runs: 2, InputTokens: 200, OutputTokens: 20, CostUSD: 0.25, UnpricedRuns: 1},
		{Day: "2026-12-22", AgentID: "ops", RoutineID: "patrol", Runs: 3, InputTokens: 900, UnpricedRuns: 3},
	}
	if err := printSpend(&out, rows); err != nil {
		t.Fatal(err)
	}
	var got []string
	for line := range strings.Lines(out.String()) {
		got = append(got, strings.Join(strings.Fields(line), " "))
	}
	want := []string{"web - 3 300 30 $1.50 1", "ops patrol 3 900 0 $0.00 3", "total - 6 1200 30 $1.50 4"}
	if len(got) != 4 || strings.Join(got[1:], "|") != strings.Join(want, "|") {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestSpendCommand(t *testing.T) {
	h := startLiveTestHarness(t)
	for _, args := range [][]string{{"spend"}, {"spend", "--json"}} {
		if code, err := executeArgs(args, h.paths); err != nil || code != 0 {
			t.Fatalf("fleet %v = %d, %v", args, code, err)
		}
	}
	if code, err := executeArgs([]string{"spend", "--days", "0"}, h.paths); err == nil && code == 0 {
		t.Fatal("0 days was accepted")
	}
}
