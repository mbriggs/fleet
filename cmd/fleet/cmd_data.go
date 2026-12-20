package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/mbriggs/fleet/internal/api"
	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/ipc"
)

func newMemoryCmd(client *ipc.Client) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "memory",
		Short: "Read, append to, curate, or search Markdown memory",
	}
	cmd.AddCommand(
		newMemoryListCmd(client),
		newMemoryShowCmd(client),
		newMemoryAppendCmd(client),
		newMemoryWriteCmd(client),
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

func newMemoryWriteCmd(client *ipc.Client) *cobra.Command {
	var longTerm, daily, useStdin bool
	var agentVal, jobVal, filePath string
	cmd := &cobra.Command{
		Use:   "write [path]",
		Short: "Replace or create a Markdown memory file from --stdin or --file",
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
			var content string
			switch {
			case useStdin && filePath != "":
				return errors.New("pass either --stdin or --file, not both")
			case useStdin:
				content, err = readTextFrom(cmd.InOrStdin(), "memory content", 4*1024*1024)
				if err != nil {
					return err
				}
			case filePath != "":
				raw, err := os.ReadFile(filePath)
				if err != nil {
					return err
				}
				content = string(raw)
			default:
				return errors.New("pass --stdin or --file <path> to write a memory file")
			}
			var resp map[string]fleet.RelMemoryPath
			if err := client.Put(cmdCtx(cmd), "/api/memory/file", api.WriteMemoryRequest{
				Path:    rel,
				Content: content,
			}, &resp); err != nil {
				return err
			}
			fmt.Printf("Wrote %s\n", rel)
			return nil
		},
	}
	cmd.Flags().BoolVar(&longTerm, "long-term", false, "Write MEMORY.md")
	cmd.Flags().BoolVar(&daily, "daily", false, "Write today's daily log")
	cmd.Flags().StringVar(&agentVal, "agent", "", "Write agent notes (omit value inside a run for own agent)")
	cmd.Flags().Lookup("agent").NoOptDefVal = noOptSentinel
	cmd.Flags().StringVar(&jobVal, "job", "", "Alias for --agent")
	cmd.Flags().Lookup("job").NoOptDefVal = noOptSentinel
	_ = cmd.Flags().MarkHidden("job")
	cmd.Flags().BoolVar(&useStdin, "stdin", false, "Read Markdown content from stdin")
	cmd.Flags().StringVar(&filePath, "file", "", "Read Markdown content from a local file")
	return cmd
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

func newArtifactCmd(client *ipc.Client) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "artifact",
		Short: "Attach or list session artifacts",
	}
	cmd.AddCommand(newArtifactAddCmd(client), newArtifactListCmd(client))
	return cmd
}

func newArtifactAddCmd(client *ipc.Client) *cobra.Command {
	var thread string
	cmd := &cobra.Command{
		Use:   "add <kind> <label> <location>",
		Short: "Attach an artifact to the active session",
		Args:  cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			var threadPtr *string
			if strings.TrimSpace(thread) != "" {
				t := strings.TrimSpace(thread)
				threadPtr = &t
			}
			var discard json.RawMessage
			return client.Post(cmdCtx(cmd), "/api/artifacts", api.AddArtifactRequest{
				Kind:     args[0],
				Label:    args[1],
				Location: args[2],
				Thread:   threadPtr,
			}, &discard)
		},
	}
	cmd.Flags().StringVar(&thread, "thread", "", "Optional thread key or ID to associate this artifact with")
	return cmd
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

func newReportCmd(client *ipc.Client) *cobra.Command {
	root := &cobra.Command{Use: "report", Short: "Record a routine outcome, obligation or coverage checkpoint"}
	for _, kind := range []fleet.ReportKind{fleet.ReportOutcome, fleet.ReportWork, fleet.ReportCoverage} {
		var states []string
		for _, state := range kind.States() {
			states = append(states, string(state))
		}
		usage, n := " <key> <state> <detail>", 3
		if kind == fleet.ReportOutcome {
			usage, n = " <state> <detail>", 2
		}
		var title string
		sub := &cobra.Command{Use: string(kind) + usage, Args: cobra.ExactArgs(n), Short: "Report " + string(kind) + " (" + strings.Join(states, ", ") + ")", RunE: func(cmd *cobra.Command, args []string) error {
			r := fleet.Report{Kind: kind, Title: strings.TrimSpace(title)}
			if kind != fleet.ReportOutcome {
				r.Key, args = args[0], args[1:]
			}
			r.State, r.Detail = fleet.ReportState(args[0]), args[1]
			if err := r.Validate(); err != nil {
				return err
			}
			var result api.ReportDTO
			return client.Post(cmdCtx(cmd), "/api/report", r, &result)
		}}
		if kind == fleet.ReportWork {
			sub.Flags().StringVar(&title, "title", "", "Short plain-English title for the work thread")
		}
		root.AddCommand(sub)
	}
	return root
}

func newWorkCmd(client *ipc.Client) *cobra.Command {
	var agent string
	var asJSON bool
	cmd := &cobra.Command{Use: "work", Short: "Show open work and independent coverage checkpoints", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			var items []api.WorkItemDTO
			path := "/api/work"
			if agent != "" {
				path += "?agent=" + enc(agent)
			}
			if err := client.Get(cmdCtx(cmd), path, &items); err != nil {
				return err
			}
			if asJSON {
				return printJSON(items)
			}
			for _, w := range items {
				since := ""
				if w.Kind == "coverage" {
					since = "  last healthy: never"
					if w.LastHealthy != nil {
						since = "  last healthy: " + w.LastHealthy.String()
					}
				}
				fmt.Printf("%s  %s/%s  %s  %s  %s%s\n", w.Agent, w.Kind, w.Key, w.State, w.Updated.String(), w.Detail, since)
			}
			return nil
		}}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	cmd.Flags().StringVar(&agent, "agent", "", "Limit to one agent")
	for _, action := range []struct {
		name  string
		kind  fleet.ReportKind
		state fleet.ReportState
	}{
		{"acknowledge", fleet.ReportOutcome, fleet.StateAcknowledged}, {"verify", fleet.ReportWork, fleet.StateVerified}, {"dismiss", fleet.ReportWork, fleet.StateDismissed}, {"retire", fleet.ReportCoverage, fleet.StateRetired},
	} {
		cmd.AddCommand(&cobra.Command{Use: action.name + " <agent> <key> <detail>", Short: "Resolve an open " + string(action.kind) + " item as operator", Args: cobra.ExactArgs(3),
			RunE: func(cmd *cobra.Command, args []string) error {
				id, err := fleet.ParseAgentID(args[0])
				if err != nil {
					return err
				}
				req := api.ResolveWorkRequest{Agent: id, Report: fleet.Report{Kind: action.kind, State: action.state, Key: args[1], Detail: args[2]}}
				var result api.ReportDTO
				return client.Post(cmdCtx(cmd), "/api/work/resolve", req, &result)
			}})
	}
	return cmd
}
