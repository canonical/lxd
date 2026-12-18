package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestUploadSpaceTracker(t *testing.T) {
	tracker := &uploadSpaceTracker{reserved: map[string]int64{}}

	// First upload reserves the full remaining project budget while streaming.
	r1 := tracker.reserve("p1", 100)
	assert.Equal(t, int64(100), r1.Budget())

	// A concurrent upload in the same project sees zero remaining budget.
	r2 := tracker.reserve("p1", 100)
	assert.Equal(t, int64(0), r2.Budget())
	r2.Release()

	// Another project's budget is independent.
	rOther := tracker.reserve("p2", 50)
	assert.Equal(t, int64(50), rOther.Budget())
	rOther.Release()

	// Once r1 finishes streaming 40 bytes, shrinking returns 60 bytes to the project.
	r1.Shrink(40)
	r3 := tracker.reserve("p1", 100)
	assert.Equal(t, int64(60), r3.Budget())

	// Release is idempotent and restores the full budget once all uploads finish.
	r1.Release()
	r1.Release()
	r3.Release()

	r4 := tracker.reserve("p1", 100)
	assert.Equal(t, int64(100), r4.Budget())
	r4.Release()

	// Unlimited budget (-1) does not reserve or block.
	rUnlim := tracker.reserve("p1", -1)
	assert.Equal(t, int64(-1), rUnlim.Budget())
	rUnlim.Shrink(10)
	rUnlim.Release()
}
