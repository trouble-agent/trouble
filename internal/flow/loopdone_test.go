package flow

// loopdone_test.go — the loop-completion gate proven through the flow path
// (SPEC-08 §3.12a, TRBL-159). The deploy leg's own battery
// (internal/deploy/deploy_test.go) pins the leg's semantics; this file pins
// the WIRING: loop completion is a real leg call — a resolved incident whose
// fix is merged but whose running binary still reports the pre-fix revision
// yields loop_done=false over the leg's deploy_pending chain, and the same
// incident yields loop_done=true once the leg returns a deployed receipt. The
// gate runs the REAL deploy.Leg over fixture binaries (a file whose whole
// content is the revision, the shape deploy_test uses) and the production
// runner — a fake decision source would prove nothing about the gate.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/trouble-agent/trouble/internal/deploy"
	"github.com/trouble-agent/trouble/internal/types"
)

// The fixture revisions: what the running binary reports before the fix
// reaches it, and the merge commit the promotion binds.
const (
	behindRev = "1111111111111111111111111111111111111111"
	fixedRev  = "2222222222222222222222222222222222222222"
)

// revFileProbe reads a fixture "binary": its whole content is the revision.
// The real debug/buildinfo probe is proven end-to-end in the deploy package.
type revFileProbe struct{}

func (revFileProbe) Revision(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	rev := strings.ToLower(strings.TrimSpace(string(b)))
	if rev == "" {
		return "", fmt.Errorf("binary %s carries no revision", path)
	}
	return rev, nil
}

func writeRevFile(t *testing.T, path, rev string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(rev+"\n"), 0o644); err != nil {
		t.Fatalf("write fixture revision %s: %v", path, err)
	}
}

// gateLeg builds the REAL deploy leg the completion gate runs against: one
// enabled target over fixture binaries and the production runner. The deploy
// action is guarded by a file: without it the action runs, exits 0 and
// deploys nothing (the binary stays behind); with it the fixed build is
// copied over the deployed path and the fault-class marker appears. Returns
// the leg, its recorder, and the two fixture paths.
func gateLeg(t *testing.T, repo string) (*deploy.Leg, *fakeRecorder, string, string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "payment-api")
	fixed := filepath.Join(dir, "payment-api@fixed")
	ready := filepath.Join(dir, "fix-ready.check")
	marker := filepath.Join(dir, "fault-gone.check")
	writeRevFile(t, bin, behindRev)
	writeRevFile(t, fixed, fixedRev)
	script := filepath.Join(dir, "deploy.sh")
	body := "#!/bin/sh\n" +
		"if [ -f " + ready + " ]; then cp -f " + fixed + " " + bin +
		" && touch " + marker + "; fi\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write deploy script: %v", err)
	}
	leg, err := deploy.New(types.DeployConfig{
		Enabled: true,
		Targets: []types.DeployTarget{{
			Repo:       repo,
			Binary:     bin,
			Command:    []string{script},
			ReceiptCmd: []string{"test", "-f", marker},
		}},
	})
	if err != nil {
		t.Fatalf("deploy.New: %v", err)
	}
	rec := &fakeRecorder{}
	leg.SetDeps(deploy.Deps{Recorder: rec, Probe: revFileProbe{}, Actors: deploy.ActorInfo{ID: "troubled"}})
	return leg, rec, ready, marker
}

// legStatuses lists the status values of the leg's deploy records, in order.
func legStatuses(rec *fakeRecorder) []string {
	out := []string{}
	for _, d := range rec.ofKind(types.KDeploy) {
		s, _ := d.Payload["status"].(string)
		out = append(out, s)
	}
	return out
}

// loopDoneRecord returns the gate's LAST stage=loop_done payload of the given
// record kind (its most recent verdict).
func loopDoneRecord(rec *fakeRecorder, k types.RecordKind) map[string]any {
	var last map[string]any
	for _, d := range rec.ofKind(k) {
		if s, _ := d.Payload["stage"].(string); s == "loop_done" {
			last = d.Payload
		}
	}
	return last
}

// TestCompleteLoopRequiresTheDeployDecision is the gate itself, both arms of
// AC-37 through the flow completion path: binary behind the merge keeps the
// loop open with the deploy_pending chain and no deployed record; the same
// incident closes once the leg returns a deployed receipt.
func TestCompleteLoopRequiresTheDeployDecision(t *testing.T) {
	ctx := context.Background()

	fx := newFixture(t, nil)
	fx.mergeCommit = func(types.SpawnRequest) (string, error) { return fixedRev, nil }
	leg, legRec, ready, _ := gateLeg(t, fx.repo)
	fx.flow.deps.Deploy = leg

	sp, err := fx.flow.Spawn(ctx, fx.spawnReq(""))
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	p, err := fx.flow.Promote(ctx, sp.ID, "promote")
	if err != nil {
		t.Fatalf("Promote: %v", err)
	}
	mustEqual(t, p.Decision, types.PromoteDone, "promotion decision")
	mustEqual(t, p.MergeCommit, fixedRev, "promotion merge commit")

	// (1) The running binary still reports the pre-fix revision and the
	// deploy action cannot close the gap yet: the gate hands back
	// deploy_pending with loop_done=false, the leg's record chain is
	// deploy_pending only (never deployed), and every deploy record binds the
	// promotion's merge commit (AC-37's chain).
	dec, err := fx.flow.CompleteLoop(ctx, sp.ID)
	if err != nil {
		t.Fatalf("a pending deploy is a recorded state, not an error: %v", err)
	}
	mustEqual(t, dec.Status, types.DeployStatusPending, "decision status")
	if dec.LoopDone {
		t.Fatalf("the loop must NOT be done while the running binary is behind the merge")
	}
	got := legStatuses(legRec)
	if len(got) == 0 || got[0] != types.DeployStatusPending {
		t.Fatalf("leg records = %v, want the gate to have run the leg (deploy_pending first)", got)
	}
	for _, d := range legRec.ofKind(types.KDeploy) {
		if d.Payload["status"] == types.DeployStatusDone {
			t.Fatalf("the leg recorded a deployed receipt while the binary was behind: %v", d.Payload)
		}
		if d.Payload["merge_commit"] != fixedRev {
			t.Fatalf("deploy record does not bind the promotion's merge commit: %v", d.Payload["merge_commit"])
		}
	}
	first := legRec.ofKind(types.KDeploy)[0]
	mustEqual(t, first.Payload["reason"], "running_binary_behind_merge", "first pending reason")
	mustEqual(t, first.Payload["running_revision"], behindRev, "the pre-fix revision the binary reports")
	lr := loopDoneRecord(fx.rec, types.KFlow)
	if lr == nil {
		t.Fatalf("the gate must record its verdict as a flow record with stage=loop_done")
	}
	mustEqual(t, lr["decision"], types.DeployStatusPending, "gate record decision")
	mustEqual(t, lr["loop_done"], false, "gate record loop_done")
	mustEqual(t, lr["merge_commit"], fixedRev, "gate record merge commit")
	mustEqual(t, lr["spawn_id"], sp.ID, "gate record spawn id")

	// (2) The SAME incident, the leg now able to deploy the fixed build and
	// the fault class gone (the marker its re-probe checks): the gate returns
	// the deployed receipt and closes the loop.
	if err := os.WriteFile(ready, []byte("ok"), 0o644); err != nil {
		t.Fatalf("arm the fixture deploy: %v", err)
	}
	dec2, err := fx.flow.CompleteLoop(ctx, sp.ID)
	if err != nil {
		t.Fatalf("CompleteLoop after the deploy: %v", err)
	}
	mustEqual(t, dec2.Status, types.DeployStatusDone, "decision status")
	if !dec2.LoopDone {
		t.Fatalf("the loop must be done once the leg returns a deployed receipt")
	}
	if dec2.Receipt == nil || !dec2.Receipt.Recovered || dec2.Receipt.Revision != fixedRev {
		t.Fatalf("receipt = %+v, want revision=%s recovered=true", dec2.Receipt, fixedRev)
	}
	last := legRec.last(types.KDeploy)
	if last == nil || last["status"] != types.DeployStatusDone {
		t.Fatalf("last leg record = %v, want deployed", last)
	}
	mustEqual(t, last["receipt_revision"], fixedRev, "receipt revision")
	mustEqual(t, last["recovered"], true, "receipt recovery")
	mustEqual(t, last["receipt_exit"], 0, "receipt exit")
	lr2 := loopDoneRecord(fx.rec, types.KFlow)
	mustEqual(t, lr2["loop_done"], true, "gate record loop_done after the deployed receipt")
	mustEqual(t, lr2["spawn_id"], sp.ID, "the closed loop is the same incident's")
}

// TestLoopCompletionGateOnTheProductionPath is AC-3's wiring proof: the gate
// is driven by the PRODUCTION path — this test never calls CompleteLoop.
// Half 1 is the spawn state machine's terminal transition: Spawn then Promote
// runs the gate, and a merged fix whose running binary still reports the
// pre-fix revision yields loop_done=false over the leg's deploy_pending
// chain. Half 2 is the flow's own run loop: Run's drain sweep re-asks the
// gate, and once the leg returns a deployed receipt the same incident's loop
// closes (loop_done=true).
func TestLoopCompletionGateOnTheProductionPath(t *testing.T) {
	ctx := context.Background()

	fx := newFixtureBounds(t, nil, SpoolBounds{ReplayEvery: 2 * time.Millisecond})
	fx.mergeCommit = func(types.SpawnRequest) (string, error) { return fixedRev, nil }
	leg, legRec, ready, _ := gateLeg(t, fx.repo)
	fx.flow.deps.Deploy = leg

	sp, err := fx.flow.Spawn(ctx, fx.spawnReq(""))
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	p, err := fx.flow.Promote(ctx, sp.ID, "promote")
	if err != nil {
		t.Fatalf("Promote: %v", err)
	}
	mustEqual(t, p.Decision, types.PromoteDone, "promotion decision")

	// Half 1 — the terminal transition itself ran the gate: no sweep has
	// run and no test line named the gate, so the verdict below exists only
	// if the production promote path called it. The running binary is behind
	// the merge: loop_done=false plus the leg's deploy_pending chain, and
	// never a deployed receipt.
	lr := loopDoneRecord(fx.rec, types.KFlow)
	if lr == nil {
		t.Fatalf("the promotion's terminal transition must run the completion gate: no stage=loop_done record")
	}
	mustEqual(t, lr["loop_done"], false, "gate record loop_done")
	mustEqual(t, lr["decision"], types.DeployStatusPending, "gate record decision")
	mustEqual(t, lr["merge_commit"], fixedRev, "gate record merge commit")
	mustEqual(t, lr["spawn_id"], sp.ID, "gate record spawn id")
	got := legStatuses(legRec)
	if len(got) == 0 {
		t.Fatalf("the promotion path must have run the deploy leg: no deploy records")
	}
	for _, d := range legRec.ofKind(types.KDeploy) {
		if d.Payload["status"] == types.DeployStatusDone {
			t.Fatalf("the leg recorded a deployed receipt while the binary was behind: %v", d.Payload)
		}
		mustEqual(t, d.Payload["status"], types.DeployStatusPending, "leg record status")
		mustEqual(t, d.Payload["merge_commit"], fixedRev, "leg record merge commit")
	}
	first := legRec.ofKind(types.KDeploy)[0]
	mustEqual(t, first.Payload["reason"], "running_binary_behind_merge", "first pending reason")
	mustEqual(t, first.Payload["running_revision"], behindRev, "the pre-fix revision the binary reports")

	// Half 2 — the flow's own run loop re-asks the gate. The deploy can now
	// land (the fixture's action copies the fixed build over the deployed
	// path and the fault-class marker appears); Run's drain sweep is what
	// carries the same incident from pending to done.
	if err := os.WriteFile(ready, []byte("ok"), 0o644); err != nil {
		t.Fatalf("arm the fixture deploy: %v", err)
	}
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go fx.flow.Run(rctx)
	deadline := time.Now().Add(15 * time.Second)
	for {
		lr := loopDoneRecord(fx.rec, types.KFlow)
		if lr != nil && lr["loop_done"] == true {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the run loop's sweep never closed the loop; last gate record = %v", lr)
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	lr2 := loopDoneRecord(fx.rec, types.KFlow)
	mustEqual(t, lr2["loop_done"], true, "gate record loop_done after the deployed receipt")
	mustEqual(t, lr2["spawn_id"], sp.ID, "the closed loop is the same incident's")
	mustEqual(t, lr2["merge_commit"], fixedRev, "the closed loop binds the promotion's merge commit")
	last := legRec.last(types.KDeploy)
	if last == nil || last["status"] != types.DeployStatusDone {
		t.Fatalf("last leg record = %v, want deployed", last)
	}
	mustEqual(t, last["receipt_revision"], fixedRev, "receipt revision")
	mustEqual(t, last["recovered"], true, "receipt recovery")
	mustEqual(t, last["receipt_exit"], 0, "receipt exit")
}

// TestCompleteLoopRefusals pins the gate's refusal posture: an unknown spawn,
// a fix that was never promoted, and the shipped no-[deploy]-table posture —
// each refuses typed, each is recorded, and none of them closes a loop.
func TestCompleteLoopRefusals(t *testing.T) {
	ctx := context.Background()

	// (a) Unknown spawn: typed TROUBLE-FLOW-010, refusal recorded, no leg run.
	fx := newFixture(t, nil)
	leg, legRec, _, _ := gateLeg(t, fx.repo)
	fx.flow.deps.Deploy = leg
	dec, err := fx.flow.CompleteLoop(ctx, "sp_01NOPE")
	if err == nil {
		t.Fatalf("an unknown spawn must be refused")
	}
	var fe *flowError
	if !errors.As(err, &fe) || fe.Code != types.CodeFlow010 {
		t.Fatalf("err = %v, want typed TROUBLE-FLOW-010", err)
	}
	mustEqual(t, dec.Status, types.DeployStatusRefused, "unknown spawn decision")
	mustEqual(t, dec.LoopDone, false, "unknown spawn keeps the loop open")
	if loopDoneRecord(fx.rec, types.KFlow) == nil {
		t.Fatalf("the unknown-spawn refusal must be recorded, never silent")
	}
	if len(legStatuses(legRec)) != 0 {
		t.Fatalf("the leg must not run for a spawn the gate cannot resolve")
	}

	// (b) A discarded fix is never deployed: the gate refuses BEFORE the leg.
	fx2 := newFixture(t, nil)
	fx2.mergeCommit = func(types.SpawnRequest) (string, error) { return fixedRev, nil }
	leg2, legRec2, _, _ := gateLeg(t, fx2.repo)
	fx2.flow.deps.Deploy = leg2
	sp, err := fx2.flow.Spawn(ctx, fx2.spawnReq(""))
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if _, err := fx2.flow.Promote(ctx, sp.ID, "discard"); err != nil {
		t.Fatalf("Promote discard: %v", err)
	}
	dec2, err := fx2.flow.CompleteLoop(ctx, sp.ID)
	if err == nil {
		t.Fatalf("a discarded spawn has no loop to complete")
	}
	mustEqual(t, dec2.Status, types.DeployStatusRefused, "not-promoted decision")
	mustEqual(t, dec2.LoopDone, false, "not-promoted keeps the loop open")
	if len(legStatuses(legRec2)) != 0 {
		t.Fatalf("the leg must never be called for a fix that was not promoted")
	}
	lr := loopDoneRecord(fx2.rec, types.KFlow)
	mustEqual(t, lr["reason"], "not_promoted", "not-promoted refusal reason")

	// (c) The shipped posture: no [deploy] table means the composition root
	// exposed the nil leg. Loop completion physically requires a deploy
	// decision, so with no leg there is none: the leg's own typed
	// TROUBLE-DEPLOY-001 refusal surfaces and the loop stays open.
	fx3 := newFixture(t, nil)
	fx3.mergeCommit = func(types.SpawnRequest) (string, error) { return fixedRev, nil }
	sp3, err := fx3.flow.Spawn(ctx, fx3.spawnReq(""))
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if _, err := fx3.flow.Promote(ctx, sp3.ID, "promote"); err != nil {
		t.Fatalf("Promote: %v", err)
	}
	dec3, err := fx3.flow.CompleteLoop(ctx, sp3.ID)
	if err == nil {
		t.Fatalf("a nil deploy leg must refuse the loop completion, not wave it through")
	}
	var derr *deploy.Error
	if !errors.As(err, &derr) || derr.Code != types.CodeDeploy001 {
		t.Fatalf("err = %v, want the leg's typed TROUBLE-DEPLOY-001 refusal", err)
	}
	mustEqual(t, dec3.Status, types.DeployStatusRefused, "nil leg decision")
	mustEqual(t, dec3.LoopDone, false, "nil leg keeps the loop open")
	lr3 := loopDoneRecord(fx3.rec, types.KFlow)
	mustEqual(t, lr3["loop_done"], false, "the gate records the open loop")
	mustEqual(t, lr3["error_code"], string(types.CodeDeploy001), "the gate mirrors the leg's code")
}
