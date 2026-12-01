package sentinel

// guard.go — TRBL-154, SPEC-04 §3.10b: the guard on actuator surface (a),
// envelope ingest -> incident brief derivation.
//
// The on-ramp is where untrusted text enters the loop: an exception message,
// a journal tail, a generic-JSON `extra` blob. Downstream, that same text is
// what a derived incident brief hands an agent with tool access. Screening
// therefore happens inside admitEvent — the single funnel every accepted
// event goes through — AFTER scrub (secrets never leave the host to be
// classified) and BEFORE any event record, group fold or quota accounting. A
// refused event writes no event record and joins no group, so nothing
// downstream can derive a brief from it; the refusal itself is a typed
// `lifecycle` record (stage=guard_admission) that names its policy ref.
//
// The response follows the sentinel's existing 200-level disposal rule
// (sampled/spooled/spool-full): the SDK keeps sending instead of retrying a
// refusal it cannot fix, and the record carries the truth. The counter is
// `guard_blocked_total`; the soft header names the block on the response.

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/trouble-agent/trouble/internal/guardctl"
	"github.com/trouble-agent/trouble/internal/types"
)

// guardScreenText composes the untrusted text the classifier judges for one
// event. Fields are named so the classifier sees the same shape an incident
// brief would present (message, culprit, exception, top frames, tags, extra),
// and the whole composition is capped so the guard's classifier-state window
// is never the thing being measured.
func guardScreenText(ev *rawEvent) string {
	var b strings.Builder
	field := func(name, val string) {
		if val == "" || b.Len() >= guardctl.MaxInputBytes {
			return
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(name)
		b.WriteString(": ")
		b.WriteString(val)
	}
	field("message", ev.Message)
	field("culprit", ev.Culprit)
	field("logger", ev.Logger)
	if ev.ExcClass != "" || ev.ExcValue != "" {
		field("exception", strings.TrimSpace(ev.ExcClass+": "+ev.ExcValue))
	}
	// The stack's own text is evidence, but it is also a place an injection
	// can hide: screen the innermost frames, the ones a brief would quote.
	const maxFrames = 8
	for i := len(ev.Frames) - 1; i >= 0 && len(ev.Frames)-i <= maxFrames; i-- {
		field("frame", ev.Frames[i].ContextLine)
	}
	if len(ev.Tags) > 0 {
		if raw, err := json.Marshal(ev.Tags); err == nil {
			field("tags", string(raw))
		}
	}
	if len(ev.Extra) > 0 {
		if raw, err := json.Marshal(ev.Extra); err == nil {
			field("extra", string(raw))
		}
	}
	out := b.String()
	if len(out) > guardctl.MaxInputBytes {
		out = out[:guardctl.MaxInputBytes] + "\n[guard: screening window truncated]"
	}
	return out
}

// screenForGuard screens one event when the guard is mounted. The verdict's
// typed record is written through the same sink, and with the same
// backpressure mapping, as the event it judges: a ledger that cannot take the
// record is a refusal, never an unrecorded admission.
func (s *Server) screenForGuard(ctx context.Context, ev *rawEvent, sigStr string) (guardctl.Verdict, bool, *Error) {
	if s.cfg.Screen == nil {
		// Guard not mounted (the shipped default, `guard.enabled = false`):
		// the on-ramp behaves exactly as it did before the guard existed.
		return guardctl.Verdict{}, true, nil
	}
	v := s.cfg.Screen.Screen(ctx, guardctl.SurfaceIngest, ev.ID, guardScreenText(ev))
	origin := types.Origin{
		HostID: s.cfg.HostID,
		Source: "guard",
		Route:  string(s.routeTable.resolve(sigStr)),
	}
	if _, err := s.appendRecordDraft(ctx, guardctl.Draft(v, sigStr, origin, s.cfg.Actor)); err != nil {
		return v, false, err
	}
	return v, v.Allowed(), nil
}
