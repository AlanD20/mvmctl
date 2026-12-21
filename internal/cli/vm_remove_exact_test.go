package cli

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestVMRemoveExactRejectsInvalidIDsBeforeDispatch(t *testing.T) {
	// The nil API is unreachable for requests refused by command admission.
	for name, ids := range map[string][]string{
		"prefix":       {"abcd"},
		"uppercase":    {strings.Repeat("A", 32)},
		"multiple IDs": {strings.Repeat("a", 32), strings.Repeat("b", 32)},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := newVMRemoveCmd(nil)
			cmd.SetArgs(append([]string{"--exact-id", "--force"}, ids...))
			require.Error(t, cmd.ExecuteContext(t.Context()))
		})
	}
}
