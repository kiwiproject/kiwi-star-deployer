package checkversions

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/kiwiproject/kiwi-star-deployer/internal/config"
	"github.com/kiwiproject/kiwi-star-deployer/internal/parallel"
	"github.com/kiwiproject/kiwi-star-deployer/internal/pom"
	"github.com/kiwiproject/kiwi-star-deployer/internal/runner"
)

// maxConcurrentChecks bounds how many libraries are checked at once. Each
// check makes two gh api calls, so this caps concurrent GitHub requests at
// twice this value — friendly to API rate limits while collapsing the
// otherwise fully sequential wall-clock time.
const maxConcurrentChecks = 8

// Result holds the outcome of a single version check.
type Result struct {
	Name        string
	OK          bool
	WantVersion string // release version derived from pom (e.g. "2.5.1")
	Message     string // non-empty on failure
	Warning     string // non-empty when OK but the milestone still has open issues
}

// milestone is an open GitHub milestone: its title and how many issues and
// pull requests in it are still open.
type milestone struct {
	Title      string `json:"title"`
	OpenIssues int    `json:"open_issues"`
	URL        string `json:"html_url"`
}

// RunAll checks every library in libs concurrently (bounded by
// maxConcurrentChecks) and returns results sorted by library name. A library
// whose matching milestone still has open issues or pull requests fails the
// check when blockOnOpenIssues is true; otherwise it passes with a Warning.
func RunAll(r runner.Runner, libs map[string]config.Library, blockOnOpenIssues bool) []Result {
	return parallel.ForEachLibrary(libs, maxConcurrentChecks, func(name string, lib config.Library) Result {
		return check(r, name, lib.Repo, blockOnOpenIssues)
	})
}

// AllPassed returns true if every result passed.
func AllPassed(results []Result) bool {
	for _, r := range results {
		if !r.OK {
			return false
		}
	}
	return true
}

// Print writes a formatted pass/warn/fail table to w.
func Print(w io.Writer, results []Result) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, r := range results {
		status := "[PASS]"
		msg := ""
		switch {
		case !r.OK:
			status = "[FAIL]"
			msg = r.Message
		case r.Warning != "":
			status = "[WARN]"
			msg = r.Warning
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", status, r.Name, r.WantVersion, msg)
	}
	_ = tw.Flush()
}

func check(r runner.Runner, name, repo string, blockOnOpenIssues bool) Result {
	result := Result{Name: name}

	pomVersion, err := fetchPomVersion(r, repo)
	if err != nil {
		result.Message = fmt.Sprintf("could not fetch pom.xml: %v", err)
		return result
	}

	if !strings.HasSuffix(pomVersion, "-SNAPSHOT") {
		result.Message = fmt.Sprintf("pom version %q is not a SNAPSHOT", pomVersion)
		return result
	}

	wantVersion := strings.TrimSuffix(pomVersion, "-SNAPSHOT")
	result.WantVersion = wantVersion

	milestones, err := fetchOpenMilestones(r, repo)
	if err != nil {
		result.Message = fmt.Sprintf("could not fetch milestones: %v", err)
		return result
	}

	for _, m := range milestones {
		if m.Title == wantVersion {
			return checkOpenIssues(result, m, blockOnOpenIssues)
		}
	}

	if len(milestones) == 0 {
		result.Message = fmt.Sprintf("pom says %s but no open milestones found", wantVersion)
	} else {
		titles := make([]string, len(milestones))
		for i, m := range milestones {
			titles[i] = m.Title
		}
		result.Message = fmt.Sprintf("pom says %s but open milestones are: %s", wantVersion, strings.Join(titles, ", "))
	}
	return result
}

// checkOpenIssues finishes a check whose POM version has a matching open
// milestone. The milestone being released should have nothing left in it, so
// open issues or pull requests are reported: as a failure when they should
// block the release, as a warning otherwise.
func checkOpenIssues(result Result, m milestone, blockOnOpenIssues bool) Result {
	if m.OpenIssues == 0 {
		result.OK = true
		return result
	}
	noun := "open issue or PR"
	if m.OpenIssues > 1 {
		noun = "open issues or PRs"
	}
	detail := fmt.Sprintf("milestone %s has %d %s", m.Title, m.OpenIssues, noun)
	if m.URL != "" {
		detail += ": " + m.URL
	}
	if blockOnOpenIssues {
		result.Message = detail + " (finish or move them, or pass --allow-open-issues to release anyway)"
		return result
	}
	result.OK = true
	result.Warning = detail
	return result
}

func fetchPomVersion(r runner.Runner, repo string) (string, error) {
	res, err := r.Run(runner.Options{
		Command: "gh",
		Args:    []string{"api", "repos/" + repo + "/contents/pom.xml"},
	})
	if err != nil {
		return "", err
	}

	var payload struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	if err := json.Unmarshal([]byte(res.Stdout), &payload); err != nil {
		return "", fmt.Errorf("parsing response: %w", err)
	}
	if payload.Encoding != "base64" {
		return "", fmt.Errorf("unexpected encoding %q", payload.Encoding)
	}

	// GitHub includes newlines in the base64 content.
	decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(payload.Content, "\n", ""))
	if err != nil {
		return "", fmt.Errorf("decoding pom.xml: %w", err)
	}

	version, err := pom.ParseVersion(bytes.NewReader(decoded))
	if err != nil {
		return "", fmt.Errorf("reading version: %w", err)
	}
	return version, nil
}

func fetchOpenMilestones(r runner.Runner, repo string) ([]milestone, error) {
	res, err := r.Run(runner.Options{
		Command: "gh",
		Args:    []string{"api", "repos/" + repo + "/milestones?state=open"},
	})
	if err != nil {
		return nil, err
	}

	var milestones []milestone
	if err := json.Unmarshal([]byte(res.Stdout), &milestones); err != nil {
		return nil, fmt.Errorf("parsing milestones: %w", err)
	}
	return milestones, nil
}
