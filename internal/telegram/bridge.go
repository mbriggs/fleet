package telegram

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode"

	"github.com/mbriggs/fleet/internal/daemon"
	"github.com/mbriggs/fleet/internal/fleet"
)

// Outbound adapts *Client to daemon.Outbound.
type Outbound struct {
	client *Client
}

// NewOutbound wraps a Telegram Client as a daemon.Outbound channel.
func NewOutbound(client *Client) *Outbound {
	return &Outbound{client: client}
}

func (o *Outbound) SendNotification(ctx context.Context, agentID *fleet.AgentID, body string) ([]string, error) {
	return o.client.SendNotification(ctx, agentID, body)
}

func (o *Outbound) SendQuestion(ctx context.Context, questionID fleet.QuestionID, agentID *fleet.AgentID, body string, options []string) ([]string, error) {
	return o.client.SendQuestion(ctx, questionID, agentID, body, options)
}

func (o *Outbound) SendReply(ctx context.Context, body string) ([]string, error) {
	return o.client.SendMessage(ctx, body)
}

// RunPollingLoop runs the long-polling Telegram inbound loop until the daemon shuts down.
func RunPollingLoop(client *Client, d *daemon.Daemon) {
	shutdownCtx := d.ShutdownContext()
	offset, err := d.GetTelegramOffset(shutdownCtx)
	if err != nil {
		offset = 0
	}

	backoff := 2 * time.Second
	for {
		if shutdownCtx.Err() != nil {
			return
		}
		batch, err := client.PollUpdates(shutdownCtx, offset, 25)
		if err != nil {
			if shutdownCtx.Err() != nil {
				return
			}
			slog.Warn("Telegram poll failed", "error", err, "backoff_secs", int(backoff.Seconds()))
			d.ReportTelegramPollError(err.Error())
			timer := time.NewTimer(backoff)
			select {
			case <-shutdownCtx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			backoff *= 2
			if backoff > 60*time.Second {
				backoff = 60 * time.Second
			}
			continue
		}

		backoff = 2 * time.Second
		d.ReportTelegramPollOK()
		offset = processUpdateBatch(shutdownCtx, client, d, offset, batch)
	}
}

func processUpdateBatch(
	ctx context.Context,
	client *Client,
	d *daemon.Daemon,
	offset int64,
	batch PollBatch,
) int64 {
	i := 0
	for i < len(batch.Updates) {
		update := batch.Updates[i]
		if update.Event.Kind == InboundFreeformMessage {
			texts := []string{update.Event.Text}
			maxID := update.UpdateID
			j := i + 1
			for j < len(batch.Updates) && batch.Updates[j].Event.Kind == InboundFreeformMessage {
				texts = append(texts, batch.Updates[j].Event.Text)
				if batch.Updates[j].UpdateID > maxID {
					maxID = batch.Updates[j].UpdateID
				}
				j++
			}
			forwardToOps(ctx, client, d, strings.Join(texts, "\n\n"))
			if next := maxID + 1; next > offset {
				offset = next
				if err := d.SetTelegramOffset(ctx, offset); err != nil {
					slog.Warn("failed to persist Telegram offset", "error", err)
				}
			}
			i = j
			continue
		}

		handleInboundEvent(ctx, client, d, update.Event)
		if next := update.UpdateID + 1; next > offset {
			offset = next
			if err := d.SetTelegramOffset(ctx, offset); err != nil {
				slog.Warn("failed to persist Telegram offset", "error", err)
			}
		}
		i++
	}
	if batch.NextOffset != nil && *batch.NextOffset > offset {
		offset = *batch.NextOffset
		if err := d.SetTelegramOffset(ctx, offset); err != nil {
			slog.Warn("failed to persist Telegram offset", "error", err)
		}
	}
	return offset
}

func handleInboundEvent(ctx context.Context, client *Client, d *daemon.Daemon, ev InboundEvent) {
	switch ev.Kind {
	case InboundCallbackAnswer:
		handleCallbackAnswer(ctx, client, d, ev.CallbackID, ev.QuestionID, ev.OptionIndex)
	case InboundReplyToMessage:
		handleReplyMessage(ctx, client, d, ev.ReplyToExternalID, ev.Text)
	case InboundSlashCommand:
		reply := HandleSlashCommand(ctx, d, ev.Command, ev.Args)
		_, _ = client.SendMessage(ctx, reply)
	case InboundFreeformMessage:
		forwardToOps(ctx, client, d, ev.Text)
	}
}

func safeTelegramError(err error) string {
	var fe *fleet.Error
	if errors.As(err, &fe) {
		switch fe.Kind {
		case fleet.ErrNotFound,
			fleet.ErrInvalidInput,
			fleet.ErrConflict,
			fleet.ErrForbidden,
			fleet.ErrInvalidTransition:
			return fe.Error()
		default:
			// Internal and infrastructure errors stay redacted from Telegram replies.
		}
	}
	return "internal daemon error (check fleet logs)"
}

func handleCallbackAnswer(ctx context.Context, client *Client, d *daemon.Daemon, callbackID string, questionID fleet.QuestionID, optionIndex int) {
	answer, msg := resolveCallbackOption(ctx, d, questionID, optionIndex)
	feedback := msg
	if msg == "" {
		if _, _, err := d.AnswerQuestion(ctx, fleet.OperatorCaller(), questionID, answer); err != nil {
			feedback = "Error: " + safeTelegramError(err)
		} else {
			feedback = "Answered: " + answer
		}
	}
	_ = client.AnswerCallback(ctx, callbackID, feedback)
}

func resolveCallbackOption(ctx context.Context, d *daemon.Daemon, questionID fleet.QuestionID, optionIndex int) (string, string) {
	q, err := d.GetQuestion(ctx, fleet.OperatorCaller(), questionID)
	if err != nil || q == nil {
		return "", "Question not found"
	}
	if q.Status != fleet.QuestionPending {
		return "", "Already answered"
	}
	if optionIndex < 0 || optionIndex >= len(q.Options) {
		return "", "Invalid option"
	}
	return q.Options[optionIndex], ""
}

func handleReplyMessage(ctx context.Context, client *Client, d *daemon.Daemon, replyToExternalID, text string) {
	if rec, err := d.LookupTelegramMessage(ctx, fleet.OperatorCaller(), replyToExternalID); err == nil && rec != nil {
		if routeRecordedTelegramReply(ctx, client, d, rec, text) {
			return
		}
	}
	q, err := d.FindQuestionByExternalID(ctx, fleet.OperatorCaller(), replyToExternalID)
	if err == nil && q != nil && q.Status == fleet.QuestionPending {
		reply := answerQuestionReply(ctx, d, q.ID, text)
		_, _ = client.SendMessage(ctx, reply)
		return
	}
	if strings.HasPrefix(text, "/") {
		cmd, args := splitSlashCommand(text)
		reply := HandleSlashCommand(ctx, d, cmd, args)
		_, _ = client.SendMessage(ctx, reply)
		return
	}
	// Identify the referenced alert without elevating its untrusted body
	// into an instruction from the operator.
	if recent, err := d.ListNotifications(ctx, fleet.OperatorCaller(), nil, nil, 100); err == nil {
		text = withAlertReference(recent, replyToExternalID, text)
	}
	forwardToOps(ctx, client, d, text)
}

func routeRecordedTelegramReply(ctx context.Context, client *Client, d *daemon.Daemon, rec *fleet.TelegramMessageRecord, text string) bool {
	if rec.QuestionID != nil {
		if q, err := d.GetQuestion(ctx, fleet.OperatorCaller(), *rec.QuestionID); err == nil && q != nil && q.Status == fleet.QuestionPending {
			reply := answerQuestionReply(ctx, d, q.ID, text)
			_, _ = client.SendMessage(ctx, reply)
			return true
		}
	}
	if strings.HasPrefix(text, "/") {
		cmd, args := splitSlashCommand(text)
		reply := HandleSlashCommand(ctx, d, cmd, args)
		_, _ = client.SendMessage(ctx, reply)
		return true
	}
	if rec.ThreadID == nil {
		return false
	}
	if _, _, err := d.ReplyTelegramThread(ctx, fleet.OperatorCaller(), *rec.ThreadID, text); err != nil {
		_, _ = client.SendMessage(ctx, "Could not reply to thread: "+safeTelegramError(err))
	}
	return true
}

func withAlertReference(recent []fleet.NotificationRecord, externalID, text string) string {
	for _, n := range recent {
		if externalID == "" || n.ExternalID == nil || *n.ExternalID != externalID {
			continue
		}
		ref := fmt.Sprintf("Fleet notification %s at %s", n.ID, n.CreatedAt)
		if n.SessionID != nil {
			ref += " from session " + string(*n.SessionID)
		}
		return "(Reply to " + ref + ". Check the notification and current state.)\n" + text
	}
	return text
}

func answerQuestionReply(ctx context.Context, d *daemon.Daemon, questionID fleet.QuestionID, text string) string {
	_, resumed, err := d.AnswerQuestion(ctx, fleet.OperatorCaller(), questionID, text)
	if err != nil {
		return "Could not answer: " + safeTelegramError(err)
	}
	if resumed != nil {
		return "Got it. I’ve resumed the work."
	}
	return "Got it. I’ve saved your answer."
}

// HandleSlashCommand executes a Telegram DM slash command against Daemon and returns Markdown reply text.
func HandleSlashCommand(ctx context.Context, d *daemon.Daemon, cmd, args string) string {
	switch cmd {
	case "status":
		return cmdStatus(ctx, d)
	case "agents":
		return cmdAgents(ctx, d)
	case "run":
		return cmdRun(ctx, d, args)
	case "pause":
		return cmdPause(ctx, d, args, fleet.ActionPause)
	case "unpause":
		return cmdPause(ctx, d, args, fleet.ActionUnpause)
	case "send", "ask", "design":
		return cmdHandoff(ctx, d, cmd, args)
	case "memory":
		return cmdMemory(ctx, d, args)
	default:
		return "Commands: /status, /agents, /run <agent[:routine]>, /pause <agent[:routine]>, /unpause <agent[:routine]>, /send|ask|design <agent> <brief>, /memory <query>"
	}
}

func cmdStatus(ctx context.Context, d *daemon.Daemon) string {
	h, err := d.HealthSummary(ctx, fleet.OperatorCaller())
	if err != nil {
		return "Error: " + safeTelegramError(err)
	}
	return fmt.Sprintf(
		"Agents: %d | Running: %d | Parked: %d | Pending questions: %d",
		h.AgentsCount, h.RunningSessions, h.ParkedSessions, h.PendingQuestions,
	)
}

func cmdAgents(ctx context.Context, d *daemon.Daemon) string {
	list, err := d.ListAgentSummaries(ctx, fleet.OperatorCaller())
	if err != nil {
		return "Error: " + safeTelegramError(err)
	}
	if len(list) == 0 {
		return "No agents configured."
	}
	lines := make([]string, 0, len(list))
	for _, a := range list {
		st := "idle"
		if a.Runtime.ScheduleState.IsPaused() {
			st = "paused"
		} else if a.Running > 0 {
			st = "running"
		}
		routines := ""
		if len(a.Routines) > 0 {
			names := make([]string, len(a.Routines))
			for i, r := range a.Routines {
				names[i] = r.Routine.Meta.Name.String()
			}
			routines = " [routines: " + strings.Join(names, ", ") + "]"
		}
		lines = append(lines, fmt.Sprintf("- %s (%s, %s)%s", a.Agent.Meta.Name, a.Kind, st, routines))
	}
	return strings.Join(lines, "\n")
}

func cmdRun(ctx context.Context, d *daemon.Daemon, args string) string {
	agentID, routineID, err := fleet.ParseAgentOrRoutineTarget(args)
	if err != nil {
		return "Usage: /run <agent[:routine]>"
	}
	var sess fleet.SessionRecord
	if routineID != nil {
		sess, err = d.TriggerRoutine(ctx, fleet.OperatorCaller(), agentID, *routineID, fleet.TriggerTelegram, nil)
	} else {
		sess, err = d.TriggerAgent(ctx, fleet.OperatorCaller(), agentID, fleet.TriggerTelegram, nil)
	}
	if err != nil {
		return "Error: " + safeTelegramError(err)
	}
	if sess.RoutineID != nil {
		return fmt.Sprintf("Started '%s:%s' (%s)", sess.AgentID, *sess.RoutineID, sess.ID.Short())
	}
	return fmt.Sprintf("Started '%s' (%s)", sess.AgentID, sess.ID.Short())
}

func cmdPause(ctx context.Context, d *daemon.Daemon, args string, action fleet.PauseAction) string {
	verb := "pause"
	if action == fleet.ActionUnpause {
		verb = "unpause"
	}
	agentID, routineID, err := fleet.ParseAgentOrRoutineTarget(args)
	if err != nil {
		return fmt.Sprintf("Usage: /%s <agent[:routine]>", verb)
	}
	label := agentID.String()
	if routineID != nil {
		label = agentID.String() + ":" + routineID.String()
	}
	if _, err := d.SetPaused(ctx, fleet.OperatorCaller(), agentID, routineID, action); err != nil {
		return "Error: " + safeTelegramError(err)
	}
	return fmt.Sprintf("%sd '%s'.", verb, label)
}

func cmdHandoff(ctx context.Context, d *daemon.Daemon, cmd, args string) string {
	idx := strings.IndexFunc(args, unicode.IsSpace)
	if idx <= 0 {
		return fmt.Sprintf("Usage: /%s <agent> <brief>", cmd)
	}
	target := args[:idx]
	text := strings.TrimSpace(args[idx:])
	agentID, err := fleet.ParseAgentID(target)
	if err != nil || text == "" {
		return fmt.Sprintf("Usage: /%s <agent> <brief>", cmd)
	}
	mode, err := fleet.ParseHandoffMode(cmd)
	if err != nil {
		return fmt.Sprintf("Usage: /%s <agent> <brief>", cmd)
	}
	_, sess, err := d.StartTelegramThread(ctx, fleet.OperatorCaller(), agentID, text, mode)
	if err != nil {
		return "Error: " + safeTelegramError(err)
	}
	return fmt.Sprintf("Dispatched %s to '%s' (%s).", mode, agentID, sess.ID.Short())
}

func cmdMemory(ctx context.Context, d *daemon.Daemon, query string) string {
	hits, err := d.SearchMemory(ctx, fleet.OperatorCaller(), query, 8)
	if err != nil {
		return "Error: " + safeTelegramError(err)
	}
	if len(hits) == 0 {
		return "No memory matches."
	}
	lines := make([]string, len(hits))
	for i, h := range hits {
		lines[i] = fmt.Sprintf("- %s: %s", h.Path, h.Snippet)
	}
	return strings.Join(lines, "\n")
}

func forwardToOps(ctx context.Context, client *Client, d *daemon.Daemon, text string) {
	ops, err := d.FindTelegramOps(fleet.OperatorCaller())
	if err != nil || ops == nil {
		_, _ = client.SendMessage(ctx, "No ops agent configured (create one with `fleet agent init ops --template ops`).")
		return
	}
	if _, err := d.SendTelegramMessage(ctx, fleet.OperatorCaller(), ops.Meta.Name, text); err != nil {
		_, _ = client.SendMessage(ctx, "Error: "+safeTelegramError(err))
		return
	}
}
