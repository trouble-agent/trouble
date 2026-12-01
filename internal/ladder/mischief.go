package ladder

import (
	"context"
	"errors"

	"github.com/trouble-agent/trouble/internal/types"
)

// mischief.go is the verify rung's fault-receipt seam (SPEC-05 §3.10a,
// amendment TRBL-151): the ladder DEMANDS a mischief receipt before a
// work-verified resolve in assisted/full, and carries the receipt fields on
// the resolve record.
//
// Division of labour (the §4.2 dependency direction — the ladder never runs a
// subprocess and imports no adapter code): internal/mischief implements this
// port; the ladder decides when the leg runs and whether a resolve may pass
// without it. Ledger-facing codes are minted HERE, never in the adapter
// (SPEC-INDEX §5.3): a missing or unavailable leg is TROUBLE-LADDER-022 and a
// receipt whose facts disagree with recovery is TROUBLE-LADDER-023. The
// adapter's typed leg failure is matched STRUCTURALLY (it carries
// MischiefLeg/MischiefReason accessors), so the mapping cannot silently
// degrade to a string parse.

// reason tokens the mischief refusals carry (§5; the string lands in
// payload.reason so the ledger names the missing leg).
const (
	reasonMischiefNoPort    = "mischief_port_unwired"
	reasonMischiefBinary    = "plane_binary_missing"
	reasonMischiefRun       = "plane_run_failed"
	reasonMischiefJournal   = "mischief_journal_missing"
	reasonMischiefStatus    = "teardown_status_missing"
	reasonMischiefNotRun    = "mischief_leg_not_run"
	reasonMischiefCounters  = "landed_ne_reverted"
	reasonMischiefVerdict   = "verdict_failed"
	reasonMischiefTeardown  = "teardown_residue"
	reasonMischiefNotClosed = "run_not_closed"
	reasonMischiefNoFault   = "no_fault_landed"
)

// mischiefLegged is the structural shape of internal/mischief's *Error: the
// leg that failed and the stable reason token. The ladder maps them onto its
// own codes without importing the adapter.
type mischiefLegged interface {
	error
	MischiefLeg() string
	MischiefReason() string
}

// MischiefPort is the verify rung's fault-plane port (§3.10a). internal/mischief
// implements it; the tests fake it. A nil port with the leg enabled refuses
// LOUDLY at the demand — a leg that cannot run is never silently skipped.
type MischiefPort interface {
	// Run lands the incident's fault class against the target, grades
	// recovery and returns the receipt parsed from the plane's journal.
	// Called at window close, never at the resolve edge.
	Run(ctx context.Context, inc types.Incident) (types.MischiefReceipt, error)
	// Parse re-derives the receipt from the incident's existing run dir
	// without landing any fault (the resume path after a restart).
	Parse(ctx context.Context, inc types.Incident) (types.MischiefReceipt, error)
}

// mischiefDemandAllowed reports whether THIS resolve must carry a receipt:
// the gate is on, the autonomy mode is assisted or full (shadow is
// check_mode-only — no fault is ever landed, so none is demanded), and the
// incident actually ran work (a T06 outlets-complete incident never mutated
// anything, so there is no fix to prove).
func (l *Ladder) mischiefDemandAllowed(st *incState) bool {
	if !l.cfg.Mischief.Enabled {
		return false
	}
	if l.gate.Mode == types.AutoShadow {
		return false
	}
	return st.PlayRuns > 0 || st.AgentRuns > 0
}

// mischiefLegError maps an adapter leg failure onto the typed missing-leg
// refusal (TROUBLE-LADDER-022) with a reason token naming WHICH leg is gone.
func mischiefLegError(err error) *Error {
	var le mischiefLegged
	if errors.As(err, &le) {
		switch le.MischiefLeg() {
		case "plane_binary":
			return newErr(types.CodeLadder022, reasonMischiefBinary, "%s", err.Error())
		case "plane_run":
			return newErr(types.CodeLadder022, reasonMischiefRun, "%s", err.Error())
		case "journal":
			return newErr(types.CodeLadder022, reasonMischiefJournal, "%s", err.Error())
		case "teardown_status":
			return newErr(types.CodeLadder022, reasonMischiefStatus, "%s", err.Error())
		}
	}
	return wrapErr(types.CodeLadder022, reasonMischiefJournal, err)
}

// mischiefReceiptForResolve resolves the receipt a T38 demand grades: the
// cached one, else the leg failure the window-close attempt recorded, else a
// re-derivation from the run dir (the resume path), else the typed
// missing-leg refusal.
func (l *Ladder) mischiefReceiptForResolve(st *incState) (types.MischiefReceipt, *Error) {
	if st.Mischief != nil {
		return *st.Mischief, nil
	}
	if st.MischiefErr != nil {
		return types.MischiefReceipt{}, st.MischiefErr
	}
	// No cached receipt and no recorded leg failure: the window-close leg
	// never ran (a resolve attempted before evaluation, or a receipt from a
	// previous process). Re-derive from the run dir without landing a fault;
	// an absent journal is the leg-not-run case, named as such.
	if l.deps.Mischief == nil {
		return types.MischiefReceipt{}, newErr(types.CodeLadder022, reasonMischiefNoPort, "verification.mischief is enabled but no mischief port is wired")
	}
	receipt, err := l.deps.Mischief.Parse(context.Background(), st.Inc)
	if err != nil {
		var le mischiefLegged
		if errors.As(err, &le) && le.MischiefReason() == "journal_missing" {
			return types.MischiefReceipt{}, newErr(types.CodeLadder022, reasonMischiefNotRun,
				"no mischief receipt for %s and the leg never ran (journal %s is absent)", st.Inc.ID, err.Error())
		}
		return types.MischiefReceipt{}, mischiefLegError(err)
	}
	st.Mischief = &receipt
	return receipt, nil
}

// mischiefMismatch grades a receipt against the recovery contract and returns
// the typed verdict-mismatch refusal when the receipt does not prove recovery.
// nil means the receipt carries the resolve.
func mischiefMismatch(r types.MischiefReceipt) *Error {
	if r.RunID == "" {
		return newErr(types.CodeLadder023, reasonMischiefNotRun, "the receipt carries no mischief_run_id")
	}
	if !r.RunClosed {
		return newErr(types.CodeLadder023, reasonMischiefNotClosed, "mischief run %s never wrote its terminal run_closed record", r.RunID)
	}
	if r.Landed == 0 {
		return newErr(types.CodeLadder023, reasonMischiefNoFault, "mischief run %s landed no fault (verdict %q): the run proves nothing about recovery", r.RunID, r.Verdict)
	}
	if r.Landed != r.Reverted {
		return newErr(types.CodeLadder023, reasonMischiefCounters, "mischief run %s landed %d fault(s) but reverted %d: teardown never completed", r.RunID, r.Landed, r.Reverted)
	}
	if !r.VerdictPass {
		return newErr(types.CodeLadder023, reasonMischiefVerdict, "mischief run %s graded %q, which is not a passing verdict (recovered|degraded)", r.RunID, r.Verdict)
	}
	if !r.TeardownGone {
		return newErr(types.CodeLadder023, reasonMischiefTeardown, "mischief run %s left teardown residue (a live hold or a revert_failed hold)", r.RunID)
	}
	return nil
}

// mischiefPayload renders the receipt as the ledger record's `mischief` object
// (§3.12): the AC's field names verbatim.
func mischiefPayload(r types.MischiefReceipt) map[string]any {
	return map[string]any{
		"mischief_run_id": r.RunID,
		"journal_path":    r.JournalPath,
		"landed":          r.Landed,
		"reverted":        r.Reverted,
		"verdict_pass":    r.VerdictPass,
		"teardown_gone":   r.TeardownGone,
		"verdict":         r.Verdict,
		"run_closed":      r.RunClosed,
	}
}

// mischiefLegFailurePayload renders a FAILED leg attempt for the verify
// record: the leg is visible in the ledger even though the window passed.
func mischiefLegFailurePayload(e *Error) map[string]any {
	payload := map[string]any{
		"receipt":    false,
		"error_code": string(e.Code),
	}
	if e.Reason != "" {
		payload["reason"] = e.Reason
	}
	if e.Detail != "" {
		payload["detail"] = e.Detail
	}
	return payload
}

// mischiefNotDemandedReason names why a resolve carried no receipt, for the
// T38 record's honest not-demanded shape (§3.10a).
func (l *Ladder) mischiefNotDemandedReason(st *incState) string {
	switch {
	case !l.cfg.Mischief.Enabled:
		return "gate_off"
	case l.gate.Mode == types.AutoShadow:
		return "shadow_mode"
	default:
		return "no_work_run"
	}
}
