package cli_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"mvmctl/internal/cli"
)

func TestPrepareInvocationUsesCommandFlagGrammar(t *testing.T) {
	for _, test := range []struct {
		name       string
		args       []string
		structured bool
		metadata   bool
	}{
		{name: "global flag", args: []string{"--json", "vm", "ls"}, structured: true},
		{name: "command flag", args: []string{"network", "floating-ip", "ls", "--json"}, structured: true},
		{name: "explicit false", args: []string{"--json", "vm", "ls", "--json=false"}},
		{
			name:       "JSON after unknown flag",
			args:       []string{"cache", "prune", "--nonexistent-category", "--json"},
			structured: true,
		},
		{
			name: "false after unknown flag",
			args: []string{"--json", "cache", "prune", "--nonexistent-category", "--json=false"},
		},
		{
			name: "string flag value after unknown flag",
			args: []string{"vm", "create", "test", "--nonexistent-option", "--image", "--json"},
		},
		{name: "string flag value", args: []string{"vm", "create", "test", "--image", "--json"}},
		{name: "guest command flag", args: []string{"exec", "test", "--", "tool", "--json"}},
		{name: "guest help flag", args: []string{"exec", "test", "--", "tool", "--help"}},
		{name: "domain help", args: []string{"network", "floating-ip", "--help", "--json"}, metadata: true, structured: true},
		{name: "root version", args: []string{"--json", "--version"}, metadata: true, structured: true},
		{name: "domain version option", args: []string{"image", "pull", "alpine", "--version", "3.23"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, structured := cli.PrepareInvocation(test.args)
			assert.Equal(t, test.structured, structured)
			assert.Equal(t, test.metadata, root != nil)
		})
	}
}
