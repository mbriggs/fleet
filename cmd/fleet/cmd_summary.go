package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/mbriggs/fleet/internal/api"
	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/ipc"
)

func newSummaryCmd(client *ipc.Client) *cobra.Command {
	cmd := &cobra.Command{Use: "summary", Short: "Read or write the daily summary from Ops"}
	var asJSON bool
	show := &cobra.Command{
		Use: "show", Short: "Show the latest summary", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var s *fleet.DailySummary
			if err := client.Get(cmdCtx(cmd), "/api/summary", &s); err != nil {
				return err
			}
			// Only the operator can see and undo what Ops closed.
			isOperator := !ipc.IsAgentEnv()
			var p fleet.OpsPolicy
			if isOperator {
				if err := client.Get(cmdCtx(cmd), "/api/ops/policy", &p); err != nil {
					return err
				}
			}
			switch {
			case !asJSON:
				printSummary(s, p.Recent)
			case s == nil && len(p.Recent) == 0:
				if err := printJSON(nil); err != nil {
					return err
				}
			default:
				if err := printJSON(struct {
					*fleet.DailySummary
					Closed []fleet.OpsDecision `json:"closed_by_ops,omitempty"`
				}{s, p.Recent}); err != nil {
					return err
				}
			}
			if s == nil || !isOperator {
				return nil
			}
			// Reading it here counts, so Fleet doesn't send it as well.
			var discard map[string]string
			return client.Post(cmdCtx(cmd), "/api/summary/"+enc(s.Day)+"/seen", api.SummarySeenRequest{Closed: fleet.LastClosed(p.Recent)}, &discard)
		},
	}
	show.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	cmd.AddCommand(show,
		newSummarySaveCmd(client, "write [text]", "Save today's summary (Ops only)", false),
		newSummarySaveCmd(client, "update [text]", "Replace the text of the latest summary (Ops only)", true))
	return cmd
}

func printSummary(s *fleet.DailySummary, closed []fleet.OpsDecision) {
	if s == nil {
		fmt.Println("Ops hasn't written a summary yet.")
	} else {
		fmt.Printf("%s\n\n%s\n", s.Day, s.Body)
	}
	if list := fleet.ClosedByOps(closed); list != "" {
		fmt.Printf("\n%s\n", list)
	}
}

func newSummarySaveCmd(client *ipc.Client, use, short string, updates bool) *cobra.Command {
	var useStdin bool
	cmd := &cobra.Command{
		Use: use, Short: short, Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			source := bodyFromArg
			if useStdin {
				source = bodyFromStdin
			}
			body, err := resolveBodyInput(args, source, cmd.InOrStdin(), "summary")
			if err != nil {
				return err
			}
			var s fleet.DailySummary
			if err := client.Post(cmdCtx(cmd), "/api/summary", api.WriteSummaryRequest{Body: body, Update: updates}, &s); err != nil {
				return err
			}
			fmt.Printf("saved the summary for %s\n", s.Day)
			return nil
		},
	}
	cmd.Flags().BoolVar(&useStdin, "stdin", false, "Read the summary from stdin")
	return cmd
}
