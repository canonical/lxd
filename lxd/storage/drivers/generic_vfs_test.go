package drivers

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCustomVolumeTarTransformArg(t *testing.T) {
	assert.Equal(
		t,
		`--transform=s/^backup\/volume($|\/)/.\1/xS`,
		customVolumeTarTransformArg("backup/volume"),
	)

	// Snapshot names permitted by ValidVolumeName may contain regex metacharacters
	// (including unmatched '[', '.', '+', '$', '^', and ';').
	assert.Equal(
		t,
		`--transform=s/^backup\/volume-snapshots\/v1\.0\+\[test;\(a\)\$foo\^bar($|\/)/.\1/xS`,
		customVolumeTarTransformArg("backup/volume-snapshots/v1.0+[test;(a)$foo^bar"),
	)
}
