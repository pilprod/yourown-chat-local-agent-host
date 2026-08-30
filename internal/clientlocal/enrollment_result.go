package clientlocal

import "fmt"

// EnrollmentStoredCleanupWarning reports that the single-use enrollment RPC
// and durable publish both succeeded, but local transport or lease cleanup
// returned an error. Callers must treat enrollment as stored and must not retry
// the consumed credential.
type EnrollmentStoredCleanupWarning struct {
	err error
}

// NewEnrollmentStoredCleanupWarning preserves a post-success cleanup failure
// without converting a completed single-use enrollment into a retryable error.
func NewEnrollmentStoredCleanupWarning(err error) *EnrollmentStoredCleanupWarning {
	return &EnrollmentStoredCleanupWarning{err: err}
}

func (warning *EnrollmentStoredCleanupWarning) Error() string {
	if warning == nil || warning.err == nil {
		return "managed enrollment was stored; local cleanup status is unknown; do not retry the enrollment credential"
	}
	return fmt.Sprintf("managed enrollment was stored; local cleanup failed; do not retry the enrollment credential: %v", warning.err)
}

func (warning *EnrollmentStoredCleanupWarning) Unwrap() error {
	if warning == nil {
		return nil
	}
	return warning.err
}
