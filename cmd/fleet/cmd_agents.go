package main

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/mbriggs/fleet/internal/api"
	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/ipc"
)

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
