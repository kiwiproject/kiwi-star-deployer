#!/usr/bin/env bash
#
# Verifies a finished, or partly finished, kiwi-star-deployer run against
# what is actually on Maven Central and GitHub, independently of the tool's
# own logs. Read-only: only GETs (gh api, curl), no git writes.
#
# Usage: verify-release.sh [LOG_DIR]
#
# Prints one row per completed library and one column per check:
#
#   central     the version directory and POM are on Maven Central
#   tag         the tag v<version> exists on GitHub
#   release     a GitHub release for the tag, not a draft, with notes
#   milestone   the milestone named <version> exists, is closed and has no
#               open issues
#   next-ms     an open milestone exists for the next development version
#   pom         origin/main's pom.xml is at the next SNAPSHOT (patch + 1)
#   downstream  the libraries of the run that depend on it reference this
#               version or a later one
#
# A cell is ok, FAIL, or n/a for a check that does not apply (for example a
# deliberate minor or major bump to a different SNAPSHOT). A list of every
# FAIL, and of the n/a cells with a reason, follows the table.
#
# Exit status: 0 if no cell is FAIL, 1 if any is, 2 for a setup problem.
#
# The run is LOG_DIR/state.json, or the state file at state_path (default
# ~/.kiwi-star-deployer/state.json) if no directory is given. The libraries'
# repository, type and dependencies come from the config named by
# KIWI_STAR_DEPLOYER_CONFIG. Needs bash 4.3 or newer, jq, gh and curl.

set -uo pipefail

if ((BASH_VERSINFO[0] < 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] < 3))); then
  echo "verify-release.sh needs bash 4.3 or newer (this is ${BASH_VERSION}); on macOS install a newer bash, for example with Homebrew" >&2
  exit 2
fi

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
config="${KIWI_STAR_DEPLOYER_CONFIG:-kiwi-star-deployer.toml}"
max_jobs=4
checks=(central tag release milestone next-ms pom downstream)

for tool in jq gh curl; do
  if ! command -v "$tool" >/dev/null 2>&1; then
    echo "verify-release.sh needs $tool" >&2
    exit 2
  fi
done

if [[ ! -f "$config" ]]; then
  echo "config file not found: $config (set KIWI_STAR_DEPLOYER_CONFIG)" >&2
  exit 2
fi

# setting prints the value of a string setting from the config, if present.
setting() {
  local key="$1"
  sed -n "s/^${key}[[:space:]]*=[[:space:]]*\"\(.*\)\".*/\1/p" "$config" | head -1
}

log_dir="${1:-}"
if [[ -n "$log_dir" ]]; then
  state="$log_dir/state.json"
else
  state="${KSD_STATE:-$(setting state_path)}"
  state="${state:-$HOME/.kiwi-star-deployer/state.json}"
  state="${state/#\~/$HOME}"
fi
if [[ ! -f "$state" ]]; then
  echo "state file not found: $state" >&2
  exit 2
fi

# The libraries of the config: repository, type and dependencies, in the
# order the config lists them. A depends_on array may span several lines.
declare -A repo type deps
order=()
# "|" separates the fields: a tab would merge an empty one with its neighbor.
while IFS='|' read -r name r t d; do
  order+=("$name")
  repo[$name]="$r"
  type[$name]="$t"
  deps[$name]="$d"
done < <(awk '
  function flush() { if (name != "") print name "|" repo "|" type "|" deps }
  /^\[library\./ { flush(); name = $0; sub(/^\[library\./, "", name); sub(/\].*$/, "", name); repo = ""; type = ""; deps = ""; next }
  /^\[/ { flush(); name = ""; next }
  name != "" && /^repo[ \t]*=/ { s = $0; sub(/^[^"]*"/, "", s); sub(/".*$/, "", s); repo = s }
  name != "" && /^type[ \t]*=/ { s = $0; sub(/^[^"]*"/, "", s); sub(/".*$/, "", s); type = s }
  name != "" && /^depends_on[ \t]*=/ { collecting = 1; buf = "" }
  collecting {
    buf = buf " " $0
    if ($0 ~ /\]/) {
      collecting = 0
      s = buf; sub(/^[^\[]*\[/, "", s); sub(/\].*$/, "", s); gsub(/[",]/, " ", s); gsub(/[ \t]+/, " ", s); sub(/^ /, "", s); sub(/ $/, "", s); deps = s
    }
  }
  END { flush() }
' "$config")

if ((${#order[@]} == 0)); then
  echo "no libraries found in $config" >&2
  exit 2
fi

# The completed libraries of the run and their versions.
declare -A version
while IFS=$'\t' read -r name v; do
  version[$name]="$v"
done < <(jq -r '.completed[]? | "\(.library)\t\(.version)"' "$state")

run=()
for name in "${order[@]}"; do
  [[ -n "${version[$name]:-}" ]] && run+=("$name")
done
if ((${#run[@]} == 0)); then
  echo "no completed libraries in $state"
  exit 0
fi

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/pom" "$tmp/result"

# throttle waits until fewer than max_jobs background jobs are running.
throttle() {
  while (($(jobs -rp | wc -l) >= max_jobs)); do
    wait -n
  done
}

# fetch_pom saves the root pom.xml of a library's main branch, one element per
# line so that the sed and grep below do not depend on how it was formatted.
fetch_pom() {
  local name="$1"
  gh api "repos/${repo[$name]}/contents/pom.xml?ref=main" --jq .content 2>/dev/null |
    base64 -d 2>/dev/null | awk '{ gsub(/></, ">\n<"); print }' >"$tmp/pom/$name.xml"
}

for name in "${run[@]}"; do
  throttle
  fetch_pom "$name" &
done
wait

# project_version prints the library's own <version> from its saved POM: the
# first one outside <parent> and before the first section that can hold other
# versions (a module that inherits its version has none of its own).
project_version() {
  local name="$1"
  sed '/<parent>/,/<\/parent>/d' "$tmp/pom/$name.xml" |
    awk '/<(dependencies|dependencyManagement|build|profiles|modules|reporting)>/ { exit } /<version>/ { print; exit }' |
    sed 's/<[^>]*>//g;s/[[:space:]]//g'
}

# parent_version prints the version of the <parent> of a saved POM.
parent_version() {
  local name="$1"
  sed -n '/<parent>/,/<\/parent>/p' "$tmp/pom/$name.xml" | grep -m1 -o '<version>[^<]*</version>' | sed 's/<[^>]*>//g'
}

# property_version prints the value of <prop> in a saved POM.
property_version() {
  local name="$1" prop="$2"
  grep -m1 -o "<${prop}>[^<]*</${prop}>" "$tmp/pom/$name.xml" | sed 's/<[^>]*>//g'
}

# at_least succeeds if version $1 is the same as or later than version $2.
at_least() {
  local have="$1" want="$2"
  [[ "$(printf '%s\n%s\n' "$have" "$want" | sort -V | head -n1)" == "$want" ]]
}

# next_snapshot prints the patch-bumped development version after a release.
next_snapshot() {
  local v="$1"
  echo "${v%.*}.$((${v##*.} + 1))-SNAPSHOT"
}

# verify checks one library and writes one line per check to its result file:
# the check, ok, FAIL or n/a, and a detail.
verify() {
  local name="$1" v="${version[$1]}" r="${repo[$1]}"
  local out="$tmp/result/$name" status detail json

  # central
  detail="$("$here/check-published.sh" "$name" "$v" 2>&1)"
  status=$?
  if ((status == 0)); then
    echo -e "central\tok\t" >>"$out"
  elif grep -q 'throttled' <<<"$detail"; then
    echo -e "central\tFAIL\tCentral answered HTTP 429, so this is unknown rather than missing: https://repo1.maven.org/maven2/org/kiwiproject/$name/$v/" >>"$out"
  else
    echo -e "central\tFAIL\tnot on Maven Central: https://repo1.maven.org/maven2/org/kiwiproject/$name/$v/" >>"$out"
  fi

  # tag
  if gh api "repos/$r/git/ref/tags/v$v" >/dev/null 2>&1; then
    echo -e "tag\tok\t" >>"$out"
  else
    echo -e "tag\tFAIL\ttag v$v not found: https://github.com/$r/tags" >>"$out"
  fi

  # release
  if json="$(gh api "repos/$r/releases/tags/v$v" --jq '"\(.draft) \(.body | length)"' 2>/dev/null)"; then
    if [[ "${json%% *}" == "true" ]]; then
      echo -e "release\tFAIL\trelease v$v is still a draft: https://github.com/$r/releases" >>"$out"
    elif [[ "${json##* }" == "0" ]]; then
      echo -e "release\tFAIL\trelease v$v has empty notes: https://github.com/$r/releases/tag/v$v" >>"$out"
    else
      echo -e "release\tok\t" >>"$out"
    fi
  else
    echo -e "release\tFAIL\tno published GitHub release for v$v (a draft is not visible here): https://github.com/$r/releases" >>"$out"
  fi

  # milestones: the released version's, then the next one's (below)
  local milestones
  milestones="$(gh api "repos/$r/milestones?state=all&per_page=100" --paginate 2>/dev/null | jq -s 'add // []' 2>/dev/null)"
  if [[ -z "$milestones" || "$milestones" == "[]" ]]; then
    echo -e "milestone\tFAIL\tcould not list milestones: https://github.com/$r/milestones" >>"$out"
  else
    json="$(jq -r --arg v "$v" '[.[] | select(.title == $v)] | if length == 0 then "missing" else .[0] | "\(.state) \(.open_issues)" end' <<<"$milestones")"
    case "$json" in
      "closed 0") echo -e "milestone\tok\t" >>"$out" ;;
      missing) echo -e "milestone\tFAIL\tno milestone $v: https://github.com/$r/milestones?state=closed" >>"$out" ;;
      open*) echo -e "milestone\tFAIL\tmilestone $v is still open: https://github.com/$r/milestones" >>"$out" ;;
      *) echo -e "milestone\tFAIL\tmilestone $v is closed but has ${json##* } open issue(s): https://github.com/$r/milestones?state=closed" >>"$out" ;;
    esac
  fi

  # pom, and the milestone of the version it is at
  local pom_v expected
  pom_v="$(project_version "$name")"
  expected="$(next_snapshot "$v")"
  if [[ -z "$pom_v" ]]; then
    echo -e "pom\tFAIL\tcould not read the version from pom.xml on main: https://github.com/$r/blob/main/pom.xml" >>"$out"
    echo -e "next-ms\tn/a\tthe pom version is unknown" >>"$out"
  elif [[ "$pom_v" == "$expected" ]]; then
    echo -e "pom\tok\t" >>"$out"
  elif [[ "$pom_v" == *-SNAPSHOT ]]; then
    echo -e "pom\tn/a\tmain is at $pom_v, not $expected (a different bump?): https://github.com/$r/blob/main/pom.xml" >>"$out"
  else
    echo -e "pom\tFAIL\tmain is at $pom_v, which is not a SNAPSHOT (RUNBOOK Scenario 2): https://github.com/$r/blob/main/pom.xml" >>"$out"
  fi
  if [[ -z "$pom_v" ]]; then
    : # next-ms was reported with the pom
  elif [[ -z "$milestones" || "$milestones" == "[]" ]]; then
    echo -e "next-ms\tFAIL\tcould not list milestones: https://github.com/$r/milestones" >>"$out"
  else
    json="$(jq -r --arg v "${pom_v%-SNAPSHOT}" '[.[] | select(.title == $v and .state == "open")] | length' <<<"$milestones")"
    if [[ "$pom_v" != *-SNAPSHOT ]]; then
      echo -e "next-ms\tn/a\tmain is not at a SNAPSHOT" >>"$out"
    elif [[ "$json" == "0" ]]; then
      echo -e "next-ms\tFAIL\tno open milestone ${pom_v%-SNAPSHOT}: https://github.com/$r/milestones" >>"$out"
    else
      echo -e "next-ms\tok\t" >>"$out"
    fi
  fi

  # downstream: the libraries of this run that depend on this one
  local d have dependents=0 stale=""
  for d in "${run[@]}"; do
    [[ " ${deps[$d]} " == *" $name "* ]] || continue
    dependents=$((dependents + 1))
    if [[ "${type[$name]}" == "parent-pom" ]]; then
      have="$(parent_version "$d")"
    else
      have="$(property_version "$d" "$name.version")"
    fi
    if [[ -z "$have" ]]; then
      stale+=" $d (no reference found)"
    elif ! at_least "$have" "$v"; then
      stale+=" $d ($have)"
    fi
  done
  if ((dependents == 0)); then
    echo -e "downstream\tn/a\t" >>"$out"
  elif [[ -z "$stale" ]]; then
    echo -e "downstream\tok\t" >>"$out"
  else
    echo -e "downstream\tFAIL\tnot at $v or later in:$stale" >>"$out"
  fi
}

for name in "${run[@]}"; do
  throttle
  verify "$name" &
done
wait

# Table.
width=7
for name in "${run[@]}"; do
  ((${#name} > width)) && width=${#name}
done
printf "%-${width}s  %-8s" library version
for c in "${checks[@]}"; do printf '  %-10s' "$c"; done
echo

fails=0
cells=0
details=()
for name in "${run[@]}"; do
  printf "%-${width}s  %-8s" "$name" "${version[$name]}"
  for c in "${checks[@]}"; do
    line="$(awk -F'\t' -v c="$c" '$1 == c' "$tmp/result/$name")"
    status="$(cut -f2 <<<"$line")"
    detail="$(cut -f3- <<<"$line")"
    if [[ -z "$status" ]]; then
      status=FAIL
      detail="no result: the check did not run to the end"
    fi
    printf '  %-10s' "$status"
    cells=$((cells + 1))
    if [[ "$status" == "FAIL" ]]; then
      fails=$((fails + 1))
      details+=("FAIL  $name  $c: $detail")
    elif [[ "$status" == "n/a" && -n "$detail" ]]; then
      details+=("n/a   $name  $c: $detail")
    fi
  done
  echo
done

if ((${#details[@]} > 0)); then
  echo
  printf '%s\n' "${details[@]}"
fi
echo
echo "${#run[@]} libraries, $cells cells, $fails FAIL"
((fails == 0))
