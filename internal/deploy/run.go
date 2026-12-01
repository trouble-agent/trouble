package deploy

// run.go — the bounded command runner. The deploy action and the receipt
// re-probe are the ONLY processes this package opens, and only for the argv
// the operator declared: never a shell string, never an invented command. A
// run's output is never recorded — the receipt is the revision match plus the
// receipt command's exit, and an action's failure says its exit, not its
// bytes.

import (
	"context"
	"fmt"
	"os/exec"
	"time"

	"github.com/trouble-agent/trouble/internal/types"
)

// runner is the process seam: production executes the argv; tests may inject.
type runner interface {
	// Run executes argv argv-style (no shell) under timeout and returns the
	// process's exit code (-1 when it did not complete: timeout, refused,
	// no such file) plus the elapsed milliseconds. The returned error carries
	// the exit fact, never the child's output.
	Run(ctx context.Context, argv []string, timeout time.Duration) (exit int, ms int64, err error)
}

// sysRunner is the production implementation.
type sysRunner struct{}

func (sysRunner) Run(ctx context.Context, argv []string, timeout time.Duration) (int, int64, error) {
	if len(argv) == 0 {
		return -1, 0, newErr(types.CodeDeploy005, "empty command argv")
	}
	start := time.Now()
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, argv[0], argv[1:]...)
	err := cmd.Run()
	ms := time.Since(start).Milliseconds()
	if err == nil {
		return 0, ms, nil
	}
	if ee, ok := err.(*exec.ExitError); ok {
		code := ee.ExitCode()
		return code, ms, fmt.Errorf("command argv[0]=%s exited %d after %dms", argv[0], code, ms)
	}
	return -1, ms, fmt.Errorf("command argv[0]=%s did not complete (%v) after %dms", argv[0], err, ms)
}
