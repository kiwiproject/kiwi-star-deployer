package release_test

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kiwiproject/kiwi-star-deployer/internal/color"
	"github.com/kiwiproject/kiwi-star-deployer/internal/color/colortest"
	"github.com/kiwiproject/kiwi-star-deployer/internal/plan"
	"github.com/kiwiproject/kiwi-star-deployer/internal/release"
	"github.com/kiwiproject/kiwi-star-deployer/internal/runner"
	"github.com/kiwiproject/kiwi-star-deployer/internal/state"
	"github.com/kiwiproject/kiwi-star-deployer/internal/version"
	"github.com/kiwiproject/kiwi-star-deployer/internal/workspace"
)

// prepareSuccessRunner satisfies runner.Runner and makes ws.Prepare succeed
// transparently. It returns "main" for git symbolic-ref (branch check) and
// empty success for all other calls (status, fetch, reset). Using a separate
// runner for the workspace keeps Prepare calls out of the per-test FakeRunner
// so existing call-count assertions don't need to change.
type prepareSuccessRunner struct{}

func (r *prepareSuccessRunner) Run(opts runner.Options) (*runner.Result, error) {
	if opts.Command == "git" && len(opts.Args) >= 1 && opts.Args[0] == "symbolic-ref" {
		return &runner.Result{Stdout: "main\n"}, nil
	}
	return &runner.Result{}, nil
}

type fakeCentral struct {
	err          error // returned by Wait
	notFound     bool  // Available reports definite absence
	availableErr error // Available fails to determine presence
}

func (f *fakeCentral) Wait(_ io.Writer, _, _, _ string, _, _ time.Duration) error {
	return f.err
}

func (f *fakeCentral) Available(_, _, _ string) (bool, error) {
	if f.availableErr != nil {
		return false, f.availableErr
	}
	return !f.notFound, nil
}

type fakeCIChecker struct{ err error }

func (f *fakeCIChecker) Wait(_ io.Writer, _, _ string, _, _ time.Duration) error {
	return f.err
}

type createdIssue struct {
	repo, title, body, label, milestone string
}

// fakeIssueCreator is a test double for release.IssueCreator. existing seeds
// the titles ListOpenByMilestone reports as already open (dedup source);
// listErr, if set, makes ListOpenByMilestone fail (e.g. a missing milestone).
// Each Create call is recorded and assigned sequential numbers starting at
// nextNumber.
type fakeIssueCreator struct {
	mu         sync.Mutex
	existing   map[string]int
	listErr    error
	nextNumber int
	created    []createdIssue
}

func (f *fakeIssueCreator) ListOpenByMilestone(_, _ string) (map[string]int, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.existing, nil
}

func (f *fakeIssueCreator) Create(repo, title, body, label, milestone string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextNumber++
	f.created = append(f.created, createdIssue{repo: repo, title: title, body: body, label: label, milestone: milestone})
	return f.nextNumber, nil
}

func defaultOpts() release.Options {
	return release.Options{
		GroupID:          "org.kiwiproject",
		MaxWait:          time.Minute,
		PollInterval:     time.Second,
		Checker:          &fakeCentral{},
		ChangelogScript:  ".generate-kiwi-changelog",
		ChangelogBackoff: time.Millisecond,
	}
}

func mustPlan(name, pomVersion string) version.Plan {
	vp, err := version.Compute(name, pomVersion)
	if err != nil {
		panic(err)
	}
	return vp
}

func makeStages(entries ...plan.Entry) [][]plan.Entry {
	stages := make([][]plan.Entry, 0)
	for _, e := range entries {
		for len(stages) < e.Stage {
			stages = append(stages, nil)
		}
		stages[e.Stage-1] = append(stages[e.Stage-1], e)
	}
	return stages
}

// addLibraryResponses adds the three runner responses for one successful library release:
// git describe, mvn, and changelog.
func addLibraryResponses(fr *runner.FakeRunner, previousTag string) {
	fr.AddResponse(&runner.Result{Stdout: previousTag}, nil) // git describe
	fr.AddResponse(&runner.Result{}, nil)                    // mvn
	fr.AddResponse(&runner.Result{}, nil)                    // changelog
}

// addPOMUpdateResponses adds the five runner responses for one successful POM update:
// mvn versions (use-dep-version or set-property), git status --porcelain (reports changes),
// git add, git commit, git push.
func addPOMUpdateResponses(fr *runner.FakeRunner) {
	fr.AddResponse(&runner.Result{}, nil)                       // mvn versions
	fr.AddResponse(&runner.Result{Stdout: " M pom.xml\n"}, nil) // git status --porcelain
	fr.AddResponse(&runner.Result{}, nil)                       // git add
	fr.AddResponse(&runner.Result{}, nil)                       // git commit
	fr.AddResponse(&runner.Result{}, nil)                       // git push
}

func TestExecute_singleLibrarySuccess(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.5.0")

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), defaultOpts())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if fr.CallCount() != 3 {
		t.Errorf("expected 3 runner calls, got %d", fr.CallCount())
	}
	out := buf.String()
	if !strings.Contains(out, "done") {
		t.Errorf("expected 'done' in output:\n%s", out)
	}
	if !strings.Contains(out, "kiwi") {
		t.Errorf("expected library name in output:\n%s", out)
	}
}

func TestExecute_completionMessageSingular(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.5.0")

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	var buf bytes.Buffer
	if err := release.Execute(&buf, stages, ws, fr, t.TempDir(), defaultOpts()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(buf.String(), "Released 1 library.") {
		t.Errorf("expected singular completion message, got:\n%s", buf.String())
	}
}

func TestExecute_completionMessagePlural(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.9.0")
	addLibraryResponses(fr, "v2.5.0")

	stages := makeStages(
		plan.Entry{Name: "kiwi-parent", Repo: "kiwiproject/kiwi-parent", Stage: 1, VersionPlan: mustPlan("kiwi-parent", "3.0.0-SNAPSHOT")},
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 2, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	var buf bytes.Buffer
	if err := release.Execute(&buf, stages, ws, fr, t.TempDir(), defaultOpts()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(buf.String(), "Released 2 libraries.") {
		t.Errorf("expected plural completion message, got:\n%s", buf.String())
	}
}

func TestExecute_multipleStages(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.9.0")
	addLibraryResponses(fr, "v2.5.0")

	stages := makeStages(
		plan.Entry{Name: "kiwi-parent", Repo: "kiwiproject/kiwi-parent", Stage: 1, VersionPlan: mustPlan("kiwi-parent", "3.0.0-SNAPSHOT")},
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 2, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), defaultOpts())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "Stage 1 of 2: kiwi-parent\n") {
		t.Errorf("expected Stage 1 of 2 in output:\n%s", out)
	}
	if !strings.Contains(out, "Stage 2 of 2: kiwi\n") {
		t.Errorf("expected Stage 2 of 2 in output:\n%s", out)
	}
}

func TestExecute_parallelWithinStage(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.5.0")
	addLibraryResponses(fr, "v2.9.0")

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
		plan.Entry{Name: "kiwi-test", Repo: "kiwiproject/kiwi-test", Stage: 1, VersionPlan: mustPlan("kiwi-test", "3.0.0-SNAPSHOT")},
	)

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), defaultOpts())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if fr.CallCount() != 6 {
		t.Errorf("expected 6 runner calls, got %d", fr.CallCount())
	}
}

func TestExecute_mvnFailureHalts(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: "v2.5.0"}, nil) // git describe succeeds
	fr.AddResponse(nil, errors.New("exit status 1"))      // mvn fails

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), defaultOpts())
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	out := buf.String()
	if !strings.Contains(out, "FAILED") {
		t.Errorf("expected FAILED in output:\n%s", out)
	}
}

func TestExecute_warmsSigningBeforeAnyCommand(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.5.0")

	var callsAtWarm []int
	opts := defaultOpts()
	opts.WarmSigning = func() error {
		callsAtWarm = append(callsAtWarm, fr.CallCount())
		return nil
	}

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	var buf bytes.Buffer
	if err := release.Execute(&buf, stages, ws, fr, t.TempDir(), opts); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(callsAtWarm) != 1 || callsAtWarm[0] != 0 {
		t.Errorf("expected one warm-up before any runner call, got runner call counts %v at warm-up", callsAtWarm)
	}
}

func TestExecute_warmsSigningOncePerLibrary(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.5.0")
	addLibraryResponses(fr, "v1.0.0")

	var warmed atomic.Int32
	opts := defaultOpts()
	opts.WarmSigning = func() error {
		warmed.Add(1)
		return nil
	}

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
		plan.Entry{Name: "kiwi-bom", Repo: "kiwiproject/kiwi-bom", Stage: 1, VersionPlan: mustPlan("kiwi-bom", "1.0.1-SNAPSHOT")},
	)

	var buf bytes.Buffer
	if err := release.Execute(&buf, stages, ws, fr, t.TempDir(), opts); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := warmed.Load(); got != 2 {
		t.Errorf("expected 2 warm-ups (one per library), got %d", got)
	}
}

func TestExecute_warmSigningFailureHaltsBeforeAnyCommand(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	// No responses queued: FakeRunner panics if any command (git describe,
	// mvn) runs after the warm-up fails.
	fr := &runner.FakeRunner{}

	opts := defaultOpts()
	opts.WarmSigning = func() error { return errors.New("gpg could not sign: No pinentry") }

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), opts)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	out := buf.String()
	if !strings.Contains(out, "FAILED") || !strings.Contains(out, "No pinentry") {
		t.Errorf("expected FAILED and the warm-up error in output:\n%s", out)
	}
	if fr.CallCount() != 0 {
		t.Errorf("expected no runner calls after warm-up failure, got %d", fr.CallCount())
	}
}

func TestExecute_stageFailureHaltsBeforeNextStage(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: "v2.9.0"}, nil) // git describe succeeds
	fr.AddResponse(nil, errors.New("exit status 1"))      // stage 1 mvn fails
	// stage 2 should never run

	stages := makeStages(
		plan.Entry{Name: "kiwi-parent", Repo: "kiwiproject/kiwi-parent", Stage: 1, VersionPlan: mustPlan("kiwi-parent", "3.0.0-SNAPSHOT")},
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 2, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), defaultOpts())
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if fr.CallCount() != 2 {
		t.Errorf("expected 2 runner calls (stage 2 should not run), got %d", fr.CallCount())
	}
}

func TestExecute_centralCheckFailureHalts(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: "v2.5.0"}, nil) // git describe
	fr.AddResponse(&runner.Result{}, nil)                 // mvn succeeds

	opts := release.Options{
		GroupID:         "org.kiwiproject",
		MaxWait:         time.Minute,
		PollInterval:    time.Second,
		Checker:         &fakeCentral{err: errors.New("HTTP 404")},
		ChangelogScript: ".generate-kiwi-changelog",
	}

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), opts)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	out := buf.String()
	if !strings.Contains(out, "FAILED") {
		t.Errorf("expected FAILED in output:\n%s", out)
	}
}

func TestExecute_changelogFailureHalts(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: "v2.5.0"}, nil) // git describe
	fr.AddResponse(&runner.Result{}, nil)                 // mvn succeeds
	fr.AddResponse(nil, errors.New("exit status 1"))      // changelog fails
	fr.AddResponse(&runner.Result{}, nil)                 // gh api release-by-tag: release exists, so no retry

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), defaultOpts())
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	out := buf.String()
	if !strings.Contains(out, "FAILED") {
		t.Errorf("expected FAILED in output:\n%s", out)
	}
}

// changelogRetryRunner queues git describe and mvn, which precede the changelog step.
func changelogRetryRunner() *runner.FakeRunner {
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: "v2.5.0"}, nil) // git describe
	fr.AddResponse(&runner.Result{}, nil)                 // mvn
	return fr
}

func changelogRetryStages() [][]plan.Entry {
	return makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)
}

func TestExecute_changelogRetriedWhenGitHubReleaseMissing(t *testing.T) {
	ws := workspace.New(t.TempDir(), &prepareSuccessRunner{})

	fr := changelogRetryRunner()
	fr.AddResponse(nil, errors.New("exit status 1"))                                         // changelog: GitHub 500
	fr.AddResponse(&runner.Result{Stderr: "gh: Not Found (HTTP 404)"}, errors.New("exit 1")) // gh api: no release yet
	fr.AddResponse(&runner.Result{}, nil)                                                    // changelog succeeds

	var buf bytes.Buffer
	logDir := t.TempDir()
	if err := release.Execute(&buf, changelogRetryStages(), ws, fr, logDir, defaultOpts()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if fr.CallCount() != 5 {
		t.Fatalf("expected 5 runner calls (git describe, mvn, changelog, gh api, changelog), got %d", fr.CallCount())
	}
	if got := fr.Calls[3]; got.Command != "gh" || !strings.Contains(strings.Join(got.Args, " "), "releases/tags/v2.5.1") {
		t.Errorf("expected release-by-tag lookup for v2.5.1, got %s %v", got.Command, got.Args)
	}
	if fr.Calls[4].Command != ".generate-kiwi-changelog" {
		t.Errorf("expected the changelog to be rerun, got %s", fr.Calls[4].Command)
	}
	logs, _ := filepath.Glob(filepath.Join(logDir, "*", "kiwi.log"))
	if len(logs) != 1 {
		t.Fatalf("expected one kiwi.log under %s, got %v", logDir, logs)
	}
	logText, err := os.ReadFile(logs[0])
	if err != nil {
		t.Fatalf("reading log: %v", err)
	}
	if !strings.Contains(string(logText), "retrying") {
		t.Errorf("expected retry message in the library log:\n%s", logText)
	}
}

func TestExecute_changelogNotRetriedWhenGitHubReleaseExists(t *testing.T) {
	ws := workspace.New(t.TempDir(), &prepareSuccessRunner{})

	fr := changelogRetryRunner()
	fr.AddResponse(nil, errors.New("exit status 1")) // changelog fails after creating the release
	fr.AddResponse(&runner.Result{}, nil)            // gh api: release exists

	var buf bytes.Buffer
	err := release.Execute(&buf, changelogRetryStages(), ws, fr, t.TempDir(), defaultOpts())
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if fr.CallCount() != 4 {
		t.Errorf("expected 4 runner calls and no rerun, got %d", fr.CallCount())
	}
	if !strings.Contains(buf.String(), "GitHub release v2.5.1 already exists") {
		t.Errorf("expected the error to say the release exists:\n%s", buf.String())
	}
}

func TestExecute_changelogNotRetriedWhenReleaseCheckFails(t *testing.T) {
	ws := workspace.New(t.TempDir(), &prepareSuccessRunner{})

	fr := changelogRetryRunner()
	fr.AddResponse(nil, errors.New("exit status 1"))                                           // changelog fails
	fr.AddResponse(&runner.Result{Stderr: "gh: Bad Gateway (HTTP 502)"}, errors.New("exit 1")) // gh api: cannot tell

	var buf bytes.Buffer
	err := release.Execute(&buf, changelogRetryStages(), ws, fr, t.TempDir(), defaultOpts())
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if fr.CallCount() != 4 {
		t.Errorf("expected 4 runner calls and no rerun, got %d", fr.CallCount())
	}
}

func TestExecute_changelogSingleAttemptDoesNotRetry(t *testing.T) {
	ws := workspace.New(t.TempDir(), &prepareSuccessRunner{})

	fr := changelogRetryRunner()
	fr.AddResponse(nil, errors.New("exit status 1")) // the only attempt

	opts := defaultOpts()
	opts.ChangelogAttempts = 1

	var buf bytes.Buffer
	if err := release.Execute(&buf, changelogRetryStages(), ws, fr, t.TempDir(), opts); err == nil {
		t.Fatal("expected error, got nil")
	}
	if fr.CallCount() != 3 {
		t.Errorf("expected 3 runner calls and no release lookup, got %d", fr.CallCount())
	}
}

func TestExecute_changelogGivesUpAfterAttempts(t *testing.T) {
	ws := workspace.New(t.TempDir(), &prepareSuccessRunner{})

	notFound := &runner.Result{Stderr: "gh: Not Found (HTTP 404)"}
	fr := changelogRetryRunner()
	fr.AddResponse(nil, errors.New("exit status 1")) // attempt 1
	fr.AddResponse(notFound, errors.New("exit 1"))
	fr.AddResponse(nil, errors.New("exit status 1")) // attempt 2
	fr.AddResponse(notFound, errors.New("exit 1"))
	fr.AddResponse(nil, errors.New("exit status 1")) // attempt 3: no release check after the last

	var buf bytes.Buffer
	err := release.Execute(&buf, changelogRetryStages(), ws, fr, t.TempDir(), defaultOpts())
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if fr.CallCount() != 7 {
		t.Errorf("expected 7 runner calls, got %d", fr.CallCount())
	}
	if !strings.Contains(buf.String(), "after 3 attempts") {
		t.Errorf("expected the attempt count in the error:\n%s", buf.String())
	}
}

// TestExecute_downstreamPOMUpdateBatchedAcrossStages is the regression test
// for the deferred-batching fix: d depends on a, b, and c, each released in
// its own separate earlier stage. Before the fix, d's POM would have been
// updated three times — once eagerly after each of a, b, c releases — for
// three separate commit/push cycles. After the fix, d's dependency bumps are
// deferred and batched into exactly one commit, applied immediately before
// d's own stage. The exact runner call count pins this: with the FakeRunner
// ordered queue, three eager cycles would consume a different number and
// order of calls than one batched cycle, and produce a wrong response for
// whatever call runs next once the queue is out of alignment.
func TestExecute_downstreamPOMUpdateBatchedAcrossStages(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v1.0.0") // a: git describe, mvn, changelog
	addLibraryResponses(fr, "v1.0.0") // b: git describe, mvn, changelog
	addLibraryResponses(fr, "v1.0.0") // c: git describe, mvn, changelog
	// d's single batched POM update: one mvn versions call per dependency
	// (a, b, c), then exactly one status/add/commit/push cycle.
	fr.AddResponse(&runner.Result{}, nil)                       // mvn versions for a
	fr.AddResponse(&runner.Result{}, nil)                       // mvn versions for b
	fr.AddResponse(&runner.Result{}, nil)                       // mvn versions for c
	fr.AddResponse(&runner.Result{Stdout: " M pom.xml\n"}, nil) // git status --porcelain
	fr.AddResponse(&runner.Result{}, nil)                       // git add
	fr.AddResponse(&runner.Result{}, nil)                       // git commit
	fr.AddResponse(&runner.Result{}, nil)                       // git push
	addLibraryResponses(fr, "v1.0.0")                           // d: git describe, mvn, changelog

	stages := makeStages(
		plan.Entry{Name: "a", Repo: "kiwiproject/a", Stage: 1, VersionPlan: mustPlan("a", "1.0.1-SNAPSHOT")},
		plan.Entry{Name: "b", Repo: "kiwiproject/b", Stage: 2, VersionPlan: mustPlan("b", "1.0.1-SNAPSHOT")},
		plan.Entry{Name: "c", Repo: "kiwiproject/c", Stage: 3, VersionPlan: mustPlan("c", "1.0.1-SNAPSHOT")},
		plan.Entry{Name: "d", Repo: "kiwiproject/d", Stage: 4, DependsOn: []string{"a", "b", "c"}, VersionPlan: mustPlan("d", "2.0.1-SNAPSHOT")},
	)

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), defaultOpts())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// 3+3+3 (a, b, c releases) + 7 (d's one batched POM update: 3 mvn calls
	// plus status/add/commit/push) + 3 (d release) = 19. Three separate
	// eager cycles instead would each be a full 5-call update (1 mvn versions
	// call plus status/add/commit/push), needing 3+3+3+3*5+3 = 27.
	if fr.CallCount() != 19 {
		t.Errorf("expected 19 runner calls (one batched POM update, not three separate ones), got %d", fr.CallCount())
	}
	out := buf.String()
	if strings.Count(out, "POM update d:") != 1 {
		t.Errorf("expected exactly one POM update line for d, got:\n%s", out)
	}
	if !strings.Contains(out, "POM update d: a 1.0.1, b 1.0.1, c 1.0.1") {
		t.Errorf("expected all three dependencies in one batched POM update line:\n%s", out)
	}
}

// TestExecute_downstreamPOMUpdatePicksUpAllCompletedDependencyVersions proves
// the accumulation works across --resume-style Completed entries spanning
// multiple earlier stages too, not just freshly-released ones: c depends on
// both a and b, already marked Completed from a prior run, in different
// stages. c's single batched update must include both.
func TestExecute_downstreamPOMUpdatePicksUpAllCompletedDependencyVersions(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	// a and b are both Completed already — no release calls for either.
	fr.AddResponse(&runner.Result{}, nil)                       // mvn versions for a
	fr.AddResponse(&runner.Result{}, nil)                       // mvn versions for b
	fr.AddResponse(&runner.Result{Stdout: " M pom.xml\n"}, nil) // git status --porcelain
	fr.AddResponse(&runner.Result{}, nil)                       // git add
	fr.AddResponse(&runner.Result{}, nil)                       // git commit
	fr.AddResponse(&runner.Result{}, nil)                       // git push
	addLibraryResponses(fr, "v1.0.0")                           // c: git describe, mvn, changelog

	stages := makeStages(
		plan.Entry{Name: "a", Repo: "kiwiproject/a", Stage: 1, VersionPlan: mustPlan("a", "1.0.1-SNAPSHOT")},
		plan.Entry{Name: "b", Repo: "kiwiproject/b", Stage: 2, VersionPlan: mustPlan("b", "1.0.1-SNAPSHOT")},
		plan.Entry{Name: "c", Repo: "kiwiproject/c", Stage: 3, DependsOn: []string{"a", "b"}, VersionPlan: mustPlan("c", "2.0.1-SNAPSHOT")},
	)

	opts := defaultOpts()
	opts.Completed = map[string]string{"a": "1.0.0", "b": "1.0.0"}

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// 6 (c's batched POM update: 2 mvn calls plus status/add/commit/push) + 3 (c release) = 9
	if fr.CallCount() != 9 {
		t.Errorf("expected 9 runner calls, got %d", fr.CallCount())
	}
	out := buf.String()
	if !strings.Contains(out, "POM update c: a 1.0.0, b 1.0.0") {
		t.Errorf("expected c's POM update to include both completed dependencies from separate stages:\n%s", out)
	}
}

func TestExecute_updatesDownstreamPOMs(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.9.0") // kiwi-parent release (git describe, mvn, changelog)
	addPOMUpdateResponses(fr)         // kiwi POM update
	addLibraryResponses(fr, "v2.5.0") // kiwi release

	stages := makeStages(
		plan.Entry{Name: "kiwi-parent", Repo: "kiwiproject/kiwi-parent", Stage: 1, VersionPlan: mustPlan("kiwi-parent", "3.0.0-SNAPSHOT")},
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 2, DependsOn: []string{"kiwi-parent"}, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), defaultOpts())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// 3 (kiwi-parent) + 5 (POM update) + 3 (kiwi) = 11
	if fr.CallCount() != 11 {
		t.Errorf("expected 11 runner calls, got %d", fr.CallCount())
	}
	out := buf.String()
	if !strings.Contains(out, "POM update") {
		t.Errorf("expected POM update in output:\n%s", out)
	}
}

func TestExecute_updatesLibraryBOMPOMs(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.9.0") // kiwi-parent release
	addPOMUpdateResponses(fr)         // kiwi-libraries-bom POM update
	addLibraryResponses(fr, "v1.0.0") // kiwi-libraries-bom release

	stages := makeStages(
		plan.Entry{Name: "kiwi-parent", Repo: "kiwiproject/kiwi-parent", Stage: 1, VersionPlan: mustPlan("kiwi-parent", "3.0.0-SNAPSHOT")},
		plan.Entry{Name: "kiwi-libraries-bom", Repo: "kiwiproject/kiwi-libraries-bom", Stage: 2, Type: "library-bom", DependsOn: []string{"kiwi-parent"}, VersionPlan: mustPlan("kiwi-libraries-bom", "2.0.0-SNAPSHOT")},
	)

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), defaultOpts())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// 3 (kiwi-parent) + 5 (POM update) + 3 (kiwi-libraries-bom) = 11
	if fr.CallCount() != 11 {
		t.Errorf("expected 11 runner calls (with POM update), got %d", fr.CallCount())
	}
	out := buf.String()
	if !strings.Contains(out, "POM update") {
		t.Errorf("expected POM update in output:\n%s", out)
	}
}

func TestExecute_nonParentPOMDepUsesSetProperty(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.5.0") // kiwi release (no type — regular library)
	addPOMUpdateResponses(fr)         // kiwi-test POM update
	addLibraryResponses(fr, "v3.0.0") // kiwi-test release

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
		plan.Entry{Name: "kiwi-test", Repo: "kiwiproject/kiwi-test", Stage: 2, DependsOn: []string{"kiwi"}, VersionPlan: mustPlan("kiwi-test", "3.0.1-SNAPSHOT")},
	)

	release.Execute(&bytes.Buffer{}, stages, ws, fr, t.TempDir(), defaultOpts()) //nolint:errcheck

	// Calls: [0]=git describe, [1]=mvn release, [2]=changelog, [3]=mvn versions (POM update)
	mvnVersionsCall := fr.Calls[3]
	if mvnVersionsCall.Command != "mvn" {
		t.Errorf("expected mvn, got %s", mvnVersionsCall.Command)
	}
	versionArgs := strings.Join(mvnVersionsCall.Args, " ")
	for _, want := range []string{
		"versions:set-property",
		"-Dproperty=kiwi.version",
		"-DnewVersion=2.5.1",
		"-DgenerateBackupPoms=false",
	} {
		if !strings.Contains(versionArgs, want) {
			t.Errorf("expected %q in mvn versions args: %s", want, versionArgs)
		}
	}
	for _, notWant := range []string{"versions:use-dep-version", "-Dincludes="} {
		if strings.Contains(versionArgs, notWant) {
			t.Errorf("unexpected %q in non-parent-pom mvn args: %s", notWant, versionArgs)
		}
	}
}

func TestExecute_pomUpdateFailureHalts(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.9.0")                // kiwi-parent release succeeds
	fr.AddResponse(nil, errors.New("exit status 1")) // mvn versions fails

	stages := makeStages(
		plan.Entry{Name: "kiwi-parent", Repo: "kiwiproject/kiwi-parent", Stage: 1, VersionPlan: mustPlan("kiwi-parent", "3.0.0-SNAPSHOT")},
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 2, DependsOn: []string{"kiwi-parent"}, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), defaultOpts())
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if fr.CallCount() != 4 {
		t.Errorf("expected 4 runner calls, got %d", fr.CallCount())
	}
}

func TestExecute_verifyPOMUpdateArgs(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.9.0") // kiwi-parent release
	addPOMUpdateResponses(fr)         // kiwi POM update
	addLibraryResponses(fr, "v2.5.0") // kiwi release

	stages := makeStages(
		plan.Entry{Name: "kiwi-parent", Repo: "kiwiproject/kiwi-parent", Type: "parent-pom", Stage: 1, VersionPlan: mustPlan("kiwi-parent", "3.0.0-SNAPSHOT")},
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 2, DependsOn: []string{"kiwi-parent"}, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	release.Execute(&bytes.Buffer{}, stages, ws, fr, t.TempDir(), defaultOpts()) //nolint:errcheck

	// Calls: [0]=git describe, [1]=mvn release, [2]=changelog, [3]=mvn versions,
	//        [4]=git status, [5]=git add, [6]=git commit, [7]=git push, ...
	mvnVersionsCall := fr.Calls[3]
	if mvnVersionsCall.Command != "mvn" {
		t.Errorf("expected mvn, got %s", mvnVersionsCall.Command)
	}
	versionArgs := strings.Join(mvnVersionsCall.Args, " ")
	for _, want := range []string{
		"-N", // root POM only: submodule parents point at the root POM, not kiwi-parent
		"versions:update-parent",
		"-DparentVersion=3.0.0",
		"-DskipResolution=true",
		"-DgenerateBackupPoms=false",
	} {
		if !strings.Contains(versionArgs, want) {
			t.Errorf("expected %q in mvn versions args: %s", want, versionArgs)
		}
	}
	for _, notWant := range []string{"versions:use-dep-version", "-Dincludes=", "-DprocessParent", "-DforceVersion"} {
		if strings.Contains(versionArgs, notWant) {
			t.Errorf("unexpected %q in parent-pom mvn args: %s", notWant, versionArgs)
		}
	}

	commitCall := fr.Calls[6]
	if commitCall.Command != "git" {
		t.Errorf("expected git, got %s", commitCall.Command)
	}
	commitMsg := strings.Join(commitCall.Args, " ")
	if !strings.Contains(commitMsg, "chore: update dependency versions") {
		t.Errorf("expected summary line in commit message: %s", commitMsg)
	}
	if !strings.Contains(commitMsg, "- kiwi-parent 3.0.0") {
		t.Errorf("expected bullet point in commit message: %s", commitMsg)
	}
}

func TestExecute_verifyMvnArgs(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.5.0")

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	release.Execute(&bytes.Buffer{}, stages, ws, fr, t.TempDir(), defaultOpts()) //nolint:errcheck

	mvnCall := fr.Calls[1] // Calls[0] is git describe
	if mvnCall.Command != "mvn" {
		t.Errorf("expected mvn, got: %s", mvnCall.Command)
	}
	args := strings.Join(mvnCall.Args, " ")
	for _, want := range []string{
		"clean",
		"release:clean",
		"release:prepare",
		"release:perform",
		"-Darguments=-DskipTests",
		"-DreleaseVersion=2.5.1",
		"-DdevelopmentVersion=2.5.2-SNAPSHOT",
		"-e",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("expected %q in mvn args: %s", want, args)
		}
	}
}

func TestExecute_mavenTimeoutPassedToRunner(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.5.0")

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	opts := defaultOpts()
	opts.MavenTimeout = 45 * time.Minute

	release.Execute(&bytes.Buffer{}, stages, ws, fr, t.TempDir(), opts) //nolint:errcheck

	mvnCall := fr.Calls[1] // Calls[0]=git describe, Calls[1]=mvn
	if mvnCall.Timeout != 45*time.Minute {
		t.Errorf("expected mvn timeout 45m, got %v", mvnCall.Timeout)
	}
}

func TestExecute_completedLibraryIsSkipped(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	// kiwi-parent is in Completed — no runner calls for it
	addPOMUpdateResponses(fr)         // kiwi POM update
	addLibraryResponses(fr, "v2.5.0") // kiwi: git describe, mvn, changelog

	stages := makeStages(
		plan.Entry{Name: "kiwi-parent", Repo: "kiwiproject/kiwi-parent", Stage: 1, VersionPlan: mustPlan("kiwi-parent", "3.0.0-SNAPSHOT")},
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 2, DependsOn: []string{"kiwi-parent"}, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	opts := defaultOpts()
	opts.Completed = map[string]string{"kiwi-parent": "3.0.0"}

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "skip") {
		t.Errorf("expected 'skip' in output:\n%s", out)
	}
	if !strings.Contains(out, "kiwi-parent") {
		t.Errorf("expected kiwi-parent in output:\n%s", out)
	}
	if !strings.Contains(out, "3.0.0") {
		t.Errorf("expected version 3.0.0 in output:\n%s", out)
	}
	// 5 (POM update) + 3 (kiwi release) = 8 calls; no calls for kiwi-parent
	if fr.CallCount() != 8 {
		t.Errorf("expected 8 runner calls, got %d", fr.CallCount())
	}
}

func TestExecute_skipResolvesVersionFromGitTag(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: "v3.0.0\n"}, nil) // git describe for kiwi-parent (--skip)
	// kiwi-parent is skipped — no release calls for it
	addLibraryResponses(fr, "v2.5.0") // kiwi: git describe, mvn, changelog

	stages := makeStages(
		plan.Entry{Name: "kiwi-parent", Repo: "kiwiproject/kiwi-parent", Stage: 1, VersionPlan: mustPlan("kiwi-parent", "3.0.0-SNAPSHOT")},
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 2, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	opts := defaultOpts()
	opts.Skip = []string{"kiwi-parent"}

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "skip") {
		t.Errorf("expected 'skip' in output:\n%s", out)
	}
	if !strings.Contains(out, "3.0.0") {
		t.Errorf("expected version 3.0.0 in output:\n%s", out)
	}
	// 1 (git describe for skip) + 3 (kiwi release) = 4 calls
	if fr.CallCount() != 4 {
		t.Errorf("expected 4 runner calls, got %d", fr.CallCount())
	}
	// The skipped library's clone is never Prepared, so its HEAD can predate a
	// manual release; the version must be resolved from origin/main instead.
	describeArgs := strings.Join(fr.Calls[0].Args, " ")
	if describeArgs != "describe --tags --abbrev=0 origin/main" {
		t.Errorf("expected describe against origin/main, got: %s", describeArgs)
	}
}

func TestExecute_skipFailsWhenVersionNotOnCentral(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: "v3.0.0\n"}, nil) // git describe for kiwi-parent (--skip)

	stages := makeStages(
		plan.Entry{Name: "kiwi-parent", Repo: "kiwiproject/kiwi-parent", Stage: 1, VersionPlan: mustPlan("kiwi-parent", "3.0.0-SNAPSHOT")},
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 2, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	opts := defaultOpts()
	opts.Skip = []string{"kiwi-parent"}
	opts.Checker = &fakeCentral{notFound: true}

	err := release.Execute(&bytes.Buffer{}, stages, ws, fr, t.TempDir(), opts)
	if err == nil {
		t.Fatal("expected error when skipped version is not on Maven Central, got nil")
	}
	if !strings.Contains(err.Error(), `--skip "kiwi-parent": version 3.0.0 is not on Maven Central`) {
		t.Errorf("expected Central verification message in error: %v", err)
	}
	if !strings.Contains(err.Error(), "use plain --resume instead") {
		t.Errorf("expected recovery hint in error: %v", err)
	}
	// Verification failed before any release work: only the describe call ran.
	if fr.CallCount() != 1 {
		t.Errorf("expected 1 runner call (git describe), got %d", fr.CallCount())
	}
}

func TestExecute_skipVerificationTransientErrorIsDistinct(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: "v3.0.0\n"}, nil) // git describe for kiwi-parent (--skip)

	stages := makeStages(
		plan.Entry{Name: "kiwi-parent", Repo: "kiwiproject/kiwi-parent", Stage: 1, VersionPlan: mustPlan("kiwi-parent", "3.0.0-SNAPSHOT")},
	)

	opts := defaultOpts()
	opts.Skip = []string{"kiwi-parent"}
	opts.Checker = &fakeCentral{availableErr: errors.New("HTTP 503")}

	err := release.Execute(&bytes.Buffer{}, stages, ws, fr, t.TempDir(), opts)
	if err == nil {
		t.Fatal("expected error when Central check fails, got nil")
	}
	if !strings.Contains(err.Error(), "could not verify version 3.0.0 on Maven Central") {
		t.Errorf("expected could-not-verify message in error: %v", err)
	}
	if strings.Contains(err.Error(), "is not on Maven Central;") {
		t.Errorf("transient failure must not claim the version is absent: %v", err)
	}
}

func TestExecute_skipOutsideStagesIsIgnored(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.5.0") // kiwi: git describe, mvn, changelog

	// kiwi-parent was excluded by --only, so it is absent from stages; its
	// --skip entry must not be resolved or verified (the checker would fail).
	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	opts := defaultOpts()
	opts.Skip = []string{"kiwi-parent"}
	opts.Checker = &fakeCentral{notFound: true}

	if err := release.Execute(&bytes.Buffer{}, stages, ws, fr, t.TempDir(), opts); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Only kiwi's release calls ran; no describe for the ignored skip entry.
	if fr.CallCount() != 3 {
		t.Errorf("expected 3 runner calls (kiwi release only), got %d", fr.CallCount())
	}
}

func TestExecute_skippedVersionUsedInPOMUpdate(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	// kiwi-parent completed as 2.9.0, but plan would compute 3.0.0 from 3.0.0-SNAPSHOT
	addPOMUpdateResponses(fr)         // kiwi POM update (should use 2.9.0)
	addLibraryResponses(fr, "v2.5.0") // kiwi: git describe, mvn, changelog

	stages := makeStages(
		plan.Entry{Name: "kiwi-parent", Repo: "kiwiproject/kiwi-parent", Type: "parent-pom", Stage: 1, VersionPlan: mustPlan("kiwi-parent", "3.0.0-SNAPSHOT")},
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 2, DependsOn: []string{"kiwi-parent"}, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	opts := defaultOpts()
	opts.Completed = map[string]string{"kiwi-parent": "2.9.0"}

	release.Execute(&bytes.Buffer{}, stages, ws, fr, t.TempDir(), opts) //nolint:errcheck

	mvnVersionsCall := fr.Calls[0]
	versionArgs := strings.Join(mvnVersionsCall.Args, " ")
	if !strings.Contains(versionArgs, "-DparentVersion=2.9.0") {
		t.Errorf("expected -DparentVersion=2.9.0 in POM update args: %s", versionArgs)
	}
	if strings.Contains(versionArgs, "3.0.0") {
		t.Errorf("unexpected 3.0.0 in POM update args: %s", versionArgs)
	}
}

func TestExecute_completedLibraryGetsNoPOMUpdate(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	// No responses queued: any runner call (mvn, git, CI SHA lookup) would panic.
	fr := &runner.FakeRunner{}

	stages := makeStages(
		plan.Entry{Name: "kiwi-parent", Repo: "kiwiproject/kiwi-parent", Type: "parent-pom", Stage: 1, VersionPlan: mustPlan("kiwi-parent", "3.0.0-SNAPSHOT")},
		plan.Entry{Name: "kiwi-bom", Repo: "kiwiproject/kiwi-bom", Type: "bom", Stage: 2, DependsOn: []string{"kiwi-parent"}, VersionPlan: mustPlan("kiwi-bom", "3.3.5-SNAPSHOT")},
	)

	// The milestone for a completed library is already closed; looking it up
	// is what failed a resume before completed libraries were left alone.
	ic := &fakeIssueCreator{listErr: errors.New(`milestone "3.3.5" does not exist as an open milestone on kiwiproject/kiwi-bom; create it before releasing`)}
	opts := defaultOpts()
	opts.IssueCreator = ic
	opts.Completed = map[string]string{"kiwi-parent": "3.0.0", "kiwi-bom": "3.3.5"}

	var buf bytes.Buffer
	if err := release.Execute(&buf, stages, ws, fr, t.TempDir(), opts); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(buf.String(), "POM update") {
		t.Errorf("expected no POM update for a completed library, got:\n%s", buf.String())
	}
	if fr.CallCount() != 0 {
		t.Errorf("expected 0 runner calls, got %d", fr.CallCount())
	}
}

func TestExecute_skippedLibraryGetsNoPOMUpdate(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: "v3.3.5\n"}, nil) // git describe for kiwi-bom (--skip)
	addLibraryResponses(fr, "v2.9.0")                       // kiwi-parent release
	// kiwi-bom is skipped: no POM update, no release calls

	stages := makeStages(
		plan.Entry{Name: "kiwi-parent", Repo: "kiwiproject/kiwi-parent", Type: "parent-pom", Stage: 1, VersionPlan: mustPlan("kiwi-parent", "3.0.0-SNAPSHOT")},
		plan.Entry{Name: "kiwi-bom", Repo: "kiwiproject/kiwi-bom", Type: "bom", Stage: 2, DependsOn: []string{"kiwi-parent"}, VersionPlan: mustPlan("kiwi-bom", "3.3.5-SNAPSHOT")},
	)

	// A --skip'd library was released outside this run at a version the plan
	// does not know, so its milestone is not the plan-computed one.
	ic := &fakeIssueCreator{listErr: errors.New(`milestone "3.3.5" does not exist as an open milestone on kiwiproject/kiwi-bom; create it before releasing`)}
	opts := defaultOpts()
	opts.IssueCreator = ic
	opts.Skip = []string{"kiwi-bom"}

	var buf bytes.Buffer
	if err := release.Execute(&buf, stages, ws, fr, t.TempDir(), opts); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(buf.String(), "POM update") {
		t.Errorf("expected no POM update for a --skip'd library, got:\n%s", buf.String())
	}
	// 1 (git describe for --skip) + 3 (kiwi-parent release)
	if fr.CallCount() != 4 {
		t.Errorf("expected 4 runner calls, got %d", fr.CallCount())
	}
}

func TestExecute_ciVerificationPassesAfterPOMUpdate(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.9.0")                       // kiwi-parent: git describe, mvn, changelog
	addPOMUpdateResponses(fr)                               // kiwi POM update
	fr.AddResponse(&runner.Result{Stdout: "abc123\n"}, nil) // git rev-parse HEAD
	addLibraryResponses(fr, "v2.5.0")                       // kiwi: git describe, mvn, changelog

	stages := makeStages(
		plan.Entry{Name: "kiwi-parent", Repo: "kiwiproject/kiwi-parent", Stage: 1, VersionPlan: mustPlan("kiwi-parent", "3.0.0-SNAPSHOT")},
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 2, DependsOn: []string{"kiwi-parent"}, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	opts := defaultOpts()
	opts.CIChecker = &fakeCIChecker{}
	opts.CIMaxWait = time.Minute
	opts.CIPollInterval = time.Millisecond

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// 3 (kiwi-parent) + 5 (POM update) + 1 (git rev-parse) + 3 (kiwi) = 12
	if fr.CallCount() != 12 {
		t.Errorf("expected 12 runner calls, got %d", fr.CallCount())
	}
	out := buf.String()
	if !strings.Contains(out, "CI verify") {
		t.Errorf("expected 'CI verify' in output:\n%s", out)
	}
	if !strings.Contains(out, "CI passed") {
		t.Errorf("expected 'CI passed' in output:\n%s", out)
	}
}

func TestExecute_ciVerificationFailureHalts(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.9.0")                       // kiwi-parent: git describe, mvn, changelog
	addPOMUpdateResponses(fr)                               // kiwi POM update
	fr.AddResponse(&runner.Result{Stdout: "abc123\n"}, nil) // git rev-parse HEAD
	// kiwi release should NOT run after CI failure

	stages := makeStages(
		plan.Entry{Name: "kiwi-parent", Repo: "kiwiproject/kiwi-parent", Stage: 1, VersionPlan: mustPlan("kiwi-parent", "3.0.0-SNAPSHOT")},
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 2, DependsOn: []string{"kiwi-parent"}, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	opts := defaultOpts()
	opts.CIChecker = &fakeCIChecker{err: errors.New("CI failed: conclusion: failure")}
	opts.CIMaxWait = time.Minute
	opts.CIPollInterval = time.Millisecond

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), opts)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "CI verification") {
		t.Errorf("expected 'CI verification' in error: %v", err)
	}
	// The console and session.log say which library failed and why, since
	// Cobra's own final Error: line is on stderr and not in session.log.
	for _, want := range []string{"FAILED  CI verify kiwi\n", "error:  CI failed: conclusion: failure\n"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("expected %q in the output, got:\n%s", want, buf.String())
		}
	}
	// 3 (kiwi-parent) + 5 (POM update) + 1 (git rev-parse HEAD) = 9 calls; kiwi release never starts
	if fr.CallCount() != 9 {
		t.Errorf("expected 9 runner calls, got %d", fr.CallCount())
	}
}

func TestExecute_createsDependencyBumpIssues(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.9.0") // kiwi-parent release
	addPOMUpdateResponses(fr)         // kiwi POM update
	addLibraryResponses(fr, "v2.5.0") // kiwi release

	stages := makeStages(
		plan.Entry{Name: "kiwi-parent", Repo: "kiwiproject/kiwi-parent", Stage: 1, VersionPlan: mustPlan("kiwi-parent", "3.0.0-SNAPSHOT")},
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 2, DependsOn: []string{"kiwi-parent"}, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	ic := &fakeIssueCreator{}
	opts := defaultOpts()
	opts.IssueCreator = ic
	opts.DependencyBumpIssueLabel = "dependencies"

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(ic.created) != 1 {
		t.Fatalf("expected 1 issue created, got %d: %+v", len(ic.created), ic.created)
	}
	got := ic.created[0]
	if got.repo != "kiwiproject/kiwi" || got.title != "chore(deps): bump org.kiwiproject:kiwi-parent to 3.0.0" ||
		got.label != "dependencies" || got.milestone != "2.5.1" {
		t.Errorf("unexpected created issue: %+v", got)
	}

	commitCall := fr.Calls[6] // 3 (kiwi-parent) + mvn versions + git status + git add = index 6
	if commitCall.Command != "git" || commitCall.Args[0] != "commit" {
		t.Fatalf("expected git commit call at index 6, got %+v", commitCall)
	}
	msg := commitCall.Args[2]
	if !strings.Contains(msg, "Closes #1\n") {
		t.Errorf("expected 'Closes #1' in commit message:\n%s", msg)
	}
}

// writeDownstreamPOM puts a pom.xml where ws.RepoDir(name) will find it.
func writeDownstreamPOM(t *testing.T, wsDir, name, content string) {
	t.Helper()
	repoDir := filepath.Join(wsDir, name)
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "pom.xml"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestExecute_dependencyBumpIssueTitleHasPreviousParentVersion(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})
	writeDownstreamPOM(t, dir, "kiwi", `<project>
  <parent><groupId>org.kiwiproject</groupId><artifactId>kiwi-parent</artifactId><version>2.9.5</version></parent>
  <version>2.5.1-SNAPSHOT</version>
</project>`)

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.9.0")
	addPOMUpdateResponses(fr)
	addLibraryResponses(fr, "v2.5.0")

	stages := makeStages(
		plan.Entry{Name: "kiwi-parent", Repo: "kiwiproject/kiwi-parent", Type: "parent-pom", Stage: 1, VersionPlan: mustPlan("kiwi-parent", "3.0.0-SNAPSHOT")},
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 2, DependsOn: []string{"kiwi-parent"}, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	ic := &fakeIssueCreator{}
	opts := defaultOpts()
	opts.IssueCreator = ic
	opts.DependencyBumpIssueLabel = "dependencies"

	if err := release.Execute(&bytes.Buffer{}, stages, ws, fr, t.TempDir(), opts); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(ic.created) != 1 {
		t.Fatalf("expected 1 issue created, got %+v", ic.created)
	}
	want := "chore(deps): bump org.kiwiproject:kiwi-parent from 2.9.5 to 3.0.0"
	if ic.created[0].title != want {
		t.Errorf("title = %q, want %q", ic.created[0].title, want)
	}
}

func TestExecute_dependencyBumpIssueTitleHasPreviousPropertyVersion(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})
	writeDownstreamPOM(t, dir, "kiwi", `<project>
  <parent><groupId>org.kiwiproject</groupId><artifactId>kiwi-parent</artifactId><version>3.0.0</version></parent>
  <version>2.5.1-SNAPSHOT</version>
  <properties><kiwi-bom.version>3.3.4</kiwi-bom.version></properties>
</project>`)

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v3.3.4")
	addPOMUpdateResponses(fr)
	addLibraryResponses(fr, "v2.5.0")

	stages := makeStages(
		plan.Entry{Name: "kiwi-bom", Repo: "kiwiproject/kiwi-bom", Type: "bom", Stage: 1, VersionPlan: mustPlan("kiwi-bom", "3.3.5-SNAPSHOT")},
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 2, DependsOn: []string{"kiwi-bom"}, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	ic := &fakeIssueCreator{}
	opts := defaultOpts()
	opts.IssueCreator = ic
	opts.DependencyBumpIssueLabel = "dependencies"

	if err := release.Execute(&bytes.Buffer{}, stages, ws, fr, t.TempDir(), opts); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(ic.created) != 1 {
		t.Fatalf("expected 1 issue created, got %+v", ic.created)
	}
	want := "chore(deps): bump org.kiwiproject:kiwi-bom from 3.3.4 to 3.3.5"
	if ic.created[0].title != want {
		t.Errorf("title = %q, want %q", ic.created[0].title, want)
	}
}

// A POM whose property is missing must not fail the release over an issue
// title: the title just drops the "from" part and the log says why.
func TestExecute_dependencyBumpIssueTitleWithoutPreviousVersion(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})
	writeDownstreamPOM(t, dir, "kiwi", `<project><version>2.5.1-SNAPSHOT</version><properties/></project>`)

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v3.3.4")
	addPOMUpdateResponses(fr)
	addLibraryResponses(fr, "v2.5.0")

	stages := makeStages(
		plan.Entry{Name: "kiwi-bom", Repo: "kiwiproject/kiwi-bom", Type: "bom", Stage: 1, VersionPlan: mustPlan("kiwi-bom", "3.3.5-SNAPSHOT")},
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 2, DependsOn: []string{"kiwi-bom"}, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	ic := &fakeIssueCreator{}
	opts := defaultOpts()
	opts.IssueCreator = ic
	opts.DependencyBumpIssueLabel = "dependencies"

	logBaseDir := t.TempDir()
	if err := release.Execute(&bytes.Buffer{}, stages, ws, fr, logBaseDir, opts); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "chore(deps): bump org.kiwiproject:kiwi-bom to 3.3.5"
	if len(ic.created) != 1 || ic.created[0].title != want {
		t.Fatalf("expected one issue titled %q, got %+v", want, ic.created)
	}
	logs, _ := filepath.Glob(filepath.Join(logBaseDir, "*", "kiwi-pom-update.log"))
	if len(logs) != 1 {
		t.Fatalf("expected one kiwi-pom-update.log, got %v", logs)
	}
	logData, err := os.ReadFile(logs[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logData), "previous version of kiwi-bom") {
		t.Errorf("expected a note about the unknown previous version in the log:\n%s", logData)
	}
}

// bumpIssueTitleForBOMProperty releases kiwi-bom 3.3.5 and returns the title of
// the issue created for the downstream kiwi POM, whose kiwi-bom.version
// property holds propertyValue verbatim.
func bumpIssueTitleForBOMProperty(t *testing.T, propertyValue string) string {
	t.Helper()
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})
	writeDownstreamPOM(t, dir, "kiwi", "<project><version>2.5.1-SNAPSHOT</version><properties><kiwi-bom.version>"+propertyValue+"</kiwi-bom.version></properties></project>")

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v3.3.4")
	addPOMUpdateResponses(fr)
	addLibraryResponses(fr, "v2.5.0")

	stages := makeStages(
		plan.Entry{Name: "kiwi-bom", Repo: "kiwiproject/kiwi-bom", Type: "bom", Stage: 1, VersionPlan: mustPlan("kiwi-bom", "3.3.5-SNAPSHOT")},
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 2, DependsOn: []string{"kiwi-bom"}, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)
	ic := &fakeIssueCreator{}
	opts := defaultOpts()
	opts.IssueCreator = ic
	opts.DependencyBumpIssueLabel = "dependencies"

	if err := release.Execute(&bytes.Buffer{}, stages, ws, fr, t.TempDir(), opts); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(ic.created) != 1 {
		t.Fatalf("expected 1 issue created, got %+v", ic.created)
	}
	return ic.created[0].title
}

func TestExecute_dependencyBumpIssueTitlePreviousVersionEdgeCases(t *testing.T) {
	const noFrom = "chore(deps): bump org.kiwiproject:kiwi-bom to 3.3.5"
	tests := []struct {
		name          string
		propertyValue string
		want          string
	}{
		{"whitespace around the value is trimmed", "\n    3.3.4\n  ", "chore(deps): bump org.kiwiproject:kiwi-bom from 3.3.4 to 3.3.5"},
		{"a property placeholder is not a version", "${other.version}", noFrom},
		{"an already-current version has no from", "3.3.5", noFrom},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := bumpIssueTitleForBOMProperty(t, tt.propertyValue); got != tt.want {
				t.Errorf("title = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestExecute_dependencyBumpIssueDedupReusesExisting(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.9.0")
	addPOMUpdateResponses(fr)
	addLibraryResponses(fr, "v2.5.0")

	stages := makeStages(
		plan.Entry{Name: "kiwi-parent", Repo: "kiwiproject/kiwi-parent", Stage: 1, VersionPlan: mustPlan("kiwi-parent", "3.0.0-SNAPSHOT")},
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 2, DependsOn: []string{"kiwi-parent"}, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	ic := &fakeIssueCreator{existing: map[string]int{"chore(deps): bump org.kiwiproject:kiwi-parent to 3.0.0": 501}}
	opts := defaultOpts()
	opts.IssueCreator = ic
	opts.DependencyBumpIssueLabel = "dependencies"

	logBaseDir := t.TempDir()
	if err := release.Execute(&bytes.Buffer{}, stages, ws, fr, logBaseDir, opts); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(ic.created) != 0 {
		t.Errorf("expected no issues created (reused existing), got %+v", ic.created)
	}
	// "issue already exists" is logged to the per-library POM-update log file,
	// not the top-level narrative writer.
	entries, err := os.ReadDir(logBaseDir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("reading logBaseDir: %v", err)
	}
	logData, err := os.ReadFile(filepath.Join(logBaseDir, entries[0].Name(), "kiwi-pom-update.log"))
	if err != nil {
		t.Fatalf("reading kiwi-pom-update.log: %v", err)
	}
	if !strings.Contains(string(logData), "issue already exists") {
		t.Errorf("expected 'issue already exists' log line in kiwi-pom-update.log:\n%s", logData)
	}
	commitCall := fr.Calls[6]
	msg := commitCall.Args[2]
	if !strings.Contains(msg, "Closes #501\n") {
		t.Errorf("expected 'Closes #501' (reused number) in commit message:\n%s", msg)
	}
}

func TestExecute_dependencyBumpIssuesDisabledLeavesCommitMessageUnchanged(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.9.0")
	addPOMUpdateResponses(fr)
	addLibraryResponses(fr, "v2.5.0")

	stages := makeStages(
		plan.Entry{Name: "kiwi-parent", Repo: "kiwiproject/kiwi-parent", Stage: 1, VersionPlan: mustPlan("kiwi-parent", "3.0.0-SNAPSHOT")},
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 2, DependsOn: []string{"kiwi-parent"}, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	// defaultOpts leaves IssueCreator nil — the feature is off.
	err := release.Execute(&bytes.Buffer{}, stages, ws, fr, t.TempDir(), defaultOpts())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	commitCall := fr.Calls[6]
	msg := commitCall.Args[2]
	if strings.Contains(msg, "Closes #") {
		t.Errorf("expected no 'Closes #' in commit message with IssueCreator disabled:\n%s", msg)
	}
}

func TestExecute_missingMilestoneFailsPOMUpdate(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.9.0")                           // kiwi-parent release succeeds
	fr.AddResponse(&runner.Result{}, nil)                       // mvn versions
	fr.AddResponse(&runner.Result{Stdout: " M pom.xml\n"}, nil) // git status --porcelain: a change to commit
	fr.AddResponse(&runner.Result{}, nil)                       // git restore . (restore)

	stages := makeStages(
		plan.Entry{Name: "kiwi-parent", Repo: "kiwiproject/kiwi-parent", Stage: 1, VersionPlan: mustPlan("kiwi-parent", "3.0.0-SNAPSHOT")},
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 2, DependsOn: []string{"kiwi-parent"}, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	ic := &fakeIssueCreator{listErr: errors.New(`milestone "2.5.1" does not exist as an open milestone on kiwiproject/kiwi; create it before releasing`)}
	opts := defaultOpts()
	opts.IssueCreator = ic

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), opts)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "does not exist as an open milestone") {
		t.Errorf("expected milestone error, got: %v", err)
	}
	// The failed stage still ends with its timing line, under its header.
	header := strings.Index(buf.String(), "Stage 2 of 2: kiwi\n")
	took := strings.Index(buf.String(), "Stage 2 took ")
	if header < 0 || took < header {
		t.Errorf("expected the Stage 2 header followed by its timing line:\n%s", buf.String())
	}
	// 3 (kiwi-parent) + mvn versions + git status + git restore: the
	// milestone is only looked up once there is a change to commit, and the
	// change is then discarded so the workspace is left clean. Nothing is
	// added, committed or pushed.
	if fr.CallCount() != 6 {
		t.Fatalf("expected 6 runner calls, got %d", fr.CallCount())
	}
	restore := fr.Calls[5]
	if restore.Command != "git" || strings.Join(restore.Args, " ") != "restore ." {
		t.Errorf("expected the working copy to be restored with git restore ., got %s %v", restore.Command, restore.Args)
	}
	if len(ic.created) != 0 {
		t.Errorf("expected no issues created, got %d", len(ic.created))
	}
}

// If discarding mvn's edits fails, the error says so next to the milestone
// error, so the user is told the workspace is dirty without reading the log.
func TestExecute_missingMilestoneReportsFailedRestore(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.9.0")                           // kiwi-parent release succeeds
	fr.AddResponse(&runner.Result{}, nil)                       // mvn versions
	fr.AddResponse(&runner.Result{Stdout: " M pom.xml\n"}, nil) // git status --porcelain
	fr.AddResponse(nil, errors.New("exit status 1"))            // git restore . fails

	stages := makeStages(
		plan.Entry{Name: "kiwi-parent", Repo: "kiwiproject/kiwi-parent", Stage: 1, VersionPlan: mustPlan("kiwi-parent", "3.0.0-SNAPSHOT")},
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 2, DependsOn: []string{"kiwi-parent"}, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	opts := defaultOpts()
	opts.IssueCreator = &fakeIssueCreator{listErr: errors.New(`milestone "2.5.1" does not exist as an open milestone on kiwiproject/kiwi; create it before releasing`)}

	err := release.Execute(&bytes.Buffer{}, stages, ws, fr, t.TempDir(), opts)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	for _, want := range []string{"does not exist as an open milestone", "working copy could not be restored", "git restore ."} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("expected %q in the error, got: %v", want, err)
		}
	}
}

// A library released earlier in the run but not recorded as completed (the run
// was stopped while it waited for Maven Central) already has the dependency
// versions it would be bumped to, so its POM update has nothing to commit. Its
// next milestone does not exist yet, because the changelog step creates it, so
// looking it up would fail a --resume before anything is released (#147).
func TestExecute_releasedLibraryNotRecordedNeedsNoMilestoneLookup(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.9.0")               // kiwi-parent release
	fr.AddResponse(&runner.Result{}, nil)           // mvn versions: already at the released versions
	fr.AddResponse(&runner.Result{Stdout: ""}, nil) // git status --porcelain: nothing to commit
	addLibraryResponses(fr, "v2.5.0")               // kiwi release

	stages := makeStages(
		plan.Entry{Name: "kiwi-parent", Repo: "kiwiproject/kiwi-parent", Stage: 1, VersionPlan: mustPlan("kiwi-parent", "3.0.0-SNAPSHOT")},
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 2, DependsOn: []string{"kiwi-parent"}, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	ic := &fakeIssueCreator{listErr: errors.New(`milestone "2.5.1" does not exist as an open milestone on kiwiproject/kiwi; create it before releasing`)}
	opts := defaultOpts()
	opts.IssueCreator = ic

	var buf bytes.Buffer
	if err := release.Execute(&buf, stages, ws, fr, t.TempDir(), opts); err != nil {
		t.Fatalf("unexpected error: %v\n%s", err, buf.String())
	}
	// 3 (kiwi-parent) + 2 (mvn versions + git status, no commit) + 3 (kiwi)
	if fr.CallCount() != 8 {
		t.Errorf("expected 8 runner calls (no add/commit/push/restore), got %d", fr.CallCount())
	}
	if len(ic.created) != 0 {
		t.Errorf("expected no issues created, got %d", len(ic.created))
	}
}

func TestExecute_changelogSummaryPassedToScript(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.5.0")

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	opts := defaultOpts()
	opts.ChangelogSummaries = map[string]string{"kiwi": "This is a major release with breaking API changes."}

	release.Execute(&bytes.Buffer{}, stages, ws, fr, t.TempDir(), opts) //nolint:errcheck

	changelogCall := fr.Calls[2] // git describe, mvn, changelog
	args := strings.Join(changelogCall.Args, " ")
	if !strings.Contains(args, "--summary This is a major release with breaking API changes.") {
		t.Errorf("expected --summary in changelog args: %s", args)
	}
}

func TestExecute_changelogSummaryFilePassedToScript(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.5.0")

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	opts := defaultOpts()
	opts.ChangelogSummaryFiles = map[string]string{"kiwi": "/tmp/kiwi-summary.txt"}

	release.Execute(&bytes.Buffer{}, stages, ws, fr, t.TempDir(), opts) //nolint:errcheck

	changelogCall := fr.Calls[2]
	args := strings.Join(changelogCall.Args, " ")
	if !strings.Contains(args, "--summary-file /tmp/kiwi-summary.txt") {
		t.Errorf("expected --summary-file in changelog args: %s", args)
	}
}

func TestExecute_changelogSummaryNotPassedForOtherLibrary(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.5.0")

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	opts := defaultOpts()
	opts.ChangelogSummaries = map[string]string{"kiwi-test": "summary for a different library"}

	release.Execute(&bytes.Buffer{}, stages, ws, fr, t.TempDir(), opts) //nolint:errcheck

	changelogCall := fr.Calls[2]
	args := strings.Join(changelogCall.Args, " ")
	if strings.Contains(args, "--summary") {
		t.Errorf("expected no --summary in changelog args for unmatched library: %s", args)
	}
}

func TestExecute_verifyChangelogArgs(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.5.0")

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	release.Execute(&bytes.Buffer{}, stages, ws, fr, t.TempDir(), defaultOpts()) //nolint:errcheck

	changelogCall := fr.Calls[2] // Calls[0]=git describe, Calls[1]=mvn
	if changelogCall.Command != ".generate-kiwi-changelog" {
		t.Errorf("expected .generate-kiwi-changelog, got: %s", changelogCall.Command)
	}
	args := strings.Join(changelogCall.Args, " ")
	for _, want := range []string{
		"--repository kiwiproject/kiwi",
		"--previous-rev 2.5.0",
		"--revision 2.5.1",
		"--output-type GITHUB",
		"--close-milestone",
		"--create-next-milestone 2.5.2",
		"--add-v-prefix-to-revisions",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("expected %q in changelog args: %s", want, args)
		}
	}
}

func TestExecute_pomUpdateSkippedWhenAlreadyUpToDate(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.9.0")               // kiwi-parent release
	fr.AddResponse(&runner.Result{}, nil)           // mvn versions:use-dep-version (no-op)
	fr.AddResponse(&runner.Result{Stdout: ""}, nil) // git status --porcelain: no changes
	// git add/commit/push must NOT run
	addLibraryResponses(fr, "v2.5.0") // kiwi release

	stages := makeStages(
		plan.Entry{Name: "kiwi-parent", Repo: "kiwiproject/kiwi-parent", Stage: 1, VersionPlan: mustPlan("kiwi-parent", "3.0.0-SNAPSHOT")},
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 2, DependsOn: []string{"kiwi-parent"}, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), defaultOpts())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// 3 (kiwi-parent) + 2 (mvn versions + git status, no commit) + 3 (kiwi) = 8
	if fr.CallCount() != 8 {
		t.Errorf("expected 8 runner calls (no add/commit/push), got %d", fr.CallCount())
	}
}

func TestExecute_autoSkipUnchangedLibrary(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	// git log --oneline --no-decorate -2: both commits are maven-release-plugin commits
	fr.AddResponse(&runner.Result{Stdout: "abc1234 [maven-release-plugin] prepare for next development iteration\ndef5678 [maven-release-plugin] prepare release v2.5.0\n"}, nil)
	// git tag --points-at def5678: confirms the release commit is tagged
	fr.AddResponse(&runner.Result{Stdout: "v2.5.0\n"}, nil)
	// gh api release-by-tag: GitHub release exists, changelog already ran
	fr.AddResponse(&runner.Result{Stdout: "{}"}, nil)

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	opts := defaultOpts()
	opts.SkipUnchanged = true

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// git log + git tag --points-at + gh api release check; mvn was never invoked.
	if fr.CallCount() != 3 {
		t.Errorf("expected 3 runner calls (git log, git tag, gh api), got %d", fr.CallCount())
	}
	out := buf.String()
	if !strings.Contains(out, "skip") {
		t.Errorf("expected 'skip' in output:\n%s", out)
	}
	if !strings.Contains(out, "kiwi") {
		t.Errorf("expected library name in output:\n%s", out)
	}
	if !strings.Contains(out, "2.5.0") {
		t.Errorf("expected detected version 2.5.0 in output:\n%s", out)
	}
}

func TestExecute_autoSkipNotTriggeredWhenDisabled(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	// No git log call; library releases normally.
	addLibraryResponses(fr, "v2.5.0")

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	// SkipUnchanged defaults to false — auto-skip disabled.
	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), defaultOpts())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if fr.CallCount() != 3 {
		t.Errorf("expected 3 runner calls (git describe, mvn, changelog), got %d", fr.CallCount())
	}
	out := buf.String()
	if !strings.Contains(out, "done") {
		t.Errorf("expected 'done' in output (library should have released):\n%s", out)
	}
}

func TestExecute_autoSkipNotTriggeredWhenChangesExist(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	// git log: most recent commit is NOT a maven-release-plugin commit.
	fr.AddResponse(&runner.Result{Stdout: "abc1234 feat: add new feature\ndef5678 [maven-release-plugin] prepare release v2.5.0\n"}, nil)
	addLibraryResponses(fr, "v2.5.0") // git describe, mvn, changelog

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	opts := defaultOpts()
	opts.SkipUnchanged = true

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// git log + git describe + mvn + changelog = 4 calls
	if fr.CallCount() != 4 {
		t.Errorf("expected 4 runner calls (git log, git describe, mvn, changelog), got %d", fr.CallCount())
	}
	out := buf.String()
	if !strings.Contains(out, "done") {
		t.Errorf("expected 'done' in output (library should have released):\n%s", out)
	}
}

func TestExecute_autoSkipVersionExtractedFromCommitMessage(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: "abc1234 [maven-release-plugin] prepare for next development iteration\ndef5678 [maven-release-plugin] prepare release v3.1.4\n"}, nil)
	fr.AddResponse(&runner.Result{Stdout: "v3.1.4\n"}, nil) // git tag --points-at
	fr.AddResponse(&runner.Result{Stdout: "{}"}, nil)       // gh api: release exists

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "3.1.5-SNAPSHOT")},
	)

	opts := defaultOpts()
	opts.SkipUnchanged = true

	var buf bytes.Buffer
	if err := release.Execute(&buf, stages, ws, fr, t.TempDir(), opts); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(buf.String(), "3.1.4") {
		t.Errorf("expected version 3.1.4 extracted from commit message, got:\n%s", buf.String())
	}
}

func TestExecute_autoSkipNotTriggeredWhenNoTag(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	// Commit messages match but the release commit has no version tag.
	fr.AddResponse(&runner.Result{Stdout: "abc1234 [maven-release-plugin] prepare for next development iteration\ndef5678 [maven-release-plugin] prepare release v2.5.0\n"}, nil)
	fr.AddResponse(&runner.Result{Stdout: ""}, nil) // git tag --points-at: empty — no tag
	addLibraryResponses(fr, "v2.5.0")               // library releases normally

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	opts := defaultOpts()
	opts.SkipUnchanged = true

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	out := buf.String()
	if strings.Contains(out, "skip") {
		t.Errorf("library should not be skipped when release commit has no tag:\n%s", out)
	}
	if !strings.Contains(out, "done") {
		t.Errorf("expected library to be released:\n%s", out)
	}
	// git log + git tag + git describe + mvn + changelog = 5
	if fr.CallCount() != 5 {
		t.Errorf("expected 5 runner calls, got %d", fr.CallCount())
	}
}

func TestExecute_autoSkipOneOfTwoLibrariesInStage(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	// kiwi: unchanged — git log matches, tag confirmed, GitHub release exists
	fr.AddResponse(&runner.Result{Stdout: "abc1234 [maven-release-plugin] prepare for next development iteration\ndef5678 [maven-release-plugin] prepare release v2.5.0\n"}, nil)
	fr.AddResponse(&runner.Result{Stdout: "v2.5.0\n"}, nil) // git tag --points-at
	fr.AddResponse(&runner.Result{Stdout: "{}"}, nil)       // gh api: release exists
	// kiwi-test: has changes (first commit is not maven-release-plugin), releases normally
	fr.AddResponse(&runner.Result{Stdout: "abc1234 feat: new tests\ndef5678 [maven-release-plugin] prepare release v3.0.0\n"}, nil)
	addLibraryResponses(fr, "v3.0.0") // kiwi-test: git describe, mvn, changelog

	// kiwi in stage 1, kiwi-test in stage 2: stages run sequentially so the
	// FakeRunner's ordered response queue is consumed in a deterministic order.
	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
		plan.Entry{Name: "kiwi-test", Repo: "kiwiproject/kiwi-test", Stage: 2, VersionPlan: mustPlan("kiwi-test", "3.0.1-SNAPSHOT")},
	)

	opts := defaultOpts()
	opts.SkipUnchanged = true

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "skip") || !strings.Contains(out, "kiwi") {
		t.Errorf("expected kiwi to be skipped:\n%s", out)
	}
	if !strings.Contains(out, "done") || !strings.Contains(out, "kiwi-test") {
		t.Errorf("expected kiwi-test to be released:\n%s", out)
	}
	// kiwi: git log + git tag + gh api (3); kiwi-test: git log + git describe + mvn + changelog (4) = 7
	if fr.CallCount() != 7 {
		t.Errorf("expected 7 runner calls, got %d", fr.CallCount())
	}
}

func TestExecute_autoSkipVerifiesCentralAvailability(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: "abc1234 [maven-release-plugin] prepare for next development iteration\ndef5678 [maven-release-plugin] prepare release v2.5.0\n"}, nil)
	fr.AddResponse(&runner.Result{Stdout: "v2.5.0\n"}, nil) // git tag --points-at
	// No gh api response: the Central failure must halt before the release check.

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	opts := defaultOpts()
	opts.SkipUnchanged = true
	opts.Checker = &fakeCentral{err: errors.New("kiwi 2.5.0 not available in Maven Central after 1m0s")}

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), opts)
	if err == nil {
		t.Fatal("expected error when Central check fails for auto-skipped library, got nil")
	}
	if fr.CallCount() != 2 {
		t.Errorf("expected 2 runner calls (git log, git tag), got %d", fr.CallCount())
	}
	if !strings.Contains(buf.String(), "FAILED") {
		t.Errorf("expected FAILED in output:\n%s", buf.String())
	}
	// The recovery-path timeout must offer both recoveries — slow publication
	// (resume again) and never-deployed (manual deploy) — plus the artifact
	// URL that distinguishes them, and the error must reach the console.
	out := buf.String()
	if !strings.Contains(out, "https://repo1.maven.org/maven2/org/kiwiproject/kiwi/2.5.0/") {
		t.Errorf("expected artifact URL in output:\n%s", out)
	}
	if !strings.Contains(out, "run release --resume again") {
		t.Errorf("expected retry guidance in output:\n%s", out)
	}
	if !strings.Contains(out, "deploy v2.5.0 manually from its tag") {
		t.Errorf("expected manual-deploy guidance in output:\n%s", out)
	}
}

func TestExecute_autoSkipRunsChangelogWhenGitHubReleaseMissing(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: "abc1234 [maven-release-plugin] prepare for next development iteration\ndef5678 [maven-release-plugin] prepare release v2.5.0\n"}, nil)
	fr.AddResponse(&runner.Result{Stdout: "v2.5.0\n"}, nil) // git tag --points-at
	// gh api release-by-tag: 404 — the previous run died before the changelog step
	fr.AddResponse(&runner.Result{Stderr: "gh: Not Found (HTTP 404)"}, errors.New("exit status 1"))
	fr.AddResponse(&runner.Result{Stdout: "v2.4.0\n"}, nil) // git describe v2.5.0^
	fr.AddResponse(&runner.Result{}, nil)                   // changelog

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	opts := defaultOpts()
	opts.SkipUnchanged = true

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if fr.CallCount() != 5 {
		t.Errorf("expected 5 runner calls, got %d", fr.CallCount())
	}
	changelogCall := fr.Calls[4]
	if changelogCall.Command != ".generate-kiwi-changelog" {
		t.Errorf("expected changelog script call, got %s", changelogCall.Command)
	}
	args := strings.Join(changelogCall.Args, " ")
	for _, want := range []string{
		"--previous-rev 2.4.0",
		"--revision 2.5.0",
		"--create-next-milestone 2.5.1",
		"--close-milestone",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("expected %q in changelog args: %s", want, args)
		}
	}
	if !strings.Contains(buf.String(), "skip") {
		t.Errorf("expected 'skip' in output:\n%s", buf.String())
	}
}

func TestExecute_autoSkipChangelogFailureHalts(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: "abc1234 [maven-release-plugin] prepare for next development iteration\ndef5678 [maven-release-plugin] prepare release v2.5.0\n"}, nil)
	fr.AddResponse(&runner.Result{Stdout: "v2.5.0\n"}, nil) // git tag --points-at
	fr.AddResponse(&runner.Result{Stderr: "gh: Not Found (HTTP 404)"}, errors.New("exit status 1"))
	fr.AddResponse(&runner.Result{Stdout: "v2.4.0\n"}, nil) // git describe v2.5.0^
	fr.AddResponse(nil, errors.New("milestone API error"))  // changelog fails
	fr.AddResponse(&runner.Result{}, nil)                   // gh api release-by-tag: release exists, so no retry

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	opts := defaultOpts()
	opts.SkipUnchanged = true

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), opts)
	if err == nil {
		t.Fatal("expected error when recovery changelog fails, got nil")
	}
	if !strings.Contains(buf.String(), "FAILED") {
		t.Errorf("expected FAILED in output:\n%s", buf.String())
	}
}

func TestExecute_autoSkipGitHubReleaseCheckErrorHalts(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: "abc1234 [maven-release-plugin] prepare for next development iteration\ndef5678 [maven-release-plugin] prepare release v2.5.0\n"}, nil)
	fr.AddResponse(&runner.Result{Stdout: "v2.5.0\n"}, nil) // git tag --points-at
	// gh api fails with something other than 404: must halt, not guess
	fr.AddResponse(&runner.Result{Stderr: "gh: error connecting to api.github.com"}, errors.New("exit status 1"))

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	opts := defaultOpts()
	opts.SkipUnchanged = true

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), opts)
	if err == nil {
		t.Fatal("expected error when GitHub release check fails, got nil")
	}
	if fr.CallCount() != 3 {
		t.Errorf("expected 3 runner calls, got %d", fr.CallCount())
	}
}

// A 404 elsewhere in gh's output (here a request id inside a 502) is not the
// release being missing, so the check must halt instead of running the changelog.
func TestExecute_autoSkipReleaseCheckIgnoresUnrelated404(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: "abc1234 [maven-release-plugin] prepare for next development iteration\ndef5678 [maven-release-plugin] prepare release v2.5.0\n"}, nil)
	fr.AddResponse(&runner.Result{Stdout: "v2.5.0\n"}, nil) // git tag --points-at
	fr.AddResponse(&runner.Result{Stderr: "gh: Bad Gateway (HTTP 502) request 4040A1B2"}, errors.New("exit status 1"))

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	opts := defaultOpts()
	opts.SkipUnchanged = true

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), opts)
	if err == nil {
		t.Fatal("expected error when the GitHub release check fails, got nil")
	}
	if !strings.Contains(buf.String(), "checking GitHub release for v2.5.0") {
		t.Errorf("expected the release check to be the failure:\n%s", buf.String())
	}
	if fr.CallCount() != 3 {
		t.Errorf("expected 3 runner calls and no changelog run, got %d", fr.CallCount())
	}
}

func TestExecute_firstReleaseCreatesSyntheticBaselineTag(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	// git describe: no tags — this is the library's first release
	fr.AddResponse(nil, errors.New("fatal: No names found, cannot describe anything."))
	fr.AddResponse(&runner.Result{Stdout: "abc123def456\n"}, nil) // git rev-list --max-parents=0
	fr.AddResponse(&runner.Result{}, nil)                         // git tag -a v0.0.0
	fr.AddResponse(&runner.Result{}, nil)                         // git push origin v0.0.0
	fr.AddResponse(&runner.Result{}, nil)                         // mvn
	fr.AddResponse(&runner.Result{}, nil)                         // changelog

	stages := makeStages(
		plan.Entry{Name: "kiwi-new", Repo: "kiwiproject/kiwi-new", Stage: 1, VersionPlan: mustPlan("kiwi-new", "0.5.0-SNAPSHOT")},
	)

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), defaultOpts())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if fr.CallCount() != 6 {
		t.Fatalf("expected 6 runner calls, got %d", fr.CallCount())
	}

	tagCall := strings.Join(fr.Calls[2].Args, " ")
	if !strings.Contains(tagCall, "tag -a v0.0.0 abc123def456") {
		t.Errorf("expected annotated v0.0.0 tag at root commit, got: %s", tagCall)
	}
	pushCall := strings.Join(fr.Calls[3].Args, " ")
	if !strings.Contains(pushCall, "push origin v0.0.0") {
		t.Errorf("expected push of v0.0.0, got: %s", pushCall)
	}
	changelogCall := strings.Join(fr.Calls[5].Args, " ")
	for _, want := range []string{
		"--previous-rev 0.0.0",
		"--revision 0.5.0",
		"--add-v-prefix-to-revisions",
	} {
		if !strings.Contains(changelogCall, want) {
			t.Errorf("expected %q in changelog args: %s", want, changelogCall)
		}
	}
	if !strings.Contains(buf.String(), "done") {
		t.Errorf("expected 'done' in output:\n%s", buf.String())
	}
}

func TestExecute_skipRejectsSyntheticBaselineTag(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	// git describe for --skip resolution: only the synthetic baseline exists
	fr.AddResponse(&runner.Result{Stdout: "v0.0.0\n"}, nil)

	stages := makeStages(
		plan.Entry{Name: "kiwi-new", Repo: "kiwiproject/kiwi-new", Stage: 1, VersionPlan: mustPlan("kiwi-new", "0.5.0-SNAPSHOT")},
	)

	opts := defaultOpts()
	opts.Skip = []string{"kiwi-new"}

	err := release.Execute(&bytes.Buffer{}, stages, ws, fr, t.TempDir(), opts)
	if err == nil {
		t.Fatal("expected error when --skip resolves to the synthetic baseline tag, got nil")
	}
	if !strings.Contains(err.Error(), "never been released") {
		t.Errorf("expected synthetic baseline error, got: %v", err)
	}
}

func TestExecute_firstReleaseRootCommitLookupFailureHalts(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	fr.AddResponse(nil, errors.New("fatal: No names found, cannot describe anything."))
	fr.AddResponse(nil, errors.New("fatal: bad revision"))

	stages := makeStages(
		plan.Entry{Name: "kiwi-new", Repo: "kiwiproject/kiwi-new", Stage: 1, VersionPlan: mustPlan("kiwi-new", "0.5.0-SNAPSHOT")},
	)

	var buf bytes.Buffer
	err := release.Execute(&buf, stages, ws, fr, t.TempDir(), defaultOpts())
	if err == nil {
		t.Fatal("expected error when root commit lookup fails, got nil")
	}
	if !strings.Contains(buf.String(), "FAILED") {
		t.Errorf("expected FAILED in output:\n%s", buf.String())
	}
}

func TestExecute_sessionLogCreated(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.5.0")

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	logBaseDir := t.TempDir()
	if err := release.Execute(&bytes.Buffer{}, stages, ws, fr, logBaseDir, defaultOpts()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	entries, err := os.ReadDir(logBaseDir)
	if err != nil {
		t.Fatalf("reading logBaseDir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 run directory, got %d", len(entries))
	}
	sessionLog := filepath.Join(logBaseDir, entries[0].Name(), "session.log")
	if _, err := os.Stat(sessionLog); err != nil {
		t.Errorf("expected session.log to exist: %v", err)
	}
}

func TestExecute_sessionLogContainsNarrativeOutput(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.5.0")

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	logBaseDir := t.TempDir()
	if err := release.Execute(&bytes.Buffer{}, stages, ws, fr, logBaseDir, defaultOpts()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	entries, err := os.ReadDir(logBaseDir)
	if err != nil {
		t.Fatalf("reading logBaseDir: %v", err)
	}
	if len(entries) == 0 {
		t.Fatalf("expected at least 1 run directory, got none")
	}
	data, err := os.ReadFile(filepath.Join(logBaseDir, entries[0].Name(), "session.log"))
	if err != nil {
		t.Fatalf("reading session.log: %v", err)
	}
	content := string(data)
	if !strings.Contains(content, "Stage 1 of 1:") {
		t.Errorf("expected 'Stage 1 of 1:' in session.log:\n%s", content)
	}
	if !strings.Contains(content, "done") {
		t.Errorf("expected 'done' in session.log:\n%s", content)
	}
}

func TestExecute_stampsConsoleAndSessionLog(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.5.0")

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	var console bytes.Buffer
	logBaseDir := t.TempDir()
	if err := release.Execute(&console, stages, ws, fr, logBaseDir, defaultOpts()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	entries, err := os.ReadDir(logBaseDir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("expected a run directory: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(logBaseDir, entries[0].Name(), "session.log"))
	if err != nil {
		t.Fatalf("reading session.log: %v", err)
	}

	stamped := regexp.MustCompile(`^\d{2}:\d{2}:\d{2}  `)
	for name, output := range map[string]string{"console": console.String(), "session.log": string(data)} {
		for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
			if line != "" && !stamped.MatchString(line) {
				t.Errorf("%s line has no timestamp: %q", name, line)
			}
		}
		if !strings.Contains(output, "Started: ") {
			t.Errorf("expected a 'Started:' line in %s:\n%s", name, output)
		}
	}
	if console.String() != string(data) {
		t.Errorf("console and session.log differ:\nconsole:\n%s\nsession.log:\n%s", console.String(), data)
	}
}

func TestExecute_coloredConsoleKeepsSessionLogPlain(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.5.0")

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	var console bytes.Buffer
	colored := color.NewWriter(&console)
	logBaseDir := t.TempDir()
	if err := release.Execute(colored, stages, ws, fr, logBaseDir, defaultOpts()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := colored.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	entries, err := os.ReadDir(logBaseDir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("expected a run directory: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(logBaseDir, entries[0].Name(), "session.log"))
	if err != nil {
		t.Fatalf("reading session.log: %v", err)
	}

	if strings.Contains(string(data), "\x1b[") {
		t.Errorf("session.log must stay plain text, got:\n%q", data)
	}
	if !strings.Contains(console.String(), "\x1b[1;36m") || !strings.Contains(console.String(), "\x1b[32m") {
		t.Errorf("expected the console to have a colored stage header and done line, got:\n%q", console.String())
	}
}

// The color writer picks a line's color from the text that Execute prints.
// These tests run the real messages through it, so rewording one of them
// fails here and not silently on somebody's terminal.

func coloredOutput(t *testing.T, run func(w io.Writer) error) (out string, err error) {
	t.Helper()
	var buf bytes.Buffer
	cw := color.NewWriter(&buf)
	err = run(cw)
	if flushErr := cw.Flush(); flushErr != nil {
		t.Fatalf("flush: %v", flushErr)
	}
	return buf.String(), err
}

func TestExecute_messageColors_success(t *testing.T) {
	ws := workspace.New(t.TempDir(), &prepareSuccessRunner{})
	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.9.0")                       // kiwi-parent
	addPOMUpdateResponses(fr)                               // kiwi POM update
	fr.AddResponse(&runner.Result{Stdout: "abc123\n"}, nil) // git rev-parse HEAD
	addLibraryResponses(fr, "v2.5.0")                       // kiwi

	stages := makeStages(
		plan.Entry{Name: "kiwi-parent", Repo: "kiwiproject/kiwi-parent", Stage: 1, VersionPlan: mustPlan("kiwi-parent", "3.0.0-SNAPSHOT")},
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 2, DependsOn: []string{"kiwi-parent"}, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)
	opts := defaultOpts()
	opts.CIChecker = &fakeCIChecker{}
	opts.CIMaxWait = time.Minute
	opts.CIPollInterval = time.Millisecond

	out, err := coloredOutput(t, func(w io.Writer) error {
		return release.Execute(w, stages, ws, fr, t.TempDir(), opts)
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	colortest.Check(t, out,
		colortest.Want{Contains: "Stage 1 of 2:", Code: colortest.BoldCyan},
		colortest.Want{Contains: "Stage 2 of 2:", Code: colortest.BoldCyan},
		colortest.Want{Contains: "done    kiwi-parent", Code: colortest.Green},
		colortest.Want{Contains: "done   POM update kiwi", Code: colortest.Green},
		colortest.Want{Contains: "CI passed kiwi", Code: colortest.Green},
		colortest.Want{Contains: "Released 2 libraries.", Code: colortest.Green},
		// Plain progress lines.
		colortest.Want{Contains: "POM update kiwi:"},
		colortest.Want{Contains: "CI verify kiwi..."},
		colortest.Want{Contains: "Logs: "},
		colortest.Want{Contains: "Started: "},
		colortest.Want{Contains: "Stage 1 took "},
		colortest.Want{Contains: "Elapsed: "},
	)
}

func TestExecute_messageColors_failure(t *testing.T) {
	ws := workspace.New(t.TempDir(), &prepareSuccessRunner{})
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: "v2.5.0"}, nil) // git describe succeeds
	fr.AddResponse(nil, errors.New("exit status 1"))      // mvn fails

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	out, err := coloredOutput(t, func(w io.Writer) error {
		return release.Execute(w, stages, ws, fr, t.TempDir(), defaultOpts())
	})
	if err == nil {
		t.Fatal("expected the release to fail")
	}

	colortest.Check(t, out,
		colortest.Want{Contains: "FAILED  kiwi", Code: colortest.Red},
		colortest.Want{Contains: "error:  mvn release", Code: colortest.Red},
		colortest.Want{Contains: "log:    "},
	)
}

func TestExecute_messageColors_failedPOMUpdate(t *testing.T) {
	ws := workspace.New(t.TempDir(), &prepareSuccessRunner{})
	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.9.0")                // kiwi-parent
	fr.AddResponse(nil, errors.New("exit status 1")) // kiwi POM update: mvn versions fails

	stages := makeStages(
		plan.Entry{Name: "kiwi-parent", Repo: "kiwiproject/kiwi-parent", Stage: 1, VersionPlan: mustPlan("kiwi-parent", "3.0.0-SNAPSHOT")},
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 2, DependsOn: []string{"kiwi-parent"}, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	out, err := coloredOutput(t, func(w io.Writer) error {
		return release.Execute(w, stages, ws, fr, t.TempDir(), defaultOpts())
	})
	if err == nil {
		t.Fatal("expected the release to fail")
	}

	colortest.Check(t, out, colortest.Want{Contains: "FAILED POM update kiwi", Code: colortest.Red})
}

func TestExecute_messageColors_failedCIVerify(t *testing.T) {
	ws := workspace.New(t.TempDir(), &prepareSuccessRunner{})
	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.9.0")                       // kiwi-parent
	addPOMUpdateResponses(fr)                               // kiwi POM update
	fr.AddResponse(&runner.Result{Stdout: "abc123\n"}, nil) // git rev-parse HEAD

	stages := makeStages(
		plan.Entry{Name: "kiwi-parent", Repo: "kiwiproject/kiwi-parent", Stage: 1, VersionPlan: mustPlan("kiwi-parent", "3.0.0-SNAPSHOT")},
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 2, DependsOn: []string{"kiwi-parent"}, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)
	opts := defaultOpts()
	opts.CIChecker = &fakeCIChecker{err: errors.New("CI failed for kiwiproject/kiwi (run 1: https://github.com/kiwiproject/kiwi/actions/runs/1 conclusion: failure)")}
	opts.CIMaxWait = time.Minute
	opts.CIPollInterval = time.Millisecond

	out, err := coloredOutput(t, func(w io.Writer) error {
		return release.Execute(w, stages, ws, fr, t.TempDir(), opts)
	})
	if err == nil {
		t.Fatal("expected the release to fail")
	}

	colortest.Check(t, out,
		colortest.Want{Contains: "FAILED  CI verify kiwi", Code: colortest.Red},
		colortest.Want{Contains: "error:  CI failed for kiwiproject/kiwi", Code: colortest.Red},
		// The POM update itself succeeded.
		colortest.Want{Contains: "done   POM update kiwi", Code: colortest.Green},
	)
}

func TestExecute_messageColors_autoSkip(t *testing.T) {
	ws := workspace.New(t.TempDir(), &prepareSuccessRunner{})
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: "abc1234 [maven-release-plugin] prepare for next development iteration\ndef5678 [maven-release-plugin] prepare release v2.5.0\n"}, nil)
	fr.AddResponse(&runner.Result{Stdout: "v2.5.0\n"}, nil)
	fr.AddResponse(&runner.Result{Stdout: "{}"}, nil)

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)
	opts := defaultOpts()
	opts.SkipUnchanged = true

	out, err := coloredOutput(t, func(w io.Writer) error {
		return release.Execute(w, stages, ws, fr, t.TempDir(), opts)
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	colortest.Check(t, out, colortest.Want{Contains: "skip    kiwi", Code: colortest.Yellow})
}

func TestExecute_sessionLogAppendsOnResume(t *testing.T) {
	dir := t.TempDir()
	ws := workspace.New(dir, &prepareSuccessRunner{})

	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.5.0")

	stages := makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)

	logDir := t.TempDir()
	initial := "previous run output\n"
	if err := os.WriteFile(filepath.Join(logDir, "session.log"), []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	opts := defaultOpts()
	opts.LogDir = logDir

	if err := release.Execute(&bytes.Buffer{}, stages, ws, fr, t.TempDir(), opts); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(logDir, "session.log"))
	if err != nil {
		t.Fatalf("reading session.log: %v", err)
	}
	content := string(data)
	if !strings.HasPrefix(content, initial) {
		t.Errorf("expected initial content preserved at start of session.log:\n%s", content)
	}
	if !strings.Contains(content, "--- resumed at") {
		t.Errorf("expected resume separator in session.log:\n%s", content)
	}
	if !strings.Contains(content, "Stage 1 of 1:") {
		t.Errorf("expected new content after separator in session.log:\n%s", content)
	}
}

// steppingClock returns a time that is step later on every reading, so the
// time between two readings depends only on how many were taken in between.
func steppingClock(step time.Duration) func() time.Time {
	var mu sync.Mutex
	now := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(step)
		return now
	}
}

func singleLibraryStages() [][]plan.Entry {
	return makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)
}

func TestExecute_reportsHowLongEachPartTook(t *testing.T) {
	ws := workspace.New(t.TempDir(), &prepareSuccessRunner{})
	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.5.0")
	opts := defaultOpts()
	opts.Now = steppingClock(90 * time.Second)

	var out bytes.Buffer
	if err := release.Execute(&out, singleLibraryStages(), ws, fr, t.TempDir(), opts); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Readings: run start, stage start, library start, library end, stage
	// end, run end. So the library took 1 step, the stage 3 and the run 5.
	got := out.String()
	for _, want := range []string{
		"done    kiwi  (1m30s, log: ",
		"Stage 1 took 4m30s",
		"Elapsed: 7m30s",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("expected %q in:\n%s", want, got)
		}
	}
	if !regexp.MustCompile(`Released 1 library\.\n(?s:.*)kiwi +2\.5\.1 +1m30s(?s:.*)Elapsed:`).MatchString(got) {
		t.Errorf("expected the summary table between 'Released' and 'Elapsed' in:\n%s", got)
	}
}

func TestExecute_aFailedRunStillSaysHowLongItTook(t *testing.T) {
	ws := workspace.New(t.TempDir(), &prepareSuccessRunner{})
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: "v2.5.0"}, nil) // git describe succeeds
	fr.AddResponse(nil, errors.New("exit status 1"))      // mvn fails
	opts := defaultOpts()
	opts.Now = steppingClock(time.Minute)

	var out bytes.Buffer
	if err := release.Execute(&out, singleLibraryStages(), ws, fr, t.TempDir(), opts); err == nil {
		t.Fatal("expected the release to fail")
	}

	got := out.String()
	for _, want := range []string{"Stage 1 took 3m0s", "Elapsed: 5m0s"} {
		if !strings.Contains(got, want) {
			t.Errorf("expected %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Released") {
		t.Errorf("a failed run should not say it released anything:\n%s", got)
	}
}

func TestExecute_savesTheLibraryDurationInTheState(t *testing.T) {
	ws := workspace.New(t.TempDir(), &prepareSuccessRunner{})
	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.5.0")
	statePath := filepath.Join(t.TempDir(), "state.json")
	sw, err := state.New(statePath, "run-1")
	if err != nil {
		t.Fatal(err)
	}
	opts := defaultOpts()
	opts.StateWriter = sw
	opts.Now = steppingClock(90 * time.Second)

	if err := release.Execute(io.Discard, singleLibraryStages(), ws, fr, t.TempDir(), opts); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	s, err := state.Load(statePath)
	if err != nil || len(s.Completed) != 1 || s.Completed[0].DurationSeconds != 90 {
		t.Errorf("got (%+v, %v), want one completed library that took 90 seconds", s, err)
	}
}

func TestExecute_aLibraryThatWasOnlyVerifiedHasNoDuration(t *testing.T) {
	ws := workspace.New(t.TempDir(), &prepareSuccessRunner{})
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: "abc1234 [maven-release-plugin] prepare for next development iteration\ndef5678 [maven-release-plugin] prepare release v2.5.0\n"}, nil)
	fr.AddResponse(&runner.Result{Stdout: "v2.5.0\n"}, nil)
	fr.AddResponse(&runner.Result{Stdout: "{}"}, nil)
	statePath := filepath.Join(t.TempDir(), "state.json")
	sw, err := state.New(statePath, "run-1")
	if err != nil {
		t.Fatal(err)
	}
	opts := defaultOpts()
	opts.SkipUnchanged = true
	opts.StateWriter = sw
	opts.Now = steppingClock(time.Minute)

	var out bytes.Buffer
	if err := release.Execute(&out, singleLibraryStages(), ws, fr, t.TempDir(), opts); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	got := out.String()
	if !strings.Contains(got, "skip    kiwi  (no changes since 2.5.0)") {
		t.Errorf("the skip line should be unchanged:\n%s", got)
	}
	if regexp.MustCompile(`kiwi +2\.5\.1 +\d`).MatchString(got) {
		t.Errorf("no summary table expected when nothing was released:\n%s", got)
	}
	s, err := state.Load(statePath)
	if err != nil || len(s.Completed) != 1 || s.Completed[0].DurationSeconds != 0 {
		t.Errorf("got (%+v, %v), want one completed library with no duration", s, err)
	}
}

func TestExecute_summaryListsTheSlowestLibraryFirst(t *testing.T) {
	ws := workspace.New(t.TempDir(), &prepareSuccessRunner{})
	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.9.0")                       // kiwi-parent
	addPOMUpdateResponses(fr)                               // kiwi POM update
	fr.AddResponse(&runner.Result{Stdout: "abc123\n"}, nil) // git rev-parse HEAD
	addLibraryResponses(fr, "v2.5.0")                       // kiwi
	stages := makeStages(
		plan.Entry{Name: "kiwi-parent", Repo: "kiwiproject/kiwi-parent", Stage: 1, VersionPlan: mustPlan("kiwi-parent", "3.0.0-SNAPSHOT")},
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 2, DependsOn: []string{"kiwi-parent"}, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)
	opts := defaultOpts()
	opts.CIChecker = &fakeCIChecker{}
	opts.CIMaxWait = time.Minute
	opts.CIPollInterval = time.Millisecond
	// Each library takes one reading pair, so make later readings jump further
	// and the second library look slower.
	var mu sync.Mutex
	now, step := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC), time.Minute
	opts.Now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(step)
		step += time.Minute
		return now
	}

	var out bytes.Buffer
	if err := release.Execute(&out, stages, ws, fr, t.TempDir(), opts); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	table := out.String()[strings.Index(out.String(), "Released 2 libraries."):]
	kiwi := regexp.MustCompile(`kiwi +2\.5\.1`).FindStringIndex(table)
	parent := regexp.MustCompile(`kiwi-parent +3\.0\.0`).FindStringIndex(table)
	if kiwi == nil || parent == nil || kiwi[0] > parent[0] {
		t.Errorf("expected both libraries in the summary, the slower one (kiwi) first:\n%s", table)
	}
}

// mvnOutputRunner wraps a FakeRunner and writes the next queued text to the
// output writer of each mvn call, as the real runner would stream mvn's output.
type mvnOutputRunner struct {
	*runner.FakeRunner
	mvnOutput []string
}

func (m *mvnOutputRunner) Run(opts runner.Options) (*runner.Result, error) {
	if opts.Command == "mvn" && len(m.mvnOutput) > 0 {
		text := m.mvnOutput[0]
		m.mvnOutput = m.mvnOutput[1:]
		if opts.Stdout != nil {
			_, _ = io.WriteString(opts.Stdout, text)
		}
	}
	return m.FakeRunner.Run(opts)
}

const pinentryFailure = "gpg: signing failed: No pinentry\n[INFO] BUILD FAILURE\n"

func pinentryStages() [][]plan.Entry {
	return makeStages(
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 1, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)
}

func TestExecute_noPinentryRetriedOnce(t *testing.T) {
	ws := workspace.New(t.TempDir(), &prepareSuccessRunner{})
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: "v2.5.0"}, nil) // git describe
	fr.AddResponse(nil, errors.New("exit status 1"))      // mvn: No pinentry
	fr.AddResponse(&runner.Result{}, nil)                 // git tag -l: no tag
	fr.AddResponse(&runner.Result{}, nil)                 // git reset --hard
	fr.AddResponse(&runner.Result{}, nil)                 // git clean -fd
	fr.AddResponse(&runner.Result{}, nil)                 // mvn succeeds
	fr.AddResponse(&runner.Result{}, nil)                 // changelog
	mr := &mvnOutputRunner{FakeRunner: fr, mvnOutput: []string{pinentryFailure, "[INFO] BUILD SUCCESS\n"}}

	warmed := 0
	opts := defaultOpts()
	opts.WarmSigning = func() error { warmed++; return nil }

	var buf bytes.Buffer
	logDir := t.TempDir()
	if err := release.Execute(&buf, pinentryStages(), ws, mr, logDir, opts); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if fr.CallCount() != 7 {
		t.Fatalf("expected 7 runner calls, got %d", fr.CallCount())
	}
	for i, want := range []string{"git tag -l v2.5.1", "git reset --hard", "git clean -fd"} {
		got := fr.Calls[i+2]
		if line := got.Command + " " + strings.Join(got.Args, " "); line != want {
			t.Errorf("call %d: got %q, want %q", i+3, line, want)
		}
	}
	if fr.Calls[5].Command != "mvn" {
		t.Errorf("expected mvn to be rerun, got %s", fr.Calls[5].Command)
	}
	if warmed != 2 {
		t.Errorf("expected the agent to be warmed before each attempt (2), got %d", warmed)
	}
	logs, _ := filepath.Glob(filepath.Join(logDir, "*", "kiwi.log"))
	if len(logs) != 1 {
		t.Fatalf("expected one kiwi.log under %s, got %v", logDir, logs)
	}
	logText, err := os.ReadFile(logs[0])
	if err != nil {
		t.Fatalf("reading log: %v", err)
	}
	if !strings.Contains(string(logText), "will retry after resetting the workspace") {
		t.Errorf("expected the retry message in the library log:\n%s", logText)
	}
}

func TestExecute_noPinentryFailingTwiceGivesHint(t *testing.T) {
	ws := workspace.New(t.TempDir(), &prepareSuccessRunner{})
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: "v2.5.0"}, nil)
	fr.AddResponse(nil, errors.New("exit status 1")) // mvn
	fr.AddResponse(&runner.Result{}, nil)            // git tag -l
	fr.AddResponse(&runner.Result{}, nil)            // git reset --hard
	fr.AddResponse(&runner.Result{}, nil)            // git clean -fd
	fr.AddResponse(nil, errors.New("exit status 1")) // mvn again
	fr.AddResponse(&runner.Result{}, nil)            // git tag -l: still no tag
	mr := &mvnOutputRunner{FakeRunner: fr, mvnOutput: []string{pinentryFailure, pinentryFailure}}

	var buf bytes.Buffer
	err := release.Execute(&buf, pinentryStages(), ws, mr, t.TempDir(), defaultOpts())
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	for _, want := range []string{"failed twice", "usually transient", "reset --hard", "clean -fd", "--resume"} {
		if !strings.Contains(buf.String()+err.Error(), want) {
			t.Errorf("expected %q in the failure:\n%s\n%v", want, buf.String(), err)
		}
	}
	if fr.CallCount() != 7 {
		t.Errorf("expected exactly 7 runner calls (one retry), got %d", fr.CallCount())
	}
}

func TestExecute_noPinentryRetryTaggedThenFailedWarnsInsteadOfReset(t *testing.T) {
	ws := workspace.New(t.TempDir(), &prepareSuccessRunner{})
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: "v2.5.0"}, nil)
	fr.AddResponse(nil, errors.New("exit status 1"))        // mvn
	fr.AddResponse(&runner.Result{}, nil)                   // git tag -l
	fr.AddResponse(&runner.Result{}, nil)                   // git reset --hard
	fr.AddResponse(&runner.Result{}, nil)                   // git clean -fd
	fr.AddResponse(nil, errors.New("exit status 1"))        // mvn again, fails in perform
	fr.AddResponse(&runner.Result{Stdout: "v2.5.1\n"}, nil) // git tag -l: now tagged
	mr := &mvnOutputRunner{FakeRunner: fr, mvnOutput: []string{pinentryFailure, pinentryFailure}}

	var buf bytes.Buffer
	err := release.Execute(&buf, pinentryStages(), ws, mr, t.TempDir(), defaultOpts())
	if err == nil || !strings.Contains(buf.String()+err.Error(), "check what was published") {
		t.Fatalf("expected a warning to check what was published, got %v\n%s", err, buf.String())
	}
	if strings.Contains(buf.String()+err.Error(), "reset --hard") {
		t.Errorf("must not advise resetting once the tag exists:\n%s\n%v", buf.String(), err)
	}
}

func TestExecute_noPinentryNotRetriedWhenTagExists(t *testing.T) {
	ws := workspace.New(t.TempDir(), &prepareSuccessRunner{})
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: "v2.5.0"}, nil)
	fr.AddResponse(nil, errors.New("exit status 1"))        // mvn
	fr.AddResponse(&runner.Result{Stdout: "v2.5.1\n"}, nil) // git tag -l: tag exists
	mr := &mvnOutputRunner{FakeRunner: fr, mvnOutput: []string{pinentryFailure}}

	var buf bytes.Buffer
	err := release.Execute(&buf, pinentryStages(), ws, mr, t.TempDir(), defaultOpts())
	if err == nil || !strings.Contains(buf.String()+err.Error(), "tag v2.5.1 already exists") {
		t.Fatalf("expected a not-retrying error about the tag, got %v\n%s", err, buf.String())
	}
	if fr.CallCount() != 3 {
		t.Errorf("expected no reset or rerun (3 calls), got %d", fr.CallCount())
	}
}

func TestExecute_mvnFailureWithoutPinentryNotRetried(t *testing.T) {
	ws := workspace.New(t.TempDir(), &prepareSuccessRunner{})
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: "v2.5.0"}, nil)
	fr.AddResponse(nil, errors.New("exit status 1")) // mvn
	mr := &mvnOutputRunner{FakeRunner: fr, mvnOutput: []string{"[ERROR] compilation failure\n"}}

	var buf bytes.Buffer
	if err := release.Execute(&buf, pinentryStages(), ws, mr, t.TempDir(), defaultOpts()); err == nil {
		t.Fatal("expected error, got nil")
	}
	if fr.CallCount() != 2 {
		t.Errorf("expected no retry (2 calls), got %d", fr.CallCount())
	}
}

func TestExecute_noPinentryResetFailureStopsRetry(t *testing.T) {
	ws := workspace.New(t.TempDir(), &prepareSuccessRunner{})
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: "v2.5.0"}, nil)
	fr.AddResponse(nil, errors.New("exit status 1"))   // mvn
	fr.AddResponse(&runner.Result{}, nil)              // git tag -l
	fr.AddResponse(nil, errors.New("exit status 128")) // git reset --hard fails
	mr := &mvnOutputRunner{FakeRunner: fr, mvnOutput: []string{pinentryFailure}}

	var buf bytes.Buffer
	err := release.Execute(&buf, pinentryStages(), ws, mr, t.TempDir(), defaultOpts())
	if err == nil || !strings.Contains(buf.String()+err.Error(), "git reset --hard failed") {
		t.Fatalf("expected the reset failure to be reported, got %v\n%s", err, buf.String())
	}
	if fr.CallCount() != 4 {
		t.Errorf("expected no second mvn (4 calls), got %d", fr.CallCount())
	}
}

func TestExecute_stageHeaderComesBeforeThatStagesPOMUpdate(t *testing.T) {
	ws := workspace.New(t.TempDir(), &prepareSuccessRunner{})
	fr := &runner.FakeRunner{}
	addLibraryResponses(fr, "v2.9.0")                       // kiwi-parent
	addPOMUpdateResponses(fr)                               // kiwi POM update
	fr.AddResponse(&runner.Result{Stdout: "abc123\n"}, nil) // git rev-parse HEAD
	addLibraryResponses(fr, "v2.5.0")                       // kiwi

	stages := makeStages(
		plan.Entry{Name: "kiwi-parent", Repo: "kiwiproject/kiwi-parent", Stage: 1, VersionPlan: mustPlan("kiwi-parent", "3.0.0-SNAPSHOT")},
		plan.Entry{Name: "kiwi", Repo: "kiwiproject/kiwi", Stage: 2, DependsOn: []string{"kiwi-parent"}, VersionPlan: mustPlan("kiwi", "2.5.1-SNAPSHOT")},
	)
	opts := defaultOpts()
	opts.CIChecker = &fakeCIChecker{}
	opts.CIMaxWait = time.Minute
	opts.CIPollInterval = time.Millisecond

	var buf bytes.Buffer
	if err := release.Execute(&buf, stages, ws, fr, t.TempDir(), opts); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	out := buf.String()

	// Everything in stage 2, including the POM update and CI wait that come
	// before its release, is under its header, which comes after stage 1's
	// timing line.
	order := []string{
		"Stage 1 of 2: kiwi-parent",
		"Stage 1 took ",
		"Stage 2 of 2: kiwi",
		"done   POM update kiwi",
		"CI passed kiwi",
		"done    kiwi ",
		"Stage 2 took ",
	}
	pos := 0
	for _, want := range order {
		i := strings.Index(out[pos:], want)
		if i < 0 {
			t.Fatalf("expected %q after position %d in:\n%s", want, pos, out)
		}
		pos += i + len(want)
	}
	if strings.Contains(out, "releasing") {
		t.Errorf("the stage header should not say releasing:\n%s", out)
	}
}

func TestExecute_stageHeaderShowsTheTotalNumberOfStages(t *testing.T) {
	ws := workspace.New(t.TempDir(), &prepareSuccessRunner{})
	fr := &runner.FakeRunner{}
	for range 3 {
		addLibraryResponses(fr, "v1.0.0")
	}
	stages := makeStages(
		plan.Entry{Name: "a", Repo: "kiwiproject/a", Stage: 1, VersionPlan: mustPlan("a", "1.0.1-SNAPSHOT")},
		plan.Entry{Name: "b", Repo: "kiwiproject/b", Stage: 2, VersionPlan: mustPlan("b", "1.0.1-SNAPSHOT")},
		plan.Entry{Name: "c", Repo: "kiwiproject/c", Stage: 3, VersionPlan: mustPlan("c", "1.0.1-SNAPSHOT")},
	)

	var buf bytes.Buffer
	if err := release.Execute(&buf, stages, ws, fr, t.TempDir(), defaultOpts()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, want := range []string{"Stage 1 of 3: a\n", "Stage 2 of 3: b\n", "Stage 3 of 3: c\n"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("expected %q in:\n%s", want, buf.String())
		}
	}
}

// funcRunner adapts a function to runner.Runner.
type funcRunner func(runner.Options) (*runner.Result, error)

func (f funcRunner) Run(opts runner.Options) (*runner.Result, error) { return f(opts) }

// repoCIChecker is a CIChecker that fails for the repositories in errs.
type repoCIChecker struct{ errs map[string]error }

func (c *repoCIChecker) Wait(_ io.Writer, repo, _ string, _, _ time.Duration) error {
	return c.errs[repo]
}

// parallelUpdateRunner answers the commands of a release whose second stage
// has two libraries, kiwi-a and kiwi-b, depending on the first. The git push of
// each of the two waits until the other has also reached its push, so a serial
// update times out and fails the test.
func parallelUpdateRunner(t *testing.T) funcRunner {
	t.Helper()
	var mu sync.Mutex
	pushing := map[string]chan struct{}{"kiwi-a": make(chan struct{}), "kiwi-b": make(chan struct{})}
	other := map[string]string{"kiwi-a": "kiwi-b", "kiwi-b": "kiwi-a"}
	return func(o runner.Options) (*runner.Result, error) {
		switch {
		case o.Command == "git" && len(o.Args) > 0 && o.Args[0] == "describe":
			return &runner.Result{Stdout: "v2.9.0"}, nil
		case o.Command == "git" && len(o.Args) > 0 && o.Args[0] == "status":
			return &runner.Result{Stdout: " M pom.xml\n"}, nil
		case o.Command == "git" && len(o.Args) > 0 && o.Args[0] == "rev-parse":
			return &runner.Result{Stdout: "abc123\n"}, nil
		case o.Command == "git" && len(o.Args) > 0 && o.Args[0] == "push":
			name := filepath.Base(o.WorkingDir)
			mine, theirs := pushing[name], pushing[other[name]]
			if mine == nil {
				return &runner.Result{}, nil
			}
			mu.Lock()
			select {
			case <-mine:
			default:
				close(mine)
			}
			mu.Unlock()
			select {
			case <-theirs:
			case <-time.After(5 * time.Second):
				return nil, errors.New("the other library's update never started: updates ran one after another")
			}
		}
		return &runner.Result{}, nil
	}
}

func twoLibraryStages() [][]plan.Entry {
	return makeStages(
		plan.Entry{Name: "kiwi-parent", Repo: "kiwiproject/kiwi-parent", Stage: 1, VersionPlan: mustPlan("kiwi-parent", "3.0.0-SNAPSHOT")},
		plan.Entry{Name: "kiwi-a", Repo: "kiwiproject/kiwi-a", Stage: 2, DependsOn: []string{"kiwi-parent"}, VersionPlan: mustPlan("kiwi-a", "1.0.1-SNAPSHOT")},
		plan.Entry{Name: "kiwi-b", Repo: "kiwiproject/kiwi-b", Stage: 2, DependsOn: []string{"kiwi-parent"}, VersionPlan: mustPlan("kiwi-b", "1.0.1-SNAPSHOT")},
	)
}

func TestExecute_pomUpdatesOfAStageRunConcurrently(t *testing.T) {
	ws := workspace.New(t.TempDir(), &prepareSuccessRunner{})
	opts := defaultOpts()
	opts.CIChecker = &repoCIChecker{errs: map[string]error{
		"kiwiproject/kiwi-a": errors.New("CI failed for a"),
		"kiwiproject/kiwi-b": errors.New("CI failed for b"),
	}}

	var buf bytes.Buffer
	err := release.Execute(&buf, twoLibraryStages(), ws, parallelUpdateRunner(t), t.TempDir(), opts)
	if err == nil {
		t.Fatal("expected an error")
	}
	// Both updates got as far as their push, which only happens if they ran at
	// the same time; the failure is then the CI one.
	if strings.Contains(buf.String(), "ran one after another") {
		t.Fatalf("POM updates ran serially:\n%s", buf.String())
	}
	for _, want := range []string{"done   POM update kiwi-a", "done   POM update kiwi-b"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("expected %q in the output:\n%s", want, buf.String())
		}
	}
}

func TestExecute_twoFailedPOMUpdatesAreBothReported(t *testing.T) {
	ws := workspace.New(t.TempDir(), &prepareSuccessRunner{})
	statePath := filepath.Join(t.TempDir(), "state.json")
	sw, err := state.New(statePath, "run-1")
	if err != nil {
		t.Fatal(err)
	}
	opts := defaultOpts()
	opts.StateWriter = sw
	opts.CIChecker = &repoCIChecker{errs: map[string]error{
		"kiwiproject/kiwi-a": errors.New("CI failed for a"),
		"kiwiproject/kiwi-b": errors.New("CI failed for b"),
	}}

	var buf bytes.Buffer
	err = release.Execute(&buf, twoLibraryStages(), ws, parallelUpdateRunner(t), t.TempDir(), opts)
	if err == nil {
		t.Fatal("expected an error")
	}
	// The first failure in stage order is the one the error and the state name,
	// whichever finished first; the other is counted.
	if want := "CI verification for kiwi-a: CI failed for a (and 1 more failed: kiwi-b)"; err.Error() != want {
		t.Errorf("error: got %q, want %q", err.Error(), want)
	}
	for _, want := range []string{"FAILED  CI verify kiwi-a\n", "FAILED  CI verify kiwi-b\n", "error:  CI failed for a\n", "error:  CI failed for b\n"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("expected %q in the output:\n%s", want, buf.String())
		}
	}
	s, err := state.Load(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if s.Failed == nil || s.Failed.Library != "kiwi-a" || s.Failed.Step != state.StepCIVerify {
		t.Errorf("expected kiwi-a at %s recorded as failed, got %+v", state.StepCIVerify, s.Failed)
	}
}

func TestExecute_oneFailedPOMUpdateLetsTheOtherFinish(t *testing.T) {
	ws := workspace.New(t.TempDir(), &prepareSuccessRunner{})
	opts := defaultOpts()
	opts.CIChecker = &repoCIChecker{errs: map[string]error{"kiwiproject/kiwi-b": errors.New("CI failed for b")}}

	var buf bytes.Buffer
	err := release.Execute(&buf, twoLibraryStages(), ws, parallelUpdateRunner(t), t.TempDir(), opts)
	if err == nil {
		t.Fatal("expected an error")
	}
	if want := "CI verification for kiwi-b: CI failed for b"; err.Error() != want {
		t.Errorf("error: got %q, want %q", err.Error(), want)
	}
	for _, want := range []string{"CI passed kiwi-a\n", "FAILED  CI verify kiwi-b\n"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("expected %q in the output:\n%s", want, buf.String())
		}
	}
	// Neither library of the stage is released after a failed update.
	if strings.Contains(buf.String(), "done    kiwi-a") || strings.Contains(buf.String(), "done    kiwi-b") {
		t.Errorf("no library of the failed stage should be released:\n%s", buf.String())
	}
}
