package agent

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/guestcontrolwire"
)

func TestGuestControlAliasResealsInterruptedReceiptTransitions(t *testing.T) {
	for _, lifetime := range []guestcontrolwire.Lifetime{guestcontrolwire.Finite, guestcontrolwire.Persistent} {
		t.Run(string(lifetime), func(t *testing.T) {
			ctx := t.Context()
			primary := aliasPrimarySnapshot()
			kernel := &aliasTestKernel{state: aliasPrimarySnapshot()}
			store := aliasTestStore(t)
			aliases := aliasTestManager(t, kernel, store)
			var failSync atomic.Bool
			syncFailure := errors.New("injected guest alias directory sync failure")
			store.syncDirectory = func(fd int) error {
				if failSync.Load() {
					return syncFailure
				}
				return unix.Fsync(fd)
			}
			t.Cleanup(func() { failSync.Store(false) })

			session, err := aliases.beginSession(ctx)
			require.NoError(t, err)
			started := aliasNow(t)
			request, response := aliasSelfRequest(guestcontrolwire.Associate, 8, 60_000)
			resource := request.Input.ResourceID
			operator := operatorAliasSnapshot()
			operator.Aliases[0].ResourceID = resource
			operator.Aliases[0].Generation = response.Result.Generation
			install := func() error {
				if lifetime == guestcontrolwire.Persistent {
					return aliases.syncOperatorAliases(ctx, session, operator)
				}
				return aliases.reconcile(ctx, session, started, request, response)
			}

			failSync.Store(true)
			require.ErrorIs(t, install(), syncFailure)
			pending, _, found, err := store.read(ctx, resource)
			require.NoError(t, err)
			require.True(t, found)
			require.False(t, pending.Installed)
			require.Equal(t, uint64(1), pending.Revision)
			require.Equal(t, session, pending.Session)
			require.Equal(t, lifetime, pending.Lifetime)
			require.ErrorIs(t, install(), syncFailure)
			observed, err := kernel.snapshot(ctx)
			require.NoError(t, err)
			require.Equal(t, primary, observed, "an unsealed install intent cannot change addresses")
			failSync.Store(false)
			require.NoError(t, install())
			installed, _, found, err := store.read(ctx, resource)
			require.NoError(t, err)
			require.True(t, found)
			require.True(t, installed.Installed)
			require.Equal(t, pending.Revision+1, installed.Revision)
			require.Equal(t, pending.Address.Label, installed.Address.Label)
			require.Equal(t, pending.Link, installed.Link)
			require.Equal(t, pending.Primary, installed.Primary)
			withAlias, err := kernel.snapshot(ctx)
			require.NoError(t, err)
			require.Equal(t, append(primary.Addresses, installed.Address), withAlias.Addresses)
			require.Equal(t, primary.Routes, withAlias.Routes)

			renew, renewed := aliasSelfRequest(guestcontrolwire.Renew, installed.Generation, 120_000)
			if lifetime == guestcontrolwire.Persistent {
				session, err = aliases.beginSession(ctx)
				require.NoError(t, err)
			}
			update := func() error {
				if lifetime == guestcontrolwire.Persistent {
					return aliases.syncOperatorAliases(ctx, session, operator)
				}
				return aliases.reconcile(ctx, session, started, renew, renewed)
			}
			failSync.Store(true)
			require.ErrorIs(t, update(), syncFailure)
			visible, _, found, err := store.read(ctx, resource)
			require.NoError(t, err)
			require.True(t, found)
			want := installed
			want.Revision++
			want.Session = session
			if lifetime == guestcontrolwire.Finite {
				want.Deadline = started + uint64(120*time.Second)
			}
			require.Equal(t, want, visible)
			require.ErrorIs(t, update(), syncFailure)
			failSync.Store(false)
			require.NoError(t, update())
			durable, _, found, err := store.read(ctx, resource)
			require.NoError(t, err)
			require.True(t, found)
			require.GreaterOrEqual(t, durable.Revision, visible.Revision)
			want.Revision = durable.Revision
			require.Equal(t, want, durable)
			require.Equal(t, durable, aliasRecord(aliases, resource))
			observed, err = kernel.snapshot(ctx)
			require.NoError(t, err)
			require.Equal(t, withAlias, observed, "receipt replay must preserve the exact installed address")

			release := controlTestRequest(guestcontrolwire.Release)
			release.Input.ExpectedGeneration = durable.Generation
			released := controlTestResponse(release)
			released.Result.IPv4 = durable.Address.IP.String()
			remove := func() error {
				if lifetime == guestcontrolwire.Persistent {
					operator.Aliases = []guestcontrolwire.FloatingIPAlias{}
					return aliases.syncOperatorAliases(ctx, session, operator)
				}
				return aliases.reconcile(ctx, session, started, release, released)
			}
			failSync.Store(true)
			require.ErrorIs(t, remove(), syncFailure)
			observed, err = kernel.snapshot(ctx)
			require.NoError(t, err)
			require.Equal(t, primary, observed)
			require.ErrorIs(t, remove(), syncFailure, "missing receipt still needs directory sync")
			failSync.Store(false)
			require.NoError(t, remove())
			receipts, err := store.list(ctx)
			require.NoError(t, err)
			require.Empty(t, receipts)
			require.Zero(t, aliasRecordCount(aliases))
			observed, err = kernel.snapshot(ctx)
			require.NoError(t, err)
			require.Equal(t, primary, observed)
		})
	}
}
