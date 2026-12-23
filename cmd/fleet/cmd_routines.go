package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/mbriggs/fleet/internal/api"
	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/ipc"
)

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
			scope := routineScopeFiltered
			if all {
				scope = routineScopeAll
			}
			target := resolveRoutineListAgent(scope, argAgent, envAgent)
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

type routineListScope uint8

const (
	routineScopeFiltered routineListScope = iota
	routineScopeAll
)

func resolveRoutineListAgent(scope routineListScope, argAgent *string, envAgent string) string {
	if scope == routineScopeAll {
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
	cmd.Flags().StringVar(&tpl, "template", "default", "Routine template (default, patrol, thread-review, daily-summary, issue-triage, perf-monitor, infra-monitor, retro)")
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
