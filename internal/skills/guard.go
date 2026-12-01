package skills

// guard.go — TRBL-154, SPEC-04 §3.11a: the guard on actuator surface (c),
// skill accept.
//
// "Accepted" here is the moment an artifact becomes INSTALLED and therefore
// runnable: a pull installing directly, a pending artifact an operator (or the
// per-host policy) approves, and a locally promoted candidate. All three pass
// through this file, so there is exactly one screen between the release
// channel (or the local draft) and a capability on this host.
//
// The judged text is the artifact's own content — the play payload plus the
// skill's identity and provenance — not the index metadata, because the play
// is what a rung executes and its args are where untrusted ledger text ends
// up. A verdict that is not an un-errored `deliver` refuses the accept (the
// artifact stays exactly where it was), files the typed `guard_admission`
// record, and refuses under CodeSkills013 with reason `guard_blocked`.

import (
	"context"
	"fmt"
	"strings"

	"github.com/trouble-agent/trouble/internal/guardctl"
	"github.com/trouble-agent/trouble/internal/types"
)

// guardAcceptContent caps and names the artifact text for one screening: the
// composer keeps the classifier's state inside guardctl.MaxInputBytes, so an
// oversized artifact is refused by the guard's own classification window
// rather than smuggled in a truncated shard.
func guardAcceptContent(name string, version int, provenance types.Provenance, playBytes []byte) string {
	var b strings.Builder
	fmt.Fprintf(&b, "skill: %s@%d\nauthor: %s\nincidents: %s\n\nplay.toml:\n",
		name, version, strings.TrimSpace(provenance.Author), strings.Join(provenance.Incidents, ","))
	b.Write(playBytes)
	out := b.String()
	if len(out) > guardctl.MaxInputBytes {
		out = out[:guardctl.MaxInputBytes] + "\n[guard: screening window truncated]"
	}
	return out
}

// screenAccept is the surface (c) screen every accept path calls. The verdict's
// typed record is written with the artifact's sig when one exists (the release
// channel pulls are sig-keyed); local promotions carry the teaching sig.
func screenAccept(ctx context.Context, d *Deps, store *Store, name string, version int, sig string, provenance types.Provenance, playBytes []byte) error {
	if d == nil || d.Screen == nil || store == nil {
		return nil
	}
	v := d.Screen.Screen(ctx, guardctl.SurfaceSkill, fmt.Sprintf("%s@%d", name, version),
		guardAcceptContent(name, version, provenance, playBytes))
	origin := d.origin()
	origin.Source = "guard"
	if _, werr := guardctl.Emit(ctx, d.Ledger, v, sig, origin, d.Actor); werr != nil {
		// The typed record IS the audit trail: a ledger that cannot take it
		// stops the accept too, loudly — the artifact is not installed.
		return newErr(types.CodeSkills013, ReasonGuardBlocked,
			"%s@%d guard record write failed (%s): %v", name, version, v.PolicyRef, werr)
	}
	if v.Allowed() {
		return nil
	}
	store.recordRefusal(name, version, types.CodeSkills013, ReasonGuardBlocked)
	_ = store.saveIndex()
	return newErr(types.CodeSkills013, ReasonGuardBlocked,
		"%s@%d refused by guard %s (%s)", name, version, v.PolicyRef, v.Reason)
}
