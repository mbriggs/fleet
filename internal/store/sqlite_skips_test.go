package store

import (
	"context"
	"testing"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
)

// Checks that run every few minutes must not push real runs off the list, and a check that found a
// problem must never be dropped.
func TestListSessionsWithoutOldSkips(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := OpenInMemoryDB()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	now := time.Now().UTC()
	add := func(status, outcome string, ago time.Duration) fleet.SessionID {
		t.Helper()
		id, rid := fleet.NewSessionID(), fleet.RoutineID("review")
		if _, err := db.InsertSessionIfIdle(ctx, NewSession{ID: id, AgentID: "ops", Trigger: fleet.TriggerSchedule, Snapshot: testSnapshot(fleet.HarnessScript, &rid), Workdir: "/tmp", WorkspaceMode: fleet.ResolvedReadonly, Prompt: "check", LogPath: "/tmp/log"}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.db.ExecContext(ctx, "UPDATE sessions SET status = ?, outcome = ?, created_at = ? WHERE id = ?", status, outcome, fleet.NewTimestamp(now.Add(-ago)), id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	work := add("completed", "healthy", 50*time.Hour)
	blocked := add("skipped", "blocked", 49*time.Hour)
	for i := range 5 {
		add("skipped", "", 48*time.Hour+time.Duration(i)*time.Minute)
	}
	recent := add("skipped", "", time.Hour)

	agent := fleet.AgentID("ops")
	got, err := db.ListSessionsWithoutOldSkips(ctx, &agent, 3, fleet.NewTimestamp(now.Add(-24*time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	var ids []fleet.SessionID
	for _, s := range got {
		ids = append(ids, s.ID)
	}
	if len(ids) != 3 || ids[0] != recent || ids[1] != blocked || ids[2] != work {
		t.Fatalf("got %v, want the recent check, the blocked one and the run", ids)
	}
}
