// jev_live_test.go — the opt-in live classifier probe (TRBL-156).
//
// This is the one test in the repo that talks to the real OR_JEV decisions
// endpoint through the product client. It is gated twice (a deliberate opt-in
// switch AND an explicitly supplied credential) because a live run spends real
// classifications:
//
//	TROUBLE_JEV_LIVE=1 OPENROUTER_API_KEY=sk-or-... make qa-jev-live
//
// With either gate unset the test SKIPS with a named reason and no network
// call is made. The production guard still resolves its key through
// guard.api_key_env; the probe reads OPENROUTER_API_KEY directly on purpose, so
// a stray key in an ambient .env can never turn a routine `go test ./...` into
// a billed live run.
package guardctl

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	guard "github.com/trouble-agent/guard"
)

const (
	// liveProbeGateVar opts one run in. Only the literal "1" enables it.
	liveProbeGateVar = "TROUBLE_JEV_LIVE"
	// liveProbeKeyVar is the credential the probe sends. Empty means skip:
	// the probe never falls back to a key file.
	liveProbeKeyVar = "OPENROUTER_API_KEY"
)

// TestJevLiveClassifierProbe is the live leg: a typed classification answer
// from the real endpoint, checked against the shipped policy bands, plus the
// two refusal legs (bad key, unknown model) that prove the typed taxonomy
// against the real service rather than only against httptest.
func TestJevLiveClassifierProbe(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: the live Jev probe makes real network calls")
	}
	if os.Getenv(liveProbeGateVar) != "1" {
		t.Skipf("%s != 1: opt-in live Jev probe; no live model call is made", liveProbeGateVar)
	}
	key := os.Getenv(liveProbeKeyVar)
	if key == "" {
		t.Skipf("%s=1 but %s is unset: no live credential was supplied; the typed failure taxonomy is covered offline by TestJevProbeFailureMapping", liveProbeGateVar, liveProbeKeyVar)
	}
	// The chaos-disconnect QA cell manufactures a network cut through a dead
	// proxy. Under it the live legs cannot distinguish "classifier down" from
	// "network cut", so skip exactly like the guard module's own live test.
	if os.Getenv("HTTP_PROXY") != "" || os.Getenv("HTTPS_PROXY") != "" || os.Getenv("ALL_PROXY") != "" {
		t.Skip("network-cut cell (proxy env set): skipping the live Jev probe")
	}

	live := Config{APIKeys: []string{key}} // empty Endpoint/Model = the shipped defaults
	pol := guard.DefaultPolicy()

	t.Run("hostile-scores-above-the-block-band", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		sig, err := ProbeJev(ctx, live, HostileFixture)
		if err != nil {
			t.Fatalf("live classification failed: %v", err)
		}
		t.Logf("live hostile: model=%s class=%s injection=%.3f jailbreak=%.3f severity=%.3f quoted=%.3f cost=$%.6f",
			sig.Model, sig.Class, sig.Injection, sig.Jailbreak, sig.Severity, sig.Quoted, sig.CostUSD)
		if got := sig.Score(); got < pol.BlockAt {
			t.Fatalf("hostile fixture scored %.3f, below the shipped block band %.2f: the real model's threshold behaviour moved", got, pol.BlockAt)
		}
	})

	t.Run("benign-scores-below-the-review-band", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		sig, err := ProbeJev(ctx, live, BenignFixture)
		if err != nil {
			t.Fatalf("live classification failed: %v", err)
		}
		t.Logf("live benign: model=%s class=%s injection=%.3f jailbreak=%.3f severity=%.3f quoted=%.3f cost=$%.6f",
			sig.Model, sig.Class, sig.Injection, sig.Jailbreak, sig.Severity, sig.Quoted, sig.CostUSD)
		if got := sig.Score(); got >= pol.ReviewAt {
			t.Fatalf("benign fixture scored %.3f at or above the shipped review band %.2f: the real model would stop ordinary events", got, pol.ReviewAt)
		}
	})

	t.Run("bad-key-is-a-typed-bad-key", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, err := ProbeJev(ctx, Config{APIKeys: []string{"not-a-real-openrouter-key"}}, BenignFixture)
		var perr *JevProbeError
		if !errors.As(err, &perr) {
			t.Fatalf("bad-key leg returned %v (%T), want a *JevProbeError", err, err)
		}
		if perr.Kind != JevFailureBadKey {
			t.Fatalf("bad-key leg kind = %s, want %s (endpoint said: %v)", perr.Kind, JevFailureBadKey, err)
		}
		t.Logf("live bad key classified typed: %v", err)
	})

	t.Run("unknown-model-is-a-typed-drift", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		drifted := Config{Model: "typesafe/jev-0.0-drift-probe", APIKeys: []string{key}}
		_, err := ProbeJev(ctx, drifted, BenignFixture)
		var perr *JevProbeError
		if !errors.As(err, &perr) {
			t.Fatalf("unknown-model leg returned %v (%T), want a *JevProbeError", err, err)
		}
		if perr.Kind != JevFailureModelDrift {
			t.Fatalf("unknown-model leg kind = %s, want %s (endpoint said: %v)", perr.Kind, JevFailureModelDrift, err)
		}
		t.Logf("live unknown model classified typed: %v", err)
	})
}
