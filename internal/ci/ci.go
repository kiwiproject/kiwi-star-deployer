package ci

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/kiwiproject/kiwi-star-deployer/internal/runner"
)

// repoFlag is the gh flag that names the repository.
const repoFlag = "--repo"

// GHChecker verifies GitHub Actions CI passes after a POM update push.
// It polls gh run list to discover runs triggered by the push commit, then
// polls gh run view until all discovered runs complete successfully.
type GHChecker struct {
	Runner runner.Runner
	// MaxPollErrors is how many gh poll calls in a row may fail before Wait
	// gives up. Zero or less means defaultMaxPollErrors (3).
	MaxPollErrors int
	// MaxReruns is how many times Wait re-runs a failed run before reporting
	// the failure. Zero or less never re-runs.
	MaxReruns int
}

// defaultMaxPollErrors tolerates the occasional transient gh failure (a
// GitHub 5xx or a network blip) without failing a wait that may already have
// run for many minutes.
const defaultMaxPollErrors = 3

type ghRun struct {
	DatabaseID int64  `json:"databaseId"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	// Attempt counts how many times the run has been run; a re-run keeps the
	// run's ID and raises this.
	Attempt int `json:"attempt"`
}

// rerunnable says whether a run that completed with this conclusion is worth
// re-running: a failure, and the conclusions that can come from GitHub or its
// runners rather than from the code (a timeout, a cancelled or never started
// run). action_required waits for a person to approve it, and a skipped or
// neutral run is not flakiness, so those are reported at once.
func rerunnable(conclusion string) bool {
	switch conclusion {
	case "failure", "timed_out", "cancelled", "startup_failure":
		return true
	}
	return false
}

// Wait blocks until all push-triggered CI runs for commitSHA on repo succeed,
// or until maxWait is exceeded. An error is returned if any run fails or times out.
//
// A run that completes with a re-runnable conclusion is re-run, up to
// MaxReruns times, and waited for again under the same ID; each re-run gets a
// fresh maxWait.
//
// listRuns is called on every poll cycle so that runs which appear shortly after
// the push (due to GitHub queuing delay) are not missed.
//
// A failed gh call does not end the wait by itself: it is reported and the next
// cycle tries again, and only MaxPollErrors failed cycles in a row return the
// error. Polling only reads, so repeating it is always safe.
func (c *GHChecker) Wait(w io.Writer, repo, commitSHA string, maxWait, interval time.Duration) error {
	tag := ciTag(repo)
	deadline := time.Now().Add(maxWait)
	shortSHA := commitSHA
	if len(shortSHA) > 8 {
		shortSHA = shortSHA[:8]
	}

	// known tracks all run IDs ever seen; pending tracks those not yet completed.
	// Separating them prevents a completed run from being re-queued if listRuns
	// keeps returning it in subsequent cycles.
	known := make(map[int64]struct{})
	pending := make(map[int64]struct{})

	// reruns counts the re-runs requested for each run, and rerunAttempt is the
	// attempt number a re-run will show once it has started: until the run
	// reports it, a completed result is the old attempt's, not a new failure.
	reruns := make(map[int64]int)
	rerunAttempt := make(map[int64]int)

	// checkedWorkflows ensures the active-workflow query runs at most once,
	// the first time a poll finds no runs.
	checkedWorkflows := false

	maxPollErrors := c.MaxPollErrors
	if maxPollErrors <= 0 {
		maxPollErrors = defaultMaxPollErrors
	}
	pollErrors := 0
	cycleFailed := false
	var lastPollErr error
	// pollFailed records a failed gh call; several failures in one cycle count
	// once. It returns err once maxPollErrors cycles in a row have failed, and
	// nil when the wait should carry on.
	pollFailed := func(err error) error {
		lastPollErr = err
		if !cycleFailed {
			cycleFailed = true
			pollErrors++
		}
		if pollErrors >= maxPollErrors {
			if pollErrors > 1 {
				return fmt.Errorf("%w (giving up after %d failed polls in a row)", err, pollErrors)
			}
			return err
		}
		fmt.Fprintf(w, "    %s poll failed (%v); will retry (failure %d of %d allowed in a row)\n", tag, err, pollErrors, maxPollErrors)
		return nil
	}
	timedOut := func(msg string) error {
		if lastPollErr != nil {
			return fmt.Errorf("%s (last poll error: %v)", msg, lastPollErr)
		}
		return errors.New(msg)
	}

	for {
		if !cycleFailed {
			pollErrors = 0
		}
		cycleFailed = false

		if time.Now().After(deadline) {
			if len(known) == 0 {
				return timedOut(fmt.Sprintf("timed out waiting for CI run to appear for %s@%s", repo, shortSHA))
			}
			return timedOut(fmt.Sprintf("timed out waiting for CI to complete for %s", repo))
		}

		ids, err := c.listRuns(repo, commitSHA)
		if err != nil {
			if err := pollFailed(err); err != nil {
				return err
			}
			time.Sleep(interval)
			continue
		}
		for _, id := range ids {
			if _, exists := known[id]; !exists {
				known[id] = struct{}{}
				pending[id] = struct{}{}
			}
		}

		if len(known) == 0 {
			if !checkedWorkflows {
				checkedWorkflows = true
				active, err := c.hasActiveWorkflows(repo)
				switch {
				case err != nil:
					fmt.Fprintf(w, "    %s could not check workflows for %s (%v); continuing to wait\n", tag, repo, err)
				case !active:
					fmt.Fprintf(w, "    %s %s has no active workflows; skipping CI verification\n", tag, repo)
					return nil
				}
			}
			fmt.Fprintf(w, "    %s waiting for run to appear for %s...\n", tag, repo)
			time.Sleep(interval)
			continue
		}

		for id := range pending {
			run, err := c.viewRun(repo, id)
			if err != nil {
				if err := pollFailed(err); err != nil {
					return err
				}
				continue
			}
			if want := rerunAttempt[id]; want > 0 {
				// A run that is no longer completed has started its re-run
				// whatever attempt number it reports.
				if run.Attempt < want && run.Status == "completed" {
					fmt.Fprintf(w, "    %s run %d waiting for the re-run to start\n", tag, id)
					continue
				}
				delete(rerunAttempt, id)
			}
			if run.Status != "completed" {
				fmt.Fprintf(w, "    %s run %d status: %s\n", tag, id, run.Status)
				continue
			}
			if run.Conclusion != "success" {
				url := fmt.Sprintf("https://github.com/%s/actions/runs/%d", repo, id)
				msg := fmt.Sprintf("CI failed for %s (run %d: %s conclusion: %s", repo, id, url, run.Conclusion)
				if reruns[id] > 0 {
					msg += fmt.Sprintf(", still failing after %d re-run%s", reruns[id], plural(reruns[id]))
				}
				msg += ")"
				if !rerunnable(run.Conclusion) || reruns[id] >= c.MaxReruns {
					return errors.New(msg)
				}
				fmt.Fprintf(w, "    %s run %d failed (conclusion: %s, %s); asking GitHub to re-run the failed jobs (re-run %d of %d)\n", tag,
					id, run.Conclusion, url, reruns[id]+1, c.MaxReruns)
				if err := c.rerun(w, repo, id); err != nil {
					return fmt.Errorf("%s; could not re-run it: %w", msg, err)
				}
				reruns[id]++
				// Without an attempt number in the output there is nothing to
				// wait for, and the re-run is picked up by its status.
				if run.Attempt > 0 {
					rerunAttempt[id] = run.Attempt + 1
				}
				// The deadline is shared by all the runs, so a re-run of one
				// restarts it for every run still pending.
				deadline = time.Now().Add(maxWait)
				continue
			}
			delete(pending, id)
		}

		if len(pending) == 0 {
			return nil
		}

		time.Sleep(interval)
	}
}

// hasActiveWorkflows reports whether repo has any active GitHub Actions
// workflows. It distinguishes a repo with no CI at all — where there is
// nothing to wait for and the POM update push will never produce a run —
// from one whose runs simply have not appeared yet.
func (c *GHChecker) hasActiveWorkflows(repo string) (bool, error) {
	result, err := c.Runner.Run(runner.Options{
		Command: "gh",
		Args: []string{
			"api",
			"repos/" + repo + "/actions/workflows",
			"--jq", `[.workflows[] | select(.state == "active")] | length`,
		},
	})
	if err != nil {
		return false, fmt.Errorf("gh api workflows: %w", err)
	}
	count, err := strconv.Atoi(strings.TrimSpace(result.Stdout))
	if err != nil {
		return false, fmt.Errorf("parsing workflow count %q: %w", strings.TrimSpace(result.Stdout), err)
	}
	return count > 0, nil
}

func (c *GHChecker) listRuns(repo, commitSHA string) ([]int64, error) {
	result, err := c.Runner.Run(runner.Options{
		Command: "gh",
		Args: []string{
			"run", "list",
			repoFlag, repo,
			"--commit", commitSHA,
			"--event", "push",
			"--json", "databaseId,status",
			"--limit", "10",
		},
	})
	if err != nil {
		return nil, fmt.Errorf("gh run list: %w", err)
	}
	var runs []ghRun
	if err := json.Unmarshal([]byte(strings.TrimSpace(result.Stdout)), &runs); err != nil {
		return nil, fmt.Errorf("parsing gh run list output: %w", err)
	}
	ids := make([]int64, len(runs))
	for i, r := range runs {
		ids[i] = r.DatabaseID
	}
	return ids, nil
}

func (c *GHChecker) viewRun(repo string, runID int64) (*ghRun, error) {
	result, err := c.Runner.Run(runner.Options{
		Command: "gh",
		Args: []string{
			"run", "view",
			fmt.Sprintf("%d", runID),
			repoFlag, repo,
			"--json", "status,conclusion,attempt",
		},
	})
	if err != nil {
		return nil, fmt.Errorf("gh run view %d: %w", runID, err)
	}
	var run ghRun
	if err := json.Unmarshal([]byte(strings.TrimSpace(result.Stdout)), &run); err != nil {
		return nil, fmt.Errorf("parsing gh run view output: %w", err)
	}
	return &run, nil
}

// ciTag is the prefix of every CI line, naming the library (the repository
// name without its owner) so that lines from libraries checked at the same
// time can be told apart.
func ciTag(repo string) string {
	return "CI " + path.Base(repo) + ":"
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// rerun asks GitHub to re-run the failed jobs of a run. GitHub's documentation
// does not say what that does for a run that was cancelled, timed out or never
// started (which may have no jobs), so if it is refused, all jobs are re-run.
func (c *GHChecker) rerun(w io.Writer, repo string, runID int64) error {
	id := strconv.FormatInt(runID, 10)
	_, err := c.Runner.Run(runner.Options{
		Command: "gh",
		Args:    []string{"run", "rerun", id, repoFlag, repo, "--failed"},
	})
	if err == nil {
		return nil
	}
	tag := ciTag(repo)
	fmt.Fprintf(w, "    %s run %d could not re-run only the failed jobs (%v); asking GitHub to re-run all jobs\n", tag, runID, err)
	if _, allErr := c.Runner.Run(runner.Options{
		Command: "gh",
		Args:    []string{"run", "rerun", id, repoFlag, repo},
	}); allErr != nil {
		return fmt.Errorf("gh run rerun %s --failed: %v; gh run rerun %s: %w", id, err, id, allErr)
	}
	return nil
}
