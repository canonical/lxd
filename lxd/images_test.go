package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/shared/api"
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

// TestImagePostExpiry checks that the expiry date is accepted in its in-memory and JSON decoded form.
func TestImagePostExpiry(t *testing.T) {
	expiry := time.Date(2030, 1, 2, 3, 4, 5, 6, time.UTC)

	got, err := imagePostExpiry(expiry)
	require.NoError(t, err)
	assert.Equal(t, expiry, got)

	got, err = imagePostExpiry(expiry.Format(time.RFC3339Nano))
	require.NoError(t, err)
	assert.True(t, expiry.Equal(got))

	_, err = imagePostExpiry("invalid")
	require.Error(t, err)

	_, err = imagePostExpiry(nil)
	require.Error(t, err)

	_, err = imagePostExpiry(42)
	require.Error(t, err)
}

// TestImagePostAliases checks that the aliases are accepted in their in-memory and JSON decoded form.
func TestImagePostAliases(t *testing.T) {
	expected := []api.ImageAlias{{Name: "foo", Description: "bar"}}

	got, err := imagePostAliases(expected)
	require.NoError(t, err)
	assert.Equal(t, expected, got)

	got, err = imagePostAliases([]any{map[string]any{"name": "foo", "description": "bar"}})
	require.NoError(t, err)
	assert.Equal(t, expected, got)

	got, err = imagePostAliases(nil)
	require.NoError(t, err)
	assert.Empty(t, got)

	_, err = imagePostAliases("invalid")
	require.Error(t, err)
}
