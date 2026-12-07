package api

import (
	"context"
	"maps"
	"slices"
	"strings"

	"mvmctl/internal/service/firewall"
	"mvmctl/pkg/api/results"
	"mvmctl/pkg/errs"
)

func removeRootPolicySelections(
	ctx context.Context, identifiers []string,
	selectPolicy func(context.Context, firewall.PolicyRemovalRequest) (firewall.PolicyRemovalResult, error),
) error {
	first := identifiers[0]
	targets := []firewall.PolicyRemovalRequest{{PolicyID: first}}
	if slices.ContainsFunc(identifiers, func(identifier string) bool { return identifier != first }) {
		// Check every distinct selector before changing any policy. Each request stays bounded,
		// independent of either the inventory size or the number of CLI arguments.
		seen := make(map[string]bool, len(identifiers))
		resolved := make(map[string]firewall.PolicyRemovalRequest, len(identifiers))
		for _, identifier := range identifiers {
			if seen[identifier] {
				continue
			}
			seen[identifier] = true
			selection, err := selectPolicy(ctx, firewall.PolicyRemovalRequest{PolicyID: identifier, Inspect: true})
			if err != nil {
				return err
			}
			match, found := resolved[selection.PolicyID]
			if found && match.Incarnation != selection.Incarnation {
				return errs.New(errs.CodePolicyAlreadyExists, "policy incarnation changed during removal preflight")
			}
			// Of aliases of one exact ID, rechecking the shortest prefix covers all the others.
			if !found || len(identifier) < len(match.PolicyID) {
				resolved[selection.PolicyID] = firewall.PolicyRemovalRequest{
					PolicyID: identifier, MatchID: selection.PolicyID, Incarnation: selection.Incarnation,
				}
			}
		}
		targets = slices.Collect(maps.Values(resolved))
		slices.SortFunc(targets, func(a, b firewall.PolicyRemovalRequest) int {
			return strings.Compare(a.MatchID, b.MatchID)
		})
	}
	return removePolicyTargets(ctx, targets, func(target firewall.PolicyRemovalRequest) string {
		if target.MatchID != "" {
			return target.MatchID
		}
		return target.PolicyID
	}, func(ctx context.Context, target firewall.PolicyRemovalRequest) (results.MutationEffect, error) {
		if _, err := selectPolicy(ctx, target); err != nil {
			domain := errs.AsDomainError(err)
			if domain != nil && (domain.Code == errs.CodePolicyNotFound || domain.Code == errs.CodePolicyAmbiguous ||
				domain.Code == errs.CodePolicyAlreadyExists) {
				return results.MutationUnattempted, err
			}
			return remoteMutationFailure(err), err
		}
		return results.MutationAcknowledged, nil
	})
}
