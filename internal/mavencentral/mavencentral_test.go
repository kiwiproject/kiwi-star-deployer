package mavencentral_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kiwiproject/kiwi-star-deployer/internal/color"
	"github.com/kiwiproject/kiwi-star-deployer/internal/mavencentral"
)

func TestArtifactURL(t *testing.T) {
	c := mavencentral.New()
	got := c.ArtifactURL("org.kiwiproject", "kiwi", "2.5.1")
	want := "https://repo1.maven.org/maven2/org/kiwiproject/kiwi/2.5.1/"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestAvailable_distinguishesFoundAbsentAndError(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		wantFound bool
		wantErr   bool
	}{
		{name: "found", status: http.StatusOK, wantFound: true},
		{name: "definitely absent", status: http.StatusNotFound},
		{name: "server error is not absence", status: http.StatusServiceUnavailable, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
			}))
			defer ts.Close()

			found, err := mavencentral.NewWithBaseURL(ts.URL).Available("org.kiwiproject", "kiwi", "2.5.1")
			if found != tt.wantFound {
				t.Errorf("found: got %v, want %v", found, tt.wantFound)
			}
			if (err != nil) != tt.wantErr {
				t.Errorf("err: got %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestWait_availableImmediately(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	c := mavencentral.NewWithBaseURL(ts.URL)
	var buf bytes.Buffer
	err := c.Wait(&buf, "org.kiwiproject", "kiwi", "2.5.1", time.Minute, time.Second)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(buf.String(), "kiwi 2.5.1 is now available in Maven Central (took") {
		t.Errorf("expected availability message in output:\n%s", buf.String())
	}
}

func TestWait_availableAfterRetry(t *testing.T) {
	calls := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls < 3 {
			w.WriteHeader(http.StatusNotFound)
		} else {
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer ts.Close()

	c := mavencentral.NewWithBaseURL(ts.URL)
	var buf bytes.Buffer
	err := c.Wait(&buf, "org.kiwiproject", "kiwi", "2.5.1", time.Minute, time.Millisecond)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if calls < 3 {
		t.Errorf("expected at least 3 calls, got %d", calls)
	}
	if !strings.Contains(buf.String(), "kiwi 2.5.1 is now available in Maven Central (took") {
		t.Errorf("expected availability message in output:\n%s", buf.String())
	}
}

func TestWait_timeout(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ts.Close()

	c := mavencentral.NewWithBaseURL(ts.URL)
	var buf bytes.Buffer
	err := c.Wait(&buf, "org.kiwiproject", "kiwi", "2.5.1", 50*time.Millisecond, time.Millisecond)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if strings.Contains(buf.String(), "is now available") {
		t.Errorf("expected no availability message on timeout:\n%s", buf.String())
	}
}

// Maven Central answers 429 to Go's default User-Agent, so the checker must
// always say who it is.
func TestAvailable_sendsAnIdentifyingUserAgent(t *testing.T) {
	var got string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.UserAgent()
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	tests := []struct {
		name    string
		checker *mavencentral.Checker
		want    string
	}{
		{"default", mavencentral.NewWithBaseURL(ts.URL), "kiwi-star-deployer"},
		{"given", mavencentral.NewWithBaseURL(ts.URL).WithUserAgent("kiwi-star-deployer/1.2.3 (+https://example.org)"), "kiwi-star-deployer/1.2.3 (+https://example.org)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := tt.checker.Available("org.kiwiproject", "kiwi", "2.5.1"); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("User-Agent = %q, want %q", got, tt.want)
			}
			if strings.HasPrefix(got, "Go-http-client") {
				t.Errorf("User-Agent %q is Go's default", got)
			}
		})
	}
}

func TestWait_saysWhenACheckFailsInsteadOfThePackageBeingMissing(t *testing.T) {
	calls := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch calls {
		case 1:
			w.WriteHeader(http.StatusTooManyRequests)
		case 2:
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer ts.Close()

	c := mavencentral.NewWithBaseURL(ts.URL)
	var buf bytes.Buffer
	err := c.Wait(&buf, "org.kiwiproject", "kiwi", "2.5.1", time.Minute, time.Millisecond)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "could not check (HTTP 429), retrying in") {
		t.Errorf("expected the 429 to be reported in:\n%s", out)
	}
	if !strings.Contains(out, "not yet available, retrying in") {
		t.Errorf("expected a 404 to still read 'not yet available' in:\n%s", out)
	}
}

// A library's captured output is printed to the console when the library
// fails, and the console is colored by matching the start of each line (see the
// internal/color package comment). A failed check is a warning, so it is
// yellow; an ordinary wait for a 404 stays plain.
func TestWait_failedCheckIsYellowAndPlainWaitIsNot(t *testing.T) {
	const yellow = "\x1b[33m"
	calls := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch calls {
		case 1:
			w.WriteHeader(http.StatusTooManyRequests)
		case 2:
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer ts.Close()

	var colored bytes.Buffer
	cw := color.NewWriter(&colored)
	err := mavencentral.NewWithBaseURL(ts.URL).Wait(cw, "org.kiwiproject", "kiwi", "2.5.1", time.Minute, time.Millisecond)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := cw.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	var sawFailedCheck, sawPlainWait bool
	for _, line := range strings.Split(colored.String(), "\n") {
		switch {
		case strings.Contains(line, "could not check"):
			sawFailedCheck = true
			if !strings.HasPrefix(line, yellow) {
				t.Errorf("expected the failed check to be yellow: %q", line)
			}
		case strings.Contains(line, "not yet available"):
			sawPlainWait = true
			if strings.Contains(line, "\x1b[") {
				t.Errorf("expected the 404 wait to be uncolored: %q", line)
			}
		}
	}
	if !sawFailedCheck || !sawPlainWait {
		t.Errorf("expected both kinds of line, got:\n%s", colored.String())
	}
}
