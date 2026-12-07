package mavencentral

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const defaultBaseURL = "https://repo1.maven.org/maven2"

// defaultUserAgent names the tool when the caller does not give a more
// specific one. Maven Central answers 429 to Go's default User-Agent
// (Go-http-client/...) even for artifacts that exist, and Sonatype asks tools
// to identify themselves instead of using a generic client default.
const defaultUserAgent = "kiwi-star-deployer"

type Checker struct {
	baseURL   string
	client    *http.Client
	userAgent string
}

func New() *Checker {
	return NewWithBaseURL(defaultBaseURL)
}

func NewWithBaseURL(baseURL string) *Checker {
	return &Checker{
		baseURL:   baseURL,
		client:    &http.Client{Timeout: 15 * time.Second},
		userAgent: defaultUserAgent,
	}
}

// WithUserAgent sets the User-Agent sent with every check, such as the tool
// name and version, and returns c.
func (c *Checker) WithUserAgent(userAgent string) *Checker {
	c.userAgent = userAgent
	return c
}

func (c *Checker) ArtifactURL(groupID, artifactID, version string) string {
	groupPath := strings.ReplaceAll(groupID, ".", "/")
	return fmt.Sprintf("%s/%s/%s/%s/", c.baseURL, groupPath, artifactID, version)
}

// Available performs a single existence check (no polling). found reports
// whether the artifact version is present (HTTP 200) or definitely absent
// (HTTP 404); any other outcome — transport error, non-404 status — is
// returned as an error, meaning presence could not be determined. The body is
// drained before closing so the keep-alive connection is reusable across
// Wait's polling iterations.
func (c *Checker) Available(groupID, artifactID, version string) (found bool, err error) {
	url := c.ArtifactURL(groupID, artifactID, version)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", c.userAgent)
	resp, err := c.client.Do(req)
	if err != nil {
		return false, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	default:
		return false, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
}

// Wait polls Maven Central until the artifact is available or maxWait is exceeded.
// Progress messages are written to w.
func (c *Checker) Wait(w io.Writer, groupID, artifactID, version string, maxWait, interval time.Duration) error {
	fmt.Fprintf(w, "  checking Maven Central: %s %s (max wait: %v, retry every: %v)\n", artifactID, version, maxWait, interval)
	start := time.Now()
	deadline := start.Add(maxWait)
	for {
		found, err := c.Available(groupID, artifactID, version)
		if found {
			fmt.Fprintf(w, "  %s %s is now available in Maven Central (took %v)\n", artifactID, version, time.Since(start).Round(time.Second))
			return nil
		}
		notFound := err == nil
		if notFound {
			err = fmt.Errorf("HTTP %d", http.StatusNotFound)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s %s not available in Maven Central after %v: %w", artifactID, version, maxWait, err)
		}
		if notFound {
			fmt.Fprintf(w, "  not yet available, retrying in %v\n", interval)
		} else {
			// Anything but a plain 404 (a 429, say) is not "not published
			// yet", so say what happened instead of looking like a slow Central.
			fmt.Fprintf(w, "  could not check (%v), retrying in %v\n", err, interval)
		}
		time.Sleep(interval)
	}
}
