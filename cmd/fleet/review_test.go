package main

import (
	"regexp"
	"strings"
	"testing"

	"github.com/mbriggs/fleet/internal/fleet"
)

// Ops copies the examples in its instructions, so one that the command refuses would stop its reviews.
func TestTheReviewCommandTakesTheExamplesOpsIsGiven(t *testing.T) {
	def := fleet.BuildTemplateRoutine("review", fleet.RoutineTemplateReview, nil, nil, "")
	seen := map[string]bool{}
	for _, line := range strings.Split(def.Instructions, "\n") {
		words, ok := strings.CutPrefix(line, "fleet thread review ")
		if !ok {
			continue
		}
		args := regexp.MustCompile(`'[^']*'|\S+`).FindAllString(words, -1)
		for i := range args {
			args[i] = strings.Trim(args[i], "'")
		}
		cmd := newReviewCmd(nil)
		if err := cmd.ParseFlags(args); err != nil {
			t.Fatalf("%s: %v", line, err)
		}
		f := cmd.Flags()
		text := func(name string) string { return f.Lookup(name).Value.String() }
		risks, err := f.GetStringSlice("rules-out")
		if err != nil {
			t.Fatal(err)
		}
		r := fleet.OpsReview{Action: text("verdict"), Evidence: text("evidence"), Question: text("question"), Ground: fleet.OpsGround(text("ground")), DuplicateOf: text("duplicate-of"), RuledOut: risks}
		if f.NArg() != 2 || !r.IsReview() || text("revision") == "0" || r.Evidence == "" || text("expected") == "" {
			t.Errorf("%s: %+v, %q", line, r, f.Args())
		}
		if r.Action == "watching" && text("revisit") == "" {
			t.Errorf("%s: watches for nothing", line)
		}
		if (r.Action == "dispatch") != (r.Question != "") {
			t.Errorf("%s: a question goes with dispatch", line)
		}
		if r.Action == "dismiss" {
			if err := r.ValidateDismissal(); err != nil || len(r.Unknowns()) > 0 {
				t.Errorf("%s: %v, %v", line, err, r.Unknowns())
			}
		}
		seen[r.Action] = true
	}
	for _, verdict := range []string{"dismiss", "recommend-dismiss", "recommend-verify", "watching", "dispatch", "escalate"} {
		if !seen[verdict] {
			t.Errorf("no example of %s", verdict)
		}
	}
}
