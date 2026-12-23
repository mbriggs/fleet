package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mbriggs/fleet/internal/api"
	"github.com/mbriggs/fleet/internal/daemon"
	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/ipc"
	"github.com/mbriggs/fleet/internal/store"
)

type liveTestHarness struct {
	paths        fleet.Paths
	daemon       *daemon.Daemon
	webToken     string
	cookieSecret string
	baseURL      string
	adminClient  *ipc.Client
	shutdown     func()
}

func startLiveTestHarness(t *testing.T) *liveTestHarness {
	t.Helper()
	// Short /tmp path keeps macOS sun_path well under 104 bytes.
	root, err := os.MkdirTemp("/tmp", "fle2e-*") //nolint:usetesting // short /tmp path required for macOS 104-byte Unix socket sun_path limit
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })

	paths := fleet.PathsFromRoot(root, 0)
	resolved, cfg, err := loadDaemonConfig(paths)
	if err != nil {
		t.Fatalf("loadDaemonConfig: %v", err)
	}
	d, err := daemon.Boot(context.Background(), resolved, cfg, nil)
	if err != nil {
		t.Fatalf("daemon.Boot: %v", err)
	}
	webTok, cookieSec, err := loadDaemonTokens(resolved)
	if err != nil {
		d.Shutdown()
		t.Fatalf("loadDaemonTokens: %v", err)
	}
	listeners, err := bindAllListeners(resolved, cfg.BindHost, 0)
	if err != nil {
		d.Shutdown()
		t.Fatalf("bindAllListeners: %v", err)
	}
	wg := spawnSubsystems(resolved, cfg, webTok, cookieSec, d, listeners, nil)
	shutdown := func() {
		d.Shutdown()
		wg.Wait()
	}
	t.Cleanup(shutdown)

	return &liveTestHarness{
		paths:        resolved,
		daemon:       d,
		webToken:     webTok,
		cookieSecret: cookieSec,
		baseURL:      "http://" + listeners.web.Addr().String(),
		adminClient:  ipc.ForAdmin(resolved),
		shutdown:     shutdown,
	}
}

func TestE2ECLIRoundTripNegativeRateMemoryFlagsAndNonceExchange(t *testing.T) {
	h := startLiveTestHarness(t)
	ctx := context.Background()

	runCLI := func(args ...string) {
		t.Helper()
		code, err := executeArgs(args, h.paths)
		if err != nil || code != 0 {
			t.Fatalf("fleet %v failed: code=%d err=%v", args, code, err)
		}
	}

	// Single-instance daemon.lock must refuse a second concurrent Boot.
	if _, err := daemon.Boot(ctx, h.paths, fleet.DefaultConfig(), nil); err == nil {
		t.Fatal("expected second daemon.Boot to fail on exclusive daemon.lock")
	}

	runCLI("status", "--json")
	runCLI("agent", "init", "alpha", "--template", "workspace", "--harness", "script", "--description", "Alpha agent")
	runCLI("agent", "list")
	runCLI("agent", "show", "alpha")
	runCLI("routine", "init", "alpha:check", "--description", "Check", "--instructions", "echo FLEET_SUMMARY=routine-ok\n")
	runCLI("routine", "list", "--all")
	runCLI("routine", "show", "alpha:check")

	// Update alpha agent script and run it with --wait.
	alphaID, _ := fleet.ParseAgentID("alpha")
	alphaMD := "---\nname: alpha\ndescription: Alpha agent\nharness: script\nworkspace: readonly\ndelivery: report\n---\necho 'FLEET_SESSION_ID=s-alpha'\necho 'hello stdout'\necho 'FLEET_SUMMARY=alpha-done'\n"
	if _, err := h.daemon.UpdateAgentSource(fleet.OperatorCaller(), alphaID, alphaMD, nil); err != nil {
		t.Fatalf("UpdateAgentSource: %v", err)
	}

	runCLI("run", "alpha", "--wait")
	runCLI("run", "alpha:check", "--wait")
	runCLI("sessions", "--agent", "alpha", "--limit", "5")

	var sessions []api.SessionSummaryDTO
	if err := h.adminClient.Get(ctx, "/api/sessions?agent=alpha&limit=5", &sessions); err != nil || len(sessions) < 2 {
		t.Fatalf("expected >=2 alpha sessions, got %d err=%v", len(sessions), err)
	}
	sid := sessions[0].ID.String()
	runCLI("logs", sid)
	runCLI("logs", sid, "--raw")
	// Negative rating -1 with trailing --note must parse cleanly!
	runCLI("rate", sid, "-1", "--note", "testing negative rating")

	var detail api.SessionDetailResponse
	if err := h.adminClient.Get(ctx, "/api/sessions/"+sid, &detail); err != nil {
		t.Fatalf("get session detail: %v", err)
	}
	if detail.Session.Rating == nil || *detail.Session.Rating != -1 {
		t.Fatalf("expected rating -1, got %v", detail.Session.Rating)
	}

	// Memory optional-value flag permutations + FTS search.
	runCLI("memory", "append", "alpha memory line", "--agent", "alpha")
	runCLI("memory", "append", "--agent", "alpha", "second line")
	runCLI("memory", "append", "--daily", "2026-12-08", "daily note")
	runCLI("memory", "show", "--agent", "alpha")
	runCLI("memory", "list")
	runCLI("memory", "search", "alpha")

	// Metrics, notifications, one-shot schedules.
	runCLI("metric", "record", "latency_ms", "42.5", "--unit", "ms", "--agent", "alpha")
	runCLI("metric", "list", "--agent", "alpha")
	runCLI("notify", "hello from cli", "--agent", "alpha")
	runCLI("notifications", "--agent", "alpha", "--limit", "5")
	runCLI("schedule", "add", "alpha:check", "--at", "+2h")
	runCLI("schedule", "list")
	var scheds []fleet.OneShotSchedule
	if err := h.adminClient.Get(ctx, "/api/schedules?pending=true", &scheds); err != nil || len(scheds) != 1 {
		t.Fatalf("expected 1 pending schedule, got %d err=%v", len(scheds), err)
	}
	runCLI("schedule", "cancel", scheds[0].ID.String())

	// Single-use /api/auth/nonce exchange succeeds once and rejects replay.
	var nonceResp api.AuthNonceResponse
	if err := h.adminClient.PostEmpty(ctx, "/api/auth/nonce", &nonceResp); err != nil || nonceResp.Nonce == "" {
		t.Fatalf("issue nonce failed: %v", err)
	}
	noFollow := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       5 * time.Second,
	}
	r1, err := noFollow.Get(h.baseURL + "/auth?nonce=" + nonceResp.Nonce)
	if err != nil {
		t.Fatalf("GET /auth?nonce=1st: %v", err)
	}
	_ = r1.Body.Close()
	if r1.StatusCode != http.StatusSeeOther {
		t.Fatalf("expected 303 on first nonce exchange, got %d", r1.StatusCode)
	}
	r2, err := noFollow.Get(h.baseURL + "/auth?nonce=" + nonceResp.Nonce)
	if err != nil {
		t.Fatalf("GET /auth?nonce=replay: %v", err)
	}
	_ = r2.Body.Close()
	if r2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on replayed nonce, got %d", r2.StatusCode)
	}

	runCLI("routine", "delete", "alpha:check")
	runCLI("agent", "delete", "alpha")
}

func TestE2EAgentSocketIsolationPGIDExclusionAndGuardrails(t *testing.T) {
	h := startLiveTestHarness(t)
	ctx := context.Background()

	// Create two separate non-ops agents: victim and snooper.
	scriptH := fleet.HarnessScript
	victimID, _ := fleet.ParseAgentID("victim")
	snooperID, _ := fleet.ParseAgentID("snooper")
	if _, err := h.daemon.CreateAgent(fleet.OperatorCaller(), daemon.CreateAgentInput{
		Name: victimID, Template: fleet.TemplateWorkspace, Harness: &scriptH,
	}); err != nil {
		t.Fatalf("create victim: %v", err)
	}
	if _, err := h.daemon.CreateAgent(fleet.OperatorCaller(), daemon.CreateAgentInput{
		Name: snooperID, Template: fleet.TemplateWorkspace, Harness: &scriptH,
	}); err != nil {
		t.Fatalf("create snooper: %v", err)
	}

	victimMD := "---\nname: victim\ndescription: Victim\nharness: script\nworkspace: readonly\ndelivery: report\n---\necho 'SECRET_VICTIM_OUTPUT'\necho 'FLEET_SUMMARY=victim-secret'\n"
	if _, err := h.daemon.UpdateAgentSource(fleet.OperatorCaller(), victimID, victimMD, nil); err != nil {
		t.Fatalf("update victim: %v", err)
	}
	victimSess, err := h.daemon.TriggerAgent(ctx, fleet.OperatorCaller(), victimID, fleet.TriggerManual, nil)
	if err != nil {
		t.Fatalf("trigger victim: %v", err)
	}
	if _, err := h.daemon.WaitForSession(ctx, victimSess.ID); err != nil {
		t.Fatalf("wait victim: %v", err)
	}

	// Snooper attempts to:
	// 1. Call admin.sock directly from inside its own PGID -> must be blocked (403).
	// 2. Call agent.sock GET /api/sessions/<victim_id> -> must be blocked (403).
	// 3. Call agent.sock GET /api/sessions/<victim_id>/raw -> must be blocked (403).
	// 4. Call agent.sock GET /api/sessions?agent=victim -> must be blocked (403).
	// 5. Call agent.sock GET /api/sessions (unfiltered) -> must ONLY see its own session, never victim's.
	probeFile := filepath.Join(h.paths.Home, "probe.out")
	snooperScript := fmt.Sprintf(`
python3 - <<'PY' > %q
import json, os, socket, urllib.request

def uds_req(method, sock_path, req_path, token=None, payload=None):
    s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    s.connect(sock_path)
    body_bytes = payload.encode() if payload is not None else b""
    hdrs = f"{method} {req_path} HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n"
    if token:
        hdrs += f"Authorization: Bearer {token}\r\n"
    if payload is not None:
        hdrs += f"Content-Type: application/json\r\nContent-Length: {len(body_bytes)}\r\n"
    s.sendall((hdrs + "\r\n").encode() + body_bytes)
    chunks = []
    while True:
        b = s.recv(65536)
        if not b:
            break
        chunks.append(b)
    s.close()
    raw = b"".join(chunks).decode("utf-8", "replace")
    head, _, body = raw.partition("\r\n\r\n")
    code = int(head.splitlines()[0].split()[1])
    return code, body

tok = os.environ["FLEET_RUN_TOKEN"]
agent_sock = os.environ["FLEET_AGENT_SOCKET"]
admin_sock = %q
victim_id = %q

res = {}
res["admin_pgid"] = uds_req("GET", admin_sock, "/api/health")[0]
res["victim_detail"] = uds_req("GET", agent_sock, f"/api/sessions/{victim_id}", tok)[0]
res["victim_raw"] = uds_req("GET", agent_sock, f"/api/sessions/{victim_id}/raw", tok)[0]
res["victim_list_filtered"] = uds_req("GET", agent_sock, "/api/sessions?agent=victim", tok)[0]
code_all, body_all = uds_req("GET", agent_sock, "/api/sessions", tok)
res["unfiltered_code"] = code_all
res["victim_leaked"] = (victim_id in body_all)
res["own_mem_write"] = uds_req("PUT", agent_sock, "/api/memory/file", tok, json.dumps({"path": "agents/snooper/progress.md", "content": "# Progress\nStep 1\n"}))[0]
res["victim_mem_write"] = uds_req("PUT", agent_sock, "/api/memory/file", tok, json.dumps({"path": "agents/victim.md", "content": "pwn"}))[0]
print(json.dumps(res))
PY
echo "FLEET_SUMMARY=probed"
`, probeFile, h.paths.AdminSocket, victimSess.ID.String())

	snooperMD := "---\nname: snooper\ndescription: Snooper\nharness: script\nworkspace: readonly\ndelivery: report\n---\n" + snooperScript
	if _, err := h.daemon.UpdateAgentSource(fleet.OperatorCaller(), snooperID, snooperMD, nil); err != nil {
		t.Fatalf("update snooper: %v", err)
	}
	snooperSess, err := h.daemon.TriggerAgent(ctx, fleet.OperatorCaller(), snooperID, fleet.TriggerManual, nil)
	if err != nil {
		t.Fatalf("trigger snooper: %v", err)
	}
	done, err := h.daemon.WaitForSession(ctx, snooperSess.ID)
	if err != nil || done.Status != fleet.StatusCompleted {
		t.Fatalf("snooper failed: status=%s err=%v sessErr=%v", done.Status, err, done.Error)
	}

	rawProbe, err := os.ReadFile(probeFile)
	if err != nil {
		t.Fatalf("read probe output: %v", err)
	}
	var res struct {
		AdminPGID          int  `json:"admin_pgid"`
		VictimDetail       int  `json:"victim_detail"`
		VictimRaw          int  `json:"victim_raw"`
		VictimListFiltered int  `json:"victim_list_filtered"`
		UnfilteredCode     int  `json:"unfiltered_code"`
		VictimLeaked       bool `json:"victim_leaked"`
		OwnMemWrite        int  `json:"own_mem_write"`
		VictimMemWrite     int  `json:"victim_mem_write"`
	}
	if err := json.Unmarshal(rawProbe, &res); err != nil {
		t.Fatalf("unmarshal probe %q: %v", string(rawProbe), err)
	}
	if res.AdminPGID != 403 {
		t.Fatalf("expected active agent PGID to get 403 on admin.sock, got %d", res.AdminPGID)
	}
	if res.VictimDetail != 403 || res.VictimRaw != 403 || res.VictimListFiltered != 403 {
		t.Fatalf("expected 403 for cross-agent session reads, got %+v", res)
	}
	if res.UnfilteredCode != 200 || res.VictimLeaked {
		t.Fatalf("expected unfiltered /api/sessions to scope to own agent only, got %+v", res)
	}
	if res.OwnMemWrite != 200 || res.VictimMemWrite != 403 {
		t.Fatalf("expected own topic memory write=200 and victim memory write=403, got %+v", res)
	}

	// Verify pre_check skip + circuit breaker trip after max_consecutive_failures=2 + post_check failure.
	breakerID, _ := fleet.ParseAgentID("breaker")
	if _, err := h.daemon.CreateAgent(fleet.OperatorCaller(), daemon.CreateAgentInput{
		Name: breakerID, Template: fleet.TemplateWorkspace, Harness: &scriptH,
	}); err != nil {
		t.Fatalf("create breaker: %v", err)
	}
	breakerMD := "---\nname: breaker\ndescription: Breaker\nharness: script\nworkspace: readonly\ndelivery: report\npre_check: \"exit 1\"\nguardrails:\n  max_consecutive_failures: 2\n---\necho should-not-run\n"
	if _, err := h.daemon.UpdateAgentSource(fleet.OperatorCaller(), breakerID, breakerMD, nil); err != nil {
		t.Fatalf("update breaker: %v", err)
	}
	skipSess, err := h.daemon.TriggerAgent(ctx, fleet.OperatorCaller(), breakerID, fleet.TriggerManual, nil)
	if err != nil {
		t.Fatalf("trigger skip: %v", err)
	}
	skipDone, err := h.daemon.WaitForSession(ctx, skipSess.ID)
	if err != nil || skipDone.Status != fleet.StatusSkipped {
		t.Fatalf("expected StatusSkipped from failing pre_check, got %s err=%v", skipDone.Status, err)
	}

	// Failing post_check turns completed script into failed and trips circuit after 2 consecutive failures.
	failMD := "---\nname: breaker\ndescription: Breaker\nharness: script\nworkspace: readonly\ndelivery: report\npost_check: \"echo check-failed; exit 2\"\nguardrails:\n  max_consecutive_failures: 2\n---\necho 'FLEET_SUMMARY=ran'\n"
	if _, err := h.daemon.UpdateAgentSource(fleet.OperatorCaller(), breakerID, failMD, nil); err != nil {
		t.Fatalf("update breaker failMD: %v", err)
	}
	for i := 0; i < 2; i++ {
		fs, err := h.daemon.TriggerAgent(ctx, fleet.OperatorCaller(), breakerID, fleet.TriggerManual, nil)
		if err != nil {
			t.Fatalf("trigger fail %d: %v", i, err)
		}
		fd, err := h.daemon.WaitForSession(ctx, fs.ID)
		if err != nil || fd.Status != fleet.StatusFailed || fd.Error == nil || !strings.Contains(*fd.Error, "post_check failed") {
			t.Fatalf("run %d expected post_check failure, got status=%s err=%v sessErr=%v", i, fd.Status, err, fd.Error)
		}
	}
	det, err := h.daemon.GetAgentDetail(ctx, fleet.OperatorCaller(), breakerID)
	if err != nil {
		t.Fatalf("GetAgentDetail: %v", err)
	}
	if !det.Summary.Runtime.ScheduleState.IsCircuitTripped() {
		t.Fatalf("expected circuit_tripped after 2 failures, got %s", det.Summary.Runtime.ScheduleState.State)
	}
}

func TestOperatorRetiresCollectorWithoutAnotherRun(t *testing.T) {
	h := startLiveTestHarness(t)
	op := fleet.OperatorCaller()
	ctx := t.Context()
	script := fleet.HarnessScript
	_, err := h.daemon.CreateAgent(op, daemon.CreateAgentInput{Name: "monitor", Template: fleet.TemplateWorkspace, Harness: &script})
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.daemon.UpdateAgentSource(op, "monitor", `---
name: monitor
description: checks probes
harness: script
workspace: readonly
delivery: report
pre_check: |
  echo 'FLEET_CHECK={"state":"healthy","coverage":["web"],"detail":"ready"}'
---
exit 1
`, nil)
	if err != nil {
		t.Fatal(err)
	}
	s, err := h.daemon.TriggerAgent(ctx, op, "monitor", fleet.TriggerManual, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.daemon.WaitForSession(ctx, s.ID); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"work", "--agent", "monitor"}, {"work", "--json"}, {"work", "retire", "monitor", "web", "retired manually"}} {
		if code, err := executeArgs(args, h.paths); err != nil || code != 0 {
			t.Fatalf("%v: %v", args, err)
		}
	}
	items, err := h.daemon.OpenWork(ctx, op, nil)
	if err != nil || len(items) != 0 {
		t.Fatalf("retired item: %+v %v", items, err)
	}
}

func TestRemoteLoginLinkIsSingleUseAndNeverCarriesWebToken(t *testing.T) {
	h := startLiveTestHarness(t)
	ctx := context.Background()
	openRemote := []string{"open", "--remote"}
	if code, err := executeArgs(openRemote, h.paths); err == nil {
		t.Fatalf("expected an error without allowed_hosts, got code %d", code)
	}
	cfg := fleet.DefaultConfig()
	cfg.AllowedHosts = []string{"mac.example.ts.net"}
	if err := store.SaveConfig(h.paths.ConfigFile, cfg); err != nil {
		t.Fatal(err)
	}
	if code, err := executeArgs(openRemote, h.paths); code != 0 || err != nil {
		t.Fatalf("open --remote: code=%d err=%v", code, err)
	}
	link, err := buildRemoteLoginURL(ctx, h.adminClient, h.paths)
	if err != nil {
		t.Fatal(err)
	}
	nonce, ok := strings.CutPrefix(link, "https://mac.example.ts.net/auth?nonce=")
	if !ok {
		t.Fatalf("unexpected login link %q", link)
	}
	if !h.daemon.ConsumeWebAuthNonce(nonce) || h.daemon.ConsumeWebAuthNonce(nonce) {
		t.Fatal("expected the link to work exactly once")
	}

	h.shutdown()
	if link, err := buildRemoteLoginURL(ctx, h.adminClient, h.paths); err == nil {
		t.Fatalf("expected an error with the daemon stopped, got %q", link)
	}
}
