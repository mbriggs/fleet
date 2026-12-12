package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mbriggs/fleet/internal/api"
	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/harness"
	"github.com/mbriggs/fleet/internal/ipc"
	"github.com/mbriggs/fleet/internal/store"
	"github.com/spf13/cobra"
)

const noOptSentinel = "__fleet_no_opt__"

func enc(s string) string {
	return url.PathEscape(s)
}

func encQuery(s string) string {
	return url.QueryEscape(s)
}

func printJSON(val any) error {
	raw, err := json.MarshalIndent(val, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(raw))
	return nil
}

func cmdCtx(cmd *cobra.Command) context.Context {
	if cmd != nil && cmd.Context() != nil {
		return cmd.Context()
	}
	return context.Background()
}

func bindAgentAndJobFlag(cmd *cobra.Command, dst *string, usage string) {
	cmd.Flags().StringVar(dst, "agent", "", usage)
	cmd.Flags().StringVar(dst, "job", "", usage)
	_ = cmd.Flags().MarkHidden("job")
}

// --- status ---

func newStatusCmd(client *ipc.Client) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show daemon status, dashboard URL, and active counts",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var h api.HealthResponse
			if err := client.Get(cmdCtx(cmd), "/api/health", &h); err != nil {
				return err
			}
			if asJSON {
				return printJSON(h)
			}
			fmt.Printf("fleet v%s (running · uptime %s)\n", h.Version, formatUptime(h.UptimeSecs))
			fmt.Printf("  dashboard:  %s\n", h.DashboardURL)
			fmt.Printf("  agents:     %d\n", h.AgentsCount)
			fmt.Printf("  running:    %d\n", h.RunningSessions)
			fmt.Printf("  parked:     %d\n", h.ParkedSessions)
			fmt.Printf("  questions:  %d\n", h.PendingQuestions)
			fmt.Printf("  telegram:   %s\n", formatTelegramHealth(h.Telegram))
			if h.TrippedCircuits > 0 || h.FailedNotifications > 0 {
				fmt.Printf("  alerts:     %d tripped · %d failed deliver(ies)\n", h.TrippedCircuits, h.FailedNotifications)
			}
			if h.OpsWatchdog != nil && h.OpsWatchdog.ConsecutiveAlerts > 0 {
				reason := "ops overdue"
				if h.OpsWatchdog.LastReason != nil && *h.OpsWatchdog.LastReason != "" {
					reason = *h.OpsWatchdog.LastReason
				}
				fmt.Printf("  watchdog:   ALERT #%d (%s)\n", h.OpsWatchdog.ConsecutiveAlerts, reason)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func formatUptime(secs uint64) string {
	switch {
	case secs < 60:
		return fmt.Sprintf("%ds", secs)
	case secs < 3600:
		return fmt.Sprintf("%dm", secs/60)
	case secs < 86400:
		return fmt.Sprintf("%dh %dm", secs/3600, (secs%3600)/60)
	default:
		return fmt.Sprintf("%dd %dh", secs/86400, (secs%86400)/3600)
	}
}

func formatTelegramHealth(tg fleet.TelegramHealthState) string {
	switch tg.State {
	case "disabled", "":
		return "disabled"
	case "connected":
		if tg.FailedDeliveries == 0 {
			return "connected"
		}
		return fmt.Sprintf("connected (%d failed deliver(ies))", tg.FailedDeliveries)
	case "degraded":
		return fmt.Sprintf("DEGRADED (%d failed): %s", tg.FailedDeliveries, tg.LastError)
	default:
		return string(tg.State)
	}
}

// --- notifications ---

func newNotificationsCmd(client *ipc.Client) *cobra.Command {
	var agent, since string
	var limit int
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "notifications",
		Short: "List persisted notifications (deterministic daemon alerts and agent notices)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			parts := []string{fmt.Sprintf("limit=%d", limit)}
			if agent != "" {
				parts = append(parts, "agent="+encQuery(agent))
			}
			if since != "" {
				ts, err := parseSinceParam(since, time.Now().UTC())
				if err != nil {
					return err
				}
				parts = append(parts, "since="+encQuery(ts.Format(time.RFC3339)))
			}
			var items []api.NotificationDTO
			if err := client.Get(cmdCtx(cmd), "/api/notifications?"+strings.Join(parts, "&"), &items); err != nil {
				return err
			}
			if asJSON {
				return printJSON(items)
			}
			if len(items) == 0 {
				fmt.Println("No notifications.")
				return nil
			}
			for _, n := range items {
				who := "fleet"
				if n.AgentID != nil {
					who = n.AgentID.String()
				}
				errTag := ""
				if n.DeliveryError != nil && *n.DeliveryError != "" {
					errTag = " (" + *n.DeliveryError + ")"
				}
				fmt.Printf("%s  %-8s  %-10s  %-12s  %s%s\n",
					n.CreatedAt.Time.UTC().Format("2006-01-02 15:04"),
					n.Source,
					n.DeliveryStatus,
					who,
					strings.ReplaceAll(n.Body, "\n", " "),
					errTag,
				)
			}
			return nil
		},
	}
	bindAgentAndJobFlag(cmd, &agent, "Filter by agent name")
	cmd.Flags().StringVar(&since, "since", "", "RFC3339 timestamp or duration (e.g. 24h)")
	cmd.Flags().IntVar(&limit, "limit", 30, "Maximum notifications to show")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func parseSinceParam(raw string, now time.Time) (time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	if parsed, err := fleet.ParseTimestamp(trimmed); err == nil {
		return parsed.Time.UTC(), nil
	}
	secs, err := fleet.ParseDurationSecs(trimmed)
	if err != nil {
		return time.Time{}, err
	}
	if secs > uint64(100*365*86400) {
		return time.Time{}, fmt.Errorf("duration '%s' is out of range", raw)
	}
	return now.UTC().Add(-time.Duration(secs) * time.Second), nil
}

// --- open ---

func newOpenCmd(client *ipc.Client, paths fleet.Paths) *cobra.Command {
	return &cobra.Command{
		Use:   "open",
		Short: "Open the authenticated web dashboard in the default browser",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := requireOperatorLocal(); err != nil {
				return err
			}
			dashURL, err := buildAuthenticatedDashboardURL(cmdCtx(cmd), client, paths)
			if err != nil {
				return err
			}
			if runtime.GOOS == "darwin" {
				if err := exec.CommandContext(cmdCtx(cmd), "/usr/bin/open", dashURL).Run(); err != nil {
					return fmt.Errorf("failed to launch default browser for fleet dashboard: %w", err)
				}
			} else {
				fmt.Println(dashURL)
			}
			return nil
		},
	}
}

func buildAuthenticatedDashboardURL(ctx context.Context, client *ipc.Client, paths fleet.Paths) (string, error) {
	cfg, err := store.LoadConfig(paths.ConfigFile)
	if err != nil {
		return "", err
	}
	if err := cfg.ValidateBindHost(); err != nil {
		return "", err
	}
	if !fleet.IsLoopbackHost(cfg.BindHost) {
		return "", fmt.Errorf("refusing to open plaintext HTTP auth URL for non-loopback bind_host '%s'", cfg.BindHost)
	}
	port := paths.EffectivePort(cfg)
	urlHost := fleet.FormatURLHost(cfg.BindHost)

	var nonceResp api.AuthNonceResponse
	if err := client.PostEmpty(ctx, "/api/auth/nonce", &nonceResp); err == nil && nonceResp.Nonce != "" {
		return fmt.Sprintf("http://%s:%d/auth?nonce=%s", urlHost, port, encQuery(nonceResp.Nonce)), nil
	}
	token, err := store.LoadOrCreateWebToken(paths.WebTokenPath)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("http://%s:%d/auth?token=%s", urlHost, port, encQuery(token)), nil
}

// --- agent (alias: job) ---

func newAgentCmd(client *ipc.Client) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "agent",
		Aliases: []string{"job"},
		Short:   "Manage agents (agents/<name>/agent.md)",
	}
	cmd.AddCommand(
		newAgentListCmd(client),
		newAgentInitCmd(client),
		newAgentShowCmd(client),
		newAgentCalibrateCmd(client),
		newAgentDeleteCmd(client),
	)
	return cmd
}

func formatAgentState(a api.AgentSummaryDTO) string {
	switch {
	case a.Paused:
		return "paused"
	case a.CircuitTripped:
		return "tripped"
	case a.Running > 0:
		return "running"
	default:
		return "idle"
	}
}

func newAgentListCmd(client *ipc.Client) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List configured agents",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var agents []api.AgentSummaryDTO
			if err := client.Get(cmdCtx(cmd), "/api/agents", &agents); err != nil {
				return err
			}
			if asJSON {
				return printJSON(agents)
			}
			for _, a := range agents {
				routineTag := ""
				if len(a.Routines) > 0 {
					names := make([]string, len(a.Routines))
					for i, r := range a.Routines {
						names[i] = r.Name.String()
					}
					routineTag = " [routines: " + strings.Join(names, ", ") + "]"
				}
				fmt.Printf("%-20s %-10s %-8s %-10s %s%s\n",
					a.Name,
					strings.ToLower(string(a.Kind)),
					a.Harness,
					formatAgentState(a),
					a.Description,
					routineTag,
				)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func newAgentInitCmd(client *ipc.Client) *cobra.Command {
	var tpl, harnessStr, repo, desc, ws, delivery string
	cmd := &cobra.Command{
		Use:   "init <name>",
		Short: "Create a new agent",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			req, err := buildCreateAgentRequest(args[0], tpl, optStr(harnessStr), optStr(repo), optStr(desc), optStr(ws), optStr(delivery))
			if err != nil {
				return err
			}
			var created api.AgentSummaryDTO
			if err := client.Post(cmdCtx(cmd), "/api/agents", req, &created); err != nil {
				return err
			}
			fmt.Printf("Created agent '%s'\n", created.Name)
			return nil
		},
	}
	cmd.Flags().StringVar(&tpl, "template", "workspace", "Agent template (workspace, ops)")
	cmd.Flags().StringVar(&harnessStr, "harness", "", "Harness (claude, codex, agy, script)")
	cmd.Flags().StringVar(&repo, "repo", "", "Repository path")
	cmd.Flags().StringVar(&desc, "description", "", "Agent description")
	cmd.Flags().StringVar(&ws, "workspace", "", "Workspace policy (auto, lane, main, readonly)")
	cmd.Flags().StringVar(&delivery, "delivery", "", "Delivery policy (report, pr, push)")
	return cmd
}

func buildCreateAgentRequest(name, tpl string, harnessStr, repo, desc, ws, delivery *string) (api.CreateAgentRequest, error) {
	id, err := fleet.ParseAgentID(name)
	if err != nil {
		return api.CreateAgentRequest{}, err
	}
	parsedTpl, err := fleet.ParseAgentTemplate(tpl)
	if err != nil {
		return api.CreateAgentRequest{}, err
	}
	req := api.CreateAgentRequest{
		Name:        id,
		Template:    parsedTpl,
		Repo:        repo,
		Description: desc,
	}
	if harnessStr != nil {
		h, err := fleet.ParseHarnessKind(*harnessStr)
		if err != nil {
			return api.CreateAgentRequest{}, err
		}
		req.Harness = &h
	}
	if ws != nil {
		w, err := fleet.ParseWorkspacePolicy(*ws)
		if err != nil {
			return api.CreateAgentRequest{}, err
		}
		req.Workspace = &w
	}
	if delivery != nil {
		d, err := fleet.ParseDeliveryPolicy(*delivery)
		if err != nil {
			return api.CreateAgentRequest{}, err
		}
		req.Delivery = &d
	}
	return req, nil
}

func newAgentShowCmd(client *ipc.Client) *cobra.Command {
	return &cobra.Command{
		Use:   "show <name>",
		Short: "Print raw Markdown source of an agent",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var src api.AgentSourceResponse
			if err := client.Get(cmdCtx(cmd), "/api/agents/"+enc(args[0])+"/source", &src); err != nil {
				return err
			}
			fmt.Println(src.Content)
			return nil
		},
	}
}

func newAgentCalibrateCmd(client *ipc.Client) *cobra.Command {
	var apply, asJSON bool
	cmd := &cobra.Command{
		Use:   "calibrate <name>",
		Short: "Suggest or apply guardrails from completed sessions",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			suffix := "calibrate"
			tag := " (dry run)"
			if apply {
				suffix = "calibrate/apply"
				tag = " (applied)"
			}
			var sug fleet.CalibrationSuggestion
			if err := client.PostEmpty(cmdCtx(cmd), "/api/agents/"+enc(args[0])+"/"+suffix, &sug); err != nil {
				return err
			}
			if asJSON {
				return printJSON(sug)
			}
			turns := "None"
			if sug.Suggested.MaxTurns != nil {
				turns = fmt.Sprintf("Some(%d)", *sug.Suggested.MaxTurns)
			}
			budget := "None"
			if sug.Suggested.MaxBudgetUSD != nil {
				budget = fmt.Sprintf("Some(%g)", *sug.Suggested.MaxBudgetUSD)
			}
			fmt.Printf("Calibration for '%s' (%d completed sessions): timeout=%ds, turns=%s, budget=%s%s\n",
				sug.AgentID, sug.SampleSessions, sug.Suggested.TimeoutSecs, turns, budget, tag)
			return nil
		},
	}
	cmd.Flags().BoolVar(&apply, "apply", false, "Apply suggested guardrails to agent.md")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func newAgentDeleteCmd(client *ipc.Client) *cobra.Command {
	return &cobra.Command{
		Use:   "delete <name>",
		Short: "Delete an agent",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var discard json.RawMessage
			if err := client.Delete(cmdCtx(cmd), "/api/agents/"+enc(args[0]), &discard); err != nil {
				return err
			}
			fmt.Printf("Deleted '%s'.\n", args[0])
			return nil
		},
	}
}

// --- routine ---

func newRoutineCmd(client *ipc.Client) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "routine",
		Short: "Manage named routines owned by an agent (agents/<name>/routines/<routine>.md)",
	}
	cmd.AddCommand(
		newRoutineListCmd(client),
		newRoutineInitCmd(client),
		newRoutineShowCmd(client),
		newRoutineEditCmd(client),
		newRoutineDeleteCmd(client),
	)
	return cmd
}

func newRoutineListCmd(client *ipc.Client) *cobra.Command {
	var all, asJSON bool
	cmd := &cobra.Command{
		Use:   "list [agent]",
		Short: "List routines (omit agent inside a session to list your own; pass --all for all)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if all && len(args) > 0 {
				return errors.New("--all cannot be combined with an agent argument")
			}
			var argAgent *string
			if len(args) > 0 {
				argAgent = &args[0]
			}
			envAgent := strings.TrimSpace(os.Getenv("FLEET_AGENT_ID"))
			target := resolveRoutineListAgent(all, argAgent, envAgent)
			if target != "" {
				aid, err := fleet.ParseAgentID(target)
				if err != nil {
					return err
				}
				var routines []api.RoutineSummaryDTO
				if err := client.Get(cmdCtx(cmd), "/api/agents/"+enc(aid.String())+"/routines", &routines); err != nil {
					return err
				}
				if asJSON {
					return printJSON(routines)
				}
				for _, r := range routines {
					printRoutineRow(aid, r)
				}
				return nil
			}
			var agents []api.AgentSummaryDTO
			if err := client.Get(cmdCtx(cmd), "/api/agents", &agents); err != nil {
				return err
			}
			if asJSON {
				type row struct {
					AgentID fleet.AgentID         `json:"agent_id"`
					Routine api.RoutineSummaryDTO `json:"routine"`
				}
				rows := make([]row, 0)
				for _, a := range agents {
					for _, r := range a.Routines {
						rows = append(rows, row{AgentID: a.Name, Routine: r})
					}
				}
				return printJSON(rows)
			}
			for _, a := range agents {
				for _, r := range a.Routines {
					printRoutineRow(a.Name, r)
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "List routines across all agents")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func resolveRoutineListAgent(all bool, argAgent *string, envAgent string) string {
	if all {
		return ""
	}
	if argAgent != nil {
		return *argAgent
	}
	return strings.TrimSpace(envAgent)
}

func formatRoutineState(r api.RoutineSummaryDTO) string {
	switch {
	case r.CircuitTripped:
		return "tripped"
	case r.Paused:
		return "paused"
	case r.Schedule != nil:
		return "active"
	default:
		return "manual"
	}
}

func printRoutineRow(agentID fleet.AgentID, r api.RoutineSummaryDTO) {
	sched := "manual"
	if r.Schedule != nil && *r.Schedule != "" {
		sched = *r.Schedule
	}
	fmt.Printf("%-24s %-16s %-10s %s\n",
		fmt.Sprintf("%s:%s", agentID, r.Name),
		sched,
		formatRoutineState(r),
		r.Description,
	)
}

func newRoutineInitCmd(client *ipc.Client) *cobra.Command {
	var tpl, schedule, desc, instructions string
	var instructionsStdin bool
	cmd := &cobra.Command{
		Use:   "init <target>",
		Short: "Create a routine (<agent>:<routine>, or <routine> inside an active session)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			agentID, routineID, err := resolveRoutineTarget(args[0])
			if err != nil {
				return err
			}
			var resolvedInstr *string
			if instructionsStdin {
				s, err := readStdinText("routine instructions", 256*1024)
				if err != nil {
					return err
				}
				resolvedInstr = &s
			} else if cmd.Flags().Changed("instructions") {
				resolvedInstr = &instructions
			}
			parsedTpl, err := fleet.ParseRoutineTemplate(tpl)
			if err != nil {
				return err
			}
			req := api.CreateRoutineRequest{
				Name:         routineID,
				Template:     parsedTpl,
				Schedule:     optStr(schedule),
				Description:  optStr(desc),
				Instructions: resolvedInstr,
			}
			var created api.RoutineSummaryDTO
			if err := client.Post(cmdCtx(cmd), "/api/agents/"+enc(agentID.String())+"/routines", req, &created); err != nil {
				return err
			}
			fmt.Printf("Created routine '%s:%s'\n", agentID, created.Name)
			return nil
		},
	}
	cmd.Flags().StringVar(&tpl, "template", "default", "Routine template (default, patrol)")
	cmd.Flags().StringVar(&schedule, "schedule", "", "5-field cron schedule")
	cmd.Flags().StringVar(&desc, "description", "", "Routine description")
	cmd.Flags().StringVar(&instructions, "instructions", "", "Routine instructions body")
	cmd.Flags().BoolVar(&instructionsStdin, "instructions-stdin", false, "Read routine instructions from stdin")
	return cmd
}

func newRoutineShowCmd(client *ipc.Client) *cobra.Command {
	return &cobra.Command{
		Use:   "show <target>",
		Short: "Print raw Markdown source of a routine",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			agentID, routineID, err := resolveRoutineTarget(args[0])
			if err != nil {
				return err
			}
			var src api.RoutineSourceResponse
			if err := client.Get(cmdCtx(cmd), "/api/agents/"+enc(agentID.String())+"/routines/"+enc(routineID.String())+"/source", &src); err != nil {
				return err
			}
			fmt.Println(src.Content)
			return nil
		},
	}
}

func newRoutineEditCmd(client *ipc.Client) *cobra.Command {
	var useStdin bool
	var filePath string
	cmd := &cobra.Command{
		Use:   "edit <target>",
		Short: "Replace a routine's raw Markdown source from --stdin or --file",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			agentID, routineID, err := resolveRoutineTarget(args[0])
			if err != nil {
				return err
			}
			var content string
			switch {
			case useStdin:
				content, err = readStdinText("routine Markdown source", 256*1024)
				if err != nil {
					return err
				}
			case filePath != "":
				raw, err := os.ReadFile(filePath)
				if err != nil {
					return fmt.Errorf("reading routine source from '%s': %w", filePath, err)
				}
				content = string(raw)
			default:
				return errors.New("pass --stdin or --file <path> to update routine source")
			}
			var discard json.RawMessage
			if err := client.Put(
				cmdCtx(cmd),
				"/api/agents/"+enc(agentID.String())+"/routines/"+enc(routineID.String())+"/source",
				api.UpdateRoutineSourceRequest{Content: content},
				&discard,
			); err != nil {
				return err
			}
			fmt.Printf("Updated routine '%s:%s'.\n", agentID, routineID)
			return nil
		},
	}
	cmd.Flags().BoolVar(&useStdin, "stdin", false, "Read updated Markdown source from stdin")
	cmd.Flags().StringVar(&filePath, "file", "", "Read updated Markdown source from a file")
	return cmd
}

func newRoutineDeleteCmd(client *ipc.Client) *cobra.Command {
	return &cobra.Command{
		Use:   "delete <target>",
		Short: "Delete a routine",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			agentID, routineID, err := resolveRoutineTarget(args[0])
			if err != nil {
				return err
			}
			var discard json.RawMessage
			if err := client.Delete(cmdCtx(cmd), "/api/agents/"+enc(agentID.String())+"/routines/"+enc(routineID.String()), &discard); err != nil {
				return err
			}
			fmt.Printf("Deleted routine '%s:%s'.\n", agentID, routineID)
			return nil
		},
	}
}

func resolveRoutineTarget(target string) (fleet.AgentID, fleet.RoutineID, error) {
	return resolveRoutineTargetWithEnv(target, os.Getenv("FLEET_AGENT_ID"))
}

func resolveRoutineTargetWithEnv(target, envAgent string) (fleet.AgentID, fleet.RoutineID, error) {
	if strings.Contains(target, ":") {
		aid, rid, err := fleet.ParseAgentOrRoutineTarget(target)
		if err != nil {
			return "", "", err
		}
		if rid == nil {
			return "", "", errors.New("missing routine name after ':'")
		}
		return aid, *rid, nil
	}
	envAgent = strings.TrimSpace(envAgent)
	if envAgent == "" {
		return "", "", errors.New("specify '<agent>:<routine>' (agent prefix can only be omitted inside an active session)")
	}
	aid, err := fleet.ParseAgentID(envAgent)
	if err != nil {
		return "", "", err
	}
	rid, err := fleet.ParseRoutineID(target)
	if err != nil {
		return "", "", err
	}
	return aid, rid, nil
}

// --- run / pause / unpause ---

func newRunCmd(client *ipc.Client) *cobra.Command {
	var prompt string
	var calibrate, wait, asJSON bool
	cmd := &cobra.Command{
		Use:   "run <target>",
		Short: "Trigger an agent or routine run (<agent> or <agent>:<routine>)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			agentID, routineID, err := fleet.ParseAgentOrRoutineTarget(args[0])
			if err != nil {
				return err
			}
			trigger := fleet.TriggerManual
			if calibrate {
				trigger = fleet.TriggerCalibration
			}
			var promptPtr *string
			if cmd.Flags().Changed("prompt") {
				promptPtr = &prompt
			}
			req := api.TriggerAgentRequest{
				Trigger:        &trigger,
				PromptOverride: promptPtr,
				Wait:           wait,
			}
			var endpoint string
			if routineID != nil {
				endpoint = "/api/agents/" + enc(agentID.String()) + "/routines/" + enc(routineID.String()) + "/run"
			} else {
				endpoint = "/api/agents/" + enc(agentID.String()) + "/run"
			}
			var sess api.SessionSummaryDTO
			if err := client.Post(cmdCtx(cmd), endpoint, req, &sess); err != nil {
				return err
			}
			if asJSON {
				return printJSON(sess)
			}
			if routineID != nil {
				fmt.Printf("%s %s:%s (%s)\n", sess.ID.Short(), sess.AgentID, *routineID, sess.Status)
			} else {
				fmt.Printf("%s %s (%s)\n", sess.ID.Short(), sess.AgentID, sess.Status)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&prompt, "prompt", "", "Override prompt")
	cmd.Flags().BoolVar(&calibrate, "calibrate", false, "Run as calibration trigger")
	cmd.Flags().BoolVar(&wait, "wait", false, "Wait for session completion")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func newPauseCmd(client *ipc.Client) *cobra.Command {
	return &cobra.Command{
		Use:   "pause <target>",
		Short: "Pause an agent or routine (<agent>[:<routine>])",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			agentID, routineID, err := fleet.ParseAgentOrRoutineTarget(args[0])
			if err != nil {
				return err
			}
			var discard json.RawMessage
			if routineID != nil {
				if err := client.PostEmpty(cmdCtx(cmd), "/api/agents/"+enc(agentID.String())+"/routines/"+enc(routineID.String())+"/pause", &discard); err != nil {
					return err
				}
				fmt.Printf("Paused routine '%s:%s'.\n", agentID, *routineID)
				return nil
			}
			if err := client.PostEmpty(cmdCtx(cmd), "/api/agents/"+enc(agentID.String())+"/pause", &discard); err != nil {
				return err
			}
			fmt.Printf("Paused '%s'.\n", agentID)
			return nil
		},
	}
}

func newUnpauseCmd(client *ipc.Client) *cobra.Command {
	return &cobra.Command{
		Use:   "unpause <target>",
		Short: "Unpause an agent or routine (<agent>[:<routine>])",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			agentID, routineID, err := fleet.ParseAgentOrRoutineTarget(args[0])
			if err != nil {
				return err
			}
			var discard json.RawMessage
			if routineID != nil {
				if err := client.PostEmpty(cmdCtx(cmd), "/api/agents/"+enc(agentID.String())+"/routines/"+enc(routineID.String())+"/unpause", &discard); err != nil {
					return err
				}
				fmt.Printf("Unpaused routine '%s:%s'.\n", agentID, *routineID)
				return nil
			}
			if err := client.PostEmpty(cmdCtx(cmd), "/api/agents/"+enc(agentID.String())+"/unpause", &discard); err != nil {
				return err
			}
			fmt.Printf("Unpaused '%s'.\n", agentID)
			return nil
		},
	}
}

// --- message (aliases: send, handoff) ---

func newMessageCmd(client *ipc.Client) *cobra.Command {
	var modeStr string
	var wait, asJSON bool
	cmd := &cobra.Command{
		Use:     "message <agent> <text>",
		Aliases: []string{"send", "handoff"},
		Short:   "Send a message or handoff to an agent",
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			req := api.SendMessageRequest{
				Text: args[1],
				Wait: wait,
			}
			if modeStr != "" {
				m, err := fleet.ParseHandoffMode(modeStr)
				if err != nil {
					return err
				}
				req.Mode = &m
			}
			var resp api.SendMessageResponse
			if err := client.Post(cmdCtx(cmd), "/api/agents/"+enc(args[0])+"/messages", req, &resp); err != nil {
				return err
			}
			if asJSON {
				return printJSON(resp)
			}
			fmt.Printf("%s %s (%s)\n", resp.SessionID.Short(), resp.Session.AgentID, resp.Session.Status)
			return nil
		},
	}
	cmd.Flags().StringVar(&modeStr, "mode", "", "Optional handoff mode (send, ask, design)")
	cmd.Flags().BoolVar(&wait, "wait", false, "Wait for session completion")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

// --- sessions (alias: runs) / logs / resume / attach / cancel / rate ---

func newSessionsCmd(client *ipc.Client) *cobra.Command {
	var agent string
	var limit int
	var asJSON bool
	cmd := &cobra.Command{
		Use:     "sessions",
		Aliases: []string{"runs"},
		Short:   "List recent sessions",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			u := fmt.Sprintf("/api/sessions?limit=%d", limit)
			if agent != "" {
				u += "&agent=" + encQuery(agent)
			}
			var sessions []api.SessionSummaryDTO
			if err := client.Get(cmdCtx(cmd), u, &sessions); err != nil {
				return err
			}
			if asJSON {
				return printJSON(sessions)
			}
			for _, s := range sessions {
				label := s.AgentID.String()
				if s.RoutineID != nil {
					label = label + ":" + s.RoutineID.String()
				}
				fmt.Printf("%s  %-24s %-12s %-8s %s\n",
					s.ID.Short(),
					label,
					s.Status,
					s.Harness,
					s.CreatedAt.Time.UTC().Format("2006-01-02 15:04 UTC"),
				)
			}
			return nil
		},
	}
	bindAgentAndJobFlag(cmd, &agent, "Filter by agent name")
	cmd.Flags().IntVar(&limit, "limit", 20, "Maximum sessions to list")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func newLogsCmd(client *ipc.Client) *cobra.Command {
	var raw, asJSON bool
	cmd := &cobra.Command{
		Use:   "logs <session_id>",
		Short: "Show timeline events or raw log for a session",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if raw {
				var resp api.RawLogResponse
				if err := client.Get(cmdCtx(cmd), "/api/sessions/"+enc(args[0])+"/raw", &resp); err != nil {
					return err
				}
				if asJSON {
					return printJSON(resp)
				}
				fmt.Print(resp.Raw)
				return nil
			}
			var detail api.SessionDetailResponse
			if err := client.Get(cmdCtx(cmd), "/api/sessions/"+enc(args[0]), &detail); err != nil {
				return err
			}
			if asJSON {
				return printJSON(detail)
			}
			for _, ev := range detail.Events {
				text := ""
				if ev.Text != nil {
					text = *ev.Text
				}
				fmt.Printf("[%s] %s\n", ev.Kind, text)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&raw, "raw", false, "Print raw log slice")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func newResumeCmd(client *ipc.Client) *cobra.Command {
	var wait, asJSON bool
	cmd := &cobra.Command{
		Use:   "resume <session_id> <prompt>",
		Short: "Resume a parked, completed, failed, or interrupted session headlessly",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			var sess api.SessionSummaryDTO
			if err := client.Post(
				cmdCtx(cmd),
				"/api/sessions/"+enc(args[0])+"/resume",
				api.ResumeSessionRequest{Prompt: args[1], Wait: wait},
				&sess,
			); err != nil {
				return err
			}
			if asJSON {
				return printJSON(sess)
			}
			fmt.Printf("Resumed %s (%s)\n", sess.ID.Short(), sess.Status)
			return nil
		},
	}
	cmd.Flags().BoolVar(&wait, "wait", false, "Wait for resumed session completion")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func newAttachCmd(client *ipc.Client) *cobra.Command {
	var useRex bool
	cmd := &cobra.Command{
		Use:   "attach <session_id>",
		Short: "Attach interactively to a session's native harness in its worktree",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireOperatorLocal(); err != nil {
				return err
			}
			var detail api.SessionDetailResponse
			if err := client.Get(cmdCtx(cmd), "/api/sessions/"+enc(args[0]), &detail); err != nil {
				return err
			}
			if detail.Session.NativeSessionID == nil || strings.TrimSpace(*detail.Session.NativeSessionID) == "" {
				return errors.New("session has no native harness session ID to attach to")
			}
			nativeID, err := fleet.ValidateNativeSessionID(*detail.Session.NativeSessionID)
			if err != nil {
				return err
			}
			canonWorkdir, err := filepath.EvalSymlinks(detail.Session.Workdir)
			if err != nil {
				return fmt.Errorf("invalid session workdir '%s': %w", detail.Session.Workdir, err)
			}
			spec := harness.For(detail.Session.Harness).BuildInteractiveAttach(nativeID)
			if useRex {
				rexArgs := append([]string{"win", "new", "--cwd=" + canonWorkdir, "--", spec.Program}, spec.Args...)
				c := exec.CommandContext(cmdCtx(cmd), "rex", rexArgs...)
				c.Stdin = os.Stdin
				c.Stdout = os.Stdout
				c.Stderr = os.Stderr
				return c.Run()
			}
			c := exec.CommandContext(cmdCtx(cmd), spec.Program, spec.Args...)
			c.Dir = canonWorkdir
			c.Stdin = os.Stdin
			c.Stdout = os.Stdout
			c.Stderr = os.Stderr
			return c.Run()
		},
	}
	cmd.Flags().BoolVar(&useRex, "rex", false, "Open inside a new rex terminal window")
	return cmd
}

func newCancelCmd(client *ipc.Client) *cobra.Command {
	return &cobra.Command{
		Use:   "cancel <session_id>",
		Short: "Cancel an active or parked session",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var sess api.SessionSummaryDTO
			if err := client.PostEmpty(cmdCtx(cmd), "/api/sessions/"+enc(args[0])+"/cancel", &sess); err != nil {
				return err
			}
			fmt.Printf("Session %s -> %s\n", sess.ID.Short(), sess.Status)
			return nil
		},
	}
}

func newRateCmd(client *ipc.Client) *cobra.Command {
	var note string
	cmd := &cobra.Command{
		Use:   "rate <session_id> <rating>",
		Short: "Rate a session for retrospectives (1 or -1)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			rating, err := strconv.ParseInt(args[1], 10, 32)
			if err != nil {
				return fmt.Errorf("invalid rating '%s': %w", args[1], err)
			}
			var notePtr *string
			if cmd.Flags().Changed("note") {
				notePtr = &note
			}
			var sess api.SessionSummaryDTO
			if err := client.Post(
				cmdCtx(cmd),
				"/api/sessions/"+enc(args[0])+"/rate",
				api.RateSessionRequest{Rating: int32(rating), Note: notePtr},
				&sess,
			); err != nil {
				return err
			}
			fmt.Printf("Rated %s = %d\n", sess.ID.Short(), rating)
			return nil
		},
	}
	cmd.Flags().StringVar(&note, "note", "", "Optional rating note")
	return cmd
}

// --- ask / notify / answer / questions ---

func newAskCmd(client *ipc.Client) *cobra.Command {
	var options []string
	var waitSecs uint64
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "ask <question>",
		Short: "Ask the human a question (scoped inside a running session; exits 75 when parked)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			req := api.AskRequest{
				Body:    args[0],
				Options: options,
			}
			if cmd.Flags().Changed("wait-secs") {
				req.WaitSecs = &waitSecs
			}
			var resp fleet.AskOutcome
			if err := client.Post(cmdCtx(cmd), "/api/questions/ask", req, &resp); err != nil {
				return err
			}
			code, err := renderAskResponse(resp, asJSON)
			if err != nil {
				return err
			}
			if code != 0 {
				return exitCodeError{code: code}
			}
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&options, "option", nil, "Answer option (repeatable)")
	cmd.Flags().Uint64Var(&waitSecs, "wait-secs", 0, "Inline wait grace window in seconds")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func renderAskResponse(resp fleet.AskOutcome, asJSON bool) (int, error) {
	if asJSON {
		if err := printJSON(resp); err != nil {
			return 1, err
		}
		if resp.Outcome == "parked" {
			return 75, nil
		}
		return 0, nil
	}
	if resp.Outcome == "answered" {
		ans := ""
		if resp.Answer != nil {
			ans = *resp.Answer
		}
		fmt.Println(ans)
		return 0, nil
	}
	fmt.Printf("PARKED %s: waiting for human answer — stop and end your turn now.\n", resp.QuestionID.Short())
	return 75, nil
}

func newNotifyCmd(client *ipc.Client) *cobra.Command {
	var agent string
	cmd := &cobra.Command{
		Use:   "notify <body>",
		Short: "Send a fire-and-forget notification",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			req := api.NotifyRequest{Body: args[0]}
			if agent != "" {
				aid, err := fleet.ParseAgentID(agent)
				if err != nil {
					return err
				}
				req.AgentID = &aid
			}
			var discard json.RawMessage
			return client.Post(cmdCtx(cmd), "/api/notify", req, &discard)
		},
	}
	bindAgentAndJobFlag(cmd, &agent, "Associate notification with agent")
	return cmd
}

func newAnswerCmd(client *ipc.Client) *cobra.Command {
	return &cobra.Command{
		Use:   "answer <question_id> <answer>",
		Short: "Answer a pending question",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			var resp api.AnswerQuestionResponse
			if err := client.Post(
				cmdCtx(cmd),
				"/api/questions/"+enc(args[0])+"/answer",
				api.AnswerQuestionRequest{Answer: args[1]},
				&resp,
			); err != nil {
				return err
			}
			if resp.ResumedSessionID != nil {
				fmt.Printf("Answered %s; resumed session %s.\n", resp.Question.ID.Short(), resp.ResumedSessionID.Short())
			} else {
				fmt.Printf("Answered %s.\n", resp.Question.ID.Short())
			}
			return nil
		},
	}
}

func newQuestionsCmd(client *ipc.Client) *cobra.Command {
	var pending, asJSON bool
	var limit int
	cmd := &cobra.Command{
		Use:     "questions",
		Aliases: []string{"messages"},
		Short:   "List questions",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var qs []api.QuestionDTO
			if err := client.Get(cmdCtx(cmd), fmt.Sprintf("/api/questions?pending=%t&limit=%d", pending, limit), &qs); err != nil {
				return err
			}
			if asJSON {
				return printJSON(qs)
			}
			for _, q := range qs {
				who := "-"
				if q.AgentID != nil {
					who = q.AgentID.String()
				}
				fmt.Printf("%s  [%s] %s — %s\n", q.ID.Short(), q.Status, who, q.Body)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&pending, "pending", false, "Show only pending questions")
	cmd.Flags().IntVar(&limit, "limit", 30, "Maximum questions to list")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

// --- memory ---

func newMemoryCmd(client *ipc.Client) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "memory",
		Short: "Read, append to, or search Markdown memory",
	}
	cmd.AddCommand(
		newMemoryListCmd(client),
		newMemoryShowCmd(client),
		newMemoryAppendCmd(client),
		newMemorySearchCmd(client),
	)
	return cmd
}

func newMemoryListCmd(client *ipc.Client) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List Markdown memory files",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var files []fleet.MemoryFileSummary
			if err := client.Get(cmdCtx(cmd), "/api/memory", &files); err != nil {
				return err
			}
			if asJSON {
				return printJSON(files)
			}
			for _, f := range files {
				fmt.Printf("%-32s %6d B  (%s)\n", f.Path, f.Bytes, f.Scope)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

type memoryShowOpts struct {
	path       *string
	longTerm   bool
	daily      bool
	agentSet   bool
	agentValue *string
}

func newMemoryShowCmd(client *ipc.Client) *cobra.Command {
	var longTerm, daily bool
	var agentVal, jobVal string
	cmd := &cobra.Command{
		Use:   "show [path]",
		Short: "Show a Markdown memory file",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts := memoryShowOpts{
				longTerm: longTerm,
				daily:    daily,
			}
			if len(args) > 0 {
				opts.path = &args[0]
			}
			if cmd.Flags().Changed("agent") {
				opts.agentSet = true
				if agentVal != noOptSentinel {
					opts.agentValue = &agentVal
				}
			} else if cmd.Flags().Changed("job") {
				opts.agentSet = true
				if jobVal != noOptSentinel {
					opts.agentValue = &jobVal
				}
			}
			rel, err := resolveMemoryShowPath(opts, os.Getenv("FLEET_AGENT_ID"), time.Now().UTC())
			if err != nil {
				return err
			}
			var resp api.MemoryFileResponse
			if err := client.Get(cmdCtx(cmd), "/api/memory/file?path="+encQuery(rel.String()), &resp); err != nil {
				return err
			}
			fmt.Print(resp.Content)
			return nil
		},
	}
	cmd.Flags().BoolVar(&longTerm, "long-term", false, "Show MEMORY.md")
	cmd.Flags().BoolVar(&daily, "daily", false, "Show today's daily log")
	cmd.Flags().StringVar(&agentVal, "agent", "", "Show agent notes (omit value inside a run for own agent)")
	cmd.Flags().Lookup("agent").NoOptDefVal = noOptSentinel
	cmd.Flags().StringVar(&jobVal, "job", "", "Alias for --agent")
	cmd.Flags().Lookup("job").NoOptDefVal = noOptSentinel
	_ = cmd.Flags().MarkHidden("job")
	return cmd
}

func resolveMemoryShowPath(opts memoryShowOpts, envAgent string, now time.Time) (fleet.RelMemoryPath, error) {
	if opts.path != nil {
		return fleet.ParseRelMemoryPath(*opts.path)
	}
	if opts.longTerm {
		return fleet.LongTermMemoryPath(), nil
	}
	if opts.daily {
		return fleet.DailyMemoryPath(now.UTC().Format("2006-01-02"))
	}
	if opts.agentSet {
		name := ""
		if opts.agentValue != nil {
			name = *opts.agentValue
		} else {
			name = strings.TrimSpace(envAgent)
			if name == "" {
				return "", errors.New("--agent without a name requires an active session (FLEET_AGENT_ID)")
			}
		}
		aid, err := fleet.ParseAgentID(name)
		if err != nil {
			return "", err
		}
		return fleet.MemoryPathForAgent(aid), nil
	}
	if trimmed := strings.TrimSpace(envAgent); trimmed != "" {
		aid, err := fleet.ParseAgentID(trimmed)
		if err != nil {
			return "", err
		}
		return fleet.MemoryPathForAgent(aid), nil
	}
	return fleet.LongTermMemoryPath(), nil
}

type memoryAppendOpts struct {
	longTerm   bool
	dailySet   bool
	dailyValue *string
	agentSet   bool
	agentValue *string
}

func newMemoryAppendCmd(client *ipc.Client) *cobra.Command {
	var longTerm bool
	var dailyVal, agentVal, jobVal string
	cmd := &cobra.Command{
		Use:   "append <note>",
		Short: "Append a note to Markdown memory",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts := memoryAppendOpts{longTerm: longTerm}
			if cmd.Flags().Changed("daily") {
				opts.dailySet = true
				if dailyVal != noOptSentinel {
					opts.dailyValue = &dailyVal
				}
			}
			if cmd.Flags().Changed("agent") {
				opts.agentSet = true
				if agentVal != noOptSentinel {
					opts.agentValue = &agentVal
				}
			} else if cmd.Flags().Changed("job") {
				opts.agentSet = true
				if jobVal != noOptSentinel {
					opts.agentValue = &jobVal
				}
			}
			target, err := resolveMemoryAppendTarget(opts)
			if err != nil {
				return err
			}
			var resp api.AppendMemoryResponse
			if err := client.Post(cmdCtx(cmd), "/api/memory/append", api.AppendMemoryRequest{
				Target: target,
				Note:   args[0],
			}, &resp); err != nil {
				return err
			}
			fmt.Printf("Appended to %s\n", resp.Path)
			return nil
		},
	}
	cmd.Flags().BoolVar(&longTerm, "long-term", false, "Append to MEMORY.md")
	cmd.Flags().StringVar(&dailyVal, "daily", "", "Append to daily log (optional YYYY-MM-DD)")
	cmd.Flags().Lookup("daily").NoOptDefVal = noOptSentinel
	cmd.Flags().StringVar(&agentVal, "agent", "", "Append to agent notes (omit value inside a run for own agent)")
	cmd.Flags().Lookup("agent").NoOptDefVal = noOptSentinel
	cmd.Flags().StringVar(&jobVal, "job", "", "Alias for --agent")
	cmd.Flags().Lookup("job").NoOptDefVal = noOptSentinel
	_ = cmd.Flags().MarkHidden("job")
	return cmd
}

func resolveMemoryAppendTarget(opts memoryAppendOpts) (fleet.MemoryTarget, error) {
	if opts.longTerm {
		return fleet.MemoryTarget{Target: "long_term"}, nil
	}
	if opts.agentSet {
		if opts.agentValue != nil {
			aid, err := fleet.ParseAgentID(*opts.agentValue)
			if err != nil {
				return fleet.MemoryTarget{}, err
			}
			return fleet.MemoryTarget{Target: "agent", AgentID: aid}, nil
		}
		return fleet.MemoryTarget{Target: "agent_self"}, nil
	}
	return fleet.MemoryTarget{Target: "daily", Date: opts.dailyValue}, nil
}

func newMemorySearchCmd(client *ipc.Client) *cobra.Command {
	var limit int
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "search <query>",
		Short: "Full-text search Markdown memory",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var hits []fleet.MemorySearchHit
			if err := client.Get(cmdCtx(cmd), fmt.Sprintf("/api/memory/search?q=%s&limit=%d", encQuery(args[0]), limit), &hits); err != nil {
				return err
			}
			if asJSON {
				return printJSON(hits)
			}
			for _, h := range hits {
				fmt.Printf("%s: %s\n", h.Path, h.Snippet)
			}
			return nil
		},
	}
	cmd.Flags().IntVar(&limit, "limit", 20, "Maximum search hits")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

// --- metric ---

func newMetricCmd(client *ipc.Client) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "metric",
		Short: "Record or query quantitative SQLite metrics",
	}
	cmd.AddCommand(newMetricRecordCmd(client), newMetricListCmd(client))
	return cmd
}

func newMetricRecordCmd(client *ipc.Client) *cobra.Command {
	var unit, agent string
	cmd := &cobra.Command{
		Use:   "record <name> <value>",
		Short: "Record a quantitative metric point",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			val, err := strconv.ParseFloat(args[1], 64)
			if err != nil {
				return fmt.Errorf("invalid metric value '%s': %w", args[1], err)
			}
			req := api.RecordMetricRequest{
				Name:  args[0],
				Value: val,
				Unit:  optStr(unit),
			}
			if agent != "" {
				aid, err := fleet.ParseAgentID(agent)
				if err != nil {
					return err
				}
				req.AgentID = &aid
			}
			var discard json.RawMessage
			return client.Post(cmdCtx(cmd), "/api/metrics", req, &discard)
		},
	}
	cmd.Flags().StringVar(&unit, "unit", "", "Optional unit (e.g. ms, USD)")
	bindAgentAndJobFlag(cmd, &agent, "Optional agent ID")
	return cmd
}

func buildMetricsURL(agent, name string, limit int) string {
	u := fmt.Sprintf("/api/metrics?limit=%d", limit)
	if agent != "" {
		u += "&agent=" + encQuery(agent)
	}
	if name != "" {
		u += "&name=" + encQuery(name)
	}
	return u
}

func newMetricListCmd(client *ipc.Client) *cobra.Command {
	var agent, name string
	var limit int
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List recorded metrics",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var points []fleet.MetricPoint
			if err := client.Get(cmdCtx(cmd), buildMetricsURL(agent, name, limit), &points); err != nil {
				return err
			}
			if asJSON {
				return printJSON(points)
			}
			for _, p := range points {
				u := ""
				if p.Unit != nil {
					u = *p.Unit
				}
				fmt.Printf("%s  %-16s %-16s %g %s\n",
					p.RecordedAt.Time.UTC().Format("2006-01-02 15:04"),
					p.AgentID,
					p.Name,
					p.Value,
					u,
				)
			}
			return nil
		},
	}
	bindAgentAndJobFlag(cmd, &agent, "Filter by agent")
	cmd.Flags().StringVar(&name, "name", "", "Filter by metric name")
	cmd.Flags().IntVar(&limit, "limit", 50, "Maximum points to list")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

// --- artifact ---

func newArtifactCmd(client *ipc.Client) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "artifact",
		Short: "Attach or list session artifacts",
	}
	cmd.AddCommand(newArtifactAddCmd(client), newArtifactListCmd(client))
	return cmd
}

func newArtifactAddCmd(client *ipc.Client) *cobra.Command {
	return &cobra.Command{
		Use:   "add <kind> <label> <location>",
		Short: "Attach an artifact to the active session",
		Args:  cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			var discard json.RawMessage
			return client.Post(cmdCtx(cmd), "/api/artifacts", api.AddArtifactRequest{
				Kind:     args[0],
				Label:    args[1],
				Location: args[2],
			}, &discard)
		},
	}
}

func newArtifactListCmd(client *ipc.Client) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "list <session_id>",
		Short: "List artifacts for a session",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var list []fleet.ArtifactRecord
			if err := client.Get(cmdCtx(cmd), "/api/sessions/"+enc(args[0])+"/artifacts", &list); err != nil {
				return err
			}
			if asJSON {
				return printJSON(list)
			}
			for _, a := range list {
				fmt.Printf("[%s] %s — %s\n", a.Kind, a.Label, a.Location)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

// --- schedule ---

func newScheduleCmd(client *ipc.Client) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "schedule",
		Short: "Manage one-shot schedules",
	}
	cmd.AddCommand(
		newScheduleAddCmd(client),
		newScheduleListCmd(client),
		newScheduleCancelCmd(client),
	)
	return cmd
}

func newScheduleAddCmd(client *ipc.Client) *cobra.Command {
	var at, prompt string
	cmd := &cobra.Command{
		Use:   "add <target>",
		Short: "Add a one-shot schedule for <agent> or <agent>:<routine>",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if at == "" {
				return errors.New("--at is required (RFC3339 or +30m/+2h/+1d)")
			}
			runAt, err := fleet.ParseRelativeOrRFC3339Time(at, time.Now().UTC())
			if err != nil {
				return err
			}
			agentID, routineID, err := fleet.ParseAgentOrRoutineTarget(args[0])
			if err != nil {
				return err
			}
			var promptPtr *string
			if cmd.Flags().Changed("prompt") {
				promptPtr = &prompt
			}
			var sched fleet.OneShotSchedule
			if err := client.Post(cmdCtx(cmd), "/api/schedules", api.AddScheduleRequest{
				AgentID:        agentID,
				RoutineID:      routineID,
				RunAt:          runAt,
				PromptOverride: promptPtr,
			}, &sched); err != nil {
				return err
			}
			label := sched.AgentID.String()
			if sched.RoutineID != nil {
				label = label + ":" + sched.RoutineID.String()
			}
			fmt.Printf("Scheduled %s for '%s' at %s\n", sched.ID.Short(), label, sched.RunAt)
			return nil
		},
	}
	cmd.Flags().StringVar(&at, "at", "", "RFC3339 timestamp or relative offset (+30s, +15m, +2h, +1d)")
	_ = cmd.MarkFlagRequired("at")
	cmd.Flags().StringVar(&prompt, "prompt", "", "Optional prompt override")
	return cmd
}

func newScheduleListCmd(client *ipc.Client) *cobra.Command {
	var all, asJSON bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List one-shot schedules",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			pending := !all
			var list []fleet.OneShotSchedule
			if err := client.Get(cmdCtx(cmd), fmt.Sprintf("/api/schedules?pending=%t", pending), &list); err != nil {
				return err
			}
			if asJSON {
				return printJSON(list)
			}
			for _, s := range list {
				label := s.AgentID.String()
				if s.RoutineID != nil {
					label = label + ":" + s.RoutineID.String()
				}
				fmt.Printf("%s  %-24s %s  %s\n", s.ID.Short(), label, s.Status, s.RunAt)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "Include triggered and cancelled schedules")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func newScheduleCancelCmd(client *ipc.Client) *cobra.Command {
	return &cobra.Command{
		Use:   "cancel <id>",
		Short: "Cancel a pending one-shot schedule",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var resp api.CancelScheduleResponse
			if err := client.Delete(cmdCtx(cmd), "/api/schedules/"+enc(args[0]), &resp); err != nil {
				return err
			}
			state := "not pending"
			if resp.Cancelled {
				state = "cancelled"
			}
			fmt.Printf("Schedule %s: %s\n", resp.ID.Short(), state)
			return nil
		},
	}
}

// --- secret ---

func newSecretCmd(paths fleet.Paths) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "secret",
		Short: "Manage local secrets (secrets.toml + macOS Keychain sync)",
	}
	cmd.AddCommand(
		newSecretListCmd(paths),
		newSecretSetCmd(paths),
		newSecretDeleteCmd(paths),
		newSecretSyncCmd(paths),
	)
	return cmd
}

func newSecretListCmd(paths fleet.Paths) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List secret keys",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			if err := requireOperatorLocal(); err != nil {
				return err
			}
			secrets, err := store.LoadSecrets(paths.SecretsFile)
			if err != nil {
				return err
			}
			keys := make([]string, 0, len(secrets.Values))
			for k := range secrets.Values {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				fmt.Println(k)
			}
			return nil
		},
	}
}

func newSecretSetCmd(paths fleet.Paths) *cobra.Command {
	var useStdin bool
	cmd := &cobra.Command{
		Use:   "set <key> [value]",
		Short: "Save a secret in secrets.toml",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(_ *cobra.Command, args []string) error {
			if err := requireOperatorLocal(); err != nil {
				return err
			}
			var val string
			var err error
			if useStdin {
				val, err = readSecretStdin("secret value")
				if err != nil {
					return err
				}
			} else if len(args) == 2 {
				val = args[1]
			} else {
				return errors.New("provide secret value as an argument or pass --stdin")
			}
			validKey, err := fleet.ParseSecretKey(args[0])
			if err != nil {
				return err
			}
			secrets, err := store.LoadSecrets(paths.SecretsFile)
			if err != nil {
				return err
			}
			secrets.Values[validKey.String()] = val
			if err := secrets.Save(paths.SecretsFile); err != nil {
				return err
			}
			fmt.Printf("Saved secret '%s'.\n", validKey)
			return nil
		},
	}
	cmd.Flags().BoolVar(&useStdin, "stdin", false, "Read secret value from stdin")
	return cmd
}

func newSecretDeleteCmd(paths fleet.Paths) *cobra.Command {
	return &cobra.Command{
		Use:   "delete <key>",
		Short: "Delete a secret from secrets.toml and macOS Keychain",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if err := requireOperatorLocal(); err != nil {
				return err
			}
			key := args[0]
			secrets, err := store.LoadSecrets(paths.SecretsFile)
			if err != nil {
				return err
			}
			prev, ok := secrets.Values[key]
			if !ok {
				fmt.Printf("Secret '%s' not found.\n", key)
				return nil
			}
			delete(secrets.Values, key)
			if err := secrets.Save(paths.SecretsFile); err != nil {
				return err
			}
			var opRef *string
			if strings.HasPrefix(prev, "op://") {
				opRef = &prev
			}
			secrets.DeleteKeychainEntry(key, opRef)
			fmt.Printf("Deleted secret '%s'.\n", key)
			return nil
		},
	}
}

func newSecretSyncCmd(paths fleet.Paths) *cobra.Command {
	return &cobra.Command{
		Use:   "sync",
		Short: "Mirror op:// secrets from 1Password into macOS Keychain",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := requireOperatorLocal(); err != nil {
				return err
			}
			cfg, err := store.LoadConfig(paths.ConfigFile)
			if err != nil {
				return err
			}
			secrets, err := store.LoadSecrets(paths.SecretsFile)
			if err != nil {
				return err
			}
			synced, err := secrets.SyncOpToKeychain(cmdCtx(cmd), cfg.DaemonPath)
			if err != nil {
				return err
			}
			fmt.Printf("Synced %d secret(s) to macOS Keychain.\n", len(synced))
			return nil
		},
	}
}

// --- telegram ---

func newTelegramCmd(paths fleet.Paths) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "telegram",
		Short: "Configure Telegram bot integration",
	}
	cmd.AddCommand(newTelegramSetupCmd(paths), newTelegramDisableCmd(paths))
	return cmd
}

func newTelegramSetupCmd(paths fleet.Paths) *cobra.Command {
	var token string
	var tokenStdin bool
	var userID int64
	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Save Telegram bot token and allowlisted numeric user ID",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			if err := requireOperatorLocal(); err != nil {
				return err
			}
			resolvedToken := token
			if tokenStdin {
				var err error
				resolvedToken, err = readSecretStdin("Telegram bot token")
				if err != nil {
					return err
				}
			} else if resolvedToken == "" {
				return errors.New("provide Telegram bot token via --token or --token-stdin")
			}
			return telegramSetup(paths, resolvedToken, userID)
		},
	}
	cmd.Flags().StringVar(&token, "token", "", "Telegram bot token")
	cmd.Flags().BoolVar(&tokenStdin, "token-stdin", false, "Read bot token from stdin")
	cmd.Flags().Int64Var(&userID, "user-id", 0, "Allowlisted numeric Telegram user ID")
	_ = cmd.MarkFlagRequired("user-id")
	return cmd
}

func telegramSetup(paths fleet.Paths, token string, userID int64) error {
	if userID <= 0 {
		return errors.New("--user-id must be a positive numeric Telegram user ID")
	}
	cfg, err := store.LoadConfig(paths.ConfigFile)
	if err != nil {
		return err
	}
	secrets, err := store.LoadSecrets(paths.SecretsFile)
	if err != nil {
		return err
	}
	secrets.Values[cfg.Telegram.TokenSecret] = token
	if err := secrets.Save(paths.SecretsFile); err != nil {
		return err
	}
	cfg.Telegram.Enabled = true
	cfg.Telegram.AllowedUserID = &userID
	if err := store.SaveConfig(paths.ConfigFile, cfg); err != nil {
		return err
	}
	fmt.Printf("Configured Telegram bot for user %d. Run `fleet restart` to apply.\n", userID)
	return nil
}

func newTelegramDisableCmd(paths fleet.Paths) *cobra.Command {
	return &cobra.Command{
		Use:   "disable",
		Short: "Disable Telegram bot integration",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			if err := requireOperatorLocal(); err != nil {
				return err
			}
			cfg, err := store.LoadConfig(paths.ConfigFile)
			if err != nil {
				return err
			}
			cfg.Telegram.Enabled = false
			if err := store.SaveConfig(paths.ConfigFile, cfg); err != nil {
				return err
			}
			fmt.Println("Disabled Telegram bot. Run `fleet restart` to apply.")
			return nil
		},
	}
}

func optStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func readStdinText(label string, limit int64) (string, error) {
	data, err := io.ReadAll(io.LimitReader(os.Stdin, limit))
	if err != nil {
		return "", fmt.Errorf("reading %s from stdin: %w", label, err)
	}
	text := string(data)
	if strings.TrimSpace(text) == "" {
		return "", fmt.Errorf("%s read from stdin was empty", label)
	}
	return text, nil
}

func readSecretStdin(label string) (string, error) {
	data, err := io.ReadAll(io.LimitReader(os.Stdin, 64*1024))
	if err != nil {
		return "", fmt.Errorf("reading %s from stdin: %w", label, err)
	}
	trimmed := strings.TrimRight(string(data), "\r\n")
	if trimmed == "" {
		return "", fmt.Errorf("%s read from stdin was empty", label)
	}
	return trimmed, nil
}
