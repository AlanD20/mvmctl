package jailer

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/lib/privilegedwire"
	"mvmctl/pkg/errs"
)

func TestDelayedLaunchOperationsPreserveReplacementAuthority(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	authority, root := newTestInstanceAuthority(t)
	caller := testInstanceCaller()
	lifecycle := &VMLifecycleServer{instances: authority}
	broker := &VMAPIBrokerServer{instances: authority}
	first := testActiveInstanceRecord(false)
	pending := launchReceipt(first)

	// Exercise the real record transitions with simulated process identities.
	cleaning, err := beginInstanceCleanup(caller, first)
	require.NoError(t, err)
	stopped, err := completeInstanceCleanup(cleaning)
	require.NoError(t, err)
	writeTestAuthorityRecord(t, root, stopped)
	_, err = lifecycle.Abort(ctx, caller.uid, caller.gid, pending)
	require.NoError(t, err, "cleanup of the same stopped generation remains retryable")
	_, err = lifecycle.Stop(ctx, caller.uid, caller.gid, VMStopRequest{VMID: stopped.vmID})
	require.NoError(t, err, "owner stop accepts the current VM without a receipt")

	locators := testLaunchProcessLocators(false)
	locators.process.pid++
	locators.process.startTimeTicks++
	launching, err := registerLaunchingInstanceRecord(caller, testLaunchIntent(false), locators,
		testReleaseIdentity(), &stopped)
	require.NoError(t, err)
	replacement, err := activateInstanceRecord(launching, testActiveIdentity(false))
	require.NoError(t, err)
	writeTestAuthorityRecord(t, root, replacement)

	_, err = broker.WaitReady(ctx, caller.uid, caller.gid, pending)
	require.ErrorContains(t, err, "VM launch receipt no longer matches root authority")
	_, err = lifecycle.Abort(ctx, caller.uid, caller.gid, pending)
	require.ErrorContains(t, err, "VM launch receipt no longer matches root authority")
	_, err = lifecycle.Remove(ctx, caller.uid, caller.gid, VMRemoveRequest{
		VMID: pending.VMID, Force: true, Launch: &pending,
	})
	require.ErrorContains(t, err, "VM launch receipt no longer matches root authority")
	locked, err := authority.lockOwnedInstance(ctx, caller, pending.VMID)
	require.NoError(t, err)
	defer func() { require.NoError(t, locked.Release(ctx)) }()
	assertInstanceRecordEqual(t, replacement, locked.record)
}

func TestLaunchFailureReceiptRequiresAuthoritativeResponse(t *testing.T) {
	ctx := t.Context()
	request := validVMLaunchRequest()
	receipt := launchReceipt(testLaunchingInstanceRecordWithRelay(false))
	request.VMID = receipt.VMID
	failure := WithLaunchFailureReceipt(errs.New(errs.CodeFirecrackerSpawnError, "cleanup remains pending",
		errs.WithDetails(map[string]any{"record_replaced": true})), receipt)
	var encoded bytes.Buffer
	require.NoError(t, privilegedwire.EncodeError(ctx, &encoded, VMLaunchAction, failure))
	for _, eof := range []bool{false, true} {
		client := &VMLifecycleClient{transport: newTrustedReleaseClient(&fakeTrustedReleaseExchange{
			outcome: trustedReleaseExchangeOutcome{response: encoded.Bytes(), started: true, responseEOF: eof},
		})}
		got, err := client.Launch(ctx, request)
		require.Error(t, err)
		if eof {
			assert.Equal(t, receipt, got)
			assert.Equal(t, true, errs.AsDomainError(err).Details["record_replaced"])
		} else {
			assert.Empty(t, got)
		}
	}
}
