package ci_test

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kiwiproject/kiwi-star-deployer/internal/ci"
	"github.com/kiwiproject/kiwi-star-deployer/internal/color"
	"github.com/kiwiproject/kiwi-star-deployer/internal/color/colortest"
	"github.com/kiwiproject/kiwi-star-deployer/internal/runner"
)

const (
	runListOne    = `[{"databaseId":1,"status":"queued"}]`
	runListTwo    = `[{"databaseId":1,"status":"queued"},{"databaseId":2,"status":"queued"}]`
	runListEmpty  = `[]`
	runInProgress = `{"status":"in_progress","conclusion":""}`
	workflowsOne  = "1"
	workflowsNone = "0"
	runSuccess    = `{"status":"completed","conclusion":"success"}`
	runFailure    = `{"status":"completed","conclusion":"failure"}`
	runCancelled  = `{"status":"completed","conclusion":"cancelled"}`
)

func newChecker(fr *runner.FakeRunner) *ci.GHChecker {
	return &ci.GHChecker{Runner: fr}
}

func TestGHChecker_runFoundImmediatelyAndPasses(t *testing.T) {
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil) // gh run list
	fr.AddResponse(&runner.Result{Stdout: runSuccess}, nil) // gh run view

	var buf bytes.Buffer
	err := newChecker(fr).Wait(&buf, "kiwiproject/kiwi", "abc123def456", time.Minute, time.Millisecond)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if fr.CallCount() != 2 {
		t.Errorf("expected 2 calls, got %d", fr.CallCount())
	}
}

func TestGHChecker_runAppearsAfterRetry(t *testing.T) {
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: runListEmpty}, nil) // gh run list (empty)
	fr.AddResponse(&runner.Result{Stdout: workflowsOne}, nil) // gh api workflows (has CI)
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)   // gh run list (found)
	fr.AddResponse(&runner.Result{Stdout: runSuccess}, nil)   // gh run view

	var buf bytes.Buffer
	err := newChecker(fr).Wait(&buf, "kiwiproject/kiwi", "abc123def456", time.Minute, time.Millisecond)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(buf.String(), "waiting for run to appear") {
		t.Errorf("expected waiting message in output:\n%s", buf.String())
	}
	if fr.CallCount() != 4 {
		t.Errorf("expected 4 calls, got %d", fr.CallCount())
	}
}

func TestGHChecker_noActiveWorkflowsSkipsVerification(t *testing.T) {
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: runListEmpty}, nil)  // gh run list (empty)
	fr.AddResponse(&runner.Result{Stdout: workflowsNone}, nil) // gh api workflows: none

	var buf bytes.Buffer
	err := newChecker(fr).Wait(&buf, "kiwiproject/kiwi", "abc123def456", time.Minute, time.Millisecond)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if fr.CallCount() != 2 {
		t.Errorf("expected 2 calls, got %d", fr.CallCount())
	}
	if !strings.Contains(buf.String(), "no active workflows") {
		t.Errorf("expected no-active-workflows message in output:\n%s", buf.String())
	}
}

func TestGHChecker_workflowCheckRunsOnlyOnce(t *testing.T) {
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: runListEmpty}, nil) // gh run list (empty, cycle 1)
	fr.AddResponse(&runner.Result{Stdout: workflowsOne}, nil) // gh api workflows (once)
	fr.AddResponse(&runner.Result{Stdout: runListEmpty}, nil) // gh run list (empty, cycle 2)
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)   // gh run list (found)
	fr.AddResponse(&runner.Result{Stdout: runSuccess}, nil)   // gh run view

	err := newChecker(fr).Wait(&bytes.Buffer{}, "kiwiproject/kiwi", "abc123def456", time.Minute, time.Millisecond)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	workflowCalls := 0
	for _, call := range fr.Calls {
		if strings.Contains(strings.Join(call.Args, " "), "actions/workflows") {
			workflowCalls++
		}
	}
	if workflowCalls != 1 {
		t.Errorf("expected exactly 1 workflow check call, got %d", workflowCalls)
	}
}

func TestGHChecker_workflowCheckErrorContinuesWaiting(t *testing.T) {
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: runListEmpty}, nil) // gh run list (empty)
	fr.AddResponse(nil, errors.New("exit status 1"))          // gh api workflows fails
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)   // gh run list (found)
	fr.AddResponse(&runner.Result{Stdout: runSuccess}, nil)   // gh run view

	var buf bytes.Buffer
	err := newChecker(fr).Wait(&buf, "kiwiproject/kiwi", "abc123def456", time.Minute, time.Millisecond)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(buf.String(), "could not check workflows") {
		t.Errorf("expected workflow check warning in output:\n%s", buf.String())
	}
}

// The merged loop calls listRuns on every cycle, so two cycles means two
// listRuns calls total: one per cycle.
func TestGHChecker_runInProgressThenCompletes(t *testing.T) {
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)    // gh run list  (cycle 1)
	fr.AddResponse(&runner.Result{Stdout: runInProgress}, nil) // gh run view  (cycle 1)
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)    // gh run list  (cycle 2)
	fr.AddResponse(&runner.Result{Stdout: runSuccess}, nil)    // gh run view  (cycle 2)

	var buf bytes.Buffer
	err := newChecker(fr).Wait(&buf, "kiwiproject/kiwi", "abc123def456", time.Minute, time.Millisecond)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if fr.CallCount() != 4 {
		t.Errorf("expected 4 calls, got %d", fr.CallCount())
	}
}

func TestGHChecker_multipleRuns(t *testing.T) {
	fr := &runner.FakeRunner{}
	// Both runs complete on the first cycle — no sleep needed.
	fr.AddResponse(&runner.Result{Stdout: runListTwo}, nil) // gh run list: [1, 2]
	// Map iteration order is not guaranteed, so add two success responses
	// for whichever order the two viewRun calls arrive in.
	fr.AddResponse(&runner.Result{Stdout: runSuccess}, nil) // gh run view (one of 1 or 2)
	fr.AddResponse(&runner.Result{Stdout: runSuccess}, nil) // gh run view (the other)

	err := newChecker(fr).Wait(&bytes.Buffer{}, "kiwiproject/kiwi", "abc123def456", time.Minute, time.Millisecond)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if fr.CallCount() != 3 {
		t.Errorf("expected 3 calls (1 listRuns + 2 viewRun), got %d", fr.CallCount())
	}
}

func TestGHChecker_runFails(t *testing.T) {
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil) // gh run list
	fr.AddResponse(&runner.Result{Stdout: runFailure}, nil) // gh run view

	var buf bytes.Buffer
	err := newChecker(fr).Wait(&buf, "kiwiproject/kiwi", "abc123def456", time.Minute, time.Millisecond)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "failure") {
		t.Errorf("expected 'failure' in error: %v", err)
	}
	if !strings.Contains(err.Error(), "kiwiproject/kiwi") {
		t.Errorf("expected repo name in error: %v", err)
	}
}

func TestGHChecker_runCancelled(t *testing.T) {
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)   // gh run list
	fr.AddResponse(&runner.Result{Stdout: runCancelled}, nil) // gh run view

	err := newChecker(fr).Wait(&bytes.Buffer{}, "kiwiproject/kiwi", "abc123def456", time.Minute, time.Millisecond)
	if err == nil {
		t.Fatal("expected error for cancelled run, got nil")
	}
	if !strings.Contains(err.Error(), "cancelled") {
		t.Errorf("expected 'cancelled' in error: %v", err)
	}
}

func TestGHChecker_discoveryTimesOut(t *testing.T) {
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: runListEmpty}, nil) // first empty poll
	fr.AddResponse(&runner.Result{Stdout: workflowsOne}, nil) // workflows exist; keep waiting
	for i := 0; i < 10; i++ {
		fr.AddResponse(&runner.Result{Stdout: runListEmpty}, nil)
	}

	err := newChecker(fr).Wait(&bytes.Buffer{}, "kiwiproject/kiwi", "abc123def456", 50*time.Millisecond, 10*time.Millisecond)
	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Errorf("expected 'timed out' in error: %v", err)
	}
	if !strings.Contains(err.Error(), "appear") {
		t.Errorf("expected discovery timeout message (not completion timeout): %v", err)
	}
}

func TestGHChecker_completionTimesOut(t *testing.T) {
	fr := &runner.FakeRunner{}
	// Pre-load enough listRuns+viewRun pairs for several poll cycles before timeout.
	for i := 0; i < 20; i++ {
		fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)    // gh run list
		fr.AddResponse(&runner.Result{Stdout: runInProgress}, nil) // gh run view
	}

	err := newChecker(fr).Wait(&bytes.Buffer{}, "kiwiproject/kiwi", "abc123def456", 50*time.Millisecond, 10*time.Millisecond)
	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Errorf("expected 'timed out' in error: %v", err)
	}
	// Must be the completion timeout message, not the discovery one.
	if strings.Contains(err.Error(), "appear") {
		t.Errorf("expected completion timeout message, got discovery message: %v", err)
	}
}

func TestGHChecker_listRunsErrorsInARowFail(t *testing.T) {
	fr := &runner.FakeRunner{}
	for range 3 {
		fr.AddResponse(nil, errors.New("exit status 1"))
	}

	var buf bytes.Buffer
	err := newChecker(fr).Wait(&buf, "kiwiproject/kiwi", "abc123def456", time.Minute, time.Millisecond)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "gh run list") || !strings.Contains(err.Error(), "giving up after 3 failed polls") {
		t.Errorf("expected 'gh run list' and the give-up count in error: %v", err)
	}
	if fr.CallCount() != 3 {
		t.Errorf("expected 3 gh calls before giving up, got %d", fr.CallCount())
	}
	if !strings.Contains(buf.String(), "poll failed") {
		t.Errorf("expected poll failure notice in output:\n%s", buf.String())
	}
}

func TestGHChecker_listRunsErrorIsTolerated(t *testing.T) {
	fr := &runner.FakeRunner{}
	fr.AddResponse(nil, errors.New("exit status 1"))        // gh run list: transient failure
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil) // gh run list
	fr.AddResponse(&runner.Result{Stdout: runSuccess}, nil) // gh run view

	var buf bytes.Buffer
	err := newChecker(fr).Wait(&buf, "kiwiproject/kiwi", "abc123def456", time.Minute, time.Millisecond)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(buf.String(), "poll failed") {
		t.Errorf("expected poll failure notice in output:\n%s", buf.String())
	}
}

func TestGHChecker_viewRunErrorsInARowFail(t *testing.T) {
	fr := &runner.FakeRunner{}
	for range 3 {
		fr.AddResponse(&runner.Result{Stdout: runListOne}, nil) // gh run list
		fr.AddResponse(nil, errors.New("exit status 1"))        // gh run view fails
	}

	err := newChecker(fr).Wait(&bytes.Buffer{}, "kiwiproject/kiwi", "abc123def456", time.Minute, time.Millisecond)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "gh run view") {
		t.Errorf("expected 'gh run view' in error: %v", err)
	}
	if fr.CallCount() != 6 {
		t.Errorf("expected 6 gh calls before giving up, got %d", fr.CallCount())
	}
}

func TestGHChecker_viewRunErrorIsTolerated(t *testing.T) {
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil) // gh run list
	fr.AddResponse(nil, errors.New("exit status 1"))        // gh run view: transient failure
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil) // gh run list
	fr.AddResponse(&runner.Result{Stdout: runSuccess}, nil) // gh run view

	err := newChecker(fr).Wait(&bytes.Buffer{}, "kiwiproject/kiwi", "abc123def456", time.Minute, time.Millisecond)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// A failed gh run view for one pending run must not stop the other pending
// runs from being checked in the same cycle.
func TestGHChecker_viewRunErrorStillChecksOtherRuns(t *testing.T) {
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: runListTwo}, nil) // gh run list: two runs
	fr.AddResponse(nil, errors.New("exit status 1"))        // gh run view: first run fails
	fr.AddResponse(&runner.Result{Stdout: runSuccess}, nil) // gh run view: second run completes
	fr.AddResponse(&runner.Result{Stdout: runListTwo}, nil) // gh run list
	fr.AddResponse(&runner.Result{Stdout: runSuccess}, nil) // gh run view: the remaining run

	err := newChecker(fr).Wait(&bytes.Buffer{}, "kiwiproject/kiwi", "abc123def456", time.Minute, time.Millisecond)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if fr.CallCount() != 5 {
		t.Errorf("expected 5 gh calls, got %d", fr.CallCount())
	}
}

func TestGHChecker_timeoutReportsLastPollError(t *testing.T) {
	fr := &runner.FakeRunner{}
	for range 1000 {
		fr.AddResponse(nil, errors.New("exit status 1"))
	}

	checker := &ci.GHChecker{Runner: fr, MaxPollErrors: 1000}
	err := checker.Wait(&bytes.Buffer{}, "kiwiproject/kiwi", "abc123def456", 30*time.Millisecond, 5*time.Millisecond)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "timed out") || !strings.Contains(err.Error(), "last poll error") {
		t.Errorf("expected a timeout that names the last poll error: %v", err)
	}
}

// Only consecutive failures count: three failed polls separated by successful
// ones must not fail the wait.
func TestGHChecker_successfulPollResetsErrorCount(t *testing.T) {
	fr := &runner.FakeRunner{}
	for range 2 {
		fr.AddResponse(nil, errors.New("exit status 1"))           // gh run list fails
		fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)    // gh run list
		fr.AddResponse(&runner.Result{Stdout: runInProgress}, nil) // gh run view: a good poll
	}
	fr.AddResponse(nil, errors.New("exit status 1"))        // third failure, not consecutive with the others
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil) // gh run list
	fr.AddResponse(&runner.Result{Stdout: runSuccess}, nil) // gh run view

	err := newChecker(fr).Wait(&bytes.Buffer{}, "kiwiproject/kiwi", "abc123def456", time.Minute, time.Millisecond)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestGHChecker_maxPollErrorsOneFailsOnFirstError(t *testing.T) {
	fr := &runner.FakeRunner{}
	fr.AddResponse(nil, errors.New("exit status 1"))

	checker := &ci.GHChecker{Runner: fr, MaxPollErrors: 1}
	err := checker.Wait(&bytes.Buffer{}, "kiwiproject/kiwi", "abc123def456", time.Minute, time.Millisecond)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if fr.CallCount() != 1 {
		t.Errorf("expected 1 gh call, got %d", fr.CallCount())
	}
}

func TestGHChecker_shortSHAInMessages(t *testing.T) {
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: runListEmpty}, nil) // first empty poll
	fr.AddResponse(&runner.Result{Stdout: workflowsOne}, nil) // workflows exist; keep waiting
	for i := 0; i < 10; i++ {
		fr.AddResponse(&runner.Result{Stdout: runListEmpty}, nil)
	}

	var buf bytes.Buffer
	err := newChecker(fr).Wait(&buf, "kiwiproject/kiwi", "abcdef1234567890", 50*time.Millisecond, 10*time.Millisecond)
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "abcdef1234567890") {
		t.Errorf("expected short SHA in error, got full SHA: %v", err)
	}
	if !strings.Contains(err.Error(), "abcdef12") {
		t.Errorf("expected short SHA 'abcdef12' in error: %v", err)
	}
}

func TestGHChecker_verifiesRunListArgs(t *testing.T) {
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil) // gh run list
	fr.AddResponse(&runner.Result{Stdout: runSuccess}, nil) // gh run view

	_ = newChecker(fr).Wait(&bytes.Buffer{}, "kiwiproject/kiwi", "abc123def456", time.Minute, time.Millisecond)

	listCall := fr.Calls[0]
	if listCall.Command != "gh" {
		t.Fatalf("expected gh, got %s", listCall.Command)
	}
	args := strings.Join(listCall.Args, " ")
	for _, want := range []string{
		"run list",
		"--repo kiwiproject/kiwi",
		"--commit abc123def456",
		"--event push",
		"--json databaseId,status",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("expected %q in gh run list args: %s", want, args)
		}
	}

	viewCall := fr.Calls[1]
	viewArgs := strings.Join(viewCall.Args, " ")
	for _, want := range []string{
		"run view",
		"--repo kiwiproject/kiwi",
		"--json status,conclusion",
	} {
		if !strings.Contains(viewArgs, want) {
			t.Errorf("expected %q in gh run view args: %s", want, viewArgs)
		}
	}
}

// The color writer picks a line's color from the text that Wait prints. These
// tests run the real messages through it, so rewording one of them fails here
// and not silently on somebody's terminal.

func coloredWait(t *testing.T, fr *runner.FakeRunner) string {
	t.Helper()
	var buf bytes.Buffer
	cw := color.NewWriter(&buf)
	_ = newChecker(fr).Wait(cw, "kiwiproject/kiwi", "abc123def456", time.Minute, time.Millisecond)
	if err := cw.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	return buf.String()
}

func TestGHChecker_messageColors_polling(t *testing.T) {
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: runListEmpty}, nil) // gh run list (empty)
	fr.AddResponse(&runner.Result{Stdout: workflowsOne}, nil) // gh api workflows (has CI)
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)   // gh run list (found)
	fr.AddResponse(&runner.Result{Stdout: runInProgress}, nil)
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)
	fr.AddResponse(&runner.Result{Stdout: runSuccess}, nil)

	out := coloredWait(t, fr)

	colortest.Check(t, out,
		colortest.Want{Contains: "status: in_progress", Code: colortest.Dim},
		colortest.Want{Contains: "waiting for run to appear"},
	)
}

func TestGHChecker_messageColors_problems(t *testing.T) {
	fr := &runner.FakeRunner{}
	fr.AddResponse(nil, errors.New("exit status 1"))          // gh run list fails: poll failure
	fr.AddResponse(&runner.Result{Stdout: runListEmpty}, nil) // gh run list (empty)
	fr.AddResponse(nil, errors.New("exit status 1"))          // gh api workflows fails
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)   // gh run list (found)
	fr.AddResponse(&runner.Result{Stdout: runSuccess}, nil)   // gh run view

	out := coloredWait(t, fr)

	colortest.Check(t, out,
		colortest.Want{Contains: "poll failed", Code: colortest.Yellow},
		colortest.Want{Contains: "could not check workflows", Code: colortest.Yellow},
	)
}

// runAt returns the gh run view JSON for a run in the given state and attempt.
func runAt(status, conclusion string, attempt int) string {
	return fmt.Sprintf(`{"status":%q,"conclusion":%q,"attempt":%d}`, status, conclusion, attempt)
}

func rerunChecker(fr runner.Runner, maxReruns int) *ci.GHChecker {
	return &ci.GHChecker{Runner: fr, MaxReruns: maxReruns}
}

func TestGHChecker_noRerunsByDefault(t *testing.T) {
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)
	fr.AddResponse(&runner.Result{Stdout: runAt("completed", "failure", 1)}, nil)

	err := rerunChecker(fr, 0).Wait(&bytes.Buffer{}, "kiwiproject/kiwi", "abc123def456", time.Minute, time.Millisecond)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if fr.CallCount() != 2 {
		t.Errorf("expected no re-run (2 calls), got %d", fr.CallCount())
	}
	if strings.Contains(err.Error(), "re-run") {
		t.Errorf("the error should not mention re-runs when they are off: %v", err)
	}
}

func TestGHChecker_failedRunIsRerunAndPasses(t *testing.T) {
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)                       // gh run list
	fr.AddResponse(&runner.Result{Stdout: runAt("completed", "failure", 1)}, nil) // gh run view: failed
	fr.AddResponse(&runner.Result{}, nil)                                         // gh run rerun --failed
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)                       // gh run list
	fr.AddResponse(&runner.Result{Stdout: runAt("completed", "failure", 1)}, nil) // gh run view: still the old attempt
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)                       // gh run list
	fr.AddResponse(&runner.Result{Stdout: runAt("in_progress", "", 2)}, nil)      // gh run view: re-run started
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)                       // gh run list
	fr.AddResponse(&runner.Result{Stdout: runAt("completed", "success", 2)}, nil) // gh run view: passed

	var buf bytes.Buffer
	if err := rerunChecker(fr, 1).Wait(&buf, "kiwiproject/kiwi", "abc123def456", time.Minute, time.Millisecond); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	rerun := fr.Calls[2]
	if got := rerun.Command + " " + strings.Join(rerun.Args, " "); got != "gh run rerun 1 --repo kiwiproject/kiwi --failed" {
		t.Errorf("unexpected re-run command: %s", got)
	}
	out := buf.String()
	for _, want := range []string{
		"CI kiwi: run 1 failed (conclusion: failure, https://github.com/kiwiproject/kiwi/actions/runs/1); asking GitHub to re-run the failed jobs (re-run 1 of 1)",
		"CI kiwi: run 1 waiting for the re-run to start",
		"CI kiwi: run 1 status: in_progress",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("expected %q in output:\n%s", want, out)
		}
	}
}

func TestGHChecker_rerunsAreLimited(t *testing.T) {
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)
	fr.AddResponse(&runner.Result{Stdout: runAt("completed", "failure", 1)}, nil)
	fr.AddResponse(&runner.Result{}, nil) // re-run 1
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)
	fr.AddResponse(&runner.Result{Stdout: runAt("completed", "failure", 2)}, nil)
	fr.AddResponse(&runner.Result{}, nil) // re-run 2
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)
	fr.AddResponse(&runner.Result{Stdout: runAt("completed", "failure", 3)}, nil)

	err := rerunChecker(fr, 2).Wait(&bytes.Buffer{}, "kiwiproject/kiwi", "abc123def456", time.Minute, time.Millisecond)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "still failing after 2 re-runs") {
		t.Errorf("expected the number of re-runs in the error: %v", err)
	}
	reruns := 0
	for _, c := range fr.Calls {
		if len(c.Args) > 1 && c.Args[1] == "rerun" {
			reruns++
		}
	}
	if reruns != 2 {
		t.Errorf("expected exactly 2 re-runs, got %d", reruns)
	}
}

func TestGHChecker_rerunnableConclusionsAreRerun(t *testing.T) {
	for _, conclusion := range []string{"failure", "timed_out", "cancelled", "startup_failure"} {
		t.Run(conclusion, func(t *testing.T) {
			fr := &runner.FakeRunner{}
			fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)
			fr.AddResponse(&runner.Result{Stdout: runAt("completed", conclusion, 1)}, nil)
			fr.AddResponse(&runner.Result{}, nil) // gh run rerun
			fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)
			fr.AddResponse(&runner.Result{Stdout: runAt("completed", "success", 2)}, nil)

			err := rerunChecker(fr, 1).Wait(&bytes.Buffer{}, "kiwiproject/kiwi", "abc123def456", time.Minute, time.Millisecond)
			if err != nil {
				t.Errorf("expected the re-run to be requested and to pass, got: %v", err)
			}
		})
	}
}

func TestGHChecker_otherConclusionsAreNotRerun(t *testing.T) {
	for _, conclusion := range []string{"action_required", "skipped", "neutral"} {
		t.Run(conclusion, func(t *testing.T) {
			fr := &runner.FakeRunner{}
			fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)
			fr.AddResponse(&runner.Result{Stdout: runAt("completed", conclusion, 1)}, nil)

			err := rerunChecker(fr, 1).Wait(&bytes.Buffer{}, "kiwiproject/kiwi", "abc123def456", time.Minute, time.Millisecond)
			if err == nil || !strings.Contains(err.Error(), conclusion) {
				t.Errorf("expected an immediate failure mentioning %q, got: %v", conclusion, err)
			}
			if fr.CallCount() != 2 {
				t.Errorf("expected no re-run (2 calls), got %d", fr.CallCount())
			}
		})
	}
}

func TestGHChecker_rerunFallsBackToAllJobs(t *testing.T) {
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)
	fr.AddResponse(&runner.Result{Stdout: runAt("completed", "startup_failure", 1)}, nil)
	fr.AddResponse(nil, errors.New("exit status 1")) // gh run rerun --failed: nothing to re-run
	fr.AddResponse(&runner.Result{}, nil)            // gh run rerun (all jobs)
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)
	fr.AddResponse(&runner.Result{Stdout: runAt("completed", "success", 2)}, nil)

	var buf bytes.Buffer
	if err := rerunChecker(fr, 1).Wait(&buf, "kiwiproject/kiwi", "abc123def456", time.Minute, time.Millisecond); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := strings.Join(fr.Calls[3].Args, " "); got != "run rerun 1 --repo kiwiproject/kiwi" {
		t.Errorf("expected the all-jobs re-run, got gh %s", got)
	}
	if !strings.Contains(buf.String(), "could not re-run only the failed jobs") || !strings.Contains(buf.String(), "asking GitHub to re-run all jobs") {
		t.Errorf("expected the fallback to be reported:\n%s", buf.String())
	}
}

func TestGHChecker_rerunRefusedReturnsTheCIFailure(t *testing.T) {
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)
	fr.AddResponse(&runner.Result{Stdout: runAt("completed", "failure", 1)}, nil)
	fr.AddResponse(nil, errors.New("HTTP 403 --failed"))
	fr.AddResponse(nil, errors.New("HTTP 403 all"))

	err := rerunChecker(fr, 1).Wait(&bytes.Buffer{}, "kiwiproject/kiwi", "abc123def456", time.Minute, time.Millisecond)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	for _, want := range []string{"CI failed for kiwiproject/kiwi", "conclusion: failure); could not re-run it", "HTTP 403 --failed", "HTTP 403 all"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("expected %q in error: %v", want, err)
		}
	}
	if fr.CallCount() != 4 {
		t.Errorf("expected no further attempts (4 calls), got %d", fr.CallCount())
	}
}

// slowViews delays every gh run view, so that a test can tell a deadline that
// restarts with each re-run from one that does not.
type slowViews struct {
	runner.Runner
	delay time.Duration
}

func (s slowViews) Run(opts runner.Options) (*runner.Result, error) {
	if len(opts.Args) > 1 && opts.Args[1] == "view" {
		time.Sleep(s.delay)
	}
	return s.Runner.Run(opts)
}

func TestGHChecker_eachRerunGetsAFreshDeadline(t *testing.T) {
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)
	fr.AddResponse(&runner.Result{Stdout: runAt("completed", "failure", 1)}, nil) // after 100ms
	fr.AddResponse(&runner.Result{}, nil)                                         // re-run
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)
	fr.AddResponse(&runner.Result{Stdout: runAt("completed", "failure", 1)}, nil) // 200ms: still the old attempt
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)
	fr.AddResponse(&runner.Result{Stdout: runAt("in_progress", "", 2)}, nil) // 300ms: past the original deadline
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)
	fr.AddResponse(&runner.Result{Stdout: runAt("completed", "success", 2)}, nil)

	checker := rerunChecker(slowViews{Runner: fr, delay: 100 * time.Millisecond}, 1)
	if err := checker.Wait(&bytes.Buffer{}, "kiwiproject/kiwi", "abc123def456", 250*time.Millisecond, time.Millisecond); err != nil {
		t.Fatalf("expected the re-run to get a fresh deadline, got: %v", err)
	}
}

// byRunRunner answers by run ID, since the order in which Wait views several
// runs is not fixed.
type byRunRunner struct {
	mu    sync.Mutex
	calls []string
}

func (b *byRunRunner) Run(opts runner.Options) (*runner.Result, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, strings.Join(opts.Args, " "))
	switch {
	case opts.Args[1] == "list":
		return &runner.Result{Stdout: runListTwo}, nil
	case opts.Args[1] == "view" && opts.Args[2] == "2":
		return &runner.Result{Stdout: runAt("completed", "success", 1)}, nil
	case opts.Args[1] == "view" && opts.Args[2] == "1":
		for _, c := range b.calls {
			if strings.HasPrefix(c, "run rerun 1 ") {
				return &runner.Result{Stdout: runAt("completed", "success", 2)}, nil
			}
		}
		return &runner.Result{Stdout: runAt("completed", "failure", 1)}, nil
	case opts.Args[1] == "rerun":
		return &runner.Result{}, nil
	}
	return nil, errors.New("unexpected call: " + strings.Join(opts.Args, " "))
}

func TestGHChecker_oneOfSeveralRunsIsRerun(t *testing.T) {
	br := &byRunRunner{}
	if err := rerunChecker(br, 1).Wait(&bytes.Buffer{}, "kiwiproject/kiwi", "abc123def456", time.Minute, time.Millisecond); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	reruns := 0
	for _, c := range br.calls {
		if strings.HasPrefix(c, "run rerun ") {
			reruns++
			if !strings.HasPrefix(c, "run rerun 1 ") {
				t.Errorf("only run 1 should be re-run, got gh %s", c)
			}
		}
	}
	if reruns != 1 {
		t.Errorf("expected one re-run, got %d", reruns)
	}
}

func TestGHChecker_messageColors_rerun(t *testing.T) {
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)
	fr.AddResponse(&runner.Result{Stdout: runAt("completed", "failure", 1)}, nil)
	fr.AddResponse(nil, errors.New("exit status 1")) // gh run rerun --failed
	fr.AddResponse(&runner.Result{}, nil)            // gh run rerun
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)
	fr.AddResponse(&runner.Result{Stdout: runAt("completed", "failure", 1)}, nil)
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)
	fr.AddResponse(&runner.Result{Stdout: runAt("completed", "success", 2)}, nil)

	var buf bytes.Buffer
	cw := color.NewWriter(&buf)
	if err := rerunChecker(fr, 1).Wait(cw, "kiwiproject/kiwi", "abc123def456", time.Minute, time.Millisecond); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := cw.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	colortest.Check(t, buf.String(),
		colortest.Want{Contains: "asking GitHub to re-run the failed jobs", Code: colortest.Yellow},
		colortest.Want{Contains: "could not re-run only the failed jobs", Code: colortest.Yellow},
		colortest.Want{Contains: "waiting for the re-run to start", Code: colortest.Dim},
	)
}

// If gh does not report an attempt number, a re-run is noticed by the run no
// longer being completed, instead of waiting for an attempt that never shows.
func TestGHChecker_rerunWithoutAnAttemptNumber(t *testing.T) {
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)
	fr.AddResponse(&runner.Result{Stdout: runFailure}, nil) // no attempt in the output
	fr.AddResponse(&runner.Result{}, nil)                   // gh run rerun --failed
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)
	fr.AddResponse(&runner.Result{Stdout: runInProgress}, nil)
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)
	fr.AddResponse(&runner.Result{Stdout: runSuccess}, nil)

	var buf bytes.Buffer
	if err := rerunChecker(fr, 1).Wait(&buf, "kiwiproject/kiwi", "abc123def456", time.Minute, time.Millisecond); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(buf.String(), "waiting for the re-run to start") {
		t.Errorf("there is no attempt number to wait for:\n%s", buf.String())
	}
}

// A re-run is also noticed when the run is in progress but still reports the
// old attempt number.
func TestGHChecker_rerunInProgressWithTheOldAttemptNumber(t *testing.T) {
	fr := &runner.FakeRunner{}
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)
	fr.AddResponse(&runner.Result{Stdout: runAt("completed", "failure", 1)}, nil)
	fr.AddResponse(&runner.Result{}, nil) // gh run rerun --failed
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)
	fr.AddResponse(&runner.Result{Stdout: runAt("in_progress", "", 1)}, nil)
	fr.AddResponse(&runner.Result{Stdout: runListOne}, nil)
	fr.AddResponse(&runner.Result{Stdout: runAt("completed", "success", 2)}, nil)

	if err := rerunChecker(fr, 1).Wait(&bytes.Buffer{}, "kiwiproject/kiwi", "abc123def456", time.Minute, time.Millisecond); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}
