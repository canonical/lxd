package main

import (
	"crypto/x509"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/canonical/lxd/lxd/auth"
	"github.com/canonical/lxd/lxd/certificate"
)

func TestTLSUserAccess(t *testing.T) {
	projectPermissions := []string{
		"view",
		"manage-containers",
		"manage-images",
		"manage-networks",
		"manage-profiles",
		"manage-storage-volumes",
		"operate-containers",
	}

	certs := map[certificate.Type]map[string]x509.Certificate{
		certificate.TypeClient: {
			"restricted":   {},
			"unrestricted": {},
		},
		certificate.TypeMetrics: {
			"metrics": {},
		},
		certificate.TypeServer: {
			"server": {},
		},
	}

	projects := map[string][]string{
		"restricted": {"foo"},
	}

	tests := []struct {
		name            string
		fingerprint     string
		implicitCATrust bool
		want            *auth.UserAccess
		wantErr         bool
	}{
		{
			name:        "Restricted client certificate",
			fingerprint: "restricted",
			want:        &auth.UserAccess{Projects: map[string][]string{"foo": projectPermissions}},
		},
		{
			name:        "Unrestricted client certificate",
			fingerprint: "unrestricted",
			want:        &auth.UserAccess{Admin: true},
		},
		{
			name:        "Unrestricted metrics certificate",
			fingerprint: "metrics",
			want:        &auth.UserAccess{Admin: true},
		},
		{
			name:            "Implicitly trusted certificate became enrolled before authorization",
			fingerprint:     "restricted",
			implicitCATrust: true,
			wantErr:         true,
		},
		{
			name:        "Enrolled TLS certificate missing at authorization",
			fingerprint: "removed",
			wantErr:     true,
		},
		{
			name:        "Server certificate is not a client certificate",
			fingerprint: "server",
			wantErr:     true,
		},
		{
			name:            "CA trusted certificate missing from the trust store",
			fingerprint:     "removed",
			implicitCATrust: true,
			want:            &auth.UserAccess{Admin: true},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tlsUserAccess(certs, projects, tc.fingerprint, tc.implicitCATrust)
			if tc.wantErr {
				assert.Error(t, err)
				assert.Nil(t, got)
				return
			}

			assert.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
