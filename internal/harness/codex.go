package harness

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/mbriggs/fleet/internal/fleet"
)

const codexFallbackLineCap = 12

type codexImpl struct{}

func (codexImpl) Kind() fleet.HarnessKind                 { return fleet.HarnessCodex }
func (codexImpl) BinaryName() string                      { return "codex" }
func (codexImpl) Capabilities() fleet.HarnessCapabilities { return fleet.HarnessCodex.Capabilities() }

func (codexImpl) BuildHeadless(spec RunSpec) CommandSpec {
	args := []string{"exec"}

	if spec.ResumeSessionID != nil {
		if valid, err := fleet.ValidateNativeSessionID(*spec.ResumeSessionID); err == nil {
			args = append(args, "resume", "--json")
			args = appendCodexCommonFlags(args, spec)
			args = append(args, valid, "-")
		} else {
			args = append(args, "--json", "-C", spec.Workdir)
			args = appendCodexCommonFlags(args, spec)
			args = append(args, "-")
		}
	} else {
		args = append(args, "--json", "-C", spec.Workdir)
		args = appendCodexCommonFlags(args, spec)
		args = append(args, "-")
	}

	payload := combinePrompt(spec)
	return CommandSpec{
		Program:          "codex",
		Args:             args,
		StdinPayload:     &payload,
		Env:              map[string]string{},
		InteractiveStdin: false,
	}
}

func appendCodexCommonFlags(args []string, spec RunSpec) []string {
	if spec.Model != nil {
		args = append(args, "--model", *spec.Model)
	}
	args = append(args, "--skip-git-repo-check")
	if spec.TrustProject {
		args = append(args, "--trust")
	}
	args = append(args, FilterExtraArgs(spec.ExtraArgs, spec.Permissions)...)

	switch spec.Permissions {
	case fleet.PermissionReadOnly:
		args = append(args, codexReadOnlySandbox(spec.AgentSocket)...)
		args = append(args, "-c", "approval_policy=never")
	case fleet.PermissionWorkspaceWrite:
		args = append(args,
			"-c", "sandbox_mode=workspace-write",
			"-c", "approval_policy=on-request",
			"-c", "approvals_reviewer=auto_review",
		)
	case fleet.PermissionFullAccess:
		args = append(args, "--dangerously-bypass-approvals-and-sandbox")
	}
	return args
}

// codexReadOnlySandbox keeps the filesystem read-only and the network closed except for
// Fleet's agent socket. network_proxy enforces that limit: without it, enabling the
// profile's network opens the internet and every local socket.
func codexReadOnlySandbox(agentSocket string) []string {
	if agentSocket == "" {
		return []string{"-c", "sandbox_mode=read-only"}
	}
	const profile = "permissions.fleet-read-only."
	return []string{
		"--enable", "network_proxy",
		"-c", `default_permissions="fleet-read-only"`,
		"-c", profile + `extends=":read-only"`,
		"-c", profile + "network.enabled=true",
		"-c", profile + "network.unix_sockets={" + strconv.Quote(agentSocket) + `="allow"}`,
	}
}

func (codexImpl) BuildInteractiveAttach(sessionID string) CommandSpec {
	args := []string{"resume"}
	if valid, err := fleet.ValidateNativeSessionID(sessionID); err == nil {
		args = append(args, valid)
	}
	return CommandSpec{
		Program: "codex",
		Args:    args,
		Env:     map[string]string{},
	}
}

func (codexImpl) NewParser(_ PriorUsage) OutputParser {
	return &codexParser{
		tail: newTailBuffer(codexFallbackLineCap),
	}
}

func (codexImpl) FormatApprovalResponse(_ ApprovalRequest, _ ApprovalDecision) (string, bool) {
	return "", false
}

// CodexConfigPath returns the active Codex config.toml path ($CODEX_HOME/config.toml or ~/.codex/config.toml).
func CodexConfigPath() string {
	if dir := strings.TrimSpace(os.Getenv("CODEX_HOME")); dir != "" {
		return filepath.Join(dir, "config.toml")
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, ".codex", "config.toml")
}

// CodexWorktreeInheritsTrust reports whether Codex should be passed --trust for a
// linked worktree whose parent repository is already trusted in Codex's config.toml.
// It returns false when workdir is already explicitly configured (trusted or untrusted),
// equals primaryRepo, or primaryRepo is not marked trusted.
func CodexWorktreeInheritsTrust(workdir, primaryRepo string) bool {
	return codexWorktreeInheritsTrustFromFile(CodexConfigPath(), workdir, primaryRepo)
}

type codexTrustConfig struct {
	Projects map[string]struct {
		TrustLevel string `toml:"trust_level"`
	} `toml:"projects"`
}

func codexWorktreeInheritsTrustFromFile(configPath, workdir, primaryRepo string) bool {
	if configPath == "" || strings.TrimSpace(workdir) == "" || strings.TrimSpace(primaryRepo) == "" {
		return false
	}
	workCanon := canonicalProjectPath(workdir)
	primaryCanon := canonicalProjectPath(primaryRepo)
	if workCanon == primaryCanon {
		return false
	}
	var cfg codexTrustConfig
	if _, err := toml.DecodeFile(configPath, &cfg); err != nil || len(cfg.Projects) == 0 {
		return false
	}
	levels := make(map[string]string, len(cfg.Projects))
	for rawPath, proj := range cfg.Projects {
		levels[canonicalProjectPath(rawPath)] = strings.ToLower(strings.TrimSpace(proj.TrustLevel))
	}
	if _, explicit := levels[workCanon]; explicit {
		return false
	}
	return levels[primaryCanon] == "trusted"
}

func canonicalProjectPath(p string) string {
	cleaned := filepath.Clean(strings.TrimSpace(p))
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return filepath.Clean(resolved)
	}
	return cleaned
}

type codexParser struct {
	tail              tailBuffer
	capturedSessionID bool
}

func (p *codexParser) ParseLine(line string) ParsedOutput {
	var root map[string]json.RawMessage
	if err := json.Unmarshal([]byte(line), &root); err != nil || root == nil {
		p.tail.pushTrimmed(line)
		return plainStdout(line)
	}

	var out ParsedOutput
	if !p.capturedSessionID {
		if rawID, ok := jsonString(root, "thread_id", "session_id"); ok {
			if valid, err := fleet.ValidateNativeSessionID(rawID); err == nil {
				p.capturedSessionID = true
				out.SessionID = &valid
			}
		}
	}

	typ, _ := jsonString(root, "type")
	switch typ {
	case "item.completed":
		p.parseItem(root, &out)
	case "turn.completed":
		parseCodexTurnUsage(root, &out)
	case "error":
		parseCodexTopError(root, &out)
	case "turn.failed":
		parseCodexTurnFailed(root, &out)
	}
	return out
}

func (p *codexParser) FallbackSummary() *string {
	return p.tail.join()
}

func (p *codexParser) parseItem(root map[string]json.RawMessage, out *ParsedOutput) {
	rawItem, ok := root["item"]
	if !ok {
		return
	}
	var item map[string]json.RawMessage
	if err := json.Unmarshal(rawItem, &item); err != nil || item == nil {
		return
	}
	itemType, _ := jsonString(item, "type")
	switch itemType {
	case "agent_message":
		if text, ok := jsonString(item, "text"); ok {
			if trimmed := strings.TrimSpace(text); trimmed != "" {
				p.tail.pushTrimmed(trimmed)
				out.FinalSummary = &trimmed
				out.Events = append(out.Events, fleet.SessionEventKind{
					Kind: fleet.EventAssistant,
					Text: trimmed,
				})
			}
		}
	case "command_execution":
		if cmd, ok := jsonString(item, "command"); ok {
			var idPtr *string
			if id, ok := jsonString(item, "id"); ok {
				idPtr = &id
			}
			inp, _ := json.Marshal(map[string]string{"command": cmd})
			out.Events = append(out.Events, fleet.SessionEventKind{
				Kind:  fleet.EventTool,
				ID:    idPtr,
				Name:  "Bash",
				Input: inp,
			})
		}
	case "error":
		if msg, ok := jsonString(item, "message"); ok {
			if trimmed := strings.TrimSpace(msg); trimmed != "" {
				out.ErrorMessage = &trimmed
			}
			out.Events = append(out.Events, fleet.SessionEventKind{
				Kind: fleet.EventWarning,
				Text: msg,
			})
		}
	default:
		if text, ok := jsonString(item, "text"); ok {
			p.tail.pushTrimmed(text)
			out.Events = append(out.Events, fleet.SessionEventKind{
				Kind: fleet.EventStdout,
				Text: text,
			})
		}
	}
}

func parseCodexTurnUsage(root map[string]json.RawMessage, out *ParsedOutput) {
	out.UsageDelta.Turns = 1
	out.TurnCompleted = true
	rawUsage, ok := root["usage"]
	if !ok {
		return
	}
	var usage map[string]json.RawMessage
	if err := json.Unmarshal(rawUsage, &usage); err != nil || usage == nil {
		return
	}
	baseIn, _ := jsonInt64(usage, "input_tokens")
	cacheWrite, _ := jsonInt64(usage, "cache_write_input_tokens")
	baseOut, _ := jsonInt64(usage, "output_tokens")
	reasoning, _ := jsonInt64(usage, "reasoning_output_tokens")
	out.UsageDelta.InputTokens = max(baseIn, 0) + max(cacheWrite, 0)
	out.UsageDelta.OutputTokens = max(baseOut, 0) + max(reasoning, 0)
}

func parseCodexTopError(root map[string]json.RawMessage, out *ParsedOutput) {
	msg, ok := jsonString(root, "message")
	if !ok {
		return
	}
	trimmed := strings.TrimSpace(msg)
	if trimmed == "" {
		return
	}
	out.ErrorMessage = &trimmed
	out.Events = append(out.Events, fleet.SessionEventKind{
		Kind: fleet.EventError,
		Text: trimmed,
	})
}

func parseCodexTurnFailed(root map[string]json.RawMessage, out *ParsedOutput) {
	rawErr, ok := root["error"]
	if !ok {
		return
	}
	var errObj map[string]json.RawMessage
	if err := json.Unmarshal(rawErr, &errObj); err != nil || errObj == nil {
		return
	}
	parseCodexTopError(errObj, out)
}
