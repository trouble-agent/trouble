package deploy

// probe.go — the receipt probe's one hard fact: which commit the binary was
// built from. `debug/buildinfo` reads the file's own build info — the
// `vcs.revision` setting a `go build` stamps inside a git checkout — so the
// probe answers for the RUNNING binary without asking the daemon or the repo.

import (
	"debug/buildinfo"
	"strings"

	"github.com/trouble-agent/trouble/internal/types"
)

// probe is the revision seam: production reads build info; tests inject a
// fake (the fixture-binary tests use a content probe instead).
type probe interface {
	// Revision reports the vcs.revision the binary carries, or a typed
	// TROUBLE-DEPLOY-004 error when the file cannot be read or was built
	// unstamped.
	Revision(binaryPath string) (string, error)
}

// buildInfoProbe is the production implementation.
type buildInfoProbe struct{}

// Revision reads the binary's build info.
func (buildInfoProbe) Revision(binaryPath string) (string, error) {
	bi, err := buildinfo.ReadFile(binaryPath)
	if err != nil {
		return "", newErr(types.CodeDeploy004, "cannot read build info of %s: %v", binaryPath, err)
	}
	for _, kv := range bi.Settings {
		if kv.Key != "vcs.revision" {
			continue
		}
		if kv.Value == "" {
			break
		}
		return strings.ToLower(strings.TrimSpace(kv.Value)), nil
	}
	return "", newErr(types.CodeDeploy004,
		"binary %s carries no vcs.revision: it was built unstamped — build it with `make bin` from the repo checkout", binaryPath)
}

// commitMatches reports whether the binary's revision and the expected merge
// commit are the same commit: both are hex shas, compared case-insensitively
// over the full value the binary stamps (the caller passes the full sha).
func commitMatches(revision, mergeCommit string) bool {
	if mergeCommit == "" {
		return false
	}
	return strings.EqualFold(revision, strings.ToLower(strings.TrimSpace(mergeCommit)))
}
