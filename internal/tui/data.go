package tui

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"

	"github.com/mbriggs/fleet/internal/api"
	"github.com/mbriggs/fleet/internal/fleet"
)

// The daemon returns the newest rows up to these limits.
const (
	questionLimit = 500
	threadLimit   = 200
	sessionLimit  = 500
)

// API is the part of the daemon client this package calls.
type API interface {
	Get(ctx context.Context, pathAndQuery string, dst any) error
	Post(ctx context.Context, pathAndQuery string, body, dst any) error
}

type snapshot struct {
	questions []api.QuestionDTO
	threads   []fleet.ThreadSummary
	agents    map[fleet.AgentID]api.AgentSummaryDTO
	order     []fleet.AgentID
	sessions  []api.SessionSummaryDTO
	alerts    int      // monitors that need the operator
	problems  []string // faults in Fleet itself
}

type snapshotMsg struct {
	snapshot
	err error
}

type detailMsg struct {
	load   int
	item   string
	detail *api.ThreadDetailDTO
	err    error
}

// item is one row: a pending question or a thread, never both.
type item struct {
	question *api.QuestionDTO
	thread   *fleet.ThreadSummary
}

func (it item) id() string {
	if it.question != nil {
		return "question:" + string(it.question.ID)
	}
	return "thread:" + string(it.thread.ID)
}

// agent is empty for a question that no agent asked.
func (it item) agent() fleet.AgentID {
	if it.thread != nil {
		return it.thread.AgentID
	}
	if it.question.AgentID != nil {
		return *it.question.AgentID
	}
	return ""
}

func (it item) title() string {
	if it.question != nil {
		return cleanLine(it.question.Body)
	}
	return cleanLine(it.thread.Title)
}

func (it item) at() fleet.Timestamp {
	if it.question != nil {
		return it.question.CreatedAt
	}
	return it.thread.UpdatedAt
}

func (it item) needsYou() bool {
	return it.question != nil || needsAttention(*it.thread)
}

func needsAttention(t fleet.ThreadSummary) bool {
	return opsVerdict(t) != "" || t.LastFailed || t.Disposition.IsAttention()
}

// opsVerdict matches needsOpsDecision in the web dashboard.
func opsVerdict(t fleet.ThreadSummary) string {
	switch r := t.Review; {
	case r == nil:
		return ""
	case r.Result == "unconfirmed" || strings.HasPrefix(r.Result, "failed"):
		return "Ops action unconfirmed"
	case r.Action == "escalate":
		return "Ops escalated"
	case r.Action == "recommend-dismiss":
		return "Ops suggests dismissing"
	case r.Action == "recommend-verify":
		return "Ops suggests verifying"
	default:
		return ""
	}
}

// canAccept matches when the web dashboard offers to accept a recommendation.
func canAccept(t fleet.ThreadSummary) bool {
	if t.Review == nil {
		return false
	}
	_, ok := t.Review.Recommends()
	return ok && t.Review.Result != "unconfirmed" &&
		!strings.HasPrefix(t.Review.Result, "failed") && !t.Working && !t.NeedsYou
}

// acceptVerb is what accepting the recommendation does to the thread. The recommendation can go away between
// the two keys.
func acceptVerb(t fleet.ThreadSummary) string {
	if t.Review == nil {
		return "close"
	}
	if to, _ := t.Review.Recommends(); to == fleet.ThreadVerified {
		return "verify"
	}
	return "dismiss"
}

// buildItems puts the longest-waiting question first, then threads that need the operator,
// then the rest by latest change.
func buildItems(s snapshot) []item {
	items := make([]item, 0, len(s.questions)+len(s.threads))
	for i := range s.questions {
		items = append(items, item{question: &s.questions[i]})
	}
	slices.SortStableFunc(items, func(a, b item) int {
		return a.question.CreatedAt.Time.Compare(b.question.CreatedAt.Time)
	})
	threads := make([]item, 0, len(s.threads))
	for i := range s.threads {
		threads = append(threads, item{thread: &s.threads[i]})
	}
	slices.SortStableFunc(threads, func(a, b item) int {
		return cmp.Or(
			cmp.Compare(rank(a), rank(b)),
			b.thread.UpdatedAt.Time.Compare(a.thread.UpdatedAt.Time),
		)
	})
	return append(items, threads...)
}

func rank(it item) int {
	if it.needsYou() {
		return 0
	}
	return 1
}

func (m *Model) loadSnapshot() tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, requestTimeout)
		defer cancel()
		var msg snapshotMsg
		if msg.err = m.api.Get(ctx, "/api/questions?pending=true&limit="+strconv.Itoa(questionLimit), &msg.questions); msg.err != nil {
			return msg
		}
		if msg.err = m.api.Get(ctx, "/api/threads?limit="+strconv.Itoa(threadLimit), &msg.threads); msg.err != nil {
			return msg
		}
		var work []fleet.WorkItem
		if msg.err = m.api.Get(ctx, "/api/work", &work); msg.err != nil {
			return msg
		}
		for _, w := range work {
			if w.Attention && w.Kind != fleet.ReportWork {
				msg.alerts++
			}
		}
		var agents []api.AgentSummaryDTO
		if msg.err = m.api.Get(ctx, "/api/agents", &agents); msg.err != nil {
			return msg
		}
		msg.agents = make(map[fleet.AgentID]api.AgentSummaryDTO, len(agents))
		for _, a := range agents {
			msg.agents[a.Name] = a
			msg.order = append(msg.order, a.Name)
		}
		if msg.err = m.api.Get(ctx, "/api/sessions?limit="+strconv.Itoa(sessionLimit), &msg.sessions); msg.err != nil {
			return msg
		}
		var health api.HealthResponse
		if msg.err = m.api.Get(ctx, "/api/health", &health); msg.err != nil {
			return msg
		}
		msg.problems = healthProblems(health)
		return msg
	}
}

func healthProblems(h api.HealthResponse) []string {
	var out []string
	if h.OpsWatchdog != nil && h.OpsWatchdog.ConsecutiveAlerts > 0 {
		out = append(out, "Ops is overdue")
	}
	for _, c := range h.OpsChecks {
		out = append(out, "Ops: "+cleanLine(c.Detail))
	}
	if h.TrippedCircuits > 0 {
		out = append(out, count(h.TrippedCircuits, "schedule", "schedules")+" stopped after failures")
	}
	return out
}

func (m *Model) loadDetail() tea.Cmd {
	it, ok := m.current()
	if !ok {
		return nil
	}
	id := it.id()
	var known fleet.ThreadID
	if m.detailFor == id {
		if m.detail == nil {
			return nil // a question outside any thread never joins one
		}
		known = m.detail.Thread.ID
	}
	m.detailLoad++
	load := m.detailLoad
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, requestTimeout)
		defer cancel()
		threadID := known
		if threadID == "" {
			var err error
			if threadID, err = m.threadFor(ctx, it); err != nil || threadID == "" {
				return detailMsg{load: load, item: id, err: err}
			}
		}
		var detail api.ThreadDetailDTO
		if err := m.api.Get(ctx, "/api/threads/"+url.PathEscape(string(threadID)), &detail); err != nil {
			return detailMsg{load: load, item: id, err: err}
		}
		return detailMsg{load: load, item: id, detail: &detail}
	}
}

// threadFor returns an empty ID for a question asked outside any thread.
func (m *Model) threadFor(ctx context.Context, it item) (fleet.ThreadID, error) {
	if it.thread != nil {
		return it.thread.ID, nil
	}
	if it.question.SessionID == nil {
		return "", nil
	}
	var session api.SessionDetailResponse
	if err := m.api.Get(ctx, "/api/sessions/"+url.PathEscape(string(*it.question.SessionID)), &session); err != nil {
		return "", err
	}
	if session.Session.ThreadID == nil {
		return "", nil
	}
	return *session.Session.ThreadID, nil
}

// clean makes control and invisible format characters visible, so agent text can't restyle the
// terminal. It must never drop them: parsing an escape sequence away would also hide the text
// inside it, and that text can be part of a command the operator is approving.
func clean(s string) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\t", "    ")
	var b strings.Builder
	for _, r := range s {
		const zeroWidthJoiner = '\u200d' // joins emoji
		switch {
		case r == '\n' || r == zeroWidthJoiner:
			b.WriteRune(r)
		case r < 0x20:
			b.WriteRune(0x2400 + r) // the picture of that control character, such as ␛
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r):
			fmt.Fprintf(&b, "<U+%04X>", r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func cleanLine(s string) string {
	return strings.Join(strings.Fields(clean(s)), " ")
}
