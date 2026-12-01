package types

// SPEC-08 deploy-leg error codes (TROUBLE-DEPLOY-001..006) and their classes,
// per SPEC-08 §3.12a and SPEC-INDEX §3.5. Declared in their own file so the
// deploy area never edits another area's declaration block; the classes merge
// into CodeClass at init.

const (
	CodeDeploy001 ErrorCode = "TROUBLE-DEPLOY-001" // permanent: deploy leg disabled by config
	CodeDeploy002 ErrorCode = "TROUBLE-DEPLOY-002" // permanent: invalid [deploy] declaration or deploy request
	CodeDeploy003 ErrorCode = "TROUBLE-DEPLOY-003" // permanent: repo has no declared deploy target (typed NotConfiguredError)
	CodeDeploy004 ErrorCode = "TROUBLE-DEPLOY-004" // permanent: revision probe failed (binary missing/unreadable or no vcs.revision)
	CodeDeploy005 ErrorCode = "TROUBLE-DEPLOY-005" // transient: deploy action failed (non-zero exit or timeout)
	CodeDeploy006 ErrorCode = "TROUBLE-DEPLOY-006" // permanent: post-deploy receipt mismatch (revision behind or fault still reproduces)
)

// DeployCodeClass is the SPEC-08 §3.12a class column.
var DeployCodeClass = map[ErrorCode]ErrorClass{
	CodeDeploy001: ErrClassPermanent,
	CodeDeploy002: ErrClassPermanent,
	CodeDeploy003: ErrClassPermanent,
	CodeDeploy004: ErrClassPermanent,
	CodeDeploy005: ErrClassTransient,
	CodeDeploy006: ErrClassPermanent,
}

func init() {
	for code, class := range DeployCodeClass {
		CodeClass[code] = class
	}
}
