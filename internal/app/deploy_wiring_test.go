package app

// deploy_wiring_test.go — the deploy leg at the composition root
// (SPEC-08 §3.12a, TRBL-152): the declared `[deploy]` table reaches the leg,
// an undeclared table leaves it nil, a malformed declaration refuses the
// build, and the leg is NOT a member of the SPEC-12 §3.3a health set (its
// AC-34 five-row combination sweep is five, not six, with the table declared).

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/trouble-agent/trouble/internal/lifecycle"
	"github.com/trouble-agent/trouble/internal/types"
)

func deployTableFixture(t *testing.T) string {
	t.Helper()
	return `[deploy]
enabled = true

[[deploy.targets]]
repo = "/srv/src/payment-api"
binary = "/usr/local/bin/payment-api"
command = ["/bin/true"]
receipt_cmd = ["test", "-f", "/srv/src/payment-api/.fault-gone"]
`
}

// TestBuildDeployLegFromDeclaredTable is the unit level: a declared table
// builds a resolved leg; no table, no leg.
func TestBuildDeployLegFromDeclaredTable(t *testing.T) {
	d := &Daemon{}
	leg, err := buildDeployLeg(d, "host01", types.Actor{})
	if err != nil {
		t.Fatalf("buildDeployLeg(no table): %v", err)
	}
	if leg != nil {
		t.Fatalf("no declared table must leave the leg nil, got %+v", leg)
	}
	d.Cfg.DeployTable = lifecycle.SubsystemTable{
		Text: deployTableFixture(t),
		Keys: []string{"enabled", "targets"},
	}
	leg, err = buildDeployLeg(d, "host01", types.Actor{})
	if err != nil {
		t.Fatalf("buildDeployLeg(declared): %v", err)
	}
	if leg == nil {
		t.Fatalf("a declared table must build the leg")
	}
	cfg := leg.Config()
	if !cfg.Enabled || len(cfg.Targets) != 1 {
		t.Fatalf("resolved config = %+v, want enabled with one target", cfg)
	}
	got := cfg.Targets[0]
	if got.Repo != "/srv/src/payment-api" || got.Binary != "/usr/local/bin/payment-api" {
		t.Fatalf("resolved target = %+v", got)
	}
}

// TestBuildDeployLegRefusesMalformedTable pins the declared-but-unbuildable
// refusal: the error carries the deploy leg's own code and names the key, so
// no boot can run with a silently switched-off gate.
func TestBuildDeployLegRefusesMalformedTable(t *testing.T) {
	d := &Daemon{}
	d.Cfg.DeployTable = lifecycle.SubsystemTable{
		Text: "[deploy]\nenabled = true\nunknown_key = true\n",
		Keys: []string{"enabled", "unknown_key"},
	}
	_, err := buildDeployLeg(d, "host01", types.Actor{})
	if err == nil {
		t.Fatalf("a malformed [deploy] table must refuse the build")
	}
	if !strings.Contains(err.Error(), "TROUBLE-DEPLOY-002") || !strings.Contains(err.Error(), "unknown_key") {
		t.Fatalf("the refusal must carry the code and name the key, got: %v", err)
	}
}

// TestDeployLegIsNotAHealthSubsystem boots a real daemon with a valid
// `[deploy]` table and pins both composition rules at once: the leg is
// constructed, and the §3.3a health block stays the five late-landing
// subsystems.
func TestDeployLegIsNotAHealthSubsystem(t *testing.T) {
	h := bootWithExtraTables(t, deployTableFixture(t))
	t.Cleanup(h.cancel)

	if h.d.Subsystems.Deploy == nil {
		t.Fatalf("the declared [deploy] table did not build the leg: %+v", h.d.Subsystems)
	}
	if got := h.d.Subsystems.Deploy.Config(); !got.Enabled || len(got.Targets) != 1 {
		t.Fatalf("the built leg holds %+v, want the enabled declared target", got)
	}
	rows := h.d.Subsystems.Report()
	if len(rows) != 5 {
		t.Fatalf("the health set has %d rows, want the five late-landing subsystems (AC-34 is unchanged): %+v", len(rows), rows)
	}
	for _, r := range rows {
		if r.Name == "deploy" {
			t.Fatalf("deploy must not join the health set: %+v", rows)
		}
	}
	code, body := h.anon("/health.json", "application/json")
	if code != http.StatusOK {
		t.Fatalf("GET /health.json = %d %s", code, body)
	}
	var health types.HealthResponse
	if err := json.Unmarshal([]byte(body), &health); err != nil {
		t.Fatalf("health is not a HealthResponse: %v (%s)", err, body)
	}
}
