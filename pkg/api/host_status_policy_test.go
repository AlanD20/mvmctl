package api

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/service/hostpolicy"
	"mvmctl/pkg/errs"
)

func TestHostCheckReadinessReportsCancelledProbe(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	probe := (&Operation{}).HostCheckReadiness(ctx)
	require.Len(t, probe.Critical, 1)
	assert.Equal(t, "host_detection", probe.Critical[0].Name)
	assert.Equal(t, context.Canceled.Error(), probe.Critical[0].Message)
	assert.False(t, probe.Critical[0].Passed)
}

type unavailableHostPolicy struct{ err error }

func (observer unavailableHostPolicy) Observe(context.Context) (hostpolicy.ObserveResult, error) {
	return hostpolicy.ObserveResult{}, observer.err
}

func TestHostStatusCheckRejectsUnconfirmedPolicy(t *testing.T) {
	for name, err := range map[string]error{
		"root unavailable":    errs.New(errs.CodePrivilegeRequired, "root observation unavailable"),
		"omitted observation": nil,
	} {
		t.Run(name, func(t *testing.T) {
			op := &Operation{hostPolicyObserver: unavailableHostPolicy{err: err}}
			status, statusErr := op.HostStatusCheck(t.Context())
			assert.Error(t, statusErr)
			assert.Nil(t, status, "unavailable authority must not produce a confirmed absence status")
			if err != nil {
				assert.ErrorIs(t, statusErr, err)
			}
		})
	}
}
