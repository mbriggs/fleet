package main

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/ipc"
	"github.com/spf13/cobra"
)

func newReviewCmd(client *ipc.Client) *cobra.Command {
	var r fleet.OpsReview
	var asJSON bool
	cmd := &cobra.Command{Use: "review <ref> <reasoning>", Short: "Record an Ops verdict without posting a reply", Args: cobra.MinimumNArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		r.Reason = strings.Join(args[1:], " ")
		var a fleet.OpsDecision
		if err := client.Post(cmdCtx(cmd), "/api/threads/"+enc(args[0])+"/review", r, &a); err != nil {
			return err
		}
		if asJSON {
			return printJSON(a)
		}
		fmt.Printf("Ops #%d %s: %s\n", a.ID, a.Action, a.Result)
		return nil
	}}
	f := cmd.Flags()
	f.Int64Var(&r.Revision, "revision", 0, "Revision reviewed (required)")
	f.StringVar(&r.Action, "verdict", "", "escalate, recommend-dismiss, recommend-verify, dispatch or watching")
	f.StringVar(&r.Evidence, "evidence", "", "Supporting observation or reference")
	f.StringVar(&r.Expected, "expected", "", "Expected outcome")
	f.StringVar(&r.Revisit, "revisit", "", "Condition for reconsideration (watching)")
	f.StringVar(&r.Question, "question", "", "Read-only follow-up for the owner (dispatch)")
	f.BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func newOpsCmd(client *ipc.Client) *cobra.Command {
	cmd := &cobra.Command{Use: "ops", Short: "Inspect Ops decisions"}
	var f fleet.OpsFilter
	var asJSON bool
	log := &cobra.Command{Use: "log", Short: "Show Ops actions and outcomes", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		q := url.Values{"agent": {f.Agent}, "thread": {f.Thread}, "action": {f.Action}, "day": {f.Day}, "before": {strconv.FormatInt(f.Before, 10)}, "corrected": {strconv.FormatBool(f.Corrected)}, "limit": {strconv.Itoa(f.Limit)}}
		var list []fleet.OpsDecision
		if err := client.Get(cmdCtx(cmd), "/api/ops?"+q.Encode(), &list); err != nil {
			return err
		}
		if asJSON {
			return printJSON(list)
		}
		for _, a := range list {
			fmt.Printf("#%d %s %s %s %s\n    %s (%s)\n", a.ID, a.At.String(), a.Agent, a.Action, a.Target, a.Reason, a.Result)
		}
		return nil
	}}
	flags := log.Flags()
	flags.StringVar(&f.Thread, "thread", "", "Thread reference")
	flags.StringVar(&f.Agent, "agent", "", "Workspace")
	flags.StringVar(&f.Day, "day", "", "UTC date YYYY-MM-DD")
	flags.StringVar(&f.Action, "action", "", "Action or verdict")
	flags.Int64Var(&f.Before, "before", 0, "Decisions older than ID")
	flags.IntVar(&f.Limit, "limit", 100, "Page size (max 500)")
	flags.BoolVar(&f.Corrected, "corrected", false, "Only corrected decisions")
	flags.BoolVar(&asJSON, "json", false, "Output JSON")
	cmd.AddCommand(log)
	return cmd
}
