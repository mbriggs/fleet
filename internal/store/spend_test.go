package store

import (
	"testing"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
)

// An evening run belongs to that evening's day, though it's already the next one in UTC.
func TestSpendFollowsTheLocalDay(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, err := OpenInMemoryDB()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	zone := time.FixedZone("EST", -5*3600)
	add := func(at time.Time, routine string, harness fleet.HarnessKind, tokens int64, cost any) fleet.SessionID {
		t.Helper()
		id, rid := fleet.NewSessionID(), fleet.RoutineID(routine)
		if _, err := db.InsertSession(ctx, NewSession{ID: id, AgentID: "web", Trigger: fleet.TriggerSchedule, Snapshot: testSnapshot(harness, &rid), Workdir: "/tmp", WorkspaceMode: fleet.ResolvedReadonly, Prompt: "p", LogPath: "/tmp/log"}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.db.ExecContext(ctx, "UPDATE sessions SET status='completed', created_at=?, input_tokens=?, output_tokens=1, cost_usd=? WHERE id=?", fleet.NewTimestamp(at.UTC()), tokens, cost, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	evening := time.Date(2026, 12, 22, 22, 0, 0, 0, zone)
	add(evening, "nightly", fleet.HarnessClaude, 100, 0.5)
	dear := add(evening.Add(time.Minute), "nightly", fleet.HarnessClaude, 200, 2.0)
	add(evening.Add(3*time.Hour), "nightly", fleet.HarnessCodex, 300, nil)
	add(evening.Add(-48*time.Hour), "nightly", fleet.HarnessClaude, 999, 9.0)

	got, err := db.Spend(ctx, time.Date(2026, 12, 22, 0, 0, 0, 0, zone))
	if err != nil {
		t.Fatal(err)
	}
	want := []fleet.SpendRow{
		{Day: "2026-12-23", AgentID: "web", RoutineID: "nightly", Harness: "codex", Runs: 1, InputTokens: 300, OutputTokens: 1, UnpricedRuns: 1},
		{Day: "2026-12-22", AgentID: "web", RoutineID: "nightly", Harness: "claude", Runs: 2, InputTokens: 300, OutputTokens: 2, CostUSD: 2.5},
	}
	if len(got.Rows) != 2 || got.Rows[0] != want[0] || got.Rows[1] != want[1] {
		t.Fatalf("got %+v, want %+v", got.Rows, want)
	}
	if len(got.Runs) != 2 || got.Runs[0].SessionID != dear {
		t.Fatalf("got %+v, want the two priced runs, the dearest first", got.Runs)
	}
}
