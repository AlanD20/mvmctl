package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"mvmctl/internal/service/privileged"
)

func TestRun_RoutesPrivilegedInvocationBeforeNormalInitialization(t *testing.T) {
	sentinel := errors.New("privileged sentinel")
	privilegedCalls := 0
	normalCalls := 0

	exitCode := run(context.Background(), []string{privileged.Marker, "unknown"}, entrypoints{
		privileged: func(context.Context, []string) error {
			privilegedCalls++
			return sentinel
		},
		normal: func() int {
			normalCalls++
			return 0
		},
	})

	assert.Equal(t, 1, exitCode)
	assert.Equal(t, 1, privilegedCalls)
	assert.Zero(t, normalCalls)
}

// Rationale: Unsupported protocol versions must remain inside the reserved
// boundary instead of falling through to Cobra or user-state initialization.
func TestRun_RoutesUnsupportedPrivilegedVersionToFailClosedEntry(t *testing.T) {
	privilegedCalls := 0
	normalCalls := 0

	exitCode := run(context.Background(), []string{"__mvm_privileged_v999", "unknown"}, entrypoints{
		privileged: func(context.Context, []string) error {
			privilegedCalls++
			return nil
		},
		normal: func() int {
			normalCalls++
			return 0
		},
	})

	assert.Zero(t, exitCode)
	assert.Equal(t, 1, privilegedCalls)
	assert.Zero(t, normalCalls)
}

func TestRun_RoutesOrdinaryArgumentsToNormalCLI(t *testing.T) {
	privilegedCalls := 0
	normalCalls := 0

	exitCode := run(context.Background(), []string{"vm", "list"}, entrypoints{
		privileged: func(context.Context, []string) error {
			privilegedCalls++
			return nil
		},
		normal: func() int {
			normalCalls++
			return 7
		},
	})

	assert.Equal(t, 7, exitCode)
	assert.Zero(t, privilegedCalls)
	assert.Equal(t, 1, normalCalls)
}

func TestRun_OrdinaryCommandsOwnTheirArguments(t *testing.T) {
	for name, args := range map[string][]string{
		"exec selector":         {"--debug=false", "exec", "host", "init"},
		"exec flag value":       {"--debug", "exec", "--user", "host", "vm-a", "reset"},
		"exec guest payload":    {"--verbose", "exec", "vm-a", "--", "host", "reset"},
		"exec malformed prefix": {"--debug", "false", "--", "exec", "vm-a", "host", "install-system"},
		"copy sources":          {"--json", "cp", "host", "install-system", "vm-a:/tmp/"},
		"copy separator":        {"cp", "--", "host", "install-system", "vm-a:/tmp/"},
		"binary alias":          {"--verbose", "binary", "rm", "host", "install-system"},
		"ordinary host":         {"host", "info", "--", "install-system"},
		"ordinary help":         {"--debug", "help", "exec", "host", "init"},
	} {
		t.Run(name, func(t *testing.T) {
			exit := run(t.Context(), args, entrypoints{normal: func() int { return 7 }})
			assert.Equal(t, 7, exit)
		})
	}
}

func TestRun_RoutesSystemInstallBeforeNormalInitialization(t *testing.T) {
	sentinel := errors.New("system install sentinel")
	installCalls := 0
	normalCalls := 0

	exitCode := run(context.Background(), []string{"host", "install-system"}, entrypoints{
		systemInstall: func(_ context.Context, args []string) error {
			installCalls++
			assert.Equal(t, []string{"host", "install-system"}, args)
			return sentinel
		},
		normal: func() int {
			normalCalls++
			return 0
		},
	})

	assert.Equal(t, 1, exitCode)
	assert.Equal(t, 1, installCalls)
	assert.Zero(t, normalCalls, "app.Initialize and Cobra must be unreachable")
}

func TestRun_RoutesMalformedSystemInstallWithoutNormalFallthrough(t *testing.T) {
	tests := [][]string{
		{"host", "install-system", "unexpected"},
		{"host", "--verbose", "install-system"},
		{"--debug", "host", "install-system", "--force"},
		{"--debug", "false", "host", "install-system"},
		{"host", "--unknown", "value", "install-system"},
		{"host", "--", "install-system"},
		{"--", "host", "install-system"},
		{"--debug", "false", "false", "host", "install-system"},
		{"--debug", "false", "--", "host", "install-system"},
	}

	for _, args := range tests {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			installCalls := 0
			normalCalls := 0
			exitCode := run(context.Background(), args, entrypoints{
				systemInstall: func(_ context.Context, got []string) error {
					installCalls++
					assert.Equal(t, args, got)
					return errors.New("malformed")
				},
				normal: func() int {
					normalCalls++
					return 0
				},
			})

			assert.Equal(t, 1, exitCode)
			assert.Equal(t, 1, installCalls)
			assert.Zero(t, normalCalls)
		})
	}
}

func TestRun_RoutesGuestControlWorkerBeforeNormalInitialization(t *testing.T) {
	for _, args := range [][]string{{"__mvm_guest_control_worker_v1", "unexpected"}, {"__mvm_guest_control_worker_v999"}} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			calls := 0
			exitCode := run(t.Context(), args, entrypoints{
				guestControlWorker: func(context.Context, []string) error { calls++; return errors.New("private worker refused") },
				normal:             func() int { t.Fatal("private worker entered application initialization"); return 0 },
			})
			assert.Equal(t, 1, exitCode)
			assert.Equal(t, 1, calls)
		})
	}
}
