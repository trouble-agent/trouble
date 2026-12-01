package app

// deploy.go — the hot-fix loop's deploy leg at the composition root
// (SPEC-08 §3.12a, TRBL-152). The leg is the gate between a merged fix and a
// loop-done incident: it probes the running binary's build info
// (debug/buildinfo, the vcs.revision setting), files the deploy_pending /
// deployed / deploy_refused record chain, and hands back the decision the
// loop's completion consumes.

import (
	"github.com/trouble-agent/trouble/internal/deploy"
	"github.com/trouble-agent/trouble/internal/types"
)

// buildDeployLeg builds the deploy leg from the declared `[deploy]` table.
// No table, no leg: nil — that is the shipped posture, not a refusal. A
// DECLARED table that cannot be built is an error (the caller refuses the
// boot with TROUBLE-LIFECYCLE-001): a malformed deploy gate must never
// silently switch the loop's completion gate off.
func buildDeployLeg(d *Daemon, hostID string, actor types.Actor) (*deploy.Leg, error) {
	if d == nil || !d.Cfg.DeployTable.Declared() {
		return nil, nil
	}
	cfg, err := deploy.LoadConfig([]byte(d.Cfg.DeployTable.Text))
	if err != nil {
		return nil, err
	}
	leg, err := deploy.New(cfg)
	if err != nil {
		return nil, err
	}
	leg.SetDeps(deploy.Deps{
		Recorder: DraftWriter{d.Store},
		Actors: deploy.ActorInfo{
			HostID:  hostID,
			Version: actor.Version,
			GitSHA:  actor.GitSHA,
			BuildTS: actor.BuildTime,
			ID:      actor.ID,
		},
	})
	return leg, nil
}
