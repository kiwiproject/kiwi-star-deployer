package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kiwiproject/kiwi-star-deployer/internal/config"
)

func TestLoad_parsesValidConfig(t *testing.T) {
	cfg, err := config.Load("testdata/valid.toml")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.Settings.Workspace != "/tmp/test-workspace" {
		t.Errorf("workspace: got %q, want /tmp/test-workspace", cfg.Settings.Workspace)
	}
	if cfg.Settings.GroupID != "org.example" {
		t.Errorf("group_id: got %q, want org.example", cfg.Settings.GroupID)
	}
	if cfg.Settings.ChangelogScript != "gkc" {
		t.Errorf("changelog_script: got %q, want gkc", cfg.Settings.ChangelogScript)
	}
	if cfg.Settings.MavenCentralMaxWait != config.Duration(30*time.Minute) {
		t.Errorf("max wait: got %v, want 30m", time.Duration(cfg.Settings.MavenCentralMaxWait))
	}
	if cfg.Settings.MavenCentralPollInterval != config.Duration(15*time.Second) {
		t.Errorf("poll interval: got %v, want 15s", time.Duration(cfg.Settings.MavenCentralPollInterval))
	}
	if len(cfg.Libraries) != 4 {
		t.Errorf("libraries: got %d, want 4", len(cfg.Libraries))
	}

	parent, ok := cfg.Libraries["kiwi-parent"]
	if !ok {
		t.Fatal("missing library kiwi-parent")
	}
	if parent.Repo != "kiwiproject/kiwi-parent" {
		t.Errorf("kiwi-parent repo: got %q", parent.Repo)
	}
	if parent.Type != config.TypeParentPOM {
		t.Errorf("kiwi-parent type: got %q, want %q", parent.Type, config.TypeParentPOM)
	}

	bom, ok := cfg.Libraries["kiwi-bom"]
	if !ok {
		t.Fatal("missing library kiwi-bom")
	}
	if len(bom.DependsOn) != 1 || bom.DependsOn[0] != "kiwi-parent" {
		t.Errorf("kiwi-bom depends_on: got %v, want [kiwi-parent]", bom.DependsOn)
	}

}

func TestLoad_appliesDefaultWorkspace(t *testing.T) {
	cfg, err := config.Load("testdata/minimal.toml")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(home, ".kiwi-star-deployer/workspace")
	if cfg.Settings.Workspace != want {
		t.Errorf("workspace: got %q, want %q", cfg.Settings.Workspace, want)
	}
}

func TestLoad_appliesDefaultTimeouts(t *testing.T) {
	cfg, err := config.Load("testdata/minimal.toml")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Settings.MavenCentralMaxWait != config.Duration(60*time.Minute) {
		t.Errorf("max wait: got %v, want 1h", time.Duration(cfg.Settings.MavenCentralMaxWait))
	}
	if cfg.Settings.MavenCentralPollInterval != config.Duration(30*time.Second) {
		t.Errorf("poll interval: got %v, want 30s", time.Duration(cfg.Settings.MavenCentralPollInterval))
	}
}

func TestLoad_appliesDefaultCIPollInterval(t *testing.T) {
	cfg, err := config.Load("testdata/minimal.toml")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Settings.CIPollInterval != config.Duration(time.Minute) {
		t.Errorf("CI poll interval: got %v, want 1m", time.Duration(cfg.Settings.CIPollInterval))
	}
}

func TestLoad_appliesDefaultStatePath(t *testing.T) {
	cfg, err := config.Load("testdata/minimal.toml")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(home, ".kiwi-star-deployer/state.json")
	if cfg.Settings.StatePath != want {
		t.Errorf("state_path: got %q, want %q", cfg.Settings.StatePath, want)
	}
}

func TestLoad_appliesDefaultGroupID(t *testing.T) {
	cfg, err := config.Load("testdata/minimal.toml")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Settings.GroupID != "org.kiwiproject" {
		t.Errorf("group_id: got %q, want org.kiwiproject", cfg.Settings.GroupID)
	}
}

func TestLoad_appliesDefaultChangelogScript(t *testing.T) {
	cfg, err := config.Load("testdata/minimal.toml")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Settings.ChangelogScript != ".generate-kiwi-changelog" {
		t.Errorf("changelog_script: got %q, want .generate-kiwi-changelog", cfg.Settings.ChangelogScript)
	}
}

func TestLoad_appliesDefaultDependencyBumpIssueLabel(t *testing.T) {
	cfg, err := config.Load("testdata/minimal.toml")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Settings.DependencyBumpIssueLabel != "dependencies" {
		t.Errorf("dependency_bump_issue_label: got %q, want dependencies", cfg.Settings.DependencyBumpIssueLabel)
	}
}

func TestLoad_appliesExplicitDependencyBumpIssueLabel(t *testing.T) {
	path := writeTempTOML(t, `
[library.kiwi]
repo = "kiwiproject/kiwi"

[settings]
dependency_bump_issue_label = "dep-bump"
`)
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Settings.DependencyBumpIssueLabel != "dep-bump" {
		t.Errorf("dependency_bump_issue_label: got %q, want dep-bump", cfg.Settings.DependencyBumpIssueLabel)
	}
}

func TestLoad_expandsTildeInChangelogScript(t *testing.T) {
	path := writeTempTOML(t, `
[library.kiwi]
repo = "kiwiproject/kiwi"

[settings]
changelog_script = "~/scripts/.generate-kiwi-changelog"
`)
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(home, "scripts/.generate-kiwi-changelog")
	if cfg.Settings.ChangelogScript != want {
		t.Errorf("changelog_script: got %q, want %q", cfg.Settings.ChangelogScript, want)
	}
}

func TestLoad_unrecognizedKeyIsError(t *testing.T) {
	_, err := config.Load(writeTempTOML(t, `
[library.kiwi]
repo = "kiwiproject/kiwi"

[release.overrides]
kiwi = "1.0.0"
`))
	if err == nil {
		t.Fatal("expected error for unrecognized key, got nil")
	}
	if !strings.Contains(err.Error(), "unrecognized") {
		t.Errorf("expected 'unrecognized' in error, got: %v", err)
	}
}

func TestLoad_fileNotFound(t *testing.T) {
	_, err := config.Load("testdata/nonexistent.toml")
	if err == nil {
		t.Fatal("expected error for missing file, got nil")
	}
}

func TestLoad_validationErrors(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wantErr string
	}{
		{
			name: "unknown dependency",
			content: `
[library.kiwi]
repo = "kiwiproject/kiwi"
depends_on = ["nonexistent"]
`,
			wantErr: `unknown dependency "nonexistent"`,
		},
		{
			name: "self dependency",
			content: `
[library.kiwi]
repo = "kiwiproject/kiwi"
depends_on = ["kiwi"]
`,
			wantErr: "depends on itself",
		},
		{
			name: "multiple library-boms",
			content: `
[library.kiwi-libraries-bom]
repo = "kiwiproject/kiwi-libraries-bom"
type = "library-bom"

[library.other-bom]
repo = "kiwiproject/other-bom"
type = "library-bom"
`,
			wantErr: `at most one library may have type "library-bom"`,
		},
		{
			name: "dependency on the library-bom",
			content: `
[library.kiwi-libraries-bom]
repo = "kiwiproject/kiwi-libraries-bom"
type = "library-bom"

[library.elucidation]
repo = "kiwiproject/elucidation"
depends_on = ["kiwi-libraries-bom"]
`,
			wantErr: "libraries that depend on the BOM are not supported",
		},
		{
			name: "missing repo",
			content: `
[library.kiwi]
depends_on = []
`,
			wantErr: "repo is required",
		},
		{
			name: "invalid type",
			content: `
[library.kiwi]
repo = "kiwiproject/kiwi"
type = "unknown-type"
`,
			wantErr: `invalid type "unknown-type"`,
		},
		{
			name: "maven_release_timeout negative",
			content: `
[library.kiwi]
repo = "kiwiproject/kiwi"

[settings]
maven_release_timeout = "-1s"
`,
			wantErr: "maven_release_timeout must be positive",
		},
		{
			name: "maven_central_max_wait negative",
			content: `
[library.kiwi]
repo = "kiwiproject/kiwi"

[settings]
maven_central_max_wait = "-1s"
`,
			wantErr: "maven_central_max_wait must be positive",
		},
		{
			name: "maven_central_poll_interval negative",
			content: `
[library.kiwi]
repo = "kiwiproject/kiwi"

[settings]
maven_central_poll_interval = "-1s"
`,
			wantErr: "maven_central_poll_interval must be positive",
		},
		{
			name: "ci_max_wait negative",
			content: `
[library.kiwi]
repo = "kiwiproject/kiwi"

[settings]
ci_max_wait = "-1s"
`,
			wantErr: "ci_max_wait must be positive",
		},
		{
			name: "ci_poll_interval negative",
			content: `
[library.kiwi]
repo = "kiwiproject/kiwi"

[settings]
ci_poll_interval = "-1s"
`,
			wantErr: "ci_poll_interval must be positive",
		},
		{
			name: "ci_rerun_attempts negative",
			content: `
[library.kiwi]
repo = "kiwiproject/kiwi"

[settings]
ci_rerun_attempts = -1
`,
			wantErr: "ci_rerun_attempts must not be negative",
		},
		{
			name: "log_retention_days negative",
			content: `
[library.kiwi]
repo = "kiwiproject/kiwi"

[settings]
log_retention_days = -1
`,
			wantErr: "log_retention_days must not be negative",
		},
		{
			name: "log_retention_days too large",
			content: `
[library.kiwi]
repo = "kiwiproject/kiwi"

[settings]
log_retention_days = 999999999
`,
			wantErr: "log_retention_days must be at most",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeTempTOML(t, tt.content)
			_, err := config.Load(path)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("expected error containing %q\ngot: %v", tt.wantErr, err)
			}
		})
	}
}

func writeTempTOML(t *testing.T, content string) string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "*.toml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(content); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return f.Name()
}

func TestLoad_ciRerunAttempts(t *testing.T) {
	tests := []struct {
		name     string
		settings string
		want     int
	}{
		{"unset means one re-run", "", 1},
		{"zero turns re-runs off", "ci_rerun_attempts = 0", 0},
		{"positive is kept", "ci_rerun_attempts = 2", 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeTempTOML(t, "[library.kiwi]\nrepo = \"kiwiproject/kiwi\"\n\n[settings]\n"+tt.settings+"\n")
			cfg, err := config.Load(path)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if cfg.Settings.CIRerunAttempts != tt.want {
				t.Errorf("ci_rerun_attempts: got %d, want %d", cfg.Settings.CIRerunAttempts, tt.want)
			}
		})
	}
}

func TestLoad_ciRerunAttemptsDefaultsWithoutASettingsTable(t *testing.T) {
	cfg, err := config.Load("testdata/minimal.toml")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Settings.CIRerunAttempts != 1 {
		t.Errorf("ci_rerun_attempts: got %d, want 1", cfg.Settings.CIRerunAttempts)
	}
}
