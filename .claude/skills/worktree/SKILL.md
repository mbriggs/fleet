---
name: worktree
description: "Use before the first file write in the primary checkout, when the user asks for a parallel session or to turn auto-merge on or off, or whenever the working directory is under .claude/worktrees/."
---

# Working in a fleet worktree lane

Every linked git worktree gets its own lane index `n` (`0..8`, `LANE_MAX=8`) with isolated `fleet` runtime state while the primary checkout keeps the live defaults (`http://127.0.0.1:7420`, `~/.local/share/fleet`, LaunchAgent `com.fleet.daemon`).

| Setting | Primary | Lane `n` (`0..8`) |
| --- | --- | --- |
| Dashboard (`FLEET_PORT`) | `7420` | `7520 + n` |
| Data dir (`FLEET_HOME`) | `~/.local/share/fleet` | `<primary>/tmp/lanes/<n>/fleet` |
| Jobs dir (`FLEET_JOBS_DIR`) | `~/.local/share/fleet/jobs` | `$FLEET_HOME/jobs` |
| Socket (`FLEET_SOCKET`) | `~/.local/share/fleet/fleet.sock` | `$FLEET_HOME/fleet.sock` |
| Side effects | Live (Telegram, secrets, alerts) | Off (no `secrets.toml`, Telegram/alerts/cron off) |
| Cargo `target/` | `<primary>/target` | `<lane>/target` (cached via `kache`) |

## Creating a lane

- **In-session (Claude Code):** call `EnterWorktree`.
- **Subagent:** pass `isolation: "worktree"`.
- **Terminal:** `claude --worktree NAME`, `bin/worktree next <branch>` (new worktree off `origin/main`, provisioned), or `git worktree add <dir> -b <branch>` followed by `bin/worktree setup`.

## Provisioning and full lanes

The `PreToolUse` hook automatically runs `bin/worktree setup` before the first Bash command in a clean linked worktree whose `HEAD` is on local `main` or `origin/main`, printing the lane's dashboard URL, fleet home, and auto-merge state. After `EnterWorktree`, run a quick Bash command (such as `bin/worktree info`) before your first file edit so auto-provisioning runs while the tree is still clean.

- **Dirty or diverged worktrees** (including subagents branched off an unlanded lane) are not auto-provisioned; wait for user review and manual `bin/worktree setup` from a trusted terminal. Hooks load from the checkout, so open unreviewed branches with project hooks disabled.
- **Setup failure:** read `tmp/worktree-setup.failed`, fix the cause, and rerun `bin/worktree setup`.
- **Full lanes:** when all 9 lanes (`0..8`) are taken, the hook lists current holders and lets commands proceed (guarded commands like `bin/dev` and `bin/verify` still refuse without a lane). Keep editing and tell the user which lanes are held by other work.

## Running commands in a lane

- Start the lane's daemon with `bin/dev` (use `run_in_background` if you will keep running commands). It validates `worktree.env`, writes its PID under `<primary>/tmp/lanes/<n>/pids/daemon.pid`, and binds `FLEET_PORT` and `FLEET_HOME` so teardown stops it cleanly.
- Run `bin/worktree reset-db` inside a lane to stop its daemon and re-seed `$FLEET_HOME` from `~/.local/share/fleet` when lane data drifts.
- Run `bin/verify` on a clean tree to run `cargo clippy --all-targets -- -D warnings`, `cargo test`, and the Playwright dashboard E2E suite, writing the `HEAD^{tree}` stamp that `land` checks.
- `make install` refuses in a lane (exit 3). Run it in primary, or let `bin/worktree merge` and `bin/worktree sync` run it after `main` moves.
- The env hook resolves the checkout from each command's starting directory. A command started in primary receives primary's environment even if it `cd`s into a lane.

## Editing and waiting in Claude Code worktrees

Claude Code's worktree isolation rejects complex Bash commands ("command too complex").

- Edit files with Edit/Write tools instead of `sed -i` or inline heredocs.
- Run one simple command per Bash call; put multi-line scripts in a file.
- Wait with Monitor, `run_in_background`, or `bin/pr-wait` rather than a `sleep` loop.

## Primary-only commands

`bin/worktree merge`, `bin/worktree sync`, and `bin/worktree teardown NAME` run in the primary checkout. An isolated worktree session cannot run git against primary.

- If you entered with `EnterWorktree`, call `ExitWorktree` with `keep` (never `remove`, which refuses any worktree with commits since creation), run the command in primary, and re-enter if continuing.
- Subagents return the primary command to their parent. Sessions started with `claude --worktree` ask the user to run it in primary.

## Landing a lane

1. Commit your changes in the lane. Write the commit message and PR description to temporary files outside the checkout via `mktemp` (following the user's `prose` and `show-me` skills for writing and visuals), then run:
   ```sh
   msg=$(mktemp) body=$(mktemp)
   # populate "$msg" and "$body"
   bin/worktree land --message "$msg" --body "$body"
   rm -f "$msg" "$body"
   ```
2. `land` fetches `origin/main`, rebases if behind (aborting on conflict so you resolve it in the lane; stopping if `origin/main` changed lane tooling so you rebase, reread this skill, and land again), and runs `bin/verify` automatically if no stamp matches `HEAD^{tree}` (Markdown-only changes skip it; `--no-verify REASON` skips it and records the reason in the PR). With `kache` warm, `bin/verify` finishes in under a minute; run `land` in the background if a cold build might exceed 10 minutes.
3. Own the PR until it merges: start `bin/pr-wait <pr>` in the background and act on its exit code directly (never wrap it in `; echo` or look up CI by hand, since re-squashing shifts the local commit). Send review comments to the user with your take and wait before editing or merging. After fixing failures or comments in the lane, re-land from step 1.

## Auto-merge, merging, and installing

`MERGE=yes` is enabled, and auto-merge is controlled by the gitignored toggle file `<primary>/tmp/auto-merge` (`$WORKTREE_PRIMARY/tmp/auto-merge` in a lane, or `tmp/auto-merge` in primary; `bin/worktree info` prints `auto-merge on` or `off`).

- **Toggling on request:** when the user says "turn on auto merge", create that toggle file (`touch`) and confirm. When the user says "turn off auto merge", remove it (`rm -f`) and confirm.
- **When to merge:** if the toggle file exists and the PR is green with no open review comments, merge via `bin/worktree merge NAME` from primary. If the file is absent, report the green PR and wait for the user's go-ahead before running `bin/worktree merge NAME`.
- **Always use `bin/worktree merge NAME`** from primary (never hand-run `gh pr merge`), where `NAME` is the lane's worktree directory name, branch name, or lane index from `bin/worktree lanes`. `merge` syncs primary and tears down the lane automatically unless you pass `--keep` (with `--keep`, run `git rebase --onto origin/main <merged PR head>` inside the lane before continuing, since a plain rebase replays squashed commits). Pass `--as-checked` to require reusing the checked head without rebasing.
- **Installing primary:** `INSTALL='make install'` runs during `merge` and `sync`, rebuilding `~/.local/bin/fleet`, updating global skills, and restarting `com.fleet.daemon` without sudo. If `sync` or `merge` prints `NOT INSTALLED`, tell the user to run `cd <primary> && make install`.

## Cleanup

- Remove a lane once its PR merges; ask before discarding unmerged work (`bin/worktree teardown NAME --discard`).
- Start fresh work off `origin/main` with `bin/worktree next <branch>`.
- After a manually merged PR, run `bin/worktree teardown NAME` and then `bin/worktree sync` from primary.
- Machine teardown hooks in `~/.config/worktree/teardown` (such as `ferry teardown --all`) run before removal. If a hook fails, the worktree stays; report its output to the user instead of working around it.
- Automatic sweeps (`teardown --stale` and `teardown --prune-merged`) run at session start, after `ExitWorktree`, and after subagent exit.
