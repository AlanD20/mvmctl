package cli_test

import (
	"context"
	"io"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/cli"
	"mvmctl/internal/infra/event"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/testutil"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/errs"
)

func TestResourcePullSelector(t *testing.T) {
	tests := []struct {
		name        string
		args        []string
		wantVersion string
		wantError   string
	}{
		{name: "bare type", args: []string{"firecracker"}},
		{name: "bare type flag", args: []string{"--type", "firecracker"}},
		{name: "composite selector", args: []string{"firecracker:6.1"}, wantVersion: "6.1"},
		{name: "version flag", args: []string{"firecracker", "--version", "6.1"}, wantVersion: "6.1"},
		{name: "split flags", args: []string{"--type", "firecracker", "--version", "6.1"}, wantVersion: "6.1"},
		{
			name:        "matching duplicates",
			args:        []string{"firecracker:6.1", "--type", "firecracker", "--version", "6.1"},
			wantVersion: "6.1",
		},
		{name: "missing type", args: []string{"--version", "6.1"}, wantError: "specify a type"},
		{name: "empty positional type", args: []string{":6.1"}, wantError: "selector type cannot be empty"},
		{
			name:      "empty positional version",
			args:      []string{"firecracker:"},
			wantError: "selector version cannot be empty",
		},
		{name: "empty type flag", args: []string{"firecracker", "--type="}, wantError: "--type requires"},
		{name: "empty version flag", args: []string{"firecracker:6.1", "--version="}, wantError: "--version requires"},
		{name: "type conflict", args: []string{"firecracker", "--type", "other"}, wantError: "conflicts with --type"},
		{
			name:      "version conflict",
			args:      []string{"firecracker:6.1", "--version", "6.2"},
			wantError: "conflicts with --version",
		},
	}

	commands := map[string]func(record func(string, string)) *cobra.Command{
		"image": func(record func(string, string)) *cobra.Command {
			return cli.NewImageCmd(&testutil.MockImageAPI{
				ImagePullFunc: func(
					_ context.Context, input inputs.ImagePullInput, _ event.OnProgressCallback,
				) (*model.ImageItem, error) {
					record(input.Type, input.Version)
					return &model.ImageItem{Name: "test-image"}, nil
				},
			}, nil)
		},
		"kernel": func(record func(string, string)) *cobra.Command {
			return cli.NewKernelCmd(&testutil.MockKernelAPI{
				KernelPullFunc: func(
					_ context.Context, input inputs.KernelPullInput, _ event.OnProgressCallback,
				) (*model.KernelItem, error) {
					record(input.KernelType, input.Version)
					return &model.KernelItem{Name: "test-kernel"}, nil
				},
			}, nil)
		},
	}

	for resource, newCommand := range commands {
		for _, tt := range tests {
			t.Run(resource+"/"+tt.name, func(t *testing.T) {
				var selector []string
				cmd := newCommand(func(pullType, version string) {
					selector = []string{pullType, version}
				})
				cmd.SetOut(io.Discard)
				cmd.SetErr(io.Discard)
				cmd.SetArgs(append([]string{"pull"}, tt.args...))

				err := cmd.Execute()
				if tt.wantError != "" {
					var validationErr *errs.DomainError
					require.ErrorAs(t, err, &validationErr)
					require.Equal(t, errs.CodeValidationFailed, validationErr.Code)
					require.ErrorContains(t, validationErr, tt.wantError)
					require.Nil(t, selector, "invalid syntax must fail before invoking the API")
					return
				}

				require.NoError(t, err)
				require.Equal(t, []string{"firecracker", tt.wantVersion}, selector)
			})
		}
	}
}
