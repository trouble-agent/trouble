package flow

// promote_merge_commit_test.go — the deploy leg's binding substrate at the
// flow level (SPEC-08 §3.12a, TRBL-160 / AC of that row). A promotion binds
// merge_commit from the deps seam: a reported sha rides the promotion and BOTH
// promote ledger records; an unreported sha records the honest empty, and the
// deploy request built from it is refused typed TROUBLE-DEPLOY-002 with
// loop_done=false; a CONFIGURED source that fails surfaces its typed error
// unchanged and records the failure with the source's code.

import (
	"context"
	"errors"
	"testing"

	"github.com/trouble-agent/trouble/internal/deploy"
	"github.com/trouble-agent/trouble/internal/types"
)

// fakeMergeCommitSourceError mirrors the composition root's typed source
// refusal (the app's error cannot be imported here — app imports flow): a
// typed error carrying its TROUBLE-LIFECYCLE code by accessor.
type fakeMergeCommitSourceError struct{ msg string }

func (e *fakeMergeCommitSourceError) Error() string {
	return string(types.CodeLifecycle001) + ": " + e.msg
}

func (e *fakeMergeCommitSourceError) ErrorCode() types.ErrorCode { return types.CodeLifecycle001 }

// promoteRecord returns the promote-stage payload of the given record kind.
func promoteRecord(fx *fixture, k types.RecordKind) map[string]any {
	for _, d := range fx.rec.ofKind(k) {
		if s, ok := d.Payload["stage"].(string); ok && s == "promote" {
			return d.Payload
		}
	}
	fx.t.Fatalf("no %s record with stage=promote", k)
	return nil
}

func TestPromoteMergeCommitBinding(t *testing.T) {
	ctx := context.Background()

	// (a) A reported merge sha binds on the promotion AND on both promote
	// ledger records — the chain the deploy leg's gate reads (AC-37's head).
	fx := newFixture(t, nil)
	const sha = "4f2c1d3e4b5a6c7d8e9f0a1b2c3d4e5f6a7b8c9d"
	fx.mergeCommit = func(types.SpawnRequest) (string, error) { return sha, nil }
	sp, err := fx.flow.Spawn(ctx, fx.spawnReq(""))
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	p, err := fx.flow.Promote(ctx, sp.ID, "promote")
	if err != nil {
		t.Fatalf("Promote: %v", err)
	}
	mustEqual(t, p.MergeCommit, sha, "promotion merge commit")
	mustEqual(t, promoteRecord(fx, types.KSpawn)["merge_commit"], sha, "spawn promote record merge_commit")
	mustEqual(t, promoteRecord(fx, types.KFlow)["merge_commit"], sha, "flow promote record merge_commit")

	// (b) An unreported sha records the honest empty — and the deploy request
	// built from that promotion is refused typed TROUBLE-DEPLOY-002 with the
	// loop open. The refusal chain is the record's proof, never a silence.
	fx2 := newFixture(t, nil)
	fx2.mergeCommit = func(types.SpawnRequest) (string, error) { return "", nil }
	sp2, err := fx2.flow.Spawn(ctx, fx2.spawnReq(""))
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	p2, err := fx2.flow.Promote(ctx, sp2.ID, "promote")
	if err != nil {
		t.Fatalf("Promote: %v", err)
	}
	mustEqual(t, p2.MergeCommit, "", "unreported merge commit stays empty")
	mustEqual(t, promoteRecord(fx2, types.KSpawn)["merge_commit"], "", "spawn promote record empty merge_commit")
	mustEqual(t, promoteRecord(fx2, types.KFlow)["merge_commit"], "", "flow promote record empty merge_commit")

	rec := &fakeRecorder{}
	leg, err := deploy.New(types.DeployConfig{
		Enabled: true,
		Targets: []types.DeployTarget{{Repo: fx2.repo, Binary: "bin", Command: []string{"deploy"}}},
	})
	if err != nil {
		t.Fatalf("deploy.New: %v", err)
	}
	leg.SetDeps(deploy.Deps{Recorder: rec})
	dec, err := leg.Deploy(ctx, types.DeployRequest{
		Inc: p2.Inc, Sig: sp2.Sig, TaskID: p2.TaskID, SpawnID: sp2.ID,
		Repo: fx2.repo, MergeCommit: p2.MergeCommit,
	})
	if err == nil {
		t.Fatalf("a deploy request with an empty merge commit must be refused")
	}
	var derr *deploy.Error
	if !errors.As(err, &derr) || derr.Code != types.CodeDeploy002 {
		t.Fatalf("err = %v, want typed TROUBLE-DEPLOY-002", err)
	}
	mustEqual(t, dec.ErrorCode, string(types.CodeDeploy002), "refusal decision code")
	mustEqual(t, dec.LoopDone, false, "refusal keeps the loop open")
	ref := rec.last(types.KDeploy)
	if ref == nil {
		t.Fatalf("the refusal must be recorded, never silent")
	}
	mustEqual(t, ref["reason"], "merge_commit_missing", "refusal reason")
	mustEqual(t, ref["loop_done"], false, "refusal record loop_done")
	mustEqual(t, ref["merge_commit"], "", "refusal record carries the empty commit verbatim")

	// (c) A configured source that FAILS is a broken substrate, not an empty
	// one: the typed error surfaces unchanged and the failure is recorded
	// with the source's code — no promotion, no forged binding.
	fx3 := newFixture(t, nil)
	fx3.mergeCommit = func(types.SpawnRequest) (string, error) {
		return "", &fakeMergeCommitSourceError{msg: "source command exited 1"}
	}
	sp3, err := fx3.flow.Spawn(ctx, fx3.spawnReq(""))
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if _, err := fx3.flow.Promote(ctx, sp3.ID, "promote"); err == nil {
		t.Fatalf("a failed configured source must fail the promotion")
	} else {
		var serr *fakeMergeCommitSourceError
		if !errors.As(err, &serr) {
			t.Fatalf("err = %v, want the source's typed error surfaced unchanged", err)
		}
	}
	fail := promoteRecord(fx3, types.KFlow)
	mustEqual(t, fail["decision"], "failed", "source failure decision")
	mustEqual(t, fail["reason"], "merge_commit_source_failed", "source failure reason")
	mustEqual(t, fail["error_code"], string(types.CodeLifecycle001), "source failure carries the typed code")

	// (d) The nil seam (no source configured anywhere) is the shipped posture:
	// the promotion records the empty commit and nothing else changes.
	fx4 := newFixture(t, nil)
	fx4.flow.deps.MergeCommit = nil
	sp4, err := fx4.flow.Spawn(ctx, fx4.spawnReq(""))
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	p4, err := fx4.flow.Promote(ctx, sp4.ID, "promote")
	if err != nil {
		t.Fatalf("Promote: %v", err)
	}
	mustEqual(t, p4.MergeCommit, "", "nil seam keeps the honest empty")
	mustEqual(t, p4.Decision, types.PromoteDone, "nil seam promotes as before")
	mustEqual(t, fx4.skills.candidates, 1, "nil seam emits the skill candidate as before")
}
