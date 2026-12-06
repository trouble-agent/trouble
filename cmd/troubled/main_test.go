// main_test.go pins the daemon's argv entry point (SPEC-12 §2.5, TRBL-018).
//
// The defect this file exists for: cmd/troubled parsed argv with a
// flag.NewFlagSet carrying only --config/-v/--version, so a documented key flag
// (`--state_root <dir>`) died inside the flag package with
// "flag provided but not defined" and exit 2 before app.RunDaemon ever saw argv
// — while lifecycle.Resolve implemented the whole per-key surface and the
// daemon already handed it argv. The surface is now split here (splitDaemonArgs)
// and the flags reach the resolver, which adjudicates them on its own whitelist.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/trouble-agent/trouble/internal/lifecycle"
	"github.com/trouble-agent/trouble/internal/scrub"
	"github.com/trouble-agent/trouble/internal/types"
)

// childEnvName selects a child mode of this test binary (see TestMain). It is how
// a test gets a REAL /proc/self/cmdline to point the argv path at: the child is
// this same compiled binary, re-exec'd with argv exactly as the test wrote it.
const childEnvName = "TROUBLED_TEST_CHILD_MODE"

// The keys that cannot ride the daemon's argv, and why (SPEC-12 §2.5a). Both lists
// are asserted EXACTLY by TestDaemonArgvAddressesEveryRegisteredKey: a new key that
// cannot be addressed from argv must be named here and in the spec, never skipped.
var (
	// Declarations: a flag value is a scalar, and these five keys are
	// declarations rather than scalars — the four tables (projects, issues,
	// skills, llm) and the one list of tables on the SPEC-03 §4 sensor surface,
	// `sensors.inotify.paths` (SPEC-12 §3.1e: one `[[sensors.inotify.paths]]`
	// table per watched path).
	wantTableRefused = []string{"deploy", "issues", "llm", "merge_commit.sources", "projects", "sensors.inotify.paths", "skills"}
	// Refused by the argv secret scan (SPEC-12 §3.2): the flag NAME matches the
	// mandatory cli_flag_secret rule and the value this inventory drives it with
	// — the NAME of an environment variable — is not path-shaped, so the scan
	// refuses it. The two token-STORE keys are deliberately NOT in this list:
	// an explicitly path-shaped value rides argv (TRBL-026, SPEC-12 §2.5a), and
	// probeValue below drives them with the value an operator would type.
	wantArgvScanRefused = []string{"guard.api_key_env", "server.redis.password_env"}
)

func TestMain(m *testing.M) {
	switch os.Getenv(childEnvName) {
	case "run":
		// The daemon's own entry point, with the child's argv.
		os.Exit(run(os.Args[1:]))
	case "scan":
		// Step 3 of the boot sequence on its own (SPEC-12 §4.1): the argv secret
		// scan over this process's real cmdline.
		if err := lifecycle.ScanProcCmdline(); err != nil {
			fmt.Fprintf(os.Stderr, "argv scan refused: %v\n", err)
			os.Exit(13)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// runChild re-execs this test binary in a child mode with argv exactly as given,
// and reports the exit status plus stderr.
func runChild(t *testing.T, mode string, argv ...string) (int, string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe, argv...)
	env := make([]string, 0, len(os.Environ())+1)
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, childEnvName+"=") {
			env = append(env, e)
		}
	}
	cmd.Env = append(env, childEnvName+"="+mode)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.Stdout = io.Discard
	err = cmd.Run()
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("child (%s %v): %v", mode, argv, err)
		}
	}
	return cmd.ProcessState.ExitCode(), stderr.String()
}

// argvStateRoot makes a state root the boot gate accepts: under ~/.local/state (a
// t.TempDir() would be refused 004 for being under /tmp) and 0700.
func argvStateRoot(t *testing.T) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("home: %v", err)
	}
	base := filepath.Join(home, ".local", "state", "trouble")
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", base, err)
	}
	dir, err := os.MkdirTemp(base, "argv-")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func absentConfig(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "absent.toml")
}

// tempStateRootRefused makes a state root the boot gate MUST refuse with
// TROUBLE-LIFECYCLE-004: a 0700 directory directly under the real /tmp, which
// fs.forbidden_state_roots forbids. The command the test runs is an exact
// argv, so the control arm is deterministic on every host: it cannot ride the
// test tmpdir, because GOTMPDIR/TMPDIR move t.TempDir() elsewhere (e.g.
// /mnt/bulk/go-tmp) where the forbidden-root check does not fire and the boot
// reports 005 (mode) instead — the ordering regression this control exists to
// refute would then be masked by a different, honest refusal.
func tempStateRootRefused(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "trouble-test-004-")
	if err != nil {
		t.Fatalf("mkdirtemp /tmp: %v", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func rowFor(t *testing.T, rows []types.ConfigValue, key string) types.ConfigValue {
	t.Helper()
	for _, r := range rows {
		if r.Key == key {
			return r
		}
	}
	t.Fatalf("no resolved row for key %q", key)
	return types.ConfigValue{}
}

// probeValue returns a value of the same shape as def, so a type-checking key
// (int, duration, bool, string list, zone-window map) is exercised with a value it
// can actually accept. The value itself is irrelevant for provenance: the
// assertion is about the SOURCE of the row, not about its content — except for
// the two token-store keys below, whose argv form is the value's shape.
//
// A string key gets "probe" — deliberately NOT path-shaped, so a key whose flag
// name trips the argv secret scan is still refused by it. The two token-STORE
// keys are the exception: their documented argv form is a store PATH (TRBL-026,
// SPEC-12 §2.5a), and driving them with "probe" would keep them counted as
// refused by the scan, which is no longer what happens to a value an operator
// types. The token-shaped direction for the same two flags is pinned separately
// (TestTokenStorePathRidesArgv).
func probeValue(key string, def any) string {
	switch key {
	case "dashboard.token_file":
		return "/srv/trouble/dashboard-tokens.json"
	case "hub.token":
		return "/srv/trouble/hub.token"
	}
	switch def.(type) {
	case bool:
		return "true"
	case int, int64:
		return "1"
	case float64:
		return "20.5"
	case []string:
		return "probe"
	case types.Duration:
		return "1m"
	case map[string]types.Duration:
		return "loopback=10m"
	case map[string]string:
		// routes.per_class (TRBL-061) is the first argv-addressable map of
		// strings. Its scalar spelling is the ordinary comma pair list an
		// operator types (parseRouteModeString), so a bare "probe" — which is
		// not a prefix=route pair — would misreport an addressable key as
		// refused by the resolver's own validation.
		return "psi:io_pressure=direct"
	}
	return "probe"
}

// --- the split (SPEC-12 §2.5) ------------------------------------------------

func TestSplitDaemonArgsOwnFlags(t *testing.T) {
	tests := []struct {
		name     string
		argv     []string
		want     daemonArgs
		wantKeys []string
	}{
		{name: "no arguments", argv: nil, want: daemonArgs{}},
		{name: "-v", argv: []string{"-v"}, want: daemonArgs{verbose: true}},
		{name: "--v", argv: []string{"--v"}, want: daemonArgs{verbose: true}},
		{name: "--v=false", argv: []string{"--v=false"}, want: daemonArgs{}},
		{name: "-v=1", argv: []string{"-v=1"}, want: daemonArgs{verbose: true}},
		{name: "--version", argv: []string{"--version"}, want: daemonArgs{version: true}},
		{name: "-version", argv: []string{"-version"}, want: daemonArgs{version: true}},
		{name: "-h", argv: []string{"-h"}, want: daemonArgs{help: true}},
		{name: "--help", argv: []string{"--help"}, want: daemonArgs{help: true}},
		{name: "-config <path>", argv: []string{"-config", "/x/config.toml"}, want: daemonArgs{config: "/x/config.toml", configSet: true}},
		{name: "--config <path>", argv: []string{"--config", "/x/config.toml"}, want: daemonArgs{config: "/x/config.toml", configSet: true}},
		{name: "--config=<path>", argv: []string{"--config=/x/config.toml"}, want: daemonArgs{config: "/x/config.toml", configSet: true}},
		{
			// The mechanical spelling of the config_path KEY is not the daemon's
			// own flag: it must be forwarded so the resolver records it.
			name: "key flags are not the daemon's own surface",
			argv: []string{"--config_path", "/x/config.toml"},
			want: daemonArgs{},
			// wantKeys nil → asserted below from argv itself
		},
		{
			name: "mixed",
			argv: []string{"--v", "--state_root", "/x", "--config", "/y.toml", "--dashboard-bind", "127.0.0.1:7645"},
			want: daemonArgs{verbose: true, config: "/y.toml", configSet: true},
		},
		{
			name: "key flags and positionals are forwarded verbatim",
			argv: []string{"--state_root=/x", "--ingest-bind", "127.0.0.1:7643", "positional"},
			want: daemonArgs{},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			own, keys, err := splitDaemonArgs(tc.argv)
			if err != nil {
				t.Fatalf("splitDaemonArgs(%q): %v", tc.argv, err)
			}
			if own != tc.want {
				t.Errorf("own = %+v, want %+v", own, tc.want)
			}
			want := tc.wantKeys
			if want == nil {
				// Everything that is not one of the daemon's own flags is
				// forwarded: compute the expectation by removing own tokens.
				want = expectedKeys(tc.argv)
			}
			if !reflect.DeepEqual(keys, want) {
				t.Errorf("passthrough = %q, want %q", keys, want)
			}
		})
	}
}

// expectedKeys is the passthrough expectation for the table above: it drops the
// tokens the daemon owns (and the value token a `--config`/`-config` consumed).
func expectedKeys(argv []string) []string {
	out := []string{}
	for i := 0; i < len(argv); i++ {
		name, _, hasValue, mine := ownFlag(argv[i])
		if !mine {
			out = append(out, argv[i])
			continue
		}
		if name == ownConfig && !hasValue {
			i++
		}
	}
	return out
}

func TestSplitDaemonArgsRefusals(t *testing.T) {
	tests := []struct {
		name string
		argv []string
		want string
	}{
		{name: "one-dash token is refused by name", argv: []string{"-state_root", "/x"}, want: `unknown flag "-state_root"`},
		{name: "one-dash short token is refused by name", argv: []string{"-x"}, want: `unknown flag "-x"`},
		{name: "config without a value", argv: []string{"--config"}, want: "flag needs an argument: --config"},
		{name: "bad boolean", argv: []string{"-v=maybe"}, want: `invalid boolean value "maybe"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := splitDaemonArgs(tc.argv)
			if err == nil {
				t.Fatalf("splitDaemonArgs(%q) accepted the argument; want an error naming it", tc.argv)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want it to name %q", err, tc.want)
			}
		})
	}
}

// --- AC1: the documented key flags reach the resolver ------------------------

// TestDaemonArgvAddressesEveryRegisteredKey is the surface-inventory pin: it
// enumerates the keys from the CODE (a default resolve, one row per registered
// key), derives each key's flag spelling, and drives the daemon's own split
// function with `--<spelling> <value>` — so the test fails if the surface shrinks
// or a spelling stops working. Exactly two named classes may not be addressable
// from argv, and both are asserted by name and by reason.
func TestDaemonArgvAddressesEveryRegisteredKey(t *testing.T) {
	res, err := lifecycle.Resolve(nil, nil, absentConfig(t))
	if err != nil {
		t.Fatalf("default resolve: %v", err)
	}
	if len(res.Values) == 0 {
		t.Fatal("the default resolve produced no rows: the registry enumeration is broken")
	}

	var (
		addressable    []string
		resolveRefused []string // key: reason, as the resolver reported it
		scanRefused    []string
	)
	for _, v := range res.Values {
		spelling := "--" + strings.ReplaceAll(v.Key, ".", "-")
		value := probeValue(v.Key, v.Value)

		own, keys, err := splitDaemonArgs([]string{spelling, value})
		if err != nil {
			t.Fatalf("%s: splitDaemonArgs refused a key flag: %v", spelling, err)
		}
		if own != (daemonArgs{}) {
			t.Errorf("%s: the daemon's own surface claimed a key flag: %+v", spelling, own)
		}
		if !reflect.DeepEqual(keys, []string{spelling, value}) {
			t.Fatalf("%s: the key flag was not forwarded verbatim: %q", spelling, keys)
		}

		// The argv secret scan is a separate gate (boot step 3): a key whose flag
		// name trips a mandatory rule can never be set from argv, whatever the
		// resolver would do with the value.
		if err := scrub.MandatoryScan(context.Background(), []byte(strings.Join(keys, "\n"))); err != nil {
			scanRefused = append(scanRefused, v.Key)
			continue
		}

		got, err := lifecycle.Resolve(keys, nil, absentConfig(t))
		if err != nil {
			resolveRefused = append(resolveRefused, fmt.Sprintf("%s: %v", v.Key, err))
			continue
		}
		row := rowFor(t, got.Values, v.Key)
		if row.Source != "flag" {
			t.Errorf("%s: source = %q, want \"flag\" (the flag did not win)", v.Key, row.Source)
		}
		if row.SourceRef != spelling {
			t.Errorf("%s: source_ref = %q, want %q", v.Key, row.SourceRef, spelling)
		}
		addressable = append(addressable, v.Key)
	}

	sort.Strings(addressable)
	if got, want := namedKeys(resolveRefused), wantTableRefused; !reflect.DeepEqual(got, want) {
		t.Errorf("keys refused because a flag value is a scalar (tables) = %v, want %v\nreasons:\n  %s",
			got, want, strings.Join(resolveRefused, "\n  "))
	}
	if got, want := scanRefused, wantArgvScanRefused; !reflect.DeepEqual(sorted(got), want) {
		t.Errorf("keys refused by the argv secret scan = %v, want %v", got, want)
	}
	if want := len(res.Values) - len(wantTableRefused) - len(wantArgvScanRefused); len(addressable) != want {
		t.Errorf("addressable keys = %d, want %d (of %d registered)", len(addressable), want, len(res.Values))
	}
	t.Logf("%d registered keys: %d addressable from argv, %d refused as tables, %d refused by the argv scan",
		len(res.Values), len(addressable), len(wantTableRefused), len(wantArgvScanRefused))
}

func namedKeys(failures []string) []string {
	out := make([]string, 0, len(failures))
	for _, f := range failures {
		key, _, _ := strings.Cut(f, ":")
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

func sorted(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

// TestConfigFlagBeatsConfigFile is AC1's precedence half: the SAME key set by the
// file and by a flag resolves to the flag's value, names the flag as the source,
// and records the losing file value as a conflict (TROUBLE-LIFECYCLE-002).
func TestConfigFlagBeatsConfigFile(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte("ingest.bind = \"127.0.0.1:7001\"\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	own, keys, err := splitDaemonArgs([]string{"--config", cfgPath, "--ingest-bind", "127.0.0.1:7002"})
	if err != nil {
		t.Fatalf("splitDaemonArgs: %v", err)
	}
	if own.config != cfgPath {
		t.Fatalf("own.config = %q, want %q", own.config, cfgPath)
	}
	res, err := lifecycle.Resolve(keys, nil, cfgPath)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	row := rowFor(t, res.Values, "ingest.bind")
	if row.Value != "127.0.0.1:7002" {
		t.Errorf("ingest.bind = %v, want the flag value 127.0.0.1:7002", row.Value)
	}
	if row.Source != "flag" {
		t.Errorf("ingest.bind source = %q, want \"flag\"", row.Source)
	}
	if row.SourceRef != "--ingest-bind" {
		t.Errorf("ingest.bind source_ref = %q, want \"--ingest-bind\"", row.SourceRef)
	}
	if res.Config.Ingest.Bind != "127.0.0.1:7002" {
		t.Errorf("resolved Config.Ingest.Bind = %q, want the flag value", res.Config.Ingest.Bind)
	}

	// The losing lower-precedence sources are recorded: one conflict row per
	// source that disagrees with the winner (TROUBLE-LIFECYCLE-002), including the
	// FILE that set this key to 127.0.0.1:7001.
	var refs []string
	for _, c := range res.Conflicts {
		if c.Key != "ingest.bind" {
			continue
		}
		refs = append(refs, c.SourceRef)
		if c.Source != "conflict" {
			t.Errorf("conflict source = %q, want \"conflict\"", c.Source)
		}
		if c.Value != "TROUBLE-LIFECYCLE-002" {
			t.Errorf("conflict value = %v, want the code TROUBLE-LIFECYCLE-002", c.Value)
		}
		if !strings.Contains(c.SourceRef, "--ingest-bind") {
			t.Errorf("conflict source_ref = %q, want the winning source named", c.SourceRef)
		}
	}
	if len(refs) == 0 {
		t.Fatalf("no conflict recorded for ingest.bind (file 127.0.0.1:7001 vs flag 127.0.0.1:7002): %+v", res.Conflicts)
	}
	var fileRow bool
	for _, r := range refs {
		if strings.Contains(r, cfgPath) {
			fileRow = true
		}
	}
	if !fileRow {
		t.Errorf("no conflict row names the losing config file %s: %q", cfgPath, refs)
	}
}

// --- B3: an unknown key is refused by name, never ignored --------------------

func TestUnknownKeyFlagRefusedByName(t *testing.T) {
	own, keys, err := splitDaemonArgs([]string{"--no-such-key", "1"})
	if err != nil {
		t.Fatalf("splitDaemonArgs refused an unknown key itself: %v", err)
	}
	if own != (daemonArgs{}) {
		t.Fatalf("an unknown key was treated as one of the daemon's own flags: %+v", own)
	}
	if !reflect.DeepEqual(keys, []string{"--no-such-key", "1"}) {
		t.Fatalf("passthrough = %q, want the argument forwarded to the resolver", keys)
	}

	_, err = lifecycle.Resolve(keys, nil, absentConfig(t))
	if err == nil {
		t.Fatal("Resolve accepted --no-such-key")
	}
	if !errors.Is(err, types.CodeLifecycle001) {
		t.Errorf("error does not carry %s: %v", types.CodeLifecycle001, err)
	}
	if !strings.Contains(err.Error(), `unknown flag "--no-such-key"`) {
		t.Errorf("error = %q, want it to name the flag", err)
	}

	// The daemon maps that refusal to exit 13 (its "refusable condition" code).
	if code := run([]string{"--no-such-key", "1"}); code != 13 {
		t.Errorf("run(--no-such-key) = %d, want 13", code)
	}
}

// TestDocumentedKeyNoLongerDiesInTheFlagSet is B5: the pre-fix entry point is kept
// here as the CONTROL, so the acceptance cannot be satisfied by a test that passes
// on both trees, and the shipped path is then driven end to end — argv in, state
// root out, boot refusal code 13 instead of the flag package's 2.
func TestDocumentedKeyNoLongerDiesInTheFlagSet(t *testing.T) {
	// The pre-fix surface, verbatim: the three flags cmd/troubled registered.
	legacy := flag.NewFlagSet("troubled", flag.ContinueOnError)
	legacy.SetOutput(io.Discard)
	legacy.String("config", "", "config file")
	legacy.Bool("v", false, "debug logging")
	legacy.Bool("version", false, "print the version triple and exit")
	legacyErr := legacy.Parse([]string{"--state_root", t.TempDir()})
	if legacyErr == nil {
		t.Fatal("the pre-fix flag set ACCEPTED --state_root: this control no longer reproduces TRBL-018")
	}
	if !strings.Contains(legacyErr.Error(), "flag provided but not defined") {
		t.Fatalf("pre-fix error = %q, want the flag package's refusal", legacyErr)
	}

	// The shipped path: the same argument is forwarded and resolves.
	root := argvStateRoot(t)
	own, keys, err := splitDaemonArgs([]string{"--state_root", root})
	if err != nil {
		t.Fatalf("splitDaemonArgs refused the documented key: %v", err)
	}
	if own != (daemonArgs{}) || !reflect.DeepEqual(keys, []string{"--state_root", root}) {
		t.Fatalf("own=%+v keys=%q, want the key flag forwarded verbatim", own, keys)
	}
	res, err := lifecycle.Resolve(keys, nil, absentConfig(t))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	row := rowFor(t, res.Values, "state_root")
	if row.Value != root || row.Source != "flag" || row.SourceRef != "--state_root" {
		t.Errorf("state_root row = %+v, want value %q from --state_root", row, root)
	}

	// End to end: argv is no longer the death point. The state root below is under
	// /tmp, which the boot gate refuses (TROUBLE-LIFECYCLE-004) — exit 13, not the
	// flag package's 2, and the refusal names the gate rather than argv.
	code := run([]string{"--state_root", t.TempDir()})
	if code != 13 {
		t.Errorf("run(--state_root <under /tmp>) = %d, want 13 (a boot refusal, not a usage error)", code)
	}
}

// --- B4: the argv secret control still holds ---------------------------------

// TestSecretShapedFlagValueStillRefusedOnArgv is the security invariant of this
// row (SPEC-12 §3.2): making argv a real input path must not give secrets a way
// in. The value rides a REGISTERED key, so it is the scan — not the registry —
// that refuses it, and the refusal is proved on a real /proc/self/cmdline.
func TestSecretShapedFlagValueStillRefusedOnArgv(t *testing.T) {
	const secret = "AKIAIOSFODNN7EXAMPLE" // cloud_key_shape (SPEC-02 mandatory set)

	// (a) the scan the daemon runs at boot step 3, on this process's cmdline.
	code, out := runChild(t, "scan", "--dashboard-mandate", secret)
	if code != 13 || !strings.Contains(out, string(types.CodeLifecycle013)) {
		t.Errorf("scan child with a secret-shaped value: exit %d, stderr %q; want 13 naming %s",
			code, out, types.CodeLifecycle013)
	}
	// (b) control: the same argv with an ordinary value passes the scan, so (a) is
	// about the value and not about the argument itself.
	if code, out := runChild(t, "scan", "--dashboard-mandate", "plain-value"); code != 0 {
		t.Errorf("scan child control: exit %d, stderr %q; want 0", code, out)
	}

	// (c) the daemon's own boot refuses it: the value is accepted by the resolver
	// (step 1) and the scan (step 3) is what ends the boot.
	root := argvStateRoot(t)
	code, out = runChild(t, "run", "--state_root", root, "--dashboard-mandate", secret)
	if code != 13 || !strings.Contains(out, string(types.CodeLifecycle013)) {
		t.Errorf("daemon with a secret-shaped flag value: exit %d, stderr %q; want 13 naming %s",
			code, out, types.CodeLifecycle013)
	}
	// (d) control: the same argv shape failing a DIFFERENT gate reports that gate
	// (the state root under /tmp, 004), so (c) is not "the child always exits 13".
	// The root is created under the real /tmp, not t.TempDir(): GOTMPDIR moves
	// the test tmpdir out of the forbidden-root set on some hosts, and the boot
	// would then report 005 (mode) — an honest refusal, but the wrong gate for
	// this control (QA-TROUBLE-12).
	code, out = runChild(t, "run", "--state_root", tempStateRootRefused(t), "--dashboard-mandate", secret)
	if code != 13 || !strings.Contains(out, string(types.CodeLifecycle004)) {
		t.Errorf("daemon control with an unusable state root: exit %d, stderr %q; want 13 naming %s",
			code, out, types.CodeLifecycle004)
	}
}

// --- B5: a token-store PATH rides argv, a token value still does not (TRBL-026)

// TestTokenStorePathRidesArgv pins BOTH directions of SPEC-12 §2.5a for the two
// token-store keys. The defect: the mandatory cli_flag_secret rule matches the
// flag NAME, so `--dashboard-token_file <path>` and `--hub-token <path>` were
// refused whatever their value held, and an operator or a QA harness could not
// point an instance at a store without going through the file or the
// environment. The rule now leaves an explicitly path-shaped value alone
// (SPEC-02 §3.3 rule 9) while keeping the refusal for a value that is not one —
// the same rule is what makes a pasted credential on argv hard, and that half
// must not move.
//
// The path direction is carried one gate FURTHER than the scan: the `run` arm's
// refusal is a later boot gate (the poisoned ledger's schema_version 99, 012),
// which a boot can only reach if step 3 let the argv through. Its control runs
// the same boot with a token value, which dies at step 3 instead.
func TestTokenStorePathRidesArgv(t *testing.T) {
	const (
		storePath = "/home/user/.config/trouble/dashboard-tokens.json"
		token     = "abcDEF123ghiJKL456mnoPQR"
	)

	// (a) boot step 3 accepts a store path, in both spellings that reach rule 9.
	for _, argv := range [][]string{
		{"--dashboard-token_file", storePath},
		{"--hub-token", storePath},
		{"--dashboard-token_file=" + storePath},
	} {
		if code, out := runChild(t, "scan", argv...); code != 0 {
			t.Errorf("scan %q: exit %d, stderr %q; want 0 (a token-store path is not a secret)", argv, code, out)
		}
	}

	// (b) the same flags with a token value still refuse, with the same code.
	for _, argv := range [][]string{
		{"--dashboard-token_file", token},
		{"--hub-token", token},
	} {
		code, out := runChild(t, "scan", argv...)
		if code != 13 || !strings.Contains(out, string(types.CodeLifecycle013)) {
			t.Errorf("scan %q: exit %d, stderr %q; want 13 naming %s", argv, code, out, types.CodeLifecycle013)
		}
	}

	// (c) `NAME=value` is the assignment form, not rule 9's flag form: it keeps
	// no path exemption, so `--hub-token=<path>` is refused where the space
	// spelling rides (SPEC-12 §2.5a states the difference).
	if code, out := runChild(t, "scan", "--hub-token="+storePath); code != 13 ||
		!strings.Contains(out, string(types.CodeLifecycle013)) {
		t.Errorf("scan --hub-token=<path>: exit %d, stderr %q; want 13 naming %s",
			code, out, types.CodeLifecycle013)
	}

	// (d) the daemon's own boot with a store path: step 3 lets it through.
	code, out := runChild(t, "run", "--state_root", poisonedLedgerRoot(t), "--hub-token", storePath)
	if strings.Contains(out, string(types.CodeLifecycle013)) {
		t.Errorf("daemon with a token-store path: the argv scan refused it: %q", out)
	}
	if code != 13 || !strings.Contains(out, string(types.CodeLifecycle012)) {
		t.Errorf("daemon with a token-store path: exit %d, stderr %q; want 13 naming %s (the later gate)",
			code, out, types.CodeLifecycle012)
	}
	// (e) control: the same boot with a token value dies AT step 3, so (d) is
	// about the value and not about the gate it stopped at.
	code, out = runChild(t, "run", "--state_root", poisonedLedgerRoot(t), "--hub-token", token)
	if code != 13 || !strings.Contains(out, string(types.CodeLifecycle013)) {
		t.Errorf("daemon with a token value: exit %d, stderr %q; want 13 naming %s",
			code, out, types.CodeLifecycle013)
	}
}

// poisonedLedgerRoot makes a state root the boot gate accepts whose ledger holds
// one line claiming schema_version 99. Step 4 (012) is then the first gate a boot
// can reach once step 3 has passed, which is how the test above proves the argv
// scan let a token-store path through instead of asserting "no refuse happened".
func poisonedLedgerRoot(t *testing.T) string {
	t.Helper()
	root := argvStateRoot(t)
	dir := filepath.Join(root, "ledger")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir ledger: %v", err)
	}
	line := []byte(`{"schema_version":99,"rec_id":"01J9Z6Q0M2X4T8V1K7B3N5R8WD"}` + "\n")
	if err := os.WriteFile(filepath.Join(dir, "poison.jsonl"), line, 0o600); err != nil {
		t.Fatalf("write poison: %v", err)
	}
	return root
}

// --- the daemon's own surface stays honest -----------------------------------

// TestHelpPrintsTheRealSurface: -h/--help must document the surface the binary
// actually has (its own flags AND the per-key form), not the three-flag
// automessage the flag package would print.
func TestHelpPrintsTheRealSurface(t *testing.T) {
	for _, arg := range []string{"-h", "--help"} {
		got, code := captureStdout(t, func() int { return run([]string{arg}) })
		if code != 0 {
			t.Errorf("run(%s) = %d, want 0", arg, code)
		}
		for _, want := range []string{"--config <path>", "--version", "--<key> <value>", "TROUBLE-LIFECYCLE-001", "config explain", "a.b_c -> --a-b_c"} {
			if !strings.Contains(got, want) {
				t.Errorf("run(%s) usage does not mention %q:\n%s", arg, want, got)
			}
		}
		if strings.Contains(got, "-usage:") || strings.Contains(got, "Usage of") {
			t.Errorf("run(%s) printed the flag package automessage:\n%s", arg, got)
		}
	}
}

func TestVersionPrintsTheTriple(t *testing.T) {
	got, code := captureStdout(t, func() int { return run([]string{"--version"}) })
	if code != 0 {
		t.Fatalf("run(--version) = %d, want 0", code)
	}
	got = strings.TrimSpace(got)
	// `version git_sha build_time [stamped|UNSTAMPED]` (SPEC-12 §3.4).
	if !strings.HasSuffix(got, "[stamped]") && !strings.HasSuffix(got, "[UNSTAMPED]") {
		t.Fatalf("run(--version) = %q, want the version triple with its stamp state", got)
	}
	if fields := strings.Fields(got); len(fields) != 4 {
		t.Errorf("run(--version) = %q, want `version git_sha build_time [state]` (4 fields)", got)
	}
}

// captureStdout runs fn with os.Stdout redirected and returns what it printed.
func captureStdout(t *testing.T, fn func() int) (string, int) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	saved := os.Stdout
	os.Stdout = w
	done := make(chan string, 1)
	go func() {
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, r)
		done <- buf.String()
	}()
	code := fn()
	os.Stdout = saved
	_ = w.Close()
	out := <-done
	_ = r.Close()
	return out, code
}
