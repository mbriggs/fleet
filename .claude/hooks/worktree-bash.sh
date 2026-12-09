#!/bin/sh
# PreToolUse(Bash / run_command): provision a linked worktree's lane before its
# first command. Works under Claude Code, Codex, and Antigravity (agy).
# The primary checkout and provisioned worktrees cost a few git calls and exit 0.
# A failure blocks this one command, then leaves a marker so later commands run
# and the agent can fix the cause instead of re-running a slow setup each time.
# Every lane being taken isn't a failure: it blocks one command to say so, then
# later commands run, and retry only when the registry changes or a minute passes.
# JSON goes through the system perl's JSON::PP, which bin/worktree's lock
# already needs; python3 may come from mise and be missing from the hook's PATH.

input=$(cat)
parsed=$(printf '%s' "$input" | /usr/bin/perl -MJSON::PP -0777 -ne '
  my $j = eval { decode_json($_) } || {};
  my $agy = exists($j->{hookEventName}) ? 1 : 0;
  my $cwd = $j->{cwd} // "";
  print "$agy\t$cwd";
' 2>/dev/null)
is_agy=${parsed%%	*}
cwd=${parsed#*	}
[ "$is_agy" = "1" ] || is_agy=0
[ -n "$cwd" ] || cwd=$PWD

allow_exit() {
  [ "$is_agy" -eq 1 ] && printf '{"decision":"allow"}\n'
  exit 0
}

deny_exit() {
  if [ "$is_agy" -eq 1 ]; then
    printf '%s' "$1" | /usr/bin/perl -MJSON::PP -0777 -ne '
      print JSON::PP->new->canonical->encode({decision => "deny", reason => $_}), "\n"'
    exit 0
  fi
  printf '%s\n' "$1" >&2
  exit 2
}

top=$(git -C "$cwd" rev-parse --show-toplevel 2>/dev/null) || allow_exit
[ -f "$top/.git" ] || allow_exit                 # only linked worktrees have a .git file
# Only this project's own worktrees: the hook runs the checkout's bin/worktree,
# so a clone or submodule elsewhere that ships one must not get it run.
project_dir=${CLAUDE_PROJECT_DIR:-$(cd "$(dirname "$0")/../.." 2>/dev/null && pwd -P)}
[ -n "$project_dir" ] || allow_exit
common=$(git -C "$project_dir" rev-parse --path-format=absolute --git-common-dir 2>/dev/null) || allow_exit
git --git-dir="$common" worktree list --porcelain 2>/dev/null | grep -qxF "worktree $top" || allow_exit
[ -x "$top/bin/worktree" ] || allow_exit         # a branch from before the lane tooling
[ -f "$top/worktree.env" ] && allow_exit         # already provisioned

# Setup executes the checkout's bin/worktree, mise.toml and bin/setup. Only auto-provision a
# clean worktree whose HEAD is already on main: the primary's local main, or origin/main, which
# moves only when a PR merges. The primary's main usually lags origin/main, and a worktree that
# branches from origin/main must still get its lane. This hook precedes every Bash command, so a
# checkout that fails this check must still allow review commands and explicit manual setup.
checkout_head=$(git -C "$top" rev-parse --verify HEAD 2>/dev/null) || allow_exit
dirty=$(git -C "$top" status --porcelain --untracked-files=all 2>/dev/null) || allow_exit
[ -z "$dirty" ] || allow_exit
on_main=
for ref in refs/heads/main refs/remotes/origin/main; do
  if git --git-dir="$common" merge-base --is-ancestor "$checkout_head" "$ref" 2>/dev/null; then on_main=1; fi
done
[ -n "$on_main" ] || allow_exit

failed="$top/tmp/worktree-setup.failed"
no_lane="$top/tmp/worktree-setup.no-lane"
if [ -f "$failed" ]; then
  # Hooks before exit 75 recorded a full machine as a failure; that one is worth retrying.
  grep -q 'no free lane in' "$failed" || allow_exit
  rm -f "$failed"
fi

# Read before the attempt, so a lane that frees during it counts as a change next time.
seen=$(printf '%s\n' "$(dirname "$common")/tmp/worktrees"/*)
brief=
if [ -f "$no_lane" ]; then
  [ "$(cat "$no_lane")" = "$seen" ] && [ -n "$(find "$no_lane" -mmin -2 2>/dev/null)" ] && allow_exit
  brief=--brief
fi

mkdir -p "$top/tmp"
log="$top/tmp/worktree-setup.log"
status=0
(cd "$top" && bin/worktree setup $brief) >"$log" 2>&1 || status=$?
if [ "$status" -eq 0 ]; then
  rm -f "$no_lane"
  if [ "$is_agy" -eq 1 ]; then
    (cd "$top" && bin/worktree info) | /usr/bin/perl -MJSON::PP -0777 -ne '
print JSON::PP->new->canonical->encode({decision => "allow", reason =>
  "Provisioned this git worktree as its own lane. Use these, not the primary checkout'"'"'s port or databases:\n"
  . $_
  . "When the work here is done, ask the user whether to remove the worktree."}), "\n"'
  else
    (cd "$top" && bin/worktree info) | /usr/bin/perl -MJSON::PP -0777 -ne '
print JSON::PP->new->canonical->encode({hookSpecificOutput => {hookEventName => "PreToolUse", additionalContext =>
  "Provisioned this git worktree as its own lane. Use these, not the primary checkout'"'"'s port or databases:\n"
  . $_
  . "When the work here is done, ask the user whether to remove the worktree."}}), "\n"'
  fi
  exit 0
fi

if [ "$status" -eq 75 ]; then
  printf '%s\n' "$seen" > "$no_lane"
  [ -n "$brief" ] && allow_exit   # the agent has been told
  deny_exit "$(cat "$log")"
fi

rm -f "$no_lane"
cp "$log" "$failed"
deny_exit "$(printf 'bin/worktree setup failed in %s. Read tmp/worktree-setup.failed, fix the cause, then run bin/worktree setup.\n%s' "$top" "$(tail -n 20 "$log")")"
