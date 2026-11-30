package lifecycle

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/trouble-agent/trouble/internal/types"
)

func TestExplicitConfigRefusesUnavailableFile(t *testing.T) {
	dir := t.TempDir()
	unreadable := filepath.Join(dir, "unreadable.toml")
	if err := os.WriteFile(unreadable, []byte("state_root = \"x\"\n"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(unreadable, 0o600) })
	empty := filepath.Join(dir, "empty.toml")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	comments := filepath.Join(dir, "comments.toml")
	if err := os.WriteFile(comments, []byte("# nothing configured here\n\n   \n# still nothing\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, path, reason string
	}{
		{"missing", filepath.Join(dir, "missing.toml"), "no such file"},
		{"unreadable", unreadable, "permission denied"},
		{"directory", dir, "is a directory"},
		{"empty", "", "no such file"},
		{"empty-file", empty, "carries no configuration"},
		{"comments-only", comments, "carries no configuration"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "unreadable" {
				f, err := os.Open(tc.path)
				if err == nil {
					_ = f.Close()
					t.Skip("current credentials can read mode 000")
				}
			}
			_, err := ResolveExplicit(nil, nil, tc.path)
			if !errors.Is(err, types.CodeLifecycle018) || !strings.Contains(err.Error(), tc.path) || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("ResolveExplicit(%q): %v", tc.path, err)
			}
		})
	}
	if _, err := Resolve(nil, nil, filepath.Join(dir, "missing.toml")); err != nil {
		t.Fatalf("optional discovery: %v", err)
	}
}

// TestExplicitSelectionAcceptsReadableFileAndDiscoveryToleratesEmpty pins both
// sides of the SPEC-12 §3.1g.1 asymmetry: a file that EXISTS and was explicitly
// selected resolves normally (the refusal is about the file's state, never
// about explicit mode as such), while an empty file found at the implicit
// location is the documented no-configuration state and resolves on compiled
// defaults exactly as an absent file does.
func TestExplicitSelectionAcceptsReadableFileAndDiscoveryToleratesEmpty(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "state")
	good := filepath.Join(dir, "good.toml")
	if err := os.WriteFile(good, []byte("state_root = \""+root+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := ResolveExplicit(nil, nil, good)
	if err != nil {
		t.Fatalf("explicit readable file: %v", err)
	}
	if res.Config.StateRoot != root {
		t.Fatalf("state_root = %q, want %q", res.Config.StateRoot, root)
	}

	empty := filepath.Join(dir, "discovered-empty.toml")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err = Resolve(nil, nil, empty)
	if err != nil {
		t.Fatalf("implicit empty discovery: %v", err)
	}
	var got *types.ConfigValue
	for i := range res.Values {
		if res.Values[i].Key == "state_root" {
			got = &res.Values[i]
		}
	}
	if got == nil {
		t.Fatal("state_root row missing from the resolved dump")
	}
	if got.Source != "default" || got.SourceRef != "builtin" {
		t.Fatalf("implicit empty file resolved state_root from %q/%q, want default/builtin", got.Source, got.SourceRef)
	}
}
