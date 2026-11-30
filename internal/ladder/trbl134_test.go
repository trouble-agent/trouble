package ladder

import (
	"context"
	"testing"

	"github.com/trouble-agent/trouble/internal/types"
)

// TestTRBL134DraftedIncidentReachesRunStartedCheck is the TRBL-134 regression
// and falsifier for the old collection filter. ONE pass now walks the incident
// recorded -> play:drafted (T03) -> play:check_only through the existing T08
// run_started_check checkpoint: with the old `state == recorded` filter the
// drafted state was never collected, and with a driver that stopped after the
// rung entry the incident rested at play:drafted with no remedy execution.
func TestTRBL134DraftedIncidentReachesRunStartedCheck(t *testing.T) {
	h := newHarness(t, harnessOpts{
		rules:   map[string]types.Rule{"dbus_unit_failed": {Name: "dbus_unit_failed", EntryRung: types.RungPlay}},
		playFor: map[string]types.Play{"dbus_unit_failed": drivePlay()},
	})
	res := h.admit(t, driveObservation())

	rep, err := h.l.Drive(context.Background())
	if err != nil {
		t.Fatalf("drive pass: %v", err)
	}
	if rep.Considered != 1 || len(rep.Advanced) != 1 || rep.Advanced[0] != res.Inc {
		t.Fatalf("drive pass = considered %d, advanced %v, want considered 1 and [%s] (failed %v)", rep.Considered, rep.Advanced, res.Inc, rep.Failed)
	}
	got, err := h.l.Incident(context.Background(), res.Inc)
	if err != nil {
		t.Fatalf("Incident: %v", err)
	}
	if got.State != types.StPlayCheck {
		t.Fatalf("state = %q, want %q after the existing run_started_check checkpoint", string(got.State), string(types.StPlayCheck))
	}
	if runs, _, _, _ := h.play.counts(); runs != 1 {
		t.Fatalf("play runs = %d, want 1 real run", runs)
	}
	if runs := len(h.agentRunRecords()); runs != 0 {
		t.Fatalf("agent_run records = %d, want 0: this play checkpoint must not fabricate an agent run", runs)
	}
	if rec := incidentRecord(t, h, res.Inc, "T08"); rec.Payload["transition"] != "T08" {
		t.Fatalf("checkpoint transition = %v, want T08", rec.Payload["transition"])
	}

	// The walk is finished: play:check_only has no driver row, so the next pass
	// considers nothing and records nothing new.
	rep2, err := h.l.Drive(context.Background())
	if err != nil {
		t.Fatalf("second Drive: %v", err)
	}
	if rep2.Considered != 0 || len(rep2.Advanced) != 0 {
		t.Errorf("second pass = considered %d advanced %v, want the finished walk left alone", rep2.Considered, rep2.Advanced)
	}
}

// TestTRBL134DraftedIncidentWithoutRunnablePlayFailsClosed verifies the
// specified alternate exit AND its terminal outcome. A drafted incident without
// a play or runner uses T09 (reason no_runnable_task) and then, at the play
// ceiling, the table's typed terminal escalation T18 — it must not park at
// play:drafted, rest at play:failed, or pretend that an agent stage ran.
func TestTRBL134DraftedIncidentWithoutRunnablePlayFailsClosed(t *testing.T) {
	h := newHarness(t, harnessOpts{
		rules: map[string]types.Rule{"dbus_unit_failed": {Name: "dbus_unit_failed", EntryRung: types.RungPlay}},
	})
	res := h.admit(t, driveObservation())

	if _, err := h.l.Drive(context.Background()); err != nil {
		t.Fatalf("drive pass: %v", err)
	}
	got, err := h.l.Incident(context.Background(), res.Inc)
	if err != nil {
		t.Fatalf("Incident: %v", err)
	}
	if got.State != types.StEscalated {
		t.Fatalf("state = %q, want %q: T09 fails the rung closed and T18 hands it to a human", string(got.State), string(types.StEscalated))
	}
	if rec := incidentRecord(t, h, res.Inc, "T09"); rec.Payload["reason"] != reasonNoRunnableTask {
		t.Fatalf("no-runnable reason = %v, want %q", rec.Payload["reason"], reasonNoRunnableTask)
	}
	if rec := incidentRecord(t, h, res.Inc, "T18"); rec.Payload["pending_human"] != true {
		t.Fatalf("T18 pending_human = %v, want true (the typed terminal escalation is the operator's resolution path)", rec.Payload["pending_human"])
	}
	if len(h.agentRunRecords()) != 0 {
		t.Fatal("no-runnable path reported an agent run")
	}
	if runs, _, _, _ := h.play.counts(); runs != 0 {
		t.Fatalf("play runs = %d, want 0: nothing runnable must not fabricate a run", runs)
	}

	rep, err := h.l.Drive(context.Background())
	if err != nil {
		t.Fatalf("second Drive: %v", err)
	}
	if rep.Considered != 0 || len(rep.Advanced) != 0 {
		t.Errorf("second pass = considered %d advanced %v, want a terminal incident left alone", rep.Considered, rep.Advanced)
	}
}

// ch:trace row=TRBL-134-R3 spec=specs/SPEC-05-ladder.md#4-wiring wave=none:serial test=internal/ladder/trbl134_test.go::TestTRBL134DraftedIncidentReachesRunStartedCheck doc=none evidence=internal/ladder/trbl134_test.go witness=none:ephemeral-worker-verification verdict=none:foreman-judge commit=none:foreman-integration memory=none:foreman-write
// STATUS: complete
// TIER: T1
// EVIDENCE: internal/ladder/trbl134_test.go
