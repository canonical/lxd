package device

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestUnixValidOctalFileMode(t *testing.T) {
	for _, value := range []string{"", "0660", "660", "7777"} {
		assert.NoError(t, unixValidOctalFileMode(value), "Mode %q", value)
	}

	// File type bits, such as those of a block device, cannot be set through the mode.
	for _, value := range []string{"060660", "020660", "10000", "abc"} {
		assert.Error(t, unixValidOctalFileMode(value), "Mode %q", value)
	}
}
