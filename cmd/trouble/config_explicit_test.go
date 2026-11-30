package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TRBL-145: an explicitly selected config file that cannot serve as
// configuration must be refused, never silently replaced by the operator
// default. Both documented spellings (--config and the mechanical
// --config_path of SPEC-12 §2.5) are the operator NAMING a file, so both arms
// must refuse a missing file and an empty one with TROUBLE-LIFECYCLE-018 naming
// the requested path — the same rule the daemon applies at boot (§3.1g).
func TestConfigExplainRefusesExplicitUnavailableConfig(t *testing.T) {
	base := t.TempDir()
	missing := filepath.Join(base, "no-such-config.yaml")
	empty := filepath.Join(base, "empty.toml")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatalf("write empty config: %v", err)
	}
	comments := filepath.Join(base, "comments.toml")
	if err := os.WriteFile(comments, []byte("# only comments\n"), 0o600); err != nil {
		t.Fatalf("write comment-only config: %v", err)
	}
	cases := []struct {
		name string
		args []string
		path string
	}{
		{"config-missing", []string{"config", "explain", "--config", missing}, missing},
		{"config-equals-missing", []string{"config", "explain", "--config=" + missing}, missing},
		{"config_path-missing", []string{"config", "explain", "--config_path", missing}, missing},
		{"config_path-equals-missing", []string{"config", "explain", "--config_path=" + missing}, missing},
		{"config-empty", []string{"config", "explain", "--config", empty}, empty},
		{"config_path-empty", []string{"config", "explain", "--config_path", empty}, empty},
		{"config-comments-only", []string{"config", "explain", "--config", comments}, comments},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, code := runCaptured(t, tc.args...)
			if code != 13 {
				t.Fatalf("exit = %d, want 13; stdout=%q stderr=%q", code, stdout, stderr)
			}
			if !strings.Contains(stderr, "TROUBLE-LIFECYCLE-018") {
				t.Fatalf("stderr = %q, want the typed configuration refusal", stderr)
			}
			if !strings.Contains(stderr, tc.path) {
				t.Fatalf("stderr = %q, want the requested path %q named", stderr, tc.path)
			}
			if stdout != "" {
				t.Fatalf("refused selection still emitted config rows: %q", stdout)
			}
		})
	}
}

// The no-regression half: with no config selector on argv and no file at the
// discovered location, resolution must keep working as defaults mode — the
// documented optional-discovery behaviour of SPEC-12 §3.1g.
func TestConfigExplainWithoutFlagServesDefaults(t *testing.T) {
	base := t.TempDir()
	t.Setenv("TROUBLE_CONFIG_PATH", filepath.Join(base, "absent", "config.toml"))
	stdout, stderr, code := runCaptured(t, "config", "explain")
	if code != 0 {
		t.Fatalf("no-flag explain exit = %d, want 0; stderr=%q", code, stderr)
	}
	rows := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
	if len(rows) < 100 {
		t.Fatalf("no-flag explain printed %d rows, want the full defaults dump", len(rows))
	}
	if !strings.Contains(stdout, "state_root") || !strings.Contains(stdout, "builtin") {
		t.Fatalf("defaults dump is missing a builtin row: %q", rows[0])
	}
}

// A readable explicit file still resolves, and the mechanical spelling stays a
// resolved row (SPEC-12 §2.5) — the refusal must not have turned explicit
// selection into a blanket error.
func TestConfigExplainExplicitReadableConfigStillResolves(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "state")
	cfg := filepath.Join(base, "config.toml")
	if err := os.WriteFile(cfg, []byte("state_root = \""+root+"\"\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	stdout, stderr, code := runCaptured(t, "config", "explain", "--config_path", cfg, "--key", "state_root,config_path")
	if code != 0 {
		t.Fatalf("explicit readable config exit = %d, want 0; stderr=%q", code, stderr)
	}
	if !strings.Contains(stdout, root) {
		t.Fatalf("output = %q, want the file's state_root %q", stdout, root)
	}
	if !strings.Contains(stdout, cfg) || !strings.Contains(stdout, "flag") {
		t.Fatalf("output = %q, want config_path reported as the flag-chosen %q", stdout, cfg)
	}
}
