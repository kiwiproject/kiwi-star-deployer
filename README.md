# kiwi-star-deployer

[![CI](https://github.com/kiwiproject/kiwi-star-deployer/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/kiwiproject/kiwi-star-deployer/actions/workflows/ci.yml?query=branch%3Amain)
[![CodeQL](https://github.com/kiwiproject/kiwi-star-deployer/actions/workflows/codeql.yml/badge.svg)](https://github.com/kiwiproject/kiwi-star-deployer/actions/workflows/codeql.yml)
[![Quality Gate Status](https://sonarcloud.io/api/project_badges/measure?project=kiwiproject_kiwi-star-deployer&metric=alert_status)](https://sonarcloud.io/summary/new_code?id=kiwiproject_kiwi-star-deployer)
[![Coverage](https://sonarcloud.io/api/project_badges/measure?project=kiwiproject_kiwi-star-deployer&metric=coverage)](https://sonarcloud.io/summary/new_code?id=kiwiproject_kiwi-star-deployer)

A CLI tool that automates releasing kiwiproject Java and Kotlin libraries in
the correct dependency order, handling version propagation, parallel stages,
Maven Central verification, changelog generation, and failure recovery.

## Overview

kiwiproject libraries have interdependencies: releasing them manually in the
right order, bumping POM versions between stages, and verifying downstream CI
is tedious and error-prone. `kiwi-star-deployer` automates the full sequence:

1. Builds a dependency graph from your config and computes release stages
2. Releases all libraries in each stage in parallel using `mvn release:perform`
3. Waits for each library to appear in Maven Central
4. Generates a changelog and closes the GitHub milestone for each library
5. Updates downstream POM files, in parallel, and verifies CI passes before the next stage
6. Writes incremental state so a failed run can be resumed from where it left off

If a release has already gone wrong, see [RUNBOOK.md](RUNBOOK.md) for
recovery procedures instead of this document.

## Prerequisites

The following tools must be installed and on your PATH before running:

- `git`
- `gh` (GitHub CLI) version 2.40.0 or later, authenticated via `gh auth login`
- `mvn` (Maven)
- `gpg`, able to sign with your release key (see [GPG signing](#gpg-signing))
- `.generate-kiwi-changelog` (the [kiwiproject changelog script](https://github.com/kiwiproject/kiwiproject-changelog))

Run `kiwi-star-deployer preflight` at any time to verify all prerequisites.

Every configured library's local clone must be on the `main` branch with no
uncommitted changes before `release` touches it; `main` is reset to match
`origin/main` first. There is no support for releasing from any other branch.

## Installation

Clone the repository and install:

```sh
git clone https://github.com/kiwiproject/kiwi-star-deployer
cd kiwi-star-deployer
make install
```

This builds the binary with the version embedded from the current git tag and
copies it to `$(go env GOPATH)/bin` (typically `~/go/bin`). To install
elsewhere:

```sh
make install INSTALL_DIR=/usr/local/bin
```

Other useful targets:

```sh
make test     # run tests
make vet      # run go vet
make lint     # run golangci-lint
make check    # vet + test + lint (matches CI)
make help     # list all targets
```

## Releasing kiwi-star-deployer

Releasing this tool is not a Maven release: nothing is deployed and there is no
SNAPSHOT bump. The version is an annotated git tag `vX.Y.Z`, the GitHub release
notes are generated from the `X.Y.Z` milestone by the kiwiproject changelog
script, and `make install` builds the binary with that tag as its version.
`scripts/release.sh` does all of it:

```sh
scripts/release.sh --dry-run 1.4.0 1.5.0   # checks everything, prints the commands, changes nothing
scripts/release.sh 1.4.0 1.5.0             # the same, then asks before tagging
```

The first argument is the version to release. The optional second one is the
next milestone to create. `--summary TEXT` adds text at the top of the release
notes. Nothing is changed until you answer `y` to the confirmation.

Before it changes anything, the script checks that you are on `main` with a
clean working tree that matches `origin/main`, that tag `vX.Y.Z` and its GitHub
release do not exist yet, that milestone `X.Y.Z` exists and has no open issues
or pull requests, and that `make check` passes. It does not look at the
milestones of individual issues and pull requests: the release notes come from
the milestone, so keep those correct before releasing.

Then it creates the annotated tag (message `Release X.Y.Z`), pushes only that
tag, runs the changelog script (which creates the GitHub release, closes the
milestone and creates the next one), runs `make install`, and checks that the
installed binary reports exactly `vX.Y.Z`, with no commit suffix and no
`-dirty`. It runs the installed binary by its path, so it does not depend on a
shell alias.

These can be overridden through the environment:

| Variable | Default |
| --- | --- |
| `CHANGELOG_SCRIPT` | `~/kiwiproject-changelog-script/.generate-kiwi-changelog` |
| `INSTALL_DIR` | `$(go env GOPATH)/bin`, the same as the Makefile |
| `CHECK_COMMAND` | `make check` (for example `mise exec -- make check`) |
| `REPO` | `kiwiproject/kiwi-star-deployer` |

If the script stops after it pushed the tag, it prints the commands to finish by
hand. Do not delete the tag or the release and start over: GitHub immutable
releases, which this repository has, never allow a deleted release's tag name to
be used again, so a version that went wrong is fixed by releasing the next one
(see [RUNBOOK.md](RUNBOOK.md#scenario-5-redoing-a-release)).

## Configuration

The tool reads a TOML config file. The config path is resolved in this order:

1. `--config <path>` flag
2. `KIWI_STAR_DEPLOYER_CONFIG` environment variable
3. `kiwi-star-deployer.toml` in the current directory (default)

### Full annotated example

```toml
[settings]
# Directory where library repositories are cloned.
# Default: ~/.kiwi-star-deployer/workspace
workspace = "~/.kiwi-star-deployer/workspace"

# Path to the JSON file that tracks release run state (used by --resume).
# Default: ~/.kiwi-star-deployer/state.json
state_path = "~/.kiwi-star-deployer/state.json"

# Maven groupId shared by all libraries.
# Default: org.kiwiproject
group_id = "org.kiwiproject"

# Path or name of the changelog generation script.
# Default: .generate-kiwi-changelog
changelog_script = ".generate-kiwi-changelog"

# Label applied to GitHub issues created for downstream POM dependency bumps.
# Default: dependencies
dependency_bump_issue_label = "dependencies"

# Per-library timeout for mvn release:prepare release:perform.
# Default: 1h
maven_release_timeout = "1h"

# How long to wait for a released artifact to appear in Maven Central.
# Default: 1h
maven_central_max_wait = "1h"

# How often to poll Maven Central while waiting.
# Default: 30s
maven_central_poll_interval = "30s"

# How long to wait for CI runs to appear and complete after a POM update push.
# Default: 30m
ci_max_wait = "30m"

# How often to poll GitHub Actions while waiting for CI to complete. A poll
# that fails (for example on a transient GitHub error) is retried on the next
# cycle; the wait fails only after three failed polls in a row.
# Default: 1m
ci_poll_interval = "1m"

# How many times a CI run that failed after a POM update is re-run before the
# release halts. 0 turns re-runs off; see "CI re-runs" below.
# Default: 1
ci_rerun_attempts = 1

# Age in days after which run log directories are automatically deleted at
# the end of a successful release. 0 disables auto-purge.
# Default: 0
log_retention_days = 30


# Each library to be released is declared as [library.<name>].
# The name is used as the Maven artifactId.

[library.kiwi-parent]
repo = "kiwiproject/kiwi-parent"   # GitHub repository (required)
type = "parent-pom"                 # optional; see Library types below

[library.kiwi-bom]
repo = "kiwiproject/kiwi-bom"
type = "bom"
depends_on = ["kiwi-parent"]       # releases after kiwi-parent; POM updated automatically

[library.kiwi]
repo = "kiwiproject/kiwi"
depends_on = ["kiwi-parent", "kiwi-bom"]

# kiwi-libraries-bom aggregates all library versions, so it depends on everything
# and is released last.
[library.kiwi-libraries-bom]
repo = "kiwiproject/kiwi-libraries-bom"
type = "library-bom"               # at most one library may have this type
depends_on = ["kiwi-parent", "kiwi-bom", "kiwi"]
```

### Settings reference

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `workspace` | string | `~/.kiwi-star-deployer/workspace` | Directory for cloned repos |
| `state_path` | string | `~/.kiwi-star-deployer/state.json` | Release run state file |
| `group_id` | string | `org.kiwiproject` | Maven groupId |
| `changelog_script` | string | `.generate-kiwi-changelog` | Changelog script name or path |
| `dependency_bump_issue_label` | string | `dependencies` | Label applied to GitHub issues created for downstream POM dependency bumps |
| `maven_release_timeout` | duration | `1h` | Per-library timeout for mvn release:prepare release:perform |
| `maven_central_max_wait` | duration | `1h` | Max wait for Maven Central publication |
| `maven_central_poll_interval` | duration | `30s` | Poll interval for Maven Central |
| `ci_max_wait` | duration | `30m` | Max wait for CI runs to complete |
| `ci_poll_interval` | duration | `1m` | Poll interval for CI runs; see "Parallel POM updates" |
| `ci_rerun_attempts` | int | `1` | How many times to re-run a failed CI run after a POM update before halting; `0` turns re-runs off |
| `log_retention_days` | int | `0` | Auto-purge run logs older than this many days after each successful release; `0` disables auto-purge |

Duration values use Go duration syntax: `30s`, `5m`, `1h30m`.

### Library fields

| Field | Required | Description |
|-------|----------|-------------|
| `repo` | yes | GitHub repository in `owner/repo` format |
| `type` | no | Library type (see below) |
| `depends_on` | no | Names of libraries this one depends on |

### Library types

| Type | Description |
|------|-------------|
| (unset) | Regular library |
| `parent-pom` | Maven parent POM |
| `bom` | Bill of Materials POM |
| `library-bom` | Library-managed BOM; at most one per config, always released last, and no library may list it in `depends_on` |

> [!WARNING]
> Every library whose POM is updated by this tool (all non-`parent-pom` types)
> must declare each kiwiproject dependency version as a property named exactly
> `<artifactId>.version` — for example `<kiwi-bom.version>3.2.0</kiwi-bom.version>`
> for artifactId `kiwi-bom`. The tool uses `mvn versions:set-property` to update
> these properties before release. If a dependency uses a literal version element
> or a differently-named property, the update will silently do nothing and the
> release will proceed with the stale version. The only exception is `parent-pom`
> dependencies, which are declared as a literal version in `<parent>` and updated
> via `mvn versions:update-parent`. That goal changes only the root POM's
> `<parent>` (submodules that inherit from the root POM are left alone), so a
> `parent-pom` dependency must be the root POM's actual parent.

## Changelog tool configuration

`kiwi-star-deployer` invokes the [kiwiproject changelog script](https://github.com/kiwiproject/kiwiproject-changelog)
after each library release. The script automatically picks up user preferences
from `~/.kiwi-changelog.yml`.

If the script fails (for example on a transient GitHub error), it is run
again, up to three attempts in all with a growing delay between them, but
only while the library's GitHub release does not exist yet. The script
creates the release before it closes the milestone, so a failure after that
point is not retried; the error says so, and the milestone steps need a
manual check.

At minimum, set these two keys:

```yaml
useTagDateForRelease: true
addMilestoneLink: true
```

`useTagDateForRelease: true` stamps the changelog entry with the date of the
release tag rather than the date the changelog was generated, which gives
accurate dates when releasing multiple libraries in sequence.

`addMilestoneLink: true` links each changelog entry to its GitHub milestone,
making it easy to navigate from a release to the full set of issues it closed.

### Category configuration

The changelog script groups issues by label into categories. Configure the
mapping to match your label taxonomy. A full working example for kiwiproject
is available in the repository as
[sample-kiwi-changelog.yml](https://github.com/kiwiproject/kiwiproject-changelog/blob/main/sample-kiwi-changelog.yml).

A minimal `~/.kiwi-changelog.yml` looks like:

```yaml
useTagDateForRelease: true
addMilestoneLink: true

categories:
  - title: Breaking Changes
    labels:
      - API change
  - title: New Features
    labels:
      - new feature
  - title: Bug Fixes
    labels:
      - bug
  - title: Improvements
    labels:
      - enhancement
  - title: Dependency Updates
    labels:
      - dependencies
    emoji: 📦
  - title: Other Changes
    default: true
    labels:
      - documentation
      - chore
```

## Commands

All commands accept a `--config <path>` flag. The config path can also be set via the `KIWI_STAR_DEPLOYER_CONFIG` environment variable. If neither is provided, `kiwi-star-deployer.toml` in the current directory is used.

### release

Releases all libraries in dependency order.

```sh
kiwi-star-deployer release [flags]
```

| Flag | Description |
|------|-------------|
| `--dry-run` | Print the release plan without executing any steps |
| `--only <libs>` | Release only the named libraries (comma-separated or repeated) |
| `--resume` | Resume a previously failed run, skipping already-completed libraries |
| `--skip <lib>` | Treat a library as already released; requires `--resume` (repeatable). The version is resolved from the latest release tag and verified to exist on Maven Central |
| `--summary <libname=text>` | Prepend inline summary text to the changelog for a library (repeatable) |
| `--summary-file <libname=/path>` | Prepend the contents of a file as a summary to the changelog for a library (repeatable) |
| `--no-auto-skip` | Release every library, even ones with no changes since their last release (cannot be combined with `--resume`) |
| `--allow-open-issues` | Release even if a library's release milestone still has open issues or pull requests (by default the version check fails on them) |
| `--create-dependency-bump-issues` | Create GitHub issues for downstream POM dependency version bumps (default `true`; pass `=false` to disable) |

Before touching anything, `release` runs the same checks as `preflight`
and `check-versions` and refuses to start if any fail (both are skipped
for `--dry-run`). In particular, every library's POM SNAPSHOT version
must have a matching open GitHub milestone. With `--only`, the milestone
check covers just the selected libraries, so an unrelated library's
mismatch cannot block a patch release that does not involve it. The
release milestone (the one named after the POM version) must also have
no open issues or pull requests, so work meant for the release is not
closed along with the milestone; `--allow-open-issues` turns that failure
into a warning. Every library in the run is checked, including ones that
auto-skip because nothing changed, so override the check for those if needed.
`--dry-run` does not run these checks, so it does not report
open issues either. The milestone check is skipped on `--resume`: a run that
failed between publishing and the changelog step legitimately has no next
milestone yet, and the resume itself creates it while recovering.

While computing the plan, both `plan` and `release` also validate the
config against each library's actual POM: any dependency in the POM
(parent, dependencies, or dependencyManagement) whose groupId matches
`group_id` and whose artifactId names another configured library must be
listed in that library's `depends_on`. A missing edge would silently
corrupt release ordering, so it fails the plan before anything is
released. This applies to the `library-bom` too, where the stakes are
highest: an artifact managed in the BOM's POM but missing from its
`depends_on` would never get its version property bumped, so the BOM
would be released pointing at a stale version.

Libraries with no changes since their last release are skipped
automatically: if a library's two most recent commits are the
maven-release-plugin commits from its previous release, there is nothing
new to release. A skipped library still has its Maven Central
availability verified, and if the GitHub release for its tag is missing
(a previous run failed between publishing and the changelog step), the
changelog step is run for the already-released version. Pass
`--no-auto-skip` to force every library to release regardless. Because
resume recovery depends on this auto-skip detection, `--no-auto-skip`
cannot be combined with `--resume`: a resumed run with it disabled would
release a new version on top of an unrecorded previous one. If a
`--no-auto-skip` run fails partway, resume it normally — forced releases
of still-unchanged libraries are skipped — and afterwards force just
those libraries with a fresh `release --no-auto-skip --only <libs>`.

The Maven release build itself runs with tests skipped
(`-Darguments=-DskipTests`); each repository's CI is the quality gate.

**Examples**

Preview what would be released without doing anything:

```sh
kiwi-star-deployer release --dry-run
```

Release only specific libraries (patch release):

```sh
kiwi-star-deployer release --only kiwi-parent,kiwi-bom
```

Resume after a failure, treating a manually-released library as done:

```sh
kiwi-star-deployer release --resume --skip kiwi-test
```

`--skip` asserts that the library's release already succeeded: the
version is taken from its latest release tag and must exist on Maven
Central, otherwise the run refuses to start. A library that is skipped
this way, or that already completed earlier in the run, gets no POM update
and no CI verification on resume, since its release is already final; its
released version is still used to update the libraries that depend on it.
To recover a library whose release *failed*, resume without `--skip` —
auto-skip detection verifies Maven Central and re-runs the changelog step
as needed, which `--skip` would bypass. For recovery procedures beyond a
plain `--resume` — a release that died before Maven Central confirmed it,
or before `release:prepare` even finished — see [RUNBOOK.md](RUNBOOK.md).

Major release with per-library changelog summaries:

```sh
kiwi-star-deployer release \
  --summary kiwi="This release removes deprecated APIs from 4.x. See migration guide for details." \
  --summary kiwi-bom="Tracks kiwi 5.0.0."
```

Or using summary files:

```sh
kiwi-star-deployer release \
  --summary-file kiwi=/path/to/kiwi-summary.txt \
  --summary-file kiwi-bom=/path/to/kiwi-bom-summary.txt
```

---

### plan

Prints the computed release stages, dependency ordering, and resolved versions.
Versions are read from each library's `pom.xml` as committed on `origin/main`:
repos missing from the workspace are cloned first and existing clones are
fetched, but local working copies are never modified and nothing is pushed or
released. Useful for verifying the dependency graph before a release.

Note that `plan` derives everything from POMs and deliberately does not check
GitHub milestones, so a clean plan can still be blocked by the milestone gate
when `release` runs. Run [check-versions](#check-versions) alongside `plan` to
verify milestone state ahead of time; `release` runs it automatically.

```sh
kiwi-star-deployer plan
```

Example output:

```
Stage 1:  kiwi-parent  2.9.0-SNAPSHOT -> 2.9.0  (next: 2.10.0-SNAPSHOT)
Stage 2:  kiwi-bom     1.3.0-SNAPSHOT -> 1.3.0  (next: 1.4.0-SNAPSHOT)
          kiwi         5.3.0-SNAPSHOT -> 5.3.0  (next: 5.4.0-SNAPSHOT)
Stage 3:  kiwi-libraries-bom  2.1.0-SNAPSHOT -> 2.1.0  (next: 2.2.0-SNAPSHOT)
```

---

### preflight

Verifies that all required tools are installed, on your PATH, and (for `gh`)
authenticated. Run this before your first release to catch configuration
problems early.

```sh
kiwi-star-deployer preflight
```

Example output:

```
[PASS]  git
[PASS]  gh
[PASS]  gh version
[PASS]  gh auth
[PASS]  mvn
[PASS]  .generate-kiwi-changelog
[PASS]  gpg signing

Note: Maven Central publishing credentials cannot be verified in advance;
mvn release:perform is the first step that exercises them. Ensure
~/.m2/settings.xml is configured before the first release.
```

#### GPG signing

The release runs Maven with `-B` (non-interactive). In that mode
maven-gpg-plugin passes `--pinentry-mode error` to gpg, which forbids
gpg-agent from launching pinentry: signing works only if the agent already
has the passphrase cached, and otherwise fails with `gpg: signing failed: No
pinentry`. (Running `mvn` interactively, as a hand-run release script does,
avoids this because pinentry is allowed to run.)

So the `gpg signing` check signs an empty message with pinentry allowed
and leaves the passphrase cached. This works with a GUI pinentry such as
pinentry-mac (which answers silently from a saved Keychain entry, or shows
a dialog); a terminal-based pinentry is not supported, because the check
has no terminal. It signs with gpg's default key, so if Maven signs with a
different one (`gpg.keyname`), set `default-key` in `~/.gnupg/gpg.conf` to
match. `release` runs this
check at startup and again before each library's Maven release, and fails
that library before anything is tagged or pushed if gpg cannot sign.

The cache is idle-timeout based. If a library's build takes longer than
`default-cache-ttl` between the warm-up and signing, raise it in
`~/.gnupg/gpg-agent.conf` (for example `default-cache-ttl 3600`), then run
`gpgconf --reload gpg-agent`.

Even with a warm agent, one library in a large stage has occasionally failed
with `No pinentry` when many libraries began signing at once (the cause is not
known). Since this happens in the verify build, before anything is tagged or
pushed, `release` handles it: if the release tag does not exist yet, it resets
the library's workspace (`git reset --hard` and `git clean -fd`), warms the
agent again and runs Maven once more, noting this in the library's log. If the
retry fails too, the error says so; run the two git commands in that
library's workspace, then `--resume`.

---

### check-versions

Verifies that every configured library's POM SNAPSHOT version has a matching
open GitHub milestone, and warns if that milestone still has open issues or
pull requests. Both are read via the GitHub API, so nothing is cloned
and the workspace is not touched. The same check runs automatically at the
start of every `release`. A failure usually means a milestone was renamed,
closed early, or never created after a previous release.

```sh
kiwi-star-deployer check-versions
```

Example output:

```
[PASS]  kiwi-parent  3.0.16
[WARN]  kiwi-test    3.1.0  milestone 3.1.0 has 1 open issue or PR
[FAIL]  kiwi         5.3.0  pom says 5.3.0 but open milestones are: 5.4.0
```

Open issues are only a warning here, since milestones normally have open issues
during a cycle. `release` fails on them instead (see `--allow-open-issues`).

---

### changes

Shows what has changed in each library since its last GitHub release, to
help decide which libraries are worth releasing and what to pass to
`release --only`. It reads the GitHub API only, so nothing is cloned and the
workspace is not touched.

```sh
kiwi-star-deployer changes
kiwi-star-deployer changes --only kiwi,kiwi-test -v
```

| Flag | Description |
|------|-------------|
| `--only <libs>` | Check only the named libraries (comma-separated or repeated) |
| `-v`, `--verbose` | List the commits behind each library's counts |

Example output:

```
LIBRARY      LAST RELEASE  COMMITS  DEPS  MAINT  OTHER
kiwi         v5.4.0        28       21    3      4
kiwi-parent  v3.0.45       2        1     1      0
kiwi-new     (none)        -        -     -      -
```

`COMMITS` is the number of commits on `main` since the library's latest
GitHub release, not counting the `[maven-release-plugin]` commits (the
"prepare for next development iteration" commit always follows the release
tag, so without this every library would look changed). The other columns
split that count by a guess based on each commit's author and the start of
its message:

- `DEPS`: commits by Dependabot, or whose message starts with `chore(deps`,
  `deps:` or `bump`.
- `MAINT`: messages starting with `ci`, `build`, `chore`, `docs`, `test`,
  `style` or `refactor` followed by `:`, `(` or `!`.
- `OTHER`: everything else, which includes the real changes.

This is a heuristic, not a verdict: use `-v` to read the commits before
deciding. A library with no GitHub release shows `(none)`. At most the first
100 commits are classified, so for a library with more than that the
total is exact and a note says how many were broken down. The command exits
non-zero only if a library could not be checked.

---

### status

Displays the state of the current or most recent release run: which libraries
completed, at what version and time, how long each release took, and which
library failed (if any). A library that was skipped, or that was completed by
a run from before durations were recorded, shows no duration.

Below the completed libraries, `Elapsed` is the time from the start of the run
to the last library that completed. It is not the sum of the library durations,
because the libraries of a stage release in parallel. A run that was resumed
keeps its original start, so the time between its sessions is included. Nothing
is shown until a library has completed.

```sh
kiwi-star-deployer status
```

Example output:

```
Run: 2024-11-15T14:30:00Z

Completed:
  kiwi-parent          2.9.0  2024-11-15T14:37:12Z  7m12s
  kiwi-bom             1.3.0  2024-11-15T14:45:10Z  5m48s

Elapsed: 15m10s (run start to last completion)

Failed:
  library:  kiwi
  step:     maven-release
  error:    exit status 1
```

---

### logs

Inspects and manages release run log directories.

```sh
kiwi-star-deployer logs list
kiwi-star-deployer logs show [run] [-f] [--library kiwi]
kiwi-star-deployer logs purge --older-than 30d
```

`logs list` prints one line per run: the run ID, how many libraries completed,
and whether the run failed (and at which step). `logs purge` deletes run
directories older than the given age — Go durations like `24h` or day counts
like `30d` — after listing what will be deleted and prompting for
confirmation; pass `--yes` to skip the prompt.

`logs show` prints a run's `session.log`, colored like the release console (see
[Color](#color); it takes the same `--color` flag). The run can be a directory
name or the run ID that `logs list` prints, and defaults to the latest run.
With `-f`/`--follow` it keeps printing new output as the file grows, checking
once a second, until you press Ctrl-C, so you can watch a release from another
terminal. With `--library kiwi` it prints that library's own log (`kiwi.log`,
or `kiwi-pom-update` for its POM update) instead; those are the raw Maven and
git output, so they are never colored.

## How stages work

`kiwi-star-deployer` builds a directed acyclic graph from the `depends_on`
declarations in your config and performs a topological sort to determine
release order. Libraries with no dependencies on each other are grouped into
the same stage and released in parallel; libraries that depend on the output
of a previous stage wait until that stage completes.

For example, given this dependency graph:

```
kiwi-parent
    ├── kiwi-bom
    └── kiwi (depends on kiwi-parent and kiwi-bom)
            └── kiwi-libraries-bom (depends on all three)
```

The tool computes three stages:

```
Stage 1:  kiwi-parent
Stage 2:  kiwi-bom, kiwi          (parallel — neither depends on the other)
Stage 3:  kiwi-libraries-bom
```

Before each stage starts (other than the first), the tool updates the
`pom.xml` of every library in that stage to the released versions of any
dependencies from earlier stages, commits the change, pushes it, and waits
for GitHub Actions CI to pass. Dependency bumps are deferred and batched
this way rather than applied the moment each dependency becomes available:
a library depending on artifacts released across several earlier stages
gets one combined commit and one CI verification, immediately before its
own stage, instead of a separate cycle per earlier stage. This matters most
for `library-bom`, which typically depends on nearly every other library —
without batching it would otherwise go through a separate commit and CI
wait after almost every stage in the run.

For each dependency in that commit, a GitHub issue is also created on the
library's own repo, titled like Dependabot titles a Maven bump (e.g.
"chore(deps): bump org.kiwiproject:kiwi from 5.3.0 to 5.4.0", where the
previous version is read from the library's pom.xml before the bump, and
left out of the title if it can't be found), labeled with
`dependency_bump_issue_label` and tagged with the library's own upcoming
milestone, then referenced with a `Closes #NNN` line in the same commit.
GitHub auto-closes the issue on push, and because kiwiproject-changelog
builds its changelog entirely from issues and PRs tied to a milestone —
never from commit content — this is what makes an automated dependency
bump show up in the next changelog instead of going unreported. The
library's own upcoming milestone must already exist (created by its
previous release); a missing milestone fails the run rather than being
created automatically. Pass `--create-dependency-bump-issues=false` to skip
this and leave POM update commits exactly as they were before this feature
existed.

#### CI re-runs

CI sometimes fails for reasons that have nothing to do with the bump: a flaky
test, or GitHub itself. So when a run fails after a POM update, the tool
re-runs it, `ci_rerun_attempts` times (once by default), and keeps waiting on
the same run, with a fresh `ci_max_wait` for each re-run. The console says so
plainly, with the run's URL, such as `CI kiwi: run 123 failed (conclusion: failure,
https://github.com/...); asking GitHub to re-run the failed jobs (re-run 1 of 1)`. A run
that fails again after the last re-run halts the release as before, and the
error says how many re-runs were tried.

It asks GitHub to re-run only the failed jobs (`gh run rerun --failed`); if
GitHub refuses that, for example because a run that never started has no jobs,
it asks for all of the jobs to be re-run. The wait for CI restarts at
`ci_max_wait` each time a run is re-run, for all the runs of that commit. It re-runs runs that ended as `failure`, `timed_out`, `cancelled`
or `startup_failure`, and reports any other conclusion, such as
`action_required`, at once. Because a real failure fails again, re-running
costs time, not correctness, but it can also let a flaky test that hides a real
bug pass, so keep the number small, or set `ci_rerun_attempts = 0` to turn it
off. A `release --resume` that finds a failed run on a commit that was already
pushed re-runs it in the same way.

#### Parallel POM updates

Within a stage, the POM updates run in parallel, each with its own CI wait, the
way the releases do, so a stage with eight libraries waits for the slowest of
the eight CI runs instead of for all eight in turn. The CI lines name their
library (`CI kiwi-test: run 123 status: in_progress`) so that lines from
libraries waiting at the same time can be told apart. If an update or its CI
fails, the others still finish, so that `--resume` starts from settled
workspaces; every failure is printed, the state file records the first in stage
order, and the error says how many others failed. No library of the stage is
released after any of its updates fails. The halt therefore comes only once every library of the stage has finished, so a failure that happens early can wait for the slowest CI run, including its re-runs.

Each library polls GitHub about twice a cycle, so a stage of eight libraries
makes about 15 calls a minute at the default `ci_poll_interval` of `1m`, well
under GitHub's limit of 5,000 requests an hour for an authenticated user.
Raise the interval if you share the token with other automation.

If any library in a stage fails, the entire run halts. Use `kiwi-star-deployer status`
to see what completed, then `kiwi-star-deployer release --resume` to pick up
where it left off.

## Log files

Each `release` run creates a timestamped directory under `<parent of workspace>/logs/`:

```
~/.kiwi-star-deployer/logs/
└── 2024-11-15T14-30-45/
    ├── kiwi-parent.log
    ├── kiwi-bom.log
    ├── kiwi.log
    ├── kiwi-libraries-bom.log
    └── kiwi-libraries-bom-pom-update.log
```

Each library gets one log file capturing all output from its `mvn release:perform`,
Maven Central verification, and changelog steps. POM update commits get a
separate `<library>-pom-update.log` file. Log files are written in real time,
so you can `tail -f` them during a long release run.

The run's progress output, which is what `release` prints and what ends up in
`session.log`, starts every line with the time of day, such as
`21:40:21  Stage 1 of 3: kiwi-parent`. The first line says the date the
run started, and a resumed run says the date on its `--- resumed at ... ---`
line. A run that goes past midnight gets a `--- 2026-10-23 ---` line where the
date changes. The per-library log files are copies of what Maven and the
changelog script printed, so they have no added timestamps.

While a library waits for Maven Central, its log says `not yet available` for
each check that found nothing. Any other answer, such as an HTTP 429 from rate
limiting, is shown as `could not check (HTTP 429)` instead, so a throttled
check is not mistaken for a slow publish. Every request to Maven Central
identifies itself with a `User-Agent` such as `kiwi-star-deployer/v1.3.1
(+https://github.com/kiwiproject/kiwi-star-deployer)`, because Central has
answered 429 to the default one that Go's HTTP client sends.

The progress output also says how long things took. Each `done` line has the
library's release time, such as `done    kiwi  (7m12s, log: ...)`, and each
stage ends with a `Stage 2 took 31m4s` line. A stage starts with its header,
`Stage 2 of 3: ...`, and everything printed under it, up to that line, belongs
to the stage: the POM updates and CI waits that precede its releases, and then
the releases themselves. At the end of a successful
run, a table lists the libraries released, slowest first, and the last line
is `Elapsed:`, the time since the run started. A run that fails prints
`Elapsed:` too. For a resumed run, it covers only the resumed part.

Set `log_retention_days` to automatically delete run directories older than
that many days at the end of each successful release, without prompting. It's
disabled by default (`0`); nothing is deleted unless you set it. Past runs can
be listed and manually purged with the [logs](#logs) command.

## Color

On a terminal, `release`, `preflight`, `check-versions` and `logs show` color
their console output so the stages and results are easy to spot: stage headers
in bold cyan, `[PASS]`, `done`, `CI passed` and `Released` in green, `[FAIL]`,
`FAILED` and `error:` in red, skips and retries in yellow, and the CI polling
lines and timestamps dimmed. Whole lines are colored, mostly based on how they
start; retries and CI problems are recognized by a key phrase. `session.log` is
always plain text, so it can be searched with `grep` and pasted into an issue.

The `--color` flag of those commands takes `auto` (the default),
`always` or `never`. With `auto`, color is used only when the output is a
terminal, and the `NO_COLOR` environment variable (set to anything) or
`TERM=dumb` turns it off. `--color always` uses color even when the output is
piped, for example into `less -R`, and it overrides `NO_COLOR`. The
other commands do not use color yet.

## Resetting to a clean slate

If the workspace or state file get into a confusing state, no special
command is needed — the tool's mutable state lives in exactly two places,
both plain files or directories:

- `workspace` (default `~/.kiwi-star-deployer/workspace`) — cloned repos
- `state_path` (default `~/.kiwi-star-deployer/state.json`) — run state

To start over:

```
rm -rf ~/.kiwi-star-deployer/workspace ~/.kiwi-star-deployer/state.json
```

(use your configured paths if you changed `workspace`/`state_path`)

Before deleting anything, run `kiwi-star-deployer status`. If it shows a
Failed entry, or the run otherwise looks incomplete, some libraries may be
only partially released — check the affected repos on GitHub first.
Deleting `state.json` loses the ability to `--resume`, and deleting
`workspace` can discard commits that only exist in the local clone and were
never pushed.

Log files are unaffected by this and are managed separately; see
[Log files](#log-files) above.

## Releasing this tool itself

This is a Go CLI, not a Java library, so it is not in `kiwi-star-deployer.toml`
and is not released by running itself — the process below is entirely manual,
and quite different from the Maven Central release flow it automates for
every other kiwiproject repo.

There is no version number to bump in source. `cmd/root.go` just declares
`var version = "dev"`; the real value is injected at build time from the
Makefile:

```makefile
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
LDFLAGS := -X github.com/kiwiproject/kiwi-star-deployer/cmd.version=$(VERSION)
```

So the version is whatever the nearest git tag says — releasing a new version
means creating that tag, then generating a changelog for it the same way this
tool does for the libraries it releases:

```sh
git tag -s vX.Y.Z -m "Release X.Y.Z"
git push origin vX.Y.Z

.generate-kiwi-changelog -r kiwiproject/kiwi-star-deployer \
  -p vPREVIOUS -R vX.Y.Z --output-type GITHUB \
  --close-milestone --create-next-milestone NEXT \
  --add-v-prefix-to-revisions
```

`make install` afterward picks up the new version automatically, since it
re-runs `git describe --tags` against whatever `main` is now at.
