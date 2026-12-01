package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/trouble-agent/trouble/internal/dashboard"
	"github.com/trouble-agent/trouble/internal/guardctl"
	"github.com/trouble-agent/trouble/internal/hub"
	"github.com/trouble-agent/trouble/internal/ladder"
	"github.com/trouble-agent/trouble/internal/ledger"
	"github.com/trouble-agent/trouble/internal/lifecycle"
	"github.com/trouble-agent/trouble/internal/mischief"
	"github.com/trouble-agent/trouble/internal/registry"
	"github.com/trouble-agent/trouble/internal/scrub"
	"github.com/trouble-agent/trouble/internal/sensors"
	"github.com/trouble-agent/trouble/internal/types"
)

// daemon.go is the boot sequence of SPEC-12 §4.1 and the drain of §4.2, in code.
// It is the only file that knows how to assemble every subsystem, and it is the
// only place a listener, a goroutine and a ledger writer come into existence
// together. A failure at any step before `bind preflight` leaves the state root
// untouched except for the auditable record the spec requires.

// BootOptions is everything the daemon needs from the process around it.
type BootOptions struct {
	// Args and Env are the raw process argv (minus argv[0]) and environ, passed
	// through lifecycle.Resolve so precedence is decided in exactly one place.
	Args []string
	Env  []string

	// Log receives operator-facing lines; nil silences them.
	Log *slog.Logger

	// HostID overrides the origin host id (tests pin it); empty uses the
	// resolved config's origin.host_id, then the hostname.
	HostID string

	// OnReady is called once the daemon serves (the binary sends sd_notify
	// READY=1 here); tests use it to proceed deterministically.
	OnReady func(d *Daemon)

	// OnBootPhase, when non-nil, is called at the START of every phase of the
	// §4.1 startup sequence, in the order BootPhaseNames lists them, with the
	// phase's name and the instant it began. It exists so a caller can
	// ATTRIBUTE a boot's wall time to the sequence it ran: this boot is
	// dominated by ledger durability waits (one group-commit window per ledger
	// batch, SPEC-01 §3.5), and "the boot was slow" with no phase attribution is
	// not a diagnosis — SPEC-12 §7b records the measured table. Nil (the
	// default, and what the shipped binary passes) costs one branch per phase.
	OnBootPhase func(phase string, at time.Time)

	// Subsystems carries the optional per-subsystem config tables. Nil fields
	// select each package's defaults; SentinelProjects non-nil (even empty)
	// is the operator's statement about the sentinel's project set.
	Subsystems SubsystemOptions

	// HubStreams overrides the Redis command surface the light-hub runtime
	// dials through (tests inject an in-memory one). Nil dials
	// server.redis.url, which is what production does.
	HubStreams hub.Streams
}

// Daemon is the assembled process.
type Daemon struct {
	Cfg        lifecycle.Config
	Resolved   lifecycle.Resolved
	Ledger     *ledger.Ledger
	Store      *Store
	Scrubber   *scrub.Engine
	Sensors    *sensors.Sensors
	Ladder     *ladder.Ladder
	Registry   *registry.Registry
	Spool      *lifecycle.Spool
	DashConfig dashboard.Config
	HealthURL  string
	// Subsystems holds the late-landing subsystems (SPEC-04/07/08/09/11). A
	// nil member means "not built": the reason is one lifecycle record
	// (stage=subsystem_not_built), never silence.
	Subsystems *Subsystems

	// Hub is the SPEC-13 light-hub runtime: nil under the standalone profile
	// (which is the default and touches no queue and no archive tier), non-nil
	// only when `server.profile=light-hub` resolved and its dependencies were
	// usable. When it exists it sits in front of the sentinel's ledger sink and
	// carries the `hub` stanza on /health.json.
	Hub *hub.Runtime

	// guardScreen is the ONE guard the boot resolved for every actuator
	// surface (SPEC-04 §3.10b, TRBL-154): the same value buildSubsystems
	// mounted on the surfaces. Nil is a meaningful answer — the guard is
	// DISARMED (the shipped default) — and it is exactly what the guard
	// posture stanza on /health.json and the boot log line report
	// (TRBL-155): the disarmed posture must be observable, not silent.
	guardScreen guardctl.Screener

	// hubStreams is the Redis command surface the runtime dials through. It is
	// nil in production (the URL is dialled); a test injects an in-memory
	// implementation so the light-hub boot path is exercisable without a Redis.
	hubStreams hub.Streams

	// batchBoundary is the §3.3a batch write boundary the boot installed on
	// the sensors (TRBL-044): AppendBatch over this process's ledger. It is
	// kept on the Daemon so the wiring is verifiable without reaching into the
	// sensors package; it is not a second write path.
	batchBoundary func(ctx context.Context, drafts []types.RecordDraft) ([]types.Record, error)

	log     *slog.Logger
	notify  *notifier
	started time.Time
	ready   chan struct{}
	stop    chan struct{}
	// sentinelLn is the ingest listener while the sentinel server owns it.
	sentinelLn net.Listener

	rulesOnce sync.Once
	// playsOnce is deliberately SEPARATE from rulesOnce: they used to be the
	// same sync.Once, so the first rule lookup (which every admission performs
	// to read the rule's entry rung) consumed the once and the plays directory
	// was never read — the play rung degraded to T09 on every incident and
	// `PlayFor` never resolved (TRBL-123).
	playsOnce   sync.Once
	rules       map[string]types.Rule
	plays       map[string]types.Play
	playsByName map[string]types.Play
	gen         uint64

	drainErr error
}

// bootPhaseNames is the §4.1 startup sequence in execution order: the phases
// BootOptions.OnBootPhase reports, and the names BootPhaseNames publishes. The
// list is the contract — a phase added to RunDaemon without a name here (or a
// name reused twice) is a boot sequence nobody can attribute, so the boot-phase
// test asserts the observed sequence against this list.
var bootPhaseNames = []string{
	"config_resolve", "state_root", "secrets", "schema_compat", "ledger_open",
	"config_record", "projects", "hub_gate", "bind_preflight", "scrubber",
	"sensors_build", "subsystems", "registry", "skill_library", "llm_port",
	"ladder", "deploy_leg", "sensors_probe", "checker_mirror", "dashboard_config",
	"sensors_start", "dashboard_serve", "hub_runtime", "sentinel_start",
	"background_loops", "ingest_admission", "ready",
}

// BootPhaseNames returns the §4.1 startup phase names in execution order.
func BootPhaseNames() []string { return append([]string(nil), bootPhaseNames...) }

// RunDaemon performs the full boot, serves until ctx is cancelled, then drains.
func RunDaemon(ctx context.Context, o BootOptions) (*Daemon, error) {
	log := o.Log
	if log == nil {
		log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	}
	started := time.Now()
	// phase marks the start of one §4.1 startup phase for BootOptions.OnBootPhase.
	phase := func(name string) {
		if o.OnBootPhase != nil {
			o.OnBootPhase(name, time.Now())
		}
	}
	phase("config_resolve")

	// 1. config resolve (flag > env > file > default; 001/002).
	//
	// The config FILE is chosen before resolution, because the file is an INPUT
	// to resolution rather than a key resolution can already have read.
	// splitConfigFlag consumes both spellings for that purpose: the operator form
	// `--config <path>` and the mechanical key form `--config_path <path>`
	// (SPEC-12 §2.5). Nothing else on argv is interpreted here — the key flags go
	// to Resolve untouched, which is what makes the documented per-key surface
	// reachable from the shipped binary (TRBL-018).
	args, cfgPath, explicit := splitConfigFlag(o.Args, defaultConfigPath())
	resolve := lifecycle.Resolve
	if explicit {
		resolve = lifecycle.ResolveExplicit
	}
	res, err := resolve(args, o.Env, cfgPath)
	if err != nil {
		return nil, err
	}
	// 1b. the unknown-environment hint (SPEC-12 §3.1). A stray TROUBLE_* name
	// is ignored — never fatal, no behaviour change — but a name that is within
	// edit distance 2 of a real variable is a typo, and a typo must not be
	// silent: this is the path a plaintext secret takes when it is written into
	// a name that only looks like the secret variable the operator meant. One
	// WARN per near-miss, emitted before any later step can refuse the boot,
	// naming the variable the operator set and the real one it resembles. An
	// unrelated stray name carries no hint and stays silent. The value is never
	// logged, here or in the record: the name is the diagnostic.
	for _, h := range res.EnvHints() {
		if h.Hint == "" {
			continue
		}
		log.Warn("unknown env key", "name", h.Name, "did_you_mean", h.Hint)
	}
	cfg := res.Config
	// origin.host_id is the stable host identity SPEC-12 §3.7 requires (a derived
	// id, never the hostname): the whole cross-host dedup path keys on it, so a
	// hostname that changes with DHCP must not be able to create a second identity
	// for the same machine. T1 is a hub with zero satellites, so hub_id defaults
	// to the host id.
	if cfg.Origin.HostID == "" {
		cfg.Origin.HostID = stableHostID()
	}
	if cfg.Origin.HubID == "" {
		cfg.Origin.HubID = cfg.Origin.HostID
	}
	res.Config = cfg
	// The subsystems read the resolved key list, not the struct: a value derived
	// after resolution (the host identity) has to be published into the list or
	// the sensors will refuse to start for a missing key the daemon just computed.
	res.Values = setResolved(res.Values, "origin.host_id", cfg.Origin.HostID, "derived", "derived:machine-id")
	res.Values = setResolved(res.Values, "origin.hub_id", cfg.Origin.HubID, "derived", "derived:t1-zero-satellites")

	// 2. state root + modes (004/005).
	phase("state_root")
	root, err := lifecycle.CheckStateRoot(cfg)
	if err != nil {
		return nil, err
	}
	// 3. secret-file modes + the argv secret scan (013).
	phase("secrets")
	if _, err := lifecycle.CheckSecretFiles(cfg); err != nil {
		return nil, err
	}
	if err := lifecycle.ScanProcCmdline(); err != nil {
		return nil, err
	}
	// 4. schema_version compatibility (012).
	phase("schema_compat")
	if err := lifecycle.CheckSchemaCompat(root.Path, ledger.SchemaVersionV1); err != nil {
		return nil, err
	}

	// 5. ledger open + index rebuild (008). The Actor triple is injected here so
	// internal/ledger never has to import internal/lifecycle (SPEC-12 §4.5).
	actor := lifecycle.Actor(types.ActorDaemon, "troubled")
	hostID := o.HostID
	if hostID == "" {
		hostID = cfg.Origin.HostID
	}
	if hostID == "" {
		hostID = hostnameOr("unknown-host")
	}
	phase("ledger_open")
	l, err := ledger.Open(ctx, ledger.Options{
		Root:           filepath.Join(root.Path, "ledger"),
		Rotation:       ledger.DefaultRotationPolicy(),
		Retention:      ledger.DefaultRetentionPolicy(),
		Index:          ledger.DefaultIndexOptions(),
		Writer:         actor,
		MaxSchema:      ledger.SchemaVersionV1,
		Now:            time.Now,
		HostID:         hostID,
		Zone:           lifecycle.ZoneOf(cfg.Dashboard.Bind, "daemon", lifecycle.AuthLoopback),
		AssertScrubbed: true,
	})
	if err != nil {
		return nil, err
	}
	d := &Daemon{
		Cfg:      cfg,
		Resolved: res,
		Ledger:   l,
		started:  started,
		log:      log,
		notify:   newNotifier(os.Getenv),
		ready:    make(chan struct{}),
		stop:     make(chan struct{}),
	}
	d.Store = NewStore(l, actor, hostID)

	// 6. the config record: the full redacted dump, one per boot/RELOAD.
	phase("config_record")
	if err := lifecycle.WriteConfigRecord(DraftWriter{d.Store}, res); err != nil {
		_ = l.Close(ctx)
		return nil, err
	}

	// 6b. the declared project set (SPEC-12 §3.1a). A declaration that cannot be
	// used is refused HERE, before the bind preflight opens a listener: a
	// malformed project must never be silently dropped, because the ingest plane
	// would then be open while knowing no project. A config with NO declaration
	// is not malformed — it leaves the set empty and buildSubsystems records the
	// sentinel's refusal (§3.3a).
	phase("projects")
	declaredProjects, err := cfg.ProjectsSet()
	if err != nil {
		d.bootFailure(ctx, types.CodeLifecycle001, err)
		return nil, err
	}
	if len(declaredProjects) > 0 && o.Subsystems.SentinelProjects == nil {
		// The config file is the operator's statement about the sentinel's
		// project set; an embedder that passed its own set keeps it (the
		// subsystem options stay overridable).
		o.Subsystems.SentinelProjects = declaredProjects
	}

	// 6c. the server profile gate and the light-hub runtime (SPEC-12 §3.7a rule
	// 2, SPEC-13 §4.1 steps 1-4). The profile resolves like any other key; a
	// profile whose required keys are missing is refused HERE — after the config
	// record, before the bind preflight holds a listener, so the refusal is worth
	// exactly zero HTTP responses and the ledger carries one boot_refused record
	// naming the code (TROUBLE-HUB-001).
	//
	// A VALIDATED light-hub profile then opens its queue: dial + PING + INFO
	// preflight (002/003/015/016), the consumer group (005), and the archival
	// target (009 pauses archival without touching ingestion). `require_redis`
	// decides whether a Redis that cannot be reached degrades the start (§4.3 row
	// one) or refuses the boot (row two) — and it is a decision, not a default.
	phase("hub_gate")
	gate, gerr := hub.GateWithPaths(cfg, root.Path, hubLedgerPath(root.Path), l.Status().File)
	if gerr != nil {
		d.bootFailure(ctx, types.CodeHub001, gerr)
		return nil, gerr
	}
	d.hubStreams = o.HubStreams
	if gate.Enabled {
		rt, herr := openHubRuntime(ctx, d, hostID, gate, root.Path)
		if herr != nil {
			code := hubBootCodeOf(herr)
			d.bootFailure(ctx, code, herr)
			return nil, herr
		}
		d.Hub = rt
	}

	// 7. bind preflight (003) — listeners are held, never closed and reopened.
	phase("bind_preflight")
	probes, err := lifecycle.PreflightBinds(cfg)
	if err != nil {
		// The refusal is auditable: one lifecycle record, zero HTTP responses.
		_, _ = d.Store.Append(ctx, types.KLifecycle, "", "", map[string]any{
			"stage":      "boot_refused",
			"error_code": string(types.CodeLifecycle003),
			"detail":     err.Error(),
		})
		_ = l.Close(ctx)
		return nil, err
	}
	var dashLn, ingestLn net.Listener
	for _, p := range probes {
		switch p.Name {
		case "dashboard":
			dashLn = p.Listener
		case "ingest":
			ingestLn = p.Listener
		}
	}
	if dashLn == nil {
		_ = l.Close(ctx)
		return nil, fmt.Errorf("bind preflight returned no dashboard listener")
	}
	// The ingest listener is handed to the SPEC-04 server below; when no
	// project is configured the sentinel is not built and the listener is
	// closed here, recorded, so the port never lies open.
	d.HealthURL = "http://" + dashLn.Addr().String() + "/health.json"

	// 8. the scrubber (SPEC-02) is a shared boundary, not a per-call construction.
	phase("scrubber")
	if eng, err := scrub.New(nil, nil); err == nil {
		d.Scrubber = eng
	}

	// 9. sensors start (SPEC-03). The emit path is where an event becomes a
	// ledger record AND, when a rule fired, a ladder observation.
	phase("sensors_build")
	sn, err := sensors.New(res.Values, d.emit, d.redact, time.Now)
	if err != nil {
		d.bootFailure(ctx, types.CodeLifecycle003, err)
		return nil, err
	}
	// §3.3a: the startup reconcile's failed-unit records land in ONE durable
	// group instead of one group-commit window per record (TRBL-044, SPEC-12
	// §7b: N windows on the READY path was ~92% of a slow boot). The batch
	// boundary is AppendBatch — durable-on-return per BATCH (§3.5a) — and the
	// ladder bridge re-arms the admission half of emit, because a batched
	// record bypasses d.emit and its post-Append Admit. Per-record writes
	// (events, gaps, canaries, every other producer) keep d.emit unchanged.
	batchBoundary := func(bctx context.Context, drafts []types.RecordDraft) ([]types.Record, error) {
		return l.AppendBatch(bctx, drafts)
	}
	sn.SetBatchWriter(batchBoundary)
	d.batchBoundary = batchBoundary
	sn.SetLadderBridge(func(bctx context.Context, rec types.Record, payload map[string]any) error {
		fire, _ := payload["fire"].(bool)
		if !fire || d.Ladder == nil {
			return nil
		}
		obs, ok := observationFrom(rec, payload)
		if !ok {
			return nil
		}
		if _, err := d.Ladder.Admit(bctx, obs); err != nil {
			return err
		}
		return nil
	})
	d.Sensors = sn

	// 10. registry (SPEC-06) then ladder (SPEC-05): the ladder is the only caller
	// of the registry's six-stage contract, and the registry's module deps come
	// from the resolved config. The five late-landing subsystems are built
	// first: the registry's flow modules and the ladder's outlets hand their
	// work to them.
	phase("subsystems")
	d.Subsystems = buildSubsystems(d, hostID, o.Subsystems)

	// The ingest listener: held for the sentinel when one was built, closed
	// when not — the refusal reason is the one record buildSubsystems wrote,
	// and the port never lies open (SPEC-12 §3.2 keeps the fd for one owner).
	if d.Subsystems.Sentinel != nil {
		d.sentinelLn = ingestLn
	} else if ingestLn != nil {
		_ = ingestLn.Close()
		ingestLn = nil
	}

	phase("registry")
	reg, err := registry.New(registry.RegistryDeps{
		Append: func(rec types.Record) (types.Record, error) {
			return l.Append(ctx, types.RecordDraft{
				Kind:    rec.Kind,
				Sig:     rec.Sig,
				Inc:     rec.Inc,
				Origin:  rec.Origin,
				Actor:   rec.Actor,
				Payload: rec.Payload,
			})
		},
		Scrub: func(target string, in []byte) (types.ScrubResult, error) {
			if d.Scrubber == nil {
				return types.ScrubResult{BytesIn: len(in)}, nil
			}
			_, sr, err := d.Scrubber.ScrubBytes(ctx, types.ScrubTarget(target), "", in)
			return sr, err
		},
		Gates: func() types.AutonomyGates { return ladderCfgGates(d) },
		// The flow modules' external effect (§3.8/§3.9) goes through the wired
		// issue desk and flow; when a subsystem did not build the closure
		// refuses and the six-stage contract records it — the same honest
		// refusal the unwired case had, now narrowed to the one subsystem that
		// is actually absent.
		FileIssue:      registryFileIssue(d),
		CreateTask:     registryCreateTask(d),
		Comment:        registryComment(d),
		SkillAuthorize: registrySkillAuthorize(d),
		Config:         res.Values,
		HostID:         hostID,
		Actor:          actor,
		Now:            time.Now,
	})
	if err != nil {
		d.bootFailure(ctx, types.CodeLifecycle003, err)
		return nil, err
	}
	d.Registry = reg
	_ = reg

	// 10a. the local SKILL.md library (SPEC-11 §2b): built after the registry so a
	// step runs through the same play engine the ladder uses. A declared library
	// that cannot be built is a boot refusal (SPEC-12 §3.1c), never a silent
	// fall back to "off".
	phase("skill_library")
	library, err := buildSkillLibrary(d, hostID, NewClock(started), o.Subsystems)
	if err != nil {
		d.bootFailure(ctx, types.CodeLifecycle001, err)
		return nil, err
	}
	d.Subsystems.Library = library

	// 10b. the agent stage's LLM port (SPEC-05 §2a/§4.3a): built only from a
	// declared `[llm]` table, so a host that declares no chain has no port (and the
	// agent stage refuses with TROUBLE-LADDER-021 rather than fabricating a model).
	// A declared table that cannot be built is a config refusal, recorded with
	// TROUBLE-LIFECYCLE-001 (SPEC-12 §3.1c).
	phase("llm_port")
	agentPort, err := llmAgentPort(d)
	if err != nil {
		d.bootFailure(ctx, types.CodeLifecycle001, err)
		return nil, err
	}

	phase("ladder")
	// The ladder's own keys (SPEC-05 §4.3) resolve through the same registry as
	// every other plane, so `ladder.drive_interval` is a key the loop below
	// actually reads instead of a documented no-op. An unknown `ladder.*` key is
	// already a resolution refusal; FromValues repeats the check for a caller
	// that builds the values list by hand.
	ladderCfg, cerr := ladder.FromValues(res.Values)
	if cerr != nil {
		d.bootFailure(ctx, types.CodeLifecycle001, cerr)
		return nil, cerr
	}
	// SPEC-05 §3.10a (amendment TRBL-151): the verify rung's fault-plane port.
	// A disabled gate wires nothing (the resolve path is byte-identical to the
	// pre-amendment behavior); an enabled gate constructs the mischief runner
	// here so `verification.mischief.enabled` with an unusable invocation is a
	// TROUBLE-LIFECYCLE-001 boot refusal, NOT a silent skip of the leg at
	// verify time. The run-dir base lives under the state root next to the
	// plays store, the same pattern the play engine uses.
	var mischiefPort ladder.MischiefPort
	if ladderCfg.Mischief.Enabled {
		mischiefTimeout, terr := time.ParseDuration(string(ladderCfg.Mischief.Timeout))
		if terr != nil || mischiefTimeout <= 0 {
			berr := fmt.Errorf("verification.mischief.timeout %q is not a positive duration", ladderCfg.Mischief.Timeout)
			d.bootFailure(ctx, types.CodeLifecycle001, berr)
			return nil, berr
		}
		runner, merr := mischief.NewRunner(
			ladderCfg.Mischief.Binary,
			mischiefTimeout,
			ladderCfg.Mischief.Args,
			filepath.Join(d.Cfg.StateRoot, "mischief"),
		)
		if merr != nil {
			d.bootFailure(ctx, types.CodeLifecycle001, merr)
			return nil, merr
		}
		mischiefPort = runner
	}
	d.Ladder, err = ladder.New(ladder.Deps{
		Ledger:     d.Store,
		Index:      d.Store,
		Registry:   NewPlayEngine(reg),
		Research:   researchPortAdapter{svc: d.Subsystems.research()},
		Outlets:    deskOutlet{desk: d.Subsystems.issues(), flow: d.Subsystems.flow()},
		Clock:      NewClock(started),
		Eval:       NewEvaluator(),
		Cfg:        ladderCfg,
		Notify:     Notifier{Store: d.Store, Log: log},
		Rules:      d.ruleLookup,
		PlayFor:    d.playLookup,
		PIDAlive:   pidAlive,
		Agent:      agentPort,
		Skills:     ladderSkillPort(d.Subsystems),
		Codeplanes: codeplaneAdapter{srv: d.Subsystems.Sentinel},
		Mischief:   mischiefPort,
	})
	if err != nil {
		d.bootFailure(ctx, types.CodeLifecycle003, err)
		return nil, err
	}

	// 10c. SPEC-05 §4.4's boot leg: after the index is rebuilt and the gates are
	// loaded (ladder.New did both), one resume pass re-evaluates the transitions
	// a previous process refused. A resume failure is logged, never a boot
	// refusal: the ladder is authoritative and its pending set is derived, so the
	// cadence loop below retries it.
	// 10d. the hot-fix loop's deploy leg (SPEC-08 §3.12a, TRBL-152): built only
	// from a declared `[deploy]` table, exactly like the LLM port above. A
	// declared table that cannot be built is a boot refusal — a malformed
	// deploy gate must never silently switch the loop's deploy gate off.
	phase("deploy_leg")
	deployLeg, depErr := buildDeployLeg(d, hostID, actor)
	if depErr != nil {
		d.bootFailure(ctx, types.CodeLifecycle001, depErr)
		return nil, depErr
	}
	d.Subsystems.Deploy = deployLeg

	if resumed, rerr := d.Ladder.ResumePending(ctx); rerr != nil {
		log.Warn("ladder resume", "err", rerr)
	} else {
		log.Info("ladder resume", "resumed", len(resumed))
	}

	// 11. sensors run only after the ladder exists: the first fired rule must
	// find an admission path.
	phase("sensors_probe")
	if err := d.Sensors.Probe(ctx); err != nil {
		log.Warn("sensors probe", "err", err)
	}

	// 12. checker.alarm mirror (SPEC-12 §3.3): the daemon is the only ledger
	// writer, so alarms the checker wrote while it was down become records now.
	phase("checker_mirror")
	d.mirrorCheckerAlarms(ctx)

	// 13. the dashboard, on the listener the preflight already holds.
	phase("dashboard_config")
	d.DashConfig = dashboardConfig(cfg)
	if err := dashboard.ValidateConfig(d.DashConfig); err != nil {
		d.bootFailure(ctx, types.CodeLifecycle001, err)
		return nil, err
	}
	phase("sensors_start")
	if err := d.Sensors.Start(ctx); err != nil {
		d.bootFailure(ctx, types.CodeLifecycle003, err)
		return nil, err
	}
	// The preflight's listener, not a second bind: SPEC-12 §3.2 keeps the fd so
	// the check and the serve cannot disagree (dashboard.ServeOn).
	phase("dashboard_serve")
	dashDeps := d.dashboardDeps(dashLn)
	if dashboard.MissingTokenStore(d.DashConfig, dashDeps) {
		// QA-TROUBLE-19: a missing token store is a boot refusal, not an
		// empty dashboard. The credential substrate the §2.1 data plane
		// authenticates against never existed, so the boot records WHY
		// (the §3.3a row + its subsystem_not_built record — one truth per
		// refusal) and ServeOn falls back to the health-only serve below:
		// /health.json keeps answering so the external stall checker sees a
		// degraded-but-alive daemon that names the refusal, and every other
		// route answers 503 + TROUBLE-DASHBOARD-013. The refusal stands
		// until the daemon restarts with a minted store.
		refusal := fmt.Errorf("%s: dashboard token store missing at %s: the data plane is refused (QA-TROUBLE-19); mint a credential with `trouble dashboard token create`",
			types.CodeLifecycle001, d.DashConfig.TokenFile)
		recordSubsystemRefusal(d, d.Subsystems, ctx, "dashboard", refusal)
	}
	go func() {
		if err := dashboard.ServeOn(ctx, d.DashConfig, dashDeps, dashLn); err != nil && !errors.Is(err, context.Canceled) {
			log.Error("dashboard", "err", err)
		}
	}()

	// 13a. the light-hub runtime: the consumer starts BEFORE the ingestion
	// listener accepts traffic (SPEC-13 §4.1 step 3), so no request can be
	// 200-acked into a queue nobody drains. The ladder exists by now, so a queued
	// `group` record finds an admission path exactly as the local path does.
	phase("hub_runtime")
	if err := startHubRuntime(ctx, d); err != nil {
		d.bootFailure(ctx, hubBootCodeOf(err), err)
		return nil, err
	}

	// 13b. the sentinel, on the ingest listener the preflight held. Serve is
	// mounted here so the boot order stays: ledger → scrub → sensors → ladder
	// → sentinel (a group record arriving before the ladder exists would find
	// no admission path; the sentinel's own LedgerWait backpressure covers the
	// residual race, and Drain stops ingest first).
	phase("sentinel_start")
	if d.Subsystems.Sentinel != nil && d.sentinelLn != nil {
		if err := d.Subsystems.Sentinel.Start(ctx); err != nil {
			d.bootFailure(ctx, types.CodeLifecycle003, err)
			return nil, err
		}
		go func() {
			srv := &http.Server{Handler: d.Subsystems.Sentinel.Handler()}
			if err := srv.Serve(d.sentinelLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Error("sentinel", "err", err)
			}
		}()
	}

	phase("background_loops")
	// 13c. the background loops of research (capability probe), the issue desk
	// (healthchecks, quiet-close sweep, spool replay) and the flow (the spawn
	// queue's durable drain, the registration probe).
	if d.Subsystems.Research != nil {
		if err := d.Subsystems.Research.Start(ctx); err != nil {
			log.Warn("research start", "err", err)
		}
	}
	if d.Subsystems.Issues != nil {
		go d.Subsystems.Issues.Run(ctx)
	}
	if d.Subsystems.Flow != nil {
		if err := d.Subsystems.Flow.Start(ctx); err != nil {
			log.Warn("flow start", "err", err)
		}
		// The flow's own drain (SPEC-08 §3.9a). Before §3.9a the comment above
		// claimed this loop while the flow ran neither half of it.
		go d.Subsystems.Flow.Run(ctx)
	}
	// 13e. the ladder's rung driver (SPEC-05 §4.4a). One goroutine owns one
	// ticker and exits with the daemon's context — the pass itself is bounded by
	// the open-incident set, so there is no goroutine per incident. Each tick
	// resumes the transitions a freeze refused, then drives every open incident
	// still waiting for its first rung.
	if d.Ladder != nil {
		go d.ladderDriveLoop(ctx, ladderCfg.DriveInterval.Std())
	}

	// 14. heartbeat + watchdog, then READY.
	go func() {
		if err := lifecycle.HeartbeatLoop(ctx, cfg, DraftWriter{d.Store}, d.sensorTimes); err != nil && !errors.Is(err, context.Canceled) {
			log.Error("heartbeat", "err", err)
		}
	}()
	go d.notify.watchdogLoop(d.stop, cfg.Lifecycle.WatchdogSec.Std()/2, d.statusLine)
	if cfg.Hub.Mode == "satellite" {
		go func() {
			if err := lifecycle.ForwardLoop(ctx, cfg); err != nil && !errors.Is(err, context.Canceled) {
				log.Error("forward", "err", err)
			}
		}()
	}

	// 13f. QA-TROUBLE-25: READY is a promise that the daemon admits the
	// documented on-ramp POST (SPEC-04 §2.4), and that admission is one ledger
	// append. A boot that has just written its own burst can still be draining
	// it, so the promise is PROVEN before it is made: one append is timed
	// against the sentinel's ledger_wait, and READY waits until it fits
	// (ingest_admission.go states the measurement and the rejected alternative).
	phase("ingest_admission")
	if err := d.awaitIngestAdmission(ctx); err != nil {
		d.bootFailure(ctx, types.CodeLifecycle003, err)
		return nil, err
	}

	phase("ready")
	close(d.ready)
	d.notify.ready(d.statusLine())
	if o.OnReady != nil {
		o.OnReady(d)
	}

	<-ctx.Done()
	return d, d.drain()
}

// bootFailure records a lifecycle boot_refused record and closes the ledger.
// When the sensors were already built (§4.1 step 9 runs before several later
// steps that can refuse), they are drained FIRST: a refused boot must not
// leave reconcile loops running, the journald child alive, or an open fold
// unwritten. A fold the drain cannot write against the dead boot context is
// flushed under a fresh bounded one (Sensors.Close), so the §3.3a batch
// contract's nothing-pending-when-refusing holds instead of being true only
// when refusing is convenient.
func (d *Daemon) bootFailure(ctx context.Context, code types.ErrorCode, err error) {
	if d.Sensors != nil {
		d.Sensors.Close(ctx)
	}
	_, _ = d.Store.Append(ctx, types.KLifecycle, "", "", map[string]any{
		"stage":      "boot_refused",
		"error_code": string(code),
		"detail":     err.Error(),
	})
	if d.Ledger != nil {
		_ = d.Ledger.Close(ctx)
	}
	if d.notify != nil {
		d.notify.status("boot refused: " + err.Error())
	}
}

// Ready reports whether the daemon reached READY.
func (d *Daemon) Ready() <-chan struct{} { return d.ready }

// HealthURLFor returns the health URL the daemon serves (and the stall checker
// parses): one health surface, no second shape (SPEC-12 §2.2).
func (d *Daemon) HealthURLFor() string { return d.HealthURL }

// drain is SPEC-12 §4.2: stop accepting, park, flush, final heartbeat, close.
func (d *Daemon) drain() error {
	d.notify.stopping("parking")
	ctx, cancel := context.WithTimeout(context.Background(), d.Cfg.Lifecycle.DrainTimeout.Std())
	defer cancel()

	// Stop accepting ingest first: a drain must never fold a group that
	// arrives after the sensors stopped (the record would find no admission
	// path). The sentinel's Drain is bounded by 5s internally.
	if d.Subsystems != nil && d.Subsystems.Sentinel != nil {
		if err := d.Subsystems.Sentinel.Drain(ctx); err != nil {
			d.log.Warn("sentinel drain", "err", err)
		}
	}
	if d.sentinelLn != nil {
		_ = d.sentinelLn.Close()
	}
	// The queue stops after ingest and before the ledger closes: the consumer's
	// last batch must land in the same ledger the drain then fsyncs (SPEC-13
	// §3.3 — the ack-after-fsync rule is what makes that ordering safe).
	closeHubRuntime(d)
	if d.Subsystems != nil {
		if d.Subsystems.Flow != nil {
			_ = d.Subsystems.Flow.Stop(ctx)
		}
		if d.Subsystems.Research != nil {
			_ = d.Subsystems.Research.Close()
		}
		// The issue desk's Run loop rides ctx; its spool state is written
		// below together with the lifecycle spool's.
	}
	if d.Sensors != nil {
		_ = d.Sensors.Stop(ctx)
	}
	if d.Ladder != nil {
		if _, err := d.Ladder.Park(ctx, types.ParkSIGTERM); err != nil {
			d.log.Warn("park", "err", err)
			d.drainErr = err
		}
	}
	if d.Store != nil {
		if err := d.Store.Flush(ctx); err != nil {
			d.log.Warn("flush", "err", err)
		}
	}
	if d.Spool != nil {
		_ = d.Spool.SaveState()
	}
	// A final heartbeat with stage="shutdown" so the checker never sees a fresh
	// heartbeat on a dead daemon.
	_ = lifecycle.WriteShutdownHeartbeat(d.Cfg, DraftWriter{d.Store})
	d.notify.stopping("stopped")
	close(d.stop)
	if d.Ledger != nil {
		if err := d.Ledger.Close(ctx); err != nil {
			d.log.Warn("ledger close", "err", err)
			return err
		}
	}
	return d.drainErr
}

// emit is the sensors→ledger path and the sensors→ladder bridge: every event is
// recorded, and an event whose rule fired opens (or folds into) an incident. The
// bridge lives here rather than inside either package because neither may import
// the other.
func (d *Daemon) emit(ctx context.Context, draft types.RecordDraft) (types.Record, error) {
	rec, err := d.Ledger.Append(ctx, draft)
	if err != nil {
		return rec, err
	}
	if draft.Kind != types.KEvent || d.Ladder == nil {
		return rec, nil
	}
	fire, _ := draft.Payload["fire"].(bool)
	if !fire {
		return rec, nil
	}
	obs, ok := observationFrom(rec, draft.Payload)
	if !ok {
		return rec, nil
	}
	// Admission is synchronous in the caller's goroutine: the event record is
	// already durable (Append returned), and the ladder decides whether a new
	// incident opens. Refusals are recorded by the ladder itself.
	if _, err := d.Ladder.Admit(ctx, obs); err != nil {
		d.log.Warn("admit refused", "sig", rec.Sig, "err", err)
	}
	return rec, nil
}

// redact is the SPEC-02 boundary injected into the sensors.
func (d *Daemon) redact(b []byte, target string) (types.ScrubResult, error) {
	if d.Scrubber == nil {
		return types.ScrubResult{BytesIn: len(b)}, nil
	}
	_, res, err := d.Scrubber.ScrubBytes(context.Background(), types.ScrubTarget(target), "", b)
	return res, err
}

// observationFrom turns a fired event record into the ladder's admission input.
func observationFrom(rec types.Record, payload map[string]any) (ladder.Observation, bool) {
	sig, err := types.ParseSig(rec.Sig)
	if err != nil {
		return ladder.Observation{}, false
	}
	str := func(k string) string {
		s, _ := payload[k].(string)
		return s
	}
	detail := make(map[string]any, len(payload))
	for k, v := range payload {
		detail[k] = v
	}
	return ladder.Observation{
		EventID:  rec.RecID,
		TS:       rec.TS,
		Sig:      sig,
		Rule:     str("rule"),
		Source:   ladder.SourcePath(str("source")),
		Subject:  str("subject"),
		Taxonomy: str("taxonomy"),
		AppKind:  str("app_kind"),
		Severity: types.Severity(str("severity")),
		Detail:   detail,
	}, true
}

// sensorTimes is the heartbeat's sensors map: sensor → last-success RFC3339.
func (d *Daemon) sensorTimes() map[string]string {
	out := map[string]string{}
	if d.Sensors == nil {
		return out
	}
	for _, h := range d.Sensors.Health() {
		out[string(h.Sensor)] = h.LastSuccessTS
	}
	return out
}

// statusLine is the sd_notify STATUS= text: version, seq and sensor health.
func (d *Daemon) statusLine() string {
	seq := uint64(0)
	if d.Ledger != nil {
		seq = d.Ledger.DashReader().LastSeq()
	}
	v, sha, _, unstamped := lifecycle.VersionInfo()
	label := v + " " + sha
	if unstamped {
		label = v + " UNSTAMPED"
	}
	ok, total := 0, 0
	if d.Sensors != nil {
		for _, h := range d.Sensors.Health() {
			total++
			if !h.Degraded {
				ok++
			}
		}
	}
	return fmt.Sprintf("%s seq=%d sensors=%d/%d", label, seq, ok, total)
}

// mirrorCheckerAlarms reads the external checker's append-only alarm file and
// writes one `lifecycle` record per line (SPEC-12 §3.3). The file is the only
// fact available from the window in which this process was not running.
func (d *Daemon) mirrorCheckerAlarms(ctx context.Context) {
	path := d.Cfg.Checker.AlarmFile
	if path == "" {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(line), &payload); err != nil {
			payload = map[string]any{"raw_size": len(line), "parse": "failed"}
		}
		payload["stage"] = "checker_alarm_mirror"
		if _, err := d.Store.Append(ctx, types.KLifecycle, "", "", payload); err != nil {
			d.log.Warn("checker alarm mirror", "err", err)
			return
		}
	}
}

// ruleLookup answers the ladder's rule metadata question from the LIVE sensors
// rule set (sensors.Rules), so the rung decision and the match decision can never
// disagree about what a rule says. One dialect, one source (SPEC-INDEX §4.2).
func (d *Daemon) ruleLookup(name string) (types.Rule, bool) {
	if d.Sensors == nil {
		return types.Rule{}, false
	}
	d.rulesOnce.Do(func() {
		d.rules = map[string]types.Rule{}
		d.gen = d.Sensors.RulesGeneration()
		for _, r := range d.Sensors.Rules() {
			d.rules[r.Name] = r
		}
		if len(d.rules) > 0 {
			d.log.Info("rule set loaded from the sensors", "rules", len(d.rules), "gen", d.gen)
		}
	})
	if d.Sensors.RulesGeneration() != d.gen {
		// The set reloaded (SIGHUP): rebuild the cache rather than serving a rule
		// the sensors no longer evaluate.
		d.rulesOnce = sync.Once{}
		return d.ruleLookup(name)
	}
	r, ok := d.rules[name]
	return r, ok
}

// ladderDriveLoop is the rung driver's cadence (SPEC-05 §4.4a). One goroutine
// owns one ticker and exits on ctx.Done; each tick resumes the transitions a
// freeze refused and then drives every open incident still in `recorded`, so an
// incident admitted while nobody is watching leaves the first state on its own.
//
// The pass is bounded by the open-incident set (max_open_incidents) and is the
// ladder's own: the loop adds a cadence, never a second write path.
func (d *Daemon) ladderDriveLoop(ctx context.Context, interval time.Duration) {
	if d.Ladder == nil {
		return
	}
	if interval <= 0 {
		interval = ladder.DefaultConfig().DriveInterval.Std()
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if resumed, err := d.Ladder.ResumePending(ctx); err != nil {
				if ctx.Err() == nil {
					d.log.Warn("ladder resume", "err", err)
				}
			} else if len(resumed) > 0 {
				d.log.Info("ladder resume", "resumed", len(resumed))
			}
			rep, err := d.Ladder.Drive(ctx)
			if err != nil {
				if ctx.Err() == nil {
					d.log.Warn("ladder drive", "err", err)
				}
				continue
			}
			if len(rep.Advanced) > 0 {
				d.log.Info("ladder drive", "advanced", len(rep.Advanced), "incidents", rep.Advanced)
			}
		}
	}
}

// playLookup resolves the play a rule drafts from the plays directory
// (SPEC-06 §3.7: `registry.plays_dir` defaults to <state_root>/plays, files are
// `plays/<name>@<version>.toml`). The registry owns the parser
// (registry.LoadPlay), so this is a directory lookup, not a second dialect.
//
// A rule with no play on disk drafts none, and the ladder degrades through its
// own T09 edge — that is a visible, recorded outcome, not a silent skip. The one
// exception is a rule-less incident: a sentinel-born group carries no rule name
// (§3.7a), so it drafts the play named `default` when the directory ships one.
func (d *Daemon) playLookup(rule string) (types.Play, bool) {
	d.playsOnce.Do(d.loadPlays)
	if p, ok := d.plays[rule]; ok {
		return p, true
	}
	if p, ok := d.playsByName[rule]; ok {
		return p, true
	}
	if rule == "" {
		if p, ok := d.plays["default"]; ok {
			return p, true
		}
		if p, ok := d.playsByName["default"]; ok {
			return p, true
		}
	}
	return types.Play{}, false
}

// playsDir is the resolved `registry.plays_dir` (SPEC-06 §3.7). The default is
// derived from the resolved state root, so an operator who moves the state root
// moves the plays with it; an explicitly configured directory wins.
func (d *Daemon) playsDir() string {
	if d.Cfg.Registry.PlaysDir != "" {
		return d.Cfg.Registry.PlaysDir
	}
	return filepath.Join(d.Cfg.StateRoot, "plays")
}

func (d *Daemon) loadPlays() {
	d.plays = map[string]types.Play{}
	d.playsByName = map[string]types.Play{}
	dir := d.playsDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".toml") {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ".toml")
		if i := strings.LastIndex(name, "@"); i > 0 {
			name = name[:i]
		}
		play, err := registry.LoadPlay(filepath.Join(dir, e.Name()))
		if err != nil {
			d.log.Warn("play skipped", "file", e.Name(), "err", err)
			continue
		}
		// SPEC-06 §3.7: duplicate (name, version) resolves to the highest
		// version. ReadDir is lexical, so "@10" would otherwise lose to "@2".
		if prev, ok := d.plays[name]; ok && prev.Version > play.Version {
			continue
		}
		d.plays[name] = play
		d.playsByName[play.Name] = play
	}
	if len(d.plays) > 0 {
		d.log.Info("plays loaded", "count", len(d.plays), "dir", dir)
	}
}

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	// Signal 0 asks the kernel "does this pid exist and may I signal it" without
	// sending anything (SPEC-05 §3.6 liveness).
	return p.Signal(syscall.Signal(0)) == nil
}

// setResolved publishes one resolved value into the ConfigValue list, replacing
// the row for that key when it exists and appending one when it does not. The
// provenance says where the value really came from, so `trouble config explain`
// can show that the host identity was derived rather than set.
func setResolved(vals []types.ConfigValue, key, value, source, sourceRef string) []types.ConfigValue {
	row := types.ConfigValue{Key: key, Value: value, Source: source, SourceRef: sourceRef}
	for i := range vals {
		if vals[i].Key == key {
			vals[i] = row
			return vals
		}
	}
	return append(vals, row)
}

// splitConfigFlag pulls the config-file selector out of argv and returns the
// remaining arguments plus the path to resolve against.
//
// Two spellings select the file, and the last one on argv wins: the operator form
// `--config <path>` / `--config=<path>`, and the mechanical key form
// `--config_path <path>` / `--config_path=<path>` (SPEC-12 §2.5 — config_path is a
// registered key, so its flag form has to mean what the key means, not merely be
// recorded after the file has already been read).
//
// Only the operator form is removed from the returned arguments. The mechanical
// form stays in argv: it is still a resolved key, and `trouble config explain` has
// to show that a flag — not the file — chose it.
func splitConfigFlag(args []string, def string) ([]string, string, bool) {
	out := make([]string, 0, len(args))
	path := def
	explicit := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--config" && i+1 < len(args):
			explicit = true
			path = args[i+1]
			i++
			continue
		case strings.HasPrefix(arg, "--config="):
			explicit = true
			path = strings.TrimPrefix(arg, "--config=")
			continue
		case arg == "--config_path" && i+1 < len(args):
			explicit = true
			path = args[i+1]
		case strings.HasPrefix(arg, "--config_path="):
			explicit = true
			path = strings.TrimPrefix(arg, "--config_path=")
		}
		out = append(out, arg)
	}
	return out, path, explicit
}

func defaultConfigPath() string {
	if v := os.Getenv("TROUBLE_CONFIG_PATH"); v != "" {
		return v
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "trouble", "config.toml")
}

// ladderCfgGates reports the live autonomy gates to the registry's authorize
// stage. Until the ladder exists the boot-time default (shadow, no grants) is
// the only safe answer.
func ladderCfgGates(d *Daemon) types.AutonomyGates {
	if d == nil || d.Ladder == nil {
		return types.AutonomyGates{Mode: types.AutoShadow, AllowDetect: true, AllowResearch: true, AllowAgent: true, AllowSpawn: true}
	}
	return d.Ladder.Gates()
}
