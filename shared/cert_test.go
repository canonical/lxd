package shared_test

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/shared"
)

// A new key pair is generated if none exists and saved to the appropriate
// files.
func TestKeyPairAndCA(t *testing.T) {
	dir, err := os.MkdirTemp("", "lxd-shared-test-")
	if err != nil {
		t.Fatalf("failed creating temporary dir: %v", err)
	}

	defer func() { _ = os.RemoveAll(dir) }()

	info, err := shared.KeyPairAndCA(dir, "test", shared.CertServer, shared.CertOptions{AddHosts: true})
	if err != nil {
		t.Fatalf("initial call to KeyPairAndCA failed: %v", err)
	}

	if info.CA() != nil {
		t.Errorf("expected CA certificate to be nil")
	}

	if len(info.KeyPair().Certificate) == 0 {
		t.Errorf("expected key pair to be non-empty")
	}

	if !shared.PathExists(filepath.Join(dir, "test.crt")) {
		t.Errorf("no public key file was saved")
	}

	if !shared.PathExists(filepath.Join(dir, "test.key")) {
		t.Errorf("no secret key file was saved")
	}

	cert, err := x509.ParseCertificate(info.KeyPair().Certificate[0])
	if err != nil {
		t.Errorf("failed parsing generated public x509 key cert: %v", err)
	}

	if len(cert.ExtKeyUsage) == 0 {
		t.Fatalf("expected certificate to include at least one extended key usage")
	} else if cert.ExtKeyUsage[0] != x509.ExtKeyUsageServerAuth {
		t.Fatalf("expected to find server auth key usage extension")
	}

	block, _ := pem.Decode(info.PublicKey())
	if block == nil {
		t.Errorf("expected PublicKey to be decodable")
		return
	}

	_, err = x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Errorf("failed parsing encoded public x509 key cert: %v", err)
	}
}

func TestGenerateMemCert(t *testing.T) {
	cert, key, err := shared.GenerateMemCert(false, shared.CertOptions{AddHosts: true})
	if err != nil {
		t.Error(err)
		return
	}

	if cert == nil {
		t.Error("GenerateMemCert returned a nil cert")
		return
	}

	if key == nil {
		t.Error("GenerateMemCert returned a nil key")
		return
	}

	block, rest := pem.Decode(cert)
	if len(rest) != 0 {
		t.Errorf("GenerateMemCert returned a cert with trailing content: %q", string(rest))
	}

	if block.Type != "CERTIFICATE" {
		t.Errorf("GenerateMemCert returned a cert with Type %q not \"CERTIFICATE\"", block.Type)
	}

	block, rest = pem.Decode(key)
	if len(rest) != 0 {
		t.Errorf("GenerateMemCert returned a key with trailing content: %q", string(rest))
	}

	if block.Type != "EC PRIVATE KEY" {
		t.Errorf("GenerateMemCert returned a key with Type %q not \"EC PRIVATE KEY\"", block.Type)
	}
}

func TestPrivateKeyPEM(t *testing.T) {
	_, edKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	mlKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	require.NoError(t, err)
	ecKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	require.NoError(t, err)
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	for _, tc := range []struct {
		name, blockType string
		key             crypto.Signer
	}{
		{"ECDSA", "EC PRIVATE KEY", ecKey},
		{"RSA", "RSA PRIVATE KEY", rsaKey},
		{"Ed25519", "PRIVATE KEY", edKey},
		{"ML-DSA", "PRIVATE KEY", mlKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			template := &x509.Certificate{SerialNumber: big.NewInt(1)}
			der, err := x509.CreateCertificate(rand.Reader, template, template, tc.key.Public(), tc.key)
			require.NoError(t, err)
			info := shared.NewCertInfo(tls.Certificate{Certificate: [][]byte{der}, PrivateKey: tc.key}, nil, nil)
			key, err := info.PrivateKeyPEM()
			require.NoError(t, err)
			block, _ := pem.Decode(key)
			require.NotNil(t, block)
			require.Equal(t, tc.blockType, block.Type)
			_, err = shared.KeyPairFromRaw(info.PublicKey(), key)
			require.NoError(t, err)
		})
	}

	info := shared.NewCertInfo(tls.Certificate{}, nil, nil)
	_, err = info.PrivateKeyPEM()
	require.Error(t, err)
}

func TestIncompleteTLSClientIdentity(t *testing.T) {
	_, err := shared.GetTLSConfigMem("certificate", "", "", "", false)
	require.Error(t, err)
	_, err = shared.GetTLSConfigMem("", "key", "", "", false)
	require.Error(t, err)
}
