package cli_test

import (
	"io"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/cli"
	"mvmctl/internal/testutil"
)

func TestResourceListsRejectUnexpectedOperand(t *testing.T) {
	tests := []struct {
		cmd  *cobra.Command
		verb string
	}{
		{cli.NewVMCmd(&testutil.MockVMAPI{}, nil), "ls"},
		{cli.NewVMCmd(&testutil.MockVMAPI{}, nil), "ps"},
		{cli.NewSnapshotCmd(&testutil.MockSnapshotAPI{}), "ls"},
		{cli.NewImageCmd(&testutil.MockImageAPI{}, nil), "ls"},
		{cli.NewKernelCmd(&testutil.MockKernelAPI{}, nil), "ls"},
		{cli.NewBinaryCmd(&testutil.MockBinaryAPI{}, nil), "ls"},
		{cli.NewKeyCmd(&testutil.MockKeyAPI{}, nil), "ls"},
	}

	for _, tt := range tests {
		t.Run(tt.cmd.Name()+" "+tt.verb, func(t *testing.T) {
			tt.cmd.SetOut(io.Discard)
			tt.cmd.SetErr(io.Discard)
			tt.cmd.SetArgs([]string{tt.verb, "unexpected"})
			require.ErrorContains(t, tt.cmd.Execute(), `unknown command "unexpected"`)
		})
	}
}
