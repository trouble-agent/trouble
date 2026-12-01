package deploy

// leg.go — the hot-fix loop's deploy leg (SPEC-08 §3.12a). Promotion is not
// loop completion: the loop is done when the RUNNING binary reports the merged
// fix's revision AND the same fault class no longer reproduces. This leg is
// the gate between "merged" and "done":
//
//  merge commit → deploy_pending (binary behind) → deploy action → receipt probe
//      → deployed (proven recovery, loop_done=true)
//      → deploy_pending (any unproven step: action failed, revision behind,
//        fault still reproduces, no receipt command — the loop stays open)
//
// The record chain carries the merge commit on EVERY record, so one ledger
// walk binds merge commit → deploy action → post-deploy receipt (AC-37). A
// refusal (leg disabled, no declared target, invalid request) is a typed error
// plus one deploy_refused record — never a silent skip.

import (
	"context"

	"github.com/trouble-agent/trouble/internal/types"
)

// Recorder is SPEC-01's ledger (the only writer).
type Recorder interface {
	Append(ctx context.Context, d types.RecordDraft) (types.Record, error)
}

// ActorInfo names the daemon on every record the leg writes.
type ActorInfo struct {
	HostID  string
	Version string
	GitSHA  string
	BuildTS string
	ID      string
}

// Deps is the wiring seam. Every collaborator is optional: a nil recorder
// means the subsystem runs unwired (tests do this deliberately), but the
// probe and the runner always have production defaults so a half-wired leg
// still measures truthfully.
type Deps struct {
	Recorder Recorder
	Probe    probe
	Runner   runner
	Actors   ActorInfo
}

// Leg is the deploy leg.
type Leg struct {
	cfg  types.DeployConfig
	deps Deps
}

// New validates the config and returns the leg (no I/O).
func New(cfg types.DeployConfig) (*Leg, error) {
	if err := ValidateConfig(cfg); err != nil {
		return nil, err
	}
	return &Leg{cfg: cfg, deps: Deps{Probe: buildInfoProbe{}, Runner: sysRunner{}}}, nil
}

// SetDeps binds the collaborators (the composition root).
func (l *Leg) SetDeps(d Deps) {
	if d.Probe == nil {
		d.Probe = buildInfoProbe{}
	}
	if d.Runner == nil {
		d.Runner = sysRunner{}
	}
	l.deps = d
}

// Config returns the resolved config.
func (l *Leg) Config() types.DeployConfig { return l.cfg }

// LegConfig is a typed-nil guard: a nil *Leg is the "no [deploy] table" posture,
// and the composition root exposes exactly nil for it.
func (l *Leg) WiredFor(repo string) bool {
	if l == nil {
		return false
	}
	_, ok := l.targetFor(repo)
	return ok
}

func (l *Leg) targetFor(repo string) (types.DeployTarget, bool) {
	for _, t := range l.cfg.Targets {
		if t.Repo == repo {
			return t, true
		}
	}
	return types.DeployTarget{}, false
}

// Deploy runs the leg for one resolved incident. The decision is the loop's
// completion gate: LoopDone is true exactly when the leg recorded `deployed`
// with a full receipt — a deploy_pending or deploy_refused decision keeps the
// loop open and the caller must NOT mark the loop done. A refusal additionally
// returns the typed error (NotConfiguredError for the per-repo gate,
// *Error carrying its own code otherwise); a pending state returns a nil error
// because the state is recorded truthfully in both the decision and the ledger.
func (l *Leg) Deploy(ctx context.Context, req types.DeployRequest) (types.DeployDecision, error) {
	if l == nil {
		return types.DeployDecision{
			Status:    types.DeployStatusRefused,
			Reason:    "deploy_leg_not_built",
			ErrorCode: string(types.CodeDeploy001),
		}, &Error{Code: types.CodeDeploy001, Msg: "deploy leg is not built: no [deploy] table was declared"}
	}
	// 1. the host master gate
	if !l.cfg.Enabled {
		l.record(ctx, req, types.DeployStatusRefused, map[string]any{
			"reason": "deploy_disabled", "loop_done": false,
			"error_code": string(types.CodeDeploy001),
		})
		return refused(types.CodeDeploy001, newErr(types.CodeDeploy001, "deploy leg is disabled by config"))
	}
	// 2. the request binds to a merge commit; a request that names none cannot
	// bind the chain and is refused.
	if req.MergeCommit == "" {
		l.record(ctx, req, types.DeployStatusRefused, map[string]any{
			"reason": "merge_commit_missing", "loop_done": false,
			"error_code": string(types.CodeDeploy002),
		})
		return refused(types.CodeDeploy002, newErr(types.CodeDeploy002, "deploy request carries no merge_commit"))
	}
	// 3. the per-repo gate: a typed refusal, never a silent skip.
	t, ok := l.targetFor(req.Repo)
	if !ok {
		l.record(ctx, req, types.DeployStatusRefused, map[string]any{
			"reason": "no_declared_deploy_target", "loop_done": false,
			"error_code": string(types.CodeDeploy003),
		})
		return refused(types.CodeDeploy003, &NotConfiguredError{Repo: req.Repo})
	}

	timeout := timeoutOf(t)
	probe := l.deps.Probe

	// 4. the pre-action receipt probe: what the running binary reports now.
	before, err := probe.Revision(t.Binary)
	if err != nil {
		l.record(ctx, req, types.DeployStatusPending, map[string]any{
			"reason": "probe_failed", "running_revision": "", "loop_done": false,
			"error_code": string(types.CodeDeploy004),
		})
		return pending(types.CodeDeploy004, "probe_failed", nil), nil
	}
	if commitMatches(before, req.MergeCommit) {
		// Already current: no action. Recovery still has to be proven.
		return l.receipt(ctx, req, t, before, nil)
	}
	// 5. deploy_pending: the running binary reports a revision the merged fix
	// is not in. The loop is NOT done.
	l.record(ctx, req, types.DeployStatusPending, map[string]any{
		"reason": "running_binary_behind_merge", "running_revision": before,
		"loop_done": false, "error_code": "",
	})
	// 6. the deploy action.
	exit, ms, rerr := l.deps.Runner.Run(ctx, t.Command, timeout)
	if rerr != nil || exit != 0 {
		l.record(ctx, req, types.DeployStatusPending, map[string]any{
			"reason": "action_failed", "running_revision": before, "loop_done": false,
			"error_code": string(types.CodeDeploy005),
			"command":    argvCopy(t.Command), "action_rc": exit, "action_ms": ms,
		})
		return pending(types.CodeDeploy005, "action_failed", nil), nil
	}
	// 7. the post-action receipt.
	after, err := probe.Revision(t.Binary)
	if err != nil {
		l.record(ctx, req, types.DeployStatusPending, map[string]any{
			"reason": "post_action_probe_failed", "running_revision": before, "loop_done": false,
			"error_code": string(types.CodeDeploy004),
			"command":    argvCopy(t.Command), "action_rc": exit, "action_ms": ms,
		})
		return pending(types.CodeDeploy004, "post_action_probe_failed", nil), nil
	}
	return l.receipt(ctx, req, t, after, &types.DeployAction{
		Command: argvCopy(t.Command), Exit: exit, MS: ms,
	})
}

// receipt is the leg's final gate: a deployed record requires BOTH the
// revision match AND a receipt command whose exit 0 proves the fault class no
// longer reproduces. Anything else stays deploy_pending with the loop open
// (TROUBLE-DEPLOY-006).
func (l *Leg) receipt(
	ctx context.Context,
	req types.DeployRequest,
	t types.DeployTarget,
	revision string,
	action *types.DeployAction,
) (types.DeployDecision, error) {
	extra := map[string]any{}
	if action != nil {
		extra["command"] = action.Command
		extra["action_rc"] = action.Exit
		extra["action_ms"] = action.MS
	}
	if !commitMatches(revision, req.MergeCommit) {
		extra["reason"] = "receipt_revision_mismatch"
		extra["running_revision"] = revision
		extra["loop_done"] = false
		extra["error_code"] = string(types.CodeDeploy006)
		l.record(ctx, req, types.DeployStatusPending, extra)
		return pending(types.CodeDeploy006, "receipt_revision_mismatch", nil), nil
	}
	receipt := types.DeployReceipt{
		BinaryPath:    t.Binary,
		Revision:      revision,
		RevisionMatch: true,
		ReceiptCmd:    argvCopy(t.ReceiptCmd),
		ReceiptExit:   -1,
	}
	if len(t.ReceiptCmd) == 0 {
		// Without a configured fault-class re-probe the leg can claim the
		// revision but never recovery: the receipt stays open.
		extra["reason"] = "receipt_cmd_not_configured"
		extra["running_revision"] = revision
		extra["loop_done"] = false
		extra["error_code"] = string(types.CodeDeploy006)
		l.record(ctx, req, types.DeployStatusPending, extra)
		return pending(types.CodeDeploy006, "receipt_cmd_not_configured", &receipt), nil
	}
	rcExit, rcMS, rcErr := l.deps.Runner.Run(ctx, t.ReceiptCmd, timeoutOf(t))
	receipt.ReceiptExit = rcExit
	if rcErr != nil || rcExit != 0 {
		extra["reason"] = "fault_still_reproduces"
		extra["running_revision"] = revision
		extra["loop_done"] = false
		extra["error_code"] = string(types.CodeDeploy006)
		extra["receipt_cmd"] = receipt.ReceiptCmd
		extra["receipt_exit"] = rcExit
		extra["receipt_ms"] = rcMS
		l.record(ctx, req, types.DeployStatusPending, extra)
		return pending(types.CodeDeploy006, "fault_still_reproduces", &receipt), nil
	}
	receipt.Recovered = true
	done := map[string]any{
		"reason":                 "recovered",
		"loop_done":              true,
		"error_code":             "",
		"running_revision":       revision,
		"receipt_revision":       revision,
		"receipt_revision_match": true,
		"receipt_cmd":            receipt.ReceiptCmd,
		"receipt_exit":           receipt.ReceiptExit,
		"recovered":              true,
	}
	if action != nil {
		done["command"] = action.Command
		done["action_rc"] = action.Exit
		done["action_ms"] = action.MS
	}
	l.record(ctx, req, types.DeployStatusDone, done)
	return types.DeployDecision{
		Status:   types.DeployStatusDone,
		LoopDone: true,
		Reason:   "recovered",
		Receipt:  &receipt,
	}, nil
}

// record writes one deploy record (SPEC-08 §3.12a). Common keys first, extras
// merged; nil recorder = unwired.
func (l *Leg) record(ctx context.Context, req types.DeployRequest, status string, extra map[string]any) {
	if l.deps.Recorder == nil {
		return
	}
	payload := map[string]any{
		"status":       status,
		"inc":          req.Inc,
		"sig":          req.Sig,
		"task_id":      req.TaskID,
		"spawn_id":     req.SpawnID,
		"repo":         req.Repo,
		"binary":       l.binaryFor(req.Repo),
		"merge_commit": req.MergeCommit,
	}
	for k, v := range extra {
		payload[k] = v
	}
	_, _ = l.deps.Recorder.Append(ctx, types.RecordDraft{
		Kind:    types.KDeploy,
		Sig:     req.Sig,
		Inc:     req.Inc,
		Origin:  l.originOf(req.Sig),
		Actor:   l.actor(),
		Payload: payload,
	})
}

func (l *Leg) binaryFor(repo string) string {
	if t, ok := l.targetFor(repo); ok {
		return t.Binary
	}
	return ""
}

func (l *Leg) originOf(sig string) types.Origin {
	return types.Origin{HostID: l.deps.Actors.HostID, HubID: "", Source: "deploy:" + sig}
}

func (l *Leg) actor() types.Actor {
	a := l.deps.Actors
	id := a.ID
	if id == "" {
		id = "troubled"
	}
	return types.Actor{
		Kind: types.ActorDaemon, ID: id, Version: a.Version,
		GitSHA: a.GitSHA, BuildTime: a.BuildTS,
	}
}

func argvCopy(argv []string) []string {
	return append([]string(nil), argv...)
}

func refused(code types.ErrorCode, err error) (types.DeployDecision, error) {
	return types.DeployDecision{
		Status:    types.DeployStatusRefused,
		LoopDone:  false,
		Reason:    reasonFor(err.Error()),
		ErrorCode: string(code),
	}, err
}

func pending(code types.ErrorCode, reason string, receipt *types.DeployReceipt) types.DeployDecision {
	return types.DeployDecision{
		Status:    types.DeployStatusPending,
		LoopDone:  false,
		Reason:    reason,
		ErrorCode: string(code),
		Receipt:   receipt,
	}
}

// reasonFor is a compact display reason, never an error's multi-line text.
func reasonFor(msg string) string {
	for i := 0; i < len(msg); i++ {
		if msg[i] == '\n' {
			return msg[:i]
		}
	}
	return msg
}
