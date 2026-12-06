package firewall

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTrafficPolicyRemovalMatchesCapturedOwnership(t *testing.T) {
	for name, tc := range map[string]struct {
		currentClaim, currentIncarnation string
		claim, incarnation               string
		want                             bool
	}{
		"matching unclaimed receipt":  {"", "old", "", "old", true},
		"recreated unclaimed grant":   {"", "new", "", "old", false},
		"unclaimed vs workflow grant": {"workflow", "old", "", "old", false},
		"matching workflow receipt":   {"workflow", "old", "workflow", "old", true},
		"recreated workflow grant":    {"workflow", "new", "workflow", "old", false},
		"pending claim recovery":      {"workflow", "new", "workflow", "", true},
		"foreign pending claim":       {"other", "new", "workflow", "", false},
		"unconditional caller":        {"workflow", "new", "", "", true},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, matchesTrafficPolicyRemoval(
				tc.currentClaim, tc.currentIncarnation, tc.claim, tc.incarnation,
			))
		})
	}
}
