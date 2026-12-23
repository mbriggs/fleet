package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/mbriggs/fleet/internal/api"
	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/harness"
	"github.com/mbriggs/fleet/internal/ipc"
)

func newSessionsCmd(client *ipc.Client) *cobra.Command {
	var agent string
	var limit int
	var asJSON, noSkips bool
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
			if noSkips {
				u += "&skips_since=" + encQuery(time.Now().UTC().Format(time.RFC3339))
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
					strings.TrimSpace(s.CreatedAt.Time.UTC().Format("2006-01-02 15:04 UTC")+" "+string(s.Outcome)),
				)
			}
			return nil
		},
	}
	bindAgentAndJobFlag(cmd, &agent, "Filter by agent name")
	cmd.Flags().IntVar(&limit, "limit", 20, "Maximum sessions to list")
	cmd.Flags().BoolVar(&noSkips, "no-skips", false, "Leave out checks that found nothing to do")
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

type attachLaunchMode uint8

const (
	attachDirect attachLaunchMode = iota
	attachInRex
)

func buildAttachInvocation(detail api.SessionDetailResponse, mode attachLaunchMode) (program string, args []string, workdir string, err error) {
	if detail.Session.NativeSessionID == nil || strings.TrimSpace(*detail.Session.NativeSessionID) == "" {
		return "", nil, "", errors.New("session has no native harness session ID to attach to")
	}
	nativeID, err := fleet.ValidateNativeSessionID(*detail.Session.NativeSessionID)
	if err != nil {
		return "", nil, "", err
	}
	canonWorkdir, err := filepath.EvalSymlinks(detail.Session.Workdir)
	if err != nil {
		return "", nil, "", fmt.Errorf("invalid session workdir '%s': %w", detail.Session.Workdir, err)
	}
	spec := harness.For(detail.Session.Harness).BuildInteractiveAttach(nativeID)
	if mode == attachInRex {
		rexArgs := append([]string{"win", "new", "--cwd=" + canonWorkdir, "--", spec.Program}, spec.Args...)
		return "rex", rexArgs, "", nil
	}
	return spec.Program, spec.Args, canonWorkdir, nil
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
			mode := attachDirect
			if useRex {
				mode = attachInRex
			}
			prog, progArgs, dir, err := buildAttachInvocation(detail, mode)
			if err != nil {
				return err
			}
			c := exec.CommandContext(cmdCtx(cmd), prog, progArgs...)
			c.Dir = dir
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

type bodySource uint8

const (
	bodyFromArg bodySource = iota
	bodyFromStdin
)

func resolveBodyInput(args []string, source bodySource, r io.Reader, label string) (string, error) {
	if source == bodyFromStdin {
		if len(args) > 0 {
			return "", fmt.Errorf("pass either --stdin or a positional %s argument, not both", label)
		}
		return readTextFrom(r, label, 64*1024)
	}
	if len(args) == 0 {
		return "", fmt.Errorf("pass a %s argument or --stdin", label)
	}
	if strings.TrimSpace(args[0]) == "" {
		return "", fmt.Errorf("%s cannot be empty", label)
	}
	return args[0], nil
}

func newAskCmd(client *ipc.Client) *cobra.Command {
	var options []string
	var waitSecs uint64
	var asJSON, useStdin bool
	cmd := &cobra.Command{
		Use:   "ask [question]",
		Short: "Ask the human a question (scoped inside a running session; exits 75 when parked)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			source := bodyFromArg
			if useStdin {
				source = bodyFromStdin
			}
			body, err := resolveBodyInput(args, source, cmd.InOrStdin(), "question")
			if err != nil {
				return err
			}
			req := api.AskRequest{
				Body:    body,
				Options: options,
			}
			if cmd.Flags().Changed("wait-secs") {
				req.WaitSecs = &waitSecs
			}
			var resp fleet.AskOutcome
			if err := client.Post(cmdCtx(cmd), "/api/questions/ask", req, &resp); err != nil {
				return err
			}
			format := outputFormatText
			if asJSON {
				format = outputFormatJSON
			}
			code, err := renderAskResponse(resp, format)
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
	cmd.Flags().BoolVar(&useStdin, "stdin", false, "Read question body from stdin")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

type outputFormat uint8

const (
	outputFormatText outputFormat = iota
	outputFormatJSON
)

func renderAskResponse(resp fleet.AskOutcome, format outputFormat) (int, error) {
	if format == outputFormatJSON {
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
	var useStdin bool
	cmd := &cobra.Command{
		Use:   "notify [body]",
		Short: "Send a fire-and-forget notification",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			source := bodyFromArg
			if useStdin {
				source = bodyFromStdin
			}
			body, err := resolveBodyInput(args, source, cmd.InOrStdin(), "notification body")
			if err != nil {
				return err
			}
			req := api.NotifyRequest{Body: body}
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
	cmd.Flags().BoolVar(&useStdin, "stdin", false, "Read notification body from stdin")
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
