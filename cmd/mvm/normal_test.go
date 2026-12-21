package main

import (
	"os"
	"path/filepath"
	"testing"

	"mvmctl/internal/core/key"
	"mvmctl/internal/infra"
	"mvmctl/internal/lib/db"
	"mvmctl/internal/lib/model"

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

func TestRunCLICompletesStoredKeys(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("MVM_CACHE_DIR", cache)
	database := db.New(filepath.Join(cache, infra.MVMDBFilename))
	defer database.Close()
	_, err := database.RunMigrationsCtx(t.Context())
	require.NoError(t, err)
	require.NoError(t, key.NewRepository(database.DB()).Upsert(t.Context(), &model.SSHKeyItem{
		ID: "SHA256:fixture", Fingerprint: "SHA256:fixture", Name: "release-key", IsPresent: true,
	}))
	for _, request := range []string{"__complete", "__completeNoDesc"} {
		t.Run(request, func(t *testing.T) {
			out, err := os.CreateTemp(cache, "completion-*")
			require.NoError(t, err)
			originalArgs, originalOutput := os.Args, os.Stdout
			defer func() { os.Args, os.Stdout = originalArgs, originalOutput; out.Close() }()
			os.Args = []string{"mvm", request, "key", "rm", "release-"}
			os.Stdout = out
			require.Zero(t, runCLI())
			response, err := os.ReadFile(out.Name())
			require.NoError(t, err)
			require.Contains(t, string(response), "release-key\n")
		})
	}
}
