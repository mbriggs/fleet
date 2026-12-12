package main

import (
	"context"
	"encoding/xml"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/ipc"
	"github.com/mbriggs/fleet/internal/store"
)

func TestNormalizeArgsMemoryAndNegativeRating(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{
			name: "memory show --agent with value",
			in:   []string{"memory", "show", "--agent", "ops"},
			want: []string{"memory", "show", "--agent=ops"},
		},
		{
			name: "memory show --agent bare",
			in:   []string{"memory", "show", "--agent"},
			want: []string{"memory", "show", "--agent"},
		},
		{
			name: "memory show --job with value",
			in:   []string{"memory", "show", "--job", "gs"},
			want: []string{"memory", "show", "--job=gs"},
		},
		{
			name: "memory append note then bare --agent",
			in:   []string{"memory", "append", "my note", "--agent"},
			want: []string{"memory", "append", "my note", "--agent"},
		},
		{
			name: "memory append note then --agent with value",
			in:   []string{"memory", "append", "my note", "--agent", "ops"},
			want: []string{"memory", "append", "my note", "--agent=ops"},
		},
		{
			name: "memory append --agent with value before note",
			in:   []string{"memory", "append", "--agent", "ops", "my note"},
			want: []string{"memory", "append", "--agent=ops", "my note"},
		},
		{
			name: "memory append bare --agent before note preserves note positional",
			in:   []string{"memory", "append", "--agent", "my note"},
			want: []string{"memory", "append", "--agent", "my note"},
		},
		{
			name: "memory append --daily date before note",
			in:   []string{"memory", "append", "--daily", "2026-12-08", "my note"},
			want: []string{"memory", "append", "--daily=2026-12-08", "my note"},
		},
		{
			name: "memory append bare --daily before note preserves note positional",
			in:   []string{"memory", "append", "--daily", "my note"},
			want: []string{"memory", "append", "--daily", "my note"},
		},
		{
			name: "rate negative rating with trailing --note",
			in:   []string{"rate", "abc123", "-1", "--note", "needs work"},
			want: []string{"rate", "--note", "needs work", "--", "abc123", "-1"},
		},
		{
			name: "rate positive rating unchanged",
			in:   []string{"rate", "abc123", "1", "--note", "great"},
			want: []string{"rate", "abc123", "1", "--note", "great"},
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := normalizeArgs(tc.in)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("normalizeArgs(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestMemoryTargetAndShowResolution(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	if got, err := resolveMemoryAppendTarget(memoryAppendOpts{longTerm: true}); err != nil || got.Target != "long_term" {
		t.Fatalf("longTerm: got=%+v err=%v", got, err)
	}
	if got, err := resolveMemoryAppendTarget(memoryAppendOpts{agentSet: true}); err != nil || got.Target != "agent_self" {
		t.Fatalf("agentSelf: got=%+v err=%v", got, err)
	}
	triage := "triage"
	if got, err := resolveMemoryAppendTarget(memoryAppendOpts{agentSet: true, agentValue: &triage}); err != nil || got.Target != "agent" || got.AgentID != "triage" {
		t.Fatalf("agent named: got=%+v err=%v", got, err)
	}
	date := "2026-12-08"
	if got, err := resolveMemoryAppendTarget(memoryAppendOpts{dailySet: true, dailyValue: &date}); err != nil || got.Target != "daily" || got.Date == nil || *got.Date != date {
		t.Fatalf("daily dated: got=%+v err=%v", got, err)
	}

	p := "MEMORY.md"
	if got, err := resolveMemoryShowPath(memoryShowOpts{path: &p}, "", now); err != nil || got != "MEMORY.md" {
		t.Fatalf("explicit path: got=%q err=%v", got, err)
	}
	if got, err := resolveMemoryShowPath(memoryShowOpts{daily: true}, "", now); err != nil || got != "2026-12-08.md" {
		t.Fatalf("daily path: got=%q err=%v", got, err)
	}
	ops := "ops"
	if got, err := resolveMemoryShowPath(memoryShowOpts{agentSet: true, agentValue: &ops}, "", now); err != nil || got != "agents/ops.md" {
		t.Fatalf("agent named show: got=%q err=%v", got, err)
	}
	if _, err := resolveMemoryShowPath(memoryShowOpts{agentSet: true}, "", now); err == nil {
		t.Fatal("expected error for bare --agent without FLEET_AGENT_ID")
	}
}

func TestAskExitCodesRoutineTargetsAndParseSince(t *testing.T) {
	t.Parallel()
	qid, _ := fleet.ParseQuestionID("q-1")
	if code, err := renderAskResponse(fleet.AskAnswered(qid, "yes"), false); err != nil || code != 0 {
		t.Fatalf("answered human: code=%d err=%v", code, err)
	}
	if code, err := renderAskResponse(fleet.AskAnswered(qid, "yes"), true); err != nil || code != 0 {
		t.Fatalf("answered json: code=%d err=%v", code, err)
	}
	if code, err := renderAskResponse(fleet.AskParked(qid), false); err != nil || code != 75 {
		t.Fatalf("parked human: code=%d err=%v", code, err)
	}
	if code, err := renderAskResponse(fleet.AskParked(qid), true); err != nil || code != 75 {
		t.Fatalf("parked json: code=%d err=%v", code, err)
	}

	if a, r, err := resolveRoutineTargetWithEnv("gs:triage", ""); err != nil || a != "gs" || r != "triage" {
		t.Fatalf("gs:triage: %q %q %v", a, r, err)
	}
	if a, r, err := resolveRoutineTargetWithEnv("perf", "gs"); err != nil || a != "gs" || r != "perf" {
		t.Fatalf("perf with env gs: %q %q %v", a, r, err)
	}
	if _, _, err := resolveRoutineTargetWithEnv("perf", ""); err == nil {
		t.Fatal("expected error for routine without agent outside session")
	}

	gs := "gs"
	if got := resolveRoutineListAgent(false, nil, "ops"); got != "ops" {
		t.Fatalf("default env agent = %q", got)
	}
	if got := resolveRoutineListAgent(true, nil, "ops"); got != "" {
		t.Fatalf("--all override = %q", got)
	}
	if got := resolveRoutineListAgent(false, &gs, "ops"); got != "gs" {
		t.Fatalf("explicit arg = %q", got)
	}

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	if _, err := parseSinceParam("2026-01-01T00:00:00Z", now); err != nil {
		t.Fatalf("RFC3339 since: %v", err)
	}
	if _, err := parseSinceParam("24h", now); err != nil {
		t.Fatalf("24h since: %v", err)
	}
	if _, err := parseSinceParam("1µ", now); err == nil {
		t.Fatal("expected error on multibyte unit")
	}
	if _, err := parseSinceParam("9999999999999999d", now); err == nil {
		t.Fatal("expected error on overflow duration")
	}
}

func TestInstallHelpersPlistPurgeSeedAndSkills(t *testing.T) {
	t.Parallel()
	paths := fleet.PathsFromRoot("/tmp/a&b'c", 7420)
	paths.WebPortFromEnv = false
	xdg := "/Users/test/.config"
	plist, err := renderLaunchAgentPlist("/usr/local/bin/fleet", paths, "/opt/bin:/usr/bin", "/Users/test", &xdg)
	if err != nil {
		t.Fatalf("renderLaunchAgentPlist: %v", err)
	}
	if !strings.Contains(plist, "&amp;") {
		t.Fatalf("expected XML escaping of & in plist:\n%s", plist)
	}
	if strings.Contains(plist, "FLEET_PORT") {
		t.Fatalf("plist must not hardcode FLEET_PORT when not set by env:\n%s", plist)
	}
	// Verify valid XML syntax.
	dec := xml.NewDecoder(strings.NewReader(plist))
	for {
		_, err := dec.Token()
		if err != nil {
			if err.Error() == "EOF" {
				break
			}
			t.Fatalf("plist is not valid XML: %v", err)
		}
	}

	paths.WebPortFromEnv = true
	pinnedPlist, err := renderLaunchAgentPlist("/usr/local/bin/fleet", paths, "/opt/bin:/usr/bin", "/Users/test", nil)
	if err != nil || !strings.Contains(pinnedPlist, "<key>FLEET_PORT</key>\n\t\t<string>7420</string>") {
		t.Fatalf("expected pinned FLEET_PORT in plist: err=%v\n%s", err, pinnedPlist)
	}

	// Copy executable atomically with 0755 permissions.
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src-bin")
	dst := filepath.Join(tmp, "nested", "bin", "fleet")
	_ = os.WriteFile(src, []byte("#!/bin/sh\necho ok\n"), 0o600)
	if err := copyExecutableAtomically(src, dst); err != nil {
		t.Fatalf("copyExecutableAtomically: %v", err)
	}
	info, err := os.Stat(dst)
	if err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("expected 0755 mode, got %v err=%v", info.Mode().Perm(), err)
	}

	// Validate purge target safety.
	fakeHome := filepath.Join(tmp, "home")
	_ = os.MkdirAll(fakeHome, 0o700)
	if validatePurgeTarget("/", fakeHome) == nil {
		t.Fatal("must refuse purging /")
	}
	if validatePurgeTarget(fakeHome, fakeHome) == nil {
		t.Fatal("must refuse purging home")
	}
	if validatePurgeTarget(tmp, fakeHome) == nil {
		t.Fatal("must refuse purging parent of home")
	}
	unmarked := filepath.Join(fakeHome, "unmarked")
	_ = os.MkdirAll(unmarked, 0o700)
	if validatePurgeTarget(unmarked, fakeHome) == nil {
		t.Fatal("must refuse purging unmarked dir")
	}
	link := filepath.Join(fakeHome, "fleet-link")
	_ = os.Symlink(unmarked, link)
	if validatePurgeTarget(link, fakeHome) == nil {
		t.Fatal("must refuse purging symlink")
	}
	cookieOnly := filepath.Join(fakeHome, "fleet-cookie-only")
	_ = os.MkdirAll(cookieOnly, 0o700)
	_ = os.WriteFile(filepath.Join(cookieOnly, "web.cookie"), []byte("tok"), 0o600)
	if err := validatePurgeTarget(cookieOnly, fakeHome); err != nil {
		t.Fatalf("expected web.cookie to be recognized as valid fleet marker: %v", err)
	}

	// Seed default ops once (ignoring .DS_Store) and never resurrect.
	agentsDir := filepath.Join(tmp, "agents")
	_ = os.MkdirAll(agentsDir, 0o700)
	_ = os.WriteFile(filepath.Join(agentsDir, ".DS_Store"), []byte("x"), 0o600)
	seeded, err := seedDefaultOpsIfEmpty(agentsDir, fleet.HarnessClaude)
	if err != nil || !seeded {
		t.Fatalf("expected first seed=true, got %v err=%v", seeded, err)
	}
	seededAgain, err := seedDefaultOpsIfEmpty(agentsDir, fleet.HarnessCodex)
	if err != nil || seededAgain {
		t.Fatalf("expected second seed=false, got %v err=%v", seededAgain, err)
	}
	agStore := store.NewAgentStore(agentsDir)
	opsID, _ := fleet.ParseAgentID("ops")
	if err := agStore.Delete(opsID); err != nil {
		t.Fatalf("delete ops: %v", err)
	}
	gsID, _ := fleet.ParseAgentID("gs")
	if _, err := agStore.Create(fleet.BuildTemplateAgent(gsID, fleet.TemplateWorkspace, fleet.HarnessClaude, nil, nil, agentsDir)); err != nil {
		t.Fatalf("create gs: %v", err)
	}
	if seededAfterDelete, err := seedDefaultOpsIfEmpty(agentsDir, fleet.HarnessClaude); err != nil || seededAfterDelete {
		t.Fatalf("must not resurrect ops once another agent exists: %v err=%v", seededAfterDelete, err)
	}

	// Skills roundtrip.
	skillsDir := filepath.Join(tmp, "skills")
	if skillsAreCurrent(skillsDir) {
		t.Fatal("expected skillsAreCurrent=false before install")
	}
	added, err := installSkillsInto(skillsDir)
	if err != nil || len(added) == 0 {
		t.Fatalf("installSkillsInto: added=%v err=%v", added, err)
	}
	if !skillsAreCurrent(skillsDir) {
		t.Fatal("expected skillsAreCurrent=true after install")
	}
	removed, err := uninstallSkillsFrom(skillsDir)
	if err != nil || !slices.Equal(added, removed) {
		t.Fatalf("uninstallSkillsFrom: removed=%v want=%v err=%v", removed, added, err)
	}
	if skillsAreCurrent(skillsDir) {
		t.Fatal("expected skillsAreCurrent=false after uninstall")
	}
}

func TestDaemonConfigTokensDashboardURLAndTelegramSetup(t *testing.T) {
	t.Parallel()
	paths := fleet.PathsFromRoot(t.TempDir(), 7432)
	resolved, _, err := loadDaemonConfig(paths)
	if err != nil {
		t.Fatalf("loadDaemonConfig: %v", err)
	}
	webTok, cookieSec, err := loadDaemonTokens(resolved)
	if err != nil {
		t.Fatalf("loadDaemonTokens: %v", err)
	}
	if len(webTok) < 64 || len(cookieSec) < 64 || webTok == cookieSec {
		t.Fatalf("expected distinct 64+ char tokens, got len=%d/%d eq=%v", len(webTok), len(cookieSec), webTok == cookieSec)
	}

	client := ipc.ForAdmin(resolved)
	u, err := buildAuthenticatedDashboardURL(context.Background(), client, resolved)
	if err != nil || !strings.HasPrefix(u, "http://127.0.0.1:7432/auth?token=") {
		t.Fatalf("unexpected fallback dashboard url=%q err=%v", u, err)
	}

	nonLoopback := fleet.DefaultConfig()
	nonLoopback.BindHost = "10.0.0.5"
	nonLoopback.AllowInsecureRemoteBind = true
	if err := store.SaveConfig(resolved.ConfigFile, nonLoopback); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	if _, err := buildAuthenticatedDashboardURL(context.Background(), client, resolved); err == nil {
		t.Fatal("expected error refusing plaintext auth URL for non-loopback host")
	}

	_ = store.SaveConfig(resolved.ConfigFile, fleet.DefaultConfig())
	if err := telegramSetup(resolved, "123:tok", 0); err == nil {
		t.Fatal("expected error for user_id=0")
	}
	if err := telegramSetup(resolved, "123:tok", 98765); err != nil {
		t.Fatalf("telegramSetup: %v", err)
	}
	cfg, err := store.LoadConfig(resolved.ConfigFile)
	if err != nil || !cfg.Telegram.Enabled || cfg.Telegram.AllowedUserID == nil || *cfg.Telegram.AllowedUserID != 98765 {
		t.Fatalf("unexpected saved telegram config: %+v err=%v", cfg.Telegram, err)
	}
	secrets, err := store.LoadSecrets(resolved.SecretsFile)
	if err != nil || secrets.Values[cfg.Telegram.TokenSecret] != "123:tok" {
		t.Fatalf("unexpected saved telegram secret: err=%v", err)
	}
}

func TestTransportsDoNotImportStore(t *testing.T) {
	t.Parallel()
	cmd := exec.Command("go", "list", "-f", `{{range .Imports}}{{.}}{{"\n"}}{{end}}`, "github.com/mbriggs/fleet/internal/web", "github.com/mbriggs/fleet/internal/telegram")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list failed: %v\n%s", err, string(out))
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == "github.com/mbriggs/fleet/internal/store" {
			t.Fatalf("architectural violation: internal/web or internal/telegram directly imports internal/store")
		}
	}
}
