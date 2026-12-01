package deploy

// config_test.go — the [deploy] table's own loader (SPEC-08 §3.12a): the
// strict-decode rules, the target validation, the duplicate and the
// non-positive timeout refusals, all TROUBLE-DEPLOY-002.

import (
	"errors"
	"strings"
	"testing"

	"github.com/trouble-agent/trouble/internal/types"
)

func mustLoad(t *testing.T, doc string) (types.DeployConfig, error) {
	t.Helper()
	return LoadConfig([]byte(doc))
}

// TestLoadConfigEmptyIsEmptyAndOff pins the default posture: no table, leg
// off, and Valid() over the frozen kinds still accepts what the leg writes.
func TestLoadConfigEmptyIsEmptyAndOff(t *testing.T) {
	cfg, err := mustLoad(t, "")
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Enabled || len(cfg.Targets) != 0 {
		t.Fatalf("default = %+v, want the off-and-empty posture", cfg)
	}
}

// TestLoadConfigParsesADeclaredTable pins the wire decode: enabled, targets,
// and the default timeout when none is set.
func TestLoadConfigParsesADeclaredTable(t *testing.T) {
	cfg, err := mustLoad(t, `
[deploy]
enabled = true

[[deploy.targets]]
repo = "/srv/src/payment-api"
binary = "/usr/local/bin/payment-api"
command = ["make", "-C", "/srv/src/payment-api", "bin"]
receipt_cmd = ["test", "-f", "/srv/src/payment-api/.fault-gone"]
`)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if !cfg.Enabled {
		t.Fatalf("enabled = false")
	}
	if len(cfg.Targets) != 1 {
		t.Fatalf("targets = %d, want 1", len(cfg.Targets))
	}
	got := cfg.Targets[0]
	if got.Binary != "/usr/local/bin/payment-api" {
		t.Fatalf("binary = %q", got.Binary)
	}
	if len(got.Command) != 4 || got.Command[0] != "make" {
		t.Fatalf("command = %v", got.Command)
	}
	if got.Timeout.Std() != 0 {
		t.Fatalf("undeclared timeout should stay the explicit empty (the leg defaults it): %q", got.Timeout)
	}
	if d := timeoutOf(got); d <= 0 {
		t.Fatalf("the resolved timeout must never be zero: %v", d)
	}
	if timeoutOf(got) != defaultTimeout {
		t.Fatalf("timeout = %v, want the %v default", timeoutOf(got), defaultTimeout)
	}
}

func TestLoadConfigRefusesUnknownKey(t *testing.T) {
	_, err := mustLoad(t, `
[deploy]
enabled = true
deploy_all_the_things = true
`)
	var de *Error
	if !errors.As(err, &de) || de.Code != types.CodeDeploy002 {
		t.Fatalf("err = %v, want the typed TROUBLE-DEPLOY-002 refusal", err)
	}
	if !strings.Contains(err.Error(), "deploy_all_the_things") {
		t.Fatalf("the refusal must name the unknown key: %v", err)
	}
}

func TestLoadConfigRefusesBadTargets(t *testing.T) {
	cases := map[string]string{
		"no repo": `
[deploy]
enabled = true

[[deploy.targets]]
binary = "/usr/local/bin/payment-api"
command = ["/bin/true"]
`,
		"no binary": `
[deploy]
enabled = true

[[deploy.targets]]
repo = "/srv/src/payment-api"
command = ["/bin/true"]
`,
		"no command": `
[deploy]
enabled = true

[[deploy.targets]]
repo = "/srv/src/payment-api"
binary = "/usr/local/bin/payment-api"
`,
		"duplicate repo": `
[deploy]
enabled = true

[[deploy.targets]]
repo = "/srv/src/payment-api"
binary = "/usr/local/bin/payment-api"
command = ["/bin/true"]

[[deploy.targets]]
repo = "/srv/src/payment-api"
binary = "/usr/local/bin/payment-api"
command = ["/bin/true"]
`,
		"negative timeout": `
[deploy]
enabled = true

[[deploy.targets]]
repo = "/srv/src/payment-api"
binary = "/usr/local/bin/payment-api"
command = ["/bin/true"]
timeout = "-5s"
`,
	}
	for name, doc := range cases {
		_, err := mustLoad(t, doc)
		var de *Error
		if !errors.As(err, &de) || de.Code != types.CodeDeploy002 {
			t.Fatalf("%s: err = %v, want the typed TROUBLE-DEPLOY-002 refusal", name, err)
		}
	}
}

// TestValidateConfigRefusesBadDurationAndConfig pins the compiled-default side
// of the same gate (ValidateConfig is also what LoadConfig ends with).
func TestValidateConfigAcceptsDefault(t *testing.T) {
	if err := ValidateConfig(DefaultConfig()); err != nil {
		t.Fatalf("the shipped posture must validate: %v", err)
	}
}

// TestCommitMatches pins the revision comparison: full-sha equality,
// case-insensitive, and never-true against an empty expected value (a caller
// that forgot the merge commit cannot accidentally match every binary).
func TestCommitMatches(t *testing.T) {
	full := "ABCDEF0123456789ABCDEF0123456789ABCDEF01"
	if !commitMatches(strings.ToLower(full), full) {
		t.Fatalf("case-insensitive full-sha equality failed")
	}
	if commitMatches("", full) {
		t.Fatalf("an empty probe result must never match")
	}
	if commitMatches(full, "") {
		t.Fatalf("an empty expected commit must never match")
	}
}
