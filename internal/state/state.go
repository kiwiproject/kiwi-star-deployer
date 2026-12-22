package state

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"text/tabwriter"
	"time"
)

const (
	StepMavenRelease  = "maven-release"
	StepCentralVerify = "maven-central-verify"
	StepChangelog     = "changelog"
	StepPOMUpdate     = "pom-update"
	StepCIVerify      = "ci-verify"
)

type State struct {
	RunID     string           `json:"run_id"`
	LogDir    string           `json:"log_dir,omitempty"`
	Completed []CompletedEntry `json:"completed"`
	Failed    *FailedEntry     `json:"failed,omitempty"`
}

type CompletedEntry struct {
	Library     string    `json:"library"`
	Version     string    `json:"version"`
	CompletedAt time.Time `json:"completed_at"`
	// DurationSeconds is how long the library's release took. It is zero for
	// libraries that were skipped, and for entries written before it existed.
	DurationSeconds int64 `json:"duration_seconds,omitempty"`
}

type FailedEntry struct {
	Library string `json:"library"`
	Step    string `json:"step"`
	Error   string `json:"error"`
}

// Writer writes release state to a JSON file. A nil *Writer is valid and
// silently discards all writes.
type Writer struct {
	path  string
	mu    sync.Mutex
	state State
}

// New creates a Writer and initializes the state file at path with the given
// runID. Any existing file is overwritten.
func New(path, runID string) (*Writer, error) {
	w := &Writer{
		path: path,
		state: State{
			RunID:     runID,
			Completed: []CompletedEntry{},
		},
	}
	return w, w.flush()
}

// Resume creates a Writer that continues a previous run. The original RunID,
// LogDir, and completed entries are preserved. The failed entry is cleared so
// the resumed run starts fresh from where it left off. prev must not be nil.
func Resume(path string, prev *State) (*Writer, error) {
	if prev == nil {
		return nil, fmt.Errorf("Resume: prev state must not be nil")
	}
	completed := make([]CompletedEntry, len(prev.Completed))
	copy(completed, prev.Completed)
	w := &Writer{
		path: path,
		state: State{
			RunID:     prev.RunID,
			LogDir:    prev.LogDir,
			Completed: completed,
		},
	}
	return w, w.flush()
}

// RecordCompleted appends a completed entry and flushes to disk. Safe to call
// from concurrent goroutines. If the library already has a completed entry
// (a resumed run re-records the libraries it skips as already completed),
// the existing entry is kept unchanged so the original completion time is
// preserved and the file never accumulates duplicates.
func (w *Writer) RecordCompleted(library, version string) error {
	return w.RecordCompletedAfter(library, version, 0)
}

// RecordCompletedAfter is RecordCompleted for a library whose release took
// elapsed, which is saved to the nearest second.
func (w *Writer) RecordCompletedAfter(library, version string, elapsed time.Duration) error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, e := range w.state.Completed {
		if e.Library == library {
			return nil
		}
	}
	w.state.Completed = append(w.state.Completed, CompletedEntry{
		Library:         library,
		Version:         version,
		CompletedAt:     time.Now().UTC(),
		DurationSeconds: int64(elapsed.Round(time.Second) / time.Second),
	})
	w.state.Failed = nil
	return w.flush()
}

// RecordFailed sets the failed entry and flushes to disk.
func (w *Writer) RecordFailed(library, step, errMsg string) error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.state.Failed = &FailedEntry{
		Library: library,
		Step:    step,
		Error:   errMsg,
	}
	return w.flush()
}

// Archive writes the current state to destDir/state.json. It is intended to be
// called at the end of a run (via defer) so the log directory is self-contained.
func (w *Writer) Archive(destDir string) error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	data, err := json.MarshalIndent(w.state, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(destDir, "state-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, filepath.Join(destDir, "state.json"))
}

// LogDir returns the log directory most recently recorded via SetLogDir.
func (w *Writer) LogDir() string {
	if w == nil {
		return ""
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state.LogDir
}

// SetLogDir records the log directory for this run and flushes to disk.
func (w *Writer) SetLogDir(dir string) error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.state.LogDir = dir
	return w.flush()
}

// Print writes a human-readable summary of s to w.
func Print(w io.Writer, s *State) {
	fmt.Fprintf(w, "Run: %s\n\nCompleted:\n", s.RunID)
	if len(s.Completed) == 0 {
		fmt.Fprintf(w, "  (none)\n")
	} else {
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		for _, e := range s.Completed {
			fmt.Fprintf(tw, "  %s\t%s\t%s", e.Library, e.Version, e.CompletedAt.Format(time.RFC3339))
			if e.DurationSeconds > 0 {
				fmt.Fprintf(tw, "\t%s", time.Duration(e.DurationSeconds)*time.Second)
			}
			fmt.Fprintln(tw)
		}
		_ = tw.Flush()
	}
	if d, ok := elapsed(s); ok {
		fmt.Fprintf(w, "\nElapsed: %s (run start to last completion)\n", d)
	}
	if s.Failed != nil {
		fmt.Fprintf(w, "\nFailed:\n")
		fmt.Fprintf(w, "  library:  %s\n", s.Failed.Library)
		fmt.Fprintf(w, "  step:     %s\n", s.Failed.Step)
		fmt.Fprintf(w, "  error:    %s\n", s.Failed.Error)
	}
}

// elapsed returns how long it was from the start of the run, which is its run
// id, to the last library that completed. It is not the sum of the library
// durations, because the libraries of a stage release in parallel. A run that
// was resumed keeps its run id, so the time between its sessions is included.
// The second result is false when nothing has completed or the run id is not
// a time or is later than the last completion, so that status never fails or
// shows a negative time over this line.
func elapsed(s *State) (time.Duration, bool) {
	start, err := time.Parse(time.RFC3339, s.RunID)
	if err != nil || len(s.Completed) == 0 {
		return 0, false
	}
	last := s.Completed[0].CompletedAt
	for _, e := range s.Completed[1:] {
		if e.CompletedAt.After(last) {
			last = e.CompletedAt
		}
	}
	if last.Before(start) {
		return 0, false
	}
	return last.Sub(start).Round(time.Second), true
}

// Load reads and parses the state file at path.
func Load(path string) (*State, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var s State
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

func (w *Writer) flush() error {
	data, err := json.MarshalIndent(w.state, "", "  ")
	if err != nil {
		return err
	}
	// Write to a temp file in the same directory then rename atomically so a
	// concurrent status read always sees a complete JSON file, never a partial one.
	tmp, err := os.CreateTemp(filepath.Dir(w.path), "state-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, w.path)
}
