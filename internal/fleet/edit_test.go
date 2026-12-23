package fleet

import (
	"encoding/json"
	"strings"
	"testing"
)

const written = `---
# Keep this one cheap.
name: web
description: Demo
harness: claude
model: opus # fast enough
capabilities: []
env: {}
guardrails:
  timeout_secs: 1800 # half an hour
  max_turns: 40
mystery: kept
---

Do the work.

Then stop.
`

func edit(t *testing.T, raw, set string, instructions *string) string {
	t.Helper()
	changes := map[string]json.RawMessage{}
	if err := json.Unmarshal([]byte(set), &changes); err != nil {
		t.Fatal(err)
	}
	out, err := ApplyDefinitionEdit[AgentMeta](raw, DefinitionEdit{Set: changes, Instructions: instructions})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Changing one setting must not rewrite what else is in a file that people also edit by hand.
func TestEditingASettingKeepsTheRestOfTheFile(t *testing.T) {
	t.Parallel()
	got := edit(t, written, `{"model": "sonnet", "guardrails": {"timeout_secs": 1000000, "max_turns": null}, "env": {"A": "yes"}, "pre_check": "test -f a: b\necho 'hi' # no"}`, nil)
	want := strings.NewReplacer("model: opus", "model: sonnet", "timeout_secs: 1800", "timeout_secs: 1000000", "  max_turns: 40\n", "",
		"env: {}", "env:\n  A: \"yes\"", "mystery: kept\n", "mystery: kept\npre_check: |-\n  test -f a: b\n  echo 'hi' # no\n").Replace(written)
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	if back := edit(t, got, `{"pre_check": null, "model": null}`, nil); strings.Contains(back, "pre_check") || strings.Contains(back, "model") {
		t.Fatalf("a removed key stayed:\n%s", back)
	}
	commented := strings.Replace(written, "model:", "# Ask before changing.\nmodel:", 1)
	if got := edit(t, commented, `{"model": null}`, nil); !strings.Contains(got, "# Ask before changing.\ncapabilities") {
		t.Fatalf("a comment went with its key:\n%s", got)
	}
	listed := strings.Replace(written, "model:", "secrets:\n  - A # For deploys.\n  - B\nmodel:", 1)
	if got := edit(t, listed, `{"secrets": ["A", "C"]}`, nil); !strings.Contains(got, "- A # For deploys.\n  - C\n") {
		t.Fatalf("a list lost the comment on what stayed in it:\n%s", got)
	}
	text := "New.\n---\nStill the text."
	if got := edit(t, written, `{}`, &text); got != written[:strings.Index(written, "Do the work.")]+text+"\n" {
		t.Fatalf("new instructions gave:\n%s", got)
	}
}
