#!/usr/bin/env bash
#
# Prints one labeled, read-only report about a kiwi-star-deployer run: what
# the tool says, how the run ended, which known trouble signs its logs show,
# and, for the library that failed, what its workspace and remote look like.
# It changes nothing: no fetch, no reset, no git writes.
#
# Usage: diagnose.sh [LOG_DIR]
#
# LOG_DIR defaults to the log directory recorded in the state file. The
# configuration comes from KIWI_STAR_DEPLOYER_CONFIG, as for the tool itself,
# and state_path and workspace are read from it; KSD_STATE and KSD_WORKSPACE
# override them. Needs jq.

set -uo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ksd="${KSD_BIN:-kiwi-star-deployer}"
config="${KIWI_STAR_DEPLOYER_CONFIG:-kiwi-star-deployer.toml}"

if ! command -v jq >/dev/null 2>&1; then
  echo "diagnose.sh needs jq" >&2
  exit 2
fi

# setting prints the value of a string setting from the config, if present.
setting() {
  local key="$1"
  [[ -f "$config" ]] || return 0
  sed -n "s/^${key}[[:space:]]*=[[:space:]]*\"\(.*\)\".*/\1/p" "$config" | head -1
}

state="${KSD_STATE:-$(setting state_path)}"
state="${state:-$HOME/.kiwi-star-deployer/state.json}"
state="${state/#\~/$HOME}"

section() {
  local title="$1"
  printf '\n== %s ==\n' "$title"
}

workspace="${KSD_WORKSPACE:-$(setting workspace)}"
workspace="${workspace:-$HOME/.kiwi-star-deployer/workspace}"
workspace="${workspace/#\~/$HOME}"

no_config=false
if [[ ! -f "$config" ]]; then
  no_config=true
  section "NOTE: config not found"
  echo "No config file at $config. Set KIWI_STAR_DEPLOYER_CONFIG to the config path."
  echo "Without it status is skipped and state_path and workspace fall back to their"
  echo "defaults, so the sections below may be missing or describe the wrong run."
fi

section "tool"
"$ksd" -v 2>&1 || echo "could not run $ksd"

section "status (kiwi-star-deployer status)"
if $no_config; then
  echo "SKIPPED: no config file was found (see the NOTE at the top)"
else
  "$ksd" status 2>&1 || echo "status failed"
fi

log_dir="${1:-}"
explicit_log_dir="$log_dir"
if [[ -z "$log_dir" && -f "$state" ]]; then
  log_dir="$(jq -r '.log_dir // empty' "$state" 2>/dev/null)"
fi
if [[ -z "$log_dir" || ! -d "$log_dir" ]]; then
  echo
  echo "No log directory found (looked for ${log_dir:-none}); pass it as the first argument."
  exit 0
fi

# The run's own archived state is the record of that run. Without one, the
# current state file describes that run only if no log directory was asked for.
run_state="$log_dir/state.json"
if [[ ! -f "$run_state" ]]; then
  if [[ -n "$explicit_log_dir" ]]; then
    run_state=/dev/null
    echo "(no state.json in this log directory, so no run or failure information)"
  else
    run_state="$state"
  fi
fi

section "run"
echo "log directory: $log_dir"
jq -r '"run id:        \(.run_id)\ncompleted:     \(.completed | length) libraries"' "$run_state" 2>/dev/null
failed_lib="$(jq -r '.failed.library // empty' "$run_state" 2>/dev/null)"
failed_step="$(jq -r '.failed.step // empty' "$run_state" 2>/dev/null)"
if [[ -n "$failed_lib" ]]; then
  echo "failed:        $failed_lib at step $failed_step"
  jq -r '"error:         \(.failed.error)"' "$run_state" | cut -c1-400
else
  if $no_config; then
    echo "failed:        unknown (no config, so status was skipped; the state file here records no failure"
    echo "               but may belong to another run)"
  else
    echo "failed:        nothing recorded in the state file"
  fi
fi

section "end of session.log"
if [[ -f "$log_dir/session.log" ]]; then
  resumes="$(grep -c -- '--- resumed at' "$log_dir/session.log" || true)"
  echo "--resume starts a new session in this file: ${resumes:-0} resume marker(s). 'Released N libraries.'"
  echo "counts only the session that ends it, not the whole run (see the completed count above)."
fi
tail -n 25 "$log_dir/session.log" 2>/dev/null || echo "no session.log"

section "known signs in the logs (library log: count)"
# Counted per file so that a single library stands out.
for pattern in 'No pinentry' 'could not check' 'not yet available' 'will retry'; do
  printf '%s\n' "- \"$pattern\""
  grep -c -H -- "$pattern" "$log_dir"/*.log 2>/dev/null |
    awk -F: '$NF > 0 { n = split($1, p, "/"); printf "    %s: %s\n", p[n], $NF }' |
    head -12
done
echo '- CI re-runs and failures in session.log'
grep -E 'CI( [^ ]+)?: run [0-9]+ (failed|could not)|FAILED' "$log_dir/session.log" 2>/dev/null | cut -c1-200 | head -12
# A FAILED line is history: a later --resume may have finished that library.
completed_names="$(jq -r '.completed[]?.library' "$run_state" 2>/dev/null)"
if [[ -n "$completed_names" ]]; then
  later_completed=""
  not_completed=""
  while read -r name; do
    [[ -n "$name" ]] || continue
    if grep -qxF -- "$name" <<<"$completed_names"; then
      later_completed+=" $name"
    else
      not_completed+=" $name"
    fi
  done < <(grep -E '^([0-9:]+ +)? *FAILED' "$log_dir/session.log" 2>/dev/null | awk '{print $NF}' | sort -u)
  echo "libraries with a FAILED line that are completed in this run's state:${later_completed:- none}"
  echo "libraries with a FAILED line that are not completed:${not_completed:- none}"
fi

if [[ -n "$failed_lib" ]]; then
  section "failed library: $failed_lib"
  repo_dir="$workspace/$failed_lib"
  if [[ -d "$repo_dir/.git" ]]; then
    echo "workspace: $repo_dir"
    echo "branch:    $(git -C "$repo_dir" rev-parse --abbrev-ref HEAD 2>&1)"
    dirty="$(git -C "$repo_dir" status --porcelain 2>&1)"
    if [[ -z "$dirty" ]]; then
      echo "working copy: clean"
    else
      echo "working copy: DIRTY"
      printf '%s\n' "$dirty" | head -10 | sed 's/^/    /'
    fi
    echo "ahead/behind origin/main (as last fetched): $(git -C "$repo_dir" rev-list --left-right --count HEAD...origin/main 2>&1 | tr '\t' ' ')"
    echo "origin/main last commit: $(git -C "$repo_dir" log -1 --format='%h %s' origin/main 2>&1)"
    echo "latest tags on the remote:"
    git -C "$repo_dir" ls-remote --tags --sort=-v:refname origin 'v*' 2>&1 | awk '!/\^\{\}/ {print "    " $2}' | sed 's#refs/tags/##' | head -3
    if [[ "$failed_step" == "maven-central-verify" ]]; then
      tag="$(git -C "$repo_dir" ls-remote --tags --sort=-v:refname origin 'v*' 2>/dev/null | awk '!/\^\{\}/ {print $2; exit}' | sed 's#refs/tags/v##')"
      if [[ -n "$tag" ]]; then
        echo "Maven Central for the newest remote tag ($tag), which is the failed version only if no later tag exists:"
        "$here/check-published.sh" "$failed_lib" "$tag" | sed 's/^/    /'
      fi
    fi
  else
    echo "no clone at $repo_dir"
  fi
fi

section "gpg-agent cached keys"
if command -v gpg-connect-agent >/dev/null 2>&1; then
  # The seventh field of each KEYINFO line is 1 when the passphrase is cached.
  gpg-connect-agent "keyinfo --list" /bye 2>&1 |
    awk '$1 == "S" && $2 == "KEYINFO" { total++; if ($7 == 1) cached++ }
         END { printf "keys: %d, passphrase cached: %d\n", total, cached }'
else
  echo "gpg-connect-agent not installed"
fi
