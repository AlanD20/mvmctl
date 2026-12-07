package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRunCLIHelpAndVersionDoNotCreateCache(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "cache")
	t.Setenv("MVM_CACHE_DIR", cache)

	for _, test := range []struct {
		name string
		args []string
	}{
		{name: "root help"},
		{name: "domain help flag", args: []string{"network", "floating-ip", "--help"}},
		{name: "help subcommand", args: []string{"help", "vm", "create"}},
		{name: "version flag", args: []string{"--version"}},
		{name: "version subcommand in JSON", args: []string{"version", "--json"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			original := os.Args
			t.Cleanup(func() { os.Args = original })
			os.Args = append([]string{"mvm"}, test.args...)

			require.Zero(t, runCLI())
			_, err := os.Lstat(cache)
			require.ErrorIs(t, err, os.ErrNotExist, "metadata commands must not initialize the cache")
		})
	}
}
