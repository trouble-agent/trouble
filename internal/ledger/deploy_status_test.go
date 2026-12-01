package ledger

// deploy_status_test.go — the deploy leg's ledger-derived counters
// (SPEC-01 §3.10e, TRBL-152). The derivation properties are §3.10a's: read-only
// (the ReadStatus walk, no writer seat), durable (a fold over the day files),
// and attributed — only a record of the deploy kind whose payload carries one
// of the three pinned statuses counts.

import (
	"context"
	"testing"

	"github.com/trouble-agent/trouble/internal/types"
)

// TestReadStatusDerivesDeployCounters pins the §3.10e derivation: deploy
// records count by payload status; records of other kinds that merely mention
// the status strings count nothing; a deploy record that lost its status
// counts nothing.
func TestReadStatusDerivesDeployCounters(t *testing.T) {
	clk := newFakeClock(testNow())
	o := baseTestOptions(t, clk)
	l, err := Open(context.Background(), o)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	root := o.Root
	// The boot itself writes records; the walk is asserted on the delta.
	before, err := ReadStatus(root)
	if err != nil {
		t.Fatalf("baseline ReadStatus: %v", err)
	}

	appendDeploy := func(status any) {
		t.Helper()
		payload := map[string]any{"inc": "inc_01J9Z6", "merge_commit": "2"}
		if status != nil {
			payload["status"] = status
		}
		if _, aerr := l.Append(context.Background(), types.RecordDraft{
			Kind:    types.KDeploy,
			Sig:     "psi:sha256v1:deploy00000000000001",
			Inc:     "inc_01J9Z6",
			Origin:  types.Origin{HostID: "7f3a91c2d4e5b607", Source: "deploy:sig"},
			Actor:   testActor(),
			Payload: payload,
		}); aerr != nil {
			t.Fatalf("Append: %v", aerr)
		}
	}

	// Two pending (the open gate + one failed action), one deployed with its
	// receipt, one refused gate.
	appendDeploy(types.DeployStatusPending) // running behind
	appendDeploy(types.DeployStatusPending) // action failed
	appendDeploy(types.DeployStatusDone)
	appendDeploy(types.DeployStatusRefused)
	// A status this build does not pin counts nothing — attributed, not inferred.
	appendDeploy("deploy_deploying")
	// A deploy record that lost its status counts nothing.
	appendDeploy(nil)
	// A record of another kind that mentions the statuses counts nothing.
	if _, aerr := l.Append(context.Background(), types.RecordDraft{
		Kind:   types.KFlow,
		Origin: types.Origin{HostID: "7f3a91c2d4e5b607", Source: "flow:sig"},
		Actor:  testActor(),
		Payload: map[string]any{
			"stage": "promote", "status": types.DeployStatusDone,
		},
	}); aerr != nil {
		t.Fatalf("Append(flow): %v", aerr)
	}

	st, err := ReadStatus(root)
	if err != nil {
		t.Fatalf("ReadStatus: %v", err)
	}
	if st.DeployPending != 2 {
		t.Errorf("status.deploy_pending = %d, want 2", st.DeployPending)
	}
	if st.Deployed != 1 {
		t.Errorf("status.deployed = %d, want 1", st.Deployed)
	}
	if st.DeployRefused != 1 {
		t.Errorf("status.deploy_refused = %d, want 1", st.DeployRefused)
	}
	if got := st.Records - before.Records; got != 7 {
		t.Errorf("records = %d new, want 7 (the walk is unchanged apart from the fold)", got)
	}
}

// TestDeployRecordsAreAuditSpine pins the spine rule (SPEC-01 §3.1, §3.7
// rule 2): a deploy record's payload is never a compaction expiry candidate —
// the receipt chain is the audit trail the loop's completion claims against.
func TestDeployRecordsAreAuditSpine(t *testing.T) {
	if !types.KDeploy.SpineKind() {
		t.Fatalf("the deploy kind must be an audit-spine kind")
	}
	// The retention side publishes the same set.
	want := map[string]bool{}
	for _, k := range spineKindNames() {
		want[k] = true
	}
	if !want[string(types.KDeploy)] {
		t.Fatalf("spineKindNames lost the deploy kind: %v", spineKindNames())
	}
}
