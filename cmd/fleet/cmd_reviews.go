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
		if a.Held != "" {
			fmt.Printf("Left for the operator: %s\n", a.Held)
		}
		return nil
	}}
	f := cmd.Flags()
	f.Int64Var(&r.Revision, "revision", 0, "Revision reviewed (required)")
	f.StringVar(&r.Action, "verdict", "", "escalate, recommend-dismiss, recommend-verify, dispatch, watching or dismiss")
	f.StringVar(&r.Evidence, "evidence", "", "Supporting observation or reference")
	f.StringVar(&r.Expected, "expected", "", "Expected outcome")
	f.StringVar(&r.Revisit, "revisit", "", "Condition for reconsideration (watching)")
	f.StringVar(&r.Question, "question", "", "Read-only follow-up for the owner (dispatch)")
	f.StringVar((*string)(&r.Ground), "ground", "", "Why it can be closed: cleared, answered or duplicate (dismiss)")
	f.StringVar(&r.DuplicateOf, "duplicate-of", "", "The other open thread that covers it (dismiss)")
	f.StringSliceVar(&r.RuledOut, "rules-out", nil, "Risks you checked and ruled out: "+strings.Join(fleet.OpsRisks, ",")+" (dismiss)")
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
	addOpsClosingCmds(cmd, client)
	return cmd
}

func printOpsPolicy(p fleet.OpsPolicy) {
	if p.Level == fleet.OpsLevelDismiss {
		fmt.Printf("Ops may dismiss threads: %d of %d today\n", p.ClosedToday, p.DailyLimit)
	} else {
		fmt.Println("Ops may not close threads")
	}
	if p.StoppedBy != 0 {
		fmt.Printf("Turned off because you corrected Ops #%d\n", p.StoppedBy)
	}
	if len(p.HumanOnly) > 0 {
		fmt.Println("Only you close:")
	}
	for _, h := range p.HumanOnly {
		if h.Agent != "" {
			fmt.Printf("  every thread of %s\n", h.Agent)
		} else {
			fmt.Printf("  %s %s\n", h.Thread, h.Title)
		}
	}
}

func addOpsClosingCmds(cmd *cobra.Command, client *ipc.Client) {
	cmd.AddCommand(&cobra.Command{Use: "policy", Short: "Show what Ops may close by itself", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		var p fleet.OpsPolicy
		if err := client.Get(cmdCtx(cmd), "/api/ops/policy", &p); err != nil {
			return err
		}
		printOpsPolicy(p)
		return nil
	}}, &cobra.Command{Use: "allow <off|dismiss>", Short: "Choose what Ops may close by itself", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		var p fleet.OpsPolicy
		if err := client.Get(cmdCtx(cmd), "/api/ops/policy", &p); err != nil {
			return err
		}
		if err := client.Put(cmdCtx(cmd), "/api/ops/policy", map[string]any{"level": args[0], "revision": p.Revision}, &p); err != nil {
			return err
		}
		printOpsPolicy(p)
		return nil
	}})
	for _, keep := range []struct {
		use, short string
		on         bool
	}{{"keep", "Leave a thread, or an agent's threads, for you to close", true}, {"unkeep", "Let a thread or an agent's threads be closed again", false}} {
		var agent string
		c := &cobra.Command{Use: keep.use + " [thread]", Short: keep.short, Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			var p fleet.OpsPolicy
			if err := client.Put(cmdCtx(cmd), "/api/ops/human-only", fleet.HumanOnlyChange{Agent: fleet.AgentID(agent), Thread: strings.Join(args, ""), On: keep.on}, &p); err != nil {
				return err
			}
			printOpsPolicy(p)
			return nil
		}}
		c.Flags().StringVar(&agent, "agent", "", "Every thread of this agent")
		cmd.AddCommand(c)
	}
	var why string
	undo := &cobra.Command{Use: "undo <decision>", Short: "Reopen a thread Ops closed, and stop it closing more", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		var a fleet.OpsDecision
		id := strings.TrimPrefix(args[0], "#")
		if err := client.Get(cmdCtx(cmd), "/api/ops/"+enc(id), &a); err != nil {
			return err
		}
		if a.Action != "dismiss" {
			return fleet.InvalidInput("Ops #" + id + " closed nothing")
		}
		if err := client.Post(cmdCtx(cmd), "/api/ops/"+enc(id)+"/correct", fleet.OpsCorrection{Reason: why}, &a); err != nil {
			return err
		}
		fmt.Printf("Ops #%s: %s\n", id, a.Result)
		return nil
	}}
	undo.Flags().StringVar(&why, "why", "This should not have been closed.", "What Ops got wrong")
	cmd.AddCommand(undo)
}
