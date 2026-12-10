package release

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/kiwiproject/kiwi-star-deployer/internal/config"
	"github.com/kiwiproject/kiwi-star-deployer/internal/plan"
	"github.com/kiwiproject/kiwi-star-deployer/internal/pom"
	"github.com/kiwiproject/kiwi-star-deployer/internal/runner"
	"github.com/kiwiproject/kiwi-star-deployer/internal/state"
	"github.com/kiwiproject/kiwi-star-deployer/internal/timestamp"
	"github.com/kiwiproject/kiwi-star-deployer/internal/version"
	"github.com/kiwiproject/kiwi-star-deployer/internal/workspace"
)

// CentralChecker verifies that a released artifact is available in Maven Central.
type CentralChecker interface {
	Wait(w io.Writer, groupID, artifactID, version string, maxWait, interval time.Duration) error
	// Available performs a single existence check without polling. found
	// reports presence (true) or definite absence (false); a non-nil error
	// means presence could not be determined.
	Available(groupID, artifactID, version string) (found bool, err error)
}

// CIChecker verifies that GitHub Actions CI passes after a downstream POM update push.
type CIChecker interface {
	Wait(w io.Writer, repo, commitSHA string, maxWait, interval time.Duration) error
}

// IssueCreator creates GitHub issues to track dependency-version bumps, so
// they become visible to kiwiproject-changelog (which only reads issues/PRs
// tied to a milestone, never commit content).
type IssueCreator interface {
	// ListOpenByMilestone returns title -> issue number for every open issue
	// in milestone on repo. An error is returned if milestone does not exist.
	ListOpenByMilestone(repo, milestone string) (map[string]int, error)
	// Create creates one issue on repo and returns its number.
	Create(repo, title, body, label, milestone string) (int, error)
}

// Options configures the release executor.
type Options struct {
	GroupID         string
	MaxWait         time.Duration
	PollInterval    time.Duration
	Checker         CentralChecker
	ChangelogScript string
	StateWriter     *state.Writer
	// Completed maps library name → already-released version for --resume runs.
	// These libraries are skipped and recorded as completed without re-releasing.
	Completed map[string]string
	// Skip lists additional library names to treat as already released.
	// Versions are resolved from the latest git tag in the workspace.
	Skip []string
	// CIChecker verifies GitHub Actions CI passes after each downstream POM update push.
	// If nil, CI verification is skipped.
	CIChecker      CIChecker
	CIMaxWait      time.Duration
	CIPollInterval time.Duration
	// WarmSigning is called before each library's release to make gpg-agent
	// cache the signing passphrase. The release runs mvn -B, which makes
	// maven-gpg-plugin forbid pinentry, so signing only works from a warm
	// cache. A failure fails that library before anything is tagged or pushed.
	// If nil, warming is skipped.
	WarmSigning func() error
	// IssueCreator creates a GitHub issue for each dependency bumped in a
	// downstream POM update, referenced by the commit that performs the bump
	// so kiwiproject-changelog picks it up. If nil, issue creation is skipped
	// and the POM-update commit message is unchanged from today.
	IssueCreator IssueCreator
	// DependencyBumpIssueLabel is the label applied to issues IssueCreator
	// creates. Ignored if IssueCreator is nil.
	DependencyBumpIssueLabel string
	// LogDir pins the log directory for this run. When set (resume case), Execute
	// reuses it so all logs for a logical run stay in one directory. When empty,
	// Execute creates a new timestamped directory under logBaseDir.
	LogDir string
	// MavenTimeout is the per-library timeout for the mvn release:prepare release:perform
	// command. Zero means no timeout (not recommended for production use).
	MavenTimeout time.Duration
	// ChangelogAttempts is how many times the changelog script is run before
	// giving up, retrying only while the library's GitHub release does not
	// exist yet (see runChangelog). Zero means defaultChangelogAttempts (3).
	ChangelogAttempts int
	// ChangelogBackoff is the delay before the first changelog retry, doubling
	// on each subsequent one. Zero or less means defaultChangelogBackoff (10s).
	ChangelogBackoff time.Duration
	// ChangelogSummaries maps library name to inline summary text (--summary flag).
	ChangelogSummaries map[string]string
	// ChangelogSummaryFiles maps library name to summary file path (--summary-file flag).
	ChangelogSummaryFiles map[string]string
	// SkipUnchanged automatically skips libraries whose last two commits are
	// both maven-release-plugin commits, indicating nothing has changed since
	// the most recent release. A skipped library still has its Maven Central
	// availability verified, and if the GitHub release for its tag is missing
	// (a previous run died before the changelog step), the changelog step is
	// run for the already-released version before the skip is recorded.
	SkipUnchanged bool
	// Now returns the current time, which Execute uses to time the stages,
	// the libraries and the run. It is called from several goroutines at
	// once, so it must be safe for concurrent use. If nil, time.Now is used.
	Now func() time.Time
}

func (o Options) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

// took formats a duration for the console, to the nearest second.
func took(d time.Duration) string {
	return d.Round(time.Second).String()
}

// libraryTiming is a released library's row in the summary at the end of a run.
type libraryTiming struct {
	name, version string
	elapsed       time.Duration
}

type libraryResult struct {
	name        string
	version     string
	logFile     string
	output      string // captured stdout+stderr, printed to console on failure
	failedStep  string
	err         error
	autoSkipped bool // true if skipped because no changes since last release
	elapsed     time.Duration
}

// Execute runs all release stages in order. Libraries within a stage are
// released in parallel. If any library in a stage fails, execution halts
// before the next stage begins.
func Execute(w io.Writer, stages [][]plan.Entry, ws *workspace.Workspace, r runner.Runner, logBaseDir string, opts Options) error {
	logDir := opts.LogDir
	if logDir == "" {
		var err error
		logDir, err = createLogDir(logBaseDir)
		if err != nil {
			return fmt.Errorf("creating log directory: %w", err)
		}
	} else if err := os.MkdirAll(logDir, 0o755); err != nil {
		return fmt.Errorf("creating log directory: %w", err)
	}
	if err := opts.StateWriter.SetLogDir(logDir); err != nil {
		return fmt.Errorf("recording log directory in state: %w", err)
	}
	defer func() { _ = opts.StateWriter.Archive(logDir) }()
	sessionLog, err := openSessionLog(logDir, opts.LogDir != "")
	if err != nil {
		return fmt.Errorf("creating session log: %w", err)
	}
	defer func() { _ = sessionLog.Close() }()
	w = timestamp.New(io.MultiWriter(w, sessionLog))
	// Log lines show only the time of day, so the date goes on the line that
	// opens each stretch of the log: the start of a run, or a resume.
	runStart := opts.now()
	startedAt := runStart.Format("2006-01-02 15:04:05 MST")
	if opts.LogDir != "" {
		fmt.Fprintf(w, "\n--- resumed at %s ---\n\n", startedAt)
	} else {
		fmt.Fprintf(w, "Started: %s\n", startedAt)
	}
	fmt.Fprintf(w, "Logs: %s\n\n", logDir)
	// This covers this run only; a resumed run does not add the time of the
	// run it resumes.
	defer func() { fmt.Fprintf(w, "\nElapsed: %s\n", took(opts.now().Sub(runStart))) }()

	skipVersions, err := buildSkipVersions(w, opts, stages, ws, r)
	if err != nil {
		return err
	}

	var totalReleased int
	var timings []libraryTiming
	// released accumulates every library's actual released (or skipped)
	// version across all completed stages so far. A downstream library's POM
	// update is deferred until immediately before its own stage, at which
	// point it picks up every applicable dependency version accumulated
	// since the start of the run — not just the immediately preceding stage
	// — in a single commit and CI verification, rather than one cycle per
	// earlier stage that happened to release one of its dependencies.
	released := make(map[string]plan.Entry)
	for i, stage := range stages {
		stageStart := opts.now()

		// The header comes first so that the POM updates and CI waits below
		// it, which "Stage N took" includes, read as part of this stage.
		names := make([]string, len(stage))
		for j, e := range stage {
			names[j] = e.Name
		}
		fmt.Fprintf(w, "Stage %d of %d: %s\n", i+1, len(stages), strings.Join(names, ", "))

		if i > 0 {
			if err := updateDownstreamPOMs(w, released, skipVersions, stage, ws, r, logDir, opts); err != nil {
				fmt.Fprintf(w, "  Stage %d took %s\n", i+1, took(opts.now().Sub(stageStart)))
				return err
			}
		}

		var toSkip, toRelease []plan.Entry
		for _, e := range stage {
			if v, ok := skipVersions[e.Name]; ok {
				e.VersionPlan.ReleaseVersion = v
				toSkip = append(toSkip, e)
			} else {
				toRelease = append(toRelease, e)
			}
		}

		for _, e := range toSkip {
			fmt.Fprintf(w, "  skip    %s  (version: %s)\n", e.Name, e.VersionPlan.ReleaseVersion)
			_ = opts.StateWriter.RecordCompleted(e.Name, e.VersionPlan.ReleaseVersion)
			released[e.Name] = e
		}

		var failed bool
		if len(toRelease) > 0 {
			results := releaseStage(toRelease, ws, r, logDir, opts)
			for idx, res := range results {
				if res.err != nil {
					fmt.Fprintf(w, "  FAILED  %s\n", res.name)
					fmt.Fprintf(w, "  error:  %v\n", res.err)
					fmt.Fprintf(w, "  log:    %s\n", res.logFile)
					fmt.Fprintf(w, "%s\n", res.output)
					_ = opts.StateWriter.RecordFailed(res.name, res.failedStep, res.err.Error())
					failed = true
					continue
				}
				if res.autoSkipped {
					fmt.Fprintf(w, "  skip    %s  (no changes since %s)\n", res.name, res.version)
				} else {
					fmt.Fprintf(w, "  done    %s  (%s, log: %s)\n", res.name, took(res.elapsed), res.logFile)
					totalReleased++
					timings = append(timings, libraryTiming{res.name, res.version, res.elapsed})
				}
				// Auto-skipped entries use the detected released version, not
				// the planned one.
				e := toRelease[idx]
				if res.autoSkipped && res.version != "" {
					e.VersionPlan.ReleaseVersion = res.version
				}
				released[e.Name] = e
			}
		}

		fmt.Fprintf(w, "  Stage %d took %s\n", i+1, took(opts.now().Sub(stageStart)))

		if failed {
			return fmt.Errorf("stage %d failed; halting", i+1)
		}
	}

	fmt.Fprintf(w, "\nReleased %d %s.\n", totalReleased, pluralize("library", "libraries", totalReleased))
	printTimings(w, timings)
	return nil
}

// printTimings writes how long each released library took, longest first so
// the slow ones stand out.
func printTimings(w io.Writer, timings []libraryTiming) {
	if len(timings) == 0 {
		return
	}
	sort.SliceStable(timings, func(i, j int) bool { return timings[i].elapsed > timings[j].elapsed })
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, t := range timings {
		fmt.Fprintf(tw, "  %s\t%s\t%s\n", t.name, t.version, took(t.elapsed))
	}
	_ = tw.Flush()
}

// buildSkipVersions merges opts.Completed and opts.Skip into a single map of
// library name → released version. For Skip entries not already in Completed,
// the version is read from the latest tag reachable from origin/main. The
// remote-tracking ref is used rather than the workspace HEAD because Prepare
// never runs for a skipped library, so its HEAD can predate a manual release;
// origin/main is current because plan.Build fetches every library first.
// Each resolved version is then verified to exist on Maven Central: --skip
// asserts "this library's release already succeeded", and treating a
// never-released library as completed would silently feed its old version to
// every downstream POM. Completed entries are not re-verified — their runs
// already did. Skip entries not present in stages (excluded by --only) are
// ignored entirely: their versions are never consulted, so resolving and
// verifying them could only add spurious failures.
func buildSkipVersions(w io.Writer, opts Options, stages [][]plan.Entry, ws *workspace.Workspace, r runner.Runner) (map[string]string, error) {
	if len(opts.Completed) == 0 && len(opts.Skip) == 0 {
		return nil, nil
	}
	staged := make(map[string]bool)
	for _, stage := range stages {
		for _, e := range stage {
			staged[e.Name] = true
		}
	}
	skip := make(map[string]string, len(opts.Completed)+len(opts.Skip))
	for name, ver := range opts.Completed {
		skip[name] = ver
	}
	for _, name := range opts.Skip {
		if _, already := skip[name]; already || !staged[name] {
			continue
		}
		v, err := latestReachableTag(r, ws.RepoDir(name), "origin/main")
		if err != nil {
			return nil, fmt.Errorf("resolving version for --skip %q: %w", name, err)
		}
		if "v"+v == syntheticBaselineTag {
			return nil, fmt.Errorf("--skip %q: latest tag is the synthetic changelog baseline %s; the library has never been released", name, syntheticBaselineTag)
		}
		fmt.Fprintf(w, "Verifying --skip %s %s on Maven Central...\n", name, v)
		found, err := opts.Checker.Available(opts.GroupID, name, v)
		if err != nil {
			return nil, fmt.Errorf("--skip %q: could not verify version %s on Maven Central: %w (this may be transient; retry, or check %s manually)", name, v, err, name)
		}
		if !found {
			return nil, fmt.Errorf("--skip %q: version %s is not on Maven Central; --skip is only for libraries whose release already succeeded — to recover a failed release, use plain --resume instead", name, v)
		}
		skip[name] = v
	}
	return skip, nil
}

// updateDownstreamPOMs bumps every entry in stage to the released versions of
// its dependencies already present in released, in one commit and one CI
// verification per entry. Called once per stage, immediately before it is
// released, using every library version accumulated from all prior stages —
// not just the immediately preceding one — so each entry's dependency bumps
// land in a single batch at the last possible moment rather than one cycle
// per earlier stage that happened to release one of its dependencies.
//
// Entries in skipVersions (completed earlier in the run, or declared released
// with --skip) are left alone: their release is finalized, so a new commit on
// main would correspond to nothing that was released, and their milestone is
// already closed, which would fail the dependency-bump issue lookup.
//
// The entries are independent and each touches only its own repository, so
// they are updated concurrently, and the call returns when all of them have
// finished: an update that fails does not stop the others, whose bumps are
// pushed either way, so a --resume starts from settled workspaces and CI
// results. Every failure is printed, the first in stage order is recorded in
// the state file (which holds one), and the returned error mentions the rest.
func updateDownstreamPOMs(w io.Writer, released map[string]plan.Entry, skipVersions map[string]string, stage []plan.Entry, ws *workspace.Workspace, r runner.Runner, logDir string, opts Options) error {
	failures := make([]*pomUpdateFailure, len(stage))
	var wg sync.WaitGroup
	for i, entry := range stage {
		if _, alreadyReleased := skipVersions[entry.Name]; alreadyReleased {
			continue
		}
		var deps []plan.Entry
		for _, depName := range entry.DependsOn {
			if re, ok := released[depName]; ok {
				deps = append(deps, re)
			}
		}
		if len(deps) == 0 {
			continue
		}

		wg.Add(1)
		go func(idx int, e plan.Entry, deps []plan.Entry) {
			defer wg.Done()
			failures[idx] = updateOne(w, e, deps, ws, r, logDir, opts)
		}(i, entry, deps)
	}
	wg.Wait()
	return pomUpdateError(failures, opts.StateWriter)
}

// pomUpdateError turns the outcomes of a stage's updates (nil for those that
// succeeded, in stage order) into the error that halts the run, or nil if none
// failed. The first failure is the one recorded in the state file and named in
// the error, whichever finished first, so the result does not depend on timing;
// the others are counted and named after it.
func pomUpdateError(failures []*pomUpdateFailure, sw *state.Writer) error {
	var failed []*pomUpdateFailure
	for _, f := range failures {
		if f != nil {
			failed = append(failed, f)
		}
	}
	if len(failed) == 0 {
		return nil
	}
	first := failed[0]
	_ = sw.RecordFailed(first.name, first.step, first.err.Error())
	err := fmt.Errorf("%s: %w", first.what, first.err)
	if len(failed) == 1 {
		return err
	}
	others := make([]string, len(failed)-1)
	for i, f := range failed[1:] {
		others[i] = f.name
	}
	return fmt.Errorf("%w (and %d more failed: %s)", err, len(others), strings.Join(others, ", "))
}

// pomUpdateFailure is why one library's POM update or CI verification failed.
// what is the start of the error message, such as "POM update for kiwi".
type pomUpdateFailure struct {
	name string
	step string
	what string
	err  error
}

// updateOne bumps one library to the released versions of deps, pushes the
// commit and waits for CI, printing its progress to w. Each message is written
// with one call, so that lines of libraries running at the same time never
// split.
func updateOne(w io.Writer, entry plan.Entry, deps []plan.Entry, ws *workspace.Workspace, r runner.Runner, logDir string, opts Options) *pomUpdateFailure {
	logFile := filepath.Join(logDir, entry.Name+"-pom-update.log")
	depSummary := make([]string, len(deps))
	for i, d := range deps {
		depSummary[i] = d.Name + " " + d.VersionPlan.ReleaseVersion
	}
	fmt.Fprintf(w, "  POM update %s: %s\n", entry.Name, strings.Join(depSummary, ", "))

	if err := updatePOM(entry, deps, ws, r, logFile, opts); err != nil {
		fmt.Fprintf(w, "  FAILED POM update %s\n  log:   %s\n", entry.Name, logFile)
		return &pomUpdateFailure{entry.Name, state.StepPOMUpdate, "POM update for " + entry.Name, err}
	}
	fmt.Fprintf(w, "  done   POM update %s  (log: %s)\n", entry.Name, logFile)

	if opts.CIChecker == nil {
		return nil
	}
	shaResult, err := r.Run(runner.Options{
		Command:    "git",
		Args:       []string{"rev-parse", "HEAD"},
		WorkingDir: ws.RepoDir(entry.Name),
	})
	if err != nil {
		fmt.Fprintf(w, "  FAILED  CI verify %s\n  error:  git rev-parse HEAD: %v\n", entry.Name, err)
		return &pomUpdateFailure{entry.Name, state.StepCIVerify, "git rev-parse HEAD after POM update for " + entry.Name, err}
	}
	commitSHA := strings.TrimSpace(shaResult.Stdout)
	fmt.Fprintf(w, "  CI verify %s...\n", entry.Name)
	if err := opts.CIChecker.Wait(w, entry.Repo, commitSHA, opts.CIMaxWait, opts.CIPollInterval); err != nil {
		fmt.Fprintf(w, "  FAILED  CI verify %s\n  error:  %v\n", entry.Name, err)
		return &pomUpdateFailure{entry.Name, state.StepCIVerify, "CI verification for " + entry.Name, err}
	}
	fmt.Fprintf(w, "  CI passed %s\n", entry.Name)
	return nil
}

func updatePOM(entry plan.Entry, deps []plan.Entry, ws *workspace.Workspace, r runner.Runner, logFile string, opts Options) error {
	f, err := os.OpenFile(logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("opening log file: %w", err)
	}
	defer func() { _ = f.Close() }()

	var buf bytes.Buffer
	out := io.MultiWriter(f, &buf)

	if err := ws.Prepare(entry.Name); err != nil {
		return fmt.Errorf("preparing workspace: %w", err)
	}

	repoDir := ws.RepoDir(entry.Name)

	var previousVersions map[string]string
	if opts.IssueCreator != nil {
		previousVersions = readPreviousVersions(out, repoDir, deps)
	}

	for _, dep := range deps {
		if _, err := r.Run(runner.Options{
			Command:    "mvn",
			Args:       mavenVersionArgs(dep),
			WorkingDir: repoDir,
			Stdout:     out,
			Stderr:     out,
		}); err != nil {
			return fmt.Errorf("mvn versions for %s: %w", dep.Name, err)
		}
	}

	statusResult, err := r.Run(runner.Options{
		Command:    "git",
		Args:       []string{"status", "--porcelain"},
		WorkingDir: repoDir,
	})
	if err != nil {
		return fmt.Errorf("git status: %w", err)
	}
	if strings.TrimSpace(statusResult.Stdout) == "" {
		// POM already up to date; nothing to commit. This is also the case for
		// a library released earlier in this run but not yet recorded as
		// completed: it was released with these dependency versions, and its
		// next milestone does not exist until the changelog step creates it,
		// so it must not be looked up here.
		return nil
	}

	// The milestone is only needed to create bump issues for a commit that is
	// about to be made, so it is resolved only now. An unknown milestone is
	// by far the most likely failure of this step (see
	// createDependencyBumpIssues), so when it happens mvn's edits to the
	// tracked POMs are discarded, which puts the workspace back as it was on
	// entry (workspace.Prepare guarantees it was clean then, and
	// -DgenerateBackupPoms=false keeps mvn from leaving other files behind).
	// A bare retry (or --resume) then needs no manual workspace cleanup. Any
	// later failure (including gh issue create, despite its own retries) does
	// leave the working copy dirty, same as a git add, commit, or push
	// failure always has — recoverable per the "working copy has uncommitted
	// changes" guidance workspace.Prepare already gives.
	var existingIssues map[string]int
	if opts.IssueCreator != nil {
		existingIssues, err = opts.IssueCreator.ListOpenByMilestone(entry.Repo, entry.VersionPlan.ReleaseVersion)
		if err != nil {
			if restoreErr := restoreWorkingCopy(out, r, repoDir); restoreErr != nil {
				return fmt.Errorf("checking dependency bump issues: %w (and the working copy could not be restored: %v)", err, restoreErr)
			}
			return fmt.Errorf("checking dependency bump issues: %w", err)
		}
	}

	if _, err := r.Run(runner.Options{
		Command:    "git",
		Args:       []string{"add", "pom.xml"},
		WorkingDir: repoDir,
		Stdout:     out,
		Stderr:     out,
	}); err != nil {
		return fmt.Errorf("git add: %w", err)
	}

	var issueNumbers map[string]int
	if opts.IssueCreator != nil {
		issueNumbers, err = createDependencyBumpIssues(out, entry, deps, existingIssues, previousVersions, opts)
		if err != nil {
			return fmt.Errorf("creating dependency bump issues: %w", err)
		}
	}

	if _, err := r.Run(runner.Options{
		Command:    "git",
		Args:       []string{"commit", "-m", buildPOMUpdateCommitMessage(deps, issueNumbers)},
		WorkingDir: repoDir,
		Stdout:     out,
		Stderr:     out,
	}); err != nil {
		return fmt.Errorf("git commit: %w", err)
	}

	if _, err := r.Run(runner.Options{
		Command:    "git",
		Args:       []string{"push"},
		WorkingDir: repoDir,
		Stdout:     out,
		Stderr:     out,
	}); err != nil {
		return fmt.Errorf("git push: %w", err)
	}

	return nil
}

// mavenVersionArgs returns the mvn arguments for updating one dependency version
// in a downstream POM.
//
// parent-pom deps are declared as a literal version in <parent>, so
// versions:update-parent handles them. -N (non-recursive) limits it to the root
// POM: in a multi-module build the submodules' <parent> points at the root
// POM, not at the parent-pom dep, and a reactor-wide update (as
// versions:use-dep-version -DprocessParent=true does) rewrites those to the
// dep's version, which breaks the build. -DskipResolution=true sets exactly
// the given version without a repository lookup, as -DforceVersion=true did for
// the old goal: without it parentVersion is only the bottom of a range, and
// repository metadata can lag behind actual artifact publication right after a
// release; the artifact has already been verified directly against Maven
// Central before any downstream POM update runs.
// All other dep types (bom, library-bom, regular libraries) are declared via a
// property named exactly <artifactId>.version (e.g., kiwi-bom.version,
// kiwi.version), so versions:set-property is required. If a dep deviates from
// this convention and uses a literal version element, set-property will
// silently do nothing and the git status check in updatePOM will skip the
// commit, surfacing the mismatch without corrupting the POM.
func mavenVersionArgs(dep plan.Entry) []string {
	if dep.Type == config.TypeParentPOM {
		return []string{
			"-B",
			"-N",
			"versions:update-parent",
			"-DparentVersion=" + dep.VersionPlan.ReleaseVersion,
			"-DskipResolution=true",
			"-DgenerateBackupPoms=false",
		}
	}
	return []string{
		"-B",
		"versions:set-property",
		"-Dproperty=" + dep.Name + ".version",
		"-DnewVersion=" + dep.VersionPlan.ReleaseVersion,
		"-DgenerateBackupPoms=false",
	}
}

// restoreWorkingCopy discards the uncommitted edits mvn made to repoDir, so a
// POM update that fails before its commit leaves the workspace as clean as it
// found it. A failure to do so is returned for the caller to report next to
// the error that made the restore necessary, since it leaves the workspace
// dirty and the next --resume would then stop on it.
func restoreWorkingCopy(w io.Writer, r runner.Runner, repoDir string) error {
	if _, err := r.Run(runner.Options{
		Command:    "git",
		Args:       []string{"restore", "."},
		WorkingDir: repoDir,
		Stdout:     w,
		Stderr:     w,
	}); err != nil {
		return fmt.Errorf("run git restore . in %s: %w", repoDir, err)
	}
	return nil
}

// createDependencyBumpIssues creates one GitHub issue per dep on entry's own
// repo, tagged with entry's own upcoming milestone (its computed
// ReleaseVersion, matching what kiwiproject-changelog will search for when
// entry itself is next released) and opts.DependencyBumpIssueLabel. existing
// is the title -> issue number map updatePOM already fetched via
// ListOpenByMilestone before touching the working copy; an issue already open
// with a matching title — left over from an earlier attempt that created it
// but failed before committing — is reused instead of duplicated.
func createDependencyBumpIssues(w io.Writer, entry plan.Entry, deps []plan.Entry, existing map[string]int, previousVersions map[string]string, opts Options) (map[string]int, error) {
	milestone := entry.VersionPlan.ReleaseVersion
	issueNumbers := make(map[string]int, len(deps))
	for _, dep := range deps {
		title := dependencyBumpTitle(opts.GroupID, dep, previousVersions[dep.Name])
		if n, ok := existing[title]; ok {
			fmt.Fprintf(w, "  issue already exists for %q (#%d); reusing\n", title, n)
			issueNumbers[dep.Name] = n
			continue
		}
		body := fmt.Sprintf("Dependency version bump performed automatically by kiwi-star-deployer as part of releasing %s.", entry.Name)
		n, err := opts.IssueCreator.Create(entry.Repo, title, body, opts.DependencyBumpIssueLabel, milestone)
		if err != nil {
			return nil, fmt.Errorf("creating issue %q on %s: %w", title, entry.Repo, err)
		}
		fmt.Fprintf(w, "  created issue %q (#%d)\n", title, n)
		issueNumbers[dep.Name] = n
	}
	return issueNumbers, nil
}

// dependencyBumpTitle builds the title of a dependency-bump issue in the form
// Dependabot uses for a Maven bump, so the issue sits naturally beside
// Dependabot's own entries in the changelog:
//
//	chore(deps): bump org.kiwiproject:kiwi-parent from 3.0.42 to 3.0.43
//
// previous is the version the downstream POM declared before the bump; when it
// is unknown, or is already the new version, the "from" part is left out.
func dependencyBumpTitle(groupID string, dep plan.Entry, previous string) string {
	artifact := groupID + ":" + dep.Name
	if previous == "" || previous == dep.VersionPlan.ReleaseVersion {
		return fmt.Sprintf("chore(deps): bump %s to %s", artifact, dep.VersionPlan.ReleaseVersion)
	}
	return fmt.Sprintf("chore(deps): bump %s from %s to %s", artifact, previous, dep.VersionPlan.ReleaseVersion)
}

// readPreviousVersions returns, per dependency name, the version the
// downstream repo's root pom.xml declares before the bump: the <parent>
// version for a parent-pom dependency, the <name>.version property for all
// others. It reads the working copy from disk, which updatePOM has just reset
// to origin/main. A POM or dependency it cannot read is noted in w and left
// out of the result, since that only costs the issue title its "from" part and
// must not fail the release.
func readPreviousVersions(w io.Writer, repoDir string, deps []plan.Entry) map[string]string {
	previous := make(map[string]string, len(deps))
	data, err := os.ReadFile(filepath.Join(repoDir, "pom.xml"))
	if err != nil {
		fmt.Fprintf(w, "  could not read pom.xml to find previous dependency versions for the issue titles: %v\n", err)
		return previous
	}
	props, propsErr := pom.ParseProperties(bytes.NewReader(data))
	parentVersion, parentErr := pom.ParseParentVersion(bytes.NewReader(data))
	for _, dep := range deps {
		var v string
		var parseErr error
		if dep.Type == config.TypeParentPOM {
			v, parseErr = parentVersion, parentErr
		} else {
			v, parseErr = props[dep.Name+".version"], propsErr
		}
		v = strings.TrimSpace(v)
		if parseErr != nil || v == "" || strings.HasPrefix(v, "${") {
			reason := "not declared as a literal version"
			if parseErr != nil {
				reason = parseErr.Error()
			}
			fmt.Fprintf(w, "  previous version of %s not found in pom.xml (%s); its issue title will not say what it was bumped from\n", dep.Name, reason)
			continue
		}
		previous[dep.Name] = v
	}
	return previous
}

func buildPOMUpdateCommitMessage(deps []plan.Entry, issueNumbers map[string]int) string {
	var sb strings.Builder
	sb.WriteString("chore: update dependency versions\n\n")
	for _, dep := range deps {
		fmt.Fprintf(&sb, "- %s %s\n", dep.Name, dep.VersionPlan.ReleaseVersion)
	}
	if len(issueNumbers) > 0 {
		sb.WriteString("\n")
		for _, dep := range deps {
			if n, ok := issueNumbers[dep.Name]; ok {
				fmt.Fprintf(&sb, "Closes #%d\n", n)
			}
		}
	}
	return sb.String()
}

// releaseStage releases all libraries in a stage concurrently and waits for
// all to finish before returning. Results are returned in the same order as
// the input entries.
func releaseStage(entries []plan.Entry, ws *workspace.Workspace, r runner.Runner, logDir string, opts Options) []libraryResult {
	results := make([]libraryResult, len(entries))
	var wg sync.WaitGroup

	for i, entry := range entries {
		wg.Add(1)
		go func(idx int, e plan.Entry) {
			defer wg.Done()
			start := opts.now()
			res := releaseLibrary(e, ws, r, logDir, opts)
			res.elapsed = opts.now().Sub(start)
			if res.autoSkipped {
				// A library that was only verified, not released, has no
				// release time.
				res.elapsed = 0
			}
			if res.err == nil {
				_ = opts.StateWriter.RecordCompletedAfter(res.name, res.version, res.elapsed)
			}
			results[idx] = res
		}(i, entry)
	}

	wg.Wait()
	return results
}

func releaseLibrary(entry plan.Entry, ws *workspace.Workspace, r runner.Runner, logDir string, opts Options) libraryResult {
	logFile := filepath.Join(logDir, entry.Name+".log")

	if err := ws.Prepare(entry.Name); err != nil {
		return libraryResult{name: entry.Name, logFile: logFile, failedStep: state.StepMavenRelease, err: fmt.Errorf("preparing workspace: %w", err)}
	}

	if opts.SkipUnchanged {
		changed, lastVersion, err := hasChangesSinceLastRelease(ws, r, entry.Name)
		if err != nil {
			return libraryResult{name: entry.Name, logFile: logFile, failedStep: state.StepMavenRelease, err: fmt.Errorf("checking for changes: %w", err)}
		}
		if !changed {
			return verifySkippedRelease(entry, ws, r, logFile, opts, lastVersion)
		}
	}

	f, err := os.Create(logFile)
	if err != nil {
		return libraryResult{name: entry.Name, logFile: logFile, err: fmt.Errorf("creating log file: %w", err)}
	}
	defer func() { _ = f.Close() }()

	var buf bytes.Buffer
	out := io.MultiWriter(f, &buf)

	repoDir := ws.RepoDir(entry.Name)
	vp := entry.VersionPlan

	if opts.WarmSigning != nil {
		if err := opts.WarmSigning(); err != nil {
			return libraryResult{name: entry.Name, logFile: logFile, output: buf.String(), failedStep: state.StepMavenRelease, err: err}
		}
	}

	// Capture the previous release tag before mvn creates the new one.
	previousRev, err := ensurePreviousReleaseTag(r, repoDir, "HEAD")
	if err != nil {
		return libraryResult{name: entry.Name, logFile: logFile, output: buf.String(), failedStep: state.StepMavenRelease, err: err}
	}

	if err := runMavenRelease(r, vp, repoDir, out, &buf, opts); err != nil {
		return libraryResult{name: entry.Name, logFile: logFile, output: buf.String(), failedStep: state.StepMavenRelease, err: err}
	}

	if err := opts.Checker.Wait(out, opts.GroupID, entry.Name, vp.ReleaseVersion, opts.MaxWait, opts.PollInterval); err != nil {
		return libraryResult{name: entry.Name, logFile: logFile, output: buf.String(), failedStep: state.StepCentralVerify, err: err}
	}

	nextMilestone := strings.TrimSuffix(vp.NextDevVersion, "-SNAPSHOT")
	if err := runChangelog(r, entry, repoDir, previousRev, vp.ReleaseVersion, nextMilestone, out, opts); err != nil {
		return libraryResult{name: entry.Name, logFile: logFile, output: buf.String(), failedStep: state.StepChangelog, err: err}
	}

	return libraryResult{name: entry.Name, version: vp.ReleaseVersion, logFile: logFile}
}

// syntheticBaselineTag is created at the root commit before a library's first
// release, following the kiwiproject-changelog documentation: the changelog
// tool always needs a previous revision to compute the commit range, and a
// synthetic annotated tag at the very first commit anchors the first
// release's changelog to the full history.
const syntheticBaselineTag = "v0.0.0"

// latestReachableTag returns the most recent tag reachable from ref, stripped
// of its v prefix.
func latestReachableTag(r runner.Runner, repoDir, ref string) (string, error) {
	result, err := r.Run(runner.Options{
		Command:    "git",
		Args:       []string{"describe", "--tags", "--abbrev=0", ref},
		WorkingDir: repoDir,
	})
	if err != nil {
		return "", err
	}
	return strings.TrimPrefix(strings.TrimSpace(result.Stdout), "v"), nil
}

// ensurePreviousReleaseTag returns the most recent release tag reachable from
// ref, stripped of its v prefix. When no tag is reachable — the first release
// of a library — it creates the synthetic annotated baseline tag at the
// repository's root commit and pushes it, then returns that tag's version.
func ensurePreviousReleaseTag(r runner.Runner, repoDir, ref string) (string, error) {
	v, describeErr := latestReachableTag(r, repoDir, ref)
	if describeErr == nil {
		return v, nil
	}
	rootResult, err := r.Run(runner.Options{
		Command:    "git",
		Args:       []string{"rev-list", "--max-parents=0", ref},
		WorkingDir: repoDir,
	})
	if err != nil {
		return "", fmt.Errorf("no release tag reachable from %s (%v) and finding root commit failed: %w", ref, describeErr, err)
	}
	lines := strings.Split(strings.TrimSpace(rootResult.Stdout), "\n")
	root := strings.TrimSpace(lines[len(lines)-1])
	if root == "" {
		return "", fmt.Errorf("no release tag reachable from %s and no root commit found", ref)
	}
	if _, err := r.Run(runner.Options{
		Command:    "git",
		Args:       []string{"tag", "-a", syntheticBaselineTag, root, "-m", "Initial synthetic tag for changelog baseline"},
		WorkingDir: repoDir,
	}); err != nil {
		return "", fmt.Errorf("creating synthetic baseline tag %s: %w", syntheticBaselineTag, err)
	}
	if _, err := r.Run(runner.Options{
		Command:    "git",
		Args:       []string{"push", "origin", syntheticBaselineTag},
		WorkingDir: repoDir,
	}); err != nil {
		return "", fmt.Errorf("pushing synthetic baseline tag %s: %w", syntheticBaselineTag, err)
	}
	return strings.TrimPrefix(syntheticBaselineTag, "v"), nil
}

const (
	defaultChangelogAttempts = 3
	defaultChangelogBackoff  = 10 * time.Second
)

// runChangelog invokes the changelog script for one released version,
// retrying a failed run a couple of times because it makes several GitHub API
// calls, any of which can fail transiently (a GitHub 5xx has killed it before).
//
// A rerun is only safe while the GitHub release does not exist: the script
// reads the commits first, then creates the GitHub release, then closes the
// milestone and creates the next one, so a failure after the release is created
// would just fail again on creating it. Between attempts the release is looked
// up, and the run is not retried if it exists or if that lookup itself fails.
func runChangelog(r runner.Runner, entry plan.Entry, repoDir, previousRev, releaseVersion, nextMilestone string, out io.Writer, opts Options) error {
	attempts := opts.ChangelogAttempts
	if attempts <= 0 {
		attempts = defaultChangelogAttempts
	}
	backoff := opts.ChangelogBackoff
	if backoff <= 0 {
		backoff = defaultChangelogBackoff
	}

	var err error
	for attempt := 1; ; attempt++ {
		_, err = r.Run(runner.Options{
			Command:    opts.ChangelogScript,
			Args:       changelogArgs(entry, previousRev, releaseVersion, nextMilestone, opts),
			WorkingDir: repoDir,
			Stdout:     out,
			Stderr:     out,
		})
		if err == nil {
			return nil
		}
		if attempt >= attempts {
			break
		}

		tag := "v" + releaseVersion
		exists, checkErr := githubReleaseExists(r, entry.Repo, tag)
		if checkErr != nil {
			return fmt.Errorf("changelog: %w (not retrying: could not check whether the GitHub release exists: %v)", err, checkErr)
		}
		if exists {
			return fmt.Errorf("changelog: %w (not retrying: GitHub release %s already exists, so the script failed after creating it; check whether the milestone was closed and the next milestone created, and finish those by hand)", err, tag)
		}

		fmt.Fprintf(out, "changelog failed (%v); retrying in %v (attempt %d of %d)\n", err, backoff, attempt+1, attempts)
		time.Sleep(backoff)
		backoff *= 2
	}
	if attempts == 1 {
		return fmt.Errorf("changelog: %w", err)
	}
	return fmt.Errorf("changelog: %w (after %d attempts)", err, attempts)
}

// changelogArgs builds the argument list for one changelog script invocation.
func changelogArgs(entry plan.Entry, previousRev, releaseVersion, nextMilestone string, opts Options) []string {
	args := []string{
		"--repository", entry.Repo,
		"--previous-rev", previousRev,
		"--revision", releaseVersion,
		"--output-type", "GITHUB",
		"--close-milestone",
		"--create-next-milestone", nextMilestone,
		"--add-v-prefix-to-revisions",
	}
	if text, ok := opts.ChangelogSummaries[entry.Name]; ok {
		args = append(args, "--summary", text)
	} else if path, ok := opts.ChangelogSummaryFiles[entry.Name]; ok {
		args = append(args, "--summary-file", path)
	}
	return args
}

// verifySkippedRelease finishes verification for a library that auto-skip
// determined has nothing new to release: lastVersion was already released by a
// previous run. That run may have died after mvn pushed the release but before
// Maven Central confirmed the artifact, or before the changelog step ran (the
// typical failure when Maven Central publication is slow), so this re-verifies
// Central availability and, if the GitHub release for the tag is missing, runs
// the changelog step to create it, close the milestone, and open the next one.
// Both checks are cheap no-ops for a release that fully completed.
func verifySkippedRelease(entry plan.Entry, ws *workspace.Workspace, r runner.Runner, logFile string, opts Options, lastVersion string) libraryResult {
	f, err := os.Create(logFile)
	if err != nil {
		return libraryResult{name: entry.Name, logFile: logFile, err: fmt.Errorf("creating log file: %w", err)}
	}
	defer func() { _ = f.Close() }()

	var buf bytes.Buffer
	out := io.MultiWriter(f, &buf)

	if err := opts.Checker.Wait(out, opts.GroupID, entry.Name, lastVersion, opts.MaxWait, opts.PollInterval); err != nil {
		// Unlike the post-release wait, where mvn just uploaded the artifact
		// and slowness is the only explanation, here there are two cases:
		// Central is still publishing an uploaded artifact (the typical one —
		// retrying later succeeds), or the artifact was never uploaded at all
		// (auto-skip fires on the pushed release commits and tag, which
		// release:prepare creates before release:perform uploads anything).
		// Offer both recoveries and the URL that distinguishes them; a manual
		// redeploy of an already-uploaded artifact would be rejected by
		// Central as a duplicate.
		artifactURL := fmt.Sprintf("https://repo1.maven.org/maven2/%s/%s/%s/", strings.ReplaceAll(opts.GroupID, ".", "/"), entry.Name, lastVersion)
		err = fmt.Errorf("%w (auto-skip found release tag v%s already pushed; check %s to tell which recovery applies: if the artifact is still being published by Maven Central, wait and run release --resume again — consider raising maven_central_max_wait — but if the earlier run died before release:perform uploaded anything, deploy v%s manually from its tag and then run release --resume to finish the changelog and GitHub release)", err, lastVersion, artifactURL, lastVersion)
		return libraryResult{name: entry.Name, logFile: logFile, output: buf.String(), failedStep: state.StepCentralVerify, err: err}
	}

	exists, err := githubReleaseExists(r, entry.Repo, "v"+lastVersion)
	if err != nil {
		return libraryResult{name: entry.Name, logFile: logFile, output: buf.String(), failedStep: state.StepChangelog, err: err}
	}
	if exists {
		return libraryResult{name: entry.Name, version: lastVersion, logFile: logFile, autoSkipped: true}
	}

	fmt.Fprintf(out, "GitHub release v%s is missing; running changelog for the previously released version\n", lastVersion)

	repoDir := ws.RepoDir(entry.Name)
	previousRev, err := ensurePreviousReleaseTag(r, repoDir, "v"+lastVersion+"^")
	if err != nil {
		return libraryResult{name: entry.Name, logFile: logFile, output: buf.String(), failedStep: state.StepChangelog, err: fmt.Errorf("finding tag before v%s: %w", lastVersion, err)}
	}

	nextMilestone, err := version.NextPatch(lastVersion)
	if err != nil {
		return libraryResult{name: entry.Name, logFile: logFile, output: buf.String(), failedStep: state.StepChangelog, err: fmt.Errorf("computing next milestone: %w", err)}
	}

	if err := runChangelog(r, entry, repoDir, previousRev, lastVersion, nextMilestone, out, opts); err != nil {
		return libraryResult{name: entry.Name, logFile: logFile, output: buf.String(), failedStep: state.StepChangelog, err: err}
	}

	return libraryResult{name: entry.Name, version: lastVersion, logFile: logFile, autoSkipped: true}
}

// githubReleaseExists reports whether repo has a GitHub release for tag. It
// queries the release-by-tag endpoint via gh; an HTTP 404 means the release is
// missing, and any other failure (auth, network) is a real error the caller
// should halt on rather than guessing.
func githubReleaseExists(r runner.Runner, repo, tag string) (bool, error) {
	result, err := r.Run(runner.Options{
		Command: "gh",
		Args:    []string{"api", "repos/" + repo + "/releases/tags/" + tag},
	})
	if err == nil {
		return true, nil
	}
	// gh reports a missing release as "gh: Not Found (HTTP 404)"; matching the
	// status in that form keeps a 404 that merely appears elsewhere in an
	// unrelated error (a request id, a repo name) from reading as "missing".
	if result != nil && strings.Contains(result.Stderr, "(HTTP 404)") {
		return false, nil
	}
	return false, fmt.Errorf("checking GitHub release for %s: %w", tag, err)
}

func pluralize(singular, plural string, n int) string {
	if n == 1 {
		return singular
	}
	return plural
}

func createLogDir(baseDir string) (string, error) {
	dir := filepath.Join(baseDir, time.Now().Format("2006-01-02T15-04-05"))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return dir, nil
}

func openSessionLog(logDir string, isResume bool) (*os.File, error) {
	path := filepath.Join(logDir, "session.log")
	if isResume {
		return os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	}
	return os.Create(path)
}

// hasChangesSinceLastRelease returns false (no changes) when the two most
// recent commits are both maven-release-plugin commits AND the "prepare
// release" commit carries a version tag, indicating nothing was committed
// since the last release. It also returns the version from that commit so
// the caller can record it. A git error, fewer than 2 commits, or a missing
// tag causes it to return true (has changes) so the library releases normally.
func hasChangesSinceLastRelease(ws *workspace.Workspace, r runner.Runner, name string) (changed bool, lastVersion string, err error) {
	result, err := r.Run(runner.Options{
		Command:    "git",
		Args:       []string{"log", "--oneline", "--no-decorate", "-2"},
		WorkingDir: ws.RepoDir(name),
	})
	if err != nil {
		return true, "", fmt.Errorf("git log: %w", err)
	}
	lines := strings.Split(strings.TrimSpace(result.Stdout), "\n")
	if len(lines) < 2 {
		return true, "", nil
	}
	msg0 := gitCommitMessage(lines[0])
	msg1 := gitCommitMessage(lines[1])
	if !strings.HasPrefix(msg0, "[maven-release-plugin]") ||
		!strings.HasPrefix(msg1, "[maven-release-plugin]") ||
		!strings.Contains(msg1, "prepare release") {
		return true, "", nil
	}
	// Confirm the release commit carries a tag that matches the version in the
	// commit message — guards against crafted messages, partial releases that
	// left no tag, and any mismatch between the two.
	releasedVersion := extractReleaseVersion(msg1)
	sha, _, _ := strings.Cut(lines[1], " ")
	tagResult, err := r.Run(runner.Options{
		Command:    "git",
		Args:       []string{"tag", "--points-at", sha},
		WorkingDir: ws.RepoDir(name),
	})
	if err != nil || !containsExactTag(tagResult.Stdout, "v"+releasedVersion) {
		return true, "", nil
	}
	return false, releasedVersion, nil
}

// containsExactTag reports whether output (from "git tag --points-at")
// contains a line that is exactly the given tag name.
func containsExactTag(output, tag string) bool {
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		if strings.TrimSpace(line) == tag {
			return true
		}
	}
	return false
}

func gitCommitMessage(logLine string) string {
	_, msg, _ := strings.Cut(logLine, " ")
	return msg
}

func extractReleaseVersion(msg string) string {
	const prefix = "[maven-release-plugin] prepare release "
	return strings.TrimPrefix(strings.TrimPrefix(msg, prefix), "v")
}

// noPinentry is what gpg prints when gpg-agent needs the passphrase but mvn -B
// forbids it from launching pinentry. It has happened to one library in a
// large stage even with a warm agent (#149), so it is treated as transient.
const noPinentry = "No pinentry"

// runMavenRelease runs mvn release:prepare release:perform for one library.
// If it fails with a gpg "No pinentry" error, which happens in the verify
// build before anything is published, it resets the workspace, warms the agent
// again and runs mvn once more. output holds what mvn has written so far, to
// look for that error.
func runMavenRelease(r runner.Runner, vp version.Plan, repoDir string, out io.Writer, output *bytes.Buffer, opts Options) error {
	err := runMaven(r, vp, repoDir, out, opts)
	if err == nil {
		return nil
	}
	if !strings.Contains(output.String(), noPinentry) {
		return fmt.Errorf("mvn release: %w", err)
	}

	// release:prepare creates the tag only after its verify build, so a signing
	// failure there means nothing was published. If the tag exists, the failure
	// came later and a rerun is not safe.
	tag := "v" + vp.ReleaseVersion
	tagged, tagErr := r.Run(runner.Options{Command: "git", Args: []string{"tag", "-l", tag}, WorkingDir: repoDir})
	if tagErr != nil {
		return fmt.Errorf("mvn release: %w (not retrying: could not check for tag %s: %v)", err, tag, tagErr)
	}
	if strings.TrimSpace(tagged.Stdout) != "" {
		return fmt.Errorf("mvn release: %w (not retrying: tag %s already exists)", err, tag)
	}

	fmt.Fprintf(out, "mvn release failed with %q; will retry after resetting the workspace (attempt 2 of 2)\n", noPinentry)
	for _, args := range [][]string{{"reset", "--hard"}, {"clean", "-fd"}} {
		if _, resetErr := r.Run(runner.Options{Command: "git", Args: args, WorkingDir: repoDir, Stdout: out, Stderr: out}); resetErr != nil {
			return fmt.Errorf("mvn release: %w (not retrying: git %s failed: %v)", err, strings.Join(args, " "), resetErr)
		}
	}
	if opts.WarmSigning != nil {
		if warmErr := opts.WarmSigning(); warmErr != nil {
			return fmt.Errorf("mvn release: %w (not retrying: %v)", err, warmErr)
		}
	}

	seen := output.Len()
	err = runMaven(r, vp, repoDir, out, opts)
	if err == nil {
		return nil
	}

	// The retry can get past release:prepare and fail later, so check the tag
	// again before suggesting that the workspace is safe to reset.
	if tagged, tagErr := r.Run(runner.Options{Command: "git", Args: []string{"tag", "-l", tag}, WorkingDir: repoDir}); tagErr != nil || strings.TrimSpace(tagged.Stdout) != "" {
		return fmt.Errorf("mvn release: %w (the retry may have tagged %s, so check what was published before resuming)", err, tag)
	}
	reason := "the retry failed"
	if strings.Contains(output.String()[seen:], noPinentry) {
		reason = fmt.Sprintf("failed twice with %q, which is usually transient", noPinentry)
	}
	return fmt.Errorf("mvn release: %w (%s; nothing was published: run 'git -C %s reset --hard && git -C %s clean -fd', then --resume)", err, reason, repoDir, repoDir)
}

// runMaven runs one mvn release:prepare release:perform attempt.
func runMaven(r runner.Runner, vp version.Plan, repoDir string, out io.Writer, opts Options) error {
	_, err := r.Run(runner.Options{
		Command: "mvn",
		Args: []string{
			"-B",
			"clean",
			"release:clean",
			"release:prepare",
			"release:perform",
			"-Darguments=-DskipTests",
			"-DreleaseVersion=" + vp.ReleaseVersion,
			"-DdevelopmentVersion=" + vp.NextDevVersion,
			"-e",
		},
		WorkingDir: repoDir,
		Stdout:     out,
		Stderr:     out,
		Timeout:    opts.MavenTimeout,
	})
	return err
}
