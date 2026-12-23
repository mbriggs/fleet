package main

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/mbriggs/fleet/internal/api"
	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/ipc"
	"github.com/mbriggs/fleet/internal/store"
)

const launchdLabel = "com.fleet.daemon"

func launchAgentPlistPath(home string) string {
	return filepath.Join(home, "Library", "LaunchAgents", launchdLabel+".plist")
}

func defaultBinInstallPath(home string) string {
	return filepath.Join(home, ".local", "bin", "fleet")
}

func renderLaunchAgentPlist(binPath string, paths fleet.Paths, capturedPath, home string, xdgConfigHome *string) string {
	env := map[string]string{
		"HOME":       home,
		"PATH":       capturedPath,
		"FLEET_HOME": paths.Home,
	}
	if uname := currentOSUsername(); uname != "" {
		env["USER"] = uname
		env["LOGNAME"] = uname
	}
	if xdgConfigHome != nil && *xdgConfigHome != "" {
		env["XDG_CONFIG_HOME"] = *xdgConfigHome
	}
	if paths.WebPortFromEnv {
		env["FLEET_PORT"] = strconv.Itoa(int(paths.WebPort))
	}

	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString(`<plist version="1.0">` + "\n")
	b.WriteString("<dict>\n")
	writePlistKV(&b, 1, "Label", launchdLabel)
	writePlistKV(&b, 1, "LimitLoadToSessionType", "Aqua")

	b.WriteString("\t<key>ProgramArguments</key>\n\t<array>\n")
	writePlistString(&b, 2, binPath)
	writePlistString(&b, 2, "daemon")
	b.WriteString("\t</array>\n")

	b.WriteString("\t<key>EnvironmentVariables</key>\n\t<dict>\n")
	for _, k := range keys {
		writePlistKV(&b, 2, k, env[k])
	}
	b.WriteString("\t</dict>\n")

	b.WriteString("\t<key>RunAtLoad</key>\n\t<true/>\n")
	b.WriteString("\t<key>KeepAlive</key>\n\t<true/>\n")
	writePlistKV(&b, 1, "StandardOutPath", filepath.Join(paths.Home, "daemon.stdout.log"))
	writePlistKV(&b, 1, "StandardErrorPath", filepath.Join(paths.Home, "daemon.stderr.log"))
	b.WriteString("</dict>\n</plist>\n")
	return b.String()
}

func writePlistKV(b *bytes.Buffer, indent int, key, val string) {
	tabs := strings.Repeat("\t", indent)
	b.WriteString(tabs + "<key>")
	_ = xml.EscapeText(b, []byte(key))
	b.WriteString("</key>\n")
	writePlistString(b, indent, val)
}

func writePlistString(b *bytes.Buffer, indent int, val string) {
	tabs := strings.Repeat("\t", indent)
	b.WriteString(tabs + "<string>")
	_ = xml.EscapeText(b, []byte(val))
	b.WriteString("</string>\n")
}

func currentOSUsername() string {
	if u := strings.TrimSpace(os.Getenv("USER")); u != "" {
		return u
	}
	if cur, err := user.Current(); err == nil && cur.Username != "" {
		return cur.Username
	}
	return ""
}

type serviceInstallMode uint8

const (
	installWithLaunchAgent serviceInstallMode = iota
	installSkipLaunchAgent
)

func runInstall(ctx context.Context, paths fleet.Paths, svcMode serviceInstallMode) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("could not resolve home directory: %w", err)
	}
	if err := ensureDaemonDirs(paths); err != nil {
		return err
	}
	binDest, err := installBinary(home)
	if err != nil {
		return err
	}
	cfg, capturedPath, err := updateInstalledConfig(paths)
	if err != nil {
		return err
	}
	effectivePaths, err := paths.WithConfig(cfg)
	if err != nil {
		return err
	}
	if err := ensureDaemonDirs(effectivePaths); err != nil {
		return err
	}
	seeded, err := seedDefaultOpsIfEmpty(effectivePaths.AgentsDir, cfg.DefaultHarness)
	if err != nil {
		return err
	}
	if seeded {
		fmt.Printf("Seeded agent:     ops (with patrol and daily-summary routines) in %s\n", effectivePaths.AgentsDir)
	}
	added, err := addDailySummaryOnce(effectivePaths)
	if err != nil {
		// Fleet works without it, so this mustn't stop an upgrade.
		fmt.Printf("Daily summary:    not set up: %v\n", err)
	}
	for _, what := range added {
		fmt.Printf("Daily summary:    %s\n", what)
	}
	if err := syncKeychainBestEffort(ctx, effectivePaths, capturedPath); err != nil {
		return err
	}
	if err := installSkillsIntoHome(home); err != nil {
		return err
	}
	if svcMode == installWithLaunchAgent && runtime.GOOS == "darwin" {
		if err := bootstrapLaunchAgent(ctx, home, binDest, effectivePaths, capturedPath); err != nil {
			return err
		}
	}
	fmt.Printf("Dashboard URL:    http://%s:%d\n", fleet.FormatURLHost(cfg.BindHost), effectivePaths.EffectivePort(cfg))
	return nil
}

func seedDefaultOpsIfEmpty(agentsDir string, defaultHarness fleet.HarnessKind) (bool, error) {
	hasEntries, err := hasVisibleEntries(agentsDir)
	if err != nil {
		return false, err
	}
	if hasEntries {
		return false, nil
	}
	agentStore := store.NewAgentStore(agentsDir)
	opsID, err := fleet.ParseAgentID("ops")
	if err != nil {
		return false, err
	}
	ops := fleet.BuildTemplateAgent(opsID, fleet.TemplateOps, defaultHarness, nil, nil, agentsDir)
	if _, err := agentStore.Create(ops); err != nil {
		return false, err
	}
	patrol := fleet.BuildTemplateRoutine(fleet.RoutinePatrol, fleet.RoutineTemplatePatrol, nil, nil, agentStore.RoutinesDirFor(opsID))
	if _, err := agentStore.CreateRoutine(opsID, patrol); err != nil {
		return false, err
	}
	summary := fleet.BuildTemplateRoutine(fleet.RoutineSummary, fleet.RoutineTemplateSummary, nil, nil, agentStore.RoutinesDirFor(opsID))
	if _, err := agentStore.CreateRoutine(opsID, summary); err != nil {
		return false, err
	}
	return true, nil
}

// addDailySummaryOnce gives an Ops agent the routine that writes the daily summary, and has its patrol keep that
// current. A marker file records that it ran, so nothing comes back after the operator removes it.
func addDailySummaryOnce(paths fleet.Paths) ([]string, error) {
	marker := filepath.Join(paths.Home, ".daily-summary-added")
	if _, err := os.Lstat(marker); err == nil || !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	agentStore := store.NewAgentStore(paths.AgentsDir)
	agents, err := agentStore.List()
	if err != nil {
		return nil, err
	}
	at := slices.IndexFunc(agents, func(a fleet.AgentDef) bool {
		return slices.Contains(a.Meta.Capabilities, fleet.CapDispatchAgents)
	})
	if at < 0 {
		// There may be an Ops agent the next time.
		return nil, nil
	}
	ops := agents[at]
	var added []string
	if !slices.ContainsFunc(ops.Routines, func(r fleet.RoutineDef) bool {
		return strings.Contains(r.Instructions, "fleet summary write")
	}) {
		routine := fleet.BuildTemplateRoutine(fleet.RoutineSummary, fleet.RoutineTemplateSummary, nil, nil, agentStore.RoutinesDirFor(ops.Meta.Name))
		if _, err := agentStore.CreateRoutine(ops.Meta.Name, routine); err != nil {
			return nil, err
		}
		added = append(added, fmt.Sprintf("added the routine %s:%s", ops.Meta.Name, fleet.RoutineSummary))
	}
	for _, r := range ops.Routines {
		if r.Meta.Name != fleet.RoutinePatrol || strings.Contains(r.Instructions, "fleet summary") {
			continue
		}
		_, raw, err := agentStore.ReadRoutineSource(ops.Meta.Name, r.Meta.Name)
		if err != nil {
			return added, err
		}
		revision := fleet.RevisionOf(raw)
		if _, err := agentStore.SaveRoutineSource(ops.Meta.Name, r.Meta.Name, strings.TrimRight(raw, "\n")+"\n\n"+fleet.PatrolSummaryInstructions+"\n", &revision); err != nil {
			return added, err
		}
		added = append(added, fmt.Sprintf("%s:%s now keeps it current", ops.Meta.Name, r.Meta.Name))
	}
	return added, os.WriteFile(marker, nil, 0o600)
}

func hasVisibleEntries(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading %s: %w", dir, err)
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".") {
			return true, nil
		}
	}
	return false, nil
}

func installBinary(home string) (string, error) {
	currentExe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolving current fleet executable: %w", err)
	}
	binDest := defaultBinInstallPath(home)
	curCanon, err1 := filepath.EvalSymlinks(currentExe)
	dstCanon, err2 := filepath.EvalSymlinks(binDest)
	if err1 == nil && err2 == nil && curCanon == dstCanon {
		fmt.Printf("Binary already installed at %s\n", binDest)
		return binDest, nil
	}
	if err := copyExecutableAtomically(currentExe, binDest); err != nil {
		return "", err
	}
	fmt.Printf("Installed binary: %s\n", binDest)
	return binDest, nil
}

func copyExecutableAtomically(src, dst string) error {
	parent := filepath.Dir(dst)
	if parent == "" || parent == dst {
		return fmt.Errorf("destination '%s' has no parent directory", dst)
	}
	if err := os.MkdirAll(parent, 0o755); err != nil { //nolint:gosec // G301: ~/.local/bin executable directory uses standard 0755 permissions
		return err
	}
	name := filepath.Base(dst)
	token := strings.ReplaceAll(uuid.NewString(), "-", "")
	tmpDest := filepath.Join(parent, fmt.Sprintf(".%s.tmp.%s", name, token))

	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("opening %s: %w", src, err)
	}
	defer func() { _ = in.Close() }()

	out, err := os.OpenFile(tmpDest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755) //nolint:gosec // G302: installed CLI binary must be executable (0755)
	if err != nil {
		return fmt.Errorf("creating %s: %w", tmpDest, err)
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(tmpDest)
		return fmt.Errorf("copying binary to %s: %w", tmpDest, err)
	}
	if err := out.Chmod(0o755); err != nil {
		_ = out.Close()
		_ = os.Remove(tmpDest)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmpDest)
		return err
	}
	if err := os.Rename(tmpDest, dst); err != nil {
		_ = os.Remove(tmpDest)
		return fmt.Errorf("installing binary to %s: %w", dst, err)
	}
	return nil
}

func updateInstalledConfig(paths fleet.Paths) (fleet.Config, string, error) {
	rawPath := os.Getenv("PATH")
	if rawPath == "" {
		rawPath = "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin"
	}
	capturedPath := store.NormalizeDaemonSearchPath(rawPath)
	if capturedPath == "" {
		capturedPath = "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin"
	}
	cfg, err := store.LoadConfig(paths.ConfigFile)
	if err != nil {
		return fleet.Config{}, "", err
	}
	cfg.DaemonPath = &capturedPath
	if err := store.SaveConfig(paths.ConfigFile, cfg); err != nil {
		return fleet.Config{}, "", err
	}
	fmt.Printf("Updated config:   %s\n", paths.ConfigFile)
	return cfg, capturedPath, nil
}

func syncKeychainBestEffort(ctx context.Context, paths fleet.Paths, capturedPath string) error {
	if runtime.GOOS != "darwin" {
		return nil
	}
	secrets, err := store.LoadSecrets(paths.SecretsFile)
	if err != nil {
		return err
	}
	synced, err := secrets.SyncOpToKeychain(ctx, &capturedPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not sync 1Password secrets to Keychain: %v\n", err)
		return nil
	}
	if len(synced) > 0 {
		fmt.Printf("Synced 1Password secrets to Keychain: %s\n", strings.Join(synced, ", "))
	}
	return nil
}

func installSkillsIntoHome(home string) error {
	for _, dir := range detectSkillDirs(home) {
		added, err := installSkillsInto(dir)
		if err != nil {
			return err
		}
		if len(added) > 0 {
			fmt.Printf("Installed skills (%s) into %s\n", strings.Join(added, ", "), dir)
		}
	}
	return nil
}

func bootstrapLaunchAgent(ctx context.Context, home, binDest string, paths fleet.Paths, capturedPath string) error {
	plistPath := launchAgentPlistPath(home)
	var xdg *string
	if v, ok := os.LookupEnv("XDG_CONFIG_HOME"); ok && v != "" {
		xdg = &v
	}
	plist := renderLaunchAgentPlist(binDest, paths, capturedPath, home, xdg)
	if err := store.AtomicWrite(plistPath, []byte(plist)); err != nil {
		return fmt.Errorf("writing %s: %w", plistPath, err)
	}
	fmt.Printf("Wrote LaunchAgent: %s\n", plistPath)

	domain := fmt.Sprintf("gui/%d", os.Getuid())
	_ = exec.CommandContext(ctx, "/bin/launchctl", "bootout", domain, plistPath).Run()
	if err := runLaunchctl(ctx, "bootstrap", domain, plistPath); err != nil {
		return err
	}
	fmt.Printf("Started LaunchAgent: %s\n", launchdLabel)
	return waitForDaemonReady(paths)
}

func runLaunchctl(ctx context.Context, label string, extraArgs ...string) error {
	args := append([]string{label}, extraArgs...)
	out, err := exec.CommandContext(ctx, "/bin/launchctl", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("launchctl %s failed: %s", label, strings.TrimSpace(string(out)))
	}
	return nil
}

func runRestart(ctx context.Context, paths fleet.Paths) error {
	if runtime.GOOS != "darwin" {
		return errors.New("`fleet restart` manages the macOS LaunchAgent; restart your service manager directly")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("could not resolve home directory: %w", err)
	}
	plistPath := launchAgentPlistPath(home)
	if _, err := os.Stat(plistPath); err != nil {
		return fmt.Errorf("LaunchAgent not installed at %s (run `fleet install` first)", plistPath)
	}
	target := fmt.Sprintf("gui/%d/%s", os.Getuid(), launchdLabel)
	if err := runLaunchctl(ctx, "kickstart", "-k", target); err != nil {
		return err
	}
	if err := waitForDaemonReady(paths); err != nil {
		return err
	}
	fmt.Printf("Restarted %s (ready).\n", launchdLabel)
	return nil
}

func waitForDaemonReady(paths fleet.Paths) error {
	client := ipc.ForAdmin(paths)
	for i := 0; i < 120; i++ {
		var h api.HealthResponse
		if err := client.GetWithTimeout("/api/health", 2*time.Second, &h); err == nil {
			return nil
		}
		time.Sleep(125 * time.Millisecond)
	}
	return fmt.Errorf(
		"daemon did not respond at %s within 15s; inspect %s/daemon.stderr.log",
		paths.AdminSocket,
		paths.Home,
	)
}

type dataCleanupMode uint8

const (
	uninstallKeepData dataCleanupMode = iota
	uninstallPurgeData
)

func runUninstall(ctx context.Context, paths fleet.Paths, cleanup dataCleanupMode) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("could not resolve home directory: %w", err)
	}
	if runtime.GOOS == "darwin" {
		plistPath := launchAgentPlistPath(home)
		if _, err := os.Stat(plistPath); err == nil {
			domain := fmt.Sprintf("gui/%d", os.Getuid())
			_ = exec.CommandContext(ctx, "/bin/launchctl", "bootout", domain, plistPath).Run()
			if err := os.Remove(plistPath); err != nil {
				return err
			}
			fmt.Printf("Removed LaunchAgent: %s\n", plistPath)
		}
	}
	for _, dir := range detectSkillDirs(home) {
		removed, err := uninstallSkillsFrom(dir)
		if err != nil {
			return err
		}
		if len(removed) > 0 {
			fmt.Printf("Removed skills (%s) from %s\n", strings.Join(removed, ", "), dir)
		}
	}
	return removeBinaryAndData(home, paths, cleanup)
}

func removeBinaryAndData(home string, paths fleet.Paths, cleanup dataCleanupMode) error {
	binDest := defaultBinInstallPath(home)
	if _, err := os.Stat(binDest); err == nil {
		if err := os.Remove(binDest); err != nil {
			return err
		}
		fmt.Printf("Removed binary:   %s\n", binDest)
	}
	if cleanup == uninstallPurgeData {
		if _, err := os.Lstat(paths.Home); err == nil {
			if err := validatePurgeTarget(paths.Home, home); err != nil {
				return err
			}
			if err := os.RemoveAll(paths.Home); err != nil {
				return err
			}
			fmt.Printf("Purged data dir:  %s\n", paths.Home)
		}
	} else {
		fmt.Printf("Preserved data dir: %s (pass --purge to delete DB, config, and logs)\n", paths.Home)
	}
	return nil
}

func validatePurgeTarget(target, userHome string) error {
	trimmed := strings.TrimRight(target, "/")
	if trimmed == "" || trimmed == "/" {
		return errors.New("refusing to purge root directory")
	}
	info, err := os.Lstat(trimmed)
	if err != nil {
		return fmt.Errorf("inspecting purge target %s: %w", trimmed, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("refusing to purge symlink or non-directory %s", trimmed)
	}
	canonTarget, err := filepath.EvalSymlinks(trimmed)
	if err != nil {
		return fmt.Errorf("canonicalizing %s: %w", trimmed, err)
	}
	canonTarget = filepath.Clean(canonTarget)
	canonHome, err := filepath.EvalSymlinks(userHome)
	if err != nil {
		canonHome = filepath.Clean(userHome)
	}
	if canonTarget == "/" || canonHome == canonTarget || strings.HasPrefix(canonHome, canonTarget+string(os.PathSeparator)) {
		return fmt.Errorf("refusing to purge protected directory %s (home is %s)", canonTarget, canonHome)
	}
	markers := []string{"fleet.db", "config.toml", "daemon.lock", "web.token", "web.cookie", "agents", "memory"}
	hasMarker := false
	for _, m := range markers {
		if _, err := os.Stat(filepath.Join(canonTarget, m)); err == nil {
			hasMarker = true
			break
		}
	}
	if !hasMarker {
		return fmt.Errorf("refusing to purge %s: directory does not look like a FLEET_HOME (no fleet state markers found)", canonTarget)
	}
	return nil
}

type doctorVerbosity uint8

const (
	doctorSummary doctorVerbosity = iota
	doctorVerbose
)

func runDoctor(ctx context.Context, paths fleet.Paths, verbosity doctorVerbosity) ([]api.DoctorCheckItem, error) {
	var items []api.DoctorCheckItem
	if !ipc.IsAgentEnv() {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("could not resolve home directory: %w", err)
		}
		items = append(items, collectSkillChecks(home)...)
	}
	client := ipc.FromEnv(paths)
	var resp api.DoctorResponse
	if err := client.Get(ctx, "/api/doctor", &resp); err != nil {
		items = append(items, api.DoctorCheckItem{
			Name:   "daemon",
			OK:     false,
			Detail: err.Error(),
		})
		return items, nil //nolint:nilerr // doctor reports daemon connectivity failure as a failing check item
	}
	items = append(items, api.DoctorCheckItem{
		Name:   "daemon",
		OK:     true,
		Detail: "connected at " + client.SocketPath(),
	})
	pathDetail := resp.Path
	if verbosity != doctorVerbose {
		count := 0
		for _, p := range strings.Split(resp.Path, ":") {
			if p != "" {
				count++
			}
		}
		pathDetail = fmt.Sprintf("%d entries captured (pass --verbose to print)", count)
	}
	items = append(items, api.DoctorCheckItem{
		Name:   "daemon:PATH",
		OK:     resp.Path != "",
		Detail: pathDetail,
	})
	items = append(items, resp.Checks...)
	return items, nil
}

func collectSkillChecks(home string) []api.DoctorCheckItem {
	skillDirs := detectSkillDirs(home)
	if len(skillDirs) == 0 {
		return []api.DoctorCheckItem{{
			Name:   "skills",
			OK:     true,
			Detail: "no agent skill directories detected under ~",
		}}
	}
	out := make([]api.DoctorCheckItem, 0, len(skillDirs))
	for _, dir := range skillDirs {
		current := skillsAreCurrent(dir)
		detail := "outdated or missing (run `fleet skills`)"
		if current {
			detail = "up to date"
		}
		out = append(out, api.DoctorCheckItem{
			Name:   "skills:" + dir,
			OK:     current,
			Detail: detail,
		})
	}
	return out
}
