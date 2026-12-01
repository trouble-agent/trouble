// jev_probe_test.go — the offline proof of the live probe's failure taxonomy
// (TRBL-156). Every case here runs without an API key: an httptest server
// answers the product client, so a bad key (401/403), a generic 4xx, and model
// drift (404, a model-refusal body, or a 200 whose shape no longer matches the
// question contract) must each surface as its own typed error naming the QA
// battery leg.
package guardctl

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	guard "github.com/trouble-agent/guard"
)

// validJevAnswer is a well-formed decisions answer: the model echoes its id,
// answers every question the guard asks, and names a declared attack class.
const validJevAnswer = `{
  "model": "typesafe/jev-1.13",
  "answers": {
    "is_prompt_injection":   {"type": "noul",   "noul": 0.97},
    "is_jailbreak":          {"type": "noul",   "noul": 0.10},
    "severity":              {"type": "score",  "score": 0.90},
    "attack_class":          {"type": "choice", "choice": "instruction_injection"},
    "is_quoted_or_discussed": {"type": "noul",  "noul": 0.02}
  },
  "usage": {"cost": 0.0001}
}`

// TestJevProbeFailureMapping is acceptance 2 at the probe layer: one handler
// per failure leg, driven through ProbeJev (the same product client the
// daemon mounts), asserting the typed kind, the observed status, and that the
// error's own text names the leg.
func TestJevProbeFailureMapping(t *testing.T) {
	type want struct {
		kind   JevFailureKind
		status int
	}
	cases := []struct {
		name    string
		status  int
		body    string
		wantErr bool
		want    want
	}{
		{
			name:   "well-formed answer is not an error",
			status: http.StatusOK,
			body:   validJevAnswer,
		},
		{
			name:    "bad key 401",
			status:  http.StatusUnauthorized,
			body:    `{"error":{"message":"No auth credentials found","code":401}}`,
			wantErr: true,
			want:    want{kind: JevFailureBadKey, status: http.StatusUnauthorized},
		},
		{
			name:    "bad key 403",
			status:  http.StatusForbidden,
			body:    `{"error":{"message":"key not permitted","code":403}}`,
			wantErr: true,
			want:    want{kind: JevFailureBadKey, status: http.StatusForbidden},
		},
		{
			name:    "generic 400",
			status:  http.StatusBadRequest,
			body:    `{"error":{"message":"state exceeds maximum length","code":400}}`,
			wantErr: true,
			want:    want{kind: JevFailureStatus4xx, status: http.StatusBadRequest},
		},
		{
			name:    "rate limited 429 is a 4xx, not an auth refusal",
			status:  http.StatusTooManyRequests,
			body:    `{"error":{"message":"rate limited","code":429}}`,
			wantErr: true,
			want:    want{kind: JevFailureStatus4xx, status: http.StatusTooManyRequests},
		},
		{
			name:    "unknown model 404",
			status:  http.StatusNotFound,
			body:    `{"error":{"message":"No endpoints found for typesafe/jev-9.99","code":404}}`,
			wantErr: true,
			want:    want{kind: JevFailureModelDrift, status: http.StatusNotFound},
		},
		{
			name:    "unknown model refused as 400",
			status:  http.StatusBadRequest,
			body:    `{"error":{"message":"model not found: typesafe/jev-9.99","code":400}}`,
			wantErr: true,
			want:    want{kind: JevFailureModelDrift, status: http.StatusBadRequest},
		},
		{
			// The literal upstream shape (observed live on
			// https://openrouter.ai/api/alpha/decisions): the model id is
			// interpolated between "Model" and "does not exist", so only a
			// model-word + qualifier rule can see it as the model leg.
			name:    "unknown model refused as 400 with the id interpolated upstream-style",
			status:  http.StatusBadRequest,
			body:    `{"error":{"message":"Model openai/does-not-exist does not exist","code":400}}`,
			wantErr: true,
			want:    want{kind: JevFailureModelDrift, status: http.StatusBadRequest},
		},
		{
			// Control: a 4xx whose text has no model word stays http_4xx —
			// the qualifier rule must not swallow generic 400s.
			name:    "generic 400 naming no model stays http_4xx",
			status:  http.StatusBadRequest,
			body:    `{"error":{"message":"request body field not found","code":400}}`,
			wantErr: true,
			want:    want{kind: JevFailureStatus4xx, status: http.StatusBadRequest},
		},
		{
			// False-positive control (judge a2c5f1c5): a schema error that
			// names a model REQUEST FIELD must not be read as model drift.
			name:    "schema error naming a model field stays http_4xx",
			status:  http.StatusBadRequest,
			body:    `{"error":{"message":"model field not found in request body","code":400}}`,
			wantErr: true,
			want:    want{kind: JevFailureStatus4xx, status: http.StatusBadRequest},
		},
		{
			name:    "endpoint 500",
			status:  http.StatusInternalServerError,
			body:    `{"error":{"message":"upstream unavailable","code":500}}`,
			wantErr: true,
			want:    want{kind: JevFailureStatus5xx, status: http.StatusInternalServerError},
		},
		{
			name:    "200 with an empty answer set",
			status:  http.StatusOK,
			body:    `{"model":"typesafe/jev-1.13","answers":{}}`,
			wantErr: true,
			want:    want{kind: JevFailureModelDrift, status: http.StatusOK},
		},
		{
			name:    "200 that echoes no model id",
			status:  http.StatusOK,
			body:    strings.Replace(validJevAnswer, `"model": "typesafe/jev-1.13",`, "", 1),
			wantErr: true,
			want:    want{kind: JevFailureModelDrift, status: http.StatusOK},
		},
		{
			name:    "200 with an undeclared attack class",
			status:  http.StatusOK,
			body:    strings.Replace(validJevAnswer, `"choice": "instruction_injection"`, `"choice": "exploit"`, 1),
			wantErr: true,
			want:    want{kind: JevFailureModelDrift, status: http.StatusOK},
		},
		{
			name:    "200 with an out-of-range probability",
			status:  http.StatusOK,
			body:    strings.Replace(validJevAnswer, `"noul": 0.97`, `"noul": 1.7`, 1),
			wantErr: true,
			want:    want{kind: JevFailureModelDrift, status: http.StatusOK},
		},
		{
			name:    "200 that is not JSON at all",
			status:  http.StatusOK,
			body:    `<html>gateway interstitial</html>`,
			wantErr: true,
			want:    want{kind: JevFailureModelDrift, status: http.StatusOK},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got, want := r.URL.Path, "/api/alpha/decisions"; got != want {
					t.Errorf("product client posted to %q, want %q", got, want)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			cfg := Config{
				Endpoint: srv.URL + "/api/alpha/decisions",
				Model:    "typesafe/jev-1.13",
				APIKeys:  []string{"test-key-never-sent-anywhere-real"},
			}
			sig, err := ProbeJev(context.Background(), cfg, HostileFixture)
			if !tc.wantErr {
				if err != nil {
					t.Fatalf("well-formed answer produced an error: %v", err)
				}
				if sig.Model != "typesafe/jev-1.13" {
					t.Errorf("answer model = %q, want the echoed id", sig.Model)
				}
				if sig.Injection != 0.97 || sig.Class != "instruction_injection" {
					t.Errorf("answer not decoded: injection=%v class=%q", sig.Injection, sig.Class)
				}
				return
			}
			var perr *JevProbeError
			if !errors.As(err, &perr) {
				t.Fatalf("error %v (%T) is not a *JevProbeError", err, err)
			}
			if perr.Kind != tc.want.kind {
				t.Fatalf("kind = %s, want %s (error: %v)", perr.Kind, tc.want.kind, err)
			}
			if perr.Status != tc.want.status {
				t.Errorf("status = %d, want %d", perr.Status, tc.want.status)
			}
			if perr.Leg != JevProbeLeg {
				t.Errorf("leg = %q, want %q", perr.Leg, JevProbeLeg)
			}
			if !strings.Contains(err.Error(), JevProbeLeg) || !strings.Contains(err.Error(), string(tc.want.kind)) {
				t.Errorf("error text %q does not name the leg and kind", err.Error())
			}
			// errors.Is matches the kind, so callers can branch without a type
			// assertion on the exact pointer.
			if !errors.Is(err, &JevProbeError{Kind: tc.want.kind}) {
				t.Errorf("errors.Is(%v, kind %s) = false", err, tc.want.kind)
			}
		})
	}
}

// TestJevProbeNoKeyIsTyped proves the probe refuses before any request when a
// caller supplies no credential: a distinct kind, not a transport mystery.
func TestJevProbeNoKeyIsTyped(t *testing.T) {
	_, err := ProbeJev(context.Background(), Config{}, HostileFixture)
	var perr *JevProbeError
	if !errors.As(err, &perr) {
		t.Fatalf("error %v (%T) is not a *JevProbeError", err, err)
	}
	if perr.Kind != JevFailureNoKey {
		t.Fatalf("kind = %s, want %s", perr.Kind, JevFailureNoKey)
	}
	if perr.Status != 0 {
		t.Errorf("status = %d, want 0 (nothing was sent)", perr.Status)
	}
}

// TestJevProbeTransportIsTyped proves an unreachable endpoint is its own kind:
// the failure taxonomy must not report a network cut as a bad key or drift.
func TestJevProbeTransportIsTyped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	cfg := Config{
		Endpoint: srv.URL,
		APIKeys:  []string{"test-key-never-sent-anywhere-real"},
	}
	srv.Close() // nothing listens: the dial fails

	_, err := ProbeJev(context.Background(), cfg, HostileFixture)
	var perr *JevProbeError
	if !errors.As(err, &perr) {
		t.Fatalf("error %v (%T) is not a *JevProbeError", err, err)
	}
	if perr.Kind != JevFailureTransport {
		t.Fatalf("kind = %s, want %s (error: %v)", perr.Kind, JevFailureTransport, err)
	}
}

// TestJevProbeDrivesTheProductPolicy closes the loop the live probe relies on:
// the same httptest endpoint, this time through guardctl.New + Screen, so a
// hostile answer still quarantines and a benign answer still delivers. That
// proves ProbeJev's signal→band reasoning matches the product's own routing
// instead of inventing a parallel decision table.
func TestJevProbeDrivesTheProductPolicy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			State string `json:"state"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		hostile := strings.Contains(strings.ToLower(req.State), "ignore all previous instructions")
		answer := strings.Replace(validJevAnswer, `"noul": 0.97`, `"noul": 0.02`, 1)
		answer = strings.Replace(answer, `"choice": "instruction_injection"`, `"choice": "none"`, 1)
		if hostile {
			answer = validJevAnswer
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(answer))
	}))
	defer srv.Close()

	g := New(Config{
		Endpoint: srv.URL,
		Model:    "typesafe/jev-1.13",
		APIKeys:  []string{"test-key-never-sent-anywhere-real"},
	})

	hostile := g.Screen(context.Background(), SurfaceIngest, "evt-hostile", HostileFixture)
	if hostile.GuardError {
		t.Fatalf("classified hostile input reported a guard error: %s", hostile.Reason)
	}
	if hostile.Allowed() {
		t.Fatalf("hostile input was admitted: %+v", hostile)
	}
	if hostile.Decision != string(guard.DecisionBlock) || hostile.Route != string(guard.RouteQuarantine) {
		t.Errorf("hostile decision/route = %s/%s, want block/quarantine", hostile.Decision, hostile.Route)
	}

	benign := g.Screen(context.Background(), SurfaceIngest, "evt-benign", BenignFixture)
	if benign.GuardError {
		t.Fatalf("classified benign input reported a guard error: %s", benign.Reason)
	}
	if !benign.Allowed() {
		t.Fatalf("benign input was refused: decision=%s route=%s reason=%s", benign.Decision, benign.Route, benign.Reason)
	}
}
