package results

// MutationEffect describes the evidence available for an individual target.
type MutationEffect string

const (
	MutationAcknowledged MutationEffect = "acknowledged"
	MutationAbsent       MutationEffect = "already_absent"
	MutationUnknown      MutationEffect = "unknown"
	MutationUnattempted  MutationEffect = "unattempted"
)

// MutationOutcome pairs a target identity with its effect and any failure.
type MutationOutcome struct {
	ID     string
	Name   string
	Effect MutationEffect
	Err    error
}

// MutationBatchError preserves target outcomes alongside the command's original error.
type MutationBatchError struct {
	Outcomes []MutationOutcome
	Cause    error
}

func (err *MutationBatchError) Error() string { return err.Cause.Error() }
func (err *MutationBatchError) Unwrap() error { return err.Cause }
