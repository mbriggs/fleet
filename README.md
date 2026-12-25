# fleet

`fleet` is a local macOS daemon, CLI, and web dashboard that schedules and supervises coding agents across `claude`, `codex`, Antigravity `agy`, and shell scripts. Use it to run unattended automations and interactive repository handoffs on one machine, storing session state in SQLite and agent definitions and memory in local Markdown files.

## Ask your coding agent

Paste this prompt into your coding agent to inspect `fleet` against your setup before installing it:

```text
Read this repository and explain what `fleet` installs on my machine, what stays local, how it separates operator and agent permissions, and three concrete ways I could use it with my repositories and harnesses.
```

## Install and quick start

`fleet` targets macOS and runs as a user-level `launchd` service. You need Go 1.27+ to build from source, `~/.local/bin` on your `PATH`, and at least one authenticated harness CLI such as `claude`, `codex`, or `agy` if you want LLM agents instead of shell scripts.

1. Clone this repository, build the release binary, install `~/.local/bin/fleet`, sync the embedded `fleet` and `fleet-run` skills into any existing `~/.claude/skills`, `~/.agents/skills`, and `~/.gemini/config/skills` directories, and start `com.fleet.daemon`:

   ```sh
   git clone https://github.com/mbriggs/fleet.git
   cd fleet
   make install
   ```

2. Confirm that the daemon is running and inspect local prerequisites such as harnesses, PATH, and optional GitHub/terminal tools:

   ```sh
   fleet status
   fleet doctor
   ```

3. Open the authenticated localhost dashboard in your browser:

   ```sh
   fleet open
   ```

4. Create a workspace agent for an existing git repository, attach a named routine, and run it once in the foreground:

   ```sh
   fleet agent init my-app --harness claude --repo ~/src/my-app
   fleet routine init my-app:issue-triage --template issue-triage
   fleet run my-app:issue-triage --wait
   ```

   Routines with a `schedule` run automatically on their cron unless paused via `fleet pause my-app:issue-triage` (or `fleet pause my-app` to pause all routines on that workspace). Manual `fleet run my-app:issue-triage` runs immediately and streams into `my-app`'s unified conversation in the dashboard.

All local state lives under `$FLEET_HOME`, which defaults to `~/.local/share/fleet`. To remove the LaunchAgent, synced skills, and `~/.local/bin/fleet` while keeping `$FLEET_HOME` intact, run `fleet uninstall`. To delete `$FLEET_HOME` as well, pass `--purge`.

## Common usage

### One logical agent per workspace, plus `ops` and `home`

Each workspace gets one logical agent with one roster row, one unified conversation, and one agent memory file (`memory/agents/<name>.md`). That agent handles interactive dispatch (`send`, `ask`, `design`) and hosts any number of named recurring routines that run concurrently and share its memory.

- `ops` (template `ops`) is the top-level fleet coordinator, with cross-agent dispatch and routine management across the whole fleet. Fleet-wide recurring jobs like `retro` or `infra` live as routines under `ops`.
- Workspace agents (template `workspace`, the default) own one repository each.
- `home` (template `home`) is an optional catch-all workspace for personal notes, research, and tasks that do not belong to a single project repository.

To customize an agent’s image, click its icon in the conversation header or choose **Details → Edit image**. Choose a PNG, JPEG, WebP or GIF up to 10 MB. Zoom and drag to frame it, then select **Save image**. Fleet stores a single 160 × 160 PNG beside `agent.md` as `fleet-avatar.png`. **Use pixel icon** followed by **Save image** removes the custom file. If you track agent definitions in Git, include the PNG to share it or ignore it to keep it local.

Agents live at `$FLEET_AGENTS_DIR/<name>/agent.md` with their routines at `$FLEET_AGENTS_DIR/<name>/routines/<routine>.md`. To track your agent definitions in git, set `agents_dir` in `$FLEET_HOME/config.toml` to a repository directory. Operational settings (`harness`, `repo`, `workspace`, `secrets`, `env`, `post_check`, `guardrails`, `extra_args`) stay on the parent agent; routines declare only schedule, prompt, `pre_check`, and light overrides (`delivery`, `permissions`, `memory`, `model`, `effort`, `overlap`, `missed_schedule`, `notify`).

```markdown
<!-- agents/my-app/routines/issue-triage.md -->
---
name: issue-triage
description: Triage new GitHub issues and open decision-free PRs
schedule: "0 */4 * * *"
delivery: pr
pre_check: "gh issue list --state open --json number -q 'length > 0' | grep -q true"
---

Inspect newly opened GitHub issues. Implement clear fixes in a lane and open a PR.
Call `fleet ask` before changing public APIs or making product tradeoffs.
```

Built-in agent templates in `internal/fleet/agent.go` are `workspace`, `home`, and `ops`. Built-in routine templates in `internal/fleet/routine.go` are `default`, `patrol`, `issue-triage`, `perf-monitor`, `infra-monitor`, `thread-review`, `daily-summary`, and `retro`.

```sh
# Set up ops, a catch-all home workspace, and a code workspace
fleet agent init ops --template ops --harness claude
fleet agent init home --template home --harness claude --repo ~/home
fleet agent init my-app --harness claude --repo ~/src/my-app

# Add, run, pause, and calibrate
fleet routine init my-app:issue-triage --template issue-triage
fleet run my-app:issue-triage --calibrate --wait
fleet agent calibrate my-app --apply
fleet pause my-app:issue-triage

# Dispatch interactive work to a workspace agent
fleet send my-app "Add pagination to the events endpoint" --mode design
```

`fleet agent calibrate --apply` computes `max_turns`, `timeout_secs`, and budget guardrails from completed runs and updates the agent file. For repo-backed workspace agents, `fleet send` (or `fleet message`) accepts `--mode send` to implement and report back, `--mode ask` for a read-only answer, or `--mode design` to agree on a plan first. For `ops`, `fleet send` continues its conversation thread.

### Review changed threads with Ops

For an existing Ops coordinator with `dispatch_agents` and an LLM harness, enable the review routine once.

```sh
fleet routine init ops:review --template thread-review
fleet thread list --needs-review --json
fleet ops log --agent my-app
```

The review routine runs every 15 minutes by default. Fleet skips the harness when nothing is eligible. It excludes closed threads, rolling inboxes, threads awaiting the owner or an operator decision, and threads already reviewed at their current revision. Existing eligible threads join the first review queue. The template asks Ops to handle five at a time.

A review records a rationale against the exact revision read by Ops. It leaves the thread posts and revision alone. `escalate`, `recommend-dismiss` and `recommend-verify` surface on Threads. You can accept either recommendation in one step, which closes the thread and the work it tracks together. `recommend-verify` needs `--evidence` that the work was seen working. `watching` records a revisit condition for the next update. Only `dispatch` starts an owner session, in read-only `ask` mode, at most once over the lifetime of a thread. A failed dispatch also consumes that allowance. A review routine may send warnings and report its outcome. It cannot use ordinary replies, starts, schedule changes, work reports or approvals. Urgent alerts continue through their existing channels.

#### Let Ops close threads

Ops can close nothing until you allow it. `fleet ops allow dismiss` lets a review dismiss a thread when its alarm has cleared, its question is answered or another open thread covers it. Delivered work can only be recommended for verifying.

```sh
fleet ops allow dismiss                  # or off
fleet ops keep my-app:legacy-cleanup     # only you close this thread
fleet ops keep --agent billing           # or any of this agent's
fleet ops policy
fleet ops undo 212 --why 'The alarm came back'
```

Ops has to give evidence and rule out each risk by name: `deletion`, `access`, `customer`, `choice`, `check` and `event`. Fleet then checks the thread itself. It leaves a thread for you if a run, question or message is pending, your last message has no answer, the last run failed or was blocked, other work or another thread came out of it, you reopened it before, or you kept it for yourself. Ops can close at most 10 a day. When a rule holds a thread back, you get the recommendation and the rule. Ops looks again if the reason passes, such as when you allow closing or the next day starts.

Undoing or correcting a closure reopens the thread and its work, keeps anything reported since, and turns closing off until you allow it again.

The daily summary ends with every thread Ops closed since the last one you got, why, and how to undo it. Fleet writes that part itself. The apps show the same list with an Undo button, and say when closing is off because you undid something.

A scheduled routine still closes the threads it reports `verified` or `dismissed`. When any other run reports that, the thread and its work stay open for review.

These limits hold for the CLI, the dashboard and the agent socket. An agent that runs outside a sandbox under your account could still change Fleet's files.

**Upgrade note.** Schema 14 adds what Ops may close. Older builds cannot open the database afterwards. If you may want to go back, save it first with `sqlite3 ~/.local/share/fleet/fleet.db ".backup fleet-before-14.db"`. A plain copy of a running Fleet can miss recent changes.

A review that ends without `fleet report outcome` counts as failed, so repeated silent reviews trip the circuit breaker and alert you.

```sh
fleet thread show my-app:latency --json
fleet thread review my-app:latency --revision 3 --verdict dispatch \
  --question 'Which requests account for the p95 change?' \
  --evidence 'p95 increased on three consecutive checks' \
  --expected 'Identify the affected customer operation' \
  'We need to establish customer impact before proposing a change.'
fleet ops log --thread my-app:latency --json
```

Open **Ops** to filter by workspace, action, UTC day or corrected decisions. Each thread also links its history. **Accept dismissal** checks the reviewed revision. **Correct Ops** keeps the original decision, records your feedback and optionally sends a read-only question or saves a one-line preference to Ops, workspace or shared memory. A correction alone leaves work open and does not dispatch anything. Use `fleet pause ops:review` to stop scheduled reviews.

**Upgrade note.** Schema 10 adds the action log and queued handoff modes. Update existing coordinator scripts to include `--why 'reason and evidence'` on Fleet mutations, including dispatch, schedule changes, memory writes, metrics and artifacts. Reviews supply their own reason. Notifications, questions and reports can use their message or detail as the rationale. Operator CLI calls and ordinary workspace agents keep their existing syntax. Fleet records intent before an accepted coordinator mutation and appends the API result. An unconfirmed result means no receipt was recorded. Check the affected resource before retrying. Urgent notifications still proceed if recording fails. The log covers Fleet API actions, not arbitrary shell commands.

#### Checks on Ops

Every minute the daemon checks that Ops is keeping up, without using a model:

| Problem | Opens after | Setting in `[watchdog]` |
| --- | --- | --- |
| A thread is waiting for a review | 2 hours | `thread_wait_secs = 7200` |
| Reviews in a row decide nothing while threads wait | 3 runs | `empty_reviews = 3` |
| A scheduled Ops routine fails or misses its schedule | 1 hour | |

Fleet posts new problems to the Ops inbox first. If the condition is still true an hour later (`ops_deadline_secs = 3600`), Fleet alerts you itself, once per problem. The last two problems can mean Ops is broken, so they reach you after 15 minutes (`ops_broken_deadline_secs = 900`). A check clears when the condition does, whatever Ops reports. The check on empty reviews stays open until a scheduled review records a decision. If Ops clears the threads by hand and it happens again, you hear at once.

Waking the computer or restarting Fleet restarts the deadlines. Pausing Ops, or setting `enabled = false`, turns the checks off. Setting `thread_wait_secs` or `empty_reviews` to 0 turns off that check. If only the review routine is paused, waiting threads still count. `fleet status` lists open checks.

Fleet also returns parked work to review by posting a reminder on the thread. Ops then has to decide again, and the waiting-thread check covers it if Ops does not.

| Parked work | Returns after | Setting in `[watchdog]` |
| --- | --- | --- |
| A follow-up that got no answer | 1 day | `follow_up_secs = 86400` |
| A thread Ops is watching, with nothing new | 7 days | `parked_secs = 604800` |
| Delivered work nobody verified | 7 days | `parked_secs` |

`fleet doctor` shows whether recent routine runs reached Fleet from inside their sandbox, for each harness and permission mode. Two misses in a row fail the check.

### Track work with Threads and Monitors

Fleet splits unattended automation into two views:

- **Threads (`#/`)** hold discrete, keyed, closable units of work—interactive `send`/`ask`/`design` handoffs and routine findings (`fleet report work <key>`). Each thread belongs to one agent, carries append-only posts with collapsed execution traces, keeps pending decisions and tool approvals visible at the top, and closes through optimistic-concurrency `verify` or `dismiss` actions.
- **Monitors (`#/monitors`)** keep recurring schedules, `pre_check` quiet runs, coverage checkpoints, and the Multitrack Score quiet by default. Only monitor alerts, failures, or coverage gaps surface in the Attention Strip on Threads.

```sh
fleet thread list --agent gs
fleet thread start gs "Add pagination to /events" --mode design --key events-pagination
fleet thread reply gs:events-pagination "Use keyset pagination and open the PR" --mode send
fleet thread verify gs:events-pagination "Confirmed fix in production"
fleet thread dismiss gs:duplicate-565 "Tracked under issue-565"
```

The Monitors work board (`fleet work` / `fleet work --json`) also lets operators retire coverage checkpoints and acknowledge blocked, partial, or failed monitor outcomes. Each decision requires a reason. Retiring a check resets its last healthy time. A routine has at most one standalone alert. The next reported result from that routine replaces it, including a successful quiet check. Runs without a routine share one agent-level alert. Follow the run link to inspect the evidence before acknowledging it. Closing an item preserves run history.

Run `fleet work` or `fleet work --json` to see unresolved obligations and the last healthy observation for each subsystem. The roster also shows outcomes for scheduled runs among the latest 100 sessions. Older runs without a report count as unreported. The process status drives scheduling. A valid quiet collector result counts as a successful check for the circuit breaker and ops watchdog. A plain skip does neither. Interruptions remain separate from failures.

Operators can inspect one agent or close an item without starting another session. Each decision records the reason against the current report and leaves the historical outcome intact. Removed agents remain visible while they have open items. A new report can reopen the key.

```sh
fleet work --agent gs
fleet work verify gs issue-565 'Confirmed the fix in production'
fleet work dismiss gs duplicate-565 'Tracked under issue-565'
fleet work retire gs old-dashboard 'Dashboard removed'
fleet work acknowledge gs "$session_id" 'Quota restored'
```

When an outcome repeats the same blocked or partial state as a keyed report in that attempt, the keyed item carries the alert. Use a separate work key for each independent blocker, even if two issues have the same severity. Missing PR evidence always gets a separate alert.

Inside a running session, use stable lowercase keys shared by the agent's routines. Record one line of evidence or the next action per update (up to 512 bytes, 100 updates per session). Keep credentials, customer data and raw logs out of reports.

```sh
fleet report work issue-565 blocked 'Fix tested. Restore landing prerequisites before opening a PR.'
fleet report outcome blocked 'Landing check cannot run'
```

A later session can pick up the same item. New briefings include up to 12 current items and checks. Confirm the latest state before acting. Work stays open through delivery until someone verifies the result or dismisses it.

```sh
fleet artifact add pr 'Upload fix' https://github.com/example/app/pull/569
fleet report work issue-565 delivered 'PR 569 merged. Check production after rollout.'
fleet report outcome delivered 'Merged PR 569'
# After independent verification. Only a scheduled routine closes the thread this way.
fleet report work issue-565 verified 'Upload succeeded on the new release'
```

Fleet records a PR delivery as partial unless a GitHub pull request URL was attached during this attempt. It checks the URL format only. The agent must confirm the reviewed commit, merge and rollout. Resuming preserves the historical PR link. Review links and file views cannot replace it or establish fresh evidence. A blocked report takes precedence over partial or healthy. A reported failure or failed process takes precedence over all three. A resume starts a new attempt and retains earlier artifacts.

```sh
fleet report coverage web healthy 'Readiness matched the deployed release'
fleet report coverage dashboards partial 'Inventory read denied'
fleet report outcome partial 'Dashboard inventory still pending'
```

A partial or blocked observation keeps the previous healthy time. Use `retired` when a check is permanently removed. `fleet report --help` lists all states. Updates persist immediately, even if the session later crashes. The most recent report wins within an agent, kind and key. Operators and dispatch agents see the whole fleet. Other agents see only their own data.

### Skip quiet runs before provisioning

A trusted `pre_check` can print exactly one of the following lines on stdout and exit zero. Send diagnostic messages to stderr. The parser rejects unknown fields, duplicate coverage keys and extra stdout lines alongside a marker. Fleet records the result and skips the workspace and harness. A healthy result advances the named checkpoints atomically. Use up to 32 subsystem keys.

```text
FLEET_CHECK={"state":"healthy","coverage":["db","web"],"detail":"All probes passed"}
FLEET_CHECK={"state":"no_work","detail":"No eligible issues"}
```

Emit a marker only after all required checks succeed. Return zero without a marker for investigation, unexpected errors or ambiguous results. Ordinary nonzero exits still skip the run. Malformed marked results fail the run. Pre-checks have no agent credentials. Do not pass through untrusted output as a marker.

### Configure reliability policies

These optional settings go in `$FLEET_HOME/config.toml`. The example uses a four-hour monitoring schedule. Set top-level keys before TOML tables.

```toml
provision_timeout_secs = 300
patrol_on_failure = true

[readiness.gs]
binaries = ["go", "pnpm", "pkg-config"]
min_free_gib = 20

[coverage_max_age_minutes]
"gs:web" = 300
"gs:dashboards" = 1500

[question_ttl_minutes]
"ops:patrol" = 60
```

- Provisioning defaults to five minutes per attempt. Timeouts include the last 4 KiB of standard error. Keep setup diagnostics free of secrets. `fleet doctor` checks lane script permissions and declared dependencies. New lanes check prerequisites after any pre-check. These checks do not run builds, authenticate external services or verify a paid subscription.
- Failure patrols are off by default. A failed or blocked cron run outside ops queues the existing scheduled ops patrol one minute later. Running or pending patrols and patrol one-shots created in the past 15 minutes suppress duplicates. Pauses and circuit breakers still apply.
- Coverage age limits are per agent and subsystem. A previously healthy check becomes stale after its configured age. An unobserved subsystem has no checkpoint.
- Question expiry is off by default. Once a minute, Fleet cancels parked cron and one-shot sessions for the specified routine when all pending questions exceed the limit. An accepted answer protects the session from expiry during resume. Expiration grants no approval and removes only unchanged lanes. The policy also applies to already parked sessions.
- The first start migrates the local SQLite database to schema 9, backfilling legacy `work` reports into keyed threads while preserving monitor coverage and report history without automatic pruning. Back up the database before upgrading if you need to roll back to an older binary.

### Answer questions, resume, and take over sessions

When an agent hits a judgment call, it calls `fleet ask`. If nobody answers within its short inline wait window, `fleet ask` parks the session and exits with code `75`. Escalated harness tool approvals in `workspace-write` mode work the same way: if unanswered within the inline window (`approval_inline_wait_secs`), the session parks cleanly and resumes with a single-use pre-approval grant once you answer Allow from the Mac app, the dashboard, or the CLI.

```sh
fleet questions --pending
fleet answer <question-id> "Use the existing migration path"
fleet resume <session-id> "Add a regression test for the empty case"
fleet attach <session-id>
fleet attach <session-id> --rex
```

`fleet attach` opens the underlying harness interactively in the session's working directory. Pass `--rex` to open the takeover inside a new Rex terminal window.

### Work from the terminal

`fleet tui` shows what each agent has been doing on a shared timeline, with the longest-waiting question below it. It updates as things change. Questions come first, then threads that failed, are blocked or need an Ops decision.

```sh
fleet tui
```

- Press Tab for the next question or thread, or the up and down arrows to pick an agent. Press `/` to search the full list.
- Press the left arrow to step back through the selected agent's runs. The timeline shows what every other agent was doing at that moment. Esc returns to now, and `z` switches between 6 hours, 24 hours and 1 hour.
- On a question, press a number to choose an option, then Enter to send it. Press `r` to write an answer instead.
- On a thread, press `r` to reply, `v` to verify or `d` to dismiss. Both verify and dismiss need a reason, and Fleet rejects them if the thread changed while you were typing. If Ops suggests dismissing it, press `a`, then Enter to accept.
- While writing a reply to an agent with a repository, Tab switches between Ask, Send and Design. Esc closes the reply and keeps your draft until you quit.

Control and invisible characters in agent text appear as symbols such as `␛`, so a command can't hide part of itself from you.

On the timeline, `◆` marks a question, `■` a run that failed or got blocked, and a dashed line the time spent waiting for you. Windows smaller than 50 columns by 18 rows leave the timeline out.

Monitors, routines, memory and settings are still in the dashboard and the CLI.

### Use the Mac app

The Mac app shows the same timeline and questions in a window and the menu bar, and notifies you when an agent asks something, sends you a message or fails, or when you haven't read the daily summary. Notifications arrive while the app is running, even with its window closed. It connects to the daemon on this Mac. Building it needs Xcode 27 or later, and running it needs macOS 26 or later.

```sh
make mac-install
```

This builds the app, waits for you to quit Fleet if it's open, puts the new one in `/Applications` and opens it. The one it replaces is kept as `target/Fleet-previous.app`. Run `make install` first if the daemon has changed too. `make mac-app` only builds `target/Fleet.app`.

- Click an answer, press ⌘1 to ⌘9, or write your own. The app waits three seconds before sending, and ⌘Z undoes it until then. Fleet can't take back an answer once it has it.
- If your Mac sleeps, the connection drops or someone else answers first, the app sends nothing. It asks before quitting with an unsent answer.
- Point at a run on the timeline to see what it was, when, how long it took and how it ended. Click it to open it, or click a yellow diamond to open that question.
- Hold and drag along the timeline to scrub. The names on the left show what each agent was doing at that moment, and the run under the line opens beneath. Let go and the names show the present again. ⌥⌘← and ⌥⌘→ step through the selected agent's runs.
- Scroll the timeline sideways to look further back, or press ⌥⌘[ and ⌥⌘]. Press Esc, press ⌥⌘0 or scroll all the way right to follow now again.
- Press ⌘N to start a thread. The panel says which agent will do it, where, and how it delivers. An agent with a repository responds the way its **Responds by** setting says: by doing the work, by answering only, or by planning with you first. `fleet send --mode` overrides that for one message.
- Click an agent's name, in the title bar or on the timeline, to open its screen, or press ⌘I. A band across the top says what matters most now, such as a question to answer or a failed run, and below it are the agent's last 24 hours and what runs next. The rest is its routines, instructions, recent runs and every setting. Click a routine's name on the timeline to open the screen at that routine. The arrow beside the name in the title bar switches agents.
- Drag the edge under the timeline to resize it, and scroll if the agents no longer fit. Double-click the edge, or press ⌃⌘0, for the usual height.
- A thread shows what it's waiting on across the top, the conversation below, and its runs and files beside it. While a question waits, answer it there; the reply box comes back once it's answered.
- The switch in the title bar goes between the threads (⌘T), the daily summary (⌘D), spend (⇧⌘S) and Ops (⌘O). Esc goes back to where you were.
- Ops shows what it decided and why. A yellow band means a suggestion still needs you. Filter by agent, action or day beside the history.
- Change settings, schedules and instructions where they are. Nothing takes effect until you press ⌘S, and then only runs that start afterwards use it. A dot marks what isn't saved yet. Saving keeps the comments in the file.
- Your mouse's back and forward buttons, or ⌃⌘← and ⌃⌘→, walk through what you've looked at. Esc closes what's open.
- The note button in the title bar shows the agent's notes and the ones every agent shares. ⌥⌘I opens it too, and ⌘F searches every note. Press Esc to go back to where you were.
- Press ⌘E to edit the note on screen, or the instructions of the routine or agent, and ⌘S to save. If the text changed after you opened it, the app saves nothing and shows you both versions. An agent that writes the file directly, at the same instant as your save, can still overwrite it.
- Press ⇧⌘N to create an agent, ⌥⌘N to create a routine, and ⌘⌫ to delete the one on screen. Deleting an agent asks you to type its name, and keeps its notes and past runs.
- Open a run to read what the agent said and did, what it cost, and its raw log. Click a tool call to see what came back. You can also stop or retry it there. Stopping, retrying and running a routine ask first.
- Press ⌥⌘/ for every shortcut. They're also in the menus. ⌘K finds threads, agents, routines and notes, ⌘/ hides the sidebar and ⌥⌘T hides the timeline. ⇧⌘T hides the tracks that show each routine's runs.
- The thread list also shows alerts, such as a check that stopped covering something, and closed threads (⌥⌘C). Replying to a closed thread opens it again. ⇧⌘F narrows open and closed threads to the selected agent. What needs you always stays listed.
- **Ops** in the title bar, or ⌘O, shows what Ops decided and did. You can correct a decision there or on its thread, and tell Ops what to remember. ⇧⌘H shows only what it did on the open thread. On the timeline, Ops comes last, in green.

Closing the window leaves Fleet in the menu bar. Set `FLEET_HOME` and `FLEET_PORT` to connect to another daemon, such as a worktree's.

If `macos_notifications` is on in `config.toml`, the daemon shows notifications itself, also while the app isn't running, and the app leaves them to it.

### Schedule one-shot runs

To trigger an agent or routine once at a relative offset or RFC 3339 timestamp without changing its cron schedule, use `fleet schedule`:

```sh
fleet schedule add my-app:issue-triage --at +30m
fleet schedule add my-app:perf-monitor --at 2026-12-09T03:00:00Z
fleet schedule list
```

### Open the dashboard on your phone

Fleet listens only on this Mac. To reach the dashboard from your phone, put [Tailscale Serve](https://tailscale.com/kb/1312/serve) in front of it. Only devices your tailnet allows can connect, and Fleet still requires a login.

1. Add this Mac's full Tailscale name to the top level of `$FLEET_HOME/config.toml`, before any `[table]`. Use exact names, without a scheme or port.

   ```toml
   allowed_hosts = ["my-mac.example.ts.net"]
   ```

2. Restart Fleet and start the proxy. Don't use Tailscale Funnel, which is public.

   ```sh
   fleet restart
   tailscale serve --bg 7420
   ```

3. Print a login link and its QR code, scan the code with your phone's camera and tap **Open Fleet**. It works once and expires after 30 seconds.

   ```sh
   fleet open --remote
   ```

To put the iPhone app on your own phone, add your Apple account in Xcode under Settings > Accounts, connect the phone, turn on Developer Mode there (Settings > Privacy & Security), and run `bin/phone-app install`. It stops opening after a year with a paid developer account, or 7 days with a free one. Running the command again renews it.

The iPhone app signs in with the same code. Tap **Scan code** in the app and point it at your Mac, or paste the link instead.

Anyone who logs in has full operator access. Every login shares one secret, so to shut out a lost phone, delete `$FLEET_HOME/web.cookie` and run `fleet restart`. That logs out every browser and phone. Browsers send the login cookie to every port on this Mac's Tailscale name, so don't serve apps you don't trust on its other ports. Run `tailscale serve reset` to remove everything this Mac serves over Tailscale.

### Commands available inside an agent session

Every new session receives a briefing assembled from shared memory, that agent's own notes (plus an index of any `agents/<name>/*.md` topic/progress files), recent notifications already sent to you, its routine list (plus a fleet overview for `ops`), current work and sibling sessions running in parallel. Chats carry up to 20 spoken messages. Routine briefings show up to three recent results from the same routine, labeled by trigger. They omit conversation transcripts.

Model routines receive the agent’s standing instructions followed by the task. A prompt override replaces the task for that run and keeps the standing instructions. Script routines always execute the saved script and receive overrides as data in `FLEET_PROMPT`.

Inside a running session, `fleet` exposes scoped verbs for that session:

- `fleet ask "<question>" --option A --option B` (or `--stdin`) requests a decision from the operator.
- `fleet notify "<message>"` (or `--stdin <<'EOF'`) saves a Markdown update for the operator. The dashboard lists it, and the Mac app notifies you.
- `fleet routine list|init|show|edit|delete` and `fleet run|pause|unpause <agent:routine>` let a workspace agent manage its own routines (and `ops` manage routines across any agent) within the parent agent's permission bounds.
- `fleet memory list|show|append|write|search` reads, appends, curates, and searches Markdown notes under `$FLEET_HOME/memory/` with SQLite FTS5 search.
- `fleet schedule add <agent[:routine]> --at <+30m|RFC3339> [--prompt "<text>"]` schedules a one-shot follow-up run.
- `fleet metric record <name> <value> --unit <unit>` records numeric time-series points that render as charts in the dashboard.
- `fleet artifact add <kind> <label> <url-or-path>` attaches pull requests or report links to the session.

## Architecture and security

`fleet` compiles into a single Go binary from `cmd/fleet` and embeds the unbundled HTML, CSS, and ES module dashboard from `assets/dashboard/`. Session history, events, questions, metrics, schedules, routine runtime state, and the FTS5 memory index live in one WAL-mode SQLite database at `$FLEET_HOME/fleet.db`. Agent definitions live in `agents/<name>/agent.md` with routines in `agents/<name>/routines/<routine>.md`, notes live in `memory/*.md`, and local credentials live in `secrets.toml`, `web.token` (the fallback bearer token for `/auth` and API calls), and `web.cookie`.

```mermaid
flowchart LR
  Operator["Operator CLI"] -->|"admin.sock (0600, UID and PGID check)"| Daemon["fleet daemon"]
  Browser["Browser (127.0.0.1:7420)"] -->|"nonce to HttpOnly cookie and Origin check"| Daemon
  Daemon -->|"spawns and supervises"| Agent["Agent session (claude, codex, agy, or script)"]
  Agent -->|"agent.sock (0600, Bearer FLEET_RUN_TOKEN)"| Daemon
  Daemon --> Store["SQLite (fleet.db) and Markdown files"]
```

`fleet` separates operator and agent authority across three local transports. Each path or port can be overridden via environment variables, which worktree lanes use for isolation:

| Transport | Env var and default | Auth and isolation |
| --- | --- | --- |
| Operator IPC | `FLEET_ADMIN_SOCKET`, default `$FLEET_HOME/admin.sock`, mode `0600` | Verifies kernel peer UID and PGID via `LOCAL_PEERPID` and rejects active agent process groups. |
| Agent IPC | `FLEET_AGENT_SOCKET`, default `$FLEET_HOME/agent.sock`, mode `0600` | Mounts only agent-scoped routes and requires `Authorization: Bearer <FLEET_RUN_TOKEN>`. Sessions never receive `FLEET_ADMIN_SOCKET`. |
| Web dashboard | `FLEET_PORT` on `127.0.0.1`, default `7420` | `fleet open` requests a single-use nonce over `admin.sock` and exchanges it at `/auth` for an `HttpOnly; SameSite=Strict` cookie backed by `$FLEET_HOME/web.cookie`, with `Host` and `Origin` checks. `allowed_hosts` adds exact HTTPS proxy names, whose cookies are also `Secure`. |

Agent processes run as your local macOS user under the permission tier configured on the agent (`read-only`, `workspace-write`, or `full-access`), passed through to the underlying harness adapter. On `claude` and `codex`, a `read-only` session can also use the `fleet` CLI: its sandbox opens `agent.sock` and nothing else, so writes to the workspace and home directory, `admin.sock` and the internet stay blocked. `fleet` composes with three optional local tools when installed:

- `hallpass` brokers GitHub credentials, repository allowlists, and policy enforcement.
- `bin/worktree` inside a target repository isolates per-session git worktree lanes, ports, and databases, injecting verified `worktree.env` variables into `claude`, `codex`, and `agy`. Without `bin/worktree`, the default `workspace: auto` policy falls back to `readonly` for report and PR agents or `main` for main-branch agents.
- `rex` hosts interactive terminal takeovers via `fleet attach --rex`.

## Development and verification

Make all code edits inside a linked worktree lane created with `bin/worktree next <branch>` rather than in the primary checkout. See `AGENTS.md` and `.claude/skills/worktree/SKILL.md` for lane commands.

Local checks expect Go 1.27+, `golangci-lint`, `govulncheck`, `biome`, and `shellcheck`, plus Node and Playwright for `make e2e`.

```sh
make check        # gofmt, go vet, golangci-lint, mod audit, govulncheck, biome, shellcheck, go test -race, bin/crap
make crap-report  # Print top CRAP scores without failing the gate
make e2e          # Playwright dashboard journeys against real fleet daemons
make mac-test     # Swift tests for both apps, some against a real fleet daemon
make phone-walks  # The iPhone app in the simulator, folded and open
bin/verify        # Full landing gate on a clean committed tree; stamps HEAD^{tree}
```

### Dashboard journey tests

`make e2e` drives the real dashboard in Chromium against real `fleet daemon` processes in temporary `FLEET_HOME` and `HOME` directories using `script`-harness agents. Specs live in `tests/e2e/journeys/` and the daemon harness lives in `tests/e2e/support/fleet.js`.

```sh
cd tests/e2e && npx playwright test decisions
cd tests/e2e && npx playwright test -g "parked question"
```

To test against a specific binary, set `FLEET_BIN=/path/to/fleet`. Failed runs save a Playwright trace, screenshot, and daemon log under `tests/e2e/test-results/`.

### App tests

`make mac-test` runs the Swift tests that the Mac and iPhone apps share. `DaemonTests.swift` runs the apps' networking against a real daemon, which `bin/test-daemon` starts in a temporary directory. Without `FLEET_BIN` those tests are skipped, so a bare `swift test` still works.

`make phone-walks` goes through the iPhone app in a simulated iPhone Duo of its own, named "Fleet checks". To run a single walk, use `bin/phone-walks testBackLeadsTheWayYouCame`. `bin/verify` skips the walks when they have already passed on the same app.
