package web

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/mbriggs/fleet/internal/api"
	"github.com/mbriggs/fleet/internal/fleet"
)

// apiSnapshot sends a snapshot only if it differs from the one the app already has.
func (h handlers) apiSnapshot(w http.ResponseWriter, r *http.Request) {
	snap, err := h.snapshot(r.Context(), callerFromRequest(r), time.Now())
	if err != nil {
		writeError(w, err)
		return
	}
	body, err := json.Marshal(snap)
	if err != nil {
		writeError(w, err)
		return
	}
	sum := sha256.Sum256(body)
	tag := `"` + hex.EncodeToString(sum[:16]) + `"`
	head := w.Header()
	head.Set("ETag", tag)
	head.Set("Cache-Control", "no-cache")
	head.Set("Vary", "Accept-Encoding")
	if r.Header.Get("If-None-Match") == tag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	head.Set("Content-Type", "application/json")
	if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		_, _ = w.Write(body)
		return
	}
	head.Set("Content-Encoding", "gzip")
	zip, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
	_, _ = zip.Write(body)
	_ = zip.Close()
}

func (h handlers) snapshot(ctx context.Context, caller fleet.Caller, now time.Time) (api.SnapshotResponse, error) {
	var out api.SnapshotResponse
	yesterday := fleet.NewTimestamp(now.Add(-24 * time.Hour))

	health, err := h.d.HealthSummary(ctx, caller)
	if err != nil {
		return out, err
	}
	out.Health = api.SnapshotHealth{
		Version:            fleet.Version,
		TrippedCircuits:    health.TrippedCircuits,
		Telegram:           api.SnapshotTelegram{State: health.Telegram.State},
		OpsChecks:          health.OpsChecks,
		MacOSNotifications: h.d.Config().MacOSNotifications,
	}
	if health.OpsWatchdog != nil {
		out.Health.OpsWatchdog.ConsecutiveAlerts = health.OpsWatchdog.ConsecutiveAlerts
	}

	pending := fleet.QuestionPending
	questions, err := h.d.ListQuestions(ctx, caller, &pending, 500)
	if err != nil {
		return out, err
	}
	out.Questions = mapped(questions, api.ToQuestionDTO)

	if out.Threads, err = h.d.ListThreads(ctx, caller, fleet.ThreadFilter{Limit: 200}); err != nil {
		return out, err
	}

	agents, err := h.d.ListAgentSummaries(ctx, caller)
	if err != nil {
		return out, err
	}
	out.Agents = mapped(agents, api.ToAgentSummaryDTO)

	sessions, err := h.d.ListSessionsSince(ctx, caller, nil, api.SnapshotSessions, &yesterday)
	if err != nil {
		return out, err
	}
	out.Sessions = mapped(sessions, api.ToSessionSummaryDTO)
	out.SessionsPartial = len(sessions) == api.SnapshotSessions

	if out.Work, err = h.d.OpenWork(ctx, caller, nil); err != nil {
		return out, err
	}
	if out.Summary, err = h.d.LatestSummary(ctx, caller); err != nil {
		return out, err
	}

	if health.FailedNotifications > 0 {
		sent, err := h.d.ListNotifications(ctx, caller, nil, &yesterday, 500)
		if err != nil {
			return out, err
		}
		for _, n := range sent {
			if n.DeliveryStatus == fleet.DeliveryFailed {
				out.Undelivered = append(out.Undelivered, api.ToNotificationDTO(n))
			}
		}
	}
	return out, nil
}

func mapped[T, U any](rows []T, to func(T) U) []U {
	out := make([]U, len(rows))
	for i, row := range rows {
		out[i] = to(row)
	}
	return out
}
