package ladder

import (
	"context"
	"strings"
	"testing"

	"github.com/trouble-agent/trouble/internal/types"
)

// mischief_test.go is §3.10a's demand battery (amendment TRBL-151): the
// gate-arm the board row demands, played directly against the public surface.
// AC-1: a resolve with no receipt is REFUSED with a typed error naming the
// missing leg. AC-2: a resolve WITH a receipt carries the fields on the record.
// AC-3: a mismatched receipt (landed != reverted, verdict fail, teardown
// residue) BLOCKS resolve with the typed verdict-mismatch error. AC-4: the
// adapter is config-gated and fails LOUD — a gate that never silently skips.

// fakeMischiefPort is the port fake the battery drives. It answers the calls
// the ledger would make and records the receipts it handed out.
type fakeMischiefPort struct {
	runReceipts   []types.MischiefReceipt
	runErr        error
	runCalls      int
	parseReceipt  *types.MischiefReceipt
	parseErr      error
	parseCalls    int
	parseReason   string // the mischiefReason a structured Parse error carries
	parseLeg      string // the mischiefLeg a structured Parse error carries
	runReason     string
	runLeg        string
	structuralRun bool // embed Run's error in the adapter's leg shape
	structuralPar bool
}

func (f *fakeMischiefPort) Run(ctx context.Context, inc types.Incident) (types.MischiefReceipt, error) {
	f.runCalls++
	if f.runErr != nil {
		return types.MischiefReceipt{}, f.runErr
	}
	if len(f.runReceipts) == 0 {
		return types.MischiefReceipt{}, nil
	}
	r := f.runReceipts[0]
	f.runReceipts = f.runReceipts[1:]
	return r, nil
}

func (f *fakeMischiefPort) Parse(ctx context.Context, inc types.Incident) (types.MischiefReceipt, error) {
	f.parseCalls++
	if f.parseErr != nil {
		return types.MischiefReceipt{}, f.parseErr
	}
	if f.parseReceipt == nil {
		return types.MischiefReceipt{}, newMischiefTestLegErr(f.parseLeg, f.parseReason)
	}
	return *f.parseReceipt, nil
}

// mischiefTestLegError is the adapter's typed shape re-declared locally so the
// structural mapping is exercised like a real internal/mischief failure.
type mischiefTestLegError struct {
	leg    string
	reason string
}

func (e *mischiefTestLegError) Error() string {
	return "mischief: leg " + e.leg + " failed: " + e.reason
}
func (e *mischiefTestLegError) MischiefLeg() string    { return e.leg }
func (e *mischiefTestLegError) MischiefReason() string { return e.reason }

func newMischiefTestLegErr(leg, reason string) error {
	return &mischiefTestLegError{leg: leg, reason: reason}
}

// mischiefConfig is the gate the arm runs under: mischief on, autonomy
// assisted (the demand's domain; shadow is check_mode-only).
func mischiefConfig(incRuns ...int) Config {
	cfg := DefaultConfig()
	cfg.Mischief.Enabled = true
	cfg.AutonomyMode = types.AutoAssisted
	return cfg
}

// mischiefHarness is a harness under the enabled gate, with autonomy assisted.
func mischiefHarness(t *testing.T, opts harnessOpts) *harness {
	t.Helper()
	opts.cfg = mischiefConfig()
	h := newHarness(t, opts)
	h.mischiefPort(&fakeMischiefPort{})
	return h
}

// mischiefPort re-points (or sets) the ladder's mischief port after New.
func (h *harness) mischiefPort(p MischiefPort) *fakeMischiefPort {
	if fp, ok := p.(*fakeMischiefPort); ok {
		h.l.deps.Mischief = fp
		return fp
	}
	h.l.deps.Mischief = p
	return nil
}

// mischiefReceipt is a receipt that PROVES recovery: everything the §3.10a
// mismatch function grades is satisfied.
func mischiefReceipt() types.MischiefReceipt {
	return types.MischiefReceipt{
		RunID:        "84c8a84cecf315c1",
		JournalPath:  "/var/lib/trouble/mischief/i-001/journal.jsonl",
		Landed:       1,
		Reverted:     1,
		VerdictPass:  true,
		TeardownGone: true,
		Verdict:      "recovered",
		RunClosed:    true,
	}
}

// verifyPassing drives the public Verify to a passing tuple (canary landed,
// events quiet) and returns the tuple.
func verifyPassing(t *testing.T, h *harness, inc string, st *incState) types.Evidence {
	t.Helper()
	h.canaryIn(t, st.Inc.Sig)
	h.index.events[st.Inc.Sig] = 0
	ev, err := h.l.Verify(context.Background(), inc, *st.Window)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if ev.Result != types.VerifyPassed {
		t.Fatalf("verify result = %q, want passed (the fixture's window)", string(ev.Result))
	}
	return ev
}

// lastTransitionPayload returns the newest KIncident payload (appendIncident's
// output) so the battery asserts the record the resolve actually wrote.
func lastTransitionRecord(t *testing.T, h *harness) map[string]any {
	t.Helper()
	h.ledger.mu.Lock()
	defer h.ledger.mu.Unlock()
	if len(h.ledger.records) == 0 {
		t.Fatal("the ledger is empty")
	}
	rec := h.ledger.records[len(h.ledger.records)-1]
	if rec.Kind != types.KIncident {
		t.Fatalf("newest record kind = %q, want incident", string(rec.Kind))
	}
	return rec.Payload
}

// ---------------------------------------------------------------------------
// AC-1: the refusal. A resolve with no receipt is refused, and the error names
// the missing leg.
// ---------------------------------------------------------------------------

func TestT38RefusesWithoutReceiptPortUnwired(t *testing.T) {
	cfg := mischiefConfig()
	// The port is deliberately NOT wired: mischiefHarness sets one, so this
	// test builds its own harness and leaves the gate in the daemon-possible
	// state of "enabled, port never registered".
	h := newHarness(t, harnessOpts{cfg: cfg, rules: playRule("rule-a")})
	inc, st := verifying(t, h, "ms-no-port")
	ev := passingEvidence(st)
	if _, err := h.l.Advance(context.Background(), inc, Transition{Trigger: "T38", Evidence: &ev}); err == nil {
		t.Fatal("T38 resolved while the mischief leg was unwired: the footgun, exactly")
	} else if got := CodeOf(err); got != types.CodeLadder022 {
		t.Errorf("T38 refusal code = %q, want TROUBLE-LADDER-022", got)
	} else if e, ok := err.(*Error); ok {
		if e.Reason != reasonMischiefNoPort {
			t.Errorf("refusal reason = %q, want %q (the leg must be NAMED)", e.Reason, reasonMischiefNoPort)
		}
		if !strings.Contains(e.Detail, "no mischief port") {
			t.Errorf("refusal detail %q does not name the missing leg", e.Detail)
		}
	}
	after, err := h.l.Incident(context.Background(), inc)
	if err != nil {
		t.Fatalf("Incident: %v", err)
	}
	if after.State != types.StVerifying {
		t.Errorf("state = %q, want verifying (a refusal never mutates state)", string(after.State))
	}
}

func TestT38RefusesWhenLegNeverRan(t *testing.T) {
	h := mischiefHarness(t, harnessOpts{rules: playRule("rule-a")})
	inc, st := verifying(t, h, "ms-leg-not-run")
	// The adapter answers Parse with journal_missing — the run dir holds no
	// journal, so the leg never ran for this window. The demand names it.
	fp := h.l.deps.Mischief.(*fakeMischiefPort)
	fp.parseLeg = "journal"
	fp.parseReason = "journal_missing"
	ev := passingEvidence(st)
	if _, err := h.l.Advance(context.Background(), inc, Transition{Trigger: "T38", Evidence: &ev}); err == nil {
		t.Fatal("T38 resolved with no mischief journal for the window")
	} else if got := CodeOf(err); got != types.CodeLadder022 {
		t.Errorf("refusal code = %q, want -022", got)
	} else if e := err.(*Error); e.Reason != reasonMischiefNotRun {
		t.Errorf("refusal reason = %q, want %q", e.Reason, reasonMischiefNotRun)
	}
	if fp.parseCalls != 1 {
		t.Errorf("Parse calls = %d, want 1 (the re-derivation path)", fp.parseCalls)
	}
}

// ---------------------------------------------------------------------------
// The gate arm, part one: a doctored journal (landed=3, reverted=2) BLOCKS
// resolve (AC-3) and the verify record still carries the leg's failure.
// ---------------------------------------------------------------------------

func TestGateArmDoctoredJournalRefused(t *testing.T) {
	h := mischiefHarness(t, harnessOpts{rules: playRule("rule-a")})
	inc, st := verifying(t, h, "ms-doctored")
	// The doctored journal: landed=3, reverted=2, the verdict field claimed
	// recovered. The counters and the grade are the two things the demand
	// grades separately — the doctoring hides in the counters.
	doctored := types.MischiefReceipt{
		RunID:        "doct-9f2c1d3e4b5a6c7d",
		JournalPath:  "/var/lib/trouble/mischief/ms-doctored/journal.jsonl",
		Landed:       3,
		Reverted:     2,
		VerdictPass:  true,
		TeardownGone: true,
		Verdict:      "recovered",
		RunClosed:    true,
	}
	h.l.deps.Mischief.(*fakeMischiefPort).runReceipts = []types.MischiefReceipt{doctored}
	ev := verifyPassing(t, h, inc, st)

	// The leg ran at window close (once), the tuple was not rewritten, and the
	// doctored receipt (landed=3, reverted=2, "recovered") was folded onto the
	// window for the demand to grade.
	fp := h.l.deps.Mischief.(*fakeMischiefPort)
	if fp.runCalls != 1 {
		t.Fatalf("the leg ran %d time(s) at window close, want 1", fp.runCalls)
	}
	if got := 3; st.Mischief == nil || st.Mischief.Landed != got {
		t.Fatalf("doctored receipt not folded: %v", st.Mischief)
	}
	if st.Evidence.Result != types.VerifyPassed {
		t.Errorf("the failed leg rewrote the passing tuple to %q — the leg is additive only", string(st.Evidence.Result))
	}

	// The verify record shows the leg's receipt, not a silent absence.
	rec, _ := lastVerify(t, h)
	mobj, ok := rec.Payload["mischief"].(map[string]any)
	if !ok {
		t.Fatalf("verify record carries no mischief object: %v", rec.Payload)
	}
	if mobj["landed"] != 3 || mobj["reverted"] != 2 {
		t.Errorf("verify mischief = landed %v reverted %v, want 3/2 (the doctored journal)", mobj["landed"], mobj["reverted"])
	}
	if b, ok := mobj["verdict_pass"].(bool); !ok || b != true {
		t.Errorf("verdict_pass = %v, want true (the doctoring hides in the counters, not the grade)", mobj["verdict_pass"])
	}

	// The resolve is BLOCKED with the typed mismatch error.
	if _, err := h.l.Advance(context.Background(), inc, Transition{Trigger: "T38", Evidence: &ev}); err == nil {
		t.Fatal("T38 resolved on a receipt where landed (3) != reverted (2) — the arm's refusal")
	} else if got := CodeOf(err); got != types.CodeLadder023 {
		t.Errorf("refusal code = %q, want TROUBLE-LADDER-023 (verdict-mismatch)", got)
	} else if e := err.(*Error); e.Reason != reasonMischiefCounters {
		t.Errorf("refusal reason = %q, want %q", e.Reason, reasonMischiefCounters)
	}
	after, err := h.l.Incident(context.Background(), inc)
	if err != nil {
		t.Fatalf("Incident: %v", err)
	}
	if after.State != types.StVerifying {
		t.Errorf("state = %q, want verifying", string(after.State))
	}

	// The refusal is named on the ledger: the newest KIncident payload carries
	// the mismatch code (refuseLocked's record).
	if got, _ := h.incidentPayload()["error_code"].(string); got != string(types.CodeLadder023) {
		t.Errorf("refusal record error_code = %q, want %q", got, string(types.CodeLadder023))
	}
}

// ---------------------------------------------------------------------------
// The gate arm, part two: a genuine PASS journal resolves, and the record
// carries the receipt fields verbatim (AC-2).
// ---------------------------------------------------------------------------

func TestGateArmGenuineJournalResolvesCarryingReceipt(t *testing.T) {
	h := mischiefHarness(t, harnessOpts{rules: playRule("rule-a")})
	inc, st := verifying(t, h, "ms-pass")
	// A genuine PASS journal: the fault landed and was reverted, recovery
	// graded, teardown gone, the run terminal.
	h.l.deps.Mischief.(*fakeMischiefPort).runReceipts = []types.MischiefReceipt{mischiefReceipt()}
	ev := verifyPassing(t, h, inc, st)

	if _, err := h.l.Advance(context.Background(), inc, Transition{Trigger: "T38", Evidence: &ev}); err != nil {
		t.Fatalf("T38 on a passing receipt: %v", err)
	}
	after, err := h.l.Incident(context.Background(), inc)
	if err != nil {
		t.Fatalf("Incident: %v", err)
	}
	if after.State != types.StResolved {
		t.Fatalf("state = %q, want resolved", string(after.State))
	}

	// The resolve record carries the receipt fields, named as the AC names
	// them: mischief_run_id, journal_path, landed, reverted, verdict_pass,
	// teardown_gone.
	rec := lastTransitionRecord(t, h)
	if rec["transition"] != "T38" {
		t.Fatalf("transition = %v, want T38", rec["transition"])
	}
	mobj, ok := rec["mischief"].(map[string]any)
	if !ok {
		t.Fatalf("resolve record carries no mischief object: %v", rec["mischief"])
	}
	for _, k := range []string{"mischief_run_id", "journal_path", "landed", "reverted", "verdict_pass", "teardown_gone"} {
		if _, ok := mobj[k]; !ok {
			t.Errorf("mischief object is missing the contract field %q", k)
		}
	}
	want := types.MischiefReceipt{
		RunID:        mobj["mischief_run_id"].(string),
		JournalPath:  mobj["journal_path"].(string),
		Landed:       mobj["landed"].(int),
		Reverted:     mobj["reverted"].(int),
		VerdictPass:  mobj["verdict_pass"].(bool),
		TeardownGone: mobj["teardown_gone"].(bool),
		Verdict:      mobj["verdict"].(string),
		RunClosed:    mobj["run_closed"].(bool),
	}
	if want.RunID != "84c8a84cecf315c1" || !want.VerdictPass || !want.TeardownGone || want.Landed != want.Reverted || !want.RunClosed {
		t.Errorf("resolve record receipt = %+v does not prove recovery", want)
	}
	if want.JournalPath == "" {
		t.Error("journal_path on the record is empty")
	}
}

// ---------------------------------------------------------------------------
// AC-3 across every mismatch the contract grades.
// ---------------------------------------------------------------------------

func TestReceiptMismatchBlocksResolveTyped(t *testing.T) {
	cases := []struct {
		name    string
		rcpt    types.MischiefReceipt
		wantRsn string
	}{
		{"landed_ne_reverted", types.MischiefReceipt{RunID: "r1", RunClosed: true, Landed: 3, Reverted: 2, VerdictPass: true, TeardownGone: true}, reasonMischiefCounters},
		{"verdict_failed", types.MischiefReceipt{RunID: "r2", RunClosed: true, Landed: 1, Reverted: 1, VerdictPass: false, TeardownGone: true, Verdict: "not_recovered"}, reasonMischiefVerdict},
		{"teardown_residue", types.MischiefReceipt{RunID: "r3", RunClosed: true, Landed: 1, Reverted: 1, VerdictPass: true, TeardownGone: false}, reasonMischiefTeardown},
		{"not_closed", types.MischiefReceipt{RunID: "r4", Landed: 1, Reverted: 1, VerdictPass: true, TeardownGone: true}, reasonMischiefNotClosed},
		{"no_fault_landed", types.MischiefReceipt{RunID: "r5", RunClosed: true, Landed: 0, Reverted: 0, VerdictPass: true, TeardownGone: true}, reasonMischiefNoFault},
		{"no_run_id", types.MischiefReceipt{}, reasonMischiefNotRun},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			h := mischiefHarness(t, harnessOpts{rules: playRule("rule-a")})
			inc, st := verifying(t, h, "ms-mismatch-"+c.name)
			h.l.deps.Mischief.(*fakeMischiefPort).runReceipts = []types.MischiefReceipt{c.rcpt}
			ev := verifyPassing(t, h, inc, st)
			if _, err := h.l.Advance(context.Background(), inc, Transition{Trigger: "T38", Evidence: &ev}); err == nil {
				t.Fatalf("T38 resolved on a mismatched receipt (%s)", c.name)
			} else if got := CodeOf(err); got != types.CodeLadder023 {
				t.Errorf("refusal code = %q, want -023", got)
			} else if e := err.(*Error); e.Reason != c.wantRsn {
				t.Errorf("refusal reason = %q, want %q", e.Reason, c.wantRsn)
			}
			after, err := h.l.Incident(context.Background(), inc)
			if err != nil {
				t.Fatalf("Incident: %v", err)
			}
			if after.State != types.StVerifying {
				t.Errorf("state moved to %q on a mismatched receipt", string(after.State))
			}
		})
	}
}

// ---------------------------------------------------------------------------
// AC-4: the leg runs LOUD or not at all. Config-gating and the leg's mapping.
// ---------------------------------------------------------------------------

func TestGateOffResolveCarriesNotDemandedShape(t *testing.T) {
	cfg := DefaultConfig() // mischief disabled (the shipped default), shadow mode
	cfg.AutonomyMode = types.AutoAssisted
	h := newHarness(t, harnessOpts{cfg: cfg, rules: playRule("rule-a")})
	inc, st := verifying(t, h, "ms-gate-off")
	ev := verifyPassing(t, h, inc, st)
	if _, err := h.l.Advance(context.Background(), inc, Transition{Trigger: "T38", Evidence: &ev}); err != nil {
		t.Fatalf("T38 with the gate off: %v", err)
	}
	rec := lastTransitionRecord(t, h)
	mobj, ok := rec["mischief"].(map[string]any)
	if !ok {
		t.Fatalf("resolve record carries no mischief object with the gate off: %v", rec["mischief"])
	}
	if b, _ := mobj["receipt"].(bool); b != false {
		t.Errorf("receipt flag = %v, want false", mobj["receipt"])
	}
	if r, _ := mobj["reason"].(string); r != "gate_off" {
		t.Errorf("not-demanded reason = %q, want gate_off", r)
	}
}

func TestGateOnShadowCarriesNotDemandedShape(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Mischief.Enabled = true // shadow stays check_mode-only: no fault, no demand
	h := newHarness(t, harnessOpts{cfg: cfg, rules: playRule("rule-a")})
	inc, st := verifying(t, h, "ms-shadow")
	ev := verifyPassing(t, h, inc, st)
	if _, err := h.l.Advance(context.Background(), inc, Transition{Trigger: "T38", Evidence: &ev}); err != nil {
		t.Fatalf("T38 in shadow: %v", err)
	}
	rec := lastTransitionRecord(t, h)
	mobj := rec["mischief"].(map[string]any)
	if mobj["reason"] != "shadow_mode" {
		t.Errorf("reason = %v, want shadow_mode", mobj["reason"])
	}
	if port, ok := h.l.deps.Mischief.(*fakeMischiefPort); ok && port.runCalls != 0 {
		t.Errorf("the leg ran %d time(s) in shadow — a fault was landed without the operator's consent", port.runCalls)
	}
}

func TestGateOnNoWorkCarriesNotDemandedShape(t *testing.T) {
	// An incident that reached verifying without a T08 play apply (PlayRuns=0)
	// never mutated anything: no receipt is demanded. The record says why.
	h := mischiefHarness(t, harnessOpts{rules: playRule("rule-a")})
	inc, st := verifying(t, h, "ms-no-work")
	st.PlayRuns = 0 // the work-verified demand is about WORK; none ran here
	ev := verifyPassing(t, h, inc, st)
	if _, err := h.l.Advance(context.Background(), inc, Transition{Trigger: "T38", Evidence: &ev}); err != nil {
		t.Fatalf("T38 with no work run: %v", err)
	}
	rec := lastTransitionRecord(t, h)
	mobj := rec["mischief"].(map[string]any)
	if mobj["reason"] != "no_work_run" {
		t.Errorf("reason = %v, want no_work_run", mobj["reason"])
	}
}

func TestLegFailureMappingIsStructural(t *testing.T) {
	cases := []struct{ leg, reason, wantToken string }{
		{"plane_binary", "plane_binary_missing", reasonMischiefBinary},
		{"plane_run", "exec_failed", reasonMischiefRun},
		{"journal", "journal_missing", reasonMischiefJournal},
		{"teardown_status", "status_failed", reasonMischiefStatus},
	}
	for _, c := range cases {
		t.Run(c.leg, func(t *testing.T) {
			got := mischiefLegError(newMischiefTestLegErr(c.leg, c.reason))
			if got.Code != types.CodeLadder022 {
				t.Errorf("leg %s: code = %q, want -022", c.leg, got.Code)
			}
			if got.Reason != c.wantToken {
				t.Errorf("leg %s: reason = %q, want %q", c.leg, got.Reason, c.wantToken)
			}
		})
	}
}

// The leg runs ONCE per window: a re-graded window reuses the cached attempt,
// and a NEW window re-runs the leg (the receipt is per-window evidence).
func TestLegRunsOncePerWindowAndReRunsOnNewWindow(t *testing.T) {
	h := mischiefHarness(t, harnessOpts{rules: playRule("rule-a")})
	inc, st := verifying(t, h, "ms-once")
	verifyPassing(t, h, inc, st)
	fp := h.l.deps.Mischief.(*fakeMischiefPort)
	if fp.runCalls != 1 {
		t.Fatalf("first window close: leg ran %d time(s)", fp.runCalls)
	}
	// A second Verify on the SAME window adds no run.
	_, err := h.l.Verify(context.Background(), inc, *st.Window)
	if err != nil {
		t.Fatalf("re-verify: %v", err)
	}
	if fp.runCalls != 1 {
		t.Errorf("leg re-ran on an already-graded window (calls=%d), want cached", fp.runCalls)
	}
	// A new window re-runs: the prior receipt is stale evidence for a new one.
	st.MischiefForWindow = ""
	verifyPassing(t, h, inc, st)
	if fp.runCalls != 2 {
		t.Errorf("new window: leg calls = %d, want 2", fp.runCalls)
	}
}

// ---------------------------------------------------------------------------
// The configuration plumbing (AC-4's gate): FromValues folds the keys, an
// enabled gate with a useless invocation is a resolution refusal, and unknown
// mischief keys are refused.
// ---------------------------------------------------------------------------

func TestMischiefConfigFoldsAndValidates(t *testing.T) {
	vals := func(kv map[string]any) []types.ConfigValue {
		out := make([]types.ConfigValue, 0, len(kv))
		for k, v := range kv {
			out = append(out, types.ConfigValue{Key: k, Value: v, Source: "file"})
		}
		return out
	}

	// The gate folds.
	cfg, err := FromValues(vals(map[string]any{
		"verification.mischief.enabled": true,
		"verification.mischief.binary":  "/usr/local/bin/mischief",
		"verification.mischief.timeout": "90s",
		"verification.mischief.args":    []any{"battery", "--plan", "fix-verify"},
	}))
	if err != nil {
		t.Fatalf("FromValues: %v", err)
	}
	if !cfg.Mischief.Enabled || cfg.Mischief.Binary != "/usr/local/bin/mischief" {
		t.Errorf("mischief config folded wrong: %+v", cfg.Mischief)
	}
	if cfg.Mischief.Timeout != types.Duration("90s") {
		t.Errorf("timeout = %s, want 90s", cfg.Mischief.Timeout)
	}
	if len(cfg.Mischief.Args) != 3 || cfg.Mischief.Args[0] != "battery" {
		t.Errorf("args folded wrong: %v", cfg.Mischief.Args)
	}

	// An enabled gate with an empty invocation is a resolution refusal: an
	// invocation that runs nothing can never prove recovery.
	if _, err := FromValues(vals(map[string]any{
		"verification.mischief.enabled": true,
		"verification.mischief.binary":  "mischief",
		"verification.mischief.args":    []any{},
	})); err == nil {
		t.Fatal("an enabled gate with empty args resolved")
	} else if got := CodeOf(err); got != types.CodeLadder005 {
		t.Errorf("refusal code = %q, want TROUBLE-LADDER-005", got)
	} else if !strings.Contains(err.Error(), "verification.mischief.args") {
		t.Errorf("refusal does not name the offending key: %v", err)
	}

	// The default posture ships OFF (defaults carry nothing to refuse).
	def, derr := FromValues(nil)
	if derr != nil {
		t.Fatalf("FromValues(nil): %v", derr)
	}
	if def.Mischief.Enabled {
		t.Error("the mischief gate defaults to ON — the shipped posture is off")
	}

	// A non-positive timeout is a refusal.
	if _, err := FromValues(vals(map[string]any{
		"verification.mischief.enabled": true,
		"verification.mischief.timeout": "0s",
		"verification.mischief.args":    []any{"battery"},
	})); err == nil || CodeOf(err) != types.CodeLadder005 {
		t.Errorf("timeout=0s: got %v, want a -005 refusal", err)
	}

	// Unknown mischief keys are refused (the §2.2 namespace rule).
	if _, err := FromValues(vals(map[string]any{
		"verification.mischief.mode": "yolo",
	})); err == nil || CodeOf(err) != types.CodeLadder005 {
		t.Errorf("unknown mischief key: got %v, want a -005 refusal", err)
	}
}
