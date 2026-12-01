package mischief

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/trouble-agent/trouble/internal/types"
)

// mischief_test.go is the internal/mischief battery for SPEC-05 §3.10a
// (amendment TRBL-151): the journal fold, the teardown probe rule, the typed
// leg failures, and the exec path against stub plane binaries. The fixture
// journals are byte-level examples of mischief's own run-journal envelope —
// the doctored one is the GATE ARM's landed=3/reverted=2 case.

const genuineJournal = `{"type":"run_planned","run_id":"84c8a84cecf315c1","seq":0,"ts":1795040158,"fields":{"faults":"F-008","faults_count":"1","kind":"plan","mode":"preview"}}
{"type":"fault_armed","run_id":"84c8a84cecf315c1","seq":1,"ts":1795040159,"fields":{"fault":"F-008"}}
{"type":"fault_landed","run_id":"84c8a84cecf315c1","seq":2,"ts":1795040160,"fields":{"fault":"F-008","proof":"size=0 while writer holds fd"}}
{"type":"fault_reverted","run_id":"84c8a84cecf315c1","seq":3,"ts":1795040166,"fields":{"fault":"F-008","proof":"restored byte-identical"}}
{"type":"verdict","run_id":"84c8a84cecf315c1","seq":4,"ts":1795040167,"verdict":"recovered"}
{"type":"run_closed","run_id":"84c8a84cecf315c1","seq":5,"ts":1795040168,"verdict":"recovered"}
`

// doctoredJournal is the GATE ARM's mismatch fixture: three faults landed, two
// reverted — the receipt says so and the ladder refuses the resolve.
const doctoredJournal = `{"type":"run_planned","run_id":"0aa9bb9ccedd0011","seq":0,"ts":1795040158,"fields":{"faults":"F-008"}}
{"type":"fault_landed","run_id":"0aa9bb9ccedd0011","seq":1,"ts":1795040160,"fields":{"fault":"F-008"}}
{"type":"fault_landed","run_id":"0aa9bb9ccedd0011","seq":2,"ts":1795040161,"fields":{"fault":"F-008"}}
{"type":"fault_landed","run_id":"0aa9bb9ccedd0011","seq":3,"ts":1795040162,"fields":{"fault":"F-008"}}
{"type":"fault_reverted","run_id":"0aa9bb9ccedd0011","seq":4,"ts":1795040163,"fields":{"fault":"F-008"}}
{"type":"fault_reverted","run_id":"0aa9bb9ccedd0011","seq":5,"ts":1795040164,"fields":{"fault":"F-008"}}
{"type":"verdict","run_id":"0aa9bb9ccedd0011","seq":6,"ts":1795040165,"verdict":"recovered"}
{"type":"run_closed","run_id":"0aa9bb9ccedd0011","seq":7,"ts":1795040166,"verdict":"recovered"}
`

// verdictFailedJournal: the run closed green but graded not_recovered.
const verdictFailedJournal = `{"type":"fault_landed","run_id":"1bb2cc3dd44f5566","seq":0,"ts":1795040160,"fields":{}}
{"type":"fault_reverted","run_id":"1bb2cc3dd44f5566","seq":1,"ts":1795040166,"fields":{}}
{"type":"verdict","run_id":"1bb2cc3dd44f5566","seq":2,"ts":1795040167,"verdict":"not_recovered"}
{"type":"run_closed","run_id":"1bb2cc3dd44f5566","seq":3,"ts":1795040168,"verdict":"not_recovered"}
`

// noCloseJournal: landed == reverted, verdict recovered, but the run never
// wrote its terminal record.
const noCloseJournal = `{"type":"fault_landed","run_id":"2cc3dd4ee55a6677","seq":0,"ts":1795040160,"fields":{}}
{"type":"fault_reverted","run_id":"2cc3dd4ee55a6677","seq":1,"ts":1795040166,"fields":{}}
{"type":"verdict","run_id":"2cc3dd4ee55a6677","seq":2,"ts":1795040167,"verdict":"recovered"}
`

// unknownTypeJournal carries an alien record type: the read fails closed.
const unknownTypeJournal = `{"type":"fault_landed","run_id":"3dd4ee5ff66b7788","seq":0,"ts":1795040160,"fields":{}}
{"type":"teardown_magic","run_id":"3dd4ee5ff66b7788","seq":1,"ts":1795040161,"fields":{}}
`

// mismatchedRunIDJournal: two run ids in one journal — never a receipt.
const mismatchedRunIDJournal = `{"type":"fault_landed","run_id":"4ee5ff6aa77c8899","seq":0,"ts":1795040160,"fields":{}}
{"type":"fault_reverted","run_id":"zz99yy8xx77w6655","seq":1,"ts":1795040166,"fields":{}}
`

// statusGone is mischief's reverter status document with no live holds and no
// revert_failed holds: teardown gone.
const statusGone = `{"boot_id":"b1","holds":[],"revert_failed_holds":[],"history":[]}`

// statusHolds carries one live hold.
const statusHolds = `{"boot_id":"b1","holds":[{"hold_id":"h1","fault_id":"F-008","status":"armed"}],"revert_failed_holds":[],"history":[]}`

// statusRevertFailed carries one revert_failed hold — a fault may still be live.
const statusRevertFailed = `{"boot_id":"b1","holds":[],"revert_failed_holds":[{"hold_id":"h1","fault_id":"F-008","status":"revert_failed"}],"history":[]}`

// writeRunDir materialises a run dir for Parse (journal + status document).
func writeRunDir(t *testing.T, base, journal, status string) *Runner {
	t.Helper()
	r := &Runner{Binary: "unused-by-parse", Timeout: time.Second, Args: []string{"x"}, Dir: base}
	dir := r.RunDir("inc_test")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(r.JournalPath("inc_test"), []byte(journal), 0o600); err != nil {
		t.Fatalf("write journal: %v", err)
	}
	if err := os.WriteFile(r.StatusPath("inc_test"), []byte(status), 0o600); err != nil {
		t.Fatalf("write status: %v", err)
	}
	return r
}

func inc() types.Incident { return types.Incident{ID: "inc_test"} }

func wantLeg(t *testing.T, err error, leg Leg, reason string) {
	t.Helper()
	if err == nil {
		t.Fatalf("want a typed leg error %s/%s, got nil", leg, reason)
	}
	var me *Error
	if !errors.As(err, &me) {
		t.Fatalf("want a *mischief.Error, got %T: %v", err, err)
	}
	if me.Leg != leg || me.Reason != reason {
		t.Fatalf("typed error = %s/%s, want %s/%s", me.Leg, me.Reason, leg, reason)
	}
}

// TestParseGenuinePassReceipt: a genuine PASS journal + a clean teardown probe
// fold into an all-green receipt — the GATE ARM's happy path.
func TestParseGenuinePassReceipt(t *testing.T) {
	r := writeRunDir(t, t.TempDir(), genuineJournal, statusGone)
	got, err := r.Parse(context.Background(), inc())
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got.RunID != "84c8a84cecf315c1" {
		t.Errorf("mischief_run_id = %q", got.RunID)
	}
	if !strings.HasSuffix(got.JournalPath, filepath.Join("inc_test", "journal.jsonl")) {
		t.Errorf("journal_path = %q", got.JournalPath)
	}
	if got.Landed != 1 || got.Reverted != 1 {
		t.Errorf("landed/reverted = %d/%d, want 1/1", got.Landed, got.Reverted)
	}
	if !got.VerdictPass || got.Verdict != "recovered" {
		t.Errorf("verdict_pass/verdict = %t/%q, want true/recovered", got.VerdictPass, got.Verdict)
	}
	if !got.TeardownGone {
		t.Errorf("teardown_gone = false, want true")
	}
	if !got.RunClosed {
		t.Errorf("run_closed = false, want true")
	}
}

// TestParseDoctoredCounters: landed=3, reverted=2 — the receipt carries the
// mismatch and the ladder's verdict-mismatch refusal names it.
func TestParseDoctoredCounters(t *testing.T) {
	r := writeRunDir(t, t.TempDir(), doctoredJournal, statusGone)
	got, err := r.Parse(context.Background(), inc())
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got.Landed != 3 || got.Reverted != 2 {
		t.Fatalf("landed/reverted = %d/%d, want the doctored 3/2", got.Landed, got.Reverted)
	}
}

// TestParseVerdictFailures: not_recovered, unknown and empty verdict values all
// fail the receipt closed — the pass set is exactly {recovered, degraded}.
func TestParseVerdictFailures(t *testing.T) {
	cases := map[string]struct {
		verdict string
	}{
		"not_recovered":    {"not_recovered"},
		"hung":             {"hung"},
		"corrupted":        {"corrupted"},
		"no_op":            {"no_op"},
		"aborted":          {"aborted"},
		"flaky":            {"flaky"},
		"void":             {"void"},
		"unknown value":    {"kind_of_fine"},
		"empty (ungraded)": {""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			jrnl := strings.Replace(genuineJournal, `"verdict":"recovered"`, `"verdict":"`+tc.verdict+`"`, -1)
			r := writeRunDir(t, t.TempDir(), jrnl, statusGone)
			got, err := r.Parse(context.Background(), inc())
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if got.VerdictPass {
				t.Fatalf("verdict %q graded pass; only recovered/degraded pass", tc.verdict)
			}
			if got.Verdict != tc.verdict {
				t.Fatalf("receipt verdict = %q, want %q", got.Verdict, tc.verdict)
			}
		})
	}
	// The vocabulary's two passing values pass.
	for _, v := range []string{"recovered", "degraded"} {
		jrnl := strings.Replace(genuineJournal, `"verdict":"recovered"`, `"verdict":"`+v+`"`, -1)
		r := writeRunDir(t, t.TempDir(), jrnl, statusGone)
		got, err := r.Parse(context.Background(), inc())
		if err != nil {
			t.Fatalf("Parse(%s): %v", v, err)
		}
		if !got.VerdictPass {
			t.Errorf("verdict %s must pass", v)
		}
	}
}

// TestParseRunNotClosed: no run_closed record — the receipt records it and the
// ladder refuses (a run that never closed proves nothing).
func TestParseRunNotClosed(t *testing.T) {
	r := writeRunDir(t, t.TempDir(), noCloseJournal, statusGone)
	got, err := r.Parse(context.Background(), inc())
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got.RunClosed {
		t.Fatal("run_closed = true without a run_closed record")
	}
}

// TestParseTeardownResidue: live holds and revert_failed holds both leave
// teardown_gone false — mischief's may-be-live rule, inverted.
func TestParseTeardownResidue(t *testing.T) {
	for name, doc := range map[string]string{"live holds": statusHolds, "revert_failed": statusRevertFailed} {
		t.Run(name, func(t *testing.T) {
			r := writeRunDir(t, t.TempDir(), genuineJournal, doc)
			got, err := r.Parse(context.Background(), inc())
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if got.TeardownGone {
				t.Fatalf("teardown_gone = true with %s", name)
			}
		})
	}
}

// TestParseTypedLegFailures: every absent/corrupt artifact is a typed leg
// failure, never a silent skip.
func TestParseTypedLegFailures(t *testing.T) {
	t.Run("journal missing", func(t *testing.T) {
		r := writeRunDir(t, t.TempDir(), genuineJournal, statusGone)
		if err := os.Remove(r.JournalPath("inc_test")); err != nil {
			t.Fatalf("remove: %v", err)
		}
		_, err := r.Parse(context.Background(), inc())
		wantLeg(t, err, LegJournal, "journal_missing")
	})
	t.Run("status missing", func(t *testing.T) {
		r := writeRunDir(t, t.TempDir(), genuineJournal, statusGone)
		if err := os.Remove(r.StatusPath("inc_test")); err != nil {
			t.Fatalf("remove: %v", err)
		}
		_, err := r.Parse(context.Background(), inc())
		wantLeg(t, err, LegStatus, "status_missing")
	})
	t.Run("unknown record type", func(t *testing.T) {
		r := writeRunDir(t, t.TempDir(), unknownTypeJournal, statusGone)
		_, err := r.Parse(context.Background(), inc())
		wantLeg(t, err, LegJournal, "record_unknown_type")
	})
	t.Run("run id mismatch", func(t *testing.T) {
		r := writeRunDir(t, t.TempDir(), mismatchedRunIDJournal, statusGone)
		_, err := r.Parse(context.Background(), inc())
		wantLeg(t, err, LegJournal, "run_id_mismatch")
	})
	t.Run("unparsable line", func(t *testing.T) {
		r := writeRunDir(t, t.TempDir(), "{not json\n", statusGone)
		_, err := r.Parse(context.Background(), inc())
		wantLeg(t, err, LegJournal, "record_unparsable")
	})
	t.Run("missing run id", func(t *testing.T) {
		r := writeRunDir(t, t.TempDir(), `{"type":"fault_landed","seq":0,"ts":1}
`, statusGone)
		_, err := r.Parse(context.Background(), inc())
		wantLeg(t, err, LegJournal, "run_id_missing")
	})
	t.Run("status unparsable", func(t *testing.T) {
		r := writeRunDir(t, t.TempDir(), genuineJournal, "[1,2]")
		_, err := r.Parse(context.Background(), inc())
		wantLeg(t, err, LegStatus, "status_unparsable")
	})
}

// stubPlane writes a stub mischief binary: `status --dir D --json` prints the
// teardown document; the run invocation writes the journal into D and exits
// with the configured code (after an optional sleep, for the timeout case).
func stubPlane(t *testing.T, dir string, journal, status string, exitCode int, sleep time.Duration) string {
	t.Helper()
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"status\" ]; then\n" +
		"  cat <<'EOF'\n" + status + "\nEOF\n" +
		"  exit 0\n" +
		"fi\n"
	if sleep > 0 {
		// exec REPLACES the shell with the sleep: the deadline's kill then
		// reaches the process holding the output pipes, so CombinedOutput
		// returns instead of waiting out an orphaned child.
		script += "exec sleep " + sleep.Truncate(100*time.Millisecond).String() + "\n"
	}
	if journal != "" {
		script += "while [ $# -gt 0 ]; do\n" +
			"  if [ \"$1\" = \"--dir\" ]; then D=\"$2\"; fi\n" +
			"  shift\n" +
			"done\n" +
			"mkdir -p \"$D\"\n" +
			"cat <<'EOF' > \"$D/journal.jsonl\"\n" + journal + "EOF\n"
	}
	script += "exit " + strconv.Itoa(exitCode) + "\n"
	path := filepath.Join(dir, "stub-mischief.sh")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write stub: %v", err)
	}
	return path
}

// TestRunFullLegHappyPath: the exec path lands the journal, probes teardown
// and returns the receipt.
func TestRunFullLegHappyPath(t *testing.T) {
	base := t.TempDir()
	bin := stubPlane(t, base, genuineJournal, statusGone, 0, 0)
	r := &Runner{Binary: bin, Timeout: 10 * time.Second, Args: []string{"battery", "--plan", "fix-verify"}, Dir: base}
	got, err := r.Run(context.Background(), inc())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got.RunID != "84c8a84cecf315c1" || got.Landed != 1 || got.Reverted != 1 || !got.VerdictPass || !got.TeardownGone || !got.RunClosed {
		t.Fatalf("receipt = %+v", got)
	}
	// The run dir holds both artifacts, so Parse re-derives the same receipt
	// (the resume path).
	again, err := r.Parse(context.Background(), inc())
	if err != nil {
		t.Fatalf("Parse after Run: %v", err)
	}
	if again != got {
		t.Fatalf("Parse re-derivation differs: %+v vs %+v", again, got)
	}
}

// TestRunBinaryMissing: the LOUD leg failure when the plane binary is absent —
// never a silent skip.
func TestRunBinaryMissing(t *testing.T) {
	r := &Runner{Binary: filepath.Join(t.TempDir(), "no-such-mischief"), Timeout: time.Second, Args: []string{"battery"}, Dir: t.TempDir()}
	_, err := r.Run(context.Background(), inc())
	wantLeg(t, err, LegBinary, "binary_missing")
}

// TestRunRunFailure: a non-zero plane exit is a typed run failure naming the
// exit.
func TestRunRunFailure(t *testing.T) {
	base := t.TempDir()
	bin := stubPlane(t, base, "", statusGone, 7, 0)
	r := &Runner{Binary: bin, Timeout: 10 * time.Second, Args: []string{"battery"}, Dir: base}
	_, err := r.Run(context.Background(), inc())
	wantLeg(t, err, LegRun, "run_failed")
}

// TestRunTimeout: a plane that runs past its deadline fails typed, not silent.
func TestRunTimeout(t *testing.T) {
	base := t.TempDir()
	bin := stubPlane(t, base, genuineJournal, statusGone, 0, 3*time.Second)
	r := &Runner{Binary: bin, Timeout: 300 * time.Millisecond, Args: []string{"battery"}, Dir: base}
	start := time.Now()
	_, err := r.Run(context.Background(), inc())
	if time.Since(start) > 2*time.Second {
		t.Fatalf("timeout took %s; the deadline did not bind", time.Since(start))
	}
	wantLeg(t, err, LegRun, "timeout")
}

// TestNewRunnerRefusals: an enabled adapter that cannot run is refused at
// construction — config-shaped, never silent.
func TestNewRunnerRefusals(t *testing.T) {
	if _, err := NewRunner("", time.Second, []string{"battery"}, t.TempDir()); err == nil {
		t.Error("empty binary must refuse")
	}
	if _, err := NewRunner("mischief", 0, []string{"battery"}, t.TempDir()); err == nil {
		t.Error("zero timeout must refuse")
	}
	if _, err := NewRunner("mischief", -time.Second, []string{"battery"}, t.TempDir()); err == nil {
		t.Error("negative timeout must refuse")
	}
	if _, err := NewRunner("mischief", time.Second, nil, t.TempDir()); err == nil {
		t.Error("empty args must refuse")
	}
	if _, err := NewRunner("mischief", time.Second, []string{"battery"}, ""); err == nil {
		t.Error("empty dir must refuse")
	}
	if _, err := NewRunner("mischief", time.Second, []string{"battery"}, t.TempDir()); err != nil {
		t.Errorf("valid config refused: %v", err)
	}
}

// TestTeardownProbeRuleTable: the may-be-live inversion, pinned cell by cell.
func TestTeardownProbeRuleTable(t *testing.T) {
	for name, tc := range map[string]struct {
		doc   string
		gone  bool
		check func(t *testing.T, gone bool, reason string)
	}{
		"clean": {statusGone, true, nil},
		"live hold": {statusHolds, false, func(t *testing.T, _ bool, reason string) {
			if !strings.Contains(reason, "live hold") {
				t.Errorf("reason %q does not name the live holds", reason)
			}
		}},
		"revert fail": {statusRevertFailed, false, func(t *testing.T, _ bool, reason string) {
			if !strings.Contains(reason, "revert_failed") {
				t.Errorf("reason %q does not name the revert_failed holds", reason)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			gone, reason, err := parseTeardown([]byte(tc.doc))
			if err != nil {
				t.Fatalf("parseTeardown: %v", err)
			}
			if gone != tc.gone {
				t.Fatalf("teardown_gone = %t, want %t", gone, tc.gone)
			}
			if tc.check != nil {
				tc.check(t, gone, reason)
			}
		})
	}
}
