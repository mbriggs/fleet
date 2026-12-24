// Package tui is the terminal interface for answering questions and following threads.
package tui

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/mbriggs/fleet/internal/api"
	"github.com/mbriggs/fleet/internal/fleet"
)

const (
	requestTimeout = 30 * time.Second
	refreshDelay   = 150 * time.Millisecond
	pollInterval   = 15 * time.Second
	composerHeight = 3
)

// Changed asks for a refresh after a daemon event or reconnection.
type Changed struct{}

// Disconnected reports that live updates stopped.
type Disconnected struct{ Err error }

type (
	refreshMsg struct{}
	pollMsg    struct{}
	sentMsg    struct {
		draft  string
		notice string
		closes bool // the item leaves the list
		err    error
	}
)

type draft struct {
	text string
	mode int
}

// target is what an open composer writes to. It is fixed when the composer opens, so a refresh
// can't send the draft somewhere else.
type target struct {
	item     item
	revision int64 // thread revision on screen at that moment
}

const leftList = "This left the list. It was probably answered or closed somewhere else."

type composeKind int

const (
	composeNone composeKind = iota
	composeAnswer
	composeReply
	composeVerify
	composeDismiss
)

// replyModes starts with the agent's own default.
var replyModes = []fleet.HandoffMode{"", fleet.HandoffAsk, fleet.HandoffSend, fleet.HandoffDesign}

// Model is the Bubble Tea model.
type Model struct {
	ctx context.Context //nolint:containedctx // Bubble Tea commands have no context parameter
	api API
	now func() time.Time

	snap       snapshot
	items      []item
	selected   string
	last       int // position of the selection when it was last listed
	loaded     bool
	loading    bool
	stale      bool // another change arrived during a load
	outdated   bool // the running load began before an answer was sent
	refreshing bool // a delayed refresh is queued
	offline    error

	detailLoad int // the latest detail request, so a slower earlier one is ignored
	detail     *api.ThreadDetailDTO
	detailFor  string
	detailErr  error
	body       viewport.Model
	sheetLines int // how many of the body's first lines are the yellow question sheet

	lane fleet.AgentID // the selected agent's track
	at   time.Time     // the playhead, or zero for now
	span int           // index into spans

	browsing bool // the full list is open
	query    string
	cursor   string // the highlighted item in that list

	input       textarea.Model
	compose     composeKind
	target      target
	mode        int
	option      int   // chosen answer, or -1
	accept      int64 // Ops decision that Enter would accept, or 0
	shownOption int   // the option last scrolled into view
	drafts      map[string]draft
	sending     bool
	quitting    bool // q was pressed once while drafts were unsent

	notice    string
	noticeBad bool

	width, height int
	style         styles
}

// New returns a model that loads its data from the daemon.
func New(ctx context.Context, client API) *Model {
	input := textarea.New()
	input.ShowLineNumbers = false
	input.CharLimit = 0
	input.SetHeight(composerHeight)
	input.KeyMap.InsertNewline = key.NewBinding(key.WithKeys("shift+enter", "alt+enter", "ctrl+j"))
	input.SetStyles(inputStyles(true))
	return &Model{
		ctx: ctx, api: client, now: time.Now,
		body: viewport.New(), input: input,
		option: -1, shownOption: -1, drafts: map[string]draft{},
		width: 80, height: 24, style: newStyles(true),
	}
}

// inputStyles drops the default backgrounds, which assume a dark terminal.
func inputStyles(dark bool) textarea.Styles {
	s := textarea.DefaultStyles(dark)
	plain := lipgloss.NewStyle()
	s.Focused.Base, s.Focused.Text, s.Focused.CursorLine, s.Focused.Prompt = plain, plain, plain, plain
	s.Blurred = s.Focused
	s.Cursor.Color = newStyles(dark).clip.GetForeground()
	return s
}

func (m *Model) Init() tea.Cmd {
	return tea.Batch(tea.RequestBackgroundColor, m.refresh(), poll())
}

func poll() tea.Cmd {
	return tea.Tick(pollInterval, func(time.Time) tea.Msg { return pollMsg{} })
}

func (m *Model) refresh() tea.Cmd {
	if m.loading {
		m.stale = true
		return nil
	}
	m.loading = true
	return m.loadSnapshot()
}

func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	cmd := m.update(msg)
	m.layout()
	return m, cmd
}

func (m *Model) update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
	case tea.BackgroundColorMsg:
		m.style = newStyles(msg.IsDark())
		m.input.SetStyles(inputStyles(msg.IsDark()))
	case Changed:
		if m.refreshing {
			return nil
		}
		m.refreshing = true
		return tea.Tick(refreshDelay, func(time.Time) tea.Msg { return refreshMsg{} })
	case refreshMsg:
		m.refreshing = false
		return m.refresh()
	case pollMsg:
		return tea.Batch(m.refresh(), poll())
	case Disconnected:
		m.offline = msg.Err
	case snapshotMsg:
		return m.receiveSnapshot(msg)
	case detailMsg:
		m.receiveDetail(msg)
	case sentMsg:
		return m.receiveSent(msg)
	case tea.KeyPressMsg:
		return m.pressKey(msg)
	default:
		if m.compose != composeNone && !m.sending {
			var cmd tea.Cmd
			m.input, cmd = m.input.Update(msg)
			return cmd
		}
	}
	return nil
}

func (m *Model) receiveSnapshot(msg snapshotMsg) tea.Cmd {
	m.loading = false
	var again tea.Cmd
	if m.stale {
		m.stale = false
		again = m.refresh()
	}
	m.offline = msg.err
	outdated := m.outdated
	m.outdated = false
	if msg.err != nil || outdated {
		return again
	}
	if i := m.index(); i >= 0 {
		m.last = i
	}
	m.snap = msg.snapshot
	m.items = buildItems(m.snap)
	switch {
	case m.index() >= 0:
	case !m.loaded || m.selected == "":
		m.selectIndex(m.last)
	case strings.HasPrefix(m.selected, agentPrefix):
	case m.sending: // its own answer may be what removed it
	default:
		// Selecting a neighbor here could send the operator's next key to the wrong question.
		m.option, m.accept = -1, 0
		m.say(leftList, false)
	}
	m.loaded = true
	return tea.Batch(again, m.loadDetail())
}

func (m *Model) receiveDetail(msg detailMsg) {
	if msg.load != m.detailLoad || msg.item != m.selected {
		return
	}
	first := m.detailFor != msg.item
	follow := m.body.AtBottom()
	m.detailErr = msg.err
	if msg.err == nil {
		m.detail, m.detailFor = msg.detail, msg.item
	}
	m.layout()
	it, ok := m.current()
	// An Ops review comes before the messages, and the operator needs its reason to accept it.
	if ok && it.thread != nil && ((follow && !first) || (first && opsVerdict(*it.thread) == "")) {
		m.body.GotoBottom()
	}
}

func (m *Model) receiveSent(msg sentMsg) tea.Cmd {
	m.sending = false
	if msg.err != nil {
		m.say(sendError(msg.err), true)
		return m.refresh()
	}
	m.option, m.accept = -1, 0
	m.input.Reset()
	m.closeComposer()
	delete(m.drafts, msg.draft)
	m.say(msg.notice, false)
	m.outdated = m.loading
	if !msg.closes {
		return m.refresh()
	}
	m.removeSelected()
	return tea.Batch(m.refresh(), m.loadDetail())
}

// removeSelected moves on at once, so no key can reach an item that was just closed.
func (m *Model) removeSelected() {
	for _, kind := range []string{"", ":verify", ":dismiss"} {
		delete(m.drafts, m.selected+kind)
	}
	if i := m.index(); i >= 0 {
		m.last = i
		m.items = slices.Delete(m.items, i, i+1)
	}
	m.selectIndex(m.last)
}

func sendError(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "No reply from Fleet. It may have received this, so check before sending again."
	}
	return cleanLine(err.Error())
}

func (m *Model) say(notice string, bad bool) {
	m.notice, m.noticeBad = notice, bad
}

func (m *Model) index() int {
	return slices.IndexFunc(m.items, func(it item) bool { return it.id() == m.selected })
}

func (m *Model) current() (item, bool) {
	i := m.index()
	if i < 0 {
		return item{}, false
	}
	return m.items[i], true
}

func (m *Model) selectIndex(i int) {
	m.option, m.accept = -1, 0
	m.detail, m.detailFor, m.detailErr = nil, "", nil
	m.body.GotoTop()
	if len(m.items) == 0 {
		m.selected = ""
		return
	}
	it := m.items[min(max(i, 0), len(m.items)-1)]
	m.selected, m.lane = it.id(), it.agent()
}

// agentPrefix marks a selected agent that has no question or open thread to show.
const agentPrefix = "agent:"

// moveLane selects another agent and its most pressing item.
func (m *Model) moveLane(by int) tea.Cmd {
	lanes := m.lanes()
	if len(lanes) == 0 {
		return nil
	}
	i := slices.Index(lanes, m.lane)
	switch {
	case i < 0 && by < 0:
		i = len(lanes) - 1
	case i < 0:
		i = 0
	default:
		i = min(max(i+by, 0), len(lanes)-1)
	}
	if lanes[i] == m.lane {
		return nil
	}
	if first := slices.IndexFunc(m.items, func(it item) bool { return it.agent() == lanes[i] }); first >= 0 {
		m.selectIndex(first)
		return m.loadDetail()
	}
	m.option, m.accept = -1, 0
	m.detail, m.detailFor, m.detailErr = nil, "", nil
	m.selected, m.lane = agentPrefix+lanes[i].String(), lanes[i]
	m.body.GotoTop()
	return nil
}

func (m *Model) move(by int) tea.Cmd {
	from := m.index()
	if from < 0 {
		from = m.last - max(by, 0) // the next item has moved into the removed one's place
	}
	if len(m.items) == 0 {
		return nil
	}
	m.at = time.Time{}
	next := (from + by + len(m.items)) % len(m.items)
	if next == m.index() {
		return nil
	}
	m.selectIndex(next)
	return m.loadDetail()
}

func (m *Model) pressKey(msg tea.KeyPressMsg) tea.Cmd {
	if msg.String() == "ctrl+c" {
		return m.quit()
	}
	if m.sending {
		return nil
	}
	m.say("", false)
	if msg.String() != "q" || m.compose != composeNone {
		m.quitting = false
	}
	if m.compose != composeNone {
		return m.pressComposerKey(msg)
	}
	if m.browsing {
		return m.pressListKey(msg)
	}
	if cmd, ok := m.pressMovementKey(msg.String()); ok {
		return cmd
	}
	return m.pressActionKey(msg.String())
}

// quit asks for a second key when it would lose something the operator wrote.
func (m *Model) quit() tea.Cmd {
	unsent := len(m.drafts) > 0 || (m.compose != composeNone && strings.TrimSpace(m.input.Value()) != "")
	if !unsent || m.quitting {
		return tea.Quit
	}
	m.quitting = true
	m.say("Quitting discards what you haven't sent. Press the same key again to quit.", true)
	return nil
}

func (m *Model) pressMovementKey(name string) (tea.Cmd, bool) {
	switch name {
	case "up", "k":
		return m.moveLane(-1), true
	case "down", "j":
		return m.moveLane(1), true
	case "shift+tab":
		return m.move(-1), true
	case "tab":
		return m.move(1), true
	case "left", "h":
		m.option, m.accept = -1, 0
		m.stepRun(-1)
		m.body.GotoTop()
	case "right", "l":
		m.stepRun(1)
		m.body.GotoTop()
	case "z":
		m.span = (m.span + 1) % len(spans)
	case "/":
		m.browsing, m.query, m.cursor = true, "", m.selected
		m.option, m.accept = -1, 0
	case "pgdown", "space", "ctrl+d":
		m.body.HalfPageDown()
	case "pgup", "b", "ctrl+u":
		m.body.HalfPageUp()
	default:
		return nil, false
	}
	return nil, true
}

func (m *Model) pressActionKey(name string) tea.Cmd {
	it, ok := m.current()
	switch {
	case name == "q":
		return m.quit()
	case name == "R":
		return m.refresh()
	case name == "esc" && (m.option >= 0 || m.accept != 0):
		m.option, m.accept = -1, 0
	case name == "esc":
		m.at = time.Time{}
	case !ok:
	case m.lookingBack(): // the question or thread isn't on screen
	case it.question != nil:
		return m.pressQuestionKey(name, *it.question)
	default:
		return m.pressThreadKey(name, *it.thread)
	}
	return nil
}

// pressThreadKey takes two keys to accept a recommendation, like answering a question.
func (m *Model) pressThreadKey(name string, t fleet.ThreadSummary) tea.Cmd {
	accept := m.accept
	m.accept = 0
	switch {
	case name == "a" && canAccept(t):
		m.accept = t.Review.ID
		m.showAccept(t)
	case name == "enter" && accept != 0:
		if !canAccept(t) || t.Review.ID != accept {
			m.say("Ops changed its suggestion, so nothing was sent.", true)
			return nil
		}
		to, _ := t.Review.Recommends()
		return m.send("/api/ops/"+strconv.FormatInt(accept, 10)+"/accept", nil, sentMsg{notice: "Thread " + string(to) + ".", closes: true})
	case name == "enter" || name == "r":
		return m.openComposer(composeReply)
	case name == "v":
		return m.openComposer(composeVerify)
	case name == "d":
		return m.openComposer(composeDismiss)
	}
	return nil
}

// pressQuestionKey takes two keys to send an option, so one stray digit can't approve anything.
func (m *Model) pressQuestionKey(name string, q api.QuestionDTO) tea.Cmd {
	if len(name) == 1 && name[0] >= '0' && name[0] <= '9' {
		m.pressDigit(int(name[0]-'0'), len(q.Options))
		return nil
	}
	switch {
	case name == "enter" && m.option >= 0 && m.option < len(q.Options):
		return m.answer(q, q.Options[m.option], item{question: &q}.id())
	case name == "enter" || name == "r":
		m.option = -1
		return m.openComposer(composeAnswer)
	}
	return nil
}

// pressDigit builds a two-digit number only when there are that many options. A number that
// isn't an option clears the choice, so Enter can't send something the operator didn't type.
func (m *Model) pressDigit(digit, options int) {
	number := digit
	if options > 9 {
		number += (m.option + 1) * 10
	}
	if number < 1 || number > options {
		m.option = -1
		m.say("There is no option "+strconv.Itoa(number)+". Nothing is chosen.", true)
		return
	}
	m.option = number - 1
}

// canPickMode is false for agents without a repository. They keep one conversation, and naming a
// mode would start a separate run instead.
func (m *Model) canPickMode() bool {
	t := m.target.item.thread
	return t != nil && m.snap.agents[t.AgentID].RepoPath != nil
}

func (m *Model) openComposer(kind composeKind) tea.Cmd {
	it, ok := m.current()
	if !ok {
		return nil
	}
	m.compose = kind
	m.target = target{item: it}
	if m.detail != nil && m.detailFor == it.id() {
		m.target.revision = m.detail.Thread.Revision
	} else if it.thread != nil {
		m.target.revision = it.thread.Revision
	}
	saved := m.drafts[m.draftKey()]
	m.mode = saved.mode
	m.input.SetValue(saved.text)
	return m.input.Focus()
}

// matches lists the items whose title or agent contains every typed word.
func (m *Model) matches() []item {
	words := strings.Fields(strings.ToLower(m.query))
	var out []item
	for _, it := range m.items {
		text := strings.ToLower(it.title() + " " + it.agent().String())
		if !slices.ContainsFunc(words, func(w string) bool { return !strings.Contains(text, w) }) {
			out = append(out, it)
		}
	}
	return out
}

func (m *Model) pressListKey(msg tea.KeyPressMsg) tea.Cmd {
	found := m.matches()
	i := slices.IndexFunc(found, func(it item) bool { return it.id() == m.cursor })
	switch msg.String() {
	case "esc":
		m.browsing = false
		return nil
	case "enter":
		if i < 0 {
			return nil
		}
		m.browsing, m.at = false, time.Time{}
		if m.cursor == m.selected {
			return nil
		}
		m.selectIndex(slices.IndexFunc(m.items, func(it item) bool { return it.id() == m.cursor }))
		return m.loadDetail()
	case "up", "shift+tab":
		i = max(i-1, 0)
	case "down", "tab":
		i = min(i+1, len(found)-1)
	case "backspace":
		if r := []rune(m.query); len(r) > 0 {
			m.query = string(r[:len(r)-1])
		}
		return nil
	default:
		if msg.Text == "" {
			return nil
		}
		m.query += msg.Text
		found, i = m.matches(), 0
	}
	if i >= 0 && i < len(found) {
		m.cursor = found[i].id()
	}
	return nil
}

func (m *Model) draftKey() string {
	switch m.compose {
	case composeVerify:
		return m.target.item.id() + ":verify"
	case composeDismiss:
		return m.target.item.id() + ":dismiss"
	case composeNone, composeAnswer, composeReply:
	}
	return m.target.item.id()
}

func (m *Model) closeComposer() {
	if m.compose == composeNone {
		return
	}
	if text := m.input.Value(); strings.TrimSpace(text) != "" {
		m.drafts[m.draftKey()] = draft{text: text, mode: m.mode}
	} else {
		delete(m.drafts, m.draftKey())
	}
	m.compose = composeNone
	m.input.Blur()
}

func (m *Model) pressComposerKey(msg tea.KeyPressMsg) tea.Cmd {
	switch msg.String() {
	case "esc":
		m.closeComposer()
		return m.loadDetail()
	case "tab":
		if m.compose == composeReply && m.canPickMode() {
			m.mode = (m.mode + 1) % len(replyModes)
		}
		return nil
	case "enter":
		return m.submit()
	case "pgdown":
		m.body.HalfPageDown()
		return nil
	case "pgup":
		m.body.HalfPageUp()
		return nil
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return cmd
}

func (m *Model) submit() tea.Cmd {
	text := strings.TrimSpace(m.input.Value())
	it := m.target.item
	open := slices.ContainsFunc(m.items, func(listed item) bool { return listed.id() == it.id() })
	switch {
	case !open:
		m.say("This left the list, so nothing was sent. Copy your draft before closing it.", true)
		return nil
	case text == "":
		m.say("Write something first.", true)
		return nil
	case it.question != nil:
		return m.answer(*it.question, text, m.draftKey())
	case m.compose == composeVerify:
		return m.resolve(*it.thread, fleet.ThreadVerified, text)
	case m.compose == composeDismiss:
		return m.resolve(*it.thread, fleet.ThreadDismissed, text)
	}
	req := api.ReplyThreadRequest{Body: text}
	if mode := replyModes[m.mode]; mode != "" && m.canPickMode() {
		req.Mode = &mode
	}
	return m.send("/api/threads/"+url.PathEscape(string(it.thread.ID))+"/replies", req,
		sentMsg{draft: m.draftKey(), notice: "Reply sent."})
}

func (m *Model) answer(q api.QuestionDTO, text, draftKey string) tea.Cmd {
	return m.send("/api/questions/"+url.PathEscape(string(q.ID))+"/answer", api.AnswerQuestionRequest{Answer: text},
		sentMsg{draft: draftKey, notice: "Answer sent.", closes: true})
}

// resolve names the revision the operator was reading, so the daemon rejects it if the thread
// changed while they typed.
func (m *Model) resolve(t fleet.ThreadSummary, d fleet.ThreadDisposition, reason string) tea.Cmd {
	return m.send("/api/threads/"+url.PathEscape(string(t.ID))+"/resolve",
		api.ResolveThreadRequest{Disposition: d, Reason: reason, Revision: m.target.revision},
		sentMsg{draft: m.draftKey(), notice: "Thread " + string(d) + ".", closes: true})
}

func (m *Model) send(path string, body any, done sentMsg) tea.Cmd {
	m.sending = true
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, requestTimeout)
		defer cancel()
		done.err = m.api.Post(ctx, path, body, nil)
		return done
	}
}
