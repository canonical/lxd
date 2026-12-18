//go:build linux

package linux

import (
	"bytes"
	"io"
	"testing"

	"golang.org/x/sys/unix"
)

func TestCreateSealedMemfd(t *testing.T) {
	tests := []struct {
		name    string
		content []byte
	}{
		{name: "Empty", content: []byte{}},
		{name: "NUL separated", content: []byte("a\x00--\x00\x00b\nc\x00")},
		{name: "Large", content: bytes.Repeat([]byte("x"), 1<<20)},
	}

	wantSeals := unix.F_SEAL_WRITE | unix.F_SEAL_SHRINK | unix.F_SEAL_GROW | unix.F_SEAL_SEAL

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, err := CreateSealedMemfd("test", tt.content)
			if err != nil {
				t.Fatalf("Failed creating sealed memfd: %v", err)
			}

			defer func() { _ = f.Close() }()

			got, err := io.ReadAll(io.NewSectionReader(f, 0, int64(len(tt.content))+1))
			if err != nil {
				t.Fatalf("Failed reading memfd: %v", err)
			}

			if !bytes.Equal(got, tt.content) {
				t.Fatalf("Content mismatch: got %d bytes, want %d bytes", len(got), len(tt.content))
			}

			seals, err := unix.FcntlInt(f.Fd(), unix.F_GET_SEALS, 0)
			if err != nil {
				t.Fatalf("Failed getting seals: %v", err)
			}

			if seals&wantSeals != wantSeals {
				t.Fatalf("Missing seals: got %#x, want %#x", seals, wantSeals)
			}

			_, err = f.WriteAt([]byte("y"), 0)
			if err == nil {
				t.Fatal("Expected write to sealed memfd to fail")
			}

			err = f.Truncate(int64(len(tt.content)) + 1)
			if err == nil {
				t.Fatal("Expected growing sealed memfd to fail")
			}
		})
	}
}
