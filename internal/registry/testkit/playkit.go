// playkit.go is the play-level form of the conformance harness (SPEC-06 §2.4,
// amendment TRBL-153). The module testkit proves the obligations for MODULES
// (§7, AC-23); playkit proves them for PLAYS — the catalog entries the autonomy
// loop will actually run.
//
// A play passes here when it satisfies, over a hermetic sandbox built from the
// real shipped module set:
//
//  0. schema: the play loads through registry.LoadPlay, its catalog metadata is
//     present (trigger_class + verify_probe, §3.7b) and well formed, and every
//     task's literal args satisfy the module schema the way the registry's
//     validate stage would.
//  1. check-vs-apply equivalence: a check-mode run mutates nothing; the change
//     each task predicted is exactly what the apply run applied (convergent
//     tasks: entry-set equality; once-class tasks: the event must be predicted
//     and executed — its applied entry is the post-state, per §3.9, never a
//     convergent promise); and a re-check of the remediated sandbox predicts
//     nothing a convergent task would still owe.
//  2. idempotency: replaying the play for the SAME incident is a no-op, and
//     re-firing it through a FRESH incident against an already-remediated
//     sandbox is a no-op too — a once-class task must be state-guarded (a
//     when: on a register or on the drift itself), so a re-fired rule cannot
//     repeat a side effect the host is already in.
//
// The sandbox is real machinery, not a mock of it: the six-stage call contract
// runs over fakebus (systemd + polkit), real files under a temp root and
// EnsureBySig flow stores, so the obligations are behavioral, exactly as §2.4
// demands of the module testkit. The negative control of §7a is the proof the
// harness does not quietly pass a broken play: a play whose once-class task
// carries no state guard fails obligation 2 on the re-fire.
package testkit

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/trouble-agent/trouble/internal/registry"
	"github.com/trouble-agent/trouble/internal/registry/testkit/fakebus"
	"github.com/trouble-agent/trouble/internal/registry/validate"
	"github.com/trouble-agent/trouble/internal/types"
)

// PlayFixture tells playkit how to exercise one catalog play: the file and the
// seed content of the literal paths the play names. A catalog play names
// real-looking paths; the sandbox roots them under a temp dir and seeds them.
type PlayFixture struct {
	// Path is the play TOML file.
	Path string
	// Seed maps a play's literal path to the baseline content written under
	// the sandbox root. A file config.get/config.set reads must be seeded; a
	// key a play guards on is seeded with the DRIFTED value.
	Seed map[string]string
}

// PlayViolation is one conformance failure of a play: the obligation that
// failed and the TROUBLE-REGISTRY-013 error describing it.
type PlayViolation struct {
	Obligation string // "schema" | "metadata" | "check-vs-apply" | "idempotency"
	Err        error
}

// PlayConformance runs the play obligations over one fixture and returns every
// violation as a TROUBLE-REGISTRY-013 error. An empty slice is a pass. The
// caller decides what a violation means: the shipped catalog test fails the
// suite on one; the negative-control test asserts that one EXISTS.
func PlayConformance(t *testing.T, f PlayFixture) []PlayViolation {
	t.Helper()
	var out []PlayViolation
	add := func(obligation string, err error) {
		if err != nil {
			out = append(out, PlayViolation{Obligation: obligation, Err: err})
		}
	}

	p, err := registry.LoadPlay(f.Path)
	if err != nil {
		add("schema", failure("%s must load through registry.LoadPlay: %v", f.Path, err))
		return out
	}

	// Catalog metadata: a catalog play names its trigger signature class and
	// its verification probe (§3.7b). LoadPlay has already refused a
	// malformed trigger_class and a probe that does not name a shipped module.
	if p.TriggerClass == "" || p.VerifyProbe == "" {
		add("metadata", failure(
			"play %s: a catalog play must name its trigger signature class (trigger_class) and its verification probe (verify_probe), got trigger_class=%q verify_probe=%q",
			p.Name, p.TriggerClass, p.VerifyProbe))
	}

	// Schema, per task: the play's literal args must satisfy the module schema
	// exactly as the registry's validate stage would require them (§2.4
	// obligation 3 lifted to the play's own args).
	schemas := map[string]map[string]any{}
	for _, d := range registry.ShippedDescriptors() {
		schemas[d.Name] = d.Schema
	}
	for _, task := range p.Tasks {
		schema, ok := schemas[task.Tool]
		if !ok {
			add("schema", failure("play %s: task %s names unknown tool %q", p.Name, task.Name, task.Tool))
			continue
		}
		norm, nerr := validate.Normalize(task.Args)
		if nerr != nil {
			add("schema", failure("play %s: task %s args are not JSON-representable: %v", p.Name, task.Name, nerr))
			continue
		}
		if verr := validate.Args(schema, norm); verr != nil {
			add("schema", failure("play %s: task %s args do not satisfy %s's schema: %v (malformed args are refused with %s before any task runs)",
				p.Name, task.Name, task.Tool, verr, types.CodeRegistry002))
		}
	}

	out = append(out, playObligations(t, p, f)...)
	return out
}

// playObligations runs check-vs-apply equivalence and idempotency, each over
// its own fresh sandboxes (obligations that mutate state must not share a
// baseline; the module testkit's own rule).
func playObligations(t *testing.T, p types.Play, f PlayFixture) []PlayViolation {
	var out []PlayViolation
	add := func(obligation string, err error) {
		if err != nil {
			out = append(out, PlayViolation{Obligation: obligation, Err: err})
		}
	}
	incOne := "inc_playkit_check"

	// ---- check-vs-apply equivalence ----
	{
		checkSandbox, cleanup := newPlaySandbox(t, p, f)
		defer cleanup()
		before := checkSandbox.snapshot()
		if _, err := checkSandbox.RunPlay(types.ModeCheck, incOne); err != nil {
			add("check-vs-apply", failure("play %s: the check run failed: %v", p.Name, err))
		}
		if after := checkSandbox.snapshot(); after != before {
			add("check-vs-apply", failure("play %s: the check run mutated the sandbox: a check_mode play run must be an observation only", p.Name))
		}
		predicted := checkSandbox.recordedCalls()

		applySandbox, cleanupApply := newPlaySandbox(t, p, f)
		defer cleanupApply()
		if _, err := applySandbox.RunPlay(types.ModeApply, incOne); err != nil {
			add("check-vs-apply", failure("play %s: the apply run failed: %v", p.Name, err))
		}
		applied := applySandbox.recordedOutcomes()
		if err := compareTasks(p, predicted, applied); err != nil {
			add("check-vs-apply", err)
		}
		// A re-check of the remediated sandbox must leave nothing a
		// convergent task would still owe. Once-class tasks may still report
		// their event: §3.9 spells the applied entry of a once module as the
		// post-state, not a convergent promise, so they are exempt here.
		if _, err := applySandbox.RunPlay(types.ModeCheck, incOne); err != nil {
			add("check-vs-apply", failure("play %s: the re-check run failed: %v", p.Name, err))
		}
		if err := applySandbox.recheckSettles(p); err != nil {
			add("check-vs-apply", err)
		}
	}

	// ---- idempotency ----
	{
		idem, cleanup := newPlaySandbox(t, p, f)
		defer cleanup()
		base := "inc_playkit_idem"
		if _, err := idem.RunPlay(types.ModeApply, base); err != nil {
			add("idempotency", failure("play %s: the first apply failed: %v", p.Name, err))
		}
		m1 := idem.snapshot()
		if _, err := idem.RunPlay(types.ModeApply, base); err != nil {
			add("idempotency", failure("play %s: the same-incident replay failed: %v", p.Name, err))
		}
		m2 := idem.snapshot()
		if m2 != m1 {
			add("idempotency", failure("play %s: a same-incident replay must change nothing:\n  first:  %s\n  replay: %s", p.Name, m1, m2))
		}
		if _, err := idem.RunPlay(types.ModeApply, base+"-refired"); err != nil {
			add("idempotency", failure("play %s: the re-fired run failed: %v", p.Name, err))
		}
		m3 := idem.snapshot()
		if m3 != m2 {
			add("idempotency", failure(
				"play %s: a re-fired play must not repeat a side effect the host is already in — a once-class task needs a state guard (a when: on a register or on the drift itself):\n  after first: %s\n  after refire: %s",
				p.Name, m2, m3))
		}
	}
	return out
}

// taskKey is the ledger-side identity of one task call: the module and its
// canonical args. The scrubbed args of a record are the JSON of the normalized
// args (encoding/json sorts map keys), so the play task's own args marshal to
// the same key.
func taskKey(module string, args map[string]any) string {
	b, err := json.Marshal(args)
	if err != nil {
		return module + "|<unmarshalable>"
	}
	return module + "|" + string(b)
}

// recordedCall is one reached task's call, lifted from the ledger.
type recordedCall struct {
	module string
	// checkDiff is the dry run the registry ran for this call (§2.3 stage 3).
	checkDiff      *types.Diff
	applied        *types.Result
	appliedChanged bool
	entries        []types.DiffEntry
}

func (r recordedCall) wouldChange() bool { return r.checkDiff != nil && !r.checkDiff.Empty }

// compareTasks pairs the check run's predictions with the apply run's outcomes
// per play task (§2.4 obligation 2 lifted to the play) and asserts it.
func compareTasks(p types.Play, predicted, applied map[string][]recordedCall) error {
	for _, task := range p.Tasks {
		key := taskKey(task.Tool, task.Args)
		pred, app := predicted[key], applied[key]
		if len(pred) != len(app) {
			return failure(
				"play %s: task %s: the check run reached it %d time(s) but the apply run %d — the two runs must traverse the same task set against the same seed",
				p.Name, task.Name, len(pred), len(app))
		}
		if len(pred) == 0 {
			continue // a guard skipped the task in both runs
		}
		kind := idempotencyOf(task.Tool)
		for i := range pred {
			switch kind {
			case types.IdemOnce:
				if !pred[i].wouldChange() {
					return failure("play %s: task %s: the check run predicted nothing for the once-class event %s",
						p.Name, task.Name, task.Tool)
				}
				if !app[i].appliedChanged {
					return failure("play %s: task %s: the apply run did not execute the once-class event %s",
						p.Name, task.Name, task.Tool)
				}
			default:
				if diff := diffEntrySets(normalizeEntries(pred[i].checkDiff.Entries), normalizeEntries(app[i].entries)); diff != "" {
					return failure("play %s: task %s: Check predicted a different change set than Apply reported: %s",
						p.Name, task.Name, diff)
				}
			}
		}
	}
	// A recorded call that pairs with no play task is a fixture failure: the
	// sandbox must have run exactly what the play names.
	for key := range predicted {
		if _, ok := applied[key]; !ok && !inPlay(p, key) {
			return failure("play %s: the check run recorded %q, which pairs with no play task", p.Name, key)
		}
	}
	for key := range applied {
		if _, ok := predicted[key]; !ok && !inPlay(p, key) {
			return failure("play %s: the apply run recorded %q, which pairs with no play task", p.Name, key)
		}
	}
	return nil
}

// inPlay reports whether a recorded module belongs to the play at all.
func inPlay(p types.Play, key string) bool {
	for _, task := range p.Tasks {
		if strings.HasPrefix(key, task.Tool+"|") {
			return true
		}
	}
	return false
}

// idempotencyOf resolves a tool's idempotency class from the shipped
// descriptors; an unknown tool cannot be named by a loaded play.
func idempotencyOf(tool string) types.IdempotencyClass {
	for _, d := range registry.ShippedDescriptors() {
		if d.Name == tool {
			return d.Idempotency
		}
	}
	return types.IdemConvergent
}

// ---------------------------------------------------------------------------
// the sandbox
// ---------------------------------------------------------------------------

// playSandbox is one hermetic world: a seeded temp root holding the literal
// paths the play names, a fakebus speaking systemd and polkit for the units the
// play names, EnsureBySig flow stores, and a registry built from the real
// shipped module set over the real six-stage contract.
type playSandbox struct {
	root string
	bus  *fakebus.Bus
	reg  *registry.Registry
	flow *flowCounter
	led  *playLedger
	play types.Play // the bound play: paths re-rooted into the sandbox
}

// playLedger is the recording ledger playkit needs: it mints ids the way
// internal/ledger does and keeps every record in order.
type playLedger struct {
	mu   sync.Mutex
	seq  int
	recs []types.Record
}

func (l *playLedger) append(rec types.Record) (types.Record, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seq++
	rec.Seq = uint64(l.seq)
	rec.RecID = types.NewID(types.PEv)
	rec.TS = types.FormatUTC(time.Now())
	rec.SchemaVersion = 1
	l.recs = append(l.recs, rec)
	return rec, nil
}

func (l *playLedger) records() []types.Record {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]types.Record{}, l.recs...)
}

// scrubPassthrough is the scrub seam the sandbox needs: args are never
// persisted raw (SPEC-02), and the sandbox scrubs to the same bytes it got —
// the catalog plays carry no secrets, so the JSON round trip is a no-op that
// keeps the ledger's payload shape.
func scrubPassthrough(target string, in []byte) (types.ScrubResult, error) {
	return types.ScrubResult{Value: jsonBytes(in), BytesIn: len(in), Redactions: 0}, nil
}

func jsonBytes(in []byte) []byte {
	var v any
	if err := json.Unmarshal(in, &v); err != nil {
		return in
	}
	out, err := json.Marshal(v)
	if err != nil {
		return in
	}
	return out
}

// flowCounter is the EnsureBySig flow driver the flow modules wire to: an
// issue/task is Created=true once per sig and folded into the existing record
// after that (§3.9 convergent), a dry run never stores, and a comment is an
// event.
type flowCounter struct {
	mu        sync.Mutex
	issues    map[string]string
	tasks     map[string]string
	issuesNew int
	tasksNew  int
	comments  int
}

func newFlowCounter() *flowCounter {
	return &flowCounter{issues: map[string]string{}, tasks: map[string]string{}}
}

func (f *flowCounter) fileIssue(ctx context.Context, in map[string]any) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	sig, _ := in["sig"].(string)
	id := f.issues[sig]
	if id == "" {
		if b, _ := in["dry_run"].(bool); !b {
			f.issuesNew++
			id = fmt.Sprintf("issue-%d", f.issuesNew)
			f.issues[sig] = id
		}
	}
	if id != "" {
		return map[string]any{"created": false, "external_id": id, "state": "open"}, nil
	}
	return map[string]any{"created": true, "external_id": "issue-pending", "state": "open"}, nil
}

func (f *flowCounter) createTask(ctx context.Context, in map[string]any) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	sig, _ := in["sig"].(string)
	id := f.tasks[sig]
	if id == "" {
		if b, _ := in["dry_run"].(bool); !b {
			f.tasksNew++
			id = fmt.Sprintf("task-%d", f.tasksNew)
			f.tasks[sig] = id
		}
	}
	if id != "" {
		return map[string]any{"created": false, "external_id": id, "state": "open"}, nil
	}
	return map[string]any{"created": true, "external_id": "task-pending", "state": "open"}, nil
}

func (f *flowCounter) comment(ctx context.Context, in map[string]any) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if b, _ := in["dry_run"].(bool); b {
		return map[string]any{"created": false, "appended": false}, nil
	}
	f.comments++
	return map[string]any{"appended": true, "external_id": fmt.Sprintf("comment-%d", f.comments)}, nil
}

// counts is the flow part of the sandbox's mutation snapshot.
func (f *flowCounter) counts() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return fmt.Sprintf("issues=%d tasks=%d comments=%d", f.issuesNew, f.tasksNew, f.comments)
}

// newPlaySandbox builds the sandbox for one play: the units the play names are
// registered on the fake manager, the seeded paths are written under the temp
// root, and the play's absolute paths are re-rooted into the sandbox (the
// binding is a test fixture; the shipped play keeps its own literals).
func newPlaySandbox(t *testing.T, p types.Play, f PlayFixture) (*playSandbox, func()) {
	t.Helper()
	root := t.TempDir()
	units := unitsOf(p)
	bus := fakebus.StartBus(t, units...)
	play := bindPlay(p, root)
	for path, content := range f.Seed {
		dst := filepath.Join(root, strings.TrimPrefix(path, "/"))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatalf("playkit: seed %s: %v", path, err)
		}
		if err := os.WriteFile(dst, []byte(content), 0o644); err != nil {
			t.Fatalf("playkit: seed %s: %v", path, err)
		}
	}
	flow := newFlowCounter()
	led := &playLedger{}
	deps := registry.RegistryDeps{
		Append:      led.append,
		Scrub:       scrubPassthrough,
		Gates:       func() types.AutonomyGates { return types.AutonomyGates{Mode: types.AutoFull} },
		FileIssue:   flow.fileIssue,
		CreateTask:  flow.createTask,
		Comment:     flow.comment,
		DbusAddress: bus.Address(),
		Now:         time.Now,
		Actor:       types.Actor{Kind: types.ActorDaemon, ID: "playkit", Version: "test"},
		Config: []types.ConfigValue{
			{Key: "registry.service_units", Value: units, Source: "default", SourceRef: "builtin"},
			{Key: "file.allow_roots", Value: []string{root}, Source: "default", SourceRef: "builtin"},
		},
	}
	reg, err := registry.NewWith(deps, registry.ShippedModules())
	if err != nil {
		t.Fatalf("playkit: the shipped module set must register: %v", err)
	}
	// Capability through the REAL probe path: fakebus answers CheckAuthorization
	// with authorized=true, so PolicyCheck records its reserved audit subject
	// and marks the host capable (SPEC-06 §4.4).
	if _, err := reg.PolicyCheck(context.Background()); err != nil {
		t.Fatalf("playkit: the capability probe must succeed on the fake bus: %v", err)
	}
	return &playSandbox{root: root, bus: bus, reg: reg, flow: flow, led: led, play: play},
		func() { bus.Close() }
}

// unitsOf lists the units the play's service.* tasks name.
func unitsOf(p types.Play) []string {
	seen := map[string]bool{}
	var out []string
	for _, task := range p.Tasks {
		if !strings.HasPrefix(task.Tool, "service.") {
			continue
		}
		if u, ok := task.Args["unit"].(string); ok && u != "" && !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	return out
}

// bindPlay re-roots the play's absolute path args into the sandbox root.
func bindPlay(p types.Play, root string) types.Play {
	out := p
	out.Tasks = append([]types.PlayTask{}, p.Tasks...)
	for i, task := range out.Tasks {
		args := make(map[string]any, len(task.Args))
		for k, v := range task.Args {
			args[k] = reRoot(v, root)
		}
		out.Tasks[i].Args = args
	}
	return out
}

func reRoot(v any, root string) any {
	switch t := v.(type) {
	case string:
		if filepath.IsAbs(t) {
			return filepath.Join(root, strings.TrimPrefix(t, "/"))
		}
		return t
	case []any:
		out := make([]any, 0, len(t))
		for _, item := range t {
			out = append(out, reRoot(item, root))
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, item := range t {
			out[k] = reRoot(item, root)
		}
		return out
	}
	return v
}

// RunPlay runs the bound play once with one incident id, under the grants the
// shipped module set requires (full autonomy with an explicit grant per module:
// the PONR rule of §3.3 accepts the module name itself, never a scope wildcard).
func (s *playSandbox) RunPlay(mode, inc string) (types.PlayRun, error) {
	actor := types.Actor{Kind: types.ActorDaemon, ID: "playkit", Version: "test"}
	base := types.ToolCallRequest{
		Mode:   mode,
		Inc:    inc,
		Sig:    "sentinel:sha256v1:playkit",
		Rule:   "playkit-rule",
		Grants: allGrants(),
		Source: "playkit",
		Actor:  actor,
	}
	return s.reg.RunPlay(context.Background(), s.play, base)
}

func allGrants() []string {
	mods := registry.ShippedDescriptors()
	out := make([]string, 0, 2*len(mods))
	for _, d := range mods {
		out = append(out, d.Name, "scope:"+d.Scopes[0])
	}
	return out
}

// taskCalls lifts the ledger's tool_call records into per-task calls keyed by
// module+args.
func (s *playSandbox) taskCalls(filter func(payload map[string]any) bool) map[string][]recordedCall {
	out := map[string][]recordedCall{}
	for _, rec := range s.led.records() {
		if rec.Kind != types.KToolCall {
			continue
		}
		payload := rec.Payload
		module, _ := payload["module"].(string)
		if module == "" || module == registry.CapabilityProbeModule {
			continue
		}
		if !filter(payload) {
			continue
		}
		call := recordedCall{}
		if d, ok := payload["check_diff"].(*types.Diff); ok {
			call.checkDiff = d
		}
		if res, ok := payload["result"].(*types.Result); ok {
			call.applied = res
			call.appliedChanged = res.Changed
			call.entries = res.Applied
		}
		args := "<none>"
		if raw, ok := payload["args"].([]byte); ok {
			args = string(raw)
		}
		key := module + "|" + args
		out[key] = append(out[key], call)
	}
	return out
}

// recordedCalls is the check run's per-task dry runs.
func (s *playSandbox) recordedCalls() map[string][]recordedCall {
	return s.taskCalls(func(payload map[string]any) bool {
		mode, _ := payload["mode"].(string)
		return mode == types.ModeCheck
	})
}

// recordedOutcomes is the apply run's per-task outcomes (the records that
// carry a Result; the intent append has none).
func (s *playSandbox) recordedOutcomes() map[string][]recordedCall {
	return s.taskCalls(func(payload map[string]any) bool {
		mode, _ := payload["mode"].(string)
		return mode == types.ModeApply && payload["result"] != nil
	})
}

// recheckSettles asserts the post-apply re-check: every non-once call's diff is
// empty — nothing left for a convergent task to settle.
func (s *playSandbox) recheckSettles(p types.Play) error {
	for _, rec := range s.led.records() {
		if rec.Kind != types.KToolCall {
			continue
		}
		payload := rec.Payload
		module, _ := payload["module"].(string)
		if module == "" || module == registry.CapabilityProbeModule {
			continue
		}
		mode, _ := payload["mode"].(string)
		if mode != types.ModeCheck || idempotencyOf(module) == types.IdemOnce {
			continue
		}
		if d, ok := payload["check_diff"].(*types.Diff); ok && d != nil && !d.Empty {
			return failure(
				"play %s: after the apply, the re-check still predicts a change for %s (%s): the play does not settle",
				p.Name, module, strings.Join(entryPaths(d.Entries), ", "))
		}
	}
	return nil
}

func entryPaths(entries []types.DiffEntry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Path)
	}
	return out
}

// snapshot is the sandbox's mutation observation, in one comparable string:
// every file under the root (path, size, sha256), the systemd verb counts and
// the flow outlet counts.
func (s *playSandbox) snapshot() string {
	var b strings.Builder
	var walk func(dir string)
	walk = func(dir string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, e := range entries {
			full := filepath.Join(dir, e.Name())
			rel, _ := filepath.Rel(s.root, full)
			if e.IsDir() {
				b.WriteString(rel)
				b.WriteString("/\n")
				walk(full)
				continue
			}
			raw, rerr := os.ReadFile(full)
			sum := "unreadable"
			if rerr == nil {
				sum = fmt.Sprintf("%x", sha256.Sum256(raw))
			}
			fmt.Fprintf(&b, "%s %d %s\n", rel, len(raw), sum)
		}
	}
	walk(s.root)
	fmt.Fprintf(&b, "%d%s%d%s", s.bus.Calls("RestartUnit"), restartSep, s.bus.Calls("ReloadUnit"), restartSep)
	b.WriteString(s.flow.counts())
	return b.String()
}

// restartSep separates the verb counts inside a snapshot string.
const restartSep = "\x00"
