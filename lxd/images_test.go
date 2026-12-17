package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestCloneProperties checks that the image upload properties are always a new, writable map
// and that the image metadata properties are not modified.
func TestCloneProperties(t *testing.T) {
	props := cloneProperties(nil)
	assert.NotNil(t, props)
	props["added"] = "value"

	imageProps := map[string]string{"os": "ubuntu"}
	props = cloneProperties(imageProps)
	assert.Equal(t, imageProps, props)

	props["added"] = "value"
	assert.Equal(t, map[string]string{"os": "ubuntu"}, imageProps)
}
