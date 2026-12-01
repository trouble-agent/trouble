// Package mischief is the verify rung's fault-plane adapter (SPEC-05 §3.10a,
// amendment TRBL-151): it invokes the mischief plane binary for one incident,
// probes the teardown state of the run dir, and folds the plane's run journal
// into the typed receipt the ladder demands before a work-verified resolve in
// assisted/full.
//
// The contract with the mischief product is its own published journal shape,
// not an invention of this suite:
//
//   - a run journal is JSONL, one record per line, envelope
//     `{"type":...,"run_id":...,"seq":...,"ts":...,"verdict":...,"fields":{...}}`
//     with the ten record types mischief's internal/journal declares
//     (run_planned, fault_armed, fault_landed, probe_sample, assertion_result,
//     observe_result, fault_reverted, verdict, run_closed, finding);
//   - the verdict value is mischief's closed vocabulary (recovered | degraded |
//     not_recovered | hung | corrupted | no_op | aborted | flaky | void); a
//     value outside it fails the leg closed;
//   - the teardown probe is mischief's own reverter status document
//     (`mischief status --dir <dir> --json`): no live holds and no
//     revert_failed holds means the teardown is gone — mischief's may-be-live
//     rule, inverted.
//
// The adapter never interprets a missing artifact as success: an absent
// journal, an absent status document, an unknown record type and an empty run
// id are all typed leg failures. The LADDER owns the ledger-facing error codes
// (TROUBLE-LADDER-022/-023); the errors this package returns carry a Leg and a
// Reason token the ladder maps, so no ledger code is minted outside its area
// (SPEC-INDEX §5.3).
package mischief

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/trouble-agent/trouble/internal/types"
)

// Leg names which leg of the receipt contract failed. The ladder's refusal
// reason token is derived from it, so an operator reading the ledger sees the
// missing leg by name.
type Leg string

const (
	// LegBinary: the configured plane binary is absent or not executable.
	LegBinary Leg = "plane_binary"
	// LegRun: the plane run itself failed (non-zero exit, timeout, refused).
	LegRun Leg = "plane_run"
	// LegJournal: the run journal is absent or unreadable.
	LegJournal Leg = "journal"
	// LegStatus: the teardown status document is absent or unreadable.
	LegStatus Leg = "teardown_status"
)

// Error is a typed leg failure. The ladder maps it onto TROUBLE-LADDER-022
// (missing/unavailable receipt leg) with the Reason token verbatim.
type Error struct {
	Leg    Leg
	Reason string
	Detail string
	Err    error
}

func (e *Error) Error() string {
	msg := fmt.Sprintf("mischief leg %s: %s", e.Leg, e.Reason)
	if e.Detail != "" {
		msg += ": " + e.Detail
	}
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	return msg
}

func (e *Error) Unwrap() error { return e.Err }

// MischiefLeg and MischiefReason are the structural seam the ladder maps onto
// its own ledger codes (internal/ladder matches this shape; no import in
// either direction beyond types). A plain error keeps them empty.
func (e *Error) MischiefLeg() string    { return string(e.Leg) }
func (e *Error) MischiefReason() string { return e.Reason }

func legErr(leg Leg, reason, format string, args ...any) *Error {
	detail := ""
	if format != "" {
		detail = fmt.Sprintf(format, args...)
	}
	return &Error{Leg: leg, Reason: reason, Detail: detail}
}

// Runner is the exec-based MischiefPort implementation the composition root
// wires into the ladder when verification.mischief is enabled. Every field is
// resolved config; nothing is read from the environment at call time except
// the binary lookup.
type Runner struct {
	// Binary is the plane binary path (verification.mischief.binary).
	Binary string
	// Timeout bounds ONE plane invocation (verification.mischief.timeout).
	Timeout time.Duration
	// Args is the operator-declared invocation tail (verification.mischief.args):
	// the subcommand and flags that land the incident's fault class and grade
	// recovery (mischief's selftest/battery family). The adapter appends
	// `--dir <journal dir>` so the run journal and the status document land in
	// a dir this package owns.
	Args []string
	// Dir is the base dir for per-incident run dirs (the state root's
	// mischief/ dir). Run dirs are 0700; journals and status documents 0600.
	Dir string

	// now and lookPath are test seams; production leaves them nil.
	now      func() time.Time
	lookPath func(string) (string, error)
}

// NewRunner validates the resolved config into a Runner. An enabled adapter
// with no binary or no invocation tail is a construction refusal — the leg can
// never run silently.
func NewRunner(binary string, timeout time.Duration, args []string, dir string) (*Runner, error) {
	if binary == "" {
		return nil, legErr(LegBinary, "binary_not_configured", "verification.mischief.binary is empty")
	}
	if timeout <= 0 {
		return nil, legErr(LegRun, "timeout_not_positive", "verification.mischief.timeout must be positive, got %s", timeout)
	}
	if len(args) == 0 {
		return nil, legErr(LegRun, "args_not_configured", "verification.mischief.args is empty: declare the mischief invocation that lands the incident's fault class")
	}
	if dir == "" {
		return nil, legErr(LegJournal, "dir_not_configured", "the mischief run dir base is empty")
	}
	return &Runner{Binary: binary, Timeout: timeout, Args: append([]string{}, args...), Dir: dir}, nil
}

func (r *Runner) nowFn() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

func (r *Runner) lookPathFn() (string, error) {
	if r.lookPath != nil {
		return r.lookPath(r.Binary)
	}
	return exec.LookPath(r.Binary)
}

// RunDir is the per-incident run dir the adapter owns.
func (r *Runner) RunDir(incID string) string {
	return filepath.Join(r.Dir, incID)
}

// JournalPath is the run journal file inside the incident's run dir.
func (r *Runner) JournalPath(incID string) string {
	return filepath.Join(r.RunDir(incID), "journal.jsonl")
}

// StatusPath is the teardown status document inside the incident's run dir.
func (r *Runner) StatusPath(incID string) string {
	return filepath.Join(r.RunDir(incID), "status.json")
}

// Run performs the full leg: look up the binary, run the configured
// invocation with a context deadline, probe the teardown state, and fold the
// journal into the receipt. A binary that is absent fails LOUDLY with
// LegBinary — the leg is never silently skipped.
func (r *Runner) Run(ctx context.Context, inc types.Incident) (types.MischiefReceipt, error) {
	if _, err := r.lookPathFn(); err != nil {
		return types.MischiefReceipt{}, legErr(LegBinary, "binary_missing", "plane binary %q is not executable on this host: %v", r.Binary, err)
	}
	dir := r.RunDir(inc.ID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return types.MischiefReceipt{}, legErr(LegJournal, "run_dir_failed", "create %s: %v", dir, err)
	}
	runCtx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	// The invocation tail is the operator's declared mischief invocation; the
	// adapter appends the journal location so the run dir is the adapter's own
	// (mischief's journal-touching verbs take --dir).
	argv := append(append([]string{}, r.Args...), "--dir", dir)
	cmd := exec.CommandContext(runCtx, r.Binary, argv...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		if runCtx.Err() == context.DeadlineExceeded {
			return types.MischiefReceipt{}, legErr(LegRun, "timeout", "plane run exceeded %s", r.Timeout)
		}
		if runCtx.Err() == context.Canceled {
			return types.MischiefReceipt{}, legErr(LegRun, "canceled", "plane run canceled")
		}
		return types.MischiefReceipt{}, legErr(LegRun, "run_failed", "plane run exited with %v (output tail: %.256s)", err, strings.TrimSpace(string(out)))
	}
	// Teardown probe: the reverter status document, written by the adapter so
	// the receipt chain is reproducible from the run dir alone.
	status, serr := r.probeTeardown(ctx, inc.ID)
	if serr != nil {
		return types.MischiefReceipt{}, serr
	}
	receipt, perr := r.parseFiles(r.JournalPath(inc.ID), status)
	if perr != nil {
		return types.MischiefReceipt{}, perr
	}
	return receipt, nil
}

// Parse re-derives the receipt from an existing run dir without landing any
// fault: the resume path (a receipt demanded after a daemon restart) and the
// tests' fixture journals both come through here. Both artifacts must exist —
// a missing one is a typed leg failure, never a skipped leg.
func (r *Runner) Parse(_ context.Context, inc types.Incident) (types.MischiefReceipt, error) {
	status, err := os.ReadFile(r.StatusPath(inc.ID))
	if err != nil {
		return types.MischiefReceipt{}, legErr(LegStatus, "status_missing", "read %s: %v", r.StatusPath(inc.ID), err)
	}
	return r.parseFiles(r.JournalPath(inc.ID), status)
}

// probeTeardown runs `status --json` against the run dir (a SECOND invocation
// of the same binary, mischief's own teardown probe) and writes the document
// into the run dir so Parse can re-derive the receipt without re-running it.
func (r *Runner) probeTeardown(ctx context.Context, incID string) ([]byte, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	argv := []string{"status", "--dir", r.RunDir(incID), "--json"}
	cmd := exec.CommandContext(probeCtx, r.Binary, argv...)
	out, err := cmd.Output()
	if err != nil {
		return nil, legErr(LegStatus, "probe_failed", "mischief status probe failed: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		return nil, legErr(LegStatus, "probe_unparsable", "status document is not JSON: %v", err)
	}
	path := r.StatusPath(incID)
	if err := os.WriteFile(path, out, 0o600); err != nil {
		return nil, legErr(LegStatus, "status_write_failed", "write %s: %v", path, err)
	}
	return out, nil
}

// journal record is the mischief envelope (internal/journal/record.go). Only
// the fields the fold needs are typed; fields rides as the string map mischief
// writes (counters are JSON strings there by envelope rule).
type journalRecord struct {
	Type    string            `json:"type"`
	RunID   string            `json:"run_id"`
	Seq     int               `json:"seq"`
	TS      int64             `json:"ts"`
	Verdict string            `json:"verdict"`
	Fields  map[string]string `json:"fields"`
}

// journalFold is the parsed run journal.
type journalFold struct {
	RunID     string
	Landed    int
	Reverted  int
	Verdict   string
	RunClosed bool
}

// mischief's declared record vocabulary (internal/journal/record.go). An
// unknown type fails the read loudly — mischief's own read-side rule, so an
// alien record can never fold into a receipt.
var journalTypes = map[string]bool{
	"run_planned": true, "fault_armed": true, "fault_landed": true,
	"probe_sample": true, "assertion_result": true, "observe_result": true,
	"fault_reverted": true, "verdict": true, "run_closed": true, "finding": true,
}

func foldJournal(path string) (journalFold, error) {
	f, err := os.Open(path) //nolint:gosec // path is built by this package or handed to Parse by the ladder
	if err != nil {
		return journalFold{}, legErr(LegJournal, "journal_missing", "read %s: %v", path, err)
	}
	defer f.Close()
	var fold journalFold
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	line := 0
	for sc.Scan() {
		line++
		raw := strings.TrimSpace(sc.Text())
		if raw == "" {
			continue
		}
		var rec journalRecord
		if err := json.Unmarshal([]byte(raw), &rec); err != nil {
			return journalFold{}, legErr(LegJournal, "record_unparsable", "%s line %d is not a journal record: %v", path, line, err)
		}
		if !journalTypes[rec.Type] {
			return journalFold{}, legErr(LegJournal, "record_unknown_type", "%s line %d carries unknown record type %q", path, line, rec.Type)
		}
		if rec.RunID == "" {
			return journalFold{}, legErr(LegJournal, "run_id_missing", "%s line %d carries no run_id", path, line)
		}
		if fold.RunID == "" {
			fold.RunID = rec.RunID
		} else if fold.RunID != rec.RunID {
			return journalFold{}, legErr(LegJournal, "run_id_mismatch", "%s line %d carries run_id %q, the journal began with %q", path, line, rec.RunID, fold.RunID)
		}
		switch rec.Type {
		case "fault_landed":
			fold.Landed++
		case "fault_reverted":
			fold.Reverted++
		case "verdict", "run_closed":
			if rec.Verdict != "" {
				fold.Verdict = rec.Verdict
			}
			if rec.Type == "run_closed" {
				fold.RunClosed = true
			}
		}
	}
	if err := sc.Err(); err != nil {
		return journalFold{}, legErr(LegJournal, "journal_unreadable", "read %s: %v", path, err)
	}
	return fold, nil
}

// reverterStatus is the teardown probe's document (mischief's reverter.Status
// wire shape: holds are the ACTIVE armed/stuck holds; revert_failed_holds are
// the terminal holds whose latest measured revert FAILED — mischief's
// may-be-live rule).
type reverterStatus struct {
	Holds             []json.RawMessage `json:"holds"`
	RevertFailedHolds []json.RawMessage `json:"revert_failed_holds"`
}

// parseTeardown applies mischief's may-be-live rule, inverted: the teardown is
// gone when no live hold remains and no hold's latest revert failed.
func parseTeardown(doc []byte) (bool, string, error) {
	var st reverterStatus
	if err := json.Unmarshal(doc, &st); err != nil {
		return false, "", legErr(LegStatus, "status_unparsable", "teardown document is not a status object: %v", err)
	}
	if len(st.RevertFailedHolds) > 0 {
		return false, fmt.Sprintf("%d revert_failed hold(s) — a fault may still be live", len(st.RevertFailedHolds)), nil
	}
	if len(st.Holds) > 0 {
		return false, fmt.Sprintf("%d live hold(s) still armed", len(st.Holds)), nil
	}
	return true, "", nil
}

// parseFiles folds the journal and the status document into the receipt. The
// mismatch facts (landed != reverted, verdict fail, teardown residue, run not
// closed, no fault landed at all) are NOT errors here: they are the receipt's
// own fields, and the LADDER turns them into the typed verdict-mismatch
// refusal — the receipt is evidence, not a verdict of this package's own.
func (r *Runner) parseFiles(journalPath string, statusDoc []byte) (types.MischiefReceipt, error) {
	fold, err := foldJournal(journalPath)
	if err != nil {
		return types.MischiefReceipt{}, err
	}
	teardownGone, _, terr := parseTeardown(statusDoc)
	if terr != nil {
		return types.MischiefReceipt{}, terr
	}
	return types.MischiefReceipt{
		RunID:        fold.RunID,
		JournalPath:  journalPath,
		Landed:       fold.Landed,
		Reverted:     fold.Reverted,
		VerdictPass:  types.MischiefVerdictPasses(fold.Verdict),
		TeardownGone: teardownGone,
		Verdict:      fold.Verdict,
		RunClosed:    fold.RunClosed,
	}, nil
}
