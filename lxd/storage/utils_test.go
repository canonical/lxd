package storage

import (
	"testing"
)

func TestParseQemuImageInfo(t *testing.T) {
	tests := []struct {
		name    string
		out     string
		wantFmt string
		wantErr bool
	}{
		{"plain qcow2", `{"format": "qcow2", "virtual-size": 1024, "format-specific": {"type": "qcow2", "data": {"compat": "1.1"}}}`, "qcow2", false},
		{"backing file", `{"format": "qcow2", "virtual-size": 1024, "backing-filename": "/etc/shadow"}`, "", true},
		{"external data file", `{"format": "qcow2", "virtual-size": 1024, "format-specific": {"type": "qcow2", "data": {"data-file": "/dev/sda"}}}`, "", true},
		{"invalid JSON", `{`, "", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			format, size, err := parseQemuImageInfo(tt.out)
			if (err != nil) != tt.wantErr {
				t.Fatalf("parseQemuImageInfo() error = %v, wantErr %v", err, tt.wantErr)
			}

			if format != tt.wantFmt {
				t.Errorf("parseQemuImageInfo() format = %q, want %q", format, tt.wantFmt)
			}

			if !tt.wantErr && size != 1024 {
				t.Errorf("parseQemuImageInfo() size = %d, want 1024", size)
			}
		})
	}
}
