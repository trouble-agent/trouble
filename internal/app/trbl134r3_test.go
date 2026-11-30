package app

// trbl134r3_test.go — TRBL-134-R3's production-path regression. The ladder unit
// tests in internal/ladder prove the table walk; THESE tests run the daemon end
// to end: a real boot (RunDaemon), a real sentinel ingest (POST
// /api/1/event/), the composition root's own cadence loop driving the ladder
// (never an explicit Drive call from the test or the wiring), and the incident's
// outcome read back out of the ledger.

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/trouble-agent/trouble/internal/types"
)

// trbl134Probe is the generic JSON error a reporter sends (§3.6 dialect): an
// event the sentinel parses, scrubs, groups and opens an incident for through
// the sentinel→ladder bridge.
const trbl134ProbeMessage = "trbl134 probe: systemd unit myservice.service crashed (exit 255)"

func trbl134PostEvent(t *testing.T, h *harness, eventSuffix string) {
	t.Helper()
	bind := h.d.Cfg.Ingest.Bind
	body := fmt.Sprintf(`{"event_id":"0000ffff0000ffff0000ffff%s","level":"error","message":%q,"exception":{"type":"Trbl134Probe","value":%q}}`,
		eventSuffix, trbl134ProbeMessage, trbl134ProbeMessage)
	resp, err := http.Post("http://"+bind+"/api/1/event/?sentry_key="+routesWiringPubKey, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post event: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/1/event/ = %d, want 200", resp.StatusCode)
	}
}

// trbl134Wait polls the ledger until want is true, bounded by the driver's own
// cadence (the config sets ladder.drive_interval=200ms) plus slack.
func trbl134Wait(t *testing.T, h *harness, want func(recs []types.Record) bool, what string) []types.Record {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var recs []types.Record
	for {
		recs = allRecords(t, h)
		if want(recs) {
			return recs
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s: the unattended incident never reached its outcome within the drive cadence", what)
	return nil
}

// trbl134NewIncidents scopes the walk to the incident(s) the probe created:
// incident records appended after the baseline count, so a host sensor's own
// incidents (this is a real boot) cannot satisfy the assertion.
func trbl134NewIncidents(t *testing.T, h *harness, baselineIncidents int) []types.Record {
	t.Helper()
	var out []types.Record
	n := 0
	for _, rec := range allRecords(t, h) {
		if rec.Kind != types.KIncident {
			continue
		}
		n++
		if n > baselineIncidents {
			out = append(out, rec)
		}
	}
	if len(out) == 0 {
		t.Fatal("the probe never opened an incident (no incident records after the baseline)")
	}
	return out
}

func trbl134Count(t *testing.T, h *harness, kinds ...types.RecordKind) map[types.RecordKind]int {
	t.Helper()
	tally := map[types.RecordKind]int{}
	for _, rec := range allRecords(t, h) {
		for _, k := range kinds {
			if rec.Kind == k {
				tally[k]++
			}
		}
	}
	return tally
}

func trbl134TransitionRecs(recs []types.Record, inc string, transition string) []types.Record {
	var out []types.Record
	for _, rec := range recs {
		if rec.Kind != types.KIncident || rec.Inc != inc {
			continue
		}
		if tr, _ := rec.Payload["transition"].(string); tr == transition {
			out = append(out, rec)
		}
	}
	return out
}

// TestTRBL134R3IngestedIncidentRunsItsPlay is arm A of the acceptance: with the
// shipped default play installed, a generic-JSON error admitted by the real
// daemon leaves `recorded`, drafts the play (T03) and enters the run-started
// checkpoint (T08) carrying a real play-run record with a non-empty
// play_version — all inside the cadence loop, never a human action and never an
// explicit Drive call in the wiring.
func TestTRBL134R3IngestedIncidentRunsItsPlay(t *testing.T) {
	// The play the ladder drafts for a rule-less (sentinel-born) incident: the
	// shipped example's read-only fallback (SPEC-06 §3.7).
	plays := filepath.Join(t.TempDir(), "plays")
	examples := filepath.Join(repositoryRootFromThisTest(t), "examples", "plays")
	if err := os.MkdirAll(plays, 0o755); err != nil {
		t.Fatalf("mkdir plays: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(examples, "default@1.toml"))
	if err != nil {
		t.Fatalf("read the shipped default play: %v", err)
	}
	if err := os.WriteFile(filepath.Join(plays, "default@1.toml"), raw, 0o644); err != nil {
		t.Fatalf("install play: %v", err)
	}

	h := bootWithExtraTables(t, fmt.Sprintf(`
[ladder]
drive_interval = "200ms"

[registry]
plays_dir = %q

[[projects]]
id = "1"
slug = "trbl134"
public_key = %q
quota_epm = 600
enabled = true
`, plays, routesWiringPubKey))

	baselineIncidents := 0
	for _, rec := range allRecords(t, h) {
		if rec.Kind == types.KIncident {
			baselineIncidents++
		}
	}

	trbl134PostEvent(t, h, "0102030405060708")

	var playRun types.Record
	trbl134Wait(t, h, func(rs []types.Record) bool {
		for _, rec := range rs {
			if rec.Kind != types.KPlayRun {
				continue
			}
			if v, ok := rec.Payload["play_version"].(float64); ok && v > 0 {
				playRun = rec
				return true
			}
		}
		return false
	}, "a play_run record with a non-empty play_version")

	// The T08 transition record is appended on the walk step AFTER the stage has
	// run, so it can trail the play_run record by an instant; wait for it too.
	var t08rec types.Record
	trbl134Wait(t, h, func(rs []types.Record) bool {
		for _, rec := range rs {
			if rec.Kind != types.KIncident || rec.Inc != playRun.Inc {
				continue
			}
			if tr, _ := rec.Payload["transition"].(string); tr == "T08" {
				t08rec = rec
				return true
			}
		}
		return false
	}, "the T08 (run_started_check) record behind the play run")

	// Arm A: T08 with the run behind it.
	newInc := trbl134NewIncidents(t, h, baselineIncidents)
	t08 := trbl134TransitionRecs(newInc, playRun.Inc, "T08")
	if len(t08) == 0 {
		t.Fatalf("the play run on %s has no T08 (run_started_check) record behind it", playRun.Inc)
	}
	if rung, _ := t08[0].Payload["rung"].(string); rung != string(types.RungPlay) {
		t.Errorf("T08 payload.rung = %q, want %q", rung, string(types.RungPlay))
	}
	if t08[0].RecID != t08rec.RecID {
		t.Errorf("waited for T08 record %s but the post-baseline set holds %s", t08rec.RecID, t08[0].RecID)
	}
	if runs := trbl134TransitionRecs(newInc, playRun.Inc, "T03"); len(runs) == 0 {
		t.Errorf("no T03 (rung_advance_play) record: the incident never drafted the play")
	}
	if tally := trbl134Count(t, h, types.KAgentRun); tally[types.KAgentRun] != 0 {
		t.Errorf("agent_run records = %d, want 0: the play checkpoint must not fabricate an agent run", tally[types.KAgentRun])
	}
}

// TestTRBL134R3IngestedIncidentEndsInTypedEscalation is arm B of the
// acceptance, and the dead-end's production red-proof: with NO play on disk the
// unattended incident fails the rung closed (T09, no_runnable_task) and the
// SAME cadence takes it to the typed terminal escalation (T18,
// pending_human:true). It never rests at play:drafted or play:failed.
func TestTRBL134R3IngestedIncidentEndsInTypedEscalation(t *testing.T) {
	h := bootWithExtraTables(t, fmt.Sprintf(`
[ladder]
drive_interval = "200ms"

[[projects]]
id = "1"
slug = "trbl134"
public_key = %q
quota_epm = 600
enabled = true
`, routesWiringPubKey))

	baselineIncidents := 0
	for _, rec := range allRecords(t, h) {
		if rec.Kind == types.KIncident {
			baselineIncidents++
		}
	}

	trbl134PostEvent(t, h, "0a0b0c0d0e0f1011")

	var escalated types.Record
	trbl134Wait(t, h, func(rs []types.Record) bool {
		for _, rec := range rs {
			if rec.Kind != types.KIncident || rec.Payload["transition"] != "T18" {
				continue
			}
			if rec.Payload["pending_human"] != true {
				t.Errorf("a T18 record landed with pending_human = %v, want true", rec.Payload["pending_human"])
				return true
			}
			escalated = rec
			return true
		}
		return false
	}, "the T18 typed terminal escalation")

	newInc := trbl134NewIncidents(t, h, baselineIncidents)
	t09 := trbl134TransitionRecs(newInc, escalated.Inc, "T09")
	if len(t09) == 0 {
		t.Fatalf("the escalation on %s was not preceded by a T09 (no_runnable_task) record", escalated.Inc)
	}
	if reason, _ := t09[0].Payload["reason"].(string); reason != "no_runnable_task" {
		t.Errorf("T09 payload.reason = %q, want no_runnable_task", reason)
	}
	tally := trbl134Count(t, h, types.KPlayRun, types.KAgentRun)
	if tally[types.KPlayRun] != 0 || tally[types.KAgentRun] != 0 {
		t.Errorf("fabricated run records: play_run=%d agent_run=%d, want 0/0 (nothing runnable, no agent port)", tally[types.KPlayRun], tally[types.KAgentRun])
	}
}
