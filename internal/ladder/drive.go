package ladder

import (
	"context"
	"sort"
	"sync/atomic"

	"github.com/trouble-agent/trouble/internal/types"
)

// drive.go is the ladder's rung DRIVER (SPEC-05 §4.4a): the half of the state
// machine that moves an incident out of `recorded` without a human clicking a
// dashboard button.
//
// The defect it closes (TRBL-123): `Advance` had exactly two callers — the
// dashboard's ack/close bridge and `ResumePending` — and `ResumePending` had no
// production caller at all. An incident that a sensor or the sentinel admitted
// therefore stayed in `recorded` forever: the product detected and audited, and
// never remediated.
//
// The driver synthesises nothing. Every step below is one row of the §3.2 table,
// driven through Advance, so the kill-switch, the scope breakers, the per-day
// budgets, the ceiling guard, the lease and the quarantine accounting all run as
// they do for any other caller. A rung the guards refuse is recorded by
// `refuseLocked` (the ladder's one refusal path) and the driver moves on.

// rungStep is one rung the driver may enter from `recorded`: the table's own
// row and the state that row lands in. The order is the ladder order of
// SPEC-05 §1: play → research → agent.
type rungStep struct {
	rung types.Rung
	// trigger is the row's Trigger column (§3.2), used to FIND the row so the
	// driver never hardcodes an edge id: a table edit that renames a row or
	// renumbers it moves the driver with it.
	trigger string
	to      types.LadderState
}

// rungSteps is the driver's ladder order. Each entry names the §3.2 trigger;
// advanceFor resolves it to the row id Advance expects (Transition.Trigger
// carries the edge ID, see resolveEdge), so no edge id is restated here.
var rungSteps = []rungStep{
	{rung: types.RungPlay, trigger: "rung_advance_play", to: types.StPlayDrafted},
	{rung: types.RungResearch, trigger: "rung_advance_research", to: types.StResRequested},
	{rung: types.RungAgent, trigger: "rung_advance_agent", to: types.StAgentRunning},
}

// edgeByTrigger resolves a table row by its Trigger column.
func edgeByTrigger(trigger string) (edge, bool) {
	for _, e := range legal {
		if e.Trigger == trigger {
			return e, true
		}
	}
	return edge{}, false
}

// DriveReport is the outcome of one driver pass (SPEC-05 §4.4a).
type DriveReport struct {
	// Considered counts the incidents the pass examined: every open incident in
	// `recorded`, whatever its ceiling.
	Considered int
	// Advanced lists the incident ids that entered a rung this pass.
	Advanced []string
	// Failed lists the ids whose advance failed for a reason other than the
	// table's own refusal (for example a ledger append failure).
	Failed []string
}

// DriveStats is the driver's own trace, exposed so the composition root's boot
// leg and cadence loop can be verified without waiting for a tick.
//
// It is a seam counter, not a health surface: it says what THIS process has
// called, never what the ledger holds (`trouble ledger status` answers that).
type DriveStats struct {
	ResumeCalls uint64
	DriveCalls  uint64
	Advanced    uint64
}

type driveCounters struct {
	resumeCalls atomic.Uint64
	driveCalls  atomic.Uint64
	advanced    atomic.Uint64
}

// DriveStats reports this process's driver counters.
func (l *Ladder) DriveStats() DriveStats {
	return DriveStats{
		ResumeCalls: l.drive.resumeCalls.Load(),
		DriveCalls:  l.drive.driveCalls.Load(),
		Advanced:    l.drive.advanced.Load(),
	}
}

// Drive advances every open incident that is waiting for its first rung.
//
// It is bounded by the open-incident set (max_open_incidents), takes no lock
// across a transition and never blocks on a port: the rung-entry edges it drives
// are table rows, and the one edge that calls out (T04's research request) is the
// ladder's own, with its own budget and degradation. A kill-switch returns an
// empty report: the driver does not queue work behind a freeze (ResumePending
// owns the pending set).
func (l *Ladder) Drive(ctx context.Context) (DriveReport, error) {
	rep := DriveReport{}
	l.drive.driveCalls.Add(1)
	if l.Gates().KillSwitch {
		return rep, nil
	}
	l.mu.Lock()
	ids := make([]string, 0, len(l.incs))
	for id, st := range l.incs {
		if driveOwns(st.Inc.State) {
			ids = append(ids, id)
		}
	}
	l.mu.Unlock()
	// Deterministic order: two passes over the same ledger drive the same
	// incidents in the same sequence.
	sort.Strings(ids)
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		rep.Considered++
		advanced, err := l.DriveOne(ctx, id)
		if err != nil {
			rep.Failed = append(rep.Failed, id)
			continue
		}
		if advanced {
			rep.Advanced = append(rep.Advanced, id)
			l.drive.advanced.Add(1)
		}
	}
	return rep, nil
}

// driveMaxSteps bounds one incident's walk inside a single pass. A pass takes at
// most one row per state (recorded: one rung; drafted: T08/T09; failed:
// retry/escalate/rung; research-skipped: T25/T26), so the bound is a runaway
// fence, not a policy.
const driveMaxSteps = 16

// driveOwns reports whether the driver still has a row to take in this state.
// `play:failed` and `research:skipped` are collected because the play rung's own
// exits (T13/T14/T15, then T18/T26) are what turn a failed or skipped rung into
// a terminal outcome instead of a resting state (SPEC-05 §4.4b).
func driveOwns(state types.LadderState) bool {
	switch state {
	case types.StRecorded, types.StPlayDrafted, types.StPlayFailed, types.StResSkipped:
		return true
	}
	return false
}

// driveFacts is the incident snapshot one walk step decides on. Everything it
// names is captured under the ladder's lock; nothing here re-reads the index.
type driveFacts struct {
	state        types.LadderState
	ceiling      types.Rung
	playRuns     int
	maxRuns      int
	transient    bool
	hasPlay      bool
	researchPort bool
	agentPort    bool
	agentBudget  bool
	killSwitch   bool
	seq          uint64
}

// DriveOne advances one incident as far as the table lets it go in ONE pass,
// starting from `recorded`.
//
// TRBL-134: the walk continues past the first rung entry. A drafted play runs
// (T08) or fails closed (T09); a failed play retries only when its failure class
// is transient and runs remain (T13), advances to research when the ceiling
// admits it (T14) or records research as unavailable (T15); once research is
// skipped, T26 turns a research ceiling (or an exhausted agent budget) into the
// typed terminal escalation. At a `play` ceiling the terminal row is T18
// (pending_human:true). Every row is table-owned: the driver only selects the
// applicable edge and lets Advance enforce its guards; a refusal is recorded by
// the ladder and does not stop the rest of the walk.
func (l *Ladder) DriveOne(ctx context.Context, incID string) (bool, error) {
	advanced := false
	for step := 0; step < driveMaxSteps; step++ {
		if err := ctx.Err(); err != nil {
			return advanced, err
		}
		l.mu.Lock()
		st, ok := l.incs[incID]
		if !ok {
			l.mu.Unlock()
			return advanced, newErr(types.CodeLadder012, "", "incident %s is not in the index", incID)
		}
		f := driveFacts{
			state:        st.Inc.State,
			ceiling:      st.Ceiling,
			playRuns:     st.PlayRuns,
			maxRuns:      st.EffectiveMaxRuns,
			transient:    st.RunSummary != nil && st.RunSummary.FailClass == string(types.ErrClassTransient),
			hasPlay:      st.Play != nil && l.deps.Registry != nil,
			researchPort: l.deps.Research != nil,
			agentPort:    l.deps.Agent != nil,
			agentBudget:  l.budgetLeftLocked(types.BudgetAgentRuns),
			killSwitch:   l.gate.KillSwitch,
			// The transition sequence is the ledger's own watermark, raised
			// above the incident's last accepted seq so a stale reader can never
			// make the next Advance look like a replay (INV-5 dedups a real
			// repeat, not a new drive).
			seq: st.LastSeq + 1,
		}
		l.mu.Unlock()
		if f.killSwitch {
			// The driver does not queue work behind a freeze.
			return advanced, nil
		}
		if l.deps.Index != nil {
			if idx := l.deps.Index.Seq(); idx > f.seq {
				f.seq = idx
			}
		}
		rows := l.driveRows(f)
		if len(rows) == 0 {
			return advanced, nil
		}
		moved := false
		for _, row := range rows {
			next, err := l.Advance(ctx, incID, Transition{Seq: f.seq, From: f.state, To: row.To, Trigger: row.ID})
			if err == nil {
				if next.State == f.state {
					// The seq deduped the call: nothing moved, so nothing
					// advanced.
					return advanced, nil
				}
				moved = true
				break
			}
			var le *Error
			if !asLadderError(err, &le) {
				// A store-level failure, not a table refusal: report it rather
				// than walking into the next row on a broken ledger.
				return advanced, err
			}
			switch le.Code {
			case types.CodeLadder010, types.CodeLadder014:
				// The kill-switch (TROUBLE-LADDER-010) and an open scope breaker
				// (TROUBLE-LADDER-014) hold the whole incident: a lower rung is
				// not a way around either. The refusal is already on the ledger.
				return advanced, nil
			}
			// The row is unavailable (guard refusal): its refusal is recorded and
			// the next applicable row — if any — is the table's own answer.
		}
		if !moved {
			return advanced, nil
		}
		advanced = true
	}
	return advanced, nil
}

// driveRows is the table rows the driver may take from one state, in the order
// the table prescribes. It never invents an edge: every row is looked up by its
// trigger and matched against its To state, and a missing row means the driver
// has nothing to drive.
func (l *Ladder) driveRows(f driveFacts) []edge {
	switch f.state {
	case types.StRecorded:
		var out []edge
		for _, step := range rungSteps {
			// The ceiling check runs again inside the edge's own guard
			// (guardRungAtLeast); this filter only keeps the driver from writing
			// a refusal record per pass for a rung the ceiling puts out of reach.
			if rungRank(f.ceiling) < rungRank(step.rung) {
				continue
			}
			if row, ok := edgeByTrigger(step.trigger); ok && row.To == step.to {
				out = append(out, row)
			}
		}
		return out
	case types.StPlayDrafted:
		// T08 is the checkpoint for a drafted play; T09 is the table's own
		// answer when there is no runnable task. They are CANDIDATES, not a
		// choice the driver makes on the table's behalf: a play that exists
		// but declares check_mode=false is refused by T08's guard and must
		// still reach T09, or the incident would rest in play:drafted forever
		// (TRBL-134). A missing play or runner is never offered T08, because
		// that would claim a run started without one.
		var out []edge
		if f.hasPlay {
			if row, ok := driveRow("T08", types.StPlayCheck); ok {
				out = append(out, row)
			}
		}
		if row, ok := driveRow("T09", types.StPlayFailed); ok {
			out = append(out, row)
		}
		return out
	case types.StPlayFailed:
		var out []edge
		// T13 retries only the failure class the table's guard names: a transient
		// failure with runs left. A no_runnable_task failure carries no run
		// summary and is not transient, so it never re-drafts by itself.
		if f.transient && f.playRuns < f.maxRuns {
			if row, ok := driveRow("T13", types.StPlayDrafted); ok {
				out = append(out, row)
			}
		}
		if f.ceiling == types.RungPlay {
			// The play rung IS the ceiling: nothing applied, so the table's typed
			// terminal escalation is T18 (pending_human:true).
			if row, ok := driveRow("T18", types.StEscalated); ok {
				out = append(out, row)
			}
			return out
		}
		if rungRank(f.ceiling) >= rungRank(types.RungResearch) {
			if f.researchPort {
				if row, ok := driveRow("T14", types.StResRequested); ok {
					out = append(out, row)
				}
			} else if row, ok := driveRow("T15", types.StResSkipped); ok {
				out = append(out, row)
			}
		}
		return out
	case types.StResSkipped:
		var out []edge
		if rungRank(f.ceiling) >= rungRank(types.RungAgent) && f.agentPort {
			if row, ok := driveRow("T25", types.StAgentRunning); ok {
				out = append(out, row)
			}
		}
		if f.ceiling == types.RungResearch || !f.agentBudget {
			if row, ok := driveRow("T26", types.StEscalated); ok {
				out = append(out, row)
			}
		}
		return out
	}
	return nil
}

// driveRow returns the table row with this id, only when it lands on `to`. The
// exact id keeps the lookup unambiguous where two rows share a trigger (T04 and
// T14 both fire on `rung_advance_research`, from different states), and the To
// match keeps the driver from driving a row the table has re-targeted.
func driveRow(id string, to types.LadderState) (edge, bool) {
	e, ok := FindEdge(id)
	if !ok || e.To != to {
		return edge{}, false
	}
	return e, true
}

// asLadderError is errors.As localised to *Error (kept here so drive.go names no
// error-wrapping helper the rest of the package does not use).
func asLadderError(err error, target **Error) bool {
	for err != nil {
		if e, ok := err.(*Error); ok {
			*target = e
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
