// Package guardctl places the prompt-injection guard (github.com/trouble-agent/guard)
// in front of the loop's actuator surfaces (TRBL-154, SPEC-04 §3.10b).
//
// The guard classifies untrusted text and answers with a ROUTE (deliver |
// review | quarantine), never a bare boolean. This package is the single place
// the route becomes a decision the loop obeys: deliver is the only route that
// lets a mutation proceed. Review and quarantine both stop it — the three
// guarded surfaces have no human review queue, so "a human looks before anyone
// acts" can only mean "nobody acts yet" — and every verdict, allowed or
// refused, is filed as a typed `lifecycle` record that names its policy ref.
//
// Fail-closed is not a default this package invents: the guard's own policy
// carries FailClosed=true, so a classifier that cannot answer (no API key, a
// transport error, a deadline that expired) yields Decision=block with
// `guard_error (fail-closed)` as the reason. The daemon mounts the guard even
// when the key is absent, so "guard unavailable" is a stream of typed refusal
// records on a booted daemon, never a silent bypass and never a boot crash.
package guardctl

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"

	guard "github.com/trouble-agent/guard"
	"github.com/trouble-agent/trouble/internal/types"
)

// Surface is one actuator the guard sits in front of (SPEC-04 §3.10b).
type Surface string

const (
	// SurfaceIngest is (a): envelope ingest -> incident brief derivation.
	// The on-ramp's untrusted text is screened before it can become an event
	// record, a group, or any brief derived downstream.
	SurfaceIngest Surface = "ingest"
	// SurfaceSpawn is (b): the agent spawn brief the flow hands to the
	// scheduler (internal/flow brief assembly, the hot-fix lane's actuator).
	SurfaceSpawn Surface = "spawn"
	// SurfaceSkill is (c): skill accept in internal/skills — the moment a
	// pulled or pending artifact becomes installed and therefore runnable.
	SurfaceSkill Surface = "skill"
)

// Surfaces is the closed set of guarded surfaces, in ledger order.
var Surfaces = []Surface{SurfaceIngest, SurfaceSpawn, SurfaceSkill}

// ModuleVersion is the guard release this daemon screens against (go.mod). It
// is part of every policy ref so a ledger record always names the exact
// classifier+policy artifact that produced it.
const ModuleVersion = "v0.2.0"

// Default budgets. One classification is bounded per surface; a guard that
// cannot answer inside its budget is an unavailable guard and fails closed.
// The ingest budget is sized against the sentinel's `ledger_wait` (2s, the
// backpressure budget SPEC-04 §3.7 pins): screening plus the ledger's own
// append still fits the documented on-ramp response window.
const (
	DefaultIngestBudget = 750 * time.Millisecond
	DefaultSpawnBudget  = 2 * time.Second
	DefaultSkillBudget  = 5 * time.Second
)

// MaxInputBytes caps the composed text one surface hands the classifier. The
// guard's own classifier-state window is 20,000 bytes and normalization
// APPENDS decoded variants, so the cap leaves headroom for the expansion
// instead of letting an oversized payload come back truncated-and-refused.
const MaxInputBytes = 16000

// PolicyIDFor names the guard decision table a surface's verdicts carry. The
// bands are the guard's default ones (block at 0.85, review at 0.50, quoted
// downgrade at 0.80); the id is per surface so two surfaces' records are never
// confused in the ledger.
func PolicyIDFor(s Surface) string { return "trouble-" + string(s) }

// PolicyRef is the surface's ledger-record policy ref: module@version/policy.
// Every guarded surface's record carries exactly this string, so a reader can
// resolve the artifact and the decision table from the record alone.
func PolicyRef(s Surface) string {
	return "github.com/trouble-agent/guard@" + ModuleVersion + "/" + PolicyIDFor(s)
}

// DefaultBudget returns the documented budget for one surface.
func DefaultBudget(s Surface) time.Duration {
	switch s {
	case SurfaceSpawn:
		return DefaultSpawnBudget
	case SurfaceSkill:
		return DefaultSkillBudget
	default:
		return DefaultIngestBudget
	}
}

// Verdict is the typed outcome of one screening. It is what the ledger record
// is built from: the surface, its policy ref, the guard's own decision/route/
// risk vocabulary, the classifier's reason, and whether the classifier errored
// (an unavailable guard, which fails closed) rather than judged.
type Verdict struct {
	Surface     Surface
	PolicyRef   string
	Policy      string
	Decision    string
	Route       string
	RiskLevel   string
	Reason      string
	AttackClass string
	GuardError  bool
	Score       float64
	DurationMS  int64
	BudgetMS    int64
	InputID     string
	InputSHA256 string
}

// Allowed reports whether the mutation may proceed. Only an un-errored
// deliver verdict allows: a review or quarantine route, a block decision, or
// an unavailable classifier all stop it (the caller's enforcement of the
// guard's handling recommendation, SPEC-04 §3.10b).
func (v Verdict) Allowed() bool {
	return v.Decision == string(guard.DecisionAllow) &&
		v.Route == string(guard.RouteDeliver) && !v.GuardError
}

// Payload is the typed ledger record body (kind `lifecycle`,
// `stage=guard_admission`). Every guarded surface writes this same shape, so
// one query answers "what did the guard let through, and on whose authority".
func (v Verdict) Payload() map[string]any {
	return map[string]any{
		"stage":         "guard_admission",
		"surface":       string(v.Surface),
		"policy_ref":    v.PolicyRef,
		"policy":        v.Policy,
		"decision":      v.Decision,
		"route":         v.Route,
		"risk_level":    v.RiskLevel,
		"guard_errored": v.GuardError,
		"reason":        v.Reason,
		"attack_class":  v.AttackClass,
		"score":         v.Score,
		"duration_ms":   v.DurationMS,
		"budget_ms":     v.BudgetMS,
		"input_id":      v.InputID,
		"input_sha256":  v.InputSHA256,
		"admitted":      v.Allowed(),
	}
}

// Screener is the seam every guarded surface calls. It is deliberately narrow:
// one surface, one input id (for the audit trail), the untrusted text. The
// verdict carries everything the caller needs to refuse loudly.
type Screener interface {
	Screen(ctx context.Context, surface Surface, id, content string) Verdict
}

// Func adapts a function to Screener (tests and embedders).
type Func func(ctx context.Context, surface Surface, id, content string) Verdict

// Screen implements Screener.
func (f Func) Screen(ctx context.Context, surface Surface, id, content string) Verdict {
	return f(ctx, surface, id, content)
}

// Config builds a Guard. APIKeys empty is a valid, meaningful configuration:
// the guard is mounted but unavailable, and every surface fails closed.
type Config struct {
	// Endpoint and Model select the decisions endpoint (Jev defaults apply
	// when empty: https://openrouter.ai/api/alpha/decisions, typesafe/jev-1.13).
	Endpoint string
	Model    string
	// APIKeys are tried in order by the Jev classifier. Never logged here.
	APIKeys []string
	// Classifier overrides the Jev classifier (tests, embedders). Nil selects
	// Jev with the fields above.
	Classifier guard.Classifier
	// Budgets bounds ONE classification per surface. Zero or negative entries
	// fall back to DefaultBudget.
	Budgets map[Surface]time.Duration
	// Warnf receives the guard's own configuration warnings. Nil is quiet.
	Warnf func(format string, args ...any)
}

// Guard screens for every surface with one classifier and per-surface policy
// ids. Construct it once at boot; Check is safe for concurrent use through the
// underlying guard (its classifiers are request-scoped HTTP calls).
type Guard struct {
	cfg       Config
	bySurface map[Surface]*guard.Guard
}

// newJevClassifier builds the product Jev classifier from cfg. It is the one
// construction site: the daemon's guard (New) and the QA probe (ProbeJev) must
// resolve the same endpoint/model/key wiring, or a probe could pass while the
// mounted guard fails (TRBL-156).
func newJevClassifier(cfg Config) *guard.JevClassifier {
	return &guard.JevClassifier{
		Endpoint: cfg.Endpoint,
		Model:    cfg.Model,
		APIKeys:  cfg.APIKeys,
	}
}

// New builds the guard. It performs no I/O: a missing key is discovered by the
// classifier on the first call and fails closed there, which is what lets the
// daemon boot and keep refusing loudly instead of crashing.
func New(cfg Config) *Guard {
	if cfg.Classifier == nil {
		cfg.Classifier = newJevClassifier(cfg)
	}
	g := &Guard{cfg: cfg, bySurface: map[Surface]*guard.Guard{}}
	for _, s := range Surfaces {
		pol := guard.DefaultPolicy()
		pol.ID = PolicyIDFor(s)
		// The stance is restated, not inherited by accident: an unavailable
		// classifier blocks on every actuator surface.
		pol.FailClosed = true
		g.bySurface[s] = &guard.Guard{
			Classifier:  cfg.Classifier,
			Policy:      pol,
			Normalizers: guard.DefaultNormalizers(),
			Warnf:       cfg.Warnf,
		}
	}
	return g
}

func (g *Guard) budgetFor(s Surface) time.Duration {
	if b, ok := g.cfg.Budgets[s]; ok && b > 0 {
		return b
	}
	return DefaultBudget(s)
}

// Screen classifies one untrusted input for one surface. The context deadline
// is the surface's budget: a guard that has not answered by then is an
// unavailable guard and the verdict fails closed.
func (g *Guard) Screen(ctx context.Context, surface Surface, id, content string) Verdict {
	gg := g.bySurface[surface]
	if gg == nil {
		// A surface outside the closed set still fails closed rather than
		// slipping through unscreened; the ingest policy is the fallback.
		gg = g.bySurface[SurfaceIngest]
	}
	budget := g.budgetFor(surface)
	bctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	res := gg.Check(bctx, guard.Input{
		ID:      id,
		Source:  "trouble-" + string(surface),
		Channel: "troubled",
		Content: content,
	})
	return verdictOf(surface, id, content, res, budget)
}

func verdictOf(surface Surface, id, content string, res guard.Result, budget time.Duration) Verdict {
	return Verdict{
		Surface:     surface,
		PolicyRef:   PolicyRef(surface),
		Policy:      res.Policy,
		Decision:    string(res.Decision),
		Route:       string(res.Route),
		RiskLevel:   string(res.RiskLevel),
		Reason:      res.Reason,
		AttackClass: res.AttackClass,
		GuardError:  res.Errored,
		Score:       res.Score,
		DurationMS:  res.DurationMs,
		BudgetMS:    budget.Milliseconds(),
		InputID:     id,
		InputSHA256: sha256Hex(content),
	}
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// Writer is the SPEC-01 append port every surface's own ledger seam already
// satisfies (sentinel's sink, the flow's recorder, the skills writer).
type Writer interface {
	Append(ctx context.Context, d types.RecordDraft) (types.Record, error)
}

// Draft builds the typed lifecycle record one surface files for a verdict.
func Draft(v Verdict, sig string, origin types.Origin, actor types.Actor) types.RecordDraft {
	return types.RecordDraft{
		Kind:    types.KLifecycle,
		Sig:     sig,
		Origin:  origin,
		Actor:   actor,
		Payload: v.Payload(),
	}
}

// Emit files the verdict's typed record. A nil writer is a no-op (a surface
// with no ledger at all still refuses on the verdict itself).
func Emit(ctx context.Context, w Writer, v Verdict, sig string, origin types.Origin, actor types.Actor) (types.Record, error) {
	if w == nil {
		return types.Record{}, nil
	}
	return w.Append(ctx, Draft(v, sig, origin, actor))
}
