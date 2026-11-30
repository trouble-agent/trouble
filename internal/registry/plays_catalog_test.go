package registry_test

// plays_catalog_test.go is the §7a row for the play catalog (SPEC-06 §3.7b,
// TRBL-153): the shipped catalog under plays/ passes the play-level conformance
// harness (testkit.PlayConformance) — schema, catalog metadata,
// check-vs-apply equivalence and idempotency, exercised behaviorally over the
// shipped module set on a hermetic sandbox — and the deliberately
// non-idempotent negative control under plays/negative-control/ FAILS it: the
// harness must bite on exactly the bug class the guard rule exists for.

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/trouble-agent/trouble/internal/registry"
	"github.com/trouble-agent/trouble/internal/registry/testkit"
)

// catalogDir is the shipped play catalog, relative to this package.
const catalogDir = "../../plays"

// negativeControlDir holds the plays the harness must FAIL, not ship.
const negativeControlDir = catalogDir + "/negative-control"

// catalogSeeds are the baseline files the sandbox writes for each play: the
// literal paths the play names, rooted under the sandbox temp dir. A guard's
// register is seeded with the DRIFTED value, so the first apply restores and
// the re-fire observes nothing left to do — the idempotency shape the play
// itself is responsible for.
var catalogSeeds = map[string]map[string]string{
	"disk_full_response": {
		"/etc/payment-worker/worker.toml": "log_level = \"debug\"\nlog_retention_days = 30\n",
	},
	"service_restart_with_backoff": {
		// The marker file stays a flat TOML document: the play inserts a root
		// key with create=true (a table would swallow it).
		"/etc/payment-worker/maintenance.toml": "# payment-worker maintenance state\n",
	},
	"config_drift_restore": {
		"/etc/payment-worker/worker.toml": "server_port = 9090\ntls_required = false\n",
	},
	"port_bind_conflict": {
		"/etc/payment-worker/worker.toml": "server_port = 8080\n",
	},
	"ledger_stall_response": {},
	"memory_pressure_admission": {
		"/etc/payment-worker/worker.toml": "max_workers = 16\n",
	},
	"tls_expiry": {
		"/etc/payment-worker/renewal.toml": "renewal_enabled = false\n",
	},
	"systemd_unit_failure": {},
	"backup_freshness": {
		"/var/backups/payment-worker/latest.manifest": "backup_id = \"2026-11-29\"\nsize_bytes = 10485760\n",
		"/etc/payment-worker/backup.toml":             "backup_interval_hours = 24\n",
	},
	"connectivity_loss": {
		"/etc/payment-worker/maintenance.toml": "# payment-worker maintenance state\n",
	},
}

// TestPlayCatalogConformance runs every shipped catalog play through the
// play-level conformance harness. Each entry must carry its trigger signature
// class and verification probe (the harness reports a missing one as the
// metadata obligation), its tasks' literal args must satisfy the module
// schemas, and the behavior must be idempotent under replay and re-fire.
func TestPlayCatalogConformance(t *testing.T) {
	files := catalogFiles(t, catalogDir)
	if len(files) != 10 {
		t.Fatalf("the plays catalog holds %d plays, want 10 (a new entry must land with its seeds in catalogSeeds and its docs row)", len(files))
	}
	seen := map[string]string{}
	for _, file := range files {
		violations := testkit.PlayConformance(t, testkit.PlayFixture{Path: file, Seed: seedsFor(t, file)})
		for _, v := range violations {
			t.Errorf("%s: %s: %v", filepath.Base(file), v.Obligation, v.Err)
		}
		loadable(t, file, seen)
	}
	if len(seen) != len(files) {
		t.Fatalf("the plays catalog carries duplicate (name, version) entries: %d files name %d distinct plays", len(files), len(seen))
	}
}

// TestPlayCatalogNegativeControlFailsTestkit is the negative control: the
// deliberately non-idempotent play stays in the tree, loads cleanly, and the
// harness FAILS it on the idempotency obligation — proving the harness bites
// on an unguarded once-class task instead of quietly passing a broken play.
func TestPlayCatalogNegativeControlFailsTestkit(t *testing.T) {
	files := catalogFiles(t, negativeControlDir)
	if len(files) != 1 {
		t.Fatalf("plays/negative-control holds %d files, want exactly the one negative control", len(files))
	}
	file := files[0]
	// The control must be a loadable play: the failure has to be the harness's
	// idempotency obligation, not a TOML or schema error at load.
	loadable(t, file, map[string]string{})
	violations := testkit.PlayConformance(t, testkit.PlayFixture{Path: file, Seed: seedsFor(t, file)})
	failed := false
	for _, v := range violations {
		if v.Obligation == "idempotency" {
			failed = true
			t.Logf("the negative control fails the idempotency obligation as designed: %v", v.Err)
		} else {
			t.Errorf("the negative control failed obligation %s: the control should fail on idempotency only: %v", v.Obligation, v.Err)
		}
	}
	if !failed {
		t.Fatalf("the negative control PASSED the harness: the idempotency obligation does not bite on an unguarded once-class task")
	}
}

// loadable asserts a play file loads through the registry's own decoder, that
// it carries its catalog metadata, and that its (name, version) is unique.
func loadable(t *testing.T, file string, seen map[string]string) {
	t.Helper()
	p, err := registry.LoadPlay(file)
	if err != nil {
		t.Errorf("%s: registry.LoadPlay refused the play: %v", filepath.Base(file), err)
		return
	}
	if p.TriggerClass == "" || p.VerifyProbe == "" {
		t.Errorf("%s: a catalog play must name trigger_class and verify_probe", filepath.Base(file))
	}
	key := fmt.Sprintf("%s@%d", p.Name, p.Version)
	if prev, dup := seen[key]; dup {
		t.Errorf("%s: duplicate play identity %s (also %s)", filepath.Base(file), key, filepath.Base(prev))
	}
	seen[key] = file
}

// catalogFiles lists the .toml files directly inside dir, sorted.
func catalogFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".toml" {
			continue
		}
		out = append(out, filepath.Join(dir, e.Name()))
	}
	return out
}

// seedsFor resolves the sandbox seed table of a play file by its name.
func seedsFor(t *testing.T, file string) map[string]string {
	t.Helper()
	base := filepath.Base(file)
	name, _, ok := splitName(base)
	if !ok {
		t.Fatalf("%s: a catalog file must be named <name>@<version>.toml", base)
	}
	seed, ok := catalogSeeds[name]
	if !ok {
		if dir := filepath.Base(filepath.Dir(file)); dir == "negative-control" {
			return map[string]string{} // the control names no file-backed path
		}
		t.Fatalf("%s: no sandbox seed table for catalog play %s (a new entry must land with its seeds in catalogSeeds)", base, name)
	}
	return seed
}

// splitName splits "<name>@<version>.toml".
func splitName(base string) (string, string, bool) {
	for i := len(base) - 1; i >= 0; i-- {
		if base[i] == '.' {
			continue
		}
		if base[i] == '@' {
			return base[:i], base[i+1 : len(base)-5], true
		}
	}
	return "", "", false
}
