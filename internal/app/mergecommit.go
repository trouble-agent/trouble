package app

// mergecommit.go — the promotion path's merge-commit source at the composition
// root (SPEC-08 §3.12a, SPEC-12 §3.1h). The deploy leg refuses a request that
// names no merge commit (TROUBLE-DEPLOY-002), and the promotion path is the
// leg's caller: what it reports must come from the repo's own PR machinery,
// never from trouble. The `[merge_commit]` table declares, per repo, the argv
// whose stdout is that commit; the callback below is the only thing that runs
// it, at promotion time, and it fails loud and typed (TROUBLE-LIFECYCLE-001)
// when a configured source fails. With no source configured the callback is
// nil, the flow's own nil-safe getter reports the empty commit, and downstream
// behavior is exactly what shipped before this table existed.

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/trouble-agent/trouble/internal/lifecycle"
	"github.com/trouble-agent/trouble/internal/types"
)

// mergeCommitSourceError is the typed refusal for a CONFIGURED merge-commit
// source that failed (non-zero exit, start failure, timeout, or a declaration
// without a command). A repo with no configured source is NOT this error: its
// callback result is ("", nil), the honest empty.
type mergeCommitSourceError struct {
	Repo string
	Msg  string
}

func (e *mergeCommitSourceError) Error() string {
	return fmt.Sprintf("%s: merge_commit source for repo %q failed: %s",
		types.CodeLifecycle001, e.Repo, e.Msg)
}

// ErrorCode names the refusal's code (SPEC-INDEX §5 rule 3: a code a caller
// sees is also mirrored into the record that describes the failure).
func (e *mergeCommitSourceError) ErrorCode() types.ErrorCode { return types.CodeLifecycle001 }

// defaultMergeCommitTimeout bounds one source run when the key resolved none.
// A merge-commit read is a cheap repo query, not a deploy action, so the
// default is seconds — the deploy leg's own 10m action bound does not carry.
const defaultMergeCommitTimeout = 10 * time.Second

// mergeCommitSource builds the flow's Deps.MergeCommit callback from the
// resolved `[merge_commit]` table. No source configured anywhere → nil, so the
// Deps seam stays nil and the shipped posture is unchanged. The source runs at
// promotion time: its stdout (trimmed) is the merge commit the promotion record
// binds; an empty output is an honest ("", nil) — the machinery reported
// nothing, and trouble records exactly that instead of inventing a sha.
func mergeCommitSource(cfg lifecycle.Config) func(types.SpawnRequest) (string, error) {
	sources := cfg.MergeCommit.Sources
	if len(sources) == 0 {
		return nil
	}
	timeout := defaultMergeCommitTimeout
	if d := cfg.MergeCommit.Timeout.Std(); d > 0 {
		timeout = d
	}
	return func(sp types.SpawnRequest) (string, error) {
		argv, ok := sources[sp.Repo]
		if !ok {
			return "", nil // no source for this repo: the honest empty
		}
		if len(argv) == 0 {
			return "", &mergeCommitSourceError{Repo: sp.Repo, Msg: "declares no command"}
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Env = append(os.Environ(), "TROUBLE_MERGE_REPO="+sp.Repo, "TROUBLE_MERGE_TASK_ID="+sp.TaskID,
			"TROUBLE_MERGE_SPAWN_ID="+sp.ID, "TROUBLE_MERGE_WORKTREE="+sp.Worktree)
		var out bytes.Buffer
		cmd.Stdout = &out
		if err := cmd.Run(); err != nil {
			return "", &mergeCommitSourceError{Repo: sp.Repo, Msg: err.Error()}
		}
		return strings.TrimSpace(out.String()), nil
	}
}
