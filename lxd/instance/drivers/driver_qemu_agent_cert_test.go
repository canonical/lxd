package drivers

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/shared"
)

// TestValidateAgentClientKey checks that only an EC client key, the type LXD generates, is accepted.
func TestValidateAgentClientKey(t *testing.T) {
	_, ecKey, err := shared.GenerateMemCert(true, false)
	require.NoError(t, err)

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	rsaPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rsaKey)})
	badECPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: []byte("not a key")})

	tests := []struct {
		name    string
		key     []byte
		wantErr string
	}{
		{
			name: "EC key",
			key:  ecKey,
		},
		{
			name:    "RSA key",
			key:     rsaPEM,
			wantErr: "not an EC private key",
		},
		{
			name:    "Invalid EC key",
			key:     badECPEM,
			wantErr: "Failed parsing agent client key",
		},
		{
			name:    "Not PEM",
			key:     []byte("CLIENT KEY"),
			wantErr: "not an EC private key",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateAgentClientKey(tt.key)
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}
