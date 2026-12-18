package dnsmasq

import (
	"bufio"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
)

func Test_staticAllocationFileName(t *testing.T) {
	projectName := "test.project"
	instanceName := "test-instance"
	deviceName := "test/.-_--.device"
	fileName := StaticAllocationFileName(projectName, instanceName, deviceName)
	assert.Equal(t, "test.project_test-instance.test-.--_----.device", fileName)

	// Device "bar_c1.eth0" of "foo" in the default project must not share the file of "eth0" of "c1" in "foo.bar".
	assert.NotEqual(t, StaticAllocationFileName("foo.bar", "c1", "eth0"), StaticAllocationFileName("default", "foo", "bar_c1.eth0"))
}

func TestLeaseLines(t *testing.T) {
	longDUID := strings.Repeat("ab:", 100*1024) + "ab"
	errRead := errors.New("read failed")

	tests := []struct {
		name      string
		reader    io.Reader
		wantLines []string
		wantErr   error
	}{
		{
			name:      "Empty file",
			reader:    strings.NewReader(""),
			wantLines: nil,
		},
		{
			name:      "Line longer than the default bufio.Scanner limit",
			reader:    strings.NewReader("duid 00:01\n1 1 fd42::2 c1 " + longDUID + "\n"),
			wantLines: []string{"duid 00:01", "1 1 fd42::2 c1 " + longDUID},
		},
		{
			name:      "Line longer than the lease line limit",
			reader:    strings.NewReader("duid 00:01\n" + strings.Repeat("a", leaseLineMax+1) + "\n"),
			wantLines: []string{"duid 00:01"},
			wantErr:   bufio.ErrTooLong,
		},
		{
			name:      "Last line without a newline",
			reader:    strings.NewReader("1 00:16:3e:00:00:01 10.0.0.2 c1 *\n1 00:16:3e:00:00:02 10.0.0.3 c2 *"),
			wantLines: []string{"1 00:16:3e:00:00:01 10.0.0.2 c1 *", "1 00:16:3e:00:00:02 10.0.0.3 c2 *"},
		},
		{
			name:      "Read error",
			reader:    io.MultiReader(strings.NewReader("duid 00:01\n"), iotest.ErrReader(errRead)),
			wantLines: []string{"duid 00:01"},
			wantErr:   errRead,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var lines []string
			var gotErr error
			for line, err := range LeaseLines(tt.reader) {
				if err != nil {
					gotErr = err
					break
				}

				lines = append(lines, line)
			}

			assert.Equal(t, tt.wantLines, lines)
			assert.ErrorIs(t, gotErr, tt.wantErr)
		})
	}
}
