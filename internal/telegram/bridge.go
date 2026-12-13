package telegram

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/mbriggs/fleet/internal/daemon"
	"github.com/mbriggs/fleet/internal/fleet"
)

const (
	maxOpsWatchers  = 8
	opsWatchTimeout = 15 * time.Minute
)

// Outbound adapts *Client to daemon.Outbound.
type Outbound struct {
	client *Client
}

// NewOutbound wraps a Telegram Client as a daemon.Outbound channel.
func NewOutbound(client *Client) *Outbound {
	return &Outbound{client: client}
}

func (o *Outbound) SendNotification(ctx context.Context, agentID *fleet.AgentID, body string) (*string, error) {
	msgID, err := o.client.SendNotification(ctx, agentID, body)
	if err != nil {
		return nil, err
	}
	if msgID == "" {
		return nil, nil
	}
	return &msgID, nil
}

func (o *Outbound) SendQuestion(ctx context.Context, questionID fleet.QuestionID, agentID *fleet.AgentID, body string, options []string) (*string, error) {
	msgID, err := o.client.SendQuestion(ctx, questionID, agentID, body, options)
	if err != nil {
		return nil, err
	}
	if msgID == "" {
		return nil, nil
	}
	return &msgID, nil
}

type watcherGroup struct {
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	active atomic.Int32
}

func newWatcherGroup(parent context.Context) *watcherGroup {
	ctx, cancel := context.WithCancel(parent)
	return &watcherGroup{ctx: ctx, cancel: cancel}
}

func (g *watcherGroup) trySpawn(fn func(ctx context.Context)) bool {
	for {
		cur := g.active.Load()
		if cur >= maxOpsWatchers {
			return false
		}
		if g.active.CompareAndSwap(cur, cur+1) {
			break
		}
	}
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		defer g.active.Add(-1)
		fn(g.ctx)
	}()
	return true
}

func (g *watcherGroup) stop() {
	g.cancel()
	g.wg.Wait()
}

// RunPollingLoop runs the long-polling Telegram inbound loop until the daemon shuts down.
func RunPollingLoop(client *Client, d *daemon.Daemon) {
	shutdownCtx := d.ShutdownContext()
	offset, err := d.GetTelegramOffset(shutdownCtx)
	if err != nil {
		offset = 0
	}
	watchers := newWatcherGroup(shutdownCtx)
	defer watchers.stop()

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
		offset = processUpdateBatch(shutdownCtx, client, d, offset, batch, watchers)
	}
}

func processUpdateBatch(
	ctx context.Context,
	client *Client,
	d *daemon.Daemon,
	offset int64,
	batch PollBatch,
	watchers *watcherGroup,
) int64 {
	for _, update := range batch.Updates {
		if next := update.UpdateID + 1; next > offset {
			offset = next
		}
		if err := d.SetTelegramOffset(ctx, offset); err != nil {
			slog.Warn("failed to persist Telegram offset", "error", err)
		}
		handleInboundEvent(ctx, client, d, update.Event, watchers)
	}
	if batch.NextOffset != nil && *batch.NextOffset > offset {
		offset = *batch.NextOffset
		if err := d.SetTelegramOffset(ctx, offset); err != nil {
			slog.Warn("failed to persist Telegram offset", "error", err)
		}
	}
	return offset
}

func handleInboundEvent(ctx context.Context, client *Client, d *daemon.Daemon, ev InboundEvent, watchers *watcherGroup) {
	switch ev.Kind {
	case InboundCallbackAnswer:
		handleCallbackAnswer(ctx, client, d, ev.CallbackID, ev.QuestionID, ev.OptionIndex)
	case InboundReplyToMessage:
		handleReplyMessage(ctx, client, d, ev.ReplyToExternalID, ev.Text, watchers)
	case InboundSlashCommand:
		reply := HandleSlashCommand(ctx, d, ev.Command, ev.Args)
		_, _ = client.SendMessage(ctx, reply)
	case InboundFreeformMessage:
		forwardToOps(ctx, client, d, ev.Text, watchers)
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

func handleReplyMessage(ctx context.Context, client *Client, d *daemon.Daemon, replyToExternalID, text string, watchers *watcherGroup) {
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
	forwardToOps(ctx, client, d, text, watchers)
}

func answerQuestionReply(ctx context.Context, d *daemon.Daemon, questionID fleet.QuestionID, text string) string {
	_, resumed, err := d.AnswerQuestion(ctx, fleet.OperatorCaller(), questionID, text)
	if err != nil {
		return "Could not answer: " + safeTelegramError(err)
	}
	if resumed != nil {
		return fmt.Sprintf("Answered %s; resumed session %s.", questionID.Short(), resumed.ID.Short())
	}
	return fmt.Sprintf("Answered %s.", questionID.Short())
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
	sess, err := d.SendMessage(ctx, fleet.OperatorCaller(), agentID, text, &mode)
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

func forwardToOps(ctx context.Context, client *Client, d *daemon.Daemon, text string, watchers *watcherGroup) {
	ops, err := d.FindTelegramOps(fleet.OperatorCaller())
	if err != nil || ops == nil {
		_, _ = client.SendMessage(ctx, "No ops agent configured (create one with `fleet agent init ops --template ops`).")
		return
	}
	sess, err := d.SendMessage(ctx, fleet.OperatorCaller(), ops.Meta.Name, text, nil)
	if err != nil {
		_, _ = client.SendMessage(ctx, "Error: "+safeTelegramError(err))
		return
	}
	sid := sess.ID
	if !watchers.trySpawn(func(wctx context.Context) {
		watchCtx, cancel := context.WithTimeout(wctx, opsWatchTimeout)
		defer cancel()
		watchOpsReply(watchCtx, client, d, sid)
	}) {
		slog.Warn("max concurrent Telegram ops watchers reached; skipping reply watcher")
	}
}

func watchOpsReply(ctx context.Context, client *Client, d *daemon.Daemon, sid fleet.SessionID) {
	events, unsub := d.SubscribeEvents()
	defer unsub()

	for {
		done, err := d.WaitForSession(ctx, sid)
		if err != nil {
			return
		}
		if done.Status != fleet.StatusParked {
			if msg := formatOpsReply(done); msg != "" {
				_, _ = client.SendMessage(ctx, msg)
			}
			return
		}
		if !waitForSessionUnpark(ctx, d, sid, events) {
			return
		}
	}
}

func waitForSessionUnpark(ctx context.Context, d *daemon.Daemon, sid fleet.SessionID, events <-chan fleet.DomainEvent) bool {
	// Also poll periodically in case an event was dropped on a full broadcast channel.
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case ev, ok := <-events:
			if !ok {
				return false
			}
			if ev.Type == fleet.DomainSessionUpdated && ev.SessionID == sid && ev.Status != fleet.StatusParked {
				return true
			}
		case <-ticker.C:
			sess, _, _, err := d.GetSessionDetail(ctx, fleet.OperatorCaller(), sid.String())
			if err == nil && sess.Status != fleet.StatusParked {
				return true
			}
		}
	}
}

func formatOpsReply(done fleet.SessionRecord) string {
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
		detail := ""
		if done.Error != nil {
			detail = strings.TrimSpace(*done.Error)
		}
		if detail == "" {
			detail = fmt.Sprintf("Ops session ended with status `%s`.", done.Status)
		}
		return fmt.Sprintf("Error (%s): %s", done.Status, detail)
	}
}
