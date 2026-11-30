# Plays catalog reference

The shipped remediation catalog (`plays/`, TRBL-153): the first ten plays the
autonomy loop can actually run. Each file is a play as data (SPEC-06 §3.7),
named after the rule it answers (`plays/<rule>@<version>.toml`, §3.7a), and
every one carries its metadata, its schema and its behavior under the play-level
conformance harness (`testkit.PlayConformance`, SPEC-06 §3.7b). Install a play
into `<state_root>/plays/` (`registry.plays_dir`) and the ladder resolves it by
the incident's rule name.

* **Plays at HEAD:** 10 (`plays/*.toml`), plus one negative control the harness
  must fail (`plays/negative-control/` — see below).
* **Conformance gate:** `go test ./internal/registry/ -run TestPlayCatalog`
  — fails when a catalog play loses idempotency, drifts from its module schema,
  or drops its metadata.

## Play catalog metadata (SPEC-06 §3.7b)

Every catalog play names two things on top of the §3.7 fields:

* `trigger_class` — the signature class the play answers: one token in
  `[a-z][a-z0-9_.:-]{0,127}` (`psi.io`, `systemd.unit_failed`, …). The rule
  that admits the incident is the runtime link (§3.7a); the class documents
  what that rule watches.
* `verify_probe` — the verification probe that proves the remediation, spelled
  `<shipped module> <key>=<value> ...` (`config.get path=/etc/payment-worker/
  worker.toml key=log_level`). The first word must be a shipped module name —
  the loader refuses a probe that points outside the registry's tool table —
  so a play can never claim a probe the registry cannot run.

Both keys are optional at the schema level (a pre-catalog play file decodes
unchanged); the catalog harness requires them.

## What conformance proves per play

`PlayConformance` runs each play over a hermetic sandbox of the shipped module
set — real six-stage contract, `fakebus` systemd and polkit, real files, real
`EnsureBySig` flow stores — and asserts four obligations:

1. **schema** — the file loads through `registry.LoadPlay`; every task's literal
   args satisfy the module schema (a typo'd literal is a conformance failure,
   refused with `TROUBLE-REGISTRY-002` the same way the runner would refuse it).
2. **metadata** — `trigger_class` and `verify_probe` present and well formed.
3. **check-vs-apply** — a `check_mode` run mutates nothing; the diff each task
   predicted is exactly what apply applied (convergent tasks: entry-set
   equality; `once` tasks: the event must be predicted and executed once); and
   a re-check of the remediated sandbox leaves nothing a convergent task would
   still owe.
4. **idempotency** — replaying the play for the SAME incident changes nothing,
   and re-firing it through a FRESH incident against an already-remediated
   sandbox changes nothing either: every once-class task (`service.restart`,
   `service.reload`, `flow.comment`) must be state-guarded (`when:` on a
   register or on the drift itself), so a re-fired rule cannot repeat a side
   effect the host is already in.

**The negative control.** `plays/negative-control/not_idempotent_restart@1.toml`
is a loadable play whose once-class task carries no guard, and
`TestPlayCatalogNegativeControlFailsTestkit` asserts the harness FAILS it on the
idempotency obligation. It stays in the tree on purpose and is never shipped as
a remediation: it is the proof the harness bites.

## The catalog

| Play | Trigger class | Verify probe | Modules | Check / Apply / Verify |
|---|---|---|---|---|
| `disk_full_response@1` | `psi.io` | `config.get … key=log_level` | proc.top, config.set, flow.file_issue, config.get | check: dry-runs only · apply: 2 convergent key writes + 1 convergent issue · verify: re-read `log_level` (`warn`) |
| `service_restart_with_backoff@1` | `systemd.crash_loop` | `service.status unit=payment-worker.service` | config.get/set, service.status/restart | check: dry-runs (restart predicts its event) · apply: 1 once-class restart guarded by the one-shot marker + convergent marker write · verify: status again (active + minted MainPID) |
| `config_drift_restore@1` | `config.drift` | `config.get … key=server_port` | file.read, config.set/get | check: dry-runs each restore · apply: 2 convergent writes · verify: re-read restored port |
| `port_bind_conflict@1` | `proc.port_bind` | `proc.connections proto=tcp states=[listen] limit=50` | proc.connections, config.get/set, service.restart | check: dry-runs · apply: convergent port move + restart guarded on the drift (`port.value == 8080`) · verify: re-listen on the new port |
| `ledger_stall_response@1` | `ledger.stall` | `service.status unit=ledger-writer.service` | proc.top, service.status, flow.file_issue | check: dry-runs · apply: 1 convergent issue · verify: writer unit's status. **The trouble ledger and its state root are do-not-touch** — the play observes and escalates, it cannot unstick an append |
| `memory_pressure_admission@1` | `psi.memory` | `proc.top sort=rss n=5` | proc.top, config.get/set, service.restart | check: dry-runs · apply: convergent cap write + restart guarded on the drift (`cap.value == 16`) · verify: proc.top again |
| `tls_expiry@1` | `tls.cert_expiry` | `config.get … key=renewal_enabled` | config.get/set, service.restart, flow.file_issue | check: dry-runs · apply: convergent enable + restart guarded on the drift (`renewal.value == false`) + convergent issue · verify: re-read `renewal_enabled` (`true`) |
| `systemd_unit_failure@1` | `systemd.unit_failed` | `service.status unit=payment-worker.service` | service.status, flow.file_issue | check: dry-runs (escalation predicts only when the guard says `failed`) · apply: 1 convergent issue on a genuinely failed unit, else nothing · verify: status again. **A failed unit has no running process to restart** (§3.9 restart predicate) — the play escalates instead of restarting blind |
| `backup_freshness@1` | `backup.stale` | `file.read path=/var/backups/payment-worker/latest.manifest max_bytes=65536` | file.read, config.set/get, flow.file_issue | check: dry-runs · apply: convergent cadence write + convergent issue · verify: a manifest newer than the trigger |
| `connectivity_loss@1` | `net.connection_loss` | `proc.connections proto=tcp limit=100` | config.get/set, proc.connections, service.restart | check: dry-runs · apply: 1 once-class restart guarded by the one-shot marker + convergent marker write · verify: a non-empty TCP table |

Documented reasons, not omissions: no shipped module can delete files, mint
certificates, run backups, raise interfaces, or restart a unit that is not
active. Those gaps are the escalation path's job, and the plays above name the
probe a human verifies with rather than pretending.

## Patterns the catalog relies on

* **State-guarded once tasks.** Every `service.restart` in the catalog is
  behind a `when:` that is FALSE once the world is remediated — either the
  drift itself (the pre-change value read two tasks earlier) or a one-shot
  marker. That is what makes the re-fire a no-op, and the harness proves it.
* **The one-shot marker.** `service_restart_with_backoff` and
  `connectivity_loss` guard restarts on `config.get … key="restart_marker"`
  being absent, then write the marker with `create = true`. The marker file
  (`/etc/payment-worker/maintenance.toml` in the shipped files) MUST stay a
  flat TOML document with no `[tables]`: the play inserts a root key, and a
  table after the first `[section]` would swallow it. An operator clears the
  marker to re-arm the play for a genuinely new event — the conservativeness is
  deliberate, because "restart again" is the side effect a replayed rule must
  not repeat.
* **Escalations converge.** `flow.file_issue` is EnsureBySig: a recurrence
  folds into the same issue, so an escalation is safe without a guard.
