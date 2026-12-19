package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestImagePostProperties checks that the image upload properties are always a new, writable map
// and that neither the token metadata nor the image metadata properties are modified.
func TestImagePostProperties(t *testing.T) {
	imageProps := map[string]string{"os": "ubuntu"}

	var nilStringMap map[string]string
	var nilAnyMap map[string]any

	tests := []struct {
		name     string
		token    any
		image    map[string]string
		expected map[string]string
		wantErr  bool
	}{
		{name: "absent", token: nil, image: imageProps, expected: map[string]string{"os": "ubuntu"}},
		{name: "absent without image properties", token: nil, image: nil, expected: map[string]string{}},
		{name: "nil string map", token: nilStringMap, image: imageProps, expected: map[string]string{"os": "ubuntu"}},
		{name: "nil any map", token: nilAnyMap, image: nil, expected: map[string]string{}},
		{name: "string map", token: map[string]string{"a": "b"}, image: imageProps, expected: map[string]string{"a": "b"}},
		{name: "any map", token: map[string]any{"a": "b"}, image: imageProps, expected: map[string]string{"a": "b"}},
		{name: "any map with non-string value", token: map[string]any{"a": 1}, wantErr: true},
		{name: "invalid type", token: "foo", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			props, err := imagePostProperties(tt.token, tt.image)
			if tt.wantErr {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.expected, props)

			// The result must be writable without modifying the inputs.
			props["added"] = "value"
			assert.Equal(t, map[string]string{"os": "ubuntu"}, imageProps)

			tokenProps, ok := tt.token.(map[string]string)
			if ok && tokenProps != nil {
				assert.NotContains(t, tokenProps, "added")
			}
		})
	}
}
