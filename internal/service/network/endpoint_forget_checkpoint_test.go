package network

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"mvmctl/internal/lib/instancerecord"
)

func TestEndpointRetirementChecksExactCleanedCheckpoint(t *testing.T) {
	t.Parallel()
	// A fenced generation 3 has only the terminal journal from launch 1.
	const currentGeneration = 3
	admittedRaw := []byte("admitted terminal topology from launch 1")
	admitted := topologyCheckpoint(1, true, admittedRaw)

	tests := map[string]struct {
		record     topologyJournalRecord
		raw        []byte
		checkpoint *instancerecord.TopologyCheckpoint
		allowed    bool
	}{
		"exact predecessor": {
			record: topologyJournalRecord{Lifecycle: topologyCleaned, LaunchGeneration: 1},
			raw:    admittedRaw, checkpoint: &admitted, allowed: true,
		},
		"prior journal without persisted admission": {
			record: topologyJournalRecord{Lifecycle: topologyCleaned, LaunchGeneration: 1},
			raw:    admittedRaw,
		},
		"replaced predecessor": {
			record: topologyJournalRecord{Lifecycle: topologyCleaned, LaunchGeneration: 1},
			raw:    []byte("changed terminal topology"), checkpoint: &admitted,
		},
		"nonterminal journal": {
			record: topologyJournalRecord{Lifecycle: topologyCleaning, LaunchGeneration: 1},
			raw:    admittedRaw, checkpoint: &admitted,
		},
		"record present after admitted absence": {
			record: topologyJournalRecord{Lifecycle: topologyCleaned, LaunchGeneration: 1},
			raw:    admittedRaw, checkpoint: &instancerecord.TopologyCheckpoint{},
		},
		"legacy exact generation": {
			record:  topologyJournalRecord{Lifecycle: topologyCleaned, LaunchGeneration: currentGeneration},
			allowed: true,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got := endpointCheckpointMatches(tc.record, tc.raw, currentGeneration, tc.checkpoint)
			assert.Equal(t, tc.allowed, got)
		})
	}
}
