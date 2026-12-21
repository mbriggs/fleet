package harness

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbriggs/fleet/internal/fleet"
)

func strPtr(s string) *string   { return &s }
func f64Ptr(v float64) *float64 { return &v }

func TestClaudeAdapterAndParser(t *testing.T) {
	t.Parallel()
	ad := For(fleet.HarnessClaude)

	// ReadOnly strips escalation extra_args and passes prompt on stdin.
	ro := ad.BuildHeadless(RunSpec{
		Prompt:         "-leading-dash",
		Workdir:        "/tmp",
		Model:          strPtr("sonnet"),
		Permissions:    fleet.PermissionReadOnly,
		MaxBudgetUSD:   f64Ptr(2.5),
		ExtraArgs:      []string{"--dangerously-skip-permissions", "--permission-mode", "bypassPermissions"},
		RuntimeContext: strPtr("briefing"),
	})
	if ro.InteractiveStdin || ro.StdinPayload == nil || *ro.StdinPayload != "-leading-dash" {
		t.Fatalf("unexpected ro stdin: %+v", ro)
	}
	if slices.Contains(ro.Args, "--dangerously-skip-permissions") || slices.Contains(ro.Args, "bypassPermissions") {
		t.Fatalf("escalation flags leaked: %v", ro.Args)
	}
	if ro.Env["CLAUDE_CODE_DISABLE_AUTO_MEMORY"] != "1" {
		t.Fatalf("missing auto memory disable env: %v", ro.Env)
	}

	// WorkspaceWrite enables auto + stdio approvals.
	ww := ad.BuildHeadless(RunSpec{
		Prompt:      "fix tests",
		Workdir:     "/tmp",
		Permissions: fleet.PermissionWorkspaceWrite,
		ExtraArgs:   []string{"--dangerously-skip-permissions"},
	})
	if !ww.InteractiveStdin || !slices.Contains(ww.Args, "stdio") || slices.Contains(ww.Args, "--dangerously-skip-permissions") {
		t.Fatalf("unexpected ww cmd: %+v", ww)
	}

	// Parser: control_request, cost delta, tools, compaction.
	p := ad.NewParser(PriorUsage{CostUSD: 0.20})
	ctrl := p.ParseLine(`{"type":"control_request","request_id":"req-1","request":{"subtype":"can_use_tool","tool_name":"Bash","input":{"command":"git push"}}}`)
	if len(ctrl.ApprovalRequests) != 1 || ctrl.ApprovalRequests[0].ToolName != "Bash" || !strings.Contains(ctrl.ApprovalRequests[0].Summary, "git push") {
		t.Fatalf("unexpected approval req: %+v", ctrl)
	}
	resp, ok := ad.FormatApprovalResponse(ctrl.ApprovalRequests[0], ApprovalDecision{Allow: true})
	if !ok || !strings.Contains(resp, `"control_response"`) || !strings.Contains(resp, `"allow"`) {
		t.Fatalf("unexpected approval response: %q ok=%v", resp, ok)
	}
	res := p.ParseLine(`{"type":"result","session_id":"s1","result":"DONE","total_cost_usd":0.25,"num_turns":1,"usage":{"input_tokens":10,"cache_read_input_tokens":5,"output_tokens":7}}`)
	if !res.TurnCompleted || res.UsageDelta.CostUSD == nil || math.Abs(*res.UsageDelta.CostUSD-0.05) > 1e-9 || res.UsageDelta.InputTokens != 15 {
		t.Fatalf("unexpected result parse: %+v", res)
	}
	comp := p.ParseLine(`{"type":"system","subtype":"compact_boundary","compact_metadata":{"trigger":"auto","pre_tokens":120000}}`)
	if len(comp.Events) != 1 || comp.Events[0].Kind != fleet.EventCompaction || comp.Events[0].PreTokens == nil || *comp.Events[0].PreTokens != 120000 {
		t.Fatalf("unexpected compaction parse: %+v", comp)
	}
}

func TestCodexAdapterAndParser(t *testing.T) {
	t.Parallel()
	ad := For(fleet.HarnessCodex)

	ro := ad.BuildHeadless(RunSpec{
		Prompt:          "continue",
		Workdir:         "/tmp",
		Permissions:     fleet.PermissionReadOnly,
		ExtraArgs:       []string{"-c", "sandbox_mode=danger-full-access"},
		ResumeSessionID: strPtr("thread-1"),
	})
	if slices.Contains(ro.Args, "sandbox_mode=danger-full-access") || !slices.Contains(ro.Args, "sandbox_mode=read-only") {
		t.Fatalf("unexpected codex ro args: %v", ro.Args)
	}

	ww := ad.BuildHeadless(RunSpec{
		Prompt:       "fix",
		Workdir:      "/tmp",
		Permissions:  fleet.PermissionWorkspaceWrite,
		TrustProject: true,
	})
	if ww.InteractiveStdin || !slices.Contains(ww.Args, "approvals_reviewer=auto_review") || !slices.Contains(ww.Args, "--trust") {
		t.Fatalf("unexpected codex ww cmd: %+v", ww)
	}
	if slices.Contains(ro.Args, "--trust") {
		t.Fatalf("unexpected --trust without TrustProject: %v", ro.Args)
	}
	if _, ok := ad.FormatApprovalResponse(ApprovalRequest{RequestID: "1"}, ApprovalDecision{Allow: true}); ok {
		t.Fatalf("codex should not advertise interactive approval response")
	}

	p := ad.NewParser(PriorUsage{})
	cmd := p.ParseLine(`{"type":"item.completed","item":{"id":"i1","type":"command_execution","command":"go test"}}`)
	if len(cmd.Events) != 1 || cmd.Events[0].Kind != fleet.EventTool || cmd.Events[0].Name != "Bash" {
		t.Fatalf("unexpected codex tool: %+v", cmd)
	}
	turn := p.ParseLine(`{"type":"turn.completed","usage":{"input_tokens":100,"cache_write_input_tokens":20,"output_tokens":10,"reasoning_output_tokens":5}}`)
	if !turn.TurnCompleted || turn.UsageDelta.InputTokens != 120 || turn.UsageDelta.OutputTokens != 15 || turn.UsageDelta.Turns != 1 {
		t.Fatalf("unexpected codex turn: %+v", turn)
	}
}

func TestReadOnlySessionsReachOnlyTheAgentSocket(t *testing.T) {
	t.Parallel()
	const sock = "/tmp/fleet home/agent.sock"

	codex := For(fleet.HarnessCodex).BuildHeadless(RunSpec{
		Permissions: fleet.PermissionReadOnly,
		AgentSocket: sock,
		ExtraArgs:   []string{"--disable", "network_proxy", "-c", `default_permissions=":workspace"`, "-c", "model_verbosity=low"},
	})
	joined := strings.Join(codex.Args, "\n")
	for _, want := range []string{
		"--enable\nnetwork_proxy",
		`default_permissions="fleet-read-only"`,
		`permissions.fleet-read-only.extends=":read-only"`,
		`permissions.fleet-read-only.network.unix_sockets={"/tmp/fleet home/agent.sock"="allow"}`,
		"approval_policy=never",
		"model_verbosity=low",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("codex args missing %q: %v", want, codex.Args)
		}
	}
	if strings.Contains(joined, "--disable") || strings.Contains(joined, ":workspace") || strings.Contains(joined, "sandbox_mode") {
		t.Errorf("codex sandbox can be overridden: %v", codex.Args)
	}

	claude := For(fleet.HarnessClaude).BuildHeadless(RunSpec{Permissions: fleet.PermissionReadOnly, AgentSocket: sock, Workdir: "/repo"})
	flag := func(name string) string {
		i := slices.Index(claude.Args, name)
		if i < 0 || i+1 >= len(claude.Args) {
			t.Fatalf("claude args missing %s: %v", name, claude.Args)
		}
		return claude.Args[i+1]
	}
	if !slices.Contains(claude.Args, "--restricted") || flag("--permission-mode") != "dontAsk" {
		t.Errorf("claude read-only session inherits user permissions: %v", claude.Args)
	}
	for _, rule := range strings.Split(flag("--allowedTools"), ",") {
		if !strings.HasPrefix(rule, "Bash(fleet ") {
			t.Errorf("claude read-only session may run %q", rule)
		}
	}
	var settings struct {
		Sandbox struct {
			Enabled                  bool
			AllowUnsandboxedCommands bool
			Network                  struct{ AllowUnixSockets, AllowedDomains []string }
			Filesystem               struct{ DenyWrite []string }
		}
	}
	if err := json.Unmarshal([]byte(flag("--settings")), &settings); err != nil {
		t.Fatal(err)
	}
	sb := settings.Sandbox
	if !sb.Enabled || sb.AllowUnsandboxedCommands || !slices.Equal(sb.Network.AllowUnixSockets, []string{sock}) ||
		len(sb.Network.AllowedDomains) != 0 || !slices.Contains(sb.Filesystem.DenyWrite, "/repo") {
		t.Errorf("unexpected claude sandbox: %+v", sb)
	}
}

func TestAgyAndScriptAdapters(t *testing.T) {
	t.Parallel()
	agy := For(fleet.HarnessAgy)
	ww := agy.BuildHeadless(RunSpec{Prompt: "edit", Workdir: "/tmp", Permissions: fleet.PermissionWorkspaceWrite})
	if !ww.InteractiveStdin || !slices.Contains(ww.Args, "auto") {
		t.Fatalf("unexpected agy ww: %+v", ww)
	}
	p := agy.NewParser(PriorUsage{InputTokens: 10000, OutputTokens: 1000, Turns: 1})
	d := p.ParseLine(`{"event":"step_update","step_update":{"conversation_id":"c1","step_type":"agent_response","state":"ACTIVE","text_delta":"Working"}}`)
	if len(d.Events) != 1 || d.Events[0].Kind != fleet.EventAssistantDelta || p.FallbackSummary() == nil || *p.FallbackSummary() != "Working" {
		t.Fatalf("unexpected agy delta: %+v", d)
	}
	r := p.ParseLine(`{"event":"result","result":{"conversation_id":"c1","response":"Done","num_turns":2,"usage":{"input_tokens":15000,"output_tokens":1200,"thinking_tokens":300}}}`)
	if !r.TurnCompleted || r.UsageDelta.InputTokens != 5000 || r.UsageDelta.OutputTokens != 500 || r.UsageDelta.Turns != 1 {
		t.Fatalf("unexpected agy result: %+v", r)
	}

	sc := For(fleet.HarnessScript)
	empty := sc.BuildHeadless(RunSpec{Instructions: "   ", Prompt: "rm -rf /"})
	if strings.Contains(empty.Args[1], "rm -rf") || !strings.Contains(empty.Args[1], "exit 1") {
		t.Fatalf("script executed prompt when instructions empty: %v", empty.Args)
	}
	sp := sc.NewParser(PriorUsage{})
	ap := sp.ParseLine(`FLEET_APPROVAL_REQUEST={"request_id":"r1","tool_name":"Bash","input":{"command":"ls"}}`)
	if len(ap.ApprovalRequests) != 1 {
		t.Fatalf("expected script approval req: %+v", ap)
	}
	resp, ok := sc.FormatApprovalResponse(ap.ApprovalRequests[0], ApprovalDecision{Allow: false, Reason: "no"})
	if !ok || !strings.HasPrefix(resp, "FLEET_APPROVAL_RESPONSE=") {
		t.Fatalf("unexpected script approval resp: %q", resp)
	}
	var decoded map[string]string
	if err := json.Unmarshal([]byte(strings.TrimPrefix(strings.TrimSpace(resp), "FLEET_APPROVAL_RESPONSE=")), &decoded); err != nil || decoded["decision"] != "deny" {
		t.Fatalf("invalid script approval JSON: %v %+v", err, decoded)
	}
}

func TestCodexWorktreeInheritsTrust(t *testing.T) {
	dir := t.TempDir()
	primary := filepath.Join(dir, "gs")
	lane := filepath.Join(primary, ".claude", "worktrees", "lane-1")
	trustedLane := filepath.Join(primary, ".claude", "worktrees", "lane-trusted")
	untrustedLane := filepath.Join(primary, ".claude", "worktrees", "lane-untrusted")
	otherRepo := filepath.Join(dir, "other")
	otherLane := filepath.Join(otherRepo, ".claude", "worktrees", "lane-2")
	for _, p := range []string{lane, trustedLane, untrustedLane, otherLane} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	codexHome := filepath.Join(dir, "codex-home")
	if err := os.MkdirAll(codexHome, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(codexHome, "config.toml")
	cfgBody := "[projects." + quoteTOML(primary) + "]\ntrust_level = \"trusted\"\n\n" +
		"[projects." + quoteTOML(trustedLane) + "]\ntrust_level = \"trusted\"\n\n" +
		"[projects." + quoteTOML(untrustedLane) + "]\ntrust_level = \"untrusted\"\n"
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("CODEX_HOME", codexHome)
	if got := CodexConfigPath(); got != cfgPath {
		t.Fatalf("CodexConfigPath() = %q, want %q", got, cfgPath)
	}
	if !CodexWorktreeInheritsTrust(lane, primary) {
		t.Fatalf("expected linked worktree of trusted primary repo to inherit trust")
	}
	if CodexWorktreeInheritsTrust(primary, primary) {
		t.Fatalf("expected primary repo itself not to need --trust inheritance")
	}
	if CodexWorktreeInheritsTrust(trustedLane, primary) {
		t.Fatalf("expected already-trusted worktree not to re-pass --trust")
	}
	if CodexWorktreeInheritsTrust(untrustedLane, primary) {
		t.Fatalf("expected explicitly untrusted worktree never to inherit trust")
	}
	if CodexWorktreeInheritsTrust(otherLane, otherRepo) {
		t.Fatalf("expected worktree of untrusted repo not to inherit trust")
	}
	if codexWorktreeInheritsTrustFromFile(filepath.Join(dir, "missing.toml"), lane, primary) {
		t.Fatalf("expected missing config file to return false")
	}
	if codexWorktreeInheritsTrustFromFile(cfgPath, "", primary) {
		t.Fatalf("expected empty workdir to return false")
	}
}

func quoteTOML(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
