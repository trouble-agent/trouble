package app

// guard_posture_test.go — TRBL-155: the DISARMED guard posture must be
// observable by an operator, end to end, without reading the config file.
// The shipped default keeps the guard off (`guard.enabled = false`), which is
// a deliberate posture — but a posture nobody can see is a guard that ships
// disarmed and looks armed. Three surfaces prove the stance:
//
//  1. /health.json: the guard stanza reports armed=false with the shipped-
//     default reason and the key that arms it, on the one payload every
//     external probe already reads (the §3.3a row pattern, TRBL-155).
//  2. the boot log: one WARN naming the config key and the env var that arm
//     the guard — the line an operator tailing a boot sees.
//  3. the flip: `guard.enabled = true` through the ordinary flag surface
//     turns the stanza to armed=true (reason empty) on a real, READY boot —
//     the keyless armed boot, the supported state SPEC-04 §3.10b documents.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/trouble-agent/trouble/internal/dashboard"
	"github.com/trouble-agent/trouble/internal/types"
)

// bootWithLog is bootOnceWithIntervals with the boot's log captured: the same
// fixed config shape, the same READY fence, but a slog buffer where the
// harness passes Log: nil. The posture WARN is a boot-surface behaviour, so
// the test that asserts it must run the REAL boot (the envhint lesson: a unit
// call cannot prove the boot path calls it).
func bootWithLog(t *testing.T, so SubsystemOptions) (*harness, string) {
	t.Helper()
	root := stateBase(t)
	dashPort, ingestPort := freePortPair(t)
	if bootPortPicker != nil {
		dashPort, ingestPort = bootPortPicker(t)
	}
	cfgPath := filepath.Join(root, "config.toml")
	envFile := filepath.Join(root, "trouble.env")

	tokenPath := filepath.Join(root, "dashboard-tokens.json")
	store, err := dashboard.LoadTokenStore(tokenPath, nil, nil)
	if err != nil {
		t.Fatalf("LoadTokenStore: %v", err)
	}
	_, plaintext, err := store.Mint("dash-read@e2e", []types.Scope{types.ScopeRead}, time.Now())
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if err := store.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	cfgBody := fmt.Sprintf(`state_root = %q
health_url = "http://127.0.0.1:%d/health.json"

[secrets]
environment_file = %q

[lifecycle]
heartbeat_path = %q
heartbeat_interval = "1s"
heartbeat_stale_after = "5s"
idle_heartbeat_interval = "1s"
drain_timeout = "5s"

[stall]
max_seq_age = "300s"

[checker]
interval = "1s"
confirm_runs = 2
alarm_file = %q
state_file = %q

[ingest]
bind = "127.0.0.1:%d"

[dashboard]
bind = "127.0.0.1:%d"
token_file = %q
`, root, dashPort, envFile, filepath.Join(root, "heartbeat.json"),
		filepath.Join(root, "checker.alarm"), filepath.Join(root, "checker.state.json"),
		ingestPort, dashPort, tokenPath)

	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if err := os.WriteFile(envFile, []byte("TROUBLE_DASHBOARD_TOKEN="+plaintext+"\n"), 0o600); err != nil {
		t.Fatalf("write env file: %v", err)
	}

	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	ctx, cancel := context.WithCancel(context.Background())
	h := &harness{
		cancel: cancel,
		done:   make(chan error, 1),
		base:   fmt.Sprintf("http://127.0.0.1:%d", dashPort),
		token:  plaintext,
	}
	ready := make(chan struct{})
	go func() {
		_, err := RunDaemon(ctx, BootOptions{
			Args: append([]string{"--config", cfgPath}, bootExtraArgs...),
			Env:  []string{},
			Log:  log,
			OnReady: func(d *Daemon) {
				h.d = d
				close(ready)
			},
			Subsystems: so,
		})
		h.done <- err
	}()
	if reached, err := awaitBootReady(t, "daemon", bootReadyBase, ready, h.done); !reached {
		cancel()
		t.Fatalf("boot did not reach READY: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		awaitDrainBudget(t, "daemon", bootDrainBase, h.done)
	})
	return h, buf.String()
}

// TestDisarmedGuardPostureIsOperatorVisible is TRBL-155's acceptance arm over
// a real boot with the shipped default (no [guard] table, no flags): the
// operator who can only curl /health.json and tail the log must be able to
// tell the guard is OFF, why, and what would arm it.
func TestDisarmedGuardPostureIsOperatorVisible(t *testing.T) {
	h, bootLog := bootWithLog(t, SubsystemOptions{})

	code, body := h.anon("/health.json", "application/json")
	if code != http.StatusOK {
		t.Fatalf("GET /health.json = %d %s", code, body)
	}
	// The stanza must be PRESENT on the wire in the disarmed posture: a
	// zero-value omission would be the silent green light TRBL-155 closes.
	if !strings.Contains(body, `"guard"`) {
		t.Fatalf("health body carries no guard stanza while the guard is disarmed: %s", body)
	}
	var health types.HealthResponse
	if err := json.Unmarshal([]byte(body), &health); err != nil {
		t.Fatalf("health is not a HealthResponse: %v (%s)", err, body)
	}
	if health.Guard == nil {
		t.Fatalf("health.guard is absent on a disarmed boot: %s", body)
	}
	if health.Guard.Armed {
		t.Errorf("health.guard.armed = true on the shipped default (no [guard] table, no flag): %+v", health.Guard)
	}
	if health.Guard.ConfigKey != "guard.enabled" {
		t.Errorf("health.guard.config_key = %q, want guard.enabled — the key that arms it", health.Guard.ConfigKey)
	}
	if health.Guard.EnvVar != "TROUBLE_GUARD_ENABLED" {
		t.Errorf("health.guard.env_var = %q, want TROUBLE_GUARD_ENABLED", health.Guard.EnvVar)
	}
	if health.Guard.Reason == "" {
		t.Errorf("health.guard carries no reason: the disarmed row must say what OFF means (%+v)", health.Guard)
	}
	for _, want := range []string{"guard.enabled = false", "no event is classified"} {
		if !strings.Contains(health.Guard.Reason, want) {
			t.Errorf("health.guard.reason %q does not contain %q", health.Guard.Reason, want)
		}
	}

	// The boot log half: one WARN the tail sees, naming both spellings of the
	// switch and what OFF means.
	if !strings.Contains(bootLog, `level=WARN`) || !strings.Contains(bootLog, `msg="injection screening OFF"`) {
		t.Fatalf("the boot log carries no disarmed-guard WARN:\n%s", bootLog)
	}
	for _, want := range []string{"config_key=guard.enabled", "env_var=TROUBLE_GUARD_ENABLED"} {
		if !strings.Contains(bootLog, want) {
			t.Errorf("the disarmed-guard WARN does not name %s:\n%s", want, bootLog)
		}
	}
	// No key material on the log line, ever.
	if strings.Contains(bootLog, "api_key=") || strings.Contains(bootLog, "key_value=") {
		t.Errorf("the boot log carries key material it must never carry:\n%s", bootLog)
	}
}

// TestGuardHealthFieldFlipsWhenArmed is the flip arm: arming through the
// ordinary flag surface (flag > file, exactly an operator's one line, with an
// env variable no host sets — the supported armed-and-keyless state) turns
// the stanza to armed=true with the reason gone.
func TestGuardHealthFieldFlipsWhenArmed(t *testing.T) {
	bootExtraArgs = []string{
		"--guard-enabled", "true",
		"--guard-api_key_env", "TROUBLE_GUARD_TEST_KEY_THAT_NO_HOST_SETS",
	}
	h := bootDaemonWith(t, SubsystemOptions{})
	// Reaching here: the armed keyless boot is READY (SPEC-04 §3.10b).

	code, body := h.anon("/health.json", "application/json")
	if code != http.StatusOK {
		t.Fatalf("GET /health.json = %d %s", code, body)
	}
	var health types.HealthResponse
	if err := json.Unmarshal([]byte(body), &health); err != nil {
		t.Fatalf("health is not a HealthResponse: %v (%s)", err, body)
	}
	if health.Guard == nil {
		t.Fatalf("health.guard is absent on an armed boot: %s", body)
	}
	if !health.Guard.Armed {
		t.Fatalf("health.guard.armed = false with guard.enabled=true resolved: %+v (%s)", health.Guard, body)
	}
	if health.Guard.Reason != "" {
		t.Errorf("an armed row carries the disarmed reason: %+v", health.Guard)
	}
	if health.Guard.ConfigKey != "guard.enabled" || health.Guard.EnvVar != "TROUBLE_GUARD_ENABLED" {
		t.Errorf("the armed row keeps naming the switch: %+v", health.Guard)
	}
}

// TestGuardPostureUnitSeams pins the two seam functions the boot and the
// health assembly share, so a drift in one stance's wording cannot pass the
// boot test while breaking the other surface.
func TestGuardPostureUnitSeams(t *testing.T) {
	// A bare daemon (no screener resolved): disarmed, self-describing.
	g := guardHealthFor(&Daemon{})
	if g == nil || g.Armed || g.ConfigKey != guardConfigKey || g.EnvVar != guardEnvVar || g.Reason == "" {
		t.Fatalf("guardHealthFor(bare daemon) = %+v, want disarmed + config_key + env_var + reason", g)
	}
	// An explicitly supplied screener (an embedder's statement): armed, no
	// disarmed reason.
	armed := &Daemon{}
	armed.guardScreen = gateArmScreener()
	g = guardHealthFor(armed)
	if g == nil || !g.Armed || g.Reason != "" {
		t.Fatalf("guardHealthFor(armed daemon) = %+v, want armed with no reason", g)
	}
	// No daemon, no stanza (the field is absent from the JSON, like Hub).
	if guardHealthFor(nil) != nil {
		t.Fatalf("guardHealthFor(nil) = %+v, want nil", guardHealthFor(nil))
	}

	// The boot log line: WARN when disarmed, INFO when armed, both naming
	// the key and the env var, neither carrying a key value.
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	announceGuardPosture(&Daemon{log: log}, nil)
	disarmed := buf.String()
	if !strings.Contains(disarmed, `level=WARN`) || !strings.Contains(disarmed, "injection screening OFF") ||
		!strings.Contains(disarmed, "config_key=guard.enabled") || !strings.Contains(disarmed, "env_var=TROUBLE_GUARD_ENABLED") {
		t.Fatalf("disarmed announce = %q, want a WARN naming the switch", disarmed)
	}
	buf.Reset()
	announceGuardPosture(&Daemon{log: log}, gateArmScreener())
	armedLog := buf.String()
	if !strings.Contains(armedLog, `level=INFO`) || !strings.Contains(armedLog, "injection screening armed") ||
		!strings.Contains(armedLog, "config_key=guard.enabled") {
		t.Fatalf("armed announce = %q, want an INFO naming the switch", armedLog)
	}
	// Neither line ever logs a key VALUE: only the variable's NAME.
	for _, line := range []string{disarmed, armedLog} {
		if strings.Contains(line, "OPENROUTER_API_KEY=") && !strings.Contains(line, "key_env=OPENROUTER_API_KEY") {
			t.Errorf("the announce logged more than the variable's name: %s", line)
		}
	}
}

// guardPostureJSONShape pins the wire shape: the stanza serializes with its
// three keys and drops `reason` when armed (omitempty), so a consumer keying
// on armed/config_key/env_var never meets a renamed field.
func TestGuardPostureJSONShape(t *testing.T) {
	disarmed, _ := json.Marshal(guardHealthFor(&Daemon{}))
	if got := string(disarmed); !strings.Contains(got, `"armed":false`) ||
		!strings.Contains(got, `"config_key":"guard.enabled"`) ||
		!strings.Contains(got, `"env_var":"TROUBLE_GUARD_ENABLED"`) {
		t.Fatalf("disarmed stanza on the wire = %s", got)
	}
	armed := &Daemon{}
	armed.guardScreen = gateArmScreener()
	armedJSON, _ := json.Marshal(guardHealthFor(armed))
	if strings.Contains(string(armedJSON), `"reason"`) {
		t.Fatalf("armed stanza carries a reason on the wire: %s", armedJSON)
	}
}
