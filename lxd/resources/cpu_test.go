package resources

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseCpusetInvalid(t *testing.T) {
	for _, value := range []string{"3-1", "0-1,5-4"} {
		_, err := ParseCpuset(value)
		assert.Error(t, err, "value=%q", value)

		_, err = ParseNumaNodeSet(value)
		assert.Error(t, err, "value=%q", value)
	}

	cpus, err := ParseCpuset("0-2,4")
	require.NoError(t, err)
	assert.Equal(t, []int64{0, 1, 2, 4}, cpus)
}

func TestParseCpusetBounded(t *testing.T) {
	for _, value := range []string{"8192", "0-8192", "0-99999999999", "99999999999"} {
		_, err := ParseCpuset(value)
		assert.Error(t, err, "value=%q", value)

		_, err = ParseNumaNodeSet(value)
		assert.Error(t, err, "value=%q", value)
	}

	cpus, err := ParseCpuset("8191")
	require.NoError(t, err)
	assert.Equal(t, []int64{8191}, cpus)
}
