package tui

import (
	"fmt"
	"image/color"
	"regexp"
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
	// questionPosts is the context under a question. Its thread has the rest.
	questionPosts = 4
)

type styles struct {
	bar, sheet, choice, strong, muted, active, failed, plain lipgloss.Style
	pick, wait, clip, rule                                   lipgloss.Style
	lift                                                     color.Color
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
		sheet:  lipgloss.NewStyle().Foreground(ink).Background(yellow),
		pick:   lipgloss.NewStyle().Foreground(paper).Background(ink).Bold(true),
		choice: lipgloss.NewStyle().Foreground(pick(paper, ink)).Background(pick(ink, paper)).Bold(true),
		strong: lipgloss.NewStyle().Bold(true),
		muted:  fg("#5A5B53", "#A9A89D"),
		active: fg("#154DDA", "#8FB0FF"),
		failed: fg("#BF3018", "#FF8F78"),
		wait:   fg("#845200", "#FFD52A"),
		clip:   fg("#181915", "#F6F5EF"),
		rule:   fg("#A9A89D", "#6D6E60"),
		plain:  lipgloss.NewStyle(),
		lift:   pick(lipgloss.Color("#EAE9E0"), lipgloss.Color("#2E2F26")),
	}
}

// Each state has its own shape, so nothing depends on color alone.
const (
	markQuestion = "◆"
	markOps      = "◇"
	markFailed   = "■"
	markWorking  = "●"
)

// frame divides the terminal's rows between the score, the selected item and the queue.
type frame struct {
	track   int // column where tracks start
	gutter  int // width beside the item for its agent, or 0
	lanes   int
	perLane int
	score   int
	head    int // the thread title, which stays put while messages scroll
	body    int
	queue   int
	gap     int // blank rows between sections
}

func (m *Model) frame() frame {
	f := frame{track: 13, perLane: 1}
	if m.width >= 70 {
		f.track, f.gutter = 16, 16
	}
	if m.width >= 100 {
		f.track, f.gutter = 24, 24
	}
	if m.height >= 28 {
		f.gap = 1
	}
	rest := m.height - 2 - f.gap
	if m.compose != composeNone {
		rest -= composerHeight + 1
		if m.height >= 18 {
			rest--
		}
	}
	lanes := len(m.lanes())
	if room := m.height/2 - 2; m.width >= 50 && m.height >= 18 && lanes > 0 {
		switch {
		case m.height >= 34 && lanes*3-1 <= room:
			f.perLane = 3
		case m.height >= 28 && lanes*2 <= room:
			f.perLane = 2
		}
		f.lanes = min(lanes, room/f.perLane)
		f.score = 1 + f.lanes*f.perLane
		if f.perLane == 3 {
			f.lanes, f.score = lanes, lanes*3
		}
		rest -= f.score + f.gap + 1
	}
	if queued := len(m.upNext()); m.compose == composeNone && queued > 0 && m.height >= 18 {
		f.queue = min(queued, m.height/12)
		rest -= f.queue + 1
	}
	f.head = min(len(m.renderHead(m.textWidth(f))), max(rest-3, 0))
	f.body = max(rest-f.head, 1)
	return f
}

func (m *Model) textWidth(f frame) int {
	return max(min(m.width-f.gutter-2, maxTextWidth), 1)
}

// layout runs after every update because View can't change the scroll position.
func (m *Model) layout() {
	follow := m.body.AtBottom() && m.detail != nil && m.compose != composeNone
	f := m.frame()
	m.body.SetWidth(m.width - f.gutter)
	m.body.SetHeight(f.body)
	m.input.Prompt = strings.Repeat(" ", max(f.gutter, 1))
	m.input.SetWidth(max(m.width-1, 1))
	m.body.SetContent(strings.Join(m.renderBody(f), "\n"))
	if follow {
		m.body.GotoBottom()
	}
	if m.option != m.shownOption {
		m.shownOption = m.option
		m.showOption(f)
	}
}

// showOption scrolls to a newly chosen answer, since the footer may cut it short.
func (m *Model) showOption(f frame) {
	it, ok := m.current()
	if !ok || it.question == nil || m.option < 0 || m.option >= len(it.question.Options) {
		return
	}
	before := *it.question
	before.Options = before.Options[:m.option]
	top := len(m.renderQuestion(before, f)) - 1
	if top < m.body.YOffset() || top >= m.body.YOffset()+m.body.Height() {
		m.body.SetYOffset(top - m.body.Height()/2)
	}
}

// showAccept keeps the armed row on screen, since the reason above it can be long.
func (m *Model) showAccept(t fleet.ThreadSummary) {
	row := lipgloss.Height(strings.Join(m.renderReview(t, m.textWidth(m.frame())), "\n")) - 1
	if row < m.body.YOffset() || row >= m.body.YOffset()+m.body.Height() {
		m.body.SetYOffset(row - m.body.Height()/2)
	}
}

func (m *Model) View() tea.View {
	f := m.frame()
	rows := []string{m.header()}
	space := func(n int) {
		for range n {
			rows = append(rows, "")
		}
	}
	if m.browsing {
		rows = append(rows, m.renderBrowser(m.height-2)...)
	} else {
		if f.score > 0 {
			space(f.gap)
			rows = append(rows, m.renderScore(f)...)
			space(1)
		}
		rows = append(rows, m.renderItem(f)...)
		if m.compose != composeNone {
			if m.height >= 18 {
				space(1)
			}
			rows = append(rows, m.style.bar.Render(fit(m.composerTitle(), m.width)), m.input.View())
		} else if f.queue > 0 {
			space(1)
			rows = append(rows, m.renderQueue(f)...)
		}
		space(f.gap)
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
	left := m.style.bar.Bold(true).Render(" ▚▞ fleet ")
	if m.loaded {
		left += m.headerCounts()
	}
	right := "live  " + m.now().Local().Format(minuteLayout) + " "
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

func (m *Model) headerCounts() string {
	var working, failed int
	for _, a := range m.snap.agents {
		if a.Running > 0 {
			working++
		}
	}
	for _, t := range m.snap.threads {
		if threadTrouble(t) != "" {
			failed++
		}
	}
	bar := m.style.bar.GetBackground()
	on := func(st lipgloss.Style) lipgloss.Style {
		return lipgloss.NewStyle().Foreground(st.GetForeground()).Background(bar)
	}
	light := newStyles(true) // the header is dark in every theme
	var out string
	if n := len(m.snap.questions); n > 0 {
		out += m.style.sheet.Bold(true).Render(" " + atLeast(n, questionLimit, "decision", "decisions") + " ")
	} else {
		out += m.style.bar.Render(" no decisions ")
	}
	if working > 0 {
		out += on(light.active).Render("  " + strconv.Itoa(working) + " working")
	}
	if failed > 0 {
		out += on(light.failed).Render("  " + strconv.Itoa(failed) + " failed")
	}
	if len(m.snap.problems) > 0 {
		out += on(light.failed).Render("  " + count(len(m.snap.problems), "Fleet problem", "Fleet problems"))
	}
	if m.snap.alerts > 0 {
		out += m.style.bar.Render("  " + count(m.snap.alerts, "monitor alert", "monitor alerts"))
	}
	return out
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
	hint := m.scrollHint()
	width := m.width - ansi.StringWidth(hint)
	line := " "
	for _, k := range m.help(width - 2) {
		name, does, _ := strings.Cut(k, " ")
		line += m.style.strong.Render(name) + m.style.muted.Render(" "+does) + keyGap
	}
	return fit(strings.TrimSuffix(line, keyGap), width) + m.style.wait.Render(hint)
}

func (m *Model) scrollHint() string {
	switch {
	case m.browsing:
		return ""
	case !m.body.AtBottom() && m.compose != composeNone:
		return "PgDn ↓ more "
	case !m.body.AtBottom():
		return "Space ↓ more "
	case !m.body.AtTop():
		return "PgUp ↑ earlier "
	}
	return ""
}

const keyGap = "   "

// help lists the keys that work now. The most dispensable come first and are dropped to fit width.
func (m *Model) help(width int) []string {
	optional, keys := m.keys(width)
	for ; ; optional = optional[1:] {
		all := slices.Clone(keys)
		for _, k := range slices.Backward(optional) {
			all = append(all, k)
		}
		if len(optional) == 0 || ansi.StringWidth(strings.Join(all, keyGap)) <= width {
			return all
		}
	}
}

func (m *Model) keys(width int) (optional, keys []string) {
	it, ok := m.current()
	zoom := "z " + spanName(spans[(m.span+1)%len(spans)])
	move := []string{"q quit", zoom, "←→ look back", "↑↓ agent", "/ list", "Tab next"}
	switch {
	case m.sending:
		return nil, []string{"Sending…"}
	case m.browsing:
		return []string{"↑↓ move"}, []string{"Enter open", "Esc close"}
	case m.compose == composeReply && m.canPickMode():
		return []string{"Ctrl+J new line"}, []string{"Enter send", "Tab mode", "Esc keep draft"}
	case m.compose != composeNone:
		return []string{"Ctrl+J new line"}, []string{"Enter send", "Esc keep draft"}
	case m.lookingBack():
		return []string{zoom}, []string{"←→ other runs", "↑↓ agent", "Esc now"}
	case !ok && len(m.items) == 0:
		return []string{zoom}, []string{"↑↓ agent", "←→ look back", "q quit"}
	case !ok:
		return move, nil
	case it.question != nil:
		return move, m.questionKeys(*it.question, width)
	case m.accept != 0:
		return nil, []string{"Enter " + acceptVerb(*it.thread) + " this thread", "Esc undo"}
	case canAccept(*it.thread):
		if acceptVerb(*it.thread) == "verify" {
			return move, []string{"a accept as verified", "r reply", "d dismiss"}
		}
		return move, []string{"a accept dismissal", "r reply", "v verify"}
	}
	return move, []string{"r reply", "v verify", "d dismiss"}
}

func spanName(d time.Duration) string {
	return count(int(d.Hours()), "hour", "hours")
}

func (m *Model) questionKeys(q api.QuestionDTO, width int) []string {
	switch n := len(q.Options); {
	case m.option >= 0 && m.option < len(q.Options):
		room := width - ansi.StringWidth("Enter send “”"+keyGap+"Esc undo")
		return []string{"Enter send “" + ansi.Truncate(cleanLine(q.Options[m.option]), max(room, 1), "…") + "”", "Esc undo"}
	case n == 0:
		return []string{"r answer"}
	case n == 1:
		return []string{"1 choose", "r write"}
	default:
		return []string{fmt.Sprintf("1-%d choose", n), "r write"}
	}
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

// upNext lists what follows the selected item, wrapping around to the start.
func (m *Model) upNext() []item {
	i := m.index()
	if i < 0 {
		return m.items
	}
	return slices.Concat(m.items[i+1:], m.items[:i])
}

func (m *Model) renderQueue(f frame) []string {
	var rows []string
	for i, it := range m.upNext()[:f.queue] {
		label := ""
		if i == 0 {
			label = "  Next"
		}
		indent := max(f.gutter, 8)
		rows = append(rows, m.style.muted.Render(fit(label, indent))+m.renderRow(it, m.width-indent-1, m.style.plain)+" ")
	}
	return rows
}

// renderBrowser lists every question and open thread, filtered as the operator types.
func (m *Model) renderBrowser(height int) []string {
	found := m.matches()
	rows := []string{
		"",
		m.style.strong.Render(fit(" / "+cleanLine(m.query)+"▏", m.width)),
		m.style.muted.Render(fit("   "+strconv.Itoa(len(found))+" of "+atLeast(len(m.items), threadLimit, "question or open thread", "questions and open threads"), m.width)),
		"",
	}
	room := max(height-len(rows), 0)
	at := max(slices.IndexFunc(found, func(it item) bool { return it.id() == m.cursor }), 0)
	start := max(at-room+1, 0)
	for _, it := range found[start:min(start+room, len(found))] {
		if it.id() == m.cursor {
			rows = append(rows, m.style.choice.Render(" > "+ansi.Strip(m.renderRow(it, m.width-4, m.style.plain))+" "))
			continue
		}
		st := m.style.plain
		if it.needsYou() {
			st = m.style.strong
		}
		rows = append(rows, "   "+m.renderRow(it, m.width-4, st)+" ")
	}
	for len(rows) < height {
		rows = append(rows, "")
	}
	return rows[:max(height, 0)]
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

// renderRow is one line: state, agent, title and age.
func (m *Model) renderRow(it item, width int, st lipgloss.Style) string {
	agentWidth := min(max(width/8, 6), 14)
	mark, markStyle := m.itemMark(it)
	age := " " + m.age(it.at())
	name := it.agent().String()
	if name == "" {
		name = "fleet"
	}
	title := it.title()
	if it.thread != nil && opsVerdict(*it.thread) != "" {
		title = opsVerdict(*it.thread) + ": " + title
	}
	left := markStyle.Render(mark) + " " + m.style.strong.Render(fit(name, agentWidth)) + "  "
	return ansi.Truncate(left+st.Render(fit(title, width-agentWidth-4-ansi.StringWidth(age)))+m.style.muted.Render(age), width, "")
}

func (m *Model) itemMark(it item) (string, lipgloss.Style) {
	switch {
	case it.question != nil:
		return markQuestion, m.style.wait
	case threadTrouble(*it.thread) != "":
		return markFailed, m.style.failed // the title still names an Ops verdict
	case opsVerdict(*it.thread) != "" || it.thread.NeedsYou:
		return markOps, m.style.wait
	case it.thread.Working:
		return markWorking, m.style.active
	}
	return "·", m.style.muted
}

func (m *Model) threadMeta(t fleet.ThreadSummary) string {
	state, st := m.threadState(t)
	return m.style.muted.Render(t.AgentID.String()+" · ") + st.Render(state)
}

func (m *Model) threadState(t fleet.ThreadSummary) (string, lipgloss.Style) {
	verdict, trouble := opsVerdict(t), threadTrouble(t)
	switch {
	case t.NeedsYou:
		return "waiting for your answer", m.style.strong
	case verdict != "" && trouble != "":
		return verdict + ", " + trouble, m.style.failed
	case trouble != "":
		return trouble, m.style.failed
	case verdict != "":
		return verdict, m.style.wait
	case t.Working:
		return "working", m.style.active
	}
	return string(t.Disposition), m.style.muted
}

func threadTrouble(t fleet.ThreadSummary) string {
	switch {
	case t.LastFailed:
		return "last run failed"
	case t.Disposition == fleet.ThreadBlocked:
		return "blocked"
	}
	return ""
}

// renderHead is the part of a thread that stays put while its messages scroll.
func (m *Model) renderHead(width int) []string {
	it, ok := m.current()
	if !ok || it.thread == nil || m.lookingBack() {
		return nil
	}
	title := strings.Split(wrap(it.title(), width), "\n")
	if len(title) > 2 {
		title = []string{title[0], ansi.Truncate(strings.Join(title[1:], " "), width, "…")}
	}
	for i := range title {
		title[i] = m.style.strong.Render(title[i])
	}
	return append(title, ansi.Truncate(m.threadMeta(*it.thread)+m.style.muted.Render(" · "+m.ago(it.thread.UpdatedAt)), width, "…"), "")
}

func (m *Model) renderItem(f frame) []string {
	head := m.renderHead(m.textWidth(f))
	lines := append(head[:min(f.head, len(head))], strings.Split(m.body.View(), "\n")...)
	gutter := m.renderGutter(f)
	for i := range lines {
		side := cell{"", m.style.plain}
		if i < len(gutter) {
			side = gutter[i]
		}
		if m.body.YOffset()+i < m.sheetLines {
			side.style = m.style.sheet.Bold(side.style.GetBold())
		}
		if f.gutter > 0 {
			lines[i] = side.style.Render(fit("  "+side.text, f.gutter)) + lines[i]
		}
	}
	return lines
}

// renderGutter identifies whose item is on screen.
func (m *Model) renderGutter(f frame) []cell {
	it, ok := m.current()
	name := m.lane.String()
	var notes []cell
	muted := m.style.muted
	switch {
	case m.lookingBack():
		notes = []cell{{"at " + m.at.Local().Format(minuteLayout), muted}}
	case ok && it.question != nil:
		if it.question.AgentID == nil {
			name = "fleet"
		}
		notes = []cell{{"asked " + m.ago(it.question.CreatedAt), muted}}
		if n := len(m.snap.questions); n > 1 {
			notes = append(notes, cell{fmt.Sprintf("%d of %d", m.index()+1, n), muted})
		}
	case name != "":
		state := m.laneState(m.lane)
		for part := range strings.SplitSeq(state.text, ", ") {
			notes = append(notes, cell{part, state.style})
		}
	}
	if name == "" {
		return nil
	}
	var out []cell
	if ok && it.question != nil && !m.lookingBack() {
		out = append(out, cell{"", m.style.plain})
	}
	if f.head+f.body >= 6+len(notes) {
		for _, row := range symbol(name) {
			out = append(out, cell{row, m.style.strong})
		}
		out = append(out, cell{"", m.style.plain})
	}
	return append(append(out, cell{name, m.style.strong}), notes...)
}

func (m *Model) renderBody(f frame) []string {
	width := m.textWidth(f)
	m.sheetLines = 0
	var out []string
	it, ok := m.current()
	switch {
	case m.lookingBack():
		out = m.renderPast(width)
	case !ok:
		out = m.renderIdle(width)
	case it.question != nil:
		sheet := m.renderQuestion(*it.question, f)
		for f.gutter > 0 && len(sheet) <= len(m.renderGutter(f)) {
			sheet = append(sheet, sheet[0])
		}
		m.sheetLines = len(sheet)
		return append(sheet, indent(m.renderThread(it, width), f)...)
	default:
		out = append(m.renderReview(*it.thread, width), m.renderThread(it, width)...)
	}
	if len(out) > 1 && out[0] == "" {
		out = out[1:] // the thread's title already ends with a blank line
	}
	return indent(out, f)
}

// indent lines text up with the header where there is no gutter.
func indent(lines []string, f frame) []string {
	text := strings.Split(strings.Join(lines, "\n"), "\n")
	if f.gutter == 0 {
		for i := range text {
			text[i] = " " + text[i]
		}
	}
	return text
}

func (m *Model) renderPast(width int) []string {
	if s := m.runAt(m.lane, m.at); s != nil {
		return m.renderRun(*s, "", width)
	}
	return []string{m.style.muted.Render(wrap(m.lane.String()+" wasn't running at "+m.at.Local().Format(minuteLayout)+".", width))}
}

// renderIdle fills the screen when no question or thread is selected.
func (m *Model) renderIdle(width int) []string {
	if name, ok := strings.CutPrefix(m.selected, agentPrefix); ok {
		out := []string{m.style.strong.Render(wrap(name+" has no questions or open threads.", width))}
		if about := cleanLine(m.snap.agents[m.lane].Description); about != "" {
			out = append(out, m.style.muted.Render(wrap(about, width)))
		}
		if runs := m.runsOf(m.lane); len(runs) > 0 {
			out = append(out, "")
			out = append(out, m.renderRun(runs[len(runs)-1], "latest run · ", width)...)
		}
		return out
	}
	if m.selected != "" {
		return []string{wrap(leftList, width)}
	}
	out := []string{wrap(m.emptyText(), width)}
	if !m.loaded || len(m.snap.sessions) == 0 {
		return out
	}
	out = append(out, "", m.style.strong.Render("Latest runs"))
	for _, s := range m.snap.sessions[:min(len(m.snap.sessions), 8)] {
		line := fit(m.age(fleet.NewTimestamp(startOf(s))), 7) + fit(s.AgentID.String(), 12) + " " + runSource(s) + ", " + runResult(s)
		st := m.style.plain
		if runFailed(s) {
			st = m.style.failed
		}
		out = append(out, st.Render(ansi.Truncate(line, width, "…")))
	}
	return out
}

func (m *Model) renderThread(it item, width int) []string {
	var out []string
	switch {
	case m.detailErr != nil:
		out = append(out, "", m.style.failed.Render(wrap("Couldn't load the latest messages. "+cleanLine(m.detailErr.Error()), width)))
	case m.detailFor != it.id():
		return []string{"", m.style.muted.Render("Loading messages…")}
	}
	if m.detail == nil {
		return out
	}
	shown := maxPosts
	if it.question != nil {
		shown = questionPosts
		out = append(out, "", m.style.muted.Render(ansi.Truncate("From “"+cleanLine(m.detail.Thread.Title)+"”", width, "…")))
	}
	return append(out, m.renderPosts(*m.detail, width, shown)...)
}

// renderQuestion returns the yellow sheet, one full-width line per element.
func (m *Model) renderQuestion(q api.QuestionDTO, f frame) []string {
	width := m.textWidth(f)
	margin := ""
	if f.gutter == 0 {
		margin = " "
	}
	full := m.width - f.gutter
	blank := m.style.sheet.Render(strings.Repeat(" ", full))
	out := []string{blank}
	line := func(s string, st lipgloss.Style) {
		for l := range strings.SplitSeq(s, "\n") {
			out = append(out, st.Render(fit(margin+l, full)))
		}
	}
	if f.gutter == 0 {
		line(agentName(q.AgentID)+" asked "+m.ago(q.CreatedAt), m.style.sheet.Bold(true))
	}
	// The rail tells agent text apart from Fleet's own answers below it.
	for l := range strings.SplitSeq(wrap(clean(q.Body), width-2), "\n") {
		line("│ "+l, m.style.sheet.Bold(true))
	}
	out = append(out, blank)
	for i, option := range q.Options {
		number, hint := fmt.Sprintf("%2d  ", i+1), ""
		if i == m.option {
			hint = "  Enter sends"
		}
		text := strings.Split(wrap(cleanLine(option), width-len(number)-len(hint)), "\n")
		for j, l := range text {
			lead, tail := strings.Repeat(" ", len(number)), ""
			if j == 0 {
				lead, tail = number, hint
			}
			if i != m.option {
				line(lead+l, m.style.sheet)
				continue
			}
			row := m.style.pick.Render(fit(lead+l, width-ansi.StringWidth(tail)) + tail)
			out = append(out, m.style.sheet.Render(margin)+row+m.style.sheet.Render(strings.Repeat(" ", max(full-width-len(margin), 0))))
		}
	}
	line(" r  Write your own answer", m.style.sheet)
	return append(out, blank)
}

var boldText = regexp.MustCompile(`\*\*([^*\n]+)\*\*`)

// quoteMessage marks agent text with a rail, so it can't pass for Fleet's own answers or
// headings. It renders Markdown bold, but a question never does: that text is what the operator
// approves, so it stays exactly as written.
func (m *Model) quoteMessage(s string, width int) string {
	s = boldText.ReplaceAllStringFunc(clean(s), func(match string) string {
		words := strings.Split(strings.Trim(match, "*"), " ")
		for i := range words {
			words[i] = m.style.strong.Render(words[i]) // one at a time, so wrapping can't split a style
		}
		return strings.Join(words, " ")
	})
	rail := m.style.muted.Render("│ ")
	return rail + strings.ReplaceAll(wrap(s, width-2), "\n", "\n"+rail)
}

func (m *Model) renderReview(t fleet.ThreadSummary, width int) []string {
	if opsVerdict(t) == "" {
		return nil
	}
	out := []string{m.quoteMessage(t.Review.Reason, width)}
	if t.Review.Evidence != "" {
		out = append(out, m.quoteMessage("Evidence: "+t.Review.Evidence, width))
	}
	if t.Review.Held != "" {
		out = append(out, m.quoteMessage("Left for you: "+t.Review.Held, width))
	}
	if canAccept(t) {
		st := m.style.plain
		if m.accept != 0 {
			st = m.style.choice
		}
		out = append(out, "", st.Render(fit(" a  Accept and "+acceptVerb(t)+" this thread ", min(width, 35))))
	}
	return out
}

func (m *Model) renderPosts(d api.ThreadDetailDTO, width, shown int) []string {
	posts := d.Posts
	var out []string
	posts = posts[max(len(posts)-shown, 0):]
	if hidden := max(d.Thread.PostCount, len(d.Posts)) - len(posts); hidden > 0 {
		out = append(out, "", m.style.muted.Render(wrap(
			fmt.Sprintf("%s not shown. See them with `fleet thread show %s`.", count(hidden, "earlier message", "earlier messages"), d.Thread.ID.Short()), width)))
	}
	for _, p := range posts {
		who, body := cleanLine(p.AuthorID), m.quoteMessage(p.Body, width)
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
