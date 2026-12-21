package api

import (
	"context"
	"errors"

	"mvmctl/pkg/api/results"
	"mvmctl/pkg/errs"
)

type mutationOutcomes []results.MutationOutcome

func (outcomes *mutationOutcomes) record(id string, effect results.MutationEffect, err error) {
	*outcomes = append(*outcomes, results.MutationOutcome{ID: id, Effect: effect, Err: err})
}

func (outcomes mutationOutcomes) failure(id string, effect results.MutationEffect, err error) error {
	outcomes.record(id, effect, err)
	return outcomes.wrap(err)
}

func (outcomes mutationOutcomes) wrap(err error) error {
	if err == nil || len(outcomes) == 0 {
		return err
	}
	return &results.MutationBatchError{Outcomes: outcomes, Cause: err}
}

// remoteMutationFailure depends only on explicit delivery evidence. An error
// from an attempted receiver call can leave the mutation outcome uncertain.
func remoteMutationFailure(err error) results.MutationEffect {
	var domain *errs.DomainError
	if errors.As(err, &domain) && domain.Details["process_started"] == false {
		return results.MutationUnattempted
	}
	return results.MutationUnknown
}

// removePolicyTargets preserves the caller's resolution order and fails fast.
func removePolicyTargets[T any](
	ctx context.Context,
	targets []T,
	identity func(T) string,
	remove func(context.Context, T) (results.MutationEffect, error),
) error {
	outcomes := make(mutationOutcomes, 0, len(targets))
	for _, target := range targets {
		id := identity(target)
		if err := ctx.Err(); err != nil {
			return outcomes.failure(id, results.MutationUnattempted, err)
		}
		effect, err := remove(ctx, target)
		if err != nil {
			return outcomes.failure(id, effect, err)
		}
		outcomes.record(id, effect, nil)
	}
	return nil
}
