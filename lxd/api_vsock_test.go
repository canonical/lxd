package main

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/shared/api"
)

func TestAgentAuthStart(t *testing.T) {
	const vsockID = 1000

	dones := make([]func(), 0, agentAuthMax)
	for range agentAuthMax {
		done, err := agentAuthStart(vsockID)
		require.NoError(t, err)
		dones = append(dones, done)
	}

	_, err := agentAuthStart(vsockID)
	assert.True(t, api.StatusErrorCheck(err, http.StatusTooManyRequests))

	// Other VMs have their own limit.
	done, err := agentAuthStart(vsockID + 1)
	require.NoError(t, err)
	done()

	dones[0]()
	done, err = agentAuthStart(vsockID)
	require.NoError(t, err)
	done()

	for _, done := range dones[1:] {
		done()
	}

	assert.NotContains(t, agentAuths, vsockID)
}
