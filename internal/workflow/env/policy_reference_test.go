package env_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	envpkg "mvmctl/internal/workflow/env"
)

func TestResolveSpecPolicyVMReferences(t *testing.T) {
	const declaration = `version: "1"
vm:
  source:
    existing: client
  destination:
    existing: server
exec_policy:
  allow:
    source_vm: "@vm:source"
    destination_vm: "@vm:destination"
    target_user: runner
    depends_on:
      - "@vm:source"
      - "@vm:destination"
traffic_policy:
  allow:
    source_labels:
      role: client
    destination_vm: "@vm:destination"
    protocol: tcp
    port: 8080
    depends_on:
      - "@vm:destination"
`

	for _, test := range []struct {
		name        string
		declaration string
		wantError   string
	}{
		{name: "both policies retain exact references", declaration: declaration},
		{
			name:        "wrong resource kind",
			declaration: strings.Replace(declaration, `source_vm: "@vm:source"`, `source_vm: "@network:source"`, 1),
			wantError:   "invalid @vm:step reference",
		},
		{
			name:        "missing VM dependency",
			declaration: strings.Replace(declaration, "      - \"@vm:source\"\n", "", 1),
			wantError:   "requires an explicit depends_on path",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "workflow.yaml")
			require.NoError(t, os.WriteFile(path, []byte(test.declaration), 0600))
			spec, _, err := envpkg.ResolveSpec(t.Context(), path, nil)
			if test.wantError != "" {
				require.ErrorContains(t, err, test.wantError)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "@vm:source", spec.Steps["exec_policy"]["allow"]["source_vm"])
			require.Equal(t, "@vm:destination", spec.Steps["exec_policy"]["allow"]["destination_vm"])
			require.Equal(t, "@vm:destination", spec.Steps["traffic_policy"]["allow"]["destination_vm"])
		})
	}
}
