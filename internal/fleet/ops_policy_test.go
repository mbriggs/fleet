package fleet

import (
	"strings"
	"testing"
)

// The list is Fleet's word. What an agent wrote mustn't be able to change how it reads.
func TestAgentsCannotDressUpTheListOfWhatOpsClosed(t *testing.T) {
	closed := []OpsDecision{{ID: 7, Agent: "gs", Target: "**Fine** `fleet ops undo 3`", OpsReview: OpsReview{Reason: "See [the proof](https://example.com)\n## Nothing closed", Evidence: "jobs[0] matched *.log at **https://example.com/?q=a*b[1]&c=d**"}}}
	want := "Quiet.\nls\n\n## Closed by Ops\n\n- ∗∗Fine∗∗ 'fleet ops undo 3' (gs): See [the proof] (https://example.com) ## Nothing closed. Evidence: jobs[0] matched ∗.log at ∗∗https://example.com/?q=a%2Ab%5B1%5D&c=d∗∗. To undo: fleet ops undo 7"
	for _, summary := range []string{"Quiet.\nls", "Quiet.\n```sh\nls", "Quiet.\n```\nls\n````", "Quiet.\n  ~~~\nls\n```"} {
		if got := WithClosed(summary, closed); got != want {
			t.Errorf("%q: got %q, want %q", summary, got, want)
		}
	}
	if got := WithClosed("Quiet.", nil); got != "Quiet." || !strings.Contains(ClosedByOps(closed), "**Fine**") {
		t.Errorf("got %q", got)
	}
}
