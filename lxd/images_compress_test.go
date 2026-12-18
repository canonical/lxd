package main

import (
	"io"
	"strings"
	"testing"
)

// Test_compressFile_refusesInvalidCommand checks that an invalid command is refused before anything is run.
// The nil first argument makes the test panic if the compression command is ever prepared.
func Test_compressFile_refusesInvalidCommand(t *testing.T) {
	tests := []struct {
		compress string
		expected string
	}{
		{"", "No compression algorithm specified"},
		{"   ", "No compression algorithm specified"},
		{"ls", `Invalid compression algorithm "ls"`},
		{"gzip --keep", `Invalid compression argument "--keep"`},
		{"gzip -1 --keep", `Invalid compression argument "--keep"`},
	}

	for _, test := range tests {
		err := compressFile(nil, test.compress, strings.NewReader(""), io.Discard)
		if err == nil || err.Error() != test.expected {
			t.Errorf("compressFile(%q) error = %v, want %q", test.compress, err, test.expected)
		}
	}
}
