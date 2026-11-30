// Command trouble is the operator CLI (SPEC-12 §2.1). Every verb here is an
// operator action, never a daemon action: the daemon owns the ledger, the
// dashboard and the loops, and the CLI either reads what the daemon wrote
// (config explain, topology, token list), renders what an installer needs
// (install), or runs out-of-band by construction (check-stall, escalate).
//
// Exit codes are part of the contract:
//
//	0   ok
//	8   liveness surface stale/unreadable   (TROUBLE-LIFECYCLE-008)
//	9   ledger sequence stall               (TROUBLE-LIFECYCLE-009)
//	13  a refusable condition (SPEC-12 §2.1: config, bind, state root, units)
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/trouble-agent/trouble/internal/dashboard"
	"github.com/trouble-agent/trouble/internal/ledger"
	"github.com/trouble-agent/trouble/internal/lifecycle"
	"github.com/trouble-agent/trouble/internal/scrub"
	"github.com/trouble-agent/trouble/internal/types"
)

const usage = `trouble — incident ladder daemon control

usage:
  trouble install [--scope user|system] [--root DIR] [--check] [--dry-run] [--force]
  trouble upgrade [--to PATH] [--rollback] [--wait DURATION]
  trouble config explain [--key K] [--json]
  trouble topology [--json]
  trouble check-stall [--health-url URL] [--state-root DIR] [--json]
  trouble escalate --unit NAME
  trouble dashboard token create --label LABEL --scopes read[,write][,autonomy]
            [--output-env ENVFILE] [--token-file PATH]
  trouble dashboard token rotate --label LABEL [--output-env ENVFILE] [--token-file PATH]
  trouble dashboard token revoke --label LABEL [--token-file PATH]
  trouble dashboard token list [--json] [--token-file PATH]
  trouble hub status [--json]
  trouble ledger status [--json]
  trouble ledger verify [--day YYYY-MM-DD] [--json]
  trouble ledger compact --day YYYY-MM-DD [--dry-run] [--json]
  trouble hub archive [--dry-run] [--file FILE] [--force]
  trouble hub dedup --key KEY [--json]
  trouble hub drain [--timeout DURATION]
  trouble sensors probe [--json] [--timeout DURATION]
  trouble board integrity
  trouble --version

State-root spelling: --state_root is the canonical config-key form. The
documented --state-root spelling is retained as a compatibility alias, and both
forms are accepted by every verb that resolves configuration.

--token-file PATH (alias --dashboard-token_file PATH) is how the dashboard token
verbs address a store other than the resolved dashboard.token_file: pass the
daemon's own --dashboard-token_file value and the mint lands in the file that
daemon reads. The value must be an explicit path (/…, ~/…, ./… or ../…), the
same rule the daemon's argv control enforces.

Config precedence is flag > env > file > default (SPEC-12 §3.1); every key has a
default and ` + "`trouble config explain`" + ` shows which source won.
`

func main() { os.Exit(run(os.Args[1:])) }

// cfgPathOverride carries the config-file selection captured before dispatch;
// cfgPathExplicit records that the operator NAMED it (either documented
// spelling). The pair — not a non-empty path — is the signal: an explicit
// empty path is a selection that must be refused, not a missing flag
// (SPEC-12 §3.1g).
var cfgPathOverride string
var cfgPathExplicit bool
var stateRootOverride string

const stateRootHelp = "state root override; use --state_root (canonical) or --state-root (compatibility alias)"

func registerStateRootFlags(fs *flag.FlagSet) {
	fs.StringVar(&stateRootOverride, "state_root", "", stateRootHelp)
	fs.StringVar(&stateRootOverride, "state-root", "", "alias of --state_root (documented compatibility spelling)")
}

func run(args []string) int {
	defer func() {
		stateRootOverride = ""
		cfgPathOverride = ""
		cfgPathExplicit = false
	}()
	// --config is a GLOBAL flag: it is consumed here, before a verb's own flag
	// set parses, because the verb's flags are parsed first and an unknown flag
	// there is a usage error (the path is an input to resolution, not a key).
	args = captureConfig(args)
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	switch args[0] {
	case "--version", "-version", "version":
		v, sha, bt, unstamped := lifecycle.VersionInfo()
		state := "stamped"
		if unstamped {
			state = "UNSTAMPED (degraded; trouble install refuses to enable the unit without --force)"
		}
		fmt.Printf("%s %s %s [%s]\n", v, sha, bt, state)
		return 0
	case "-h", "--help", "help":
		fmt.Print(usage)
		return 0
	case "install":
		return cmdInstall(args[1:])
	case "upgrade":
		return cmdUpgrade(args[1:])
	case "config":
		return cmdConfig(args[1:])
	case "topology":
		return cmdTopology(args[1:])
	case "check-stall":
		return cmdCheckStall(args[1:])
	case "escalate":
		return cmdEscalate(args[1:])
	case "dashboard":
		return cmdDashboard(args[1:])
	case "hub":
		return cmdHub(args[1:])
	case "ledger":
		return cmdLedger(args[1:])
	case "sensors":
		return cmdSensors(args[1:])
	case "board":
		return cmdBoard(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}

// defaultTokenPath is the dashboard.token_file default (SPEC-10 §3.4), resolved
// the way the DAEMON resolves it: one shared expression, in
// internal/dashboard.DefaultTokenPath.
//
// Why it is not computed here: the CLI used to derive the default from
// os.UserConfigDir(), which honours XDG_CONFIG_HOME, while the daemon's
// documented default is the `~/` form under $HOME. On a host with
// XDG_CONFIG_HOME set, the CLI minted into
// $XDG_CONFIG_HOME/trouble/dashboard-tokens.json while the daemon read
// $HOME/.config/trouble/dashboard-tokens.json — the mint printed a token and
// that token 401'd everywhere, by a second route to the same defect TRBL-063
// reports. Both sides now ask the same function.
func defaultTokenPath() (string, error) {
	return dashboard.DefaultTokenPath()
}

// storeNotice is the feedback the dashboard token verbs owe an operator: WHICH
// file this verb is addressing, and — when the resolved config declares a
// different `dashboard.token_file` — that the daemon is reading another file.
//
// Why: a mint against a config declaring a store the CLI is not writing used to
// print a success line and a token while the token 401'd with no legible cause:
// nothing named the path, and the daemon's own `token store is empty` warning
// had scrolled past. Silence is what made the divergence invisible (TRBL-063),
// so the store is always named, on the same stream as the success line, before
// the write.
//
// cfgDeclaredStore is the absolute `dashboard.token_file` the CONFIG FILE
// declares (never a flag or an env var), or "" when no config file declares
// one. The warning is printed only when that path differs from storePath, so
// the no-config case stays a single line.
//
// Remedy line: the two switches that make the sides agree. The CLI side is
// spelled as the env var because the documented container mint runs the CLI in
// the container image, where the daemon's store lives under /data/state.
//
// src names the source that won the store path and is rendered as a suffix on
// the path line: "" for the resolved config, "--token-file" for the explicit
// flag. The flag is a source now (TRBL-081), and a source an operator cannot
// name in a transcript is a source they cannot debug.
func storeNotice(w io.Writer, verb, storePath, cfgDeclaredStore, src string) {
	note := ""
	if src != "" {
		note = " (from " + src + ")"
	}
	fmt.Fprintf(w, "dashboard token store: %s%s\n", storePath, note)
	if cfgDeclaredStore == "" || cfgDeclaredStore == storePath {
		return
	}
	fmt.Fprintf(w, "WARNING: the resolved config declares dashboard.token_file = %s, but `dashboard token %s` addresses %s.\n", cfgDeclaredStore, verb, storePath)
	if src != "" {
		// The operator named the store on the command line, and argv outranks
		// the file for the DAEMON too (SPEC-12 §3.1) — so the two sides agree
		// whenever the daemon was booted with the same value. Claiming the
		// token "will not authenticate" here would be a guess in the wrong
		// direction; state the condition instead.
		fmt.Fprintf(w, "  the daemon reads the config's path unless it was booted with --dashboard-token_file, which wins over the file.\n")
		fmt.Fprintf(w, "    if it was not: boot it with  --dashboard-token_file=%s\n", storePath)
		return
	}
	fmt.Fprintf(w, "  the daemon reads the config's path, so a token minted here will not authenticate. To agree:\n")
	fmt.Fprintf(w, "    CLI:    TROUBLE_DASHBOARD_TOKEN_FILE=%s\n", cfgDeclaredStore)
	fmt.Fprintf(w, "    daemon: --dashboard-token_file=%s\n", cfgDeclaredStore)
}

// configDeclaredStore returns the absolute `dashboard.token_file` declared by
// the config FILE at cfgPath, or "" when that file declares none (or does not
// exist, which Resolve tolerates as the no-config case).
//
// The file layer is read by re-running the SAME resolution the daemon runs
// (lifecycle.Resolve) with no flags and no environment: a key whose winning
// source is `file` is the operator's declaration, and a key that still carries
// the compiled default is one the file does not declare. Reading the resolved
// values instead of parsing the TOML here keeps one parser and one precedence
// table for both processes — the property this whole notice exists to defend.
func configDeclaredStore(cfgPath string) string {
	res, err := lifecycle.Resolve(nil, nil, cfgPath)
	if err != nil {
		// A config that does not load is the daemon's boot failure to report,
		// not this notice's: an unreadable file declares nothing legible here.
		return ""
	}
	for _, cv := range res.Values {
		if cv.Key != "dashboard.token_file" || cv.Source != "file" {
			continue
		}
		declared, _ := cv.Value.(string)
		if declared == "" {
			return ""
		}
		abs, err := dashboard.ExpandTokenPath(declared)
		if err != nil {
			return ""
		}
		return abs
	}
	return ""
}

// flagTokenFile and flagDaemonTokenFile are the two spellings of the one flag
// that addresses the store a `dashboard token` verb reads or writes.
//
// Two names, one value: `--token-file` is the CLI's own spelling, and
// `--dashboard-token_file` is the daemon's — the word the daemon's own
// resolution table derives for the `dashboard.token_file` key (SPEC-12 §2.5a,
// where a.b_c -> --a-b_c). An operator who booted a scratch daemon with
// `troubled --dashboard-token_file /tmp/x/tokens.json` can therefore copy that
// argument onto the mint instead of translating it, which is the property
// TRBL-081 is about: before this, `create` exposed -label/-scopes/-output-env/
// -json and nothing that named a store, so it wrote the compiled default while
// the daemon read the argv store — the plaintext was printed once and the token
// 401'd everywhere, with nothing on either side saying why.
const (
	flagTokenFile       = "token-file"
	flagDaemonTokenFile = "dashboard-token_file"
)

// storeFlagDoc is the --token-file help line. Both spellings share it so the two
// cannot come to describe different behaviour.
const storeFlagDoc = "address this token store (an explicit path, e.g. /tmp/tokens.json) instead of the resolved dashboard.token_file; pass the daemon's --dashboard-token_file value to mint into the store the daemon reads"

// dashboardStorePath resolves the absolute file a `dashboard token` verb reads
// or writes, plus a short provenance note for the store notice ("" when the
// resolved config supplied the path).
//
// Precedence: an explicit --token-file value, then the resolved
// `dashboard.token_file` (already flag > env > file > default through
// lifecycle.Resolve), then the compiled default of SPEC-10 §3.4. Every branch
// expands through dashboard.ExpandTokenPath — the same helper the daemon's store
// uses — so a mint can never land in a differently-expanded file, and all four
// verbs go through this one function, so they cannot address different stores.
//
// explicitGiven distinguishes "no store flag" from "a store flag given an empty
// value": the second is refused rather than silently treated as the first.
func dashboardStorePath(res lifecycle.Resolved, explicit string, explicitGiven bool) (string, string, int) {
	if explicitGiven && explicit == "" {
		fmt.Fprintf(os.Stderr, "dashboard token: --%s was given an empty value; refusing to fall back to the resolved dashboard.token_file\n", flagTokenFile)
		return "", "", 13
	}
	if explicit != "" {
		if err := checkStorePathValue(explicit); err != nil {
			fmt.Fprintf(os.Stderr, "dashboard token: %v\n", err)
			return "", "", 13
		}
		abs, err := dashboard.ExpandTokenPath(explicit)
		if err != nil {
			fmt.Fprintf(os.Stderr, "dashboard token: %v\n", err)
			return "", "", 13
		}
		return abs, "--" + flagTokenFile, 0
	}
	path := res.Config.Dashboard.TokenFile
	if path == "" {
		def, err := defaultTokenPath()
		if err != nil {
			fmt.Fprintf(os.Stderr, "dashboard token: %v\n", err)
			return "", "", 13
		}
		path = def
	}
	abs, err := dashboard.ExpandTokenPath(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "dashboard token: %v\n", err)
		return "", "", 13
	}
	return abs, "", 0
}

// checkStorePathValue refuses a store value the daemon's own argv control would
// refuse, by RUNNING that control: scrub.MandatoryScan over the argv pair
// `--dashboard-token_file <value>` (lifecycle.ScanProcCmdline is the daemon's
// caller of the same function, SPEC-12 §3.2 rule 2).
//
// One rule, not two. SPEC-12 §2.5a has rule 9 leave an explicit path-shaped
// value alone and read every other shape as a secret, which is what keeps a
// pasted credential on argv a hard refusal (013). The whole point of the flag is
// that the CLI and the daemon address ONE store; a value the daemon cannot be
// booted with — a bare name (`scratch-store.json`), a relative word, a token —
// would put the two back on different files silently, and the store notice would
// echo the value itself. So the CLI applies the daemon's rule before it writes.
//
// The value is deliberately NOT echoed in the refusal: the same reason the
// boundary scanner never returns the offending bytes (SPEC-02 §3.4 point 3).
func checkStorePathValue(v string) error {
	if err := scrub.MandatoryScan(context.Background(), []byte("--"+flagDaemonTokenFile+" "+v)); err != nil {
		return fmt.Errorf("%w: --%s value is not an explicit path: %v (pass an absolute path such as /tmp/tokens.json, or set dashboard.token_file in the config file or TROUBLE_DASHBOARD_TOKEN_FILE; the value is not echoed here)", types.CodeLifecycle013, flagTokenFile, err)
	}
	return nil
}

// writeTokenEnv places TROUBLE_DASHBOARD_TOKEN=<plaintext> into the env file
// the daemon reads via [secrets] environment_file, replacing the variable's
// line (and any duplicate of it) when one is already present. It backs the
// --output-env flag of `trouble dashboard token create|rotate`.
//
// Why this exists: the TRBL-002 container image is distroless — no shell, no
// editor, no cp — so the operator has no way to author the 0600 env file
// inside the state volume, and every path that authors it from OUTSIDE fails
// a shipped rule (a bind mount keeps the invoking uid; docker cp lands the
// host uid; a compose secret mounts 0444). The mint is already the only code
// path that may handle token plaintext (SPEC-10 §3.2), so the mint writes the
// line itself: same uid, same act, file born 0600.
//
// File contract: a missing file is created (temp in the same directory, chmod
// 0600 BEFORE any content is written, fsync, rename — the token store's
// writeFile contract); an existing file must be a regular file no wider than
// 0600 or the write is refused (TROUBLE-LIFECYCLE-013's mode rule); an empty
// plaintext is refused outright.
func writeTokenEnv(path, plaintext string) error {
	if plaintext == "" {
		return fmt.Errorf("refusing to write an empty token into %s", path)
	}
	var old []byte
	if fi, err := os.Stat(path); err == nil {
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("env file %s is not a regular file", path)
		}
		if mode := fi.Mode().Perm(); mode&0o077 != 0 {
			return fmt.Errorf("env file %s mode is %04o, want 0600", path, mode)
		}
		old, err = os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read %s: %v", path, err)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat %s: %v", path, err)
	}
	line := "TROUBLE_DASHBOARD_TOKEN=" + plaintext
	var out []string
	replaced := false
	for _, l := range strings.Split(string(old), "\n") {
		if strings.HasPrefix(l, "TROUBLE_DASHBOARD_TOKEN=") {
			if !replaced {
				out = append(out, line)
				replaced = true
			}
			continue
		}
		out = append(out, l)
	}
	if !replaced {
		out = append(out, line)
	}
	if len(out) > 0 && out[0] == "" {
		out = out[1:] // a fresh file's leading "" from splitting ""
	}
	body := strings.Join(out, "\n")
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("env file dir %s: %v", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".trouble-env-*.tmp")
	if err != nil {
		return fmt.Errorf("temp in %s: %v", dir, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after a successful rename
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("chmod temp: %v", err)
	}
	if _, err := tmp.WriteString(body); err != nil {
		tmp.Close()
		return fmt.Errorf("write temp: %v", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync temp: %v", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp: %v", err)
	}
	return os.Rename(tmpName, path)
}

// defaultConfigPath mirrors the config_path default (SPEC-12 §3.1): the resolved
// config may override it, and every verb accepts --config.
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

// captureConfig removes the config-file selector from argv before a verb's own
// flag set parses, and remembers the path for resolve. Both documented
// spellings are consumed here: the operator form `--config <path>` (not a
// config key at all) and the mechanical key form `--config_path <path>`
// (SPEC-12 §2.5), which the verb parsers would otherwise reject as an unknown
// flag. resolve re-states the mechanical form so `config explain` still
// reports that a flag chose the path. The last spelling on argv wins, matching
// the daemon's splitConfigFlag.
func captureConfig(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--config" && i+1 < len(args):
			cfgPathOverride, cfgPathExplicit = args[i+1], true
			i++
			continue
		case strings.HasPrefix(args[i], "--config="):
			cfgPathOverride, cfgPathExplicit = strings.TrimPrefix(args[i], "--config="), true
			continue
		case args[i] == "--config_path" && i+1 < len(args):
			cfgPathOverride, cfgPathExplicit = args[i+1], true
			i++
			continue
		case strings.HasPrefix(args[i], "--config_path="):
			cfgPathOverride, cfgPathExplicit = strings.TrimPrefix(args[i], "--config_path="), true
			continue
		}
		out = append(out, args[i])
	}
	return out
}

// resolvedConfigPath is the config file `resolve` hands to lifecycle resolution:
// the explicit selection when one was given (even an empty or missing path,
// which resolution then refuses), else the config_path default. It is factored
// out so the dashboard token verbs can name the SAME file the daemon would read
// without re-deriving (or guessing) a path.
func resolvedConfigPath() string {
	if cfgPathExplicit {
		return cfgPathOverride
	}
	return defaultConfigPath()
}

// resolve loads the resolved config for a verb. A config problem is exit 13.
//
// An EXPLICIT selection (either spelling) goes through lifecycle.ResolveExplicit:
// a file the operator named must exist, be readable, be a regular file and
// carry configuration, or resolution refuses with TROUBLE-LIFECYCLE-018 naming
// the path (SPEC-12 §3.1g) — the same rule the daemon applies at boot. A
// missing file at the implicit default location stays an optional discovery
// and resolves from compiled defaults.
func resolve(args []string) (lifecycle.Resolved, int) {
	resolvedArgs := captureConfig(args)
	if cfgPathExplicit {
		// SPEC-12 §2.5: the mechanical spelling names the file AND stays a
		// resolved row, so re-state it for the precedence ladder now that the
		// verb parser has consumed it.
		resolvedArgs = append(resolvedArgs, "--config_path="+cfgPathOverride)
	}
	if stateRootOverride != "" {
		resolvedArgs = append(resolvedArgs, "--state_root", stateRootOverride)
	}
	stateRootOverride = ""
	resolveFn := lifecycle.Resolve
	if cfgPathExplicit {
		resolveFn = lifecycle.ResolveExplicit
	}
	res, err := resolveFn(resolvedArgs, os.Environ(), resolvedConfigPath())
	if err != nil {
		fmt.Fprintf(os.Stderr, "config: %v\n", err)
		return lifecycle.Resolved{}, 13
	}
	return res, 0
}

func cmdConfig(args []string) int {
	if len(args) == 0 || args[0] != "explain" {
		fmt.Fprint(os.Stderr, "usage: trouble config explain [--key K] [--json]\n")
		return 2
	}
	fs := flag.NewFlagSet("config explain", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	registerStateRootFlags(fs)
	key := fs.String("key", "", "show these keys only (comma-separated)")
	asJSON := fs.Bool("json", false, "machine-readable ConfigValue[]")
	asMarkdown := fs.Bool("markdown", false, "the generated configuration reference (docs/reference/config.md)")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if *asMarkdown {
		if *key != "" || *asJSON {
			fmt.Fprint(os.Stderr, "config explain: --markdown writes the whole reference; drop --key and --json\n")
			return 2
		}
		doc, err := lifecycle.ConfigReferenceMarkdown()
		if err != nil {
			fmt.Fprintf(os.Stderr, "config explain: %v\n", err)
			return 13
		}
		fmt.Print(doc)
		return 0
	}
	res, code := resolve(fs.Args())
	if code != 0 {
		return code
	}
	var keys []string
	if *key != "" {
		keys = strings.Split(*key, ",")
	}
	rows, err := lifecycle.Explain(res, keys)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config explain: %v\n", err)
		return 13
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rows); err != nil {
			fmt.Fprintf(os.Stderr, "config explain: %v\n", err)
			return 13
		}
		return 0
	}
	width := 0
	for _, r := range rows {
		if n := len(r.Key); n > width {
			width = n
		}
	}
	for _, r := range rows {
		val := fmt.Sprintf("%v", r.Value)
		if r.Redacted {
			val = "[REDACTED:config]"
		}
		fmt.Printf("%-*s  %-38s  %-8s  %s\n", width, r.Key, val, r.Source, r.SourceRef)
	}
	return 0
}

func cmdTopology(args []string) int {
	fs := flag.NewFlagSet("topology", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	registerStateRootFlags(fs)
	asJSON := fs.Bool("json", false, "machine-readable TopologyDecision[]")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	res, code := resolve(fs.Args())
	if code != 0 {
		return code
	}
	rows := lifecycle.TopologyDecisions(res.Config)
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rows); err != nil {
			fmt.Fprintf(os.Stderr, "topology: %v\n", err)
			return 13
		}
		return 0
	}
	for _, r := range rows {
		fmt.Printf("%s→%s  %s\n        keys: %s\n", r.From, r.To, r.Decision, strings.Join(r.ConfigKeys, ", "))
	}
	cfg := res.Config
	fmt.Printf("\ningest.bind=%s (zone %s) dashboard.bind=%s (zone %s)\n",
		cfg.Ingest.Bind, lifecycle.ZoneOf(cfg.Ingest.Bind, "ingest", lifecycle.AuthToken),
		cfg.Dashboard.Bind, lifecycle.ZoneOf(cfg.Dashboard.Bind, "dashboard", lifecycle.AuthLoopback))
	printOpenIncidents(res)
	return 0
}

// topologyIncidentLimit bounds the incident tail: the operator's next question
// after "what is this host" is "what is broken right now", and the tail is a
// console, not a page (TRBL-126).
const topologyIncidentLimit = 10

// printOpenIncidents renders the open incidents of this host's ledger by their
// subject, so the unit a failure is about is named in the same console that
// answers the topology question — no ledger read required of the operator.
//
// It is deliberately TEXT-ONLY: `trouble topology --json` is the documented
// []TopologyDecision machine contract (SPEC-12 §3.7) and adding a second shape
// to that array would break its consumers. Every failure to read is stated,
// never rendered as "no incidents": an empty list and an unreadable ledger are
// different facts.
func printOpenIncidents(res lifecycle.Resolved) {
	rootInfo, err := lifecycle.CheckStateRoot(res.Config)
	if err != nil {
		fmt.Printf("\nincidents: unreadable state root (%v)\n", err)
		return
	}
	incs, err := ledger.ReadOpenIncidents(filepath.Join(rootInfo.Path, "ledger"), topologyIncidentLimit)
	if err != nil {
		fmt.Printf("\nincidents: unreadable (%v)\n", err)
		return
	}
	fmt.Printf("\nincidents open (%d, newest first — subject names the unit and its message)\n", len(incs))
	for _, inc := range incs {
		subject := inc.Subject
		if subject == "" {
			// A signal that is not unit-scoped has no subject to compose; the
			// raw signature is the honest fallback every surface already carries.
			subject = "(no subject) " + inc.Sig
		}
		fmt.Printf("  %s  %-8s %-14s %-6s  %s\n", inc.ID, inc.Severity, inc.State, inc.Rung, subject)
	}
}

func cmdCheckStall(args []string) int {
	fs := flag.NewFlagSet("check-stall", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	healthURL := fs.String("health-url", "", "override the health URL (default: dashboard.bind + /health.json)")
	registerStateRootFlags(fs)
	asJSON := fs.Bool("json", false, "machine-readable verdict")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	res, code := resolve(fs.Args())
	if code != 0 {
		return code
	}
	cfg := res.Config

	if *healthURL != "" {
		cfg.HealthURL = *healthURL
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	verdict, err := lifecycle.StallCheck(ctx, cfg)
	if err != nil && verdict.Code == "" {
		fmt.Fprintf(os.Stderr, "check-stall: %v\n", err)
		return 13
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(verdict)
	} else {
		fmt.Printf("%s class=%s seq_age=%.0fs breaches=%d exit=%d\n", verdict.Code, verdict.Class, verdict.SeqAgeS, verdict.BreachCount, verdict.Exit)
		if verdict.Reason != "" {
			fmt.Printf("reason: %s\n", verdict.Reason)
		}
	}
	return verdict.Exit
}

func cmdEscalate(args []string) int {
	fs := flag.NewFlagSet("escalate", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	registerStateRootFlags(fs)
	unit := fs.String("unit", "", "the failing unit name (systemd %i)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *unit == "" {
		fmt.Fprint(os.Stderr, "usage: trouble escalate --unit NAME\n")
		return 2
	}
	res, code := resolve(fs.Args())
	if code != 0 {
		return code
	}
	if err := lifecycle.Escalate(context.Background(), res.Config, *unit); err != nil {
		fmt.Fprintf(os.Stderr, "escalate: %v\n", err)
		return 13
	}
	fmt.Printf("escalated %s\n", *unit)
	return 0
}

func cmdInstall(args []string) int {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	registerStateRootFlags(fs)
	scope := fs.String("scope", "", "user|system (default: from lifecycle.systemd_scope)")
	root := fs.String("root", "", "write the units into this unit root instead of the real one (tests)")
	checkOnly := fs.Bool("check", false, "verify the installation and the escalation wiring, write nothing")
	dryRun := fs.Bool("dry-run", false, "render and report, do not enable")
	force := fs.Bool("force", false, "install despite an unstamped build")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	res, code := resolve(fs.Args())
	if code != 0 {
		return code
	}
	rep, err := lifecycle.Install(res.Config, lifecycle.InstallOptions{
		Scope: *scope, Root: *root, Check: *checkOnly, DryRun: *dryRun, Force: *force,
	})
	for _, row := range rep.Rows {
		fmt.Fprintf(os.Stdout, "audit  %-28s %s\n", row.Key, row.SourceRef)
	}
	for _, u := range rep.Units {
		fmt.Fprintf(os.Stdout, "unit   %-28s -> %s\n", u, rep.UnitDir)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "install: %v\n", err)
		return 13
	}
	if rep.Degraded != "" {
		fmt.Fprintf(os.Stderr, "install degraded: %s\n", rep.Degraded)
	}
	fmt.Printf("install ok: %d units, dir=%s\n", len(rep.Units), rep.UnitDir)
	return 0
}

func cmdUpgrade(args []string) int {
	fs := flag.NewFlagSet("upgrade", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	registerStateRootFlags(fs)
	to := fs.String("to", "", "new binary path")
	rollback := fs.Bool("rollback", false, "restore backups/bin/<newest> and restart")
	wait := fs.Duration("wait", 0, "READY deadline after the restart (default: lifecycle.upgrade_ready_timeout)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	res, code := resolve(fs.Args())
	if code != 0 {
		return code
	}
	plan := lifecycle.UpgradeOptions{To: *to, Rollback: *rollback}
	if *wait > 0 {
		plan.Wait = types.Duration(wait.String())
	}
	if err := lifecycle.RunUpgrade(context.Background(), res.Config, plan); err != nil {
		fmt.Fprintf(os.Stderr, "upgrade: %v\n", err)
		return 13
	}
	fmt.Printf("upgrade ok (to=%s rollback=%v)\n", *to, *rollback)
	return 0
}

func cmdDashboard(args []string) int {
	if len(args) < 2 || args[0] != "token" {
		fmt.Fprint(os.Stderr, "usage: trouble dashboard token create|rotate|revoke|list [--token-file PATH]\n")
		return 2
	}
	verb, rest := args[1], args[2:]
	fs := flag.NewFlagSet("dashboard token "+verb, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	registerStateRootFlags(fs)
	label := fs.String("label", "", "token label (becomes Actor.ID on writes, e.g. dash-write@laptop)")
	scopes := fs.String("scopes", "", "comma-separated: read,write,autonomy")
	asJSON := fs.Bool("json", false, "machine-readable output (list only)")
	// outputEnv exists for shell-less images (distroless TRBL-002 image): the
	// mint writes TROUBLE_DASHBOARD_TOKEN=<plaintext> into the 0600 env file
	// itself, so no operator step has to edit a file the container uid cannot
	// have produced on a filesystem with no shell, editor or cp. Empty keeps
	// the v0.1 contract: stdout only, the operator places the line.
	outputEnv := fs.String("output-env", "", "also write TROUBLE_DASHBOARD_TOKEN=<plaintext> into this 0600 env file (the daemon's [secrets] environment_file)")
	// The store-addressing flag, in both spellings (TRBL-081); see
	// dashboardStorePath for the precedence and why the two share one variable.
	var storeFlag string
	fs.StringVar(&storeFlag, flagTokenFile, "", storeFlagDoc)
	fs.StringVar(&storeFlag, flagDaemonTokenFile, "", "alias of --"+flagTokenFile+", spelled the way the daemon takes it on argv (SPEC-12 §2.5a)")
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	// Which spelling the operator used is not interesting; THAT they used one is:
	// an empty value then means "I named a store and my variable was empty",
	// which dashboardStorePath refuses instead of falling back silently.
	var storeGiven bool
	fs.Visit(func(f *flag.Flag) {
		if f.Name == flagTokenFile || f.Name == flagDaemonTokenFile {
			storeGiven = true
		}
	})
	res, code := resolve(fs.Args())
	if code != 0 {
		return code
	}
	// SPEC-10 §3.2: the shipped default is a ~/ path, resolved with the same
	// helper the daemon's store uses (a CLI-only expansion is how a minted token
	// ended up 401ing as TROUBLE-DASHBOARD-002). An explicit --token-file wins
	// over the resolved config; dashboardStorePath owns that precedence.
	path, storeSrc, code := dashboardStorePath(res, storeFlag, storeGiven)
	if code != 0 {
		return code
	}

	if verb == "list" {
		return listTokens(os.Stdout, os.Stderr, path, *asJSON, configDeclaredStore(resolvedConfigPath()), storeSrc)
	}

	// Which store this verb addresses, and the divergence warning when the
	// resolved config names a different one (TRBL-063). Printed before the
	// write so the path is on screen even if the store write then fails.
	storeNotice(os.Stderr, verb, path, configDeclaredStore(resolvedConfigPath()), storeSrc)

	// The plaintext is shown exactly once, here: this is the only code path in
	// the repository that can mint a dashboard token (SPEC-10 §3.2).
	store, err := dashboard.LoadTokenStore(path, nil, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "dashboard token: %v\n", err)
		return 13
	}
	switch verb {
	case "create":
		if *label == "" || *scopes == "" {
			fmt.Fprint(os.Stderr, "usage: trouble dashboard token create --label LABEL --scopes read[,write][,autonomy] [--token-file PATH]\n")
			return 2
		}
		sc, err := parseScopes(*scopes)
		if err != nil {
			fmt.Fprintf(os.Stderr, "dashboard token create: %v\n", err)
			return 2
		}
		tok, plaintext, err := store.Mint(*label, sc, time.Now())
		if err != nil {
			fmt.Fprintf(os.Stderr, "dashboard token create: %v\n", err)
			return 13
		}
		if err := store.Save(); err != nil {
			fmt.Fprintf(os.Stderr, "dashboard token create: %v\n", err)
			return 13
		}
		if *outputEnv != "" {
			if err := writeTokenEnv(*outputEnv, plaintext); err != nil {
				fmt.Fprintf(os.Stderr, "dashboard token create: %v\n", err)
				return 13
			}
			fmt.Fprintf(os.Stderr, "wrote TROUBLE_DASHBOARD_TOKEN to %s (0600)\n", *outputEnv)
		}
		fmt.Println(plaintext)
		fmt.Fprintf(os.Stderr, "token %q created with scopes %v; the plaintext above is shown once and is not recoverable\n", tok.ID, scopeStrings(tok.Scopes))
		return 0
	case "rotate":
		if *label == "" {
			fmt.Fprint(os.Stderr, "usage: trouble dashboard token rotate --label LABEL [--token-file PATH]\n")
			return 2
		}
		tok, plaintext, err := store.Rotate(*label, time.Now())
		if err != nil {
			fmt.Fprintf(os.Stderr, "dashboard token rotate: %v\n", err)
			return 13
		}
		if err := store.Save(); err != nil {
			fmt.Fprintf(os.Stderr, "dashboard token rotate: %v\n", err)
			return 13
		}
		if *outputEnv != "" {
			if err := writeTokenEnv(*outputEnv, plaintext); err != nil {
				fmt.Fprintf(os.Stderr, "dashboard token rotate: %v\n", err)
				return 13
			}
			fmt.Fprintf(os.Stderr, "wrote TROUBLE_DASHBOARD_TOKEN to %s (0600)\n", *outputEnv)
		}
		fmt.Println(plaintext)
		fmt.Fprintf(os.Stderr, "%q revoked, %q minted (no grace window)\n", *label, tok.ID)
		return 0
	case "revoke":
		if *label == "" {
			fmt.Fprint(os.Stderr, "usage: trouble dashboard token revoke --label LABEL [--token-file PATH]\n")
			return 2
		}
		if err := store.Revoke(*label, time.Now()); err != nil {
			fmt.Fprintf(os.Stderr, "dashboard token revoke: %v\n", err)
			return 13
		}
		if err := store.Save(); err != nil {
			fmt.Fprintf(os.Stderr, "dashboard token revoke: %v\n", err)
			return 13
		}
		fmt.Printf("revoked %s\n", *label)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "unknown dashboard token verb %q\n", verb)
		return 2
	}
}

// tokenFileView is the on-disk wrapper (SPEC-10 §3.2). The CLI reads it for
// `list` because the store deliberately exposes no list API: the file is the
// audit record and reading it must not require a live server.
type tokenFileView struct {
	Version int           `json:"version"`
	Tokens  []types.Token `json:"tokens"`
}

func listTokens(stdout, stderr io.Writer, path string, asJSON bool, cfgDeclaredStore, src string) int {
	// The read side owes the same feedback as the mint: which store was read,
	// and the divergence warning when the config names another one. An operator
	// debugging a 401 needs to know the list they are looking at is not the
	// daemon's store (TRBL-063).
	storeNotice(stderr, "list", path, cfgDeclaredStore, src)
	b, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(stderr, "dashboard token list: %v\n", err)
		return 13
	}
	var tf tokenFileView
	if err := json.Unmarshal(b, &tf); err != nil {
		fmt.Fprintf(stderr, "dashboard token list: %v\n", err)
		return 13
	}
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(tf.Tokens)
		return 0
	}
	for _, t := range tf.Tokens {
		state := "active"
		if t.Revoked {
			state = "revoked"
		}
		fmt.Fprintf(stdout, "%-28s %-22s %-9s created=%s last_used=%s\n", t.ID, strings.Join(scopeStrings(t.Scopes), ","), state, t.CreatedTS, t.LastUsedTS)
	}
	return 0
}

func parseScopes(in string) ([]types.Scope, error) {
	out := make([]types.Scope, 0, 3)
	for _, raw := range strings.Split(in, ",") {
		s := strings.TrimSpace(raw)
		switch types.Scope(s) {
		case types.ScopeRead, types.ScopeWrite, types.ScopeAutonomy:
			out = append(out, types.Scope(s))
		case "":
		default:
			return nil, fmt.Errorf("unknown scope %q (read|write|autonomy)", s)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no scopes given")
	}
	return out, nil
}

func scopeStrings(sc []types.Scope) []string {
	out := make([]string, 0, len(sc))
	for _, s := range sc {
		out = append(out, string(s))
	}
	return out
}
