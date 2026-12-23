package daemon

import (
	"testing"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
)

func opsCaller() fleet.Caller {
	return fleet.AgentCaller(fleet.SessionAuth{SessionID: fleet.NewSessionID(), AgentID: "ops", Capabilities: []fleet.AgentCapability{fleet.CapDispatchAgents}})
}

func TestSummaryIsSentOnceAndOnlyIfUnread(t *testing.T) {
	t.Parallel()
	out := &recordingOutbound{}
	d := bootTestDaemon(t, fleet.DefaultConfig(), out)
	ctx := t.Context()
	at := func(after time.Duration) {
		t.Helper()
		if err := d.DeliverSummaryAt(ctx, time.Now().Add(after)); err != nil {
			t.Fatal(err)
		}
	}
	at(3 * time.Hour) // Nothing written yet.
	if _, err := d.WriteSummary(ctx, opsCaller(), "A quiet day."); err != nil {
		t.Fatal(err)
	}
	at(time.Hour)
	if len(out.notifications) != 0 {
		t.Fatalf("sent before the operator had time to read it: %v", out.notifications)
	}
	at(3 * time.Hour)
	at(4 * time.Hour)
	// Writing it again the same day mustn't send it again.
	s, err := d.WriteSummary(ctx, opsCaller(), "A quiet day, with one fix.")
	if err != nil {
		t.Fatal(err)
	}
	at(5 * time.Hour)
	if len(out.notifications) != 1 {
		t.Fatalf("sent %v, want it once", out.notifications)
	}
	got, err := d.LatestSummary(ctx, fleet.OperatorCaller())
	if err != nil || got.Body != "A quiet day, with one fix." || got.DeliveredAt == nil || got.Day != s.Day {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestReadSummaryIsNeverSent(t *testing.T) {
	t.Parallel()
	out := &recordingOutbound{}
	d := bootTestDaemon(t, fleet.DefaultConfig(), out)
	ctx := t.Context()
	s, err := d.WriteSummary(ctx, opsCaller(), "Two fixes shipped.")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.MarkSummarySeen(ctx, opsCaller(), s.Day); err == nil {
		t.Fatal("an agent marked the summary as read")
	}
	if err := d.MarkSummarySeen(ctx, fleet.OperatorCaller(), s.Day); err != nil {
		t.Fatal(err)
	}
	if err := d.DeliverSummaryAt(ctx, time.Now().Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if len(out.notifications) != 0 {
		t.Fatalf("sent one that was already read: %v", out.notifications)
	}
}

func TestSummaryIsForOpsAndNotSentLate(t *testing.T) {
	t.Parallel()
	out := &recordingOutbound{}
	d := bootTestDaemon(t, fleet.DefaultConfig(), out)
	ctx := t.Context()
	worker := fleet.AgentCaller(fleet.SessionAuth{SessionID: fleet.NewSessionID(), AgentID: "gs"})
	if _, err := d.WriteSummary(ctx, worker, "Hello"); err == nil {
		t.Fatal("a workspace agent wrote the summary")
	}
	if _, err := d.WriteSummary(ctx, opsCaller(), "Yesterday's news."); err != nil {
		t.Fatal(err)
	}
	if err := d.DeliverSummaryAt(ctx, time.Now().Add(30*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if len(out.notifications) != 0 {
		t.Fatalf("sent a stale summary: %v", out.notifications)
	}
}

// Telegram can be down when the summary goes out. The retry must still ask whether it's wanted.
func TestSummaryRetryStopsOnceReadOrStale(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		read bool
		back time.Duration
		want int
	}{
		"back soon": {false, 4 * time.Hour, 1},
		"read":      {true, 4 * time.Hour, 0},
		"next day":  {false, 30 * time.Hour, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			out := &recordingOutbound{}
			d := bootTestDaemon(t, fleet.DefaultConfig(), out)
			ctx, op := t.Context(), fleet.OperatorCaller()
			s, err := d.WriteSummary(ctx, opsCaller(), "Two fixes shipped.")
			if err != nil {
				t.Fatal(err)
			}
			out.fail.Store(true)
			if err := d.DeliverSummaryAt(ctx, time.Now().Add(3*time.Hour)); err != nil {
				t.Fatal(err)
			}
			if got, err := d.LatestSummary(ctx, op); err != nil || got.QueuedAt == nil || got.DeliveredAt != nil {
				t.Fatalf("got %+v, %v, want it queued and not yet delivered", got, err)
			}
			if tc.read {
				if err := d.MarkSummarySeen(ctx, op, s.Day); err != nil {
					t.Fatal(err)
				}
			}
			out.fail.Store(false)
			if err := d.FlushOutboxAt(ctx, time.Now().Add(tc.back)); err != nil {
				t.Fatal(err)
			}
			if len(out.notifications) != tc.want {
				t.Fatalf("sent %v, want %d", out.notifications, tc.want)
			}
		})
	}
}
