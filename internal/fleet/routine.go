package fleet

import (
	"fmt"
	"path/filepath"
	"strings"
)

// RoutineMeta is the YAML frontmatter of agents/<agent>/routines/<routine>.md.
type RoutineMeta struct {
	Name           RoutineID            `yaml:"name" json:"name"`
	Description    string               `yaml:"description" json:"description"`
	Schedule       *string              `yaml:"schedule,omitempty" json:"schedule"`
	Delivery       *DeliveryPolicy      `yaml:"delivery,omitempty" json:"delivery"`
	Permissions    *PermissionMode      `yaml:"permissions,omitempty" json:"permissions"`
	Memory         *MemoryAccess        `yaml:"memory,omitempty" json:"memory,omitempty"`
	Model          *string              `yaml:"model,omitempty" json:"model"`
	Effort         *string              `yaml:"effort,omitempty" json:"effort"`
	Overlap        OverlapPolicy        `yaml:"overlap" json:"overlap"`
	MissedSchedule MissedSchedulePolicy `yaml:"missed_schedule" json:"missed_schedule"`
	Notify         *NotifyPolicy        `yaml:"notify,omitempty" json:"notify"`
	PreCheck       *string              `yaml:"pre_check,omitempty" json:"pre_check"`
}

func DefaultRoutineMeta() RoutineMeta {
	return RoutineMeta{
		Overlap:        OverlapSkip,
		MissedSchedule: MissedCoalesce,
	}
}

func (m RoutineMeta) Validate() error {
	if _, err := ParseRoutineID(string(m.Name)); err != nil {
		return err
	}
	if m.Schedule != nil && strings.TrimSpace(*m.Schedule) != "" {
		if err := ValidateCron(*m.Schedule); err != nil {
			return err
		}
	}
	if err := validateOptToken("model", m.Model); err != nil {
		return err
	}
	if err := validateOptToken("effort", m.Effort); err != nil {
		return err
	}
	return nil
}

// RoutineDef is a parsed agents/<agent>/routines/<routine>.md file.
type RoutineDef struct {
	Meta         RoutineMeta `json:"meta"`
	Instructions string      `json:"instructions"`
	SourcePath   string      `json:"source_path"`
}

// RoutineTemplate selects a built-in template for `fleet routine init`.
type RoutineTemplate string

const (
	RoutineTemplateDefault      RoutineTemplate = "default"
	RoutineTemplateIssueTriage  RoutineTemplate = "issue-triage"
	RoutineTemplatePerfMonitor  RoutineTemplate = "perf-monitor"
	RoutineTemplateInfraMonitor RoutineTemplate = "infra-monitor"
	RoutineTemplateRetro        RoutineTemplate = "retro"
	RoutineTemplatePatrol       RoutineTemplate = "patrol"
)

func ParseRoutineTemplate(raw string) (RoutineTemplate, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "default", "basic":
		return RoutineTemplateDefault, nil
	case "issue-triage", "triage":
		return RoutineTemplateIssueTriage, nil
	case "perf-monitor", "perf":
		return RoutineTemplatePerfMonitor, nil
	case "infra-monitor", "infra":
		return RoutineTemplateInfraMonitor, nil
	case "retro", "retrospective":
		return RoutineTemplateRetro, nil
	case "patrol", "watchdog", "health":
		return RoutineTemplatePatrol, nil
	default:
		return "", InvalidInput(fmt.Sprintf("unknown routine template '%s'", raw))
	}
}

// ValidateRoutineMutation enforces permission clamping and read-only pre_check restrictions.
func ValidateRoutineMutation(caller Caller, parent AgentMeta, routine RoutineDef, existing *RoutineDef) error {
	if err := caller.Validate(); err != nil {
		return err
	}
	if err := routine.Meta.Validate(); err != nil {
		return err
	}
	if routine.Meta.Permissions != nil && permissionRank(*routine.Meta.Permissions) > permissionRank(parent.Permissions) {
		return Forbidden(fmt.Sprintf(
			"routine '%s' cannot request permissions higher than parent agent '%s'",
			routine.Meta.Name, parent.Name,
		))
	}
	if caller.IsAgent() && parent.Permissions == PermissionReadOnly {
		var existingPre string
		hasExisting := false
		if existing != nil && existing.Meta.PreCheck != nil {
			existingPre = *existing.Meta.PreCheck
			hasExisting = true
		}
		if routine.Meta.PreCheck != nil && (!hasExisting || *routine.Meta.PreCheck != existingPre) {
			return Forbidden("read-only agents cannot set pre_check shell commands on routines")
		}
	}
	return nil
}

// ParseRoutineMarkdown parses agents/<agent>/routines/<routine>.md and checks filename stem.
func ParseRoutineMarkdown(raw, sourcePath string) (RoutineDef, error) {
	meta := DefaultRoutineMeta()
	instructions, err := ParseFrontmatter(raw, sourcePath, "routine", &meta)
	if err != nil {
		return RoutineDef{}, err
	}
	if err := meta.Validate(); err != nil {
		return RoutineDef{}, err
	}
	base := filepath.Base(sourcePath)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	if stem != string(meta.Name) {
		return RoutineDef{}, ConfigErr(fmt.Sprintf(
			"%s: filename stem '%s' does not match frontmatter name '%s'",
			sourcePath, stem, meta.Name,
		))
	}
	return RoutineDef{
		Meta:         meta,
		Instructions: instructions,
		SourcePath:   sourcePath,
	}, nil
}

// RenderRoutineMarkdown renders a RoutineDef into deterministic YAML frontmatter + Markdown.
func RenderRoutineMarkdown(routine RoutineDef) (string, error) {
	if err := routine.Meta.Validate(); err != nil {
		return "", err
	}
	return RenderFrontmatter(routine.Meta, routine.Instructions, "routine")
}

// BuildTemplateRoutine builds a draft RoutineDef from a built-in template.
func BuildTemplateRoutine(name RoutineID, tpl RoutineTemplate, schedule, description *string, routinesDir string) RoutineDef {
	meta := DefaultRoutineMeta()
	meta.Name = name
	if description != nil {
		meta.Description = *description
	}
	meta.Schedule = schedule

	strPtr := func(s string) *string { return &s }
	delivPtr := func(d DeliveryPolicy) *DeliveryPolicy { return &d }
	permPtr := func(p PermissionMode) *PermissionMode { return &p }
	notifyPtr := func(n NotifyPolicy) *NotifyPolicy { return &n }

	var instructions string
	switch tpl {
	case RoutineTemplateIssueTriage:
		if meta.Description == "" {
			meta.Description = "Triage new GitHub issues and implement decision-free fixes"
		}
		if meta.Schedule == nil {
			meta.Schedule = strPtr("0 */4 * * *")
		}
		meta.Delivery = delivPtr(DeliveryPR)
		meta.Notify = notifyPtr(NotifyQuiet)
		instructions = "Inspect newly opened GitHub issues in this repository.\n\n" +
			"- For clear, decision-free fixes, implement in the isolated lane and open a PR.\n" +
			"- Call `fleet ask` before changing public APIs or making product tradeoffs.\n" +
			"- Record triaged issue IDs with `fleet memory append \"<note>\" --agent`."
	case RoutineTemplatePerfMonitor:
		if meta.Description == "" {
			meta.Description = "Monitor performance metrics and flag regressions"
		}
		if meta.Schedule == nil {
			meta.Schedule = strPtr("0 7 * * *")
		}
		meta.Permissions = permPtr(PermissionReadOnly)
		meta.Delivery = delivPtr(DeliveryReport)
		meta.Notify = notifyPtr(NotifyQuiet)
		instructions = "Run the repository's benchmark or performance checks and record key numbers with\n" +
			"`fleet metric record <name> <value> --unit <unit>`.\n\n" +
			"Stay quiet when metrics are within baseline; call `fleet notify` on regressions."
	case RoutineTemplateInfraMonitor:
		if meta.Description == "" {
			meta.Description = "Check infrastructure health and surface actionable issues"
		}
		if meta.Schedule == nil {
			meta.Schedule = strPtr("0 */6 * * *")
		}
		meta.Permissions = permPtr(PermissionReadOnly)
		meta.Delivery = delivPtr(DeliveryReport)
		meta.Notify = notifyPtr(NotifyQuiet)
		instructions = "Inspect system and service health.\n\n" +
			"Record telemetry with `fleet metric record` and an independent `fleet report coverage` for each subsystem. Notify only on actionable changes."
	case RoutineTemplateRetro:
		if meta.Description == "" {
			meta.Description = "Weekly retrospective analyzing recent fleet sessions and curating memory"
		}
		if meta.Schedule == nil {
			meta.Schedule = strPtr("0 10 * * SUN")
		}
		meta.Permissions = permPtr(PermissionReadOnly)
		meta.Delivery = delivPtr(DeliveryReport)
		meta.Notify = notifyPtr(NotifyQuiet)
		instructions = "Review recent sessions, fleet work --json, answered questions, and memory files across agents. Compare reported deliveries with merged PRs, flag aging blockers and coverage gaps, and reconcile resolved work with the owning agent.\n\n" +
			"1. Identify recurring failures, timeouts, noisy alerts, and guardrail outliers, and propose\n" +
			"   concrete improvements to agent instructions or pre-checks.\n" +
			"2. Curate durable memory (`fleet memory list`, `fleet memory show <path>`): compact oversized\n" +
			"   or stale notes in `MEMORY.md` and `agents/*.md` with `fleet memory write <path> --stdin`,\n" +
			"   removing superseded entries while preserving active cursors, preferences, and lessons.\n" +
			"3. Notify only with actionable proposals or meaningful memory cleanup."
	case RoutineTemplatePatrol:
		if meta.Description == "" {
			meta.Description = "Scheduled fleet health check across all agents, sessions, and notifications"
		}
		if meta.Schedule == nil {
			meta.Schedule = strPtr("0 */4 * * *")
		}
		meta.Delivery = delivPtr(DeliveryReport)
		meta.Notify = notifyPtr(NotifyQuiet)
		instructions = "Check fleet health across all agents, routines, and daemon subsystems.\n\n" +
			"1. Inspect `fleet work --json`, `fleet status --json`, `fleet doctor --json`,\n" +
			"   `fleet routine list --all --json`, `fleet notifications --since 24h --json`,\n" +
			"   `fleet sessions --json`, and `fleet questions --pending --json`.\n" +
			"2. Check `fleet notifications` first so you see what the daemon already reported\n" +
			"   deterministically—do not repeat raw alerts; add root cause, cross-agent correlation,\n" +
			"   or follow-up if an outbound delivery failed (`delivery_status: failed`).\n" +
			"3. Take safe, reversible automatic actions when clearly warranted and tell the operator:\n" +
			"   - Pause a flapping or repeatedly broken routine (`fleet pause <agent:routine>`).\n" +
			"   - Schedule one delayed retry for an obvious transient error (`fleet schedule add`),\n" +
			"     recording it with `fleet memory append \"<note>\" --agent` so you never retry-loop.\n" +
			"4. Always use `fleet ask` before unpausing circuit-tripped routines, changing guardrails,\n" +
			"   editing routine instructions, or cancelling live sessions.\n" +
			"5. Stay quiet when everything is healthy; call `fleet notify --stdin <<'EOF'` only for\n" +
			"   actionable findings or actions you took (lead with a bold headline, then short `-`\n" +
			"   bullets for cause, impact, and next steps), and note open issues in memory to avoid repeat pings."
	default:
		if meta.Description == "" {
			meta.Description = "Recurring workspace routine"
		}
		instructions = "Describe what this routine checks or automates.\n\n" +
			"Stay quiet on healthy no-ops. Use `fleet ask` if human judgment is required."
	}

	return RoutineDef{
		Meta:         meta,
		Instructions: instructions,
		SourcePath:   filepath.Join(routinesDir, string(name)+".md"),
	}
}
