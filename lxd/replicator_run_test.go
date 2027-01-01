package main

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestReplicatorFailureSummary(t *testing.T) {
	message, reported := replicatorFailureSummary(4, 0, map[string]string{})
	assert.Equal(t, "Replication of 0 out of 4 instances failed", message)
	assert.Empty(t, reported)

	message, reported = replicatorFailureSummary(4, 2, map[string]string{"c2": "Profile not found", "c1": "Network not found"})
	assert.Equal(t, `Replication of 2 out of 4 instances failed: "c1": Network not found; "c2": Profile not found`, message)
	assert.Equal(t, map[string]string{"c1": "Network not found", "c2": "Profile not found"}, reported)

	instanceErrs := map[string]string{}
	for i := range replicatorReportedFailuresLimit + 2 {
		instanceErrs[fmt.Sprintf("c%d", i)] = "boom"
	}

	message, reported = replicatorFailureSummary(7, 7, instanceErrs)
	assert.Equal(t, `Replication of 7 out of 7 instances failed: "c0": boom; "c1": boom; "c2": boom; "c3": boom; "c4": boom (and 2 more)`, message)
	assert.Len(t, reported, replicatorReportedFailuresLimit)
}
