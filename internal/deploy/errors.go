package deploy

// errors.go — the deploy leg's typed refusals (SPEC-08 §3.12a). The leg is
// config-gated per repo, and a repo without a declared deploy path is refused
// with a TYPED error the caller can target with errors.As — never a silent
// skip. Every refusal the leg takes is also one deploy_refused record
// (AC-37), so the audit trail holds what the API surfaced.

import (
	"fmt"
	"strconv"

	"github.com/trouble-agent/trouble/internal/types"
)

// NotConfiguredError is the typed refusal for a repo the leg was asked to
// deploy but whose operator declared no matching [[deploy.targets]] row
// (SPEC-08 §3.12a). The gate is the refusal: the leg does not guess a binary
// or invent a command.
type NotConfiguredError struct {
	Repo string
}

func (e *NotConfiguredError) Error() string {
	return string(types.CodeDeploy003) + ": no declared deploy target for repo " + strconv.Quote(e.Repo)
}

// ErrorCode names the code the refusal carries (SPEC-INDEX §5 rule 3: a code a
// caller sees is also mirrored into the record that describes the failure).
func (e *NotConfiguredError) ErrorCode() types.ErrorCode { return types.CodeDeploy003 }

// Error carries a deploy-area code for every other refusal (disabled leg,
// invalid declaration or request, probe/action/receipt failures).
type Error struct {
	Code types.ErrorCode
	Msg  string
}

func (e *Error) Error() string { return string(e.Code) + ": " + e.Msg }

// ErrorCode names the refusal's code.
func (e *Error) ErrorCode() types.ErrorCode { return e.Code }

// newErr builds the typed error.
func newErr(code types.ErrorCode, format string, args ...any) *Error {
	return &Error{Code: code, Msg: fmt.Sprintf(format, args...)}
}
