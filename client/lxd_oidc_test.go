package lxd

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func Test_parseVerificationURI(t *testing.T) {
	tests := []struct {
		uri     string
		wantErr bool
	}{
		{uri: "https://idp.example.com/device?user_code=ABCD"},
		{uri: "http://127.0.0.1:8080/device"},
		{uri: "HTTPS://idp.example.com/device"},
		{uri: "file:///etc/passwd", wantErr: true},
		{uri: "javascript:alert(1)", wantErr: true},
		{uri: "ms-settings:", wantErr: true},
		{uri: "--help", wantErr: true},
		{uri: "/device", wantErr: true},
		{uri: "https:///device", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.uri, func(t *testing.T) {
			_, err := parseVerificationURI(tt.uri)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
