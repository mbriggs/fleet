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
	case "/api/work":
		val = f.work
	case "/api/health":
		if f.health.Telegram.State == "" {
			f.health.Telegram = fleet.TelegramHealthDisabled()
		}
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
	special := map[string]rune{"enter": tea.KeyEnter, "esc": tea.KeyEscape, "tab": tea.KeyTab, "down": tea.KeyDown, "up": tea.KeyUp}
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

func TestNarrowTerminalReturnsToListAfterAnswer(t *testing.T) {
	f := &memoryFleet{
		questions: []api.QuestionDTO{question("q", "Deploy docs?", time.Hour, "Allow", "Deny")},
		threads:   []fleet.ThreadSummary{thread("t1", "Fix uploads", time.Hour), thread("t2", "Trim logs", 2*time.Hour)},
	}
	s := open(t, f, 80)
	s.press("enter", "1", "enter")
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
	s.press("down", "1", "enter")
	if f.answers["b"] != "Allow" {
		t.Fatalf("answers=%v", f.answers)
	}

	f.questions = []api.QuestionDTO{first}
	s.refresh()
	s.press("down", "r", "long draft")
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
	s.press("esc", "down", "up", "r")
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
	s.press("enter", "2")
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

func TestNarrowListOnlyOpensItems(t *testing.T) {
	f := &memoryFleet{questions: []api.QuestionDTO{question("q", "Drop it?", time.Hour, "Drop", "Keep")}}
	s := open(t, f, 80)
	s.press("1", "enter")
	if len(f.answers) != 0 {
		t.Fatalf("answered a question that was never opened: %v", f.answers)
	}
	s.press("1", "enter")
	if f.answers["q"] != "Drop" {
		t.Fatalf("answers=%v", f.answers)
	}
}

func TestAcceptingOpsDismissalTakesTwoKeys(t *testing.T) {
	suggest := func(id int64) fleet.ThreadSummary {
		th := thread("t", "Stale prices", time.Hour)
		th.Review = &fleet.OpsDecision{ID: id, OpsReview: fleet.OpsReview{Action: "recommend-dismiss", Reason: "Fixed"}}
		return th
	}
	f := &memoryFleet{threads: []fleet.ThreadSummary{suggest(7)}}
	s := open(t, f, 120)
	s.press("a")
	f.threads = []fleet.ThreadSummary{suggest(8)}
	s.refresh()
	s.press("enter")
	if len(f.accepted) != 0 {
		t.Fatalf("accepted a suggestion that replaced the one on screen: %v", f.accepted)
	}
	s.press("r", "never mind", "esc", "a", "enter")
	if len(f.accepted) != 1 || f.accepted[0] != "/api/ops/8/accept" || len(f.threads) != 0 {
		t.Fatalf("accepted=%v", f.accepted)
	}
	if _, cmd := s.m.Update(tea.KeyPressMsg{Code: 'q', Text: "q"}); cmd == nil {
		t.Fatal("a draft for the dismissed thread still blocks quitting")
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

	s = open(t, &memoryFleet{health: api.HealthResponse{Telegram: fleet.TelegramHealthState{State: fleet.TelegramDegraded}}}, 120)
	s.shows("Telegram is failing")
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
	for _, width := range []int{20, 60, 99, 100, 200} {
		s := open(t, f, width)
		for _, keys := range [][]string{{"down"}, {"enter"}, {"esc"}, {"esc"}, {"up"}, {"1"}} {
			s.press(keys...)
			lines := strings.Split(s.m.View().Content, "\n")
			if len(lines) != 30 {
				t.Fatalf("width %d after %v: %d lines, want 30\n%s", width, keys, len(lines), s.text())
			}
			for _, line := range lines {
				if got := ansi.StringWidth(line); got > width {
					t.Fatalf("width %d after %v: line is %d cells: %q", width, keys, got, ansi.Strip(line))
				}
			}
		}
	}
	s := open(t, f, 120)
	text := s.text()
	for _, pair := range [][2]string{{"Which path", "Escalated"}, {"Escalated", "Broken"}, {"Broken", "Busy"}} {
		if strings.Index(text, pair[0]) > strings.Index(text, pair[1]) {
			t.Errorf("%q should come before %q:\n%s", pair[0], pair[1], text)
		}
	}
	s.press("down", strings.Repeat("b", 40))
	s.shows("30 earlier messages not shown")
}
