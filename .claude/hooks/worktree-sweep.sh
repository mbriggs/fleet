#!/bin/sh
# Drops the lane of every worktree whose directory is gone, then tears down every lane whose
# PR merged at its head (bin/worktree teardown --prune-merged). Runs at session start
# (Claude Code, Codex, agy), after SubagentStop (Claude Code, Codex), and in Claude Code
# after ExitWorktree. WorktreeRemove only fires for worktrees a WorktreeCreate hook made, so
# it can't be the trigger. An agent removes a finished subagent's worktree after
# SubagentStop, so --later waits 30 s first.
#
# Both run detached, so the hook returns at once. In the foreground, the sweep waited on the
# registry lock behind any setup, and the prune asks GitHub about each lane. setup sweeps
# for itself under the lock, so a lane needs neither pass to be claimed.

input=$(cat)
case $input in
  *'"hookEventName"'*) is_agy=1 ;;
  *) is_agy=0 ;;
esac

finish() {
  [ "$is_agy" -eq 1 ] && printf '{}\n'
  exit 0
}

root=${CLAUDE_PROJECT_DIR:-$(cd "$(dirname "$0")/../.." 2>/dev/null && pwd -P)}
[ -x "$root/bin/worktree" ] || finish
# Cleanup executes bin/worktree from this checkout. Only run it from a clean local-main tree;
# a feature branch's tools must not run just because an agent session opened it.
common=$(git -C "$root" rev-parse --path-format=absolute --git-common-dir 2>/dev/null) || finish
head=$(git -C "$root" rev-parse --verify HEAD 2>/dev/null) || finish
main=$(git --git-dir="$common" rev-parse --verify refs/heads/main 2>/dev/null) || finish
[ "$head" = "$main" ] || finish
dirty=$(git -C "$root" status --porcelain --untracked-files=all 2>/dev/null) || finish
[ -z "$dirty" ] || finish
mkdir -p "$root/tmp"

delay=0
[ "$1" = "--later" ] && delay=30
# shellcheck disable=SC2016 # the inner shell expands $1 and $2
nohup sh -c '
  trusted_checkout() {
    repo=$1
    common=$(git -C "$repo" rev-parse --path-format=absolute --git-common-dir 2>/dev/null) || return 1
    head=$(git -C "$repo" rev-parse --verify HEAD 2>/dev/null) || return 1
    main=$(git --git-dir="$common" rev-parse --verify refs/heads/main 2>/dev/null) || return 1
    [ "$head" = "$main" ] || return 1
    dirty=$(git -C "$repo" status --porcelain --untracked-files=all 2>/dev/null) || return 1
    [ -z "$dirty" ]
  }

  sleep "$2"
  trusted_checkout "$1" || exit 0
  cd "$1" || exit 0
  bin/worktree teardown --stale || exit $?
  trusted_checkout "$1" || exit 0
  bin/worktree teardown --prune-merged
' sh "$root" "$delay" \
  >>"$root/tmp/worktree-sweep.log" 2>&1 </dev/null &
finish
