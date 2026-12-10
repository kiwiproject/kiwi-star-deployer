# kiwi-star-deployer — Recovery Runbook

This document is for when a release has already gone wrong: the process
died, a step failed, or the state on disk and the state on GitHub/Maven
Central no longer agree. For how to run a release normally, see
[README.md](README.md).

Some of the scenarios below are now explained inline in the error message
you'll actually see — this document exists for the cases where the tool
can only tell you *what* is wrong, not the full recipe for fixing it, and
for the couple of cases it can't detect at all.

## Start here: diagnose before acting

Run:

```sh
kiwi-star-deployer status
```

If the last run didn't finish cleanly, this prints a `Failed:` block with
the library, the step it failed at, and the error. Use the step to find
the right scenario below:

| Failed step          | What it means                                                                  |
| --------------------- | ------------------------------------------------------------------------------- |
| `maven-release`       | Died during `release:prepare`/`release:perform` itself — [Scenario 2](#scenario-2-originmain-left-on-a-non-snapshot-version); if the error mentions `No pinentry`, see [Scenario 7](#scenario-7-gpg-signing-failed-with-no-pinentry) |
| `maven-central-verify` | The release was pushed, but whether it reached Central is unconfirmed — [Scenario 1](#scenario-1-release-pushed-but-maven-central-status-unknown) |
| `changelog`            | Release confirmed on Central, changelog/GitHub-release/milestone step didn't finish — [Scenario 4](#scenario-4-milestone-left-stale-after-a-partial-changelog-run) |
| `pom-update` / `ci-verify` | A downstream library's dependency bump or its CI failed — not a release failure for the library itself; fix the downstream repo (or its CI) and run `--resume`, which re-verifies the new commit. A transient failure, such as the `git push` of the bump commit failing on a network or GitHub error, needs no fix first: `--resume` resets the local clone to `origin/main` (discarding the unpushed commit), redoes the bump, reuses any still-open bump issues already created, and pushes again. If `--resume` then fails with an "uncommitted changes" error, run the cleanup command in that message and resume again. The POM updates of a stage run in parallel, so several libraries can fail in one stage: all failures are printed, `status` shows the first, and `--resume` redoes only what is needed (a library whose bump is already pushed and passed CI is verified again in one poll). A failed CI run is re-run automatically (`ci_rerun_attempts`, one re-run by default), so a `ci-verify` failure means it failed again, or the setting is `0`: if you think the failure is a flaky test or GitHub, re-run the failed jobs yourself with `gh run rerun <run-id> --failed` (the run URL is in the error), wait for them to pass, then `--resume` |

Other situations that are not a failed step: the working copy has
uncommitted changes ([Scenario 8](#scenario-8-the-working-copy-has-uncommitted-changes));
you need to stop a run or are about to replace the binary
([Scenario 9](#scenario-9-stopping-a-run-or-replacing-the-binary-during-one));
a resume fails on a milestone that does not exist yet, on a version before
1.4.0 ([Scenario 10](#scenario-10-a-released-library-was-not-recorded-versions-before-140)).

When Claude Code is working on a release, the project skill
`.claude/skills/kiwi-release` follows this document.

## Scenario 1: release pushed, but Maven Central status unknown

**Symptom:** `release --resume` fails at `maven-central-verify`. Since this
is the auto-skip recovery path — the tool found the release commits and
tag already pushed from a previous run — the error itself now says:

> auto-skip found release tag vX already pushed; check `<artifact URL>` to
> tell which recovery applies: if the artifact is still being published by
> Maven Central, wait and run release --resume again — consider raising
> maven_central_max_wait — but if the earlier run died before
> release:perform uploaded anything, deploy vX manually from its tag and
> then run release --resume to finish the changelog and GitHub release

**Steps:**

1. Open the artifact URL from the error in a browser (or construct it
   yourself: `https://repo1.maven.org/maven2/<group-path>/<artifactId>/<version>/`,
   with dots in the groupId replaced by slashes).
2. **Artifact is listed** — Central is just slow to finish publishing.
   Wait, then run `release --resume` again. If this keeps happening,
   raise `maven_central_max_wait` in the config.
3. **Artifact is not listed** — it was never uploaded. Deploy it manually:
   - `cd <workspace>/<library>` (the persistent clone directory)
   - If `release.properties` is still present there (it's untracked, so
     it survives unless something removed it), the Maven Release Plugin
     can finish the job it started:
     ```sh
     mvn release:perform -Darguments=-DskipTests
     ```
   - If `release.properties` is missing, deploy the already-tagged
     commit directly instead:
     ```sh
     git checkout v<version>
     mvn -B clean deploy -DskipTests
     git checkout main
     ```
4. Run `kiwi-star-deployer release --resume`. Auto-skip will re-verify
   Central (should now pass) and finish the changelog, GitHub release,
   and milestone steps automatically.

A check that answers `could not check (HTTP 429)` in the library's log
means Central throttled the request, not that the artifact is missing. Wait
and check again. The tool identifies itself to Central since 1.3.2, which
stopped the throttling of its checks; before that, Central answered 429 to
Go's default User-Agent and the wait logged `not yet available` for an
artifact that was there.

## Scenario 2: origin/main left on a non-SNAPSHOT version

**Symptom:** `plan` or `release` fails immediately, before doing anything,
with an error that a library's POM version is not a SNAPSHOT. Because
`plan` always builds the whole release graph up front, this blocks every
library, not just the affected one.

**Why:** `release:prepare` commits and tags the release version, then
commits the next development SNAPSHOT version, then pushes both. If the
process dies after only the first commit is pushed, `origin/main`'s HEAD
is the release commit itself — a non-SNAPSHOT version with no follow-up
commit.

**Steps:**

1. Check whether the tag was also pushed: `git ls-remote --tags origin
   | grep v<version>` in the library's repo. If it exists, the release
   itself may or may not have reached Central — see Scenario 1 once this
   step is resolved.
2. Complete what `release:prepare` would have done: push a commit to
   `origin/main` that bumps the POM's `<version>` to the next development
   SNAPSHOT (a patch bump — `X.Y.(Z+1)-SNAPSHOT` — unless this cycle was
   an intentional minor/major bump, in which case use the version you
   intended).
3. Follow Scenario 1's steps to confirm the release itself was deployed.
4. Run `release --resume`.

## Scenario 3: `--skip` vs. plain `--resume`

For a library that failed at `maven-central-verify` or `changelog`,
prefer plain `--resume` over `--resume --skip <lib>`. Auto-skip runs the
full recovery (Central re-check, GitHub release, changelog, milestones);
`--skip` only records the library as done — it verifies the version
against Maven Central first, so it can no longer silently accept a
library that was never released, but it still skips the changelog and
GitHub-release recovery that plain `--resume` would have done. See the
[`--skip` documentation](README.md#release) for the mechanics.

## Scenario 4: milestone left stale after a partial changelog run

**Symptom:** on a later run, `check-versions` (or the release gate)
reports a mismatch for a library that was actually already released: the
POM is at the released version, but no open milestone matches it.

**Why:** the changelog step closes the current milestone, creates the
next one, and generates the GitHub release in one invocation. If it dies
partway, the GitHub release may already exist — so the auto-skip recovery
path sees it and reports success — while the milestones are left stale.

**Steps:**

1. On GitHub, find the milestone matching the version that was just
   released (for example `2.5.1`) and close it if it's still open.
2. Create the next milestone if it doesn't already exist, titled with the
   next patch version only (for example `2.5.2` — no `v` prefix, no other
   text; this must match exactly what `check-versions` compares against).
3. Run `check-versions` to confirm it now passes for that library.

## Scenario 5: redoing a release

**Immutable releases:** if the repository has GitHub immutable releases
enabled (kiwi-star-deployer does, and so may the libraries), the steps
below do not work: once a GitHub release is deleted, its tag name can never
be used for a release again ("tag_name was used by an immutable release"),
and the tag cannot simply be recreated. Roll forward with the next version
instead. This is how 1.3.1 ended up as a tag with no release, and 1.3.2 was
released in its place. The steps below apply only to a repository without
immutable releases.

Prefer rolling forward. Maven Central is immutable, so once a version is
actually deployed, releasing "again" at the same version isn't possible —
the next normal release cycle picks up any additional fix commits.

A forced same-version redo only makes sense when the version was never
actually deployed (tagged, maybe even changelog'd, but the Central upload
itself failed or never ran):

1. Delete the GitHub release, if one exists:
   `gh release delete v<version> --repo <org/repo>`
2. Reopen the milestone that was closed for this version.
3. Delete the remote tag: `git push origin :refs/tags/v<version>`
4. Delete the local workspace clone rather than trying to reset it — a
   plain `git fetch` does not remove local tags after the matching remote
   tag is gone, so a stale local tag would keep confusing the tool:
   ```sh
   rm -rf <workspace>/<library>
   ```
   It is re-cloned automatically on the next run.
5. Run `release` (or `release --resume`, if other libraries in the same
   run already completed).

## Scenario 6: state.json is wrong

See [Resetting to a clean slate](README.md#resetting-to-a-clean-slate)
for the general reset procedure. Beyond that: `state.json` is a small,
plain JSON file, and it's safe to hand-edit if only one entry is wrong —
no need to reset everything:

```json
{
  "run_id": "2026-08-11T09:00:00Z",
  "completed": [
    { "library": "kiwi-parent", "version": "3.0.0", "completed_at": "2026-08-11T09:05:00Z" }
  ],
  "failed": null
}
```

Remove a library's entry from `completed` if the tool believes it's done
but it actually needs to be released again. Add an entry (version and an
RFC 3339 `completed_at` timestamp) if a library was released entirely
outside the tool and should be treated as already done on the next
`--resume`.

## Scenario 7: gpg signing failed with `No pinentry`

**Symptom:** a library fails at `maven-release` and its log shows
`gpg: signing failed: No pinentry` during `release:prepare`, while the
other libraries in the stage signed fine.

**Why:** the release runs Maven with `-B`, which forbids gpg-agent from
asking for a passphrase, and when many libraries start signing at the same
moment gpg-agent can fail the lookup even though the key is cached. In a
reproduction (see the
[comment on #149](https://github.com/kiwiproject/kiwi-star-deployer/issues/149#issuecomment-7494039917))
four or fewer concurrent signers never failed and eight at once failed
every round. The cause inside gpg-agent is not known. It is transient and
happens in the verify build, before anything is tagged or pushed.

The tool retries such a library once by itself: if the release tag does
not exist yet, it resets the workspace, warms the agent again and runs
Maven again. You only need this scenario if the retry failed too. The
error then says so.

**Steps:**

1. Check that nothing was published: the error says if the tag exists. If
   it does, check what was published before doing anything else and use
   Scenario 1 or 2 instead.
2. Discard the leftover edits in the library's workspace (the directory is
   named in the error):

   ```sh
   git -C <workspace>/<library> reset --hard
   git -C <workspace>/<library> clean -fd
   ```

3. Run `release --resume`. The library is released normally.

## Scenario 8: the working copy has uncommitted changes

**Symptom:** `release --resume` (or a retry) stops at once with
`<library>: working copy <dir> has uncommitted changes`.

**Why:** a step that edits the workspace died before it finished, most
often `release:prepare` (it rewrites POMs, so a failure leaves them
edited, plus `release.properties` and backup files) or a POM update that
failed before its commit. The tool refuses to build on a dirty clone, and
the message names the cleanup command.

**Steps:**

1. Look before discarding: `git -C <workspace>/<library> status` and
   `git -C <workspace>/<library> log origin/main..HEAD`. If there is a
   local commit that was never pushed (a bump commit whose push failed),
   it is safe to drop too, because `--resume` redoes the bump.
2. Check that nothing was released from this clone: `git ls-remote --tags
   origin v<version>`. If the tag exists, use Scenario 1 or 2 instead of
   cleaning up.
3. Discard the leftovers:

   ```sh
   git -C <workspace>/<library> reset --hard
   git -C <workspace>/<library> clean -fd
   ```

4. Run `release --resume`.

## Scenario 9: stopping a run, or replacing the binary during one

The `release` command has no signal handler: Ctrl-C ends it at once, in
the middle of whatever it was running, with no cleanup and no state
written for the step it was in. So stopping is never graceful, and where
you stop decides what you have to clean up:

| Stopped while                          | What it leaves                                                              |
| -------------------------------------- | --------------------------------------------------------------------------- |
| waiting for Central or for CI          | nothing to clean up; `--resume` picks it up (for Central, the library may be released but not recorded, which `--resume` handles on 1.4.0 and later, see Scenario 10) |
| `mvn release:prepare` or `perform`     | a dirty workspace (Scenario 8), maybe a pushed release commit or tag (Scenarios 1 and 2) |
| a POM update, before its push          | a dirty workspace or an unpushed local commit (Scenario 8)                  |

The safest moment to stop is while every library is waiting for Central or
for CI, never while Maven is running.

Never replace the installed binary while a run is in flight. `make install`
and `scripts/release.sh` both overwrite `kiwi-star-deployer` in the Go bin
directory; a running process keeps the old file open, but anything you start
meanwhile (`status`, `logs show -f`, a `--resume`) is the new version, which
may read the state file differently. Install between runs only.

## Scenario 10: a released library was not recorded (versions before 1.4.0)

**Symptom:** after a run was stopped, or failed, while libraries were
waiting for Central, `release --resume` fails before releasing anything,
at the first stage that holds a library with dependencies, with:

> POM update for <library>: checking dependency bump issues: milestone
> "X.Y.Z" does not exist as an open milestone on <repo>; create it before
> releasing

**Why:** the library was fully released (tag pushed, artifact on Central,
origin/main at the next SNAPSHOT), but the run ended before it was recorded
as completed, so its changelog step, which closes the released milestone and
creates the next one, never ran. A resume bumps POMs before it detects that
such a library is already released, and looks for a milestone that does not
exist yet. Fixed in 1.4.0 ([#147](https://github.com/kiwiproject/kiwi-star-deployer/issues/147));
this scenario is only for earlier versions.

**Steps:**

1. Confirm each library really was released (Scenario 1, step 1, for each).
2. Resume only the affected stage, so its POM updates are skipped:
   `release --resume --only <the libraries of that stage>`. Auto-skip detects
   the release and finishes the changelog and milestones.
3. Then run a plain `release --resume` for the stages after it.

