package ladder

import (
	"context"
	"testing"

	"github.com/trouble-agent/trouble/internal/types"
)

// trbl134r3_test.go — the TRBL-134-R3 walk (SPEC-05 §4.4b). The R2 fix got an
// unattended incident out of `recorded`, but its driver stopped as soon as the
// walk left the table row it selected: a T08 guard refusal, a play:failed state
// and a research:skipped state were all resting places, and no terminal
// escalation ever fired without a human. These tests drive the table-owned rows
// of §4.4b (T13/T14/T15/T18/T26) through the production path only — Admit then
// Drive — and prove that a refusal the ladder records never stops the walk.

// playCeilingIncident opens an incident at the play rung and moves it to
// play:failed the way a real run would leave it, so each §4.4b row can be
// decided in isolation. White-box by necessity: the driver itself is the thing
// under test, and the states a real run produces for each failure class are the
// table's own (transient+runs-left → T13, otherwise rung advance).
func playCeilingIncident(t *testing.T, h *harness, incID string, ceiling types.Rung, play *types.Play, failClass string, playRuns, maxRuns int) {
	t.Helper()
	h.l.mu.Lock()
	defer h.l.mu.Unlock()
	st := h.l.incs[incID]
	if st == nil {
		t.Fatalf("no incident %s in the ladder index", incID)
	}
	st.Inc.State = types.StPlayFailed
	st.Ceiling = ceiling
	st.Play = play
	st.PlayRuns = playRuns
	st.Inc.PlayRuns = playRuns
	st.EffectiveMaxRuns = maxRuns
	if failClass != "" {
		st.RunSummary = &RunSummary{FailClass: failClass}
	}
}

// refusedRecord returns the driver's refusal record for a transition, if any.
func refusedRecord(h *harness, inc, transition string) (ledgerRec, bool) {
	for _, rec := range h.ledger.byKind(types.KIncident) {
		if rec.Inc == inc && rec.Payload["transition"] == transition && rec.Payload["refused"] == true {
			return rec, true
		}
	}
	return ledgerRec{}, false
}

// TestTRBL134R3FailedPlayEscalatesAtThePlayCeiling is the T18 row: a failed
// play at the play ceiling has nothing to retry permanently and nothing below
// it, so the table's typed terminal escalation — pending_human:true — is the
// operator's resolution path, recorded in ONE pass.
func TestTRBL134R3FailedPlayEscalatesAtThePlayCeiling(t *testing.T) {
	h := newHarness(t, harnessOpts{
		rules: map[string]types.Rule{"dbus_unit_failed": {Name: "dbus_unit_failed", EntryRung: types.RungPlay}},
	})
	res := h.admit(t, driveObservation())
	p := drivePlay()
	playCeilingIncident(t, h, res.Inc, types.RungPlay, &p, "permanent", 1, 2)

	if _, err := h.l.Drive(context.Background()); err != nil {
		t.Fatalf("Drive: %v", err)
	}
	got, err := h.l.Incident(context.Background(), res.Inc)
	if err != nil {
		t.Fatalf("Incident: %v", err)
	}
	if got.State != types.StEscalated {
		t.Fatalf("state = %q, want %q: play:failed at the play ceiling must reach the T18 escalation in one pass", string(got.State), string(types.StEscalated))
	}
	if rec := incidentRecord(t, h, res.Inc, "T18"); rec.Payload["pending_human"] != true {
		t.Fatalf("T18 pending_human = %v, want true", rec.Payload["pending_human"])
	}
	if len(h.agentRunRecords()) != 0 {
		t.Fatal("the terminal walk at the play ceiling reported an agent run")
	}
	if runs, _, _, _ := h.play.counts(); runs != 0 {
		t.Fatalf("play runs = %d, want 0: T18 escalates, it never runs the play again", runs)
	}
}

// TestTRBL134R3TransientFailureRetriesThenRuns is T13: a transient failure with
// runs left re-drafts the play, and the walk continues into the fresh T08
// checkpoint instead of resting on the drafted state.
func TestTRBL134R3TransientFailureRetriesThenRuns(t *testing.T) {
	h := newHarness(t, harnessOpts{
		rules:   map[string]types.Rule{"dbus_unit_failed": {Name: "dbus_unit_failed", EntryRung: types.RungPlay}},
		playFor: map[string]types.Play{"dbus_unit_failed": drivePlay()},
	})
	res := h.admit(t, driveObservation())
	p := drivePlay()
	playCeilingIncident(t, h, res.Inc, types.RungPlay, &p, "transient", 1, 2)

	if _, err := h.l.Drive(context.Background()); err != nil {
		t.Fatalf("Drive: %v", err)
	}
	got, err := h.l.Incident(context.Background(), res.Inc)
	if err != nil {
		t.Fatalf("Incident: %v", err)
	}
	if got.State != types.StPlayCheck {
		t.Fatalf("state = %q, want %q: the retry re-drafts and the walk enters the run-started checkpoint", string(got.State), string(types.StPlayCheck))
	}
	if rec := incidentRecord(t, h, res.Inc, "T13"); rec.Payload["rung"] != string(types.RungPlay) {
		t.Fatalf("T13 payload.rung = %v, want %q", rec.Payload["rung"], string(types.RungPlay))
	}
	if runs, _, _, _ := h.play.counts(); runs != 1 {
		t.Fatalf("play runs = %d, want exactly 1 retry run", runs)
	}
}

// TestTRBL134R3FailedPlayAdvancesToTheResearchRung is T14: with a research
// driver wired and a permanent failure, the rung advances and the brief
// request is the ledger-recorded outcome.
func TestTRBL134R3FailedPlayAdvancesToTheResearchRung(t *testing.T) {
	h := newHarness(t, harnessOpts{
		research: true,
		rules:    map[string]types.Rule{"crash": {Name: "crash", EntryRung: types.RungResearch}},
	})
	obs := driveObservation()
	obs.Rule = "crash"
	res := h.admit(t, obs)
	playCeilingIncident(t, h, res.Inc, types.RungResearch, nil, "permanent", 1, 2)

	if _, err := h.l.Drive(context.Background()); err != nil {
		t.Fatalf("Drive: %v", err)
	}
	got, err := h.l.Incident(context.Background(), res.Inc)
	if err != nil {
		t.Fatalf("Incident: %v", err)
	}
	if got.State != types.StResRequested || got.Rung != types.RungResearch {
		t.Fatalf("state/rung = %q/%q, want %q/%q", string(got.State), string(got.Rung), string(types.StResRequested), string(types.RungResearch))
	}
	if rec := incidentRecord(t, h, res.Inc, "T14"); rec.Payload["rung"] != string(types.RungResearch) {
		t.Fatalf("T14 payload.rung = %v, want %q", rec.Payload["rung"], string(types.RungResearch))
	}
	if len(h.agentRunRecords()) != 0 {
		t.Fatal("the research advance reported an agent run")
	}
}

// TestTRBL134R3FailedPlaySkipsUnavailableResearchAndEscalates is T15 then T26:
// without a research driver the rung records research:skipped and the research
// ceiling turns it into the typed terminal escalation — research:skipped is a
// waypoint, never a resting place.
func TestTRBL134R3FailedPlaySkipsUnavailableResearchAndEscalates(t *testing.T) {
	h := newHarness(t, harnessOpts{
		rules: map[string]types.Rule{"crash": {Name: "crash", EntryRung: types.RungResearch}},
	})
	obs := driveObservation()
	obs.Rule = "crash"
	res := h.admit(t, obs)
	playCeilingIncident(t, h, res.Inc, types.RungResearch, nil, "permanent", 1, 2)

	if _, err := h.l.Drive(context.Background()); err != nil {
		t.Fatalf("Drive: %v", err)
	}
	got, err := h.l.Incident(context.Background(), res.Inc)
	if err != nil {
		t.Fatalf("Incident: %v", err)
	}
	if got.State != types.StEscalated {
		t.Fatalf("state = %q, want %q: research:skipped at the research ceiling must reach the T26 escalation in one pass", string(got.State), string(types.StEscalated))
	}
	if rec := incidentRecord(t, h, res.Inc, "T15"); rec.Payload["skipped"] != true {
		t.Fatalf("T15 payload.skipped = %v, want true", rec.Payload["skipped"])
	}
	if rec := incidentRecord(t, h, res.Inc, "T26"); rec.Payload["pending_human"] != true {
		t.Fatalf("T26 pending_human = %v, want true", rec.Payload["pending_human"])
	}
	if len(h.agentRunRecords()) != 0 {
		t.Fatal("the skipped-research walk reported an agent run without an agent port")
	}
}

// TestTRBL134R3NonCheckModePlayLeavesTheDraftedRung is the play:drafted
// dead-end's red-proof: a drafted play that declares check_mode=false is
// REFUSED by T08's guard (TROUBLE-LADDER-011), and the table's own answer —
// T09, the §3.2 guard's complement — must then apply. A driver that offers only
// T08 strands the incident at play:drafted forever; the refusal the ladder
// records must never stop the walk.
func TestTRBL134R3NonCheckModePlayLeavesTheDraftedRung(t *testing.T) {
	mutating := types.Play{Name: "service-reload", Version: 1, Source: "module-default", CheckMode: false}
	h := newHarness(t, harnessOpts{
		research: true,
		rules:    map[string]types.Rule{"crash": {Name: "crash", EntryRung: types.RungPlay}},
		playFor:  map[string]types.Play{"crash": mutating},
	})
	obs := driveObservation()
	obs.Rule = "crash"
	res := h.admit(t, obs)

	// Ceiling above the play rung so T08's guard refuses the mutating play
	// (its play ceiling exemption would run the run instead).
	h.l.mu.Lock()
	if st := h.l.incs[res.Inc]; st == nil || st.Inc.State != types.StRecorded {
		h.l.mu.Unlock()
		t.Fatalf("admitted state = %q", st.Inc.State)
	}
	h.l.incs[res.Inc].Ceiling = types.RungResearch
	h.l.mu.Unlock()

	if _, err := h.l.Drive(context.Background()); err != nil {
		t.Fatalf("Drive: %v", err)
	}
	got, err := h.l.Incident(context.Background(), res.Inc)
	if err != nil {
		t.Fatalf("Incident: %v", err)
	}
	if got.State != types.StResRequested {
		t.Fatalf("state = %q, want %q: the T08 refusal must hand the walk to T09, then T14", string(got.State), string(types.StResRequested))
	}
	ref, ok := refusedRecord(h, res.Inc, "T08")
	if !ok {
		t.Fatal("no T08 refusal record: the guard's refusal left no ledger evidence")
	}
	if gotCode, _ := ref.Payload["error_code"].(string); gotCode != string(types.CodeLadder011) {
		t.Errorf("T08 refusal error_code = %q, want %q", gotCode, string(types.CodeLadder011))
	}
	if rec := incidentRecord(t, h, res.Inc, "T09"); rec.Payload["reason"] != reasonNoRunnableTask {
		t.Fatalf("T09 reason = %v, want %q", rec.Payload["reason"], reasonNoRunnableTask)
	}
	if runs, _, _, _ := h.play.counts(); runs != 0 {
		t.Fatalf("play runs = %d, want 0: a play the checkpoint refused must never run", runs)
	}
	if len(h.agentRunRecords()) != 0 {
		t.Fatal("the non-check-mode walk reported an agent run")
	}
}

// ch:trace row=TRBL-134-R3 spec=specs/SPEC-05-ladder.md#4-wiring wave=none:serial test=internal/ladder/trbl134r3_test.go::TestTRBL134R3NonCheckModePlayLeavesTheDraftedRung doc=none evidence=internal/ladder/trbl134r3_test.go witness=none:ephemeral-worker-verification verdict=none:foreman-judge commit=none:foreman-integration memory=none:foreman-write
// STATUS: complete
// TIER: T1
// EVIDENCE: internal/ladder/trbl134r3_test.go
