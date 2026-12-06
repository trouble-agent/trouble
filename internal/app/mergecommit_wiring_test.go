package app

// mergecommit_wiring_test.go — the composition root's merge-commit callback
// (SPEC-08 §3.12a, SPEC-12 §3.1h, TRBL-160). The callback exists exactly when
// a source is configured, runs the declared argv at call time, reports the
// honest empty for an unconfigured repo or an empty report, and fails typed
// TROUBLE-LIFECYCLE-001 when a configured source fails.

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/trouble-agent/trouble/internal/lifecycle"
	"github.com/trouble-agent/trouble/internal/types"
)

func TestMergeCommitResolvedConfigReachesFlowDeps(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	body := "[merge_commit.sources]\n\"/srv/repo\" = [\"printenv\", \"TROUBLE_MERGE_TASK_ID\"]\n"
	if err := os.WriteFile(p, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	r, err := lifecycle.Resolve(nil, nil, p)
	if err != nil {
		t.Fatal(err)
	}
	d := &Daemon{Cfg: r.Config}
	deps := flowDeps(d, &Subsystems{}, "host", types.Actor{}, Clock{}, nil)
	if deps.MergeCommit == nil {
		t.Fatal("resolved source not wired")
	}
	got, err := deps.MergeCommit(types.SpawnRequest{Repo: "/srv/repo", TaskID: "tsk-proof"})
	if err != nil || got != "tsk-proof" {
		t.Fatalf("source = %q, %v", got, err)
	}
}

func TestMergeCommitSourceWiring(t *testing.T) {
	if got := mergeCommitSource(lifecycle.Config{}); got != nil {
		t.Fatal("expected nil source")
	}

	// A configured source runs at call time: its trimmed stdout is the merge
	// commit the promotion binds.
	cfg := lifecycle.Config{}
	cfg.MergeCommit.Sources = map[string][]string{}
	cfg.MergeCommit.Sources["/srv/src/payment-api"] = []string{"echo", "4f2c1d3e4b5a6c7d"}
	src := mergeCommitSource(cfg)
	if src == nil {
		t.Fatalf("a configured source must build the callback")
	}
	got, err := src(types.SpawnRequest{Repo: "/srv/src/payment-api"})
	if err != nil {
		t.Fatalf("source run: %v", err)
	}
	if got != "4f2c1d3e4b5a6c7d" {
		t.Fatalf("merge commit = %q, want the source's stdout trimmed", got)
	}

	// A repo with no declared source reports the honest empty — never a
	// borrowed sha, never an error.
	got, err = src(types.SpawnRequest{Repo: "/srv/src/other"})
	if got != "" || err != nil {
		t.Fatalf("unconfigured repo = (%q, %v), want the honest empty", got, err)
	}

	// An empty report is the honest empty too: exit 0 with no stdout.
	cfg.MergeCommit.Sources["/srv/src/quiet"] = []string{"true"}
	got, err = src(types.SpawnRequest{Repo: "/srv/src/quiet"})
	if got != "" || err != nil {
		t.Fatalf("empty source output = (%q, %v), want (\"\", nil)", got, err)
	}

	// A configured source that FAILS is the typed TROUBLE-LIFECYCLE-001
	// refusal: errors.As-targetable, code-carrying, naming the repo.
	cfg.MergeCommit.Sources["/srv/src/broken"] = []string{"false"}
	_, err = src(types.SpawnRequest{Repo: "/srv/src/broken"})
	if err == nil {
		t.Fatalf("a failing configured source must return the typed error")
	}
	var merr *mergeCommitSourceError
	if !errors.As(err, &merr) {
		t.Fatalf("err = %v, want *mergeCommitSourceError", err)
	}
	if merr.ErrorCode() != types.CodeLifecycle001 {
		t.Fatalf("ErrorCode = %v, want TROUBLE-LIFECYCLE-001", merr.ErrorCode())
	}
	if merr.Repo != "/srv/src/broken" || !strings.Contains(err.Error(), string(types.CodeLifecycle001)) {
		t.Fatalf("error must name the repo and carry the code: %v", err)
	}

	// A start failure (no such command) fails typed as well.
	cfg.MergeCommit.Sources["/srv/src/absent"] = []string{"trouble-no-such-binary-4f2c"}
	if _, err := src(types.SpawnRequest{Repo: "/srv/src/absent"}); err == nil {
		t.Fatalf("a source that cannot start must return the typed error")
	} else {
		var merr *mergeCommitSourceError
		if !errors.As(err, &merr) {
			t.Fatalf("err = %v, want *mergeCommitSourceError", err)
		}
	}
}
