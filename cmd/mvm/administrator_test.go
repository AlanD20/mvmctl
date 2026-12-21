package main

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/app"
	"mvmctl/internal/cli/common"
)

func TestHostAdministratorHelpFormsMatchWithoutRunningOperations(t *testing.T) {
	for _, action := range []string{"init", "reset", "install-system"} {
		t.Run(action, func(t *testing.T) {
			var flagUsage, subcommandUsage bytes.Buffer
			entry := func(context.Context, string, string, bool) (*app.HostAdministratorResult, error) {
				t.Fatal("administrator help invoked an operation")
				return nil, nil
			}
			require.Zero(t, runHostAdministrator(t.Context(), []string{"host", action, "--help"}, entry, &flagUsage))
			require.Zero(
				t,
				runHostAdministrator(t.Context(), []string{"help", "host", action}, entry, &subcommandUsage),
			)
			require.Equal(t, flagUsage.String(), subcommandUsage.String())
			assert.Contains(t, flagUsage.String(), "mvm host "+action)
			assert.Equal(t, action == "reset", bytes.Contains(flagUsage.Bytes(), []byte("--force")))
			assert.Equal(t, action != "install-system", bytes.Contains(flagUsage.Bytes(), []byte("--operator")))
			assert.Equal(t, action != "install-system", bytes.Contains(flagUsage.Bytes(), []byte("--json")))
			if action != "install-system" {
				for _, args := range [][]string{{"--help", "host", action}, {"host", "--help", action}} {
					var precedingFlagUsage bytes.Buffer
					require.Zero(t, runHostAdministrator(t.Context(), args, entry, &precedingFlagUsage))
					assert.Equal(t, flagUsage.String(), precedingFlagUsage.String())
				}
			}
		})
	}
}

func TestRun_AdministratorHelpNeverReachesBootstrapOrNormalInitialization(t *testing.T) {
	for _, args := range [][]string{
		{"host", "install-system", "--help"},
		{"host", "install-system", "-h"},
		{"help", "host", "install-system"},
		{"--json", "help", "host", "init"},
		{"help", "host", "init"},
		{"help", "host", "reset"},
		{"--help", "host", "init"},
		{"host", "--help", "reset"},
	} {
		exit := run(t.Context(), args, entrypoints{
			systemInstall: func(context.Context, []string) error { t.Fatal("help invoked installer"); return nil },
			normal:        func() int { t.Fatal("help entered ordinary initialization"); return 1 },
		})
		assert.Zero(t, exit, args)
	}
}

func TestHostAdministratorKeepsTypedOptionsAndOutput(t *testing.T) {
	t.Cleanup(func() { common.BeginOutput(false) })
	var stdout bytes.Buffer
	entry := func(_ context.Context, action, operator string, force bool) (*app.HostAdministratorResult, error) {
		assert.Equal(t, "reset", action)
		assert.Equal(t, "alice", operator)
		assert.True(t, force)
		return nil, nil
	}
	args := []string{"--json", "host", "reset", "--operator=alice", "-f"}
	require.Zero(t, runHostAdministrator(t.Context(), args, entry, &stdout))
	var envelope common.OutputEnvelope
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &envelope))
	assert.Equal(t, "success", envelope.Status)

	stdout.Reset()
	args = []string{"host", "init", "--help", "--json"}
	require.Zero(t, runHostAdministrator(t.Context(), args, nil, &stdout))
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &envelope))
	assert.Equal(t, "success", envelope.Status)
	assert.Contains(t, envelope.Data, "text")

	stdout.Reset()
	args = []string{"host", "init", "--help", "--json=false"}
	require.Zero(t, runHostAdministrator(t.Context(), args, nil, &stdout))
	assert.Contains(t, stdout.String(), "Usage:")
	assert.False(t, json.Valid(stdout.Bytes()))

	stdout.Reset()
	args = []string{"--json", "host", "reset", "--force", "unexpected"}
	require.Equal(t, 1, runHostAdministrator(t.Context(), args, nil, &stdout))
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &envelope))
	require.NotNil(t, envelope.Error)
	assert.Equal(t, "error", envelope.Status)
	assert.Contains(t, envelope.Error.Message, "unexpected host administrator arguments")
}

func TestRun_AdministratorActionComesBeforeOperatorValue(t *testing.T) {
	calls := 0
	exit := run(t.Context(), []string{"host", "init", "--operator", "install-system"}, entrypoints{
		hostAdministrator: func(_ context.Context, action, operator string, force bool) (*app.HostAdministratorResult, error) {
			calls++
			assert.Equal(t, "init", action)
			assert.Equal(t, "install-system", operator)
			assert.False(t, force)
			return nil, nil
		},
		systemInstall: func(context.Context, []string) error { t.Fatal("operator value invoked installer"); return nil },
		normal:        func() int { t.Fatal("administrator command entered ordinary initialization"); return 1 },
	})
	assert.Zero(t, exit)
	assert.Equal(t, 1, calls)
}

func TestRun_MalformedAdministratorInvocationsStayBeforeOrdinaryInitialization(t *testing.T) {
	for _, args := range [][]string{
		{"host", "init", "--force"},
		{"--debug", "host", "init"},
		{"host", "reset"},
		{"host", "init", "--operator", "--json"},
		{"host", "init", "--operator", "alice", "--operator", "bob"},
		{"host", "--", "init"},
		{"host", "init", "--"},
		{"help", "host", "--", "init"},
		{"host", "reset", "--force", "unexpected"},
		{"host", "init", "--help", "unexpected"},
	} {
		exit := run(t.Context(), args, entrypoints{
			hostAdministrator: func(context.Context, string, string, bool) (*app.HostAdministratorResult, error) {
				t.Fatal("malformed command invoked an operation")
				return nil, nil
			},
			normal: func() int { t.Fatal("malformed command entered ordinary initialization"); return 0 },
		})
		assert.Equal(t, 1, exit, args)
	}
}
