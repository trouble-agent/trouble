package app

// guard_wiring.go — TRBL-154: mounting the prompt-injection guard on the
// loop's actuator surfaces (SPEC-04 §3.10b).
//
// ONE guard is built at boot and handed to every surface, so all three ledger
// records trace to the same classifier and the same policy refs. The posture
// is recorded on the daemon's own ledger (`stage=guard_config`) with the key
// PRESENCE named and the key VALUE never carried: an operator reading a fresh
// boot's first records can tell an armed guard from a disarmed one without
// touching the process.
//
// Fail-closed is not this file's invention and it is not optional: the guard
// package's policy carries FailClosed=true, so a mounted guard with no key
// refuses every surface with typed records while the daemon boots and serves.
// The shipped default keeps the guard DISARMED (`guard.enabled = false`) —
// arming is the operator's one-line decision, made loudly here.
//
// SubsystemOptions.Screener is the embedder/test seam: an explicitly supplied
// screener wins over the config surface, exactly like SentinelProjects (the
// daemon projects the operator's declaration; the embedder's explicit value
// is the embedder's statement).

import (
	"context"
	"os"
	"strings"
	"time"

	"github.com/trouble-agent/trouble/internal/guardctl"
	"github.com/trouble-agent/trouble/internal/types"
)

// guardScreenerFor resolves the boot's guard. Nil is a meaningful answer: the
// guard is disarmed, and every surface behaves exactly as before TRBL-154.
func guardScreenerFor(d *Daemon, opts SubsystemOptions) guardctl.Screener {
	if opts.Screener != nil {
		return opts.Screener
	}
	if d == nil || !d.Cfg.Guard.Enabled {
		return nil
	}
	var keys []string
	if v := strings.TrimSpace(os.Getenv(d.Cfg.Guard.APIKeyEnv)); v != "" {
		// The key value goes to the classifier and nowhere else: it is not
		// logged, not recorded, not echoed in the posture record.
		keys = []string{v}
	}
	return guardctl.New(guardctl.Config{
		Endpoint: d.Cfg.Guard.Endpoint,
		Model:    d.Cfg.Guard.Model,
		APIKeys:  keys,
		Budgets: map[guardctl.Surface]time.Duration{
			guardctl.SurfaceIngest: msBudget(d.Cfg.Guard.IngestBudgetMS, guardctl.DefaultIngestBudget),
			guardctl.SurfaceSpawn:  msBudget(d.Cfg.Guard.SpawnBudgetMS, guardctl.DefaultSpawnBudget),
			guardctl.SurfaceSkill:  msBudget(d.Cfg.Guard.SkillBudgetMS, guardctl.DefaultSkillBudget),
		},
	})
}

// msBudget clamps one configured budget: a non-positive value falls back to
// the package's documented default instead of disarming the deadline.
func msBudget(ms int, def time.Duration) time.Duration {
	if ms <= 0 {
		return def
	}
	return time.Duration(ms) * time.Millisecond
}

// guardConfigKey and guardEnvVar are the two names that arm the guard: the
// registry key and its mechanically derived environment twin (SPEC-12 §3.1:
// upper-case, `.` → `_`, `TROUBLE_` prefix). Named once, in one place, so the
// boot log line, the /health.json stanza and the explain row cannot drift
// into three different spellings of the same instruction.
const (
	guardConfigKey = "guard.enabled"
	guardEnvVar    = "TROUBLE_GUARD_ENABLED"
)

// guardDisarmedReason is the disarmed posture's own consequence text — the
// same sentence the ledger's posture record carries — reused verbatim by the
// health stanza so an operator reads ONE disarming story, not two.
const guardDisarmedReason = "guard disarmed (`guard.enabled = false`, the shipped default): no event is classified, no brief is screened, every actuator behaves as before TRBL-154"

// announceGuardPosture says the guard's stance out loud on the boot log
// (TRBL-155). A guard.armed record on the ledger is the audit half; this line
// is the half an operator tailing the log at boot sees without querying
// anything. The disarmed shipped default is a WARN — it names the config key
// and the environment variable that arm the guard, and what OFF means —
// because "zero injection screening" is exactly the fact a quiet boot used to
// bury. An armed boot logs INFO with the key variable's name and whether it
// is set (never its value).
func announceGuardPosture(d *Daemon, screen guardctl.Screener) {
	if d == nil || d.log == nil {
		return
	}
	if screen == nil {
		d.log.Warn("injection screening OFF",
			"config_key", guardConfigKey,
			"env_var", guardEnvVar,
			"effect", "no event is classified, no brief is screened, every actuator behaves as before TRBL-154",
			"arm", "set `guard.enabled = true` (env "+guardEnvVar+") to arm")
		return
	}
	d.log.Info("injection screening armed on the actuator surfaces (ingest, spawn brief, skill accept)",
		"config_key", guardConfigKey,
		"env_var", guardEnvVar,
		"key_env", d.Cfg.Guard.APIKeyEnv,
		"key_present", strings.TrimSpace(os.Getenv(d.Cfg.Guard.APIKeyEnv)) != "")
}

// guardHealthFor is the guard posture stanza /health.json serves (TRBL-155):
// armed=false with the shipped-default reason and the key that arms it, so
// the disarmed posture is observable from the health surface alone — no
// config read, no ledger query. Armed or disarmed, the daemon serves the
// stanza; nil only when there is no daemon to speak for.
func guardHealthFor(d *Daemon) *types.GuardHealth {
	if d == nil {
		return nil
	}
	g := &types.GuardHealth{
		Armed:     d.guardScreen != nil,
		ConfigKey: guardConfigKey,
		EnvVar:    guardEnvVar,
	}
	if !g.Armed {
		g.Reason = guardDisarmedReason
	}
	return g
}

// recordGuardPosture writes the boot record that names the guard's stance:
// armed/disarmed, where its key would come from, whether that variable is
// set, the model, the budgets and the policy refs every surface's records
// will carry. Loud, keyed by presence, never by value.
func recordGuardPosture(d *Daemon, screen guardctl.Screener) {
	if d == nil || d.Store == nil {
		return
	}
	armed := screen != nil
	present := strings.TrimSpace(os.Getenv(d.Cfg.Guard.APIKeyEnv)) != ""
	detail := "guard disarmed (`guard.enabled = false`): no event is classified, no brief is screened, every actuator behaves as before TRBL-154"
	if armed {
		detail = "guard armed on the actuator surfaces (ingest, spawn brief, skill accept); only an un-errored deliver verdict admits a mutation, and a guard that cannot answer fails closed"
	}
	refs := make([]string, 0, len(guardctl.Surfaces))
	for _, s := range guardctl.Surfaces {
		refs = append(refs, guardctl.PolicyRef(s))
	}
	payload := map[string]any{
		"stage":       "guard_config",
		"enabled":     d.Cfg.Guard.Enabled,
		"armed":       armed,
		"key_env":     d.Cfg.Guard.APIKeyEnv,
		"key_present": present,
		"model":       d.Cfg.Guard.Model,
		"policy_refs": refs,
		"budgets_ms": map[string]int{
			"ingest": d.Cfg.Guard.IngestBudgetMS,
			"spawn":  d.Cfg.Guard.SpawnBudgetMS,
			"skill":  d.Cfg.Guard.SkillBudgetMS,
		},
		"detail": detail,
	}
	_, _ = d.Store.Append(context.Background(), types.KLifecycle, "", "", payload)
}
