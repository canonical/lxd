package main

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
)

// trustProbeServer is a fake LXD HTTPS endpoint that records whether a
// certificate-add token reached its certificates endpoint.
type trustProbeServer struct {
	mu        sync.Mutex
	tokenSeen bool
	enrolled  bool
}

func (s *trustProbeServer) handler() http.Handler {
	writeSync := func(w http.ResponseWriter, metadata any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"type": "sync", "status": "Success", "status_code": 200, "metadata": metadata,
		})
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/1.0", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		auth := "untrusted"
		if s.enrolled {
			auth = "trusted"
		}

		s.mu.Unlock()

		writeSync(w, map[string]any{
			"api_extensions": []string{"explicit_trust_token"},
			"auth":           auth,
			"auth_methods":   []string{"tls"},
			"environment": map[string]any{
				"server_name":    "fake-lxd",
				"server_version": "6.6",
			},
		})
	})
	mux.HandleFunc("/1.0/certificates", func(w http.ResponseWriter, r *http.Request) {
		var req api.CertificatesPost
		_ = json.NewDecoder(r.Body).Decode(&req)

		s.mu.Lock()
		if req.TrustToken != "" {
			s.tokenSeen = true
			s.enrolled = true
		}

		s.mu.Unlock()

		writeSync(w, map[string]any{})
	})
	return mux
}

// tokenReachedServer reports whether a token-bearing request arrived.
func (s *trustProbeServer) tokenReachedServer() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tokenSeen
}

// startTrustProbeServer starts the fake endpoint with the given server certificate.
func startTrustProbeServer(t *testing.T, servedCert tls.Certificate) (*trustProbeServer, string) {
	t.Helper()

	state := &trustProbeServer{}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Failed listening: %v", err)
	}

	tlsConfig := &tls.Config{
		MinVersion: tls.VersionTLS12,
		ClientAuth: tls.RequestClientCert,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return &servedCert, nil
		},
	}

	server := &http.Server{Handler: state.handler(), TLSConfig: tlsConfig}
	go func() { _ = server.Serve(tls.NewListener(listener, tlsConfig)) }()

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
	})

	url := "https://" + listener.Addr().String()
	return state, url
}

// makeServerCert generates a self-signed server certificate and key pair.
func makeServerCert(t *testing.T) (tls.Certificate, string) {
	t.Helper()

	certPEM, keyPEM, err := shared.GenerateMemCert(false, shared.CertOptions{
		AddHosts:                true,
		CommonName:              "localhost",
		SubjectAlternativeNames: []string{"localhost"},
	})
	if err != nil {
		t.Fatalf("Failed generating certificate: %v", err)
	}

	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("Failed building key pair: %v", err)
	}

	return cert, string(certPEM)
}

// encodeTestToken builds a certificate add token issued by the server with the
// given fingerprint.
func encodeTestToken(t *testing.T, fingerprint string) string {
	t.Helper()

	raw, err := json.Marshal(api.CertificateAddToken{
		ClientName:  "lxd-convert-test",
		Fingerprint: fingerprint,
		Addresses:   []string{"127.0.0.1:8443"},
		Secret:      "secret",
	})
	if err != nil {
		t.Fatalf("Failed encoding token: %v", err)
	}

	return base64.StdEncoding.EncodeToString(raw)
}

// TestConnectTargetPinsApprovedCertificate makes sure the certificate-add token
// is sent only to the certificate the operator approved.
func TestConnectTargetPinsApprovedCertificate(t *testing.T) {
	certA, certAPEM := makeServerCert(t)
	certB, _ := makeServerCert(t)

	fingerprintA, err := shared.CertFingerprintStr(certAPEM)
	if err != nil {
		t.Fatalf("Failed computing fingerprint: %v", err)
	}

	tokenForA := encodeTestToken(t, fingerprintA)

	t.Run("rotated certificate rejects token", func(t *testing.T) {
		// The endpoint now serves certificate B, but the operator approved A.
		state, url := startTrustProbeServer(t, certB)

		cmd := &cmdConvert{}
		_, _, err := cmd.connectTarget(url, "", "", api.AuthenticationMethodTLS, tokenForA, certAPEM)
		if err == nil {
			t.Fatal("Expected connection to the rotated certificate to fail")
		}

		if state.tokenReachedServer() {
			t.Fatal("Token was sent to a certificate the operator did not approve")
		}
	})

	t.Run("approved certificate accepts token", func(t *testing.T) {
		// The endpoint serves certificate A, which the operator approved.
		state, url := startTrustProbeServer(t, certA)

		cmd := &cmdConvert{}
		_, _, err := cmd.connectTarget(url, "", "", api.AuthenticationMethodTLS, tokenForA, certAPEM)
		if err != nil {
			t.Fatalf("Expected trust flow to complete, got: %v", err)
		}

		if !state.tokenReachedServer() {
			t.Fatal("Token did not reach the approved certificate")
		}
	})

	t.Run("token issued for another server is withheld", func(t *testing.T) {
		// The endpoint serves certificate A, but the token names a different server.
		state, url := startTrustProbeServer(t, certA)
		otherToken := encodeTestToken(t, "0000000000000000000000000000000000000000000000000000000000000001")

		cmd := &cmdConvert{}
		_, _, err := cmd.connectTarget(url, "", "", api.AuthenticationMethodTLS, otherToken, certAPEM)
		if err == nil {
			t.Fatal("Expected a token issued for another server to be rejected")
		}

		if state.tokenReachedServer() {
			t.Fatal("Token was sent to a server it was not issued for")
		}
	})
}

// TestCheckTokenFingerprint makes sure a trust token is accepted only for the
// server that issued it.
func TestCheckTokenFingerprint(t *testing.T) {
	issuer := "3b5e2e0e9d8a7c6b5a4f3e2d1c0b9a8f7e6d5c4b3a2f1e0d9c8b7a6f5e4d3c2b"
	other := "0000000000000000000000000000000000000000000000000000000000000001"

	t.Run("issuing server is accepted", func(t *testing.T) {
		err := checkTokenFingerprint(encodeTestToken(t, issuer), issuer)
		if err != nil {
			t.Fatalf("Expected the issuing server to be accepted, got: %v", err)
		}
	})

	t.Run("other server is rejected", func(t *testing.T) {
		err := checkTokenFingerprint(encodeTestToken(t, issuer), other)
		if err == nil {
			t.Fatal("Expected a token for another server to be rejected")
		}

		if !strings.Contains(err.Error(), "does not match") {
			t.Fatalf("Unexpected error: %v", err)
		}
	})

	t.Run("malformed token is rejected", func(t *testing.T) {
		err := checkTokenFingerprint("not-a-token", issuer)
		if err == nil {
			t.Fatal("Expected a malformed token to be rejected")
		}
	})
}

func TestBuildRsyncSendArgs(t *testing.T) {
	tmpDir := t.TempDir()
	srcRootfs := filepath.Join(tmpDir, "rootfs")
	rsyncCmd := "/usr/bin/lxd-convert netcat -- " + filepath.Join(tmpDir, "sock")

	containerArgs, err := buildRsyncSendArgs(srcRootfs, rsyncCmd, "", api.InstanceTypeContainer)
	if err != nil {
		t.Fatalf("Unexpected error building container rsync args: %v", err)
	}

	if !slices.Contains(containerArgs, "--exclude=/rootfs/dev/*") {
		t.Fatalf("Expected container rsync args to exclude /rootfs/dev/*, got %v", containerArgs)
	}

	vmArgs, err := buildRsyncSendArgs(srcRootfs, rsyncCmd, "", api.InstanceTypeVM)
	if err != nil {
		t.Fatalf("Unexpected error building VM rsync args: %v", err)
	}

	if slices.Contains(vmArgs, "--exclude=/rootfs/dev/*") {
		t.Fatalf("Did not expect VM rsync args to exclude /rootfs/dev/*, got %v", vmArgs)
	}

	_, err = buildRsyncSendArgs(srcRootfs, rsyncCmd, "--", api.InstanceTypeContainer)
	if err == nil {
		t.Fatal("Expected end-of-options marker in extra rsync args to be rejected")
	}
}
