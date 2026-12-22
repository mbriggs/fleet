package tui

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/mbriggs/fleet/internal/api"
	"github.com/mbriggs/fleet/internal/fleet"
)

// spans are the lengths of time the score can show.
var spans = []time.Duration{6 * time.Hour, 24 * time.Hour, time.Hour}

const (
	minTickCells = 9
	minuteLayout = "15:04"
)

type cell struct {
	text  string
	style lipgloss.Style
}

func paint(cells []cell) string {
	var b strings.Builder
	for _, c := range cells {
		b.WriteString(c.style.Render(c.text))
	}
	return b.String()
}

// lanes keeps the daemon's order, so tracks stay in place as work changes. Agents that were
// removed but still have open work come last.
func (m *Model) lanes() []fleet.AgentID {
	lanes := slices.Clone(m.snap.order)
	for _, it := range m.items {
		if a := it.agent(); a != "" && !slices.Contains(lanes, a) {
			lanes = append(lanes, a)
		}
	}
	return lanes
}

func startOf(s api.SessionSummaryDTO) time.Time {
	if s.StartedAt != nil {
		return s.StartedAt.Time
	}
	return s.CreatedAt.Time
}

func (m *Model) endOf(s api.SessionSummaryDTO) time.Time {
	switch {
	case s.FinishedAt != nil:
		return s.FinishedAt.Time
	case s.Status.IsTerminal():
		return startOf(s)
	}
	return m.now()
}

func runFailed(s api.SessionSummaryDTO) bool {
	return s.Status.IsFailure() || s.Outcome == fleet.OutcomeFailed || s.Outcome == fleet.OutcomeBlocked
}

// runsOf lists an agent's loaded runs, oldest first.
func (m *Model) runsOf(agent fleet.AgentID) []api.SessionSummaryDTO {
	var runs []api.SessionSummaryDTO
	for _, s := range m.snap.sessions {
		if s.AgentID == agent {
			runs = append(runs, s)
		}
	}
	slices.SortStableFunc(runs, func(a, b api.SessionSummaryDTO) int { return startOf(a).Compare(startOf(b)) })
	return runs
}

// runAt returns what an agent was doing at a moment, preferring the run that started last.
func (m *Model) runAt(agent fleet.AgentID, at time.Time) *api.SessionSummaryDTO {
	runs := m.runsOf(agent)
	for i, s := range slices.Backward(runs) {
		if !startOf(s).After(at) && !m.endOf(s).Before(at) {
			return &runs[i]
		}
	}
	return nil
}

func (m *Model) lookingBack() bool { return !m.at.IsZero() }

// stepRun moves the playhead between the selected agent's runs. Stepping past the latest one
// returns to now.
func (m *Model) stepRun(by int) {
	if m.lane == "" {
		if lanes := m.lanes(); len(lanes) > 0 {
			m.lane = lanes[0]
		}
	}
	runs := m.runsOf(m.lane)
	if by > 0 {
		if !m.lookingBack() {
			return
		}
		for _, s := range runs {
			if startOf(s).After(m.at) {
				m.at = startOf(s)
				return
			}
		}
		m.at = time.Time{}
		return
	}
	from := m.at
	if !m.lookingBack() {
		from = m.now()
	}
	for _, s := range slices.Backward(runs) {
		if startOf(s).Before(from) {
			m.at = startOf(s)
			return
		}
	}
	if len(m.snap.sessions) >= sessionLimit {
		m.say("That's as far back as this screen loads. The dashboard has older runs.", false)
		return
	}
	m.say("No earlier runs for "+cmp.Or(m.lane.String(), "this agent")+".", false)
}

// window returns the period on screen. It moves back only when the playhead would be off it.
func (m *Model) window() (from, to time.Time) {
	to = m.now()
	span := spans[m.span]
	if m.lookingBack() && m.at.Before(to.Add(-span)) {
		to = m.at.Add(span / 2)
	}
	return to.Add(-span), to
}

// renderScore draws the shared time axis and one track per agent.
func (m *Model) renderScore(f frame) []string {
	width := m.width - f.track - 2 // the last two cells hold the now line and a margin
	from, to := m.window()
	column := func(at time.Time) int {
		return int(float64(width) * float64(at.Sub(from)) / float64(to.Sub(from)))
	}
	lanes := m.lanes()
	start := 0
	if i := slices.Index(lanes, m.lane); i >= f.lanes {
		start = i - f.lanes + 1
	}
	shown := lanes[start:min(start+f.lanes, len(lanes))]

	more := ""
	if hidden := len(lanes) - len(shown); hidden > 0 {
		more = fmt.Sprintf("+%d more", hidden)
	}
	head := width
	if m.lookingBack() {
		head = min(max(column(m.at), 0), width-1)
	}
	margin := cell{" ", m.style.plain}
	rows := []string{m.style.muted.Render(fit("  "+more, f.track)) + m.axis(from, to, width, head, column)}
	for i, agent := range shown {
		row := m.laneRow
		if agent == m.lane {
			row = m.selectedRow
		}
		state := m.laneState(agent)
		lines := func(track []cell) []cell {
			if m.lookingBack() {
				track[head] = cell{"┃", m.style.wait}
			}
			edge := " "
			if !to.Before(m.now()) {
				edge = "│"
			}
			return append(track, cell{edge, m.style.wait}, margin)
		}
		rows = append(rows, row(laneMark(state, f), m.laneName(agent, f), lines(m.track(agent, width, column)), f.track))
		if f.perLane == 1 {
			continue
		}
		rows = append(rows, row(margin, cell{state.text, state.style}, lines(m.captions(agent, width, column)), f.track))
		if f.perLane == 3 && i < len(shown)-1 {
			rows = append(rows, m.laneRow(margin, margin, lines(blankCells(width, m.style.plain)), f.track))
		}
	}
	return rows
}

func (m *Model) laneRow(mark, label cell, track []cell, labelWidth int) string {
	return paint(append([]cell{{" ", m.style.plain}, mark, {fit(label.text, labelWidth-3) + " ", label.style}}, track...))
}

// selectedRow marks the selected agent with a bar as well as a tint.
func (m *Model) selectedRow(mark, label cell, track []cell, labelWidth int) string {
	cells := append([]cell{{"▌", m.style.wait}, mark, {fit(label.text, labelWidth-3) + " ", label.style}}, track...)
	for i := range cells {
		cells[i].style = cells[i].style.Background(m.style.lift)
	}
	return paint(cells)
}

func (m *Model) laneName(agent fleet.AgentID, f frame) cell {
	if f.perLane > 1 {
		return cell{agent.String(), m.style.strong}
	}
	return cell{" " + agent.String(), m.style.strong}
}

// laneMark stands in for the state line that compact tracks have no room for.
func laneMark(state laneState, f frame) cell {
	if f.perLane > 1 || state.mark == "" {
		return cell{" ", state.style}
	}
	return cell{state.mark, state.style}
}

type laneState struct {
	mark, text string
	style      lipgloss.Style
}

// laneState says what an agent is doing now, or was doing at the playhead.
func (m *Model) laneState(agent fleet.AgentID) laneState {
	if m.lookingBack() {
		if s := m.runAt(agent, m.at); s != nil {
			return laneState{"", runSource(*s), m.style.plain}
		}
		return laneState{"", "not running", m.style.muted}
	}
	runs := m.runsOf(agent)
	working := ""
	for _, s := range slices.Backward(runs) {
		if s.Status.IsExecuting() {
			working = m.age(fleet.NewTimestamp(startOf(s)))
			break
		}
	}
	for _, it := range m.items {
		if it.question == nil || it.agent() != agent {
			continue
		}
		text := "waiting " + m.age(it.question.CreatedAt)
		if working != "" && !m.stoppedToAsk(agent) {
			text += ", working"
		}
		return laneState{markQuestion, text, m.style.wait}
	}
	if working != "" {
		return laneState{markWorking, "working " + working, m.style.active}
	}
	return m.restingState(m.snap.agents[agent], runs)
}

// stoppedToAsk is true when every run in progress is itself waiting for an answer.
func (m *Model) stoppedToAsk(agent fleet.AgentID) bool {
	for _, s := range m.runsOf(agent) {
		asked := slices.ContainsFunc(m.snap.questions, func(q api.QuestionDTO) bool {
			return q.SessionID != nil && *q.SessionID == s.ID
		})
		if s.Status.IsExecuting() && !asked {
			return false
		}
	}
	return true
}

// restingState describes an agent with no question and nothing running.
func (m *Model) restingState(info api.AgentSummaryDTO, runs []api.SessionSummaryDTO) laneState {
	switch {
	case info.CircuitTripped:
		return laneState{"×", "schedule stopped", m.style.failed}
	case len(runs) == 0 && info.LastActivityAt != nil:
		return laneState{"", "idle " + m.age(*info.LastActivityAt), m.style.muted}
	case len(runs) == 0:
		return laneState{"", "no runs yet", m.style.muted}
	}
	last := runs[len(runs)-1]
	age := m.age(fleet.NewTimestamp(m.endOf(last)))
	switch {
	case last.Status.IsParked():
		return laneState{"╌", "parked " + m.age(fleet.NewTimestamp(startOf(last))), m.style.wait}
	case runFailed(last):
		return laneState{markFailed, runResult(last) + " " + age, m.style.failed}
	case info.Paused:
		return laneState{"‖", "paused", m.style.muted}
	}
	return laneState{"", "idle " + age, m.style.muted}
}

func blankCells(width int, st lipgloss.Style) []cell {
	cells := make([]cell, width)
	for i := range cells {
		cells[i] = cell{" ", st}
	}
	return cells
}

// captions labels the agent's oldest question and latest failure under their marks. A caption
// that would run into another is left out.
func (m *Model) captions(agent fleet.AgentID, width int, column func(time.Time) int) []cell {
	cells := blankCells(width, m.style.plain)
	if m.lookingBack() {
		return cells
	}
	write := func(at time.Time, text string, st lipgloss.Style) {
		if at := column(at); at < 0 || at >= width || len(text)+2 > width {
			return
		}
		start := min(max(column(at)-len(text)/2, 0), width-len(text)-1)
		for i := max(start-1, 0); i <= start+len(text); i++ {
			if cells[i].text != " " {
				return
			}
		}
		for i, r := range text {
			cells[start+i] = cell{string(r), st}
		}
	}
	for _, it := range m.items {
		if it.question != nil && it.agent() == agent {
			at := it.question.CreatedAt.Time
			write(at, "asked "+at.Local().Format(minuteLayout), m.style.wait)
			break
		}
	}
	for _, s := range slices.Backward(m.runsOf(agent)) {
		if runFailed(s) {
			end := m.endOf(s)
			write(end, runResult(s)+" "+end.Local().Format(minuteLayout), m.style.failed)
			break
		}
	}
	return cells
}

// track draws an agent's runs at half-cell precision, so short runs close together stay apart.
func (m *Model) track(agent fleet.AgentID, width int, column func(time.Time) int) []cell {
	const (
		idle = iota
		waiting
		done
		active
	)
	half := make([]int, width*2)
	marks := map[int]cell{}
	from, to := m.window()
	position := func(at time.Time) int {
		return min(max(int(float64(width*2)*float64(at.Sub(from))/float64(to.Sub(from))), 0), width*2)
	}
	fill := func(start, end time.Time, kind int) {
		if end.Before(from) || start.After(to) {
			return
		}
		first := min(position(start), width*2-1)
		for i := first; i < max(position(end), first+1); i++ {
			half[i] = max(half[i], kind)
		}
	}
	asked := map[fleet.SessionID]time.Time{}
	for _, q := range m.snap.questions {
		if q.AgentID == nil || *q.AgentID != agent {
			continue
		}
		if q.SessionID != nil {
			asked[*q.SessionID] = q.CreatedAt.Time
		}
		fill(q.CreatedAt.Time, m.now(), waiting)
		if at := column(q.CreatedAt.Time); at >= 0 && at < width {
			marks[at] = cell{markQuestion, m.style.wait}
		}
	}
	for _, s := range m.runsOf(agent) {
		start, end, kind := startOf(s), m.endOf(s), done
		if at, ok := asked[s.ID]; ok {
			end = at // it stopped to wait for the operator
		} else if s.Status.IsExecuting() {
			kind = active
		} else if s.Status.IsParked() {
			kind = waiting
		}
		fill(start, end, kind)
		if at := column(end); runFailed(s) && !end.Before(from) && !end.After(to) {
			marks[min(max(at, 0), width-1)] = cell{markFailed, m.style.failed}
		}
	}
	cells := make([]cell, width)
	for i := range cells {
		left, right := half[i*2], half[i*2+1]
		kind := max(left, right)
		if mark, ok := marks[i]; ok {
			cells[i] = mark
			continue
		}
		if kind <= waiting {
			cells[i] = [...]cell{{"─", m.style.rule}, {"╌", m.style.wait}}[kind]
			continue
		}
		st := m.style.clip
		if kind == active {
			st = m.style.active
		}
		text := "█"
		if kind == active {
			text = "▓" // color alone would not tell it from finished work
		} else if left <= waiting {
			text = "▐"
		} else if right <= waiting {
			text = "▌"
		}
		cells[i] = cell{text, st}
	}
	return cells
}

func (m *Model) axis(from, to time.Time, width, head int, column func(time.Time) int) string {
	label := "now"
	if m.lookingBack() {
		label = m.at.Local().Format(minuteLayout)
		if m.now().Sub(m.at) >= 24*time.Hour {
			label = m.at.Local().Format("Mon " + minuteLayout)
		}
	}
	labelAt := min(max(head-len(label)/2, 0), width+1-len(label))
	line := []rune(strings.Repeat(" ", width+2))
	step := tickStep(to.Sub(from), width)
	local := from.Local()
	tick := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, local.Location())
	for ; tick.Before(to); tick = tick.Add(step) {
		text := tick.Format(minuteLayout)
		if text == "00:00" {
			text = tick.Format("Mon")
		}
		at := column(tick)
		if tick.Before(from) || at+len(text) > width || (at+len(text) >= labelAt && at <= labelAt+len(label)) {
			continue
		}
		copy(line[at:], []rune(text))
	}
	return m.style.muted.Render(string(line[:labelAt])) + m.style.wait.Bold(true).Render(label) +
		m.style.muted.Render(string(line[labelAt+len(label):]))
}

func tickStep(span time.Duration, width int) time.Duration {
	for _, step := range []time.Duration{10 * time.Minute, 30 * time.Minute, time.Hour, 2 * time.Hour, 3 * time.Hour, 6 * time.Hour} {
		if int(span/step)*minTickCells <= width {
			return step
		}
	}
	return 12 * time.Hour
}

// symbol draws the same pixels as agentGlyph in the web dashboard, two per cell.
func symbol(name string) [4]string {
	hash := uint32(2166136261)
	for _, r := range name {
		hash = (hash ^ uint32(r)) * 16777619 //nolint:gosec // runes are never negative
	}
	on := func(x, y int) bool { return y < 7 && hash>>(y*4+min(x, 6-x))&1 == 1 }
	var rows [4]string
	for row := range rows {
		for x := range 7 {
			switch top, bottom := on(x, row*2), on(x, row*2+1); {
			case top && bottom:
				rows[row] += "█"
			case top:
				rows[row] += "▀"
			case bottom:
				rows[row] += "▄"
			default:
				rows[row] += " "
			}
		}
	}
	return rows
}

func runSource(s api.SessionSummaryDTO) string {
	switch {
	case s.RoutineID != nil:
		return cleanLine(string(*s.RoutineID))
	case s.HandoffMode != nil:
		return "handoff, " + string(*s.HandoffMode)
	}
	return strings.ReplaceAll(string(s.Trigger), "_", " ") + " run"
}

// runTitle prefers the thread's title, which says what the run was for.
func (m *Model) runTitle(s api.SessionSummaryDTO) string {
	for _, t := range m.snap.threads {
		if s.ThreadID != nil && t.ID == *s.ThreadID {
			return cleanLine(t.Title)
		}
	}
	source := runSource(s)
	return strings.ToUpper(source[:1]) + source[1:]
}

func runResult(s api.SessionSummaryDTO) string {
	result := string(s.Status)
	if s.Outcome != "" && s.Status.IsTerminal() && !s.Status.IsFailure() {
		result = string(s.Outcome)
	}
	return strings.ReplaceAll(result, "_", " ")
}

// renderRun describes the run under the playhead.
func (m *Model) renderRun(s api.SessionSummaryDTO, lead string, width int) []string {
	start, end := startOf(s), m.endOf(s)
	when := start.Local().Format(minuteLayout) + " to " + end.Local().Format(minuteLayout) + ", " + duration(end.Sub(start))
	if s.Status.IsExecuting() {
		when = "since " + start.Local().Format(minuteLayout) + ", " + duration(end.Sub(start))
	}
	st := m.style.muted
	if runFailed(s) {
		st = m.style.failed
	}
	out := []string{
		m.style.strong.Render(ansi.Truncate(m.runTitle(s), width, "…")),
		m.style.muted.Render(lead) + st.Render(runResult(s)) + m.style.muted.Render(" · "+when), "",
	}
	for _, text := range []*string{s.Summary, s.Error} {
		if text != nil && strings.TrimSpace(*text) != "" {
			out = append(out, strings.Split(m.quoteMessage(strings.TrimSpace(*text), width), "\n")...)
			out = append(out, "")
		}
	}
	if s.PRURL != nil {
		out = append(out, strings.Split(wrap(clean(*s.PRURL), width), "\n")...)
	}
	return append(out, m.style.muted.Render(fit("fleet logs "+s.ID.Short(), width)))
}

func duration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "under a minute"
	case d < time.Hour:
		return fmt.Sprintf("%d min", int(d.Minutes()))
	}
	return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
}
