package deploy

// config.go — the declared `[deploy]` table's own loader (SPEC-08 §3.12a).
// SPEC-12 §3.1b carries the table verbatim to this package; this loader is the
// only judge of its contents, exactly like the issue desk's and the skills
// loop's own loaders. A typo must not silently run with a default: an unknown
// key is refused by name with TROUBLE-DEPLOY-002, and so is a target that
// declares no binary, no command, or a repository twice.

import (
	"time"

	"github.com/BurntSushi/toml"
	"github.com/trouble-agent/trouble/internal/types"
)

// DefaultConfig is the compiled posture: the leg is off and nothing deploys.
func DefaultConfig() types.DeployConfig {
	return types.DeployConfig{Enabled: false, Targets: []types.DeployTarget{}}
}

// defaultTimeout is one action or receipt run's bound.
const defaultTimeout = 10 * time.Minute

type wireDoc struct {
	Deploy *wireTable `toml:"deploy"`
}

type wireTable struct {
	Enabled *bool        `toml:"enabled"`
	Targets []wireTarget `toml:"targets"`
}

type wireTarget struct {
	Repo       *string  `toml:"repo"`
	Binary     *string  `toml:"binary"`
	Command    []string `toml:"command"`
	ReceiptCmd []string `toml:"receipt_cmd"`
	Timeout    string   `toml:"timeout"`
}

// LoadConfig decodes the declared table's bytes. An empty document is the
// compiled default, not a hole; a malformed one is refused with the leg's own
// code, which the composition root surfaces as a boot refusal rather than a
// silent switch-off of the deploy gate.
func LoadConfig(doc []byte) (types.DeployConfig, error) {
	cfg := DefaultConfig()
	if len(doc) == 0 {
		return cfg, ValidateConfig(cfg)
	}
	var w wireDoc
	md, err := toml.Decode(string(doc), &w)
	if err != nil {
		return cfg, newErr(types.CodeDeploy002, "deploy config: %v", err)
	}
	if bad := md.Undecoded(); len(bad) > 0 {
		return cfg, newErr(types.CodeDeploy002,
			"deploy config: unknown key %q (known keys are SPEC-08 §3.12a's)", bad[0])
	}
	if w.Deploy == nil {
		return cfg, ValidateConfig(cfg)
	}
	if w.Deploy.Enabled != nil {
		cfg.Enabled = *w.Deploy.Enabled
	}
	cfg.Targets = []types.DeployTarget{}
	for _, wt := range w.Deploy.Targets {
		t := types.DeployTarget{Command: []string{}, ReceiptCmd: []string{}}
		if wt.Repo != nil {
			t.Repo = *wt.Repo
		}
		if wt.Binary != nil {
			t.Binary = *wt.Binary
		}
		if len(wt.Command) > 0 {
			t.Command = append([]string(nil), wt.Command...)
		}
		if len(wt.ReceiptCmd) > 0 {
			t.ReceiptCmd = append([]string(nil), wt.ReceiptCmd...)
		}
		if wt.Timeout != "" {
			t.Timeout = types.Duration(wt.Timeout)
		}
		if len(t.Command) == 0 {
			t.Command = nil
		}
		if len(t.ReceiptCmd) == 0 {
			t.ReceiptCmd = nil
		}
		cfg.Targets = append(cfg.Targets, t)
	}
	return cfg, ValidateConfig(cfg)
}

// ValidateConfig judges the resolved set: every declared target must name its
// repo, the binary the leg probes, and an action to run — a target without
// one of the three deploys nothing and proves nothing.
func ValidateConfig(cfg types.DeployConfig) error {
	seen := make(map[string]bool, len(cfg.Targets))
	for i, t := range cfg.Targets {
		if t.Repo == "" {
			return newErr(types.CodeDeploy002, "deploy config: target %d declares no repo", i)
		}
		if t.Binary == "" {
			return newErr(types.CodeDeploy002, "deploy config: target %q declares no binary", t.Repo)
		}
		if len(t.Command) == 0 {
			return newErr(types.CodeDeploy002, "deploy config: target %q declares no command", t.Repo)
		}
		if t.Timeout != "" && t.Timeout.Std() <= 0 {
			return newErr(types.CodeDeploy002, "deploy config: target %q carries a non-positive timeout %q", t.Repo, t.Timeout)
		}
		if seen[t.Repo] {
			return newErr(types.CodeDeploy002, "deploy config: target %q is declared twice", t.Repo)
		}
		seen[t.Repo] = true
	}
	return nil
}

// timeoutOf resolves the per-run bound: "10m" when the target set none, and
// never a zero (a zero bound would refuse every run).
func timeoutOf(t types.DeployTarget) time.Duration {
	if t.Timeout == "" {
		return defaultTimeout
	}
	if d := t.Timeout.Std(); d > 0 {
		return d
	}
	return defaultTimeout
}
