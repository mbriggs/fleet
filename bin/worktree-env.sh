# shellcheck shell=sh
# The lane loader and guard for shell entry points, and the worktree.env reader that
# bin/worktree and the env hook share. Copy to bin/worktree-env.sh unchanged:
# bin/worktree sources it, so every repo with lanes has it. POSIX sh, so bash 3.2 and
# dash both read it.
#
#   . "$(dirname "$0")/worktree-env.sh"
#   worktree_load DIR    load the worktree.env of DIR's checkout, or exit 1: in a linked
#                        worktree with no lane, or one whose worktree.env fails validation
#   worktree_read DIR    the same, but return 1 instead of exiting (bin/worktree, the hooks)
#
# Call it before anything that touches what a lane isolates. Without it, a linked worktree
# whose setup failed runs against the primary's database.
#
# Never source worktree.env. It counts only after all of this holds, so a worktree.env
# committed on a branch, which a checkout writes over the ignored file without asking,
# can't set a variable:
# - every line is a comment or KEY=VALUE that bin/worktree could have written, once each;
# - WORKTREE_KEYS lists exactly the keys present, and WORKTREE_ENV_VERSION, if present, is 1;
# - WORKTREE_PRIMARY is this checkout's primary, git lists this checkout as a worktree, and
#   the primary's registry entry for WORKTREE_LANE names this checkout;
# - the file matches the copy setup kept in the worktree's git directory, which no checkout
#   touches.
#
# worktree.env values override what the process inherited, except when the inherited
# WORKTREE_LANE already equals the file's. Then a parent loaded this lane on purpose, like a
# test script that chose scratch databases, and its values stand. In the primary,
# worktree_load does nothing.

WORKTREE_ENV_VERSION_NOW=1

wte_error() { echo "worktree.env: $*" >&2; }

# worktree_env_record ROOT: where setup keeps its copy of ROOT's worktree.env.
worktree_env_record() {
  wte_gd=$(git -C "$1" rev-parse --absolute-git-dir 2>/dev/null) || return 1
  echo "$wte_gd/worktree.env"
}

# worktree_env_validate ROOT FILE [new]: FILE is ROOT's lane metadata, by the rules above.
# "new" skips the record, for setup's temp file and for adopting a lane from before it.
# Sets wte_lane and wte_keys.
worktree_env_validate() {
  wte_root=$(cd "$1" 2>/dev/null && pwd -P) || { wte_error "can't resolve checkout $1"; return 1; }
  wte_file=$2
  [ -f "$wte_file" ] && [ ! -L "$wte_file" ] || { wte_error "$wte_file must be a regular file, not a symlink"; return 1; }
  wte_seen=, wte_lane='' wte_primary='' wte_keys='' wte_version=''
  while IFS= read -r wte_line || [ -n "$wte_line" ]; do
    case $wte_line in ''|\#*) continue ;; [A-Z_]*=*) ;; *) wte_error "malformed line in $wte_file"; return 1 ;; esac
    wte_k=${wte_line%%=*} wte_v=${wte_line#*=}
    case $wte_k in *[!A-Z0-9_]*) wte_error "malformed key in $wte_file"; return 1 ;; esac
    case $wte_v in *[!A-Za-z0-9_./:@%+,=-]*) wte_error "invalid value for $wte_k"; return 1 ;; esac
    case $wte_seen in *",$wte_k,"*) wte_error "duplicate $wte_k"; return 1 ;; esac
    wte_seen="$wte_seen$wte_k,"
    case $wte_k in
      WORKTREE_LANE) wte_lane=$wte_v ;;
      WORKTREE_PRIMARY) wte_primary=$wte_v ;;
      WORKTREE_KEYS) wte_keys=$wte_v ;;
      WORKTREE_ENV_VERSION) wte_version=$wte_v ;;
    esac
  done < "$wte_file"
  [ -z "$wte_version" ] || [ "$wte_version" = "$WORKTREE_ENV_VERSION_NOW" ] \
    || { wte_error "unsupported schema version '$wte_version'"; return 1; }
  [ "$(printf '%s\n' "$wte_keys" | tr , '\n' | sed '/^$/d' | sort | tr '\n' ,)" = "$(printf '%s\n' "$wte_seen" | tr , '\n' | sed '/^$/d' | sort | tr '\n' ,)" ] \
    || { wte_error "WORKTREE_KEYS doesn't list exactly the keys in $wte_file"; return 1; }
  case $wte_lane in
    [0-9]|[1-9][0-9]) ;;
    *) wte_error "invalid WORKTREE_LANE '$wte_lane'"; return 1 ;;
  esac
  wte_common=$(git -C "$wte_root" rev-parse --path-format=absolute --git-common-dir 2>/dev/null) \
    && wte_common=$(cd "$wte_common" 2>/dev/null && pwd -P) \
    || { wte_error "$wte_root is not in a git checkout"; return 1; }
  [ "$wte_primary" = "$(dirname "$wte_common")" ] \
    || { wte_error "WORKTREE_PRIMARY isn't this checkout's primary"; return 1; }
  git --git-dir="$wte_common" worktree list --porcelain 2>/dev/null | grep -qxF "worktree $wte_root" \
    || { wte_error "$wte_root is not registered as a linked worktree"; return 1; }
  wte_reg=$wte_primary/tmp/worktrees/$wte_lane
  [ -f "$wte_reg" ] && [ ! -L "$wte_reg" ] && [ "$(cat "$wte_reg")" = "$wte_root" ] \
    || { wte_error "lane $wte_lane is not registered to $wte_root"; return 1; }
  [ "${3:-}" != new ] || return 0
  wte_rec=$(worktree_env_record "$wte_root") || { wte_error "can't find $wte_root's git directory"; return 1; }
  [ -f "$wte_rec" ] || { wte_error "$wte_root has no record of its lane; run bin/worktree setup there to adopt it"; return 1; }
  cmp -s "$wte_rec" "$wte_file" || { wte_error "$wte_file differs from what setup wrote; remove it, then run bin/worktree setup there"; return 1; }
}

worktree_read() {
  wl_top=$(git -C "$1" rev-parse --show-toplevel 2>/dev/null) || return 0
  wl_top=$(cd "$wl_top" && pwd -P)
  # A linked worktree's .git is a file.
  [ -f "$wl_top/.git" ] || return 0
  if [ ! -f "$wl_top/worktree.env" ]; then
    # bin/worktree setup exports this while lane_provision runs, so the entry points that
    # provisioning calls can start before worktree.env exists.
    [ "${WORKTREE_PROVISIONING:-}" != "$wl_top" ] || return 0
    echo "$wl_top is a linked worktree with no lane, so it would use the primary checkout's resources. Run bin/worktree setup there first." >&2
    if [ -f "$wl_top/tmp/worktree-setup.failed" ]; then
      echo "The last setup failed; see $wl_top/tmp/worktree-setup.failed." >&2
    fi
    return 1
  fi
  worktree_env_validate "$wl_top" "$wl_top/worktree.env" || return 1
  wl_keep=
  if [ -n "${WORKTREE_LANE:-}" ] && [ "$WORKTREE_LANE" = "$wte_lane" ]; then wl_keep=1; fi
  # Read directly from the verified gitdir record ($wte_rec) to avoid TOCTOU on worktree.env.
  while IFS= read -r wl_l || [ -n "$wl_l" ]; do
    case $wl_l in ''|\#*) continue ;; esac
    wl_k=${wl_l%%=*} wl_v=${wl_l#*=}
    # Same lane as the parent: keep what the parent set (without using eval).
    if [ -n "$wl_keep" ] && printenv "$wl_k" >/dev/null 2>&1; then continue; fi
    export "$wl_k=$wl_v"
  done < "$wte_rec"
  unset wl_top wl_keep wl_l wl_k wl_v
}

worktree_load() { worktree_read "$1" || exit 1; }
