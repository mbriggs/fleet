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
