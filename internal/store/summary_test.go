package store

import (
	"testing"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
)

// Ops can rewrite the summary while Fleet is deciding to send it. Sending the old text would use up the day.
func TestQueueSummaryRefusesTextThatChanged(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, err := OpenInMemoryDB()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	old := fleet.DailySummary{Day: "2026-12-23", AgentID: "ops", SessionID: "s", Body: "Old", CreatedAt: fleet.Now(), UpdatedAt: fleet.Now()}
	changed := old
	changed.Body = "New"
	changed.CreatedAt = fleet.NewTimestamp(old.CreatedAt.Time.Add(5 * time.Hour))
	for _, s := range []fleet.DailySummary{old, changed} {
		if err := db.SaveSummary(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := db.LatestSummary(ctx); err != nil || got.Body != "New" || !got.CreatedAt.Time.Equal(old.CreatedAt.Time) {
		t.Fatalf("got %+v, %v, want the new text at the old age", got, err)
	}
	queue := func(s fleet.DailySummary) bool {
		t.Helper()
		_, ok, err := db.QueueSummary(ctx, s, fleet.Now(), NewNotification{ID: fleet.NewNotificationID(), Source: fleet.NotifySourceSummary, DeliveryStatus: fleet.DeliveryPending, Body: s.Body})
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if queue(old) || !queue(changed) || queue(changed) {
		t.Fatal("want only the current text queued, once")
	}
	all, err := db.ListNotifications(ctx, nil, nil, 10)
	if err != nil || len(all) != 1 || all[0].Body != "New" {
		t.Fatalf("got %+v, %v, want one notification", all, err)
	}
}
