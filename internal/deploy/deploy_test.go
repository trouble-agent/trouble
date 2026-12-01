package deploy

// deploy_test.go — the deploy leg's acceptance battery (AC-37, board row
// TRBL-152). The four boundaries it pins:
//
//  1. AC-37/1: a resolved incident whose fix is merged but whose running
//     binary still reports the pre-fix revision files a deploy_pending
//     record and does NOT mark the loop done (LoopDone=false).
//  2. AC-37/2: after the leg runs, the binary reports the fix commit and the
//     same fault class re-fails to reproduce — the post-deploy receipt proves
//     recovery on the new binary.
//  3. AC-37/3: the leg is per-repo config-gated; a repo without a declared
//     deploy path is refused with a TYPED error (*NotConfiguredError, via
//     errors.As), never a silent skip.
//  4. AC-37/4: the ledger records bind merge commit → deploy action →
//     post-deploy receipt (every record carries the merge commit; the
//     deployed record carries the action and the receipt).
//
// The probes here are content probes over fixture "binaries" (a text file
// whose whole content is a 40-hex sha); the REAL debug/buildinfo probe is
// proven end-to-end in TestBuildInfoProbeReadsVcsRevision. The runner is the
// production sysRunner: the fixtures execute real argv — no shell, exactly
// what the leg runs.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/trouble-agent/trouble/internal/types"
)

// oldRev/newRev are the fixture shas.
const (
	oldRev = "1111111111111111111111111111111111111111"
	newRev = "2222222222222222222222222222222222222222"
)

// contentProbe answers the revision a fixture "binary" carries: its whole
// content. A missing file or an empty body is the production unstamped-binary
// shape (TROUBLE-DEPLOY-004): the probe cannot say the binary was built from
// any commit.
type contentProbe struct{}

func (contentProbe) Revision(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", &Error{Code: types.CodeDeploy004, Msg: "cannot read build info of " + path + ": " + err.Error()}
	}
	rev := strings.ToLower(strings.TrimSpace(string(b)))
	if rev == "" {
		return "", &Error{Code: types.CodeDeploy004,
			Msg: "binary " + path + " carries no vcs.revision: it was built unstamped"}
	}
	return rev, nil
}

// spyRecorder captures every draft the leg writes.
type spyRecorder struct {
	drafts []types.RecordDraft
}

func (s *spyRecorder) Append(_ context.Context, d types.RecordDraft) (types.Record, error) {
	s.drafts = append(s.drafts, d)
	return types.Record{RecID: fmt.Sprintf("ev_spy_%03d", len(s.drafts))}, nil
}

var actorInfo = ActorInfo{HostID: "7f3a91c2d4e5b607", Version: "0.1.0", ID: "troubled"}

// newTestLeg builds an enabled leg with one target over the fixture files, a
// spy recorder and the production runner.
func newTestLeg(t *testing.T, bin string, command, receiptCmd []string) (*Leg, *spyRecorder) {
	t.Helper()
	cfg := types.DeployConfig{
		Enabled: true,
		Targets: []types.DeployTarget{{
			Repo:       "/srv/src/payment-api",
			Binary:     bin,
			Command:    command,
			ReceiptCmd: receiptCmd,
		}},
	}
	l, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	spy := &spyRecorder{}
	l.SetDeps(Deps{Recorder: spy, Probe: contentProbe{}, Actors: actorInfo})
	return l, spy
}

// writeRev writes a fixture "binary": one line, the sha.
func writeRev(t *testing.T, path, rev string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(rev+"\n"), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
}

func statuses(spy *spyRecorder) []string {
	out := make([]string, 0, len(spy.drafts))
	for _, d := range spy.drafts {
		s, _ := d.Payload["status"].(string)
		out = append(out, s)
	}
	return out
}

func payloadOf(spy *spyRecorder, i int) map[string]any {
	if i < 0 || i >= len(spy.drafts) {
		return nil
	}
	return spy.drafts[i].Payload
}

// TestDeployPendingWhenBinaryBehindDoesNotMarkLoopDone is AC-37/1: the resolved
// incident's fix is merged (merge commit), the running binary still reports the
// pre-fix revision, so the leg files deploy_pending and LoopDone stays false —
// twice over (the open detect and the failed action), with no deployed record.
func TestDeployPendingWhenBinaryBehindDoesNotMarkLoopDone(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "payment-api")
	writeRev(t, bin, oldRev)
	l, spy := newTestLeg(t, bin,
		[]string{"cp", filepath.Join(dir, "no-such-source"), bin}, // a deploy action that fails
		nil)
	dec, err := l.Deploy(context.Background(), types.DeployRequest{
		Inc: "inc_01J9Z6", Sig: "sentinel:sha256v1:9f2c1d3e4b5a6c7d",
		TaskID: "tsk_01J9Z6", Repo: "/srv/src/payment-api",
		MergeCommit: newRev,
	})
	if err != nil {
		t.Fatalf("a pending state is recorded, not an error: %v", err)
	}
	if dec.Status != types.DeployStatusPending || dec.LoopDone {
		t.Fatalf("decision = %+v, want deploy_pending with loop_done=false", dec)
	}
	if got := statuses(spy); len(got) < 1 || got[0] != types.DeployStatusPending {
		t.Fatalf("first record = %v, want a deploy_pending record", got)
	}
	p0 := payloadOf(spy, 0)
	if p0["merge_commit"] != newRev {
		t.Fatalf("the pending record does not bind the merge commit: %v", p0["merge_commit"])
	}
	if p0["running_revision"] != oldRev {
		t.Fatalf("running_revision = %v, want the pre-fix revision", p0["running_revision"])
	}
	if p0["loop_done"] != false {
		t.Fatalf("the pending record claims loop_done: %v", p0["loop_done"])
	}
	if p0["reason"] != "running_binary_behind_merge" {
		t.Fatalf("reason = %v, want running_binary_behind_merge", p0["reason"])
	}
	if got, want := statuses(spy), []string{types.DeployStatusPending, types.DeployStatusPending}; len(got) != len(want) || got[1] != want[1] {
		t.Fatalf("records = %v, want the failed action recorded as a second deploy_pending", got)
	}
	for _, d := range spy.drafts {
		if d.Kind != types.KDeploy {
			t.Fatalf("the leg wrote a non-deploy record: %v", d.Kind)
		}
	}
}

// TestDeployRunsActionAndProvesRecovery is AC-37/2 + AC-37/4: the deploy action
// runs for real (a shell script copying the fixed fixture "binary" over the
// deployed path and standing down the fault), the post-deploy probe reads the
// merge commit, the receipt re-probe proves the fault class no longer
// reproduces, and the record chain binds merge commit → action → receipt.
func TestDeployRunsActionAndProvesRecovery(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "payment-api")
	marker := filepath.Join(dir, "fault-gone.check")
	writeRev(t, bin, oldRev)
	// The fixture "fixed" build and a real deploy script: no shell in argv.
	newBin := filepath.Join(dir, "payment-api@fixed")
	writeRev(t, newBin, newRev)
	script := filepath.Join(dir, "deploy.sh")
	body := "#!/bin/sh\ncp -f " + newBin + " " + bin + "\ntouch " + marker + "\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write deploy script: %v", err)
	}
	l, spy := newTestLeg(t, bin, []string{script}, []string{"test", "-f", marker})

	dec, err := l.Deploy(context.Background(), types.DeployRequest{
		Inc: "inc_01J9Z6", Sig: "sentinel:sha256v1:9f2c1d3e4b5a6c7d",
		TaskID: "tsk_01J9Z6", SpawnID: "sp_01J9Z6", Repo: "/srv/src/payment-api",
		MergeCommit: newRev,
	})
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	if dec.Status != types.DeployStatusDone || !dec.LoopDone {
		t.Fatalf("decision = %+v, want deployed with loop_done=true", dec)
	}
	if dec.Receipt == nil || !dec.Receipt.Recovered || dec.Receipt.Revision != newRev {
		t.Fatalf("receipt = %+v, want revision=%s recovered=true", dec.Receipt, newRev)
	}
	got := statuses(spy)
	if len(got) != 2 || got[0] != types.DeployStatusPending || got[1] != types.DeployStatusDone {
		t.Fatalf("record chain = %v, want deploy_pending → deployed", got)
	}
	pending := payloadOf(spy, 0)
	if pending["reason"] != "running_binary_behind_merge" || pending["merge_commit"] != newRev {
		t.Fatalf("pending record = %v", pending)
	}
	done := payloadOf(spy, 1)
	// AC-37/4: the binding keys, all on the deployed record.
	if done["merge_commit"] != newRev {
		t.Fatalf("deployed record does not bind the merge commit: %v", done["merge_commit"])
	}
	if done["recovered"] != true || done["receipt_revision_match"] != true {
		t.Fatalf("deployed record does not carry the proven receipt: %v", done)
	}
	if done["receipt_revision"] != newRev {
		t.Fatalf("receipt_revision = %v, want the post-deploy revision", done["receipt_revision"])
	}
	cmdAny, has := done["command"]
	if !has {
		t.Fatalf("the deployed record does not carry the deploy action")
	}
	cmd, ok := cmdAny.([]string)
	if !ok || len(cmd) == 0 || cmd[0] != script {
		t.Fatalf("deploy action = %v, want the declared argv", cmdAny)
	}
	if rcAny, ok := done["action_rc"]; !ok || rcAny != 0 {
		t.Fatalf("action_rc = %v, want 0", done["action_rc"])
	}
	// The receipts facts the operator cross-checks.
	if done["receipt_exit"] != 0 {
		t.Fatalf("receipt_exit = %v, want 0", done["receipt_exit"])
	}
}

// TestDeployStaysPendingWhenFaultStillReproduces pins TROUBLE-DEPLOY-006's
// fault half: the binary may report the merge commit, but a receipt re-probe
// that STILL reproduces the fault class never records deployed.
func TestDeployStaysPendingWhenFaultStillReproduces(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "payment-api")
	// The deploy action is "already fine": the fixture binary carries the new
	// revision, but the fault class still reproduces (marker absent).
	writeRev(t, bin, newRev)
	absent := filepath.Join(dir, "fault-present.marker")
	l, spy := newTestLeg(t, bin, []string{"/bin/true"}, []string{"test", "-f", absent})
	dec, err := l.Deploy(context.Background(), types.DeployRequest{
		Inc: "inc_01J9Z6", Sig: "sig", Repo: "/srv/src/payment-api",
		MergeCommit: newRev,
	})
	if err != nil {
		t.Fatalf("a pending state is recorded, not an error: %v", err)
	}
	if dec.Status != types.DeployStatusPending || dec.LoopDone {
		t.Fatalf("decision = %+v, want pending with loop_done=false", dec)
	}
	if dec.ErrorCode != "TROUBLE-DEPLOY-006" {
		t.Fatalf("error_code = %q, want TROUBLE-DEPLOY-006", dec.ErrorCode)
	}
	got := statuses(spy)
	if len(got) != 1 || got[0] != types.DeployStatusPending {
		t.Fatalf("records = %v, want exactly one deploy_pending", got)
	}
	if payloadOf(spy, 0)["reason"] != "fault_still_reproduces" {
		t.Fatalf("reason = %v", payloadOf(spy, 0)["reason"])
	}
	_ = absent
}

// TestDeployStaysPendingWithoutReceiptCmd pins the honest half of the receipt:
// without a configured fault-class re-probe the leg can claim the revision but
// never recovery, so the loop stays open.
func TestDeployStaysPendingWithoutReceiptCmd(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "payment-api")
	writeRev(t, bin, newRev)
	l, spy := newTestLeg(t, bin, []string{"/bin/true"}, nil)
	dec, err := l.Deploy(context.Background(), types.DeployRequest{
		Inc: "inc_01J9Z6", Sig: "sig", Repo: "/srv/src/payment-api",
		MergeCommit: newRev,
	})
	if err != nil {
		t.Fatalf("a pending state is recorded, not an error: %v", err)
	}
	if dec.Status != types.DeployStatusPending || dec.LoopDone {
		t.Fatalf("decision = %+v, want pending", dec)
	}
	if payloadOf(spy, 0)["reason"] != "receipt_cmd_not_configured" {
		t.Fatalf("reason = %v", payloadOf(spy, 0)["reason"])
	}
}

// TestDeployRefusesRepoWithoutADeclaredTarget is AC-37/3: the per-repo gate
// refuses with the TYPED error, records deploy_refused, runs nothing, and
// never claims the loop done.
func TestDeployRefusesRepoWithoutADeclaredTarget(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "payment-api")
	writeRev(t, bin, oldRev)
	l, spy := newTestLeg(t, bin, []string{"cp", bin, bin}, nil)
	dec, err := l.Deploy(context.Background(), types.DeployRequest{
		Inc: "inc_01J9Z6", Sig: "sig", Repo: "/srv/src/no-such-repo",
		MergeCommit: newRev,
	})
	var nce *NotConfiguredError
	if !errors.As(err, &nce) {
		t.Fatalf("err = %v, want a *NotConfiguredError (the typed per-repo refusal)", err)
	}
	if nce.Repo != "/srv/src/no-such-repo" {
		t.Fatalf("refusal Repo = %q", nce.Repo)
	}
	if nce.ErrorCode() != types.CodeDeploy003 {
		t.Fatalf("ErrorCode = %v, want TROUBLE-DEPLOY-003", nce.ErrorCode())
	}
	if dec.Status != types.DeployStatusRefused || dec.LoopDone {
		t.Fatalf("decision = %+v, want deploy_refused with loop_done=false", dec)
	}
	got := statuses(spy)
	if len(got) != 1 || got[0] != types.DeployStatusRefused {
		t.Fatalf("records = %v, want exactly one deploy_refused (never a silent skip)", got)
	}
	if payloadOf(spy, 0)["error_code"] != "TROUBLE-DEPLOY-003" {
		t.Fatalf("the refusal record does not carry the code: %v", payloadOf(spy, 0)["error_code"])
	}
}

// TestDeployRefusesWhenDisabled pins the host master gate (TROUBLE-DEPLOY-001).
func TestDeployRefusesWhenDisabled(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "payment-api")
	writeRev(t, bin, oldRev)
	cfg := types.DeployConfig{
		Enabled: false,
		Targets: []types.DeployTarget{{Repo: "/srv/src/payment-api", Binary: bin, Command: []string{"/bin/true"}}},
	}
	l, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	spy := &spyRecorder{}
	l.SetDeps(Deps{Recorder: spy, Probe: contentProbe{}, Actors: actorInfo})
	dec, derr := l.Deploy(context.Background(), types.DeployRequest{
		Inc: "inc_01J9Z6", Sig: "sig", Repo: "/srv/src/payment-api", MergeCommit: newRev,
	})
	var de *Error
	if !errors.As(derr, &de) || de.Code != types.CodeDeploy001 {
		t.Fatalf("err = %v, want the typed TROUBLE-DEPLOY-001 refusal", derr)
	}
	if dec.Status != types.DeployStatusRefused || dec.LoopDone {
		t.Fatalf("decision = %+v, want refused with loop_done=false", dec)
	}
	if got := statuses(spy); len(got) != 1 || got[0] != types.DeployStatusRefused {
		t.Fatalf("records = %v, want one deploy_refused", got)
	}
}

// TestDeployRefusesRequestWithoutMergeCommit pins the request shape gate: a
// chain that cannot bind is refused, never deployed.
func TestDeployRefusesRequestWithoutMergeCommit(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "payment-api")
	writeRev(t, bin, oldRev)
	l, spy := newTestLeg(t, bin, []string{"/bin/true"}, nil)
	dec, derr := l.Deploy(context.Background(), types.DeployRequest{
		Inc: "inc_01J9Z6", Sig: "sig", Repo: "/srv/src/payment-api",
	})
	var de *Error
	if !errors.As(derr, &de) || de.Code != types.CodeDeploy002 {
		t.Fatalf("err = %v, want the typed TROUBLE-DEPLOY-002 refusal", derr)
	}
	if dec.Status != types.DeployStatusRefused || dec.LoopDone {
		t.Fatalf("decision = %+v, want refused with loop_done=false", dec)
	}
	if got := statuses(spy); len(got) != 1 || got[0] != types.DeployStatusRefused {
		t.Fatalf("records = %v, want one deploy_refused", got)
	}
}

// TestDeploySkipsActionWhenBinaryAlreadyCurrent pins the already-current
// short-circuit: no action, the receipt still runs, the deployed record
// carries no action keys.
func TestDeploySkipsActionWhenBinaryAlreadyCurrent(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "payment-api")
	marker := filepath.Join(dir, "fault-gone.check")
	writeRev(t, bin, newRev)
	if err := os.WriteFile(marker, []byte("ok"), 0o644); err != nil {
		t.Fatalf("marker: %v", err)
	}
	l, spy := newTestLeg(t, bin, []string{"cp", dir, bin}, []string{"test", "-f", marker})
	dec, err := l.Deploy(context.Background(), types.DeployRequest{
		Inc: "inc_01J9Z6", Sig: "sig", Repo: "/srv/src/payment-api",
		MergeCommit: newRev,
	})
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	if dec.Status != types.DeployStatusDone || !dec.LoopDone {
		t.Fatalf("decision = %+v, want deployed with loop_done=true", dec)
	}
	got := statuses(spy)
	if len(got) != 1 || got[0] != types.DeployStatusDone {
		t.Fatalf("records = %v, want exactly one deployed record and no action", got)
	}
	if _, has := payloadOf(spy, 0)["command"]; has {
		t.Fatalf("the already-current deployed record claims an action it never ran")
	}
}

// TestDeployRefusesUnstampedBinary pins TROUBLE-DEPLOY-004's honest half: a
// binary the probe cannot attribute to a commit opens a pending record with
// the typed probe error, never a deploy.
func TestDeployRefusesUnstampedBinary(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "payment-api")
	writeRev(t, bin, "") // unstamped
	l, spy := newTestLeg(t, bin, []string{"/bin/true"}, nil)
	dec, err := l.Deploy(context.Background(), types.DeployRequest{
		Inc: "inc_01J9Z6", Sig: "sig", Repo: "/srv/src/payment-api",
		MergeCommit: newRev,
	})
	if err != nil {
		t.Fatalf("a probe failure is a pending state, not an error: %v", err)
	}
	if dec.Status != types.DeployStatusPending || dec.LoopDone {
		t.Fatalf("decision = %+v, want pending with loop_done=false", dec)
	}
	if dec.ErrorCode != "TROUBLE-DEPLOY-004" {
		t.Fatalf("error_code = %q, want TROUBLE-DEPLOY-004", dec.ErrorCode)
	}
	if payloadOf(spy, 0)["reason"] != "probe_failed" {
		t.Fatalf("reason = %v", payloadOf(spy, 0)["reason"])
	}
}

// TestNilLegRefusesWithoutPanic pins the composition root's nil posture: no
// [deploy] table means nil, and a nil leg refuses honestly instead of
// panicking or skipping silently.
func TestNilLegRefusesWithoutPanic(t *testing.T) {
	var l *Leg
	dec, err := l.Deploy(context.Background(), types.DeployRequest{Repo: "/srv/src/payment-api"})
	var de *Error
	if !errors.As(err, &de) || de.Code != types.CodeDeploy001 {
		t.Fatalf("err = %v, want the typed TROUBLE-DEPLOY-001 refusal", err)
	}
	if dec.Status != types.DeployStatusRefused || dec.LoopDone {
		t.Fatalf("decision = %+v, want refused with loop_done=false", dec)
	}
}

// TestBuildInfoProbeReadsVcsRevision is the receipt probe's REAL end-to-end
// proof: a git checkout, a real `go build` stamped by the toolchain, and the
// production probe reading back exactly the commit that was built. Skipped
// under -short or wherever go/git are unavailable (the fixture needs both).
func TestBuildInfoProbeReadsVcsRevision(t *testing.T) {
	if testing.Short() {
		t.Skip("short: the real-build receipt probe needs a toolchain and a git checkout")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go unavailable")
	}
	dir := t.TempDir()
	// A one-commit git repo with a tiny main.
	if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	// Keep the suite's environment out of the fixture repo's way.
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.invalid", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.invalid"}
	run := func(args ...string) string {
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Dir = dir
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v: %s", args, err, out)
		}
		return string(out)
	}
	run("git", "checkout", "-q", "-b", "main")
	main := filepath.Join(dir, "main.go")
	src := "package main\n" +
		"func main() { println(\"fixture\") }\n"
	if err := os.WriteFile(main, []byte(src), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	run("git", "add", "main.go")
	run("git", "commit", "-q", "-m", "fixture")
	run("go", "mod", "init", "example.invalid/fixture")
	sha := strings.TrimSpace(run("git", "rev-parse", "HEAD"))
	binPath := filepath.Join(dir, "fixture-bin")
	run("go", "build", "-o", binPath, ".")

	rev, err := buildInfoProbe{}.Revision(binPath)
	if err != nil {
		t.Fatalf("Revision: %v", err)
	}
	if !commitMatches(rev, sha) {
		t.Fatalf("probe reported %q, want the built commit %q", rev, sha)
	}

	// The unstamped build is the fixture's negative half.
	unstamped := filepath.Join(dir, "fixture-unstamped")
	run("go", "build", "-buildvcs=false", "-o", unstamped, ".")
	_, perr := buildInfoProbe{}.Revision(unstamped)
	var de *Error
	if !errors.As(perr, &de) || de.Code != types.CodeDeploy004 {
		t.Fatalf("err = %v, want the typed TROUBLE-DEPLOY-004 probe refusal", perr)
	}
}
