package flow

// loopdone.go — the hot-fix loop's completion gate (SPEC-08 §3.12a, TRBL-159).
//
// Promotion is not loop completion (the deploy leg's own header says it): the
// loop is done when the RUNNING binary reports the merged fix's revision AND
// the same fault class no longer reproduces — facts only the deploy leg
// measures. CompleteLoop is the path that makes loop completion PHYSICALLY
// require the leg's decision: it builds the deploy request from the spawn and
// the merge commit the promotion bound, asks the leg, and hands the decision
// back verbatim. It never closes a loop on its own authority, never invents a
// merge commit (an unreported one rides empty and the leg's own
// TROUBLE-DEPLOY-002 gate refuses it), and never runs the leg for a spawn
// that was never promoted.
//
// The gate's verdict is one `flow` record with stage=loop_done on every run —
// including refusals — so the loop's open/closed state is auditable from the
// ledger alone; the leg's own deploy record chain remains the deploy facts
// (AC-37's binding chain).

import (
	"context"

	"github.com/trouble-agent/trouble/internal/types"
)

// rememberPromotion stores the promotion a terminal decision produced, keyed
// by spawn id, so the completion gate binds exactly the merge commit the
// promotion carried (AC-37: one ledger walk binds merge commit → deploy →
// receipt). The registry is in-memory like the spawn registries; the promote
// records are the durable trail.
func (f *Flow) rememberPromotion(spawnID string, p types.Promotion) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.promotes[spawnID] = p
}

// CompleteLoop runs the hot-fix loop's completion gate for one spawn
// (SPEC-08 §3.12a, TRBL-159). The returned decision is the leg's own: LoopDone
// is true exactly when the leg recorded a deployed receipt, and a refusal
// surfaces the leg's typed error unchanged. A pending state keeps the loop
// open and returns a nil error — the state is recorded truthfully in both the
// decision and the ledger.
func (f *Flow) CompleteLoop(ctx context.Context, spawnID string) (types.DeployDecision, error) {
	f.mu.Lock()
	sp, ok := f.spawnSeq[spawnID]
	promo, hasPromo := f.promotes[spawnID]
	f.mu.Unlock()
	if !ok {
		// No spawn to bind a request to: the refusal is recorded, never silent.
		f.record(ctx, types.Incident{}, map[string]any{
			"stage": "loop_done", "decision": types.DeployStatusRefused,
			"reason": "unknown_spawn", "spawn_id": spawnID,
			"error_code": string(types.CodeFlow010),
		})
		return types.DeployDecision{
			Status: types.DeployStatusRefused, LoopDone: false,
			Reason: "unknown_spawn", ErrorCode: string(types.CodeFlow010),
		}, &flowError{Code: types.CodeFlow010, Msg: "unknown spawn id " + spawnID}
	}
	if !hasPromo || sp.State != types.SpawnPromoted {
		// The completion gate is the promoted fix's gate: a spawn that was
		// never promoted (or was discarded) has no merged fix to deploy and no
		// promotion-bound merge commit to chain, so the leg is not called at
		// all — a pending_human, leased or discarded spawn must never produce
		// a deploy attempt.
		f.record(ctx, types.Incident{ID: sp.Inc, Sig: sp.Sig}, map[string]any{
			"stage": "loop_done", "decision": types.DeployStatusRefused,
			"reason": "not_promoted", "spawn_id": sp.ID, "task_id": sp.TaskID,
			"repo": sp.Repo, "spawn_state": sp.State,
			"error_code": string(types.CodeFlow010),
		})
		return types.DeployDecision{
			Status: types.DeployStatusRefused, LoopDone: false,
			Reason: "not_promoted", ErrorCode: string(types.CodeFlow010),
		}, &flowError{Code: types.CodeFlow010, Msg: "spawn " + sp.ID + " has no promotion to complete (state " + sp.State + ")"}
	}
	// The request binds the promotion's OWN merge commit verbatim — the same
	// commit both promote records carry — never a re-queried or invented sha.
	req := types.DeployRequest{
		Inc: sp.Inc, Sig: sp.Sig, TaskID: sp.TaskID, SpawnID: sp.ID,
		Repo: sp.Repo, MergeCommit: promo.MergeCommit,
	}
	// The nil leg is a wired posture, not a skip: no [deploy] table means the
	// composition root exposed nil, and the leg's own nil gate refuses typed
	// TROUBLE-DEPLOY-001 with loop_done=false. The loop stays open honestly.
	dec, err := f.deps.Deploy.Deploy(ctx, req)
	payload := map[string]any{
		"stage": "loop_done", "decision": dec.Status, "loop_done": dec.LoopDone,
		"reason": dec.Reason, "task_id": sp.TaskID, "spawn_id": sp.ID,
		"repo": sp.Repo, "merge_commit": req.MergeCommit,
		"error_code": dec.ErrorCode,
	}
	if dec.ErrorCode == "" && err != nil {
		payload["error_code"] = errorCodeOf(err)
	}
	f.record(ctx, types.Incident{ID: sp.Inc, Sig: sp.Sig}, payload)
	return dec, err
}
