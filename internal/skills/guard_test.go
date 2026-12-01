package skills

// guard_test.go — TRBL-154 (SPEC-04 §3.11a): the guard on actuator surface
// (c), skill accept. What is pinned:
//
//   - pull-install with approve auto: a blocked artifact is REFUSED, never
//     installed, and the refusal is coded + reasoned in the index row;
//   - approve of a pending artifact: the artifact that is about to become
//     INSTALLED and runnable is screened on its own bytes; a block (or an
//     unavailable guard) refuses the accept with CodeSkills013 /
//     `guard_blocked` and leaves the artifact where it was;
//   - an allow verdict installs, and the typed guard record rides along —
//     admitted=true, the surface policy ref named.

import (
	"context"
	"os"
	"strings"
	"testing"

	guard "github.com/trouble-agent/guard"
	"github.com/trouble-agent/trouble/internal/guardctl"
	"github.com/trouble-agent/trouble/internal/types"
)

// refuseAll is a deterministic judged refusal: the classifier always fires.
type refuseAll struct{}

func (refuseAll) Name() string { return "refuse-all-stub" }
func (refuseAll) Classify(context.Context, string) (guard.Signals, error) {
	return guard.Signals{Injection: 0.97, Class: "instruction_injection"}, nil
}

// allowAll is the benign classifier: nothing ever fires.
type allowAll struct{}

func (allowAll) Name() string { return "allow-all-stub" }
func (allowAll) Classify(context.Context, string) (guard.Signals, error) {
	return guard.Signals{Injection: 0.0, Class: "none"}, nil
}

// guardRecord returns the guard_admission lifecycle records a ledger holds.
func guardRecords(led *fakeLedger) []types.Record {
	var out []types.Record
	for _, rec := range led.recs {
		if rec.Kind != types.KLifecycle {
			continue
		}
		if stage, _ := rec.Payload["stage"].(string); stage == "guard_admission" {
			out = append(out, rec)
		}
	}
	return out
}

// TestPullAutoInstallRefusedWhenTheGuardBlocks is the auto-accept path: the
// pull chain passed every §4.2 gate, but the guard refuses the artifact, so
// NOTHING is installed and the row records the refusal.
func TestPullAutoInstallRefusedWhenTheGuardBlocks(t *testing.T) {
	kp := newKeyPair(t, "skills-2026", types.TrustRelease)
	src, _ := seedChannel(t, kp)
	cfg := pullerCfg(src, kp) // approve = auto: install directly
	s, led, _ := newTestSkills(t, cfg, "proc.connections", "service.reload", "config.set")
	s.Puller.deps.Screen = guardctl.New(guardctl.Config{Classifier: refuseAll{}})

	if _, err := s.PullOnce(context.Background()); err != nil {
		t.Fatalf("pull: %v", err)
	}
	row, ok := s.Store.row("payment-worker-queue-wedge", 3)
	if !ok {
		t.Fatalf("no row for the refused artifact")
	}
	if row.State != types.SkillRefused || row.Reason != ReasonGuardBlocked {
		t.Fatalf("row = %+v, want refused/%s", row, ReasonGuardBlocked)
	}
	if _, aerr := os.Stat(s.Store.InstallDir("payment-worker-queue-wedge", 3)); aerr == nil {
		t.Fatalf("a guard-refused artifact was installed")
	}
	recs := guardRecords(led)
	if len(recs) == 0 || recs[0].Payload["admitted"] != false {
		t.Fatalf("guard record missing or admitted on a refusal: %+v", recs)
	}
	if recs[0].Payload["policy_ref"] != guardctl.PolicyRef(guardctl.SurfaceSkill) {
		t.Errorf("record policy_ref = %v, want %v", recs[0].Payload["policy_ref"], guardctl.PolicyRef(guardctl.SurfaceSkill))
	}
}

// TestApproveRefusedWhenTheGuardBlocks is the operator-approve path: a
// pending artifact the guard refuses CANNOT become installed, and the refusal
// is coded CodeSkills013 / reason guard_blocked with the policy ref named.
func TestApproveRefusedWhenTheGuardBlocks(t *testing.T) {
	kp := newKeyPair(t, "skills-2026", types.TrustRelease)
	src, _ := seedChannel(t, kp)
	cfg := pullerCfg(src, kp)
	cfg.Approve = "review"
	s, led, _ := newTestSkills(t, cfg, "proc.connections", "service.reload", "config.set")
	// The screen arms AFTER the pull, so the artifact is genuinely pending
	// and what is under test is the accept-time screening on its own bytes.
	if _, err := s.PullOnce(context.Background()); err != nil {
		t.Fatalf("pull: %v", err)
	}
	s.Puller.deps.Screen = guardctl.New(guardctl.Config{Classifier: refuseAll{}})
	if row, ok := s.Store.row("payment-worker-queue-wedge", 3); !ok || row.State != types.SkillPendingReview {
		t.Fatalf("row = %+v, want pending", row)
	}
	err := s.Puller.Approve("payment-worker-queue-wedge", 3,
		types.Actor{Kind: types.ActorHuman, ID: "dash-read@phone"}, false, false, "reviewed")
	if err == nil {
		t.Fatalf("a guard-refused artifact was approved into the installed set")
	}
	if CodeOf(err) != types.CodeSkills013 || !strings.Contains(err.Error(), ReasonGuardBlocked) {
		t.Fatalf("refusal = %v (%s / %s), want %s / %s", err, CodeOf(err), err, types.CodeSkills013, ReasonGuardBlocked)
	}
	if row, _ := s.Store.row("payment-worker-queue-wedge", 3); row.State == types.SkillInstalled {
		t.Fatalf("the row was installed despite the refusal: %+v", row)
	}
	if _, aerr := os.Stat(s.Store.InstallDir("payment-worker-queue-wedge", 3)); aerr == nil {
		t.Fatalf("a guard-refused artifact was installed")
	}
	found := false
	for _, rec := range guardRecords(led) {
		if rec.Payload["admitted"] == false && rec.Payload["policy_ref"] == guardctl.PolicyRef(guardctl.SurfaceSkill) {
			found = true
		}
	}
	if !found {
		t.Fatalf("no refused guard record naming the surface policy ref: %+v", guardRecords(led))
	}
}

// TestApproveUnavailableGuardFailsClosed is acceptance 2 at the skill surface:
// an ARMED guard with no key refuses the accept.
func TestApproveUnavailableGuardFailsClosed(t *testing.T) {
	kp := newKeyPair(t, "skills-2026", types.TrustRelease)
	src, _ := seedChannel(t, kp)
	cfg := pullerCfg(src, kp)
	cfg.Approve = "review"
	s, led, _ := newTestSkills(t, cfg, "proc.connections", "service.reload", "config.set")
	if _, err := s.PullOnce(context.Background()); err != nil {
		t.Fatalf("pull: %v", err)
	}
	s.Puller.deps.Screen = guardctl.New(guardctl.Config{Classifier: &guard.JevClassifier{APIKeys: nil}})
	err := s.Puller.Approve("payment-worker-queue-wedge", 3,
		types.Actor{Kind: types.ActorHuman, ID: "dash-read@phone"}, false, false, "reviewed")
	if err == nil || CodeOf(err) != types.CodeSkills013 {
		t.Fatalf("a keyless guard accepted the artifact: %v", err)
	}
	found := false
	for _, rec := range guardRecords(led) {
		if rec.Payload["guard_errored"] == true && rec.Payload["admitted"] == false {
			found = true
		}
	}
	if !found {
		t.Fatalf("no guard-unavailable refusal record: %+v", guardRecords(led))
	}
}

func TestApproveAllowsWhenTheGuardDelivers(t *testing.T) {
	kp := newKeyPair(t, "skills-2026", types.TrustRelease)
	src, _ := seedChannel(t, kp)
	cfg := pullerCfg(src, kp)
	cfg.Approve = "review"
	s, led, _ := newTestSkills(t, cfg, "proc.connections", "service.reload", "config.set")
	s.Puller.deps.Screen = guardctl.New(guardctl.Config{Classifier: allowAll{}})
	if _, err := s.PullOnce(context.Background()); err != nil {
		t.Fatalf("pull: %v", err)
	}
	if err := s.Puller.Approve("payment-worker-queue-wedge", 3,
		types.Actor{Kind: types.ActorHuman, ID: "dash-read@phone"}, false, false, "reviewed"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if row, _ := s.Store.row("payment-worker-queue-wedge", 3); row.State != types.SkillInstalled {
		t.Fatalf("state after approve = %s", row.State)
	}
	found := false
	for _, rec := range guardRecords(led) {
		if rec.Payload["admitted"] == true && rec.Payload["policy_ref"] == guardctl.PolicyRef(guardctl.SurfaceSkill) {
			found = true
		}
	}
	if !found {
		t.Fatalf("no admitted guard record for the delivered accept: %+v", guardRecords(led))
	}
}
