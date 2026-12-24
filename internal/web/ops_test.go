package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mbriggs/fleet/internal/daemon"
	"github.com/mbriggs/fleet/internal/fleet"
)

func TestAgentOpsActionReceiptsAndReviewRestrictions(t *testing.T) {
	d := bootTestDaemon(t)
	mux := agentAPIMux(d)
	h := fleet.HarnessScript
	op := fleet.OperatorCaller()
	if _, err := d.CreateAgent(op, daemon.CreateAgentInput{Name: "ops", Template: fleet.TemplateOps, Harness: &h}); err != nil {
		t.Fatal(err)
	}
	session, err := d.TriggerAgent(t.Context(), op, "ops", fleet.TriggerManual, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.WaitForSession(t.Context(), session.ID); err != nil {
		t.Fatal(err)
	}
	auth := fleet.SessionAuth{SessionID: session.ID, AgentID: "ops", Capabilities: []fleet.AgentCapability{fleet.CapDispatchAgents, fleet.CapManageSchedules}}
	send := func(url, body, why string, want int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, url, strings.NewReader(body))
		r.Header.Set("X-Fleet-Reason", why)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r.WithContext(withCaller(t.Context(), fleet.AgentCaller(auth))))
		if w.Code != want {
			t.Fatalf("%s: %d %s", url, w.Code, w.Body.String())
		}
	}
	send("/api/agents/missing/pause", "{}", "", 422)
	send("/api/agents/missing/pause", "{}", "Repeated failures", 404)
	send("/api/memory/append", `{"target":{"target":"agent_self"},"note":"verify schema"}`, "Operator asked", 200)
	auth.ReviewOnly = true
	send("/api/threads", "{}", "skip cap", 403)
	send("/api/agents/missing/run", "{}", "skip cap", 403)
	send("/api/report", `{"kind":"work","state":"dismissed"}`, "skip cap", 403)
	send("/api/threads/t/review", `{"action":"watching"}`, "", 422)
	send("/api/notify", `{"body":"production down"}`, "", 200)
	items, err := d.OpsHistory(t.Context(), fleet.OperatorCaller(), fleet.OpsFilter{})
	if err != nil || len(items) != 3 {
		t.Fatal(items, err)
	}
	if items[0].Reason != "production down" || items[1].Reason != "Operator asked" || items[2].Session != auth.SessionID || items[2].Agent != "missing" || !strings.Contains(items[2].Result, "404") {
		t.Fatal(items)
	}
}

// The path an Ops run takes with fleet summary write, and what the operator's app reads back.
func TestOpsWritesSummaryAndOperatorReadsIt(t *testing.T) {
	d := bootTestDaemon(t)
	auth := fleet.SessionAuth{SessionID: fleet.NewSessionID(), AgentID: "ops", Capabilities: []fleet.AgentCapability{fleet.CapDispatchAgents}}
	call := func(h http.Handler, caller fleet.Caller, method, url, body string, want int) string {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, url, strings.NewReader(body)).WithContext(withCaller(t.Context(), caller)))
		if w.Code != want {
			t.Fatalf("%s %s: %d %s", method, url, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	agent, operator := agentAPIMux(d), operatorAPIMux(d)
	if got := call(operator, fleet.OperatorCaller(), "GET", "/api/summary", "", 200); strings.TrimSpace(got) != "null" {
		t.Fatalf("got %s before one was written", got)
	}
	call(agent, fleet.AgentCaller(auth), "POST", "/api/summary", `{"body":"Two fixes shipped."}`, 200)
	s, err := d.LatestSummary(t.Context(), fleet.OperatorCaller())
	if err != nil || s == nil {
		t.Fatal(s, err)
	}
	call(agent, fleet.AgentCaller(auth), "POST", "/api/summary/"+s.Day+"/seen", "{}", 404)
	call(operator, fleet.OperatorCaller(), "POST", "/api/summary/"+s.Day+"/seen", "{}", 200)
	got := call(operator, fleet.OperatorCaller(), "GET", "/api/summary", "", 200)
	if !strings.Contains(got, "Two fixes shipped.") || strings.Contains(got, `"seen_at":null`) {
		t.Fatalf("got %s, want it read", got)
	}
	auth.ReviewOnly = true
	call(agent, fleet.AgentCaller(auth), "POST", "/api/summary", `{"body":"From a review"}`, 403)
}

func TestOpsRequestTargetsAndRationale(t *testing.T) {
	for _, tc := range []struct{ pattern, body, reason, target string }{
		{"POST /api/report", `{"kind":"outcome","state":"partial","detail":"Missing coverage"}`, "Missing coverage", "partial"},
		{"POST /api/metrics", `{"name":"latency"}`, "", "latency"},
		{"POST /api/artifacts", `{"label":"diff"}`, "", "diff"},
		{"POST /api/schedules", `{"agent_id":"app","routine_id":"health","run_at":"tomorrow"}`, "", "app tomorrow health"},
		{"POST /api/agents/{name}/routines", `{"name":"triage"}`, "", "app:triage"},
		{"POST /api/threads", `{"mode":"ask","body":"private prompt"}`, "", "ask"},
	} {
		r := httptest.NewRequest("POST", "/api/test", strings.NewReader(tc.body))
		r.SetPathValue("name", "app")
		a, err := opsRequest(r, tc.pattern, fleet.SessionAuth{})
		if err != nil || a.Reason != tc.reason || !strings.Contains(a.Target, tc.target) || strings.Contains(a.Target, "private prompt") {
			t.Fatal(tc, a, err)
		}
	}
}

func TestAgentPageLeavesOutOldSkips(t *testing.T) {
	d := bootTestDaemon(t)
	h, op := fleet.HarnessScript, fleet.OperatorCaller()
	if _, err := d.CreateAgent(op, daemon.CreateAgentInput{Name: "ops", Template: fleet.TemplateOps, Harness: &h}); err != nil {
		t.Fatal(err)
	}
	mux := operatorAPIMux(d)
	for url, want := range map[string]int{
		"/api/agents/ops": 200, "/api/agents/ops?skips_since=2026-12-22T00:00:00Z": 200, "/api/agents/ops?skips_since=yesterday": 422,
		"/api/agents/nobody": 404, "/api/agents/No%20Such": 422, "/api/sessions?skips_since=2026-12-22T00:00:00Z": 200, "/api/sessions?skips_since=yesterday": 422,
		"/api/spend": 200, "/api/spend?days=7": 200, "/api/spend?days=week": 422, "/api/spend?days=367": 422,
	} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, url, nil).WithContext(withCaller(t.Context(), op)))
		if w.Code != want {
			t.Errorf("%s: %d %s, want %d", url, w.Code, w.Body.String(), want)
		}
	}
}

func TestOnlyYouChooseWhatOpsMayClose(t *testing.T) {
	d := bootTestDaemon(t)
	agent := fleet.AgentCaller(fleet.SessionAuth{SessionID: fleet.NewSessionID(), AgentID: "ops", ReviewOnly: true, Capabilities: []fleet.AgentCapability{fleet.CapDispatchAgents, fleet.CapManageSchedules}})
	call := func(h http.Handler, caller fleet.Caller, method, url, body string) int {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, url, strings.NewReader(body)).WithContext(withCaller(t.Context(), caller)))
		return w.Code
	}
	for _, c := range []struct{ method, url, body string }{
		{"PUT", "/api/ops/policy", `{"level":"dismiss","revision":1}`},
		{"PUT", "/api/ops/human-only", `{"agent":"ops","on":false}`},
		{"GET", "/api/ops/policy", ""},
		{"POST", "/api/ops/1/correct", `{"reason":"x"}`},
	} {
		// The agent socket has no such route, and the dashboard's refuses an agent.
		if got := call(agentAPIMux(d), agent, c.method, c.url, c.body); got != 404 && got != 405 {
			t.Errorf("agent socket: %s %s gave %d", c.method, c.url, got)
		}
		if got := call(operatorAPIMux(d), agent, c.method, c.url, c.body); got != 403 {
			t.Errorf("dashboard: %s %s gave %d", c.method, c.url, got)
		}
	}
	you := fleet.OperatorCaller()
	for _, c := range []struct {
		body string
		want int
	}{{`{"level":"everything","revision":1}`, 422}, {`{"level":"dismiss","revision":7}`, 409}, {`{"level":"dismiss","revision":1}`, 200}} {
		if got := call(operatorAPIMux(d), you, "PUT", "/api/ops/policy", c.body); got != c.want {
			t.Errorf("%s gave %d, want %d", c.body, got, c.want)
		}
	}
	if p, err := d.OpsPolicy(t.Context(), you); err != nil || p.Level != fleet.OpsLevelDismiss {
		t.Fatal(p, err)
	}
}
