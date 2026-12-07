#!/usr/bin/env bash
#
# Releases kiwi-star-deployer itself. This is not a Maven release: the version
# is an annotated git tag, the release notes are generated from the milestone
# by the kiwiproject changelog script, and "installing" is make install.
#
# Usage: scripts/release.sh [--dry-run] [--summary TEXT] VERSION [NEXT_MILESTONE]
#
# See "Releasing kiwi-star-deployer" in the README.

set -euo pipefail

REPO="${REPO:-kiwiproject/kiwi-star-deployer}"
CHANGELOG_SCRIPT="${CHANGELOG_SCRIPT:-$HOME/kiwiproject-changelog-script/.generate-kiwi-changelog}"
INSTALL_DIR="${INSTALL_DIR:-$(go env GOPATH 2>/dev/null)/bin}"
CHECK_COMMAND="${CHECK_COMMAND:-make check}"
BINARY=kiwi-star-deployer

usage() {
  cat <<USAGE
Usage: scripts/release.sh [--dry-run] [--summary TEXT] VERSION [NEXT_MILESTONE]

  VERSION          the version to release, for example 1.4.0 (the tag is v1.4.0
                   and the milestone is 1.4.0)
  NEXT_MILESTONE   if given, this milestone is created for the next release
  --summary TEXT   text added at the top of the release notes
  --dry-run        run the checks and print the commands, change nothing

Environment overrides: REPO, CHANGELOG_SCRIPT, INSTALL_DIR, CHECK_COMMAND
USAGE
}

die() {
  echo "error: $*" >&2
  exit 1
}

dry_run=false
summary=""
positional=()
while [[ $# -gt 0 ]]; do
  case "$1" in
    --dry-run) dry_run=true ;;
    --summary)
      [[ $# -ge 2 ]] || die "--summary needs a value"
      summary="$2"
      shift
      ;;
    -h | --help)
      usage
      exit 0
      ;;
    -*) die "unknown option: $1 (see --help)" ;;
    *) positional+=("$1") ;;
  esac
  shift
done

[[ "${#positional[@]}" -ge 1 && "${#positional[@]}" -le 2 ]] || {
  usage >&2
  exit 1
}
version="${positional[0]}"
next_milestone="${positional[1]:-}"

version_re='^[0-9]+\.[0-9]+\.[0-9]+$'
[[ "$version" =~ $version_re ]] || die "VERSION must look like 1.4.0, got: $version"
if [[ -n "$next_milestone" ]]; then
  [[ "$next_milestone" =~ $version_re ]] || die "NEXT_MILESTONE must look like 1.5.0, got: $next_milestone"
fi
tag="v$version"

cd "$(dirname "${BASH_SOURCE[0]}")/.."

# run prints a command and, unless this is a dry run, runs it.
run() {
  local prefix="+"
  $dry_run && prefix="would run:"
  printf '%s' "$prefix"
  printf ' %q' "$@"
  echo
  $dry_run || "$@"
}

step() {
  echo
  echo "== $*"
}

# --- checks: all read-only, and they run in a dry run too ---

step "Checking required tools"
for tool in git gh go make; do
  command -v "$tool" >/dev/null || die "$tool is not on the PATH"
done
[[ -x "$CHANGELOG_SCRIPT" ]] || die "the changelog script is not executable: $CHANGELOG_SCRIPT (set CHANGELOG_SCRIPT)"
[[ -n "$INSTALL_DIR" && "$INSTALL_DIR" != "/bin" ]] || die "could not work out INSTALL_DIR (is go installed?); set INSTALL_DIR"

step "Checking that main is clean and in sync with origin"
branch="$(git rev-parse --abbrev-ref HEAD)"
[[ "$branch" = "main" ]] || die "must be on main, but on: $branch"
[[ -z "$(git status --porcelain)" ]] || die "the working tree has uncommitted changes"
git fetch --quiet origin main --tags
[[ "$(git rev-parse HEAD)" = "$(git rev-parse origin/main)" ]] || die "main is not the same as origin/main (pull or push first)"

step "Checking that $tag has not been used"
git rev-parse --quiet --verify "refs/tags/$tag" >/dev/null && die "tag $tag already exists locally"
git ls-remote --exit-code --tags origin "refs/tags/$tag" >/dev/null 2>&1 && die "tag $tag already exists on origin"
release_err="$(gh release view "$tag" --repo "$REPO" 2>&1 >/dev/null)" && die "a GitHub release for $tag already exists"
case "$release_err" in
  *"not found"*) ;;
  *) die "could not check for a GitHub release for $tag: $release_err" ;;
esac
previous_tag="$(git describe --tags --abbrev=0)" || die "no previous tag to compare with"
echo "previous release: $previous_tag"

step "Checking milestone $version"
milestone="$(gh api "repos/$REPO/milestones?state=all&per_page=100" --jq ".[] | select(.title == \"$version\") | \"\(.state) \(.open_issues)\"")"
[[ -n "$milestone" ]] || die "milestone $version does not exist on $REPO"
read -r milestone_state milestone_open <<<"$milestone"
[[ "$milestone_state" = "open" ]] || die "milestone $version is $milestone_state, not open"
[[ "$milestone_open" = "0" ]] || die "milestone $version still has $milestone_open open issue(s) or pull request(s)"
echo "open, with no open issues or pull requests"

step "Checking that merged pull requests since $previous_tag are on milestone $version"
# Pull requests are found from squash-merge commit subjects ending in (#N),
# which is how this repository merges.
off_milestone=()
while read -r number; do
  [[ -n "$number" ]] || continue
  pr_milestone="$(gh pr view "$number" --repo "$REPO" --json milestone --jq '.milestone.title // ""')"
  if [[ "$pr_milestone" != "$version" ]]; then
    echo "#$number is on milestone: ${pr_milestone:-none}"
    off_milestone+=("$number")
  fi
done < <(git log --format=%s "$previous_tag..HEAD" | sed -n 's/.*(#\([0-9][0-9]*\))$/\1/p')
[[ "${#off_milestone[@]}" -gt 0 ]] || echo "all on $version"

step "Running $CHECK_COMMAND"
$CHECK_COMMAND
# A dirty tree would make make install embed a -dirty version, which could only
# be found after the tag was pushed and the release created.
[[ -z "$(git status --porcelain)" ]] || die "$CHECK_COMMAND changed files in the working tree; commit or discard those first"

# --- the release ---

changelog_args=(
  --repository "$REPO"
  --previous-rev "$previous_tag"
  --revision "$version"
  --output-type GITHUB
  --close-milestone
  --add-v-prefix-to-revisions
)
[[ -z "$next_milestone" ]] || changelog_args+=(--create-next-milestone "$next_milestone")
[[ -z "$summary" ]] || changelog_args+=(--summary "$summary")

step "Release plan"
echo "version:       $version (tag $tag, previous $previous_tag)"
echo "repository:    $REPO"
echo "install to:    $INSTALL_DIR"
[[ -z "$next_milestone" ]] || echo "next milestone: $next_milestone will be created"
if [[ "${#off_milestone[@]}" -gt 0 ]]; then
  moved=""
  for number in "${off_milestone[@]}"; do moved+=" #$number"; done
  echo "will be moved to milestone $version:$moved"
fi

if ! $dry_run; then
  echo
  read -r -p "Tag and push $tag, create the GitHub release and install? [y/N] " answer ||
    die "no answer (is stdin a terminal?), nothing was changed"
  [[ "$answer" = "y" || "$answer" = "Y" ]] || die "aborted, nothing was changed"
fi

tag_created=false
tag_pushed=false
on_exit() {
  status=$?
  if [[ "$status" -ne 0 ]] && $tag_created && ! $tag_pushed; then
    echo >&2 "The release stopped before $tag was pushed. Remove the local tag with: git tag -d $tag"
  elif [[ "$status" -ne 0 ]] && $tag_pushed; then
    cat >&2 <<RECOVER

The release stopped after $tag was pushed. Do not delete the tag or any release:
with immutable releases a deleted release's tag name can never be used again.
Finish by hand from $(pwd):

  $(printf '%q ' "$CHANGELOG_SCRIPT" "${changelog_args[@]}")
  make install INSTALL_DIR=$(printf '%q' "$INSTALL_DIR")

If the GitHub release for $tag already exists, skip the first command and check
that milestone $version was closed${next_milestone:+ and $next_milestone was created}.
RECOVER
  fi
}
trap on_exit EXIT

step "Releasing $version"
for number in "${off_milestone[@]+"${off_milestone[@]}"}"; do
  run gh pr edit "$number" --repo "$REPO" --milestone "$version"
done
run git tag -a "$tag" -m "Release $version"
tag_created=true
run git push origin "$tag"
tag_pushed=true
run "$CHANGELOG_SCRIPT" "${changelog_args[@]}"
run make install INSTALL_DIR="$INSTALL_DIR"

if $dry_run; then
  echo
  echo "dry run: nothing was changed"
  exit 0
fi

step "Checking the installed version"
installed="$("$INSTALL_DIR/$BINARY" --version)"
expected="$BINARY version $tag"
[[ "$installed" = "$expected" ]] || die "the installed binary reports \"$installed\", expected \"$expected\""
echo "$installed"
echo
echo "Released $version."
