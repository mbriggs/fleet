package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/store"
)

const (
	outboxMaxAttempts         = 6
	outboxFlushBatchLimit     = 50
	replyChannelTelegram      = "telegram"
	telegramConnectingMessage = "Telegram is still connecting; waiting for its secrets"
	telegramUnavailMessage    = "Telegram enabled in config.toml but client is unavailable (check secrets.toml)"
)

var outboxBackoffScheduleSecs = []uint64{10, 30, 90, 240, 600}

func outboxNextRetryAt(now time.Time, attempts int) *fleet.Timestamp {
	if attempts >= outboxMaxAttempts {
		return nil
	}
	idx := attempts - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(outboxBackoffScheduleSecs) {
		idx = len(outboxBackoffScheduleSecs) - 1
	}
	ts := fleet.NewTimestamp(now.UTC().Add(fleet.SafeSecondsDuration(outboxBackoffScheduleSecs[idx])))
	return &ts
}

func (d *Daemon) initialOutboxState(now time.Time) (fleet.DeliveryStatus, *fleet.Timestamp) {
	if d.channel() != nil || d.connecting.Load() {
		ts := fleet.NewTimestamp(now.UTC())
		return fleet.DeliveryPending, &ts
	}
	if d.Config().Telegram.Enabled {
		return fleet.DeliveryFailed, nil
	}
	return fleet.DeliveryLocalOnly, nil
}

func (d *Daemon) sendNotificationInternal(
	ctx context.Context,
	sessionID *fleet.SessionID,
	agentID *fleet.AgentID,
	source fleet.NotificationSource,
	body string,
) (fleet.NotificationID, error) {
	notif, err := d.db.CreateNotification(ctx, d.newNotification(sessionID, agentID, source, body))
	if err != nil {
		return "", err
	}
	d.announceNotification(ctx, notif)
	return notif.ID, nil
}

func (d *Daemon) newNotification(sessionID *fleet.SessionID, agentID *fleet.AgentID, source fleet.NotificationSource, body string) store.NewNotification {
	initStatus, nextAt := d.initialOutboxState(time.Now().UTC())
	var initErr *string
	if initStatus == fleet.DeliveryFailed {
		msg := telegramUnavailMessage
		initErr = &msg
		slog.Warn("outbound notification delivery failed", "error", msg)
		d.ReportTelegramDeliveryFailure(msg)
	}

	return store.NewNotification{
		ID:             fleet.NewNotificationID(),
		SessionID:      sessionID,
		AgentID:        agentID,
		Source:         source,
		DeliveryStatus: initStatus,
		NextDeliveryAt: nextAt,
		DeliveryError:  initErr,
		Body:           body,
	}
}

// announceNotification sends a saved notification wherever it can go now. The outbox retries what fails.
func (d *Daemon) announceNotification(ctx context.Context, notif fleet.NotificationRecord) {
	if d.channel() != nil {
		notif = d.attemptNotificationDelivery(ctx, notif, time.Now().UTC())
	}

	forceMacOS := shouldForceMacOSFallback(notif.Source, notif.DeliveryStatus)
	if d.Config().MacOSNotifications || forceMacOS {
		title := "fleet"
		if notif.AgentID != nil {
			title = fmt.Sprintf("fleet · %s", *notif.AgentID)
		}
		SendMacOSNotification(ctx, title, notif.Body)
	}

	d.emit(fleet.DomainEvent{Type: fleet.DomainNotificationCreated, Notification: &notif})
}

// The immediate sender and scheduler can observe the same pending row.
// Boot enforces one daemon per database. Reserve just this ID during I/O.
func (d *Daemon) reserveDelivery(ctx context.Context, id any, attempts int) bool {
	if _, busy := d.delivering.LoadOrStore(id, struct{}{}); busy {
		return false
	}
	current, err := d.db.DeliveryCurrent(ctx, id, attempts)
	if err != nil {
		slog.Warn("checking pending delivery", "id", id, "error", err)
	}
	if !current {
		d.delivering.Delete(id)
	}
	return current
}

func (d *Daemon) attemptNotificationDelivery(ctx context.Context, notif fleet.NotificationRecord, now time.Time) fleet.NotificationRecord {
	if !d.reserveDelivery(ctx, notif.ID, notif.DeliveryAttempts) {
		return notif
	}
	defer d.delivering.Delete(notif.ID)
	attempts := notif.DeliveryAttempts + 1
	ids, err := d.channel().SendNotification(ctx, notif.AgentID, notif.Body)
	d.recordDeliveredChunks(ctx, ids, d.sessionThreadID(ctx, notif.SessionID), nil, fleet.TelegramMsgNotification)
	if err == nil {
		d.ReportTelegramDeliveryOK()
		ext := lastChunkID(ids)
		upd := store.OutboxDeliveryUpdate{
			Status:     fleet.DeliveryDelivered,
			Attempts:   attempts,
			ExternalID: ext,
		}
		if uerr := d.db.UpdateNotificationDelivery(ctx, notif.ID, upd); uerr != nil {
			slog.Warn("failed updating delivered notification", "id", notif.ID, "error", uerr)
		}
		notif.DeliveryStatus = fleet.DeliveryDelivered
		notif.DeliveryAttempts = attempts
		notif.NextDeliveryAt = nil
		notif.DeliveryError = nil
		notif.ExternalID = ext
		return notif
	}

	errStr := err.Error()
	slog.Warn("outbound notification delivery failed", "id", notif.ID, "attempt", attempts, "error", errStr)
	d.ReportTelegramDeliveryFailure(errStr)
	nextAt := outboxNextRetryAt(now, attempts)
	upd := store.OutboxDeliveryUpdate{
		Status:   fleet.DeliveryFailed,
		Attempts: attempts,
		NextAt:   nextAt,
		ErrMsg:   &errStr,
	}
	if uerr := d.db.UpdateNotificationDelivery(ctx, notif.ID, upd); uerr != nil {
		slog.Warn("failed updating notification retry state", "id", notif.ID, "error", uerr)
	}
	notif.DeliveryStatus = fleet.DeliveryFailed
	notif.DeliveryAttempts = attempts
	notif.NextDeliveryAt = nextAt
	notif.DeliveryError = &errStr
	return notif
}

func (d *Daemon) deliverQuestionOutbound(ctx context.Context, q fleet.QuestionRecord) {
	now := time.Now().UTC()
	if d.channel() != nil {
		d.attemptQuestionDelivery(ctx, q, now)
	} else if d.Config().Telegram.Enabled && !d.connecting.Load() {
		errStr := telegramUnavailMessage
		d.ReportTelegramDeliveryFailure(errStr)
		_ = d.db.UpdateQuestionDelivery(ctx, q.ID, store.OutboxDeliveryUpdate{
			Status: fleet.DeliveryFailed,
			ErrMsg: &errStr,
		})
	}
	if d.Config().MacOSNotifications {
		title := "fleet question"
		if q.AgentID != nil {
			title = fmt.Sprintf("fleet · %s", *q.AgentID)
		}
		SendMacOSNotification(ctx, title, q.Body)
	}
}

func (d *Daemon) attemptQuestionDelivery(ctx context.Context, q fleet.QuestionRecord, now time.Time) {
	if !d.reserveDelivery(ctx, q.ID, q.DeliveryAttempts) {
		return
	}
	defer d.delivering.Delete(q.ID)
	attempts := q.DeliveryAttempts + 1
	ids, err := d.channel().SendQuestion(ctx, q.ID, q.AgentID, q.Body, q.Options)
	msgKind := fleet.TelegramMsgQuestion
	if q.ToolApproval != nil {
		msgKind = fleet.TelegramMsgApproval
	}
	qid := q.ID
	d.recordDeliveredChunks(ctx, ids, d.sessionThreadID(ctx, q.SessionID), &qid, msgKind)
	if err == nil {
		d.ReportTelegramDeliveryOK()
		if uerr := d.db.UpdateQuestionDelivery(ctx, q.ID, store.OutboxDeliveryUpdate{
			Status:     fleet.DeliveryDelivered,
			Attempts:   attempts,
			ExternalID: lastChunkID(ids),
		}); uerr != nil {
			slog.Warn("failed updating delivered question", "id", q.ID, "error", uerr)
		}
		return
	}

	errStr := err.Error()
	slog.Warn("outbound question delivery failed", "id", q.ID, "attempt", attempts, "error", errStr)
	d.ReportTelegramDeliveryFailure(errStr)
	nextAt := outboxNextRetryAt(now, attempts)
	if uerr := d.db.UpdateQuestionDelivery(ctx, q.ID, store.OutboxDeliveryUpdate{
		Status:   fleet.DeliveryFailed,
		Attempts: attempts,
		NextAt:   nextAt,
		ErrMsg:   &errStr,
	}); uerr != nil {
		slog.Warn("failed updating question retry state", "id", q.ID, "error", uerr)
	}
}

func (d *Daemon) enqueueAndDeliverSessionReply(ctx context.Context, done fleet.SessionRecord) {
	if done.Status == fleet.StatusParked || done.ReplyChannel == nil || *done.ReplyChannel != replyChannelTelegram {
		return
	}
	body := d.formatTelegramSessionReply(ctx, done)
	if body == "" {
		_ = d.db.SetSessionReplyChannel(ctx, done.ID, nil)
		return
	}
	now := time.Now().UTC()
	initStatus, nextAt := d.initialOutboxState(now)
	rec, enqueued, err := d.db.EnqueueSessionReply(ctx, done.ID, done.AgentID, replyChannelTelegram, body, initStatus, nextAt)
	if err != nil {
		slog.Warn("failed enqueueing durable session reply", "session", done.ID, "error", err)
		return
	}
	if !enqueued || d.channel() == nil {
		return
	}
	d.attemptOutboundReplyDelivery(ctx, rec, now)
}

func (d *Daemon) attemptOutboundReplyDelivery(ctx context.Context, rec fleet.OutboundReplyRecord, now time.Time) {
	if !d.reserveDelivery(ctx, rec.ID, rec.DeliveryAttempts) {
		return
	}
	defer d.delivering.Delete(rec.ID)
	attempts := rec.DeliveryAttempts + 1
	ids, err := d.channel().SendReply(ctx, rec.Body)
	d.recordDeliveredChunks(ctx, ids, d.sessionThreadID(ctx, rec.SessionID), nil, fleet.TelegramMsgThreadReply)
	if err == nil {
		d.ReportTelegramDeliveryOK()
		if uerr := d.db.UpdateOutboundReplyDelivery(ctx, rec.ID, store.OutboxDeliveryUpdate{
			Status:     fleet.DeliveryDelivered,
			Attempts:   attempts,
			ExternalID: lastChunkID(ids),
		}); uerr != nil {
			slog.Warn("failed updating delivered outbound reply", "id", rec.ID, "error", uerr)
		}
		return
	}

	errStr := err.Error()
	slog.Warn("outbound reply delivery failed", "id", rec.ID, "attempt", attempts, "error", errStr)
	d.ReportTelegramDeliveryFailure(errStr)
	nextAt := outboxNextRetryAt(now, attempts)
	if uerr := d.db.UpdateOutboundReplyDelivery(ctx, rec.ID, store.OutboxDeliveryUpdate{
		Status:   fleet.DeliveryFailed,
		Attempts: attempts,
		NextAt:   nextAt,
		ErrMsg:   &errStr,
	}); uerr != nil {
		slog.Warn("failed updating outbound reply retry state", "id", rec.ID, "error", uerr)
	}
}

// FlushOutboxAt delivers any due pending or retryable notifications, questions, and ops replies.
func (d *Daemon) FlushOutboxAt(ctx context.Context, now time.Time) error {
	if d.channel() == nil {
		return nil
	}
	nowTS := fleet.NewTimestamp(now.UTC())
	if err := d.db.ClearStaleQuestionDeliveries(ctx); err != nil {
		slog.Warn("clearing stale question deliveries failed", "error", err)
	}
	if err := d.db.ClearOutdatedSummaryDeliveries(ctx, fleet.NewTimestamp(now.UTC().Add(-summaryStale))); err != nil {
		slog.Warn("clearing outdated summary deliveries failed", "error", err)
	}

	var firstErr error
	recordErr := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	if notifs, err := d.db.ListDueNotificationDeliveries(ctx, nowTS, outboxFlushBatchLimit); err != nil {
		recordErr(err)
	} else {
		for _, n := range notifs {
			d.attemptNotificationDelivery(ctx, n, now)
		}
	}

	if questions, err := d.db.ListDueQuestionDeliveries(ctx, nowTS, outboxFlushBatchLimit); err != nil {
		recordErr(err)
	} else {
		for _, q := range questions {
			d.attemptQuestionDelivery(ctx, q, now)
		}
	}

	if replies, err := d.db.ListDueOutboundReplies(ctx, nowTS, outboxFlushBatchLimit); err != nil {
		recordErr(err)
	} else {
		for _, r := range replies {
			d.attemptOutboundReplyDelivery(ctx, r, now)
		}
	}
	return firstErr
}

// FormatTelegramReply renders the final reply sent back to Telegram for a completed or failed ops session.
func FormatTelegramReply(done fleet.SessionRecord) string {
	switch done.Status {
	case fleet.StatusCompleted:
		if done.Summary == nil {
			return ""
		}
		if strings.TrimSpace(*done.Summary) == "" {
			return ""
		}
		return *done.Summary
	case fleet.StatusParked:
		return ""
	default:
		return "I couldn’t finish that request. I saved the details in Fleet."
	}
}

func (d *Daemon) formatTelegramSessionReply(ctx context.Context, done fleet.SessionRecord) string {
	body := FormatTelegramReply(done)
	if body == "" || done.ThreadID == nil {
		return body
	}
	thr, ok, err := d.db.GetThread(ctx, *done.ThreadID)
	if err != nil || !ok {
		return body
	}
	if thr.Key != nil && *thr.Key == agentInboxThreadKey {
		return body
	}
	ref := thr.ID.Short()
	if thr.Key != nil && *thr.Key != "" {
		ref = *thr.Key
	}
	return fmt.Sprintf("[%s · %s]\n\n%s", thr.AgentID, ref, body)
}

func (d *Daemon) sessionThreadID(ctx context.Context, sessionID *fleet.SessionID) *fleet.ThreadID {
	if sessionID == nil {
		return nil
	}
	sess, ok, err := d.db.GetSession(ctx, *sessionID)
	if err != nil || !ok || sess.ThreadID == nil {
		return nil
	}
	tid := *sess.ThreadID
	return &tid
}

func (d *Daemon) recordDeliveredChunks(
	ctx context.Context,
	ids []string,
	threadID *fleet.ThreadID,
	questionID *fleet.QuestionID,
	kind fleet.TelegramMessageKind,
) {
	if len(ids) == 0 {
		return
	}
	records := make([]fleet.TelegramMessageRecord, 0, len(ids))
	for _, raw := range ids {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		records = append(records, fleet.TelegramMessageRecord{
			MessageID:  trimmed,
			ThreadID:   threadID,
			QuestionID: questionID,
			Kind:       kind,
		})
	}
	if err := d.db.RecordTelegramMessages(ctx, records); err != nil {
		slog.Warn("recording telegram message chunks failed", "kind", kind, "count", len(records), "error", err)
	}
}

func lastChunkID(ids []string) *string {
	for i := len(ids) - 1; i >= 0; i-- {
		if trimmed := strings.TrimSpace(ids[i]); trimmed != "" {
			return &trimmed
		}
	}
	return nil
}
