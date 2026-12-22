package tui

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/mbriggs/fleet/internal/api"
	"github.com/mbriggs/fleet/internal/fleet"
)

const (
	maxTextWidth = 84
	maxPosts     = 50
)

type styles struct {
	bar, sheet, choice, strong, muted, active, failed, plain lipgloss.Style
}

// newStyles takes its colors from DESIGN.md, lightened where a dark terminal needs it.
func newStyles(dark bool) styles {
	pick := lipgloss.LightDark(dark)
	ink, paper, yellow := lipgloss.Color("#181915"), lipgloss.Color("#F6F5EF"), lipgloss.Color("#FFD52A")
	fg := func(light, dark string) lipgloss.Style {
		return lipgloss.NewStyle().Foreground(pick(lipgloss.Color(light), lipgloss.Color(dark)))
	}
	return styles{
		bar:    lipgloss.NewStyle().Foreground(paper).Background(pick(ink, lipgloss.Color("#393A33"))),
		sheet:  lipgloss.NewStyle().Foreground(ink).Background(yellow).Bold(true),
		choice: lipgloss.NewStyle().Foreground(pick(paper, ink)).Background(pick(ink, paper)).Bold(true),
		strong: lipgloss.NewStyle().Bold(true),
		muted:  fg("#5A5B53", "#A9A89D"),
		active: fg("#154DDA", "#8FB0FF"),
		failed: fg("#BF3018", "#FF8F78"),
		plain:  lipgloss.NewStyle(),
	}
}

func (m *Model) narrow() bool { return m.width < wideWidth }

func (m *Model) listWidth() int {
	if m.narrow() {
		return m.width
	}
	return min(max(m.width*2/5, 40), 60)
}

func (m *Model) detailWidth() int {
	if m.narrow() {
		return m.width
	}
	return m.width - m.listWidth() - 3
}

func (m *Model) bodyHeight() int {
	h := m.height - 2
	if m.compose != composeNone {
		h -= composerHeight + 1
	}
	return max(h, 1)
}

// layout runs after every update because View can't change the scroll position.
func (m *Model) layout() {
	follow := m.body.AtBottom() && m.detail != nil && m.compose != composeNone
	m.body.SetWidth(m.detailWidth())
	m.body.SetHeight(m.bodyHeight())
	m.input.SetWidth(max(m.width-2, 1))
	content := m.renderDetail(m.textWidth())
	if m.narrow() {
		content = " " + strings.ReplaceAll(content, "\n", "\n ") // line up with the header and footer
	}
	m.body.SetContent(content)
	if follow {
		m.body.GotoBottom()
	}
	if m.option != m.shownOption {
		m.shownOption = m.option
		m.showOption()
	}
}

func (m *Model) textWidth() int {
	width := m.detailWidth()
	if m.narrow() {
		width -= 2
	}
	return min(width, maxTextWidth)
}

// showOption scrolls to a newly chosen answer, since the footer may cut it short.
func (m *Model) showOption() {
	it, ok := m.current()
	if !ok || it.question == nil || m.option < 0 || m.option >= len(it.question.Options) {
		return
	}
	before := *it.question
	before.Options = before.Options[:m.option]
	width := m.textWidth()
	top := lipgloss.Height(strings.Join(m.renderQuestion(before, width), "\n"))
	if top < m.body.YOffset() || top >= m.body.YOffset()+m.body.Height() {
		m.body.SetYOffset(top - m.body.Height()/2)
	}
}

func (m *Model) View() tea.View {
	rows := []string{m.header()}
	switch {
	case !m.narrow():
		sep := strings.TrimSuffix(strings.Repeat(m.style.muted.Render(" │ ")+"\n", m.bodyHeight()), "\n")
		rows = append(rows, lipgloss.JoinHorizontal(lipgloss.Top, m.renderList(), sep, m.body.View()))
	case m.reading:
		rows = append(rows, m.body.View())
	default:
		rows = append(rows, m.renderList())
	}
	if m.compose != composeNone {
		rows = append(rows, m.style.bar.Render(fit(m.composerTitle(), m.width)), m.input.View())
	}
	rows = append(rows, m.footer())
	v := tea.NewView(strings.Join(rows, "\n"))
	v.AltScreen = true
	v.WindowTitle = "fleet"
	if n := len(m.snap.questions); n > 0 {
		v.WindowTitle = fmt.Sprintf("fleet (%d)", n)
	}
	return v
}

func (m *Model) header() string {
	left := m.style.bar.Render(" fleet  ")
	if m.loaded {
		var questions, threads int
		for _, it := range m.items {
			if it.question != nil {
				questions++
			} else {
				threads++
			}
		}
		asked := m.style.bar
		if questions > 0 {
			asked = m.style.sheet
		}
		left += asked.Render(" "+atLeast(questions, questionLimit, "question", "questions")+" ") +
			m.style.bar.Render("  "+atLeast(threads, threadLimit, "open thread", "open threads"))
		if m.snap.alerts > 0 {
			left += m.style.bar.Render("  " + count(m.snap.alerts, "monitor alert", "monitor alerts"))
		}
		if len(m.snap.problems) > 0 {
			left += m.style.bar.Render("  " + count(len(m.snap.problems), "Fleet problem", "Fleet problems"))
		}
	}
	right := "live "
	switch {
	case m.offline != nil:
		right = "offline, retrying "
	case !m.loaded:
		right = "connecting "
	}
	left = ansi.Truncate(left, max(m.width-ansi.StringWidth(right)-1, 0), "…")
	gap := max(m.width-ansi.StringWidth(left)-ansi.StringWidth(right), 0)
	return ansi.Truncate(left+m.style.bar.Render(strings.Repeat(" ", gap)+right), m.width, "")
}

// atLeast marks a count that reached its limit, because older items are missing from the list.
func atLeast(n, limit int, one, many string) string {
	if n >= limit {
		return strconv.Itoa(n) + "+ " + many
	}
	return count(n, one, many)
}

func count(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}

func (m *Model) footer() string {
	if m.notice != "" {
		st := m.style.strong
		if m.noticeBad {
			st = m.style.failed
		}
		return st.Render(fit(" "+m.notice, m.width))
	}
	hint := ""
	if (m.reading || !m.narrow()) && m.compose == composeNone && !m.body.AtBottom() {
		hint = "↓ more "
	}
	keys := m.style.muted.Render(fit(" "+m.help(m.width-2-ansi.StringWidth(hint)), m.width-ansi.StringWidth(hint)))
	return keys + m.style.strong.Render(hint)
}

// help lists the keys that work now. The most dispensable come first and are dropped to fit width.
func (m *Model) help(width int) string {
	optional, keys := m.keys()
	for ; ; optional = optional[1:] {
		line := strings.Join(append(slices.Clone(keys), optional...), " · ")
		if len(optional) == 0 || ansi.StringWidth(line) <= width {
			return line
		}
	}
}

func (m *Model) keys() (optional, keys []string) {
	it, ok := m.current()
	move := []string{"Space scroll", "↑↓ move"}
	switch {
	case m.sending:
		return nil, []string{"Sending…"}
	case m.compose == composeReply && m.canPickMode():
		return []string{"Ctrl+J new line"}, []string{"Enter send", "Tab mode", "Esc keep draft"}
	case m.compose != composeNone:
		return []string{"Ctrl+J new line"}, []string{"Enter send", "Esc keep draft"}
	case !ok:
		return nil, []string{"↑↓ move", "q quit"}
	case m.narrow() && !m.reading:
		return nil, []string{"↑↓ move", "Enter open", "q quit"}
	case it.question != nil:
		return move, m.questionKeys(*it.question)
	case m.accept != 0:
		return nil, []string{"Enter dismiss this thread", "Esc undo"}
	case canAccept(*it.thread):
		return move, []string{"a accept dismissal", "r reply", "v verify", m.leave()}
	}
	return move, []string{"r reply", "v verify", "d dismiss", m.leave()}
}

func (m *Model) questionKeys(q api.QuestionDTO) []string {
	switch n := len(q.Options); {
	case m.option >= 0 && m.option < len(q.Options):
		return []string{"Enter send “" + cleanLine(q.Options[m.option]) + "”", "Esc undo"}
	case n == 0:
		return []string{"r answer", m.leave()}
	case n == 1:
		return []string{"1 choose", "r write an answer", m.leave()}
	default:
		return []string{fmt.Sprintf("1-%d choose", n), "r write an answer", m.leave()}
	}
}

func (m *Model) leave() string {
	if m.narrow() {
		return "Esc back"
	}
	return "q quit"
}

// composerTitle names the target, because a draft can outlive a glance at the list.
func (m *Model) composerTitle() string {
	var agent, title string
	if it := m.target.item; it.question != nil {
		agent = agentName(it.question.AgentID)
	} else if it.thread != nil {
		agent, title = it.thread.AgentID.String(), cleanLine(it.thread.Title)
	}
	switch m.compose {
	case composeAnswer:
		return " Answer " + agent
	case composeReply:
		if !m.canPickMode() {
			return " Reply to " + agent + " · " + title
		}
		mode := string(replyModes[m.mode])
		if mode == "" {
			mode = string(fleet.HandoffSend)
			if d := m.snap.agents[m.target.item.thread.AgentID].HandoffDefault; d != nil {
				mode = string(*d)
			}
		}
		return " Reply to " + agent + " (mode: " + mode + ") · " + title
	case composeVerify:
		return " Why is this verified? · " + title
	case composeDismiss:
		return " Why dismiss this? · " + title
	case composeNone:
	}
	return ""
}

func (m *Model) renderList() string {
	width, height := m.listWidth(), m.bodyHeight()
	if len(m.items) == 0 {
		return lipgloss.Place(width, height, lipgloss.Left, lipgloss.Top, wrap(m.emptyText(), width))
	}
	var lines []string
	from, to := 0, 0
	for i, it := range m.items {
		if i == 0 || it.needsYou() != m.items[i-1].needsYou() {
			if i > 0 {
				lines = append(lines, "")
			}
			title := "Threads"
			if it.needsYou() {
				title = "Needs you"
			}
			lines = append(lines, m.style.strong.Render(fit(title, width)))
		}
		if it.id() == m.selected {
			from, to = len(lines), len(lines)+2
			if i == 0 {
				from = 0
			}
		}
		lines = append(lines, m.renderRow(it, width)...)
	}
	start := 0
	if to > height {
		start = min(to-height, from)
	}
	lines = lines[start:min(start+height, len(lines))]
	return lipgloss.Place(width, height, lipgloss.Left, lipgloss.Top, strings.Join(lines, "\n"))
}

func (m *Model) emptyText() string {
	switch {
	case !m.loaded && m.offline != nil:
		return "Can't reach Fleet. " + cleanLine(m.offline.Error()) + "\n\nStart it with `fleet restart`. This screen will reconnect."
	case !m.loaded:
		return "Loading questions and threads…"
	case len(m.snap.problems) > 0:
		return "No questions or open threads.\n\nFleet needs attention:\n" + strings.Join(m.snap.problems, "\n") + "\n\nRun `fleet doctor` for details."
	case m.snap.alerts > 0:
		return "No questions or open threads.\n\nMonitors still need attention. Run `fleet work` to see them."
	}
	return "No questions or open threads.\n\nStart one with:\nfleet thread start <agent> \"<message>\""
}

func (m *Model) renderRow(it item, width int) []string {
	var title, meta, age, badge string
	if q := it.question; q != nil {
		title, meta, age = cleanLine(q.Body), m.style.muted.Render(agentName(q.AgentID)), m.age(q.CreatedAt)
		badge = m.style.sheet.Render(" ? ") + " "
	} else {
		title, meta, age = cleanLine(it.thread.Title), m.threadMeta(*it.thread), m.age(it.thread.UpdatedAt)
	}
	marker, st := "  ", m.style.plain
	switch {
	case it.id() == m.selected:
		marker, st = "> ", m.style.choice
	case it.needsYou():
		st = m.style.strong
	}
	age = " " + age
	return []string{
		marker + badge + st.Render(fit(title, width-2-ansi.StringWidth(badge)-ansi.StringWidth(age))) + m.style.muted.Render(age),
		"  " + fit(meta, width-2),
	}
}

func (m *Model) threadMeta(t fleet.ThreadSummary) string {
	state, st := m.threadState(t)
	return m.style.muted.Render(t.AgentID.String()+" · ") + st.Render(state)
}

func (m *Model) threadState(t fleet.ThreadSummary) (string, lipgloss.Style) {
	switch verdict := opsVerdict(t); {
	case t.NeedsYou:
		return "waiting for your answer", m.style.strong
	case verdict != "":
		return verdict, m.style.strong
	case t.LastFailed:
		return "last run failed", m.style.failed
	case t.Disposition == fleet.ThreadBlocked:
		return "blocked", m.style.failed
	case t.Working:
		return "working", m.style.active
	}
	return string(t.Disposition), m.style.muted
}

func (m *Model) renderDetail(width int) string {
	it, ok := m.current()
	if !ok {
		if m.selected == "" {
			return ""
		}
		return wrap(leftList, width)
	}
	var out []string
	if it.question != nil {
		out = m.renderQuestion(*it.question, width)
	} else {
		out = []string{m.style.strong.Render(wrap(cleanLine(it.thread.Title), width)), ansi.Truncate(m.threadMeta(*it.thread)+m.style.muted.Render(" · "+m.ago(it.thread.UpdatedAt)), width, "…")}
		out = append(out, m.renderReview(*it.thread, width)...)
	}
	switch {
	case m.detailErr != nil:
		out = append(out, "", m.style.failed.Render(wrap("Couldn't load the latest messages. "+cleanLine(m.detailErr.Error()), width)))
	case m.detailFor != it.id():
		return strings.Join(append(out, "", m.style.muted.Render("Loading messages…")), "\n")
	}
	if m.detail != nil {
		if it.question != nil {
			out = append(out, "", m.style.strong.Render(wrap("Thread: "+cleanLine(m.detail.Thread.Title), width)))
		}
		out = append(out, m.renderPosts(*m.detail, width)...)
	}
	return strings.Join(out, "\n")
}

func (m *Model) renderQuestion(q api.QuestionDTO, width int) []string {
	out := []string{
		m.style.sheet.Render(fit(" "+agentName(q.AgentID)+" asked "+m.ago(q.CreatedAt), width)),
		"", m.quote(q.Body, width), "",
	}
	if len(q.Options) > 0 {
		out = append(out, m.style.strong.Render(fit("Choose an answer", width)))
	}
	for i, option := range q.Options {
		number, st := fmt.Sprintf(" %d ", i+1), m.style.plain
		if i == m.option {
			st = m.style.choice
		}
		label := st.Render(wrap(" "+cleanLine(option)+" ", width-len(number)))
		out = append(out, lipgloss.JoinHorizontal(lipgloss.Top, m.style.bar.Render(number), label))
	}
	return out
}

// quote marks agent text with a rail, so it can't pass for Fleet's own answers or headings.
func (m *Model) quote(s string, width int) string {
	rail := m.style.muted.Render("│ ")
	return rail + strings.ReplaceAll(wrap(clean(s), width-2), "\n", "\n"+rail)
}

func (m *Model) renderReview(t fleet.ThreadSummary, width int) []string {
	verdict := opsVerdict(t)
	if verdict == "" {
		return nil
	}
	out := []string{"", m.style.bar.Render(fit(" "+verdict, width)), m.quote(t.Review.Reason, width)}
	if t.Review.Evidence != "" {
		out = append(out, m.quote("Evidence: "+t.Review.Evidence, width))
	}
	if canAccept(t) {
		st := m.style.plain
		if m.accept != 0 {
			st = m.style.choice
		}
		out = append(out, "", m.style.bar.Render(" a ")+st.Render(fit(" Accept and dismiss this thread ", min(width-3, 32))))
	}
	return out
}

func (m *Model) renderPosts(d api.ThreadDetailDTO, width int) []string {
	posts := d.Posts
	var out []string
	posts = posts[max(len(posts)-maxPosts, 0):]
	if hidden := max(d.Thread.PostCount, len(d.Posts)) - len(posts); hidden > 0 {
		out = append(out, "", m.style.muted.Render(wrap(
			fmt.Sprintf("%s not shown. See them with `fleet thread show %s`.", count(hidden, "earlier message", "earlier messages"), d.Thread.ID.Short()), width)))
	}
	for _, p := range posts {
		who, body := cleanLine(p.AuthorID), m.quote(p.Body, width)
		if p.AuthorKind == fleet.AuthorOperator {
			who, body = "You", wrap(clean(p.Body), width)
		}
		out = append(out, "", m.style.strong.Render(fit(who+" · "+m.ago(p.CreatedAt), width)), body)
	}
	return out
}

func agentName(id *fleet.AgentID) string {
	if id == nil {
		return "fleet"
	}
	return id.String()
}

func (m *Model) ago(at fleet.Timestamp) string {
	switch age := m.age(at); age {
	case "now":
		return "just now"
	case at.Time.Local().Format("Jan 2"):
		return age
	default:
		return age + " ago"
	}
}

func (m *Model) age(at fleet.Timestamp) string {
	d := m.now().Sub(at.Time)
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	case d < 7*24*time.Hour:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	default:
		return at.Time.Local().Format("Jan 2")
	}
}

func wrap(s string, width int) string { return ansi.Wrap(s, max(width, 1), "") }

// fit truncates or pads s to exactly width cells.
func fit(s string, width int) string {
	width = max(width, 0)
	s = ansi.Truncate(s, width, "…")
	return s + strings.Repeat(" ", max(width-ansi.StringWidth(s), 0))
}
