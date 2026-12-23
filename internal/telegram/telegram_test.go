package telegram

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"unicode/utf16"

	"github.com/mbriggs/fleet/internal/daemon"
	"github.com/mbriggs/fleet/internal/fleet"
)

func TestMarkdownToTelegramHTMLOpsReportAndInlineRules(t *testing.T) {
	t.Parallel()
	md := strings.Join([]string{
		"Two are running right now: `infra-review` (started 18:02Z) and `issues` (started 18:10Z).",
		"",
		"**Production (`infra`, last run 18:02Z):** no problems.",
		"- All 35 prod alarms are OK.",
		"- **#530:** artwork files have no copy outside us-east-1.",
		"- **Access gap:** the `gs-agent-diagnostics` role can't read S3 inventory.",
		"",
		"**Weekly report (`infra-retro`):** today's run was a rehearsal.",
	}, "\n")

	want := strings.Join([]string{
		"Two are running right now: <code>infra-review</code> (started 18:02Z) and <code>issues</code> (started 18:10Z).",
		"",
		"<b>Production (</b><code>infra</code><b>, last run 18:02Z):</b> no problems.",
		"• All 35 prod alarms are OK.",
		"• <b>#530:</b> artwork files have no copy outside us-east-1.",
		"• <b>Access gap:</b> the <code>gs-agent-diagnostics</code> role can't read S3 inventory.",
		"",
		"<b>Weekly report (</b><code>infra-retro</code><b>):</b> today's run was a rehearsal.",
	}, "\n")

	if got := MarkdownToTelegramHTML(md); got != want {
		t.Fatalf("ops report mismatch:\ngot:\n%s\n\nwant:\n%s", got, want)
	}

	if got, want := MarkdownToTelegramHTML(
		"Check `gs_agent_diagnostics` and my_var_name with *em*, **strong**, ~~old~~, and <agent[:routine]> & <brief>.",
	), "Check <code>gs_agent_diagnostics</code> and my_var_name with <i>em</i>, <b>strong</b>, <s>old</s>, and &lt;agent[:routine]&gt; &amp; &lt;brief&gt;."; got != want {
		t.Fatalf("inline mismatch:\ngot:  %q\nwant: %q", got, want)
	}

	if got := MarkdownToTelegramHTML("**`only-code`**"); got != "<code>only-code</code>" {
		t.Fatalf("bold only-code mismatch: %q", got)
	}

	if got, want := MarkdownToTelegramHTML("## **Status** for `gs`\nAll good"), "<b>Status for </b><code>gs</code>\nAll good"; got != want {
		t.Fatalf("heading mismatch:\ngot:  %q\nwant: %q", got, want)
	}
}

func TestMarkdownToTelegramHTMLBlocksLinksTablesAndRules(t *testing.T) {
	t.Parallel()
	md := strings.Join([]string{
		"# Summary",
		"",
		"1. First item",
		"   - Nested bullet",
		"2. Second item",
		"",
		"- [x] Done",
		"- [ ] Pending",
		"",
		"> Outer quote",
		"> > Nested quote",
		"",
		"```rust",
		"fn main() {",
		`    println!("1 < 2 && 3 > 1");`,
		"}",
		"```",
		"",
		"| Agent | State |",
		"| --- | --- |",
		"| `gs` | OK |",
		"| `ops` | Idle |",
		"",
		"---",
		"",
		"See [PR #422](https://github.com/org/repo/pull/422), [`code link`](https://example.com/a?x=1&y=2), [local](crates/fleet-core/src/agent.rs), [xss](javascript:alert(1)), and ![badge](https://example.com/b.png).",
	}, "\n")

	html := MarkdownToTelegramHTML(md)
	checks := []string{
		"<b>Summary</b>\n\n1. First item\n  • Nested bullet\n2. Second item",
		"☑ Done\n☐ Pending",
		"<blockquote>Outer quote\nNested quote</blockquote>",
		`<pre><code class="language-rust">fn main() {` + "\n" + `    println!("1 &lt; 2 &amp;&amp; 3 &gt; 1");` + "\n" + `}</code></pre>`,
		"<pre>Agent | State\n------+------\ngs    | OK\nops   | Idle</pre>",
		"\n\n———\n\n",
		`<a href="https://github.com/org/repo/pull/422">PR #422</a>`,
		`<a href="https://example.com/a?x=1&amp;y=2">code link</a>`,
		"local (crates/fleet-core/src/agent.rs)",
		", xss,",
		`<a href="https://example.com/b.png">badge</a>`,
	}
	for _, want := range checks {
		if !strings.Contains(html, want) {
			t.Errorf("missing expected substring %q\nin output:\n%s", want, html)
		}
	}
	if strings.Contains(html, "<blockquote><blockquote>") {
		t.Errorf("nested blockquote was not flattened:\n%s", html)
	}
	if strings.Contains(html, "javascript:") {
		t.Errorf("unsafe javascript: href leaked:\n%s", html)
	}
}

func TestFormatNotificationsQuestionsSplittingAndStrip(t *testing.T) {
	t.Parallel()
	gs, _ := fleet.ParseAgentID("gs")

	ops := fleet.AgentID("ops")
	if got := FormatNotificationHTML(&ops, "I paused the job."); got != "I paused the job." {
		t.Fatal(got)
	}
	if got, want := FormatNotificationHTML(&gs, "Deploy #529 finished (`completed`)."),
		"Deploy #529 finished (<code>completed</code>).\n\n<i>— gs</i>"; got != want {
		t.Fatalf("short inline notification mismatch:\ngot:  %q\nwant: %q", got, want)
	}
	if got, want := FormatNotificationHTML(&gs, "**gs:infra failed**\n\nworkspace error\n\n```\npnpm: command not found\n```"),
		"<b>gs:infra failed</b>\n\nworkspace error\n\n<pre>pnpm: command not found</pre>\n\n<i>— gs</i>"; got != want {
		t.Fatalf("multiline notification mismatch:\ngot:  %q\nwant: %q", got, want)
	}
	longSingleLine := strings.Repeat("word ", 25) + "end."
	if got, want := FormatNotificationHTML(&gs, longSingleLine),
		longSingleLine+"\n\n<i>— gs</i>"; got != want {
		t.Fatalf("long single-line notification mismatch:\ngot:  %q\nwant: %q", got, want)
	}
	if got, want := FormatNotificationHTML(&gs, "# Weekly Report\n- Item 1"),
		"<b>Weekly Report</b>\n• Item 1\n\n<i>— gs</i>"; got != want {
		t.Fatalf("heading notification mismatch:\ngot:  %q\nwant: %q", got, want)
	}
	if got, want := FormatNotificationHTML(&gs, "- Finding 1\n- Finding 2"),
		"• Finding 1\n• Finding 2\n\n<i>— gs</i>"; got != want {
		t.Fatalf("list notification mismatch:\ngot:  %q\nwant: %q", got, want)
	}
	if got, want := FormatQuestionHTML(&gs, "Run `deploy` now?\n- Yes\n- No"),
		"Run <code>deploy</code> now?\n• Yes\n• No\n\n<i>— gs</i>"; got != want {
		t.Fatalf("question mismatch:\ngot:  %q\nwant: %q", got, want)
	}
	if got, want := FormatQuestionHTML(nil, "Proceed?"),
		"Proceed?"; got != want {
		t.Fatalf("unscoped question mismatch:\ngot:  %q\nwant: %q", got, want)
	}
	longBulletQ := "**gs:infra can't read AWS**\n\n- **Error:** " + strings.Repeat("details ", 16) + "end.\n- **Needed:** unlock 1Password and retry."
	gotLongQ := FormatQuestionHTML(&gs, longBulletQ)
	if !strings.Contains(gotLongQ, "end.\n\n• <b>Needed:</b>") {
		t.Fatalf("expected blank line between long list items:\n%s", gotLongQ)
	}

	// Balanced tag splitting inside <pre><code>.
	codeHTML := `<pre><code class="language-rust">line1` + "\nline2\nline3\nline4</code></pre>"
	parts := SplitTelegramHTML(codeHTML, 12, 5)
	if len(parts) != 2 ||
		parts[0] != `<pre><code class="language-rust">line1`+"\nline2</code></pre>" ||
		parts[1] != `<pre><code class="language-rust">line3`+"\nline4</code></pre>" {
		t.Fatalf("unexpected code split: %#v", parts)
	}

	// Paragraph boundary split.
	paras := SplitTelegramHTML("<b>First paragraph</b>\n\nSecond paragraph", 20, 4)
	if len(paras) != 2 || paras[0] != "<b>First paragraph</b>" || paras[1] != "Second paragraph" {
		t.Fatalf("unexpected para split: %#v", paras)
	}

	// Truncation closes tags BEFORE suffix.
	boldLong := "<b>" + strings.Repeat("a", 60) + "</b>"
	trunc := SplitTelegramHTML(boldLong, 25, 2)
	if len(trunc) != 2 ||
		trunc[0] != "<b>"+strings.Repeat("a", 25)+"</b>" ||
		trunc[1] != "<b>"+strings.Repeat("a", 12)+"</b>\n…[truncated]" {
		t.Fatalf("unexpected truncation: %#v", trunc)
	}

	// Surrogate-pair emojis count as 2 UTF-16 units each.
	emojiChunks := SplitTelegramHTML(strings.Repeat("🚀", 5), 6, 4)
	if len(emojiChunks) != 2 || emojiChunks[0] != "🚀🚀🚀" || emojiChunks[1] != "🚀🚀" {
		t.Fatalf("unexpected emoji split: %#v", emojiChunks)
	}

	// Strip HTML.
	if got, want := StripTelegramHTML(`<b>Fallback:</b> use <code>&lt;agent&gt;</code> &amp; &quot;retry&quot;`),
		`Fallback: use <agent> & "retry"`; got != want {
		t.Fatalf("strip mismatch: got %q want %q", got, want)
	}
}

func TestClientValidationClassificationAndEntityFallback(t *testing.T) {
	t.Parallel()
	if _, err := NewClient("secret-token", 0, ""); err == nil {
		t.Fatal("expected error for zero user ID")
	}
	if _, err := NewClient("secret-token", -100, ""); err == nil {
		t.Fatal("expected error for negative user ID")
	}
	if _, err := NewClient("bad/token", 42, ""); err == nil {
		t.Fatal("expected error for bad token")
	}
	if _, err := NewClient("secret-token", 42, "http://evil.example"); err == nil {
		t.Fatal("expected error for non-https non-loopback base URL")
	}

	client, err := NewClient("12345:SECRET_TOKEN", 42, "http://127.0.0.1:9999")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if redacted := client.redact("failed POST https://api.telegram.org/bot12345:SECRET_TOKEN/sendMessage"); strings.Contains(redacted, "SECRET_TOKEN") {
		t.Fatalf("token was not redacted: %s", redacted)
	}

	isBotFalse := false
	// Group chat dropped.
	if _, ok := client.classifyUpdate(tgUpdate{
		UpdateID: 1,
		Message: &tgMessage{
			From: &tgUser{ID: 42, IsBot: &isBotFalse},
			Chat: tgChat{ID: -999, Type: "group"},
			Text: "hello",
		},
	}); ok {
		t.Fatal("expected group chat dropped")
	}
	// Forwarded message dropped.
	fwdDate := int64(1700000000)
	if _, ok := client.classifyUpdate(tgUpdate{
		UpdateID: 2,
		Message: &tgMessage{
			From:        &tgUser{ID: 42, IsBot: &isBotFalse},
			Chat:        tgChat{ID: 42, Type: "private"},
			Text:        "/run deploy",
			ForwardDate: &fwdDate,
		},
	}); ok {
		t.Fatal("expected forwarded message dropped")
	}
	// Inline callback without private message dropped.
	if _, ok := client.classifyUpdate(tgUpdate{
		UpdateID: 3,
		CallbackQuery: &tgCallbackQuery{
			ID:   "cb-inline",
			From: tgUser{ID: 42, IsBot: &isBotFalse},
			Data: "ask:q1:0",
		},
	}); ok {
		t.Fatal("expected inline callback dropped")
	}
	// Valid private DM callback accepted.
	v, ok := client.classifyUpdate(tgUpdate{
		UpdateID: 4,
		CallbackQuery: &tgCallbackQuery{
			ID:      "cb2",
			From:    tgUser{ID: 42, IsBot: &isBotFalse},
			Message: &tgMessage{Chat: tgChat{ID: 42, Type: "private"}},
			Data:    "ask:q1:1",
		},
	})
	if !ok || v.Event.Kind != InboundCallbackAnswer || v.Event.OptionIndex != 1 {
		t.Fatalf("unexpected callback classification: ok=%v v=%+v", ok, v)
	}

	// HTTP 400 entity-parse fallback to plain text using in-memory RoundTripper.
	var mu sync.Mutex
	var calls []sendMessagePayload
	client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(req.Body)
		var p sendMessagePayload
		_ = json.Unmarshal(raw, &p)
		mu.Lock()
		calls = append(calls, p)
		n := len(calls)
		mu.Unlock()
		if n == 1 {
			return jsonHTTPResp(400, `{"ok":false,"error_code":400,"description":"Bad Request: can't parse entities: unsupported start tag"}`), nil
		}
		return jsonHTTPResp(200, `{"ok":true,"result":{"message_id":999}}`), nil
	})

	msgIDs, err := client.SendMessage(context.Background(), "**bold** & `code`")
	if err != nil {
		t.Fatalf("SendMessage with fallback: %v", err)
	}
	if len(msgIDs) != 1 || msgIDs[0] != "999" || len(calls) != 2 {
		t.Fatalf("expected 2 attempts returning msgID 999, got ids=%v calls=%d", msgIDs, len(calls))
	}
	if calls[0].ParseMode != "HTML" || calls[1].ParseMode != "" || calls[1].Text != "bold & code" {
		t.Fatalf("unexpected fallback payloads: %+v", calls)
	}
}

func TestBridgeSlashCommandsOffsetPersistenceAndOpsReply(t *testing.T) {
	t.Parallel()
	paths := fleet.PathsFromRoot(t.TempDir(), 0)
	d, err := daemon.Boot(context.Background(), paths, fleet.DefaultConfig(), nil)
	if err != nil {
		t.Fatalf("Boot: %v", err)
	}
	t.Cleanup(func() { d.Shutdown() })

	opsID, _ := fleet.ParseAgentID("ops")
	scriptH := fleet.HarnessScript
	if _, err := d.CreateAgent(fleet.OperatorCaller(), daemon.CreateAgentInput{
		Name:     opsID,
		Template: fleet.TemplateOps,
		Harness:  &scriptH,
	}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	retroID, _ := fleet.ParseRoutineID("retro")
	desc := "Retro"
	instr := "echo ok\n"
	if _, err := d.CreateRoutine(fleet.OperatorCaller(), opsID, daemon.CreateRoutineInput{
		Name:         retroID,
		Template:     fleet.RoutineTemplateDefault,
		Description:  &desc,
		Instructions: &instr,
	}); err != nil {
		t.Fatalf("CreateRoutine: %v", err)
	}

	ctx := context.Background()
	if st := HandleSlashCommand(ctx, d, "status", ""); !strings.Contains(st, "Agents: 1") {
		t.Fatalf("unexpected status: %s", st)
	}
	if agents := HandleSlashCommand(ctx, d, "agents", ""); !strings.Contains(agents, "ops") || !strings.Contains(agents, "retro") {
		t.Fatalf("unexpected agents: %s", agents)
	}
	if r := HandleSlashCommand(ctx, d, "run", "ops:retro"); !strings.Contains(r, "Started 'ops:retro'") {
		t.Fatalf("unexpected run: %s", r)
	}
	if p := HandleSlashCommand(ctx, d, "pause", "ops:retro"); !strings.Contains(p, "paused 'ops:retro'") {
		t.Fatalf("unexpected pause: %s", p)
	}
	if u := HandleSlashCommand(ctx, d, "unpause", "ops:retro"); !strings.Contains(u, "unpaused 'ops:retro'") {
		t.Fatalf("unexpected unpause: %s", u)
	}
	if m := HandleSlashCommand(ctx, d, "memory", "nothing"); m != "No memory matches." {
		t.Fatalf("unexpected memory: %s", m)
	}
	if h := HandleSlashCommand(ctx, d, "unknown", ""); !strings.Contains(h, "Commands:") {
		t.Fatalf("unexpected help: %s", h)
	}

	// Offset persistence for rejected-only batch.
	client, _ := NewClient("TEST_TOKEN", 42, "http://127.0.0.1:9")
	client.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jsonHTTPResp(200, `{"ok":true,"result":{"message_id":1}}`), nil
	})
	rawNext := int64(15)
	next := processUpdateBatch(ctx, client, d, 10, PollBatch{NextOffset: &rawNext})
	if next != 15 {
		t.Fatalf("expected offset 15, got %d", next)
	}
	stored, err := d.GetTelegramOffset(ctx)
	if err != nil || stored != 15 {
		t.Fatalf("expected persisted offset 15, got %d err=%v", stored, err)
	}

	// Failed resumed ops session emits Error (failed), never resending stale summary.
	md := "---\nname: ops\ndescription: Ops\nharness: script\nworkspace: readonly\ndelivery: report\nchannel: telegram_default\n---\n" +
		"echo \"FLEET_SESSION_ID=c1\"\nif [ -n \"${FLEET_RESUME_SESSION_ID:-}\" ]; then\n  exit 2\nfi\necho \"FLEET_SUMMARY=first-reply\"\n"
	if _, err := d.UpdateAgentSource(fleet.OperatorCaller(), opsID, md, nil); err != nil {
		t.Fatalf("UpdateAgentSource: %v", err)
	}
	s1, err := d.SendMessage(ctx, fleet.OperatorCaller(), opsID, "hi", nil)
	if err != nil {
		t.Fatalf("SendMessage 1: %v", err)
	}
	d1, err := d.WaitForSession(ctx, s1.ID)
	if err != nil {
		t.Fatalf("WaitForSession 1: %v", err)
	}
	if got := daemon.FormatTelegramReply(d1); got != "first-reply" {
		t.Fatalf("expected first-reply, got %q", got)
	}

	s2, err := d.SendMessage(ctx, fleet.OperatorCaller(), opsID, "fail now", nil)
	if err != nil {
		t.Fatalf("SendMessage 2: %v", err)
	}
	d2, err := d.WaitForSession(ctx, s2.ID)
	if err != nil {
		t.Fatalf("WaitForSession 2: %v", err)
	}
	if got := daemon.FormatTelegramReply(d2); !strings.HasPrefix(got, "I couldn’t finish") || strings.Contains(got, "first-reply") {
		t.Fatalf("expected a direct reply without stale summary, got %q", got)
	}
}

func FuzzMarkdownToTelegramHTML(f *testing.F) {
	seeds := []string{
		"**Production (`infra`):** <script>alert(1)</script>",
		"- [x] Done\n- [ ] Pending\n> > Nested",
		"```go\nfmt.Println(1 < 2 && 3 > 1)\n```",
		"[xss](javascript:alert(1)) [ok](https://example.com/?a=1&b=2)",
		"| A | B |\n|---|---|\n| `1` | 🚀🚀🚀 |",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, md string) {
		html := MarkdownToTelegramHTML(md)
		if strings.Contains(strings.ToLower(html), "<script") {
			t.Fatalf("unescaped <script> leaked: %s", html)
		}
		assertBalancedTags(t, html)

		chunks := SplitTelegramHTML(html, 64, 5)
		for _, ch := range chunks {
			assertBalancedTags(t, ch)
			visible := visibleUTF16Len(ch)
			if visible > 64 {
				t.Fatalf("chunk exceeded UTF-16 budget 64 (got %d): %q", visible, ch)
			}
		}
	})
}

func assertBalancedTags(t *testing.T, html string) {
	t.Helper()
	var stack []string
	for _, tok := range tokenizeTelegramHTML(html) {
		switch tok.kind {
		case tokOpenTag:
			if tok.close == "" {
				t.Fatalf("unexpected unsupported open tag %q in %q", tok.raw, html)
			}
			stack = append(stack, tok.close)
		case tokCloseTag:
			if len(stack) == 0 {
				t.Fatalf("unmatched close tag in %q", html)
			}
			stack = stack[:len(stack)-1]
		default:
			// Plain runes and HTML entities do not change tag balance.
		}
	}
	if len(stack) != 0 {
		t.Fatalf("unclosed tags %v in %q", stack, html)
	}
}

func visibleUTF16Len(html string) int {
	plain := StripTelegramHTML(html)
	return len(utf16.Encode([]rune(plain)))
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func jsonHTTPResp(code int, body string) *http.Response {
	return &http.Response{
		StatusCode: code,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}
