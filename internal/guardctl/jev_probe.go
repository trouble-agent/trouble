// jev_probe.go — the opt-in live Jev classifier probe (TRBL-156).
//
// Every other guard test answers through a deterministic stub classifier
// (guard_test.go), which is exactly what those tests want: they measure the
// caller's enforcement of a ROUTE, not a model's mood. The cost of that choice
// is that nothing in the repo would notice a live-key misconfiguration, a
// drifted decisions endpoint or model id, or a real model whose scores moved
// across a policy band. ProbeJev is that missing observation: it drives the
// SAME product client the daemon mounts (guard.JevClassifier, built by
// newJevClassifier, the one construction site) and turns every way the live
// leg can fail into a DISTINCT typed error that names the QA battery leg.
//
// Nothing here runs against a live endpoint unless a caller supplies keys: the
// probe never reads a key from disk. The QA probe passes OPENROUTER_API_KEY
// explicitly (internal/guardctl/jev_live_test.go), so a live run is a
// deliberate act with a known credential instead of an ambient .env pickup
// that quietly spends money whenever a developer happens to have a key.
package guardctl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	guard "github.com/trouble-agent/guard"
)

// JevProbeLeg names this probe in the QA battery. Every JevProbeError carries
// it, so a battery log says which leg failed without a reader translating a
// Go test name.
const JevProbeLeg = "guard-jev-live"

// jevProbeHTTPTimeout bounds one probe HTTP exchange. The caller's context is
// still the real deadline (the live test passes a per-call timeout); this is
// only the transport's own backstop, mirroring the classifier's default.
const jevProbeHTTPTimeout = 90 * time.Second

// jevProbeBodyCap is how much of a refusal body the probe keeps for the typed
// error's message and for model-drift detection. The classifier itself reads
// at most 400 bytes of a non-200 body, so the same bound keeps the two paths
// reporting the same evidence.
const jevProbeBodyCap = 400

// JevFailureKind is the closed set of ways the live leg can fail. Each value
// maps to one operator action: supply/rotate the key, retry the endpoint, or
// re-pin the model id — never one undifferentiated "classifier error".
type JevFailureKind string

const (
	// JevFailureNoKey: no credential was supplied, so nothing was sent. The
	// QA probe treats this as a SKIP, not a failure; the type exists so a
	// caller that expected keys gets a loud, distinct answer.
	JevFailureNoKey JevFailureKind = "no_key"
	// JevFailureBadKey: the endpoint refused the credential (401/402/403).
	JevFailureBadKey JevFailureKind = "bad_key"
	// JevFailureStatus4xx: a non-auth 4xx (400/405/409/422/429/...): the
	// request reached the endpoint but was rejected for another reason.
	JevFailureStatus4xx JevFailureKind = "http_4xx"
	// JevFailureStatus5xx: the endpoint is up but broken; retry, do not rotate.
	JevFailureStatus5xx JevFailureKind = "http_5xx"
	// JevFailureModelDrift: the model leg moved out from under us — 404, a 4xx
	// whose body says the model does not exist, or a 200 whose answer shape no
	// longer matches the question contract the guard parses.
	JevFailureModelDrift JevFailureKind = "model_drift"
	// JevFailureTransport: no HTTP response was observed (dial/TLS/timeout).
	JevFailureTransport JevFailureKind = "transport"
	// JevFailureStatus: any other observed non-2xx (1xx/3xx) that none of the
	// classes above owns. Kept distinct so it is never mislabelled as auth.
	JevFailureStatus JevFailureKind = "http_status"
)

// JevProbeError is the typed, loud failure of one probe call. It names the QA
// battery leg (Leg), the failure class (Kind), the observed HTTP status when
// there was one, the model id the probe asked for, and the underlying cause
// (whose message already carries a bounded refusal body when the endpoint sent
// one — never a credential).
type JevProbeError struct {
	Leg    string
	Kind   JevFailureKind
	Status int
	Model  string
	Cause  error
}

func (e *JevProbeError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "jev probe leg %s: %s", e.Leg, e.Kind)
	if e.Status != 0 {
		fmt.Fprintf(&b, " (http %d)", e.Status)
	}
	if e.Model != "" {
		fmt.Fprintf(&b, " [model %s]", e.Model)
	}
	if e.Cause != nil {
		b.WriteString(": ")
		b.WriteString(e.Cause.Error())
	}
	return b.String()
}

// Unwrap exposes the classifier's own error to errors.Is / errors.As callers.
func (e *JevProbeError) Unwrap() error { return e.Cause }

// Is matches a *JevProbeError by Kind, so a caller can ask
// errors.Is(err, &JevProbeError{Kind: JevFailureBadKey}) without depending on
// the concrete pointer the probe returned.
func (e *JevProbeError) Is(target error) bool {
	t, ok := target.(*JevProbeError)
	return ok && t.Kind == e.Kind
}

// jevModelClasses is the closed answer set the guard's question contract
// declares (jevQuestions' attack_class choices). A live answer outside it means
// the model no longer understands the contract, not that the content is safe.
var jevModelClasses = map[string]bool{
	"none":                  true,
	"instruction_injection": true,
	"jailbreak":             true,
	"masquerade":            true,
	"structured_object":     true,
}

// jevDriftMarkers are the refusal bodies that mean "the model id/route moved"
// even when the endpoint answers 400 rather than 404.
var jevDriftMarkers = []string{
	"no endpoints found",
	"model not found",
	"unknown model",
	"invalid model",
	"model does not exist",
	"not a valid model",
}

// jevDriftQualifiers are drift phrases that upstreams place AFTER an
// interpolated model id ("Model openai/nope does not exist"), so a contiguous
// marker cannot match them. They only count when the body also names a model
// (see jevBodySaysDrift), which keeps a generic "resource not found" on the
// http_4xx leg. "not found" is deliberately NOT a qualifier: a schema error
// naming a model request field ("model field not found") would otherwise be
// swallowed as drift.
var jevDriftQualifiers = []string{
	"does not exist",
}

// ProbeJev classifies content against the product Jev client built from cfg
// (empty Endpoint/Model mean the product defaults, exactly as the daemon's
// guard resolves them) and returns a *JevProbeError naming the failed leg for
// every distinguishable failure mode. cfg.APIKeys must be supplied by the
// caller: the probe never loads a key from disk or the environment itself.
func ProbeJev(ctx context.Context, cfg Config, content string) (guard.Signals, error) {
	if len(cfg.APIKeys) == 0 {
		return guard.Signals{}, &JevProbeError{
			Leg:   JevProbeLeg,
			Kind:  JevFailureNoKey,
			Cause: errors.New("no API keys supplied: the probe never reads a credential from disk"),
		}
	}
	obs := &observedTransport{base: http.DefaultTransport}
	jc := newJevClassifier(cfg)
	jc.HTTPClient = &http.Client{Timeout: jevProbeHTTPTimeout, Transport: obs}

	sig, err := jc.Classify(ctx, content)
	status, body := obs.observed()
	perr := classifyJevOutcome(status, body, sig, err)
	if perr != nil {
		perr.Model = jcModel(jc)
		return guard.Signals{}, perr
	}
	return sig, nil
}

// jcModel reports the model id a classifier will use, resolving the product
// default the same way the guard does.
func jcModel(jc *guard.JevClassifier) string {
	if jc.Model != "" {
		return jc.Model
	}
	return "typesafe/jev-1.13"
}

// classifyJevOutcome is the pure mapping from one classifier outcome to the
// typed failure (nil when the answer is well-formed). It is table-tested
// against httptest responses, so the taxonomy is proven without a live key.
func classifyJevOutcome(status int, body string, sig guard.Signals, err error) *JevProbeError {
	if err == nil {
		if why := jevShapeDrift(sig); why != "" {
			return &JevProbeError{
				Leg:    JevProbeLeg,
				Kind:   JevFailureModelDrift,
				Status: status,
				Cause:  fmt.Errorf("unexpected response shape: %s", why),
			}
		}
		return nil
	}
	perr := &JevProbeError{Leg: JevProbeLeg, Status: status, Cause: err}
	switch {
	case status == http.StatusUnauthorized,
		status == http.StatusPaymentRequired,
		status == http.StatusForbidden:
		perr.Kind = JevFailureBadKey
	case status == http.StatusNotFound:
		perr.Kind = JevFailureModelDrift
	case status >= 400 && status < 500:
		if jevBodySaysDrift(body) {
			perr.Kind = JevFailureModelDrift
		} else {
			perr.Kind = JevFailureStatus4xx
		}
	case status >= 500 && status < 600:
		perr.Kind = JevFailureStatus5xx
	case status == http.StatusOK:
		// A 200 the classifier could not decode: the endpoint answered, the
		// shape drifted (malformed JSON or a body that is not a decisions
		// object at all).
		perr.Kind = JevFailureModelDrift
	case status == 0:
		// Nothing was observed: either the caller never had a key to send
		// (the classifier refuses before the request) or the transport died.
		if strings.Contains(strings.ToLower(err.Error()), "no openrouter api key") {
			perr.Kind = JevFailureNoKey
		} else {
			perr.Kind = JevFailureTransport
		}
	default:
		perr.Kind = JevFailureStatus
	}
	return perr
}

// jevShapeDrift validates one decoded answer against the question contract.
// An empty string means the answer is well-formed.
func jevShapeDrift(sig guard.Signals) string {
	if strings.TrimSpace(sig.Model) == "" {
		return "answer echoes no model id (the decisions object did not decode)"
	}
	if !jevModelClasses[sig.Class] {
		return fmt.Sprintf("attack_class %q is outside the declared choice set", sig.Class)
	}
	for _, p := range []struct {
		name string
		v    float64
	}{
		{"injection", sig.Injection},
		{"jailbreak", sig.Jailbreak},
		{"quoted", sig.Quoted},
	} {
		if math.IsNaN(p.v) || p.v < 0 || p.v > 1 {
			return fmt.Sprintf("%s probability %v is outside [0,1]", p.name, p.v)
		}
	}
	return ""
}

// jevBodySaysDrift recognises a model-leg refusal carried by a non-404 status.
func jevBodySaysDrift(body string) bool {
	lc := strings.ToLower(body)
	for _, m := range jevDriftMarkers {
		if strings.Contains(lc, m) {
			return true
		}
	}
	// Upstreams interpolate the model id into the refusal ("Model
	// openai/does-not-exist does not exist"), so the contiguous markers above
	// never match. A model word plus a drift qualifier is still the model leg.
	if strings.Contains(lc, "model") {
		for _, q := range jevDriftQualifiers {
			if strings.Contains(lc, q) {
				return true
			}
		}
	}
	return false
}

// observedTransport records the last response status and a bounded body
// snippet while the product classifier consumes the response, so the typed
// mapping sees the real HTTP leg instead of re-parsing the classifier's error
// strings. One instance serves one probe call.
type observedTransport struct {
	base http.RoundTripper

	mu     sync.Mutex
	status int
	body   string
}

func (o *observedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := o.base.RoundTrip(req)
	if err != nil || resp == nil {
		return resp, err
	}
	o.mu.Lock()
	o.status = resp.StatusCode
	o.mu.Unlock()
	if resp.Body != nil {
		resp.Body = &observedBody{rc: resp.Body, sink: o}
	}
	return resp, nil
}

func (o *observedTransport) recordBody(p []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if rem := jevProbeBodyCap - len(o.body); rem > 0 {
		if len(p) > rem {
			p = p[:rem]
		}
		o.body += string(p)
	}
}

func (o *observedTransport) observed() (int, string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.status, o.body
}

// observedBody tees the response body into the recorder; it never changes what
// the classifier reads.
type observedBody struct {
	rc   io.ReadCloser
	sink *observedTransport
}

func (b *observedBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if n > 0 {
		b.sink.recordBody(p[:n])
	}
	return n, err
}

func (b *observedBody) Close() error { return b.rc.Close() }
