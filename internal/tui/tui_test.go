package tui

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/mbriggs/fleet/internal/api"
	"github.com/mbriggs/fleet/internal/fleet"
)

var testNow = time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

// memoryFleet applies answers and thread changes the way the daemon does.
type memoryFleet struct {
	questions []api.QuestionDTO
	threads   []fleet.ThreadSummary
	sessions  []api.SessionSummaryDTO
	posts     map[fleet.ThreadID][]fleet.ThreadPost
	work      []fleet.WorkItem
	answers   map[string]string
	replies   []api.ReplyThreadRequest
	repliedTo map[string][]string // bodies by path
	accepted  []string
	health    api.HealthResponse
	down      error
}

func (f *memoryFleet) Get(_ context.Context, path string, dst any) error {
	if f.down != nil {
		return f.down
	}
	path, _, _ = strings.Cut(path, "?")
	var val any
	switch path {
	case "/api/questions":
		val = f.questions
	case "/api/threads":
		val = f.threads
	case "/api/sessions":
		val = f.sessions
	case "/api/work":
		val = f.work
	case "/api/health":
		val = f.health
	case "/api/agents":
		repo := "/src/gs"
		var agents []api.AgentSummaryDTO
		for _, name := range []fleet.AgentID{"gs", "web", "ops"} {
			a := api.AgentSummaryDTO{Name: name, Kind: fleet.AgentKindWorkspace, Harness: fleet.HarnessScript, Delivery: fleet.DeliveryReport, NotesPath: "agents/gs.md"}
			if name != "ops" {
				a.RepoPath = &repo
			}
			agents = append(agents, a)
		}
		val = agents
	default:
		id, ok := strings.CutPrefix(path, "/api/threads/")
		if !ok {
			return errors.New("not found: " + path)
		}
		for _, t := range f.threads {
			if string(t.ID) == id {
				val = api.ThreadDetailDTO{Thread: t, Posts: f.posts[t.ID]}
			}
		}
		if val == nil {
			return errors.New("thread not found")
		}
	}
	raw, err := json.Marshal(val)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}

func (f *memoryFleet) Post(_ context.Context, path string, body, _ any) error {
	if f.down != nil {
		return f.down
	}
	if strings.HasPrefix(path, "/api/ops/") {
		f.accepted = append(f.accepted, path)
		f.threads = f.threads[1:]
		return nil
	}
	switch req := body.(type) {
	case api.AnswerQuestionRequest:
		for i, q := range f.questions {
			if path == "/api/questions/"+string(q.ID)+"/answer" {
				f.answers[string(q.ID)] = req.Answer
				f.questions = append(f.questions[:i:i], f.questions[i+1:]...)
				return nil
			}
		}
		return errors.New("question is no longer pending")
	case api.ReplyThreadRequest:
		if f.repliedTo == nil {
			f.repliedTo = map[string][]string{}
		}
		f.repliedTo[path] = append(f.repliedTo[path], req.Body)
		f.replies = append(f.replies, req)
		return nil
	case api.ResolveThreadRequest:
		for i, t := range f.threads {
			if path != "/api/threads/"+string(t.ID)+"/resolve" {
				continue
			}
			if t.Revision != req.Revision {
				return errors.New("thread changed since you opened it")
			}
			f.threads = append(f.threads[:i:i], f.threads[i+1:]...)
			return nil
		}
	}
	return errors.New("not found: " + path)
}

func question(id, body string, age time.Duration, options ...string) api.QuestionDTO {
	return api.QuestionDTO{
		ID: fleet.QuestionID(id), Body: body, Options: options,
		Status: fleet.QuestionPending, CreatedAt: fleet.NewTimestamp(testNow.Add(-age)),
	}
}

func thread(id, title string, age time.Duration) fleet.ThreadSummary {
	at := fleet.NewTimestamp(testNow.Add(-age))
	return fleet.ThreadSummary{ThreadRecord: fleet.ThreadRecord{
		ID: fleet.ThreadID(id), AgentID: "gs", Title: title,
		Disposition: fleet.ThreadOpen, Revision: 1, CreatedAt: at, UpdatedAt: at,
	}}
}

type screen struct {
	t *testing.T
	m *Model
}

func open(t *testing.T, f *memoryFleet, width int) screen {
	t.Helper()
	if f.answers == nil {
		f.answers = map[string]string{}
	}
	m := New(context.Background(), f)
	m.now = func() time.Time { return testNow }
	s := screen{t: t, m: m}
	s.send(tea.WindowSizeMsg{Width: width, Height: 30})
	s.refresh()
	return s
}

func (s screen) send(msg tea.Msg) {
	s.t.Helper()
	_, cmd := s.m.Update(msg)
	// An open composer only schedules cursor blinks, which would block here.
	if s.m.compose == composeNone || s.m.sending {
		s.run(cmd)
	}
}

func (s screen) run(cmd tea.Cmd) {
	s.t.Helper()
	if cmd == nil {
		return
	}
	switch msg := cmd().(type) {
	case tea.BatchMsg:
		for _, c := range msg {
			s.run(c)
		}
	case tea.QuitMsg:
	default:
		_, next := s.m.Update(msg)
		s.run(next)
	}
}

func (s screen) refresh() {
	s.t.Helper()
	_, cmd := s.m.Update(refreshMsg{})
	s.run(cmd)
}

func (s screen) press(keys ...string) {
	s.t.Helper()
	special := map[string]rune{"enter": tea.KeyEnter, "esc": tea.KeyEscape, "tab": tea.KeyTab, "down": tea.KeyDown, "up": tea.KeyUp, "left": tea.KeyLeft, "right": tea.KeyRight}
	for _, k := range keys {
		if code, ok := special[k]; ok {
			s.send(tea.KeyPressMsg{Code: code})
			continue
		}
		for _, r := range k {
			s.send(tea.KeyPressMsg{Code: r, Text: string(r)})
		}
	}
}

func (s screen) text() string { return ansi.Strip(s.m.View().Content) }

func (s screen) shows(want string) {
	s.t.Helper()
	if got := s.text(); !strings.Contains(got, want) {
		s.t.Fatalf("screen does not show %q:\n%s", want, got)
	}
}

func TestAnswerTakesTwoKeysAndMovesOn(t *testing.T) {
	f := &memoryFleet{questions: []api.QuestionDTO{
		question("new", "Second question", time.Minute, "Yes", "No"),
		question("old", "First question", time.Hour, "Allow", "Deny"),
	}}
	s := open(t, f, 120)
	s.press("2")
	if len(f.answers) != 0 {
		t.Fatalf("one key sent an answer: %v", f.answers)
	}
	s.shows("Enter send “Deny”")
	s.press("enter")
	if f.answers["old"] != "Deny" || len(f.answers) != 1 {
		t.Fatalf("answers=%v", f.answers)
	}
	s.press("r", "Only on staging", "enter")
	if f.answers["new"] != "Only on staging" {
		t.Fatalf("answers=%v", f.answers)
	}
}

func TestSmallTerminalShowsQuestionThenQueue(t *testing.T) {
	f := &memoryFleet{
		questions: []api.QuestionDTO{question("q", "Deploy docs?", time.Hour, "Allow", "Deny")},
		threads:   []fleet.ThreadSummary{thread("t1", "Fix uploads", time.Hour), thread("t2", "Trim logs", 2*time.Hour)},
	}
	s := open(t, f, 80)
	s.shows("Deploy docs?")
	s.press("1", "enter")
	if f.answers["q"] != "Allow" {
		t.Fatalf("answers=%v", f.answers)
	}
	s.shows("Fix uploads")
	s.shows("Trim logs")
}

func TestQuestionAnsweredElsewhereNeverRedirectsKeys(t *testing.T) {
	first, second := question("a", "Deploy docs?", time.Hour, "Allow", "Deny"), question("b", "Drop table?", time.Minute, "Allow", "Deny")
	f := &memoryFleet{questions: []api.QuestionDTO{first, second}}
	s := open(t, f, 120)
	s.press("1")
	f.questions = []api.QuestionDTO{second}
	s.refresh()
	s.shows("left the list")
	s.press("enter", "1", "enter")
	if len(f.answers) != 0 {
		t.Fatalf("keys meant for a removed question answered another: %v", f.answers)
	}
	s.press("tab", "1", "enter")
	if f.answers["b"] != "Allow" {
		t.Fatalf("answers=%v", f.answers)
	}

	f.questions = []api.QuestionDTO{first}
	s.refresh()
	s.press("tab", "r", "long draft")
	f.questions = nil
	s.refresh()
	s.press("enter")
	s.shows("long draft")
	if len(f.answers) != 1 {
		t.Fatalf("answered a removed question: %v", f.answers)
	}
}

func TestDraftSurvivesFailureAndClosing(t *testing.T) {
	f := &memoryFleet{threads: []fleet.ThreadSummary{thread("t1", "Fix uploads", time.Hour), thread("t2", "Other", 2*time.Hour)}}
	s := open(t, f, 120)
	s.press("r", "tab", "Why did it fail?")
	f.down = errors.New("could not connect to fleet daemon")
	s.press("enter")
	s.shows("could not connect to fleet daemon")
	s.shows("Why did it fail?")
	s.shows("offline")
	f.down = nil
	s.press("esc", "tab", "tab", "r")
	s.shows("Why did it fail?")
	s.press("enter")
	if len(f.replies) != 1 || f.replies[0].Body != "Why did it fail?" || f.replies[0].Mode == nil || *f.replies[0].Mode != fleet.HandoffAsk {
		t.Fatalf("replies=%+v", f.replies)
	}

	f.down = context.DeadlineExceeded
	s.press("r", "again", "enter")
	s.shows("may have received this")
}

func TestResolveRejectsThreadChangedWhileTyping(t *testing.T) {
	f := &memoryFleet{threads: []fleet.ThreadSummary{thread("t1", "Fix uploads", time.Hour)}}
	s := open(t, f, 120)
	s.press("d", "Duplicate")
	f.threads[0].Revision = 2
	s.refresh()
	s.press("enter")
	if len(f.threads) != 1 {
		t.Fatal("dismissed a revision the operator had not read")
	}
	s.shows("thread changed")
	s.press("esc", "v", "Checked production", "enter")
	if len(f.threads) != 0 {
		t.Fatalf("thread still open:\n%s", s.text())
	}
	s.shows("No questions or open threads")
}

func TestOpenDraftNeverMovesToAnotherItem(t *testing.T) {
	a, b := thread("a", "Fix uploads", time.Hour), thread("b", "Trim logs", 2*time.Hour)
	for _, kind := range []string{"r", "v", "d"} {
		f := &memoryFleet{threads: []fleet.ThreadSummary{a, b}}
		s := open(t, f, 120)
		s.press("r", "first", "enter", kind, "meant for uploads")
		f.threads = []fleet.ThreadSummary{b}
		s.refresh()
		s.press("enter")
		s.shows("nothing was sent")
		s.shows("meant for uploads")
		if len(f.replies) != 1 || len(f.repliedTo["/api/threads/a/replies"]) != 1 || len(f.threads) != 1 {
			t.Fatalf("%s: draft reached another thread: %v, threads=%v", kind, f.repliedTo, f.threads)
		}
	}
}

func TestLateResponsesCannotUndoNewerOnes(t *testing.T) {
	f := &memoryFleet{questions: []api.QuestionDTO{
		question("a", "Deploy docs?", time.Hour, "Allow", "Deny"), question("b", "Drop table?", time.Minute, "Allow", "Deny"),
	}}
	s := open(t, f, 120)
	early := s.m.refresh()() // read before the answer, delivered after it
	s.press("1", "enter")
	_, again := s.m.Update(early)
	if text := s.text(); strings.Contains(text, "Deploy docs?") {
		t.Fatalf("answered question came back:\n%s", text)
	}
	s.run(again)
	s.press("2", "enter")
	if f.answers["a"] != "Allow" || f.answers["b"] != "Deny" {
		t.Fatalf("answers=%v", f.answers)
	}

	th := thread("t", "Fix uploads", time.Hour)
	post := func(body string) fleet.ThreadPost {
		return fleet.ThreadPost{ThreadID: "t", AuthorKind: fleet.AuthorAgent, AuthorID: "gs", Body: body, CreatedAt: th.CreatedAt}
	}
	f = &memoryFleet{threads: []fleet.ThreadSummary{th}, posts: map[fleet.ThreadID][]fleet.ThreadPost{"t": {post("Working on it")}}}
	s = open(t, f, 120)
	slow := s.m.loadDetail()()
	f.posts["t"] = append(f.posts["t"], post("Fixed and deployed"))
	s.refresh()
	s.m.Update(slow)
	s.shows("Fixed and deployed")
}

func TestChosenOptionIsVisibleBeforeSending(t *testing.T) {
	f := &memoryFleet{questions: []api.QuestionDTO{
		question("q", strings.Repeat("Long background paragraph. ", 200), time.Hour, "Keep the table", "Drop the table now"),
	}}
	s := open(t, f, 80)
	s.press("2")
	s.shows("2  Drop the table now")
}

func TestAgentTextCannotRestyleOrHide(t *testing.T) {
	body := "Bash: echo \"ok\x1b]\"; rm -rf ~/src # \x07\"\x1b[2J\u202egnp.exe\rsafe\u009b31m?\n 1  Harmless"
	f := &memoryFleet{questions: []api.QuestionDTO{question("q", body, time.Minute, "Allow\x1b[8m rm -rf")}}
	s := open(t, f, 120)
	raw := s.m.View().Content
	for _, bad := range []string{"\x1b[2J", "\x1b]", "\x07", "\u202e", "\r", "\u009b", "\x1b[8m"} {
		if strings.Contains(raw, bad) {
			t.Errorf("screen contains %q", bad)
		}
	}
	s.shows("ok␛]\"; rm -rf ~/src # ␇")
	s.shows("<U+202E>gnp.exe")
	s.shows("Allow␛[8m rm -rf")
	s.shows("│  1  Harmless") // the rail tells it apart from a real answer
}

func TestTwoDigitOptions(t *testing.T) {
	var options []string
	for i := range 12 {
		options = append(options, "Choice "+strconv.Itoa(i+1))
	}
	f := &memoryFleet{questions: []api.QuestionDTO{question("a", "Pick", time.Hour, options...), question("b", "Pick", time.Minute, options...)}}
	s := open(t, f, 120)
	s.press("12", "enter", "13", "enter")
	s.shows("Answer fleet") // with nothing chosen, Enter opens a written answer
	if f.answers["a"] != "Choice 12" || len(f.answers) != 1 {
		t.Fatalf("answers=%v", f.answers)
	}
	s.press("esc", "3", "enter")
	if f.answers["b"] != "Choice 3" {
		t.Fatalf("answers=%v", f.answers)
	}

	f = &memoryFleet{questions: []api.QuestionDTO{question("c", "Pick", time.Hour, options[:9]...)}}
	s = open(t, f, 120)
	s.press("10")
	s.shows("Nothing is chosen")
	s.press("enter")
	if len(f.answers) != 0 {
		t.Fatalf("typing 10 of 9 sent %v", f.answers)
	}
}

func run(id, agent, routine string, start, length time.Duration, status fleet.SessionStatus) api.SessionSummaryDTO {
	at := fleet.NewTimestamp(testNow.Add(-start))
	s := api.SessionSummaryDTO{
		ID: fleet.SessionID(id), AgentID: fleet.AgentID(agent), Trigger: fleet.TriggerManual,
		Harness: fleet.HarnessScript, Status: status, CreatedAt: at, StartedAt: &at,
	}
	if routine != "" {
		r := fleet.RoutineID(routine)
		s.RoutineID = &r
	}
	if status.IsTerminal() {
		end := fleet.NewTimestamp(testNow.Add(length - start))
		s.FinishedAt = &end
	}
	return s
}

func TestLookingBackShowsWorkAndCannotAnswer(t *testing.T) {
	summary := "**Done early:** Trimmed 4 logs"
	early := run("s1", "gs", "trim-logs", 3*time.Hour, time.Hour, fleet.StatusCompleted)
	early.Summary = &summary
	f := &memoryFleet{
		questions: []api.QuestionDTO{question("q", "Deploy docs?", time.Hour, "Allow", "Deny")},
		sessions: []api.SessionSummaryDTO{
			run("s3", "gs", "", 10*time.Minute, 5*time.Minute, fleet.StatusFailed),
			run("s2", "web", "nightly-build", 210*time.Minute, time.Hour, fleet.StatusCompleted), early,
		},
	}
	gs := fleet.AgentID("gs")
	f.questions[0].AgentID = &gs
	s := open(t, f, 120)
	s.shows("waiting 1h")
	s.press("1", "left", "enter", "1", "enter")
	s.shows("failed · ")
	s.press("left")
	s.shows("│ Done early: Trimmed 4 logs")
	s.shows("nightly-build") // the other agent, at the same moment
	s.press("1", "enter", "r", "a")
	if len(f.answers) != 0 || s.m.compose != composeNone {
		t.Fatalf("answered a question that was off screen: %v", f.answers)
	}
	s.press("left")
	s.shows("No earlier runs for gs.")
	s.shows("Trimmed 4 logs")
	s.press("right")
	s.shows("at " + testNow.Add(-10*time.Minute).Local().Format(minuteLayout))
	s.press("right") // past the latest run, back to now
	s.press("2", "enter")
	if f.answers["q"] != "Deny" {
		t.Fatalf("answers=%v", f.answers)
	}
}

func TestListSearchOpensTheHighlightedItem(t *testing.T) {
	a, b, c := thread("a", "Fix uploads", time.Hour), thread("b", "Trim logs", 2*time.Hour), thread("c", "Upload limits", 3*time.Hour)
	c.AgentID = "web"
	f := &memoryFleet{threads: []fleet.ThreadSummary{a, b, c}}
	s := open(t, f, 120)
	s.press("/", "web upload")
	if text := s.text(); strings.Contains(text, "Trim logs") || !strings.Contains(text, "1 of 3") {
		t.Fatalf("filter did not apply:\n%s", text)
	}
	s.press("enter", "r", "hi", "enter")
	if len(f.repliedTo["/api/threads/c/replies"]) != 1 {
		t.Fatalf("replied=%v", f.repliedTo)
	}
	s.press("/", "trim")
	f.threads = []fleet.ThreadSummary{a, c}
	s.refresh()
	s.press("enter") // the highlighted thread has gone
	s.shows("0 of 2")
}

func TestScoreMarksWhereWorkStopped(t *testing.T) {
	gs := fleet.AgentID("gs")
	parked := run("s1", "gs", "", 3*time.Hour, 0, fleet.StatusParked)
	q := question("q", "Deploy docs?", time.Hour, "Allow", "Deny")
	q.AgentID, q.SessionID = &gs, &parked.ID
	f := &memoryFleet{questions: []api.QuestionDTO{q}, sessions: []api.SessionSummaryDTO{
		run("s3", "ops", "", 30*time.Minute, 0, fleet.StatusRunning),
		run("s2", "web", "", 4*time.Hour, 2*time.Hour, fleet.StatusFailed), parked,
	}}
	s := open(t, f, 122)
	track := func(agent string) string {
		for line := range strings.SplitSeq(s.text(), "\n") {
			if strings.HasPrefix(strings.TrimLeft(line, "▌ "), agent+" ") {
				return line
			}
		}
		t.Fatalf("no track for %s:\n%s", agent, s.text())
		return ""
	}
	// 96 cells cover 6 hours, so an hour is 16.
	for agent, want := range map[string]string{
		"gs":  strings.Repeat("─", 48) + strings.Repeat("█", 32) + "◆" + strings.Repeat("╌", 15) + "│",
		"web": strings.Repeat("─", 32) + strings.Repeat("█", 32) + "■" + strings.Repeat("─", 31) + "│",
		"ops": strings.Repeat("─", 88) + strings.Repeat("▓", 8) + "│",
	} {
		if got := track(agent); !strings.Contains(got, want) {
			t.Errorf("%s track:\n got %s\nwant %s", agent, got, want)
		}
	}
	s.shows("asked " + testNow.Add(-time.Hour).Local().Format(minuteLayout))
	s.shows("failed " + testNow.Add(-2*time.Hour).Local().Format(minuteLayout))
}

func TestAcceptingOpsDismissalTakesTwoKeys(t *testing.T) {
	suggest := func(id int64) fleet.ThreadSummary {
		th := thread("t", "Stale prices", time.Hour)
		th.Review = &fleet.OpsDecision{ID: id, OpsReview: fleet.OpsReview{Action: "recommend-dismiss", Reason: "Prices match again"}}
		th.LastFailed = true
		return th
	}
	f := &memoryFleet{threads: []fleet.ThreadSummary{suggest(7)}, posts: map[fleet.ThreadID][]fleet.ThreadPost{"t": {
		{ThreadID: "t", AuthorKind: fleet.AuthorAgent, AuthorID: "gs", Body: strings.Repeat("Long update. ", 200), CreatedAt: fleet.NewTimestamp(testNow)},
	}}}
	s := open(t, f, 120)
	s.shows("Prices match again")
	s.shows("Ops suggests dismissing, last run failed")
	s.press("a")
	f.threads = []fleet.ThreadSummary{suggest(8)}
	s.refresh()
	s.press("enter")
	if len(f.accepted) != 0 {
		t.Fatalf("accepted a suggestion that replaced the one on screen: %v", f.accepted)
	}
	gone := suggest(8)
	gone.Review = nil
	s.press("a")
	f.threads = []fleet.ThreadSummary{gone}
	s.refresh()
	s.press("enter")
	s.shows("nothing was sent")
	f.threads = []fleet.ThreadSummary{suggest(8)}
	s.refresh()
	s.press("r", "never mind", "esc", "a", "enter")
	if len(f.accepted) != 1 || f.accepted[0] != "/api/ops/8/accept" || len(f.threads) != 0 {
		t.Fatalf("accepted=%v", f.accepted)
	}
	if _, cmd := s.m.Update(tea.KeyPressMsg{Code: 'q', Text: "q"}); cmd == nil {
		t.Fatal("a draft for the dismissed thread still blocks quitting")
	}
}

func TestArmedDismissalIsVisibleUnderALongReason(t *testing.T) {
	th := thread("t", "Stale prices", time.Hour)
	th.Review = &fleet.OpsDecision{ID: 7, OpsReview: fleet.OpsReview{Action: "recommend-dismiss", Reason: strings.Repeat("Long reason. ", 300)}}
	s := open(t, &memoryFleet{threads: []fleet.ThreadSummary{th}}, 80)
	if strings.Contains(s.text(), "Accept and dismiss") {
		t.Fatal("the reason is too short to push the row off screen")
	}
	s.press("a")
	s.shows("Accept and dismiss this thread")
	s.shows("Enter dismiss this thread")
}

func TestAcceptingASuggestionToVerifySaysSo(t *testing.T) {
	th := thread("t", "Upload fix", time.Hour)
	th.Review = &fleet.OpsDecision{ID: 7, OpsReview: fleet.OpsReview{Action: "recommend-verify", Reason: "Healthy after the deploy"}}
	f := &memoryFleet{threads: []fleet.ThreadSummary{th}}
	s := open(t, f, 120)
	s.shows("Ops suggests verifying")
	s.press("a")
	s.shows("Enter verify this thread")
	s.press("enter")
	s.shows("Thread verified.")
	if len(f.accepted) != 1 {
		t.Fatalf("accepted=%v", f.accepted)
	}
}

func TestReplyModeOnlyForRepositoryAgents(t *testing.T) {
	th := thread("t", "Hello", time.Hour)
	th.AgentID = "ops"
	f := &memoryFleet{threads: []fleet.ThreadSummary{th}}
	s := open(t, f, 120)
	s.press("r", "tab", "hi", "enter")
	if len(f.replies) != 1 || f.replies[0].Mode != nil {
		t.Fatalf("replies=%+v", f.replies)
	}
}

func TestQuitWarnsAboutDrafts(t *testing.T) {
	f := &memoryFleet{threads: []fleet.ThreadSummary{thread("t", "Hello", time.Hour)}}
	s := open(t, f, 120)
	s.press("r", "half a thought")
	if _, cmd := s.m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}); cmd != nil {
		t.Fatal("Ctrl+C discarded open text without warning")
	}
	s.press("esc")
	q := tea.KeyPressMsg{Code: 'q', Text: "q"}
	if _, cmd := s.m.Update(q); cmd != nil {
		t.Fatal("q discarded a draft without warning")
	}
	s.shows("again to quit")
	if _, cmd := s.m.Update(q); cmd == nil {
		t.Fatal("second q did not quit")
	}
}

func TestQuietScreenStillReportsMonitorsAndOutages(t *testing.T) {
	f := &memoryFleet{work: []fleet.WorkItem{{Agent: "gs", Session: "s1", Updated: fleet.NewTimestamp(testNow), Attention: true, Report: fleet.Report{Kind: fleet.ReportCoverage}}}}
	s := open(t, f, 120)
	s.shows("Monitors still need attention")
	s.shows("1 monitor alert")

	s = open(t, &memoryFleet{health: api.HealthResponse{TrippedCircuits: 1}}, 120)
	s.shows("1 schedule stopped after failures")
	s.shows("1 Fleet problem")

	s = open(t, &memoryFleet{down: errors.New("daemon stopped")}, 60)
	s.shows("Can't reach Fleet. daemon stopped")
	s.shows("offline")
}

func TestLayoutFitsNarrowAndWideTerminals(t *testing.T) {
	esc := thread("t1", "Escalated 日本語 "+strings.Repeat("long title ", 20), time.Hour)
	esc.Review = &fleet.OpsDecision{OpsReview: fleet.OpsReview{Action: "escalate", Reason: "Needs a call", Evidence: "p95 up"}}
	failed, working := thread("t2", "Broken", 3*time.Hour), thread("t3", "Busy", 4*time.Hour)
	failed.LastFailed, working.Working = true, true
	f := &memoryFleet{
		questions: []api.QuestionDTO{question("q", strings.Repeat("Which path? ", 60), time.Hour, "Keep", "Replace")},
		threads:   []fleet.ThreadSummary{working, failed, esc},
		posts:     map[fleet.ThreadID][]fleet.ThreadPost{},
	}
	for i := range 80 {
		f.posts["t1"] = append(f.posts["t1"], fleet.ThreadPost{ID: int64(i), ThreadID: "t1", AuthorKind: fleet.AuthorOperator, Body: strings.Repeat("word ", 40), CreatedAt: esc.CreatedAt})
	}
	for i := range 9 {
		f.sessions = append(f.sessions, run("s"+strconv.Itoa(i), []string{"gs", "web", "ops"}[i%3], "docs", time.Duration(i*5)*time.Hour, time.Minute, fleet.StatusFailed))
	}
	for _, size := range [][2]int{{20, 30}, {50, 18}, {60, 30}, {80, 24}, {99, 30}, {100, 30}, {100, 10}, {200, 60}} {
		width, height := size[0], size[1]
		s := open(t, f, width)
		s.send(tea.WindowSizeMsg{Width: width, Height: height})
		for _, keys := range [][]string{{"tab"}, {"enter"}, {"esc"}, {"up"}, {"left"}, {"left"}, {"z"}, {"esc"}, {"/"}, {"x"}, {"esc"}, {"1"}} {
			s.press(keys...)
			lines := strings.Split(s.m.View().Content, "\n")
			if len(lines) != height {
				t.Fatalf("width %d after %v: %d lines, want %d\n%s", width, keys, len(lines), height, s.text())
			}
			for _, line := range lines {
				if got := ansi.StringWidth(line); got > width {
					t.Fatalf("width %d after %v: line is %d cells: %q", width, keys, got, ansi.Strip(line))
				}
			}
		}
	}
	s := open(t, f, 120)
	s.press("/")
	text := s.text()
	s.press("esc")
	for _, pair := range [][2]string{{"Which path", "Escalated"}, {"Escalated", "Broken"}, {"Broken", "Busy"}} {
		if strings.Index(text, pair[0]) > strings.Index(text, pair[1]) {
			t.Errorf("%q should come before %q:\n%s", pair[0], pair[1], text)
		}
	}
	s.press("tab", strings.Repeat("b", 90))
	s.shows("30 earlier messages not shown")
}
