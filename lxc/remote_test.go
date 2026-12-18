package main

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/lxc/config"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	cli "github.com/canonical/lxd/shared/cmd"
)

// testServerCert returns a certificate for 127.0.0.1, signed by parent or self-signed if parent is nil.
func testServerCert(t *testing.T, parent *tls.Certificate) *tls.Certificate {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	require.NoError(t, err)

	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "lxd-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  parent == nil,
	}

	signer := template
	var signerKey any = key
	if parent != nil {
		signer = parent.Leaf
		signerKey = parent.PrivateKey
	}

	der, err := x509.CreateCertificate(rand.Reader, template, signer, &key.PublicKey, signerKey)
	require.NoError(t, err)

	leaf, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
}

// trustTestServer is a stand-in for the LXD API that counts the trust requests it receives.
type trustTestServer struct {
	*httptest.Server

	posts     atomic.Int32 // Requests to add a certificate, which carry the token or password.
	retrieved atomic.Bool  // Set once the client has retrieved the certificate.
}

// newTrustTestServer starts a server presenting cert, and swapTo (if set) once cert has been retrieved. A nil cert
// starts a plain HTTP server.
func newTrustTestServer(t *testing.T, cert *tls.Certificate, swapTo *tls.Certificate, extensions []string) *trustTestServer {
	t.Helper()

	s := &trustTestServer{}
	s.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/1.0/certificates" {
			s.posts.Add(1)
		} else if r.URL.Path != "/1.0" {
			// Only the certificate retrieval requests the bare address.
			s.retrieved.Store(true)
		}

		auth := api.AuthUntrusted
		if s.posts.Load() > 0 {
			auth = api.AuthTrusted
		}

		_ = json.NewEncoder(w).Encode(api.ResponseRaw{
			Type:       api.SyncResponse,
			Status:     api.Success.String(),
			StatusCode: http.StatusOK,
			Metadata:   api.ServerUntrusted{APIExtensions: extensions, Auth: auth},
		})
	}))

	// GetCertificate is not consulted for clients connecting by IP address, as they send no server name.
	s.TLS = &tls.Config{
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			if swapTo != nil && s.retrieved.Load() {
				return &tls.Config{Certificates: []tls.Certificate{*swapTo}}, nil
			}

			return &tls.Config{Certificates: []tls.Certificate{*cert}}, nil
		},
	}

	s.Config.ErrorLog = log.New(io.Discard, "", 0)

	// Without a certificate the server speaks plain HTTP.
	if cert == nil {
		s.Start()
	} else {
		s.StartTLS()
	}

	t.Cleanup(s.Close)

	return s
}

// newTrustTestCmd returns a remote add command whose client trusts ca the way it trusts a system or PKI CA.
func newTrustTestCmd(t *testing.T, ca *tls.Certificate, answers string) *cmdRemoteAdd {
	t.Helper()

	conf := config.NewConfig(t.TempDir(), false)
	conf.Remotes = map[string]config.Remote{}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Leaf.Raw})
	require.NoError(t, os.WriteFile(conf.ConfigPath("client.ca"), caPEM, 0600))
	require.NoError(t, conf.GenerateClientCertificate())

	return &cmdRemoteAdd{
		global: &cmdGlobal{
			conf:     conf,
			confPath: conf.ConfigPath("config.yml"),
			asker:    cli.NewAsker(bufio.NewReader(strings.NewReader(answers)), nil),
		},
		flagProtocol: "lxd",
	}
}

// testTrustToken returns a certificate add token pinned to the given certificate.
func testTrustToken(cert *tls.Certificate) api.CertificateAddToken {
	return api.CertificateAddToken{
		ClientName:  "foo",
		Fingerprint: shared.CertFingerprint(cert.Leaf),
		Addresses:   []string{"127.0.0.1:8443"},
		Secret:      "secret",
	}
}

// TestAddRemoteFromTokenFingerprint checks that a trust token is only sent to a server presenting the
// certificate the token was issued for.
func TestAddRemoteFromTokenFingerprint(t *testing.T) {
	ca := testServerCert(t, nil)
	caSigned := testServerCert(t, ca)
	selfSigned := testServerCert(t, nil)

	tests := []struct {
		name      string
		cert      *tls.Certificate // Certificate presented by the server.
		swapTo    *tls.Certificate // Certificate presented once the client has retrieved the first one.
		tokenCert *tls.Certificate // Certificate the token is pinned to.
		wantPosts int32
	}{
		{name: "CA-valid certificate, mismatched fingerprint", cert: caSigned, tokenCert: selfSigned, wantPosts: 0},
		{name: "CA-valid certificate, matching fingerprint", cert: caSigned, tokenCert: caSigned, wantPosts: 1},
		{name: "Self-signed certificate, mismatched fingerprint", cert: selfSigned, tokenCert: caSigned, wantPosts: 0},
		{name: "Self-signed certificate, matching fingerprint", cert: selfSigned, tokenCert: selfSigned, wantPosts: 1},
		{name: "Matching certificate replaced by a CA-valid one after retrieval", cert: selfSigned, swapTo: caSigned, tokenCert: selfSigned, wantPosts: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newTrustTestServer(t, tt.cert, tt.swapTo, []string{"explicit_trust_token"})
			c := newTrustTestCmd(t, ca, "")

			token := testTrustToken(tt.tokenCert)
			err := c.addRemoteFromToken(server.URL, "test", token.String(), token)

			require.Equal(t, tt.wantPosts, server.posts.Load(), "Unexpected number of token-bearing requests")
			if tt.wantPosts == 0 {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// TestAddRemoteFromTokenRequiresHTTPS checks that a trust token is not sent where no certificate can be checked.
func TestAddRemoteFromTokenRequiresHTTPS(t *testing.T) {
	cert := testServerCert(t, nil)
	server := newTrustTestServer(t, nil, nil, []string{"explicit_trust_token"})
	token := testTrustToken(cert)

	addrs := map[string]string{
		"Plain HTTP":  server.URL,
		"Unix socket": "unix:" + filepath.Join(t.TempDir(), "unix.socket"),
	}

	for name, addr := range addrs {
		t.Run(name, func(t *testing.T) {
			c := newTrustTestCmd(t, cert, "")

			require.Error(t, c.addRemoteFromToken(addr, "test", token.String(), token))
			require.Zero(t, server.posts.Load(), "Unexpected token-bearing request")
		})
	}
}

// TestAddRemoteFromTokenRedirect checks that a trust token does not follow a redirect to plain HTTP.
func TestAddRemoteFromTokenRedirect(t *testing.T) {
	cert := testServerCert(t, nil)
	plain := newTrustTestServer(t, nil, nil, []string{"explicit_trust_token"})

	// The server holds the certificate the token was issued for.
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))

	server.TLS = &tls.Config{Certificates: []tls.Certificate{*cert}}
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	t.Cleanup(server.Close)

	c := newTrustTestCmd(t, cert, "")
	token := testTrustToken(cert)

	require.Error(t, c.addRemoteFromToken(server.URL, "test", token.String(), token))
	require.Zero(t, plain.posts.Load(), "Unexpected token-bearing request")
}

// TestRemoteAddPromptedTokenFingerprint checks the same for a token given at the prompt or as a password.
func TestRemoteAddPromptedTokenFingerprint(t *testing.T) {
	ca := testServerCert(t, nil)
	caSigned := testServerCert(t, ca)
	other := testServerCert(t, nil)

	matching := testTrustToken(caSigned)
	mismatched := testTrustToken(other)

	tests := []struct {
		name       string
		extensions []string
		answer     string // Answer to the trust token prompt.
		password   string // Value of the --password flag.
		wantPosts  int32
	}{
		{name: "Prompted token, mismatched fingerprint", extensions: []string{"explicit_trust_token"}, answer: mismatched.String(), wantPosts: 0},
		{name: "Prompted token, matching fingerprint", extensions: []string{"explicit_trust_token"}, answer: matching.String(), wantPosts: 1},
		{name: "Token as password, mismatched fingerprint", password: mismatched.String(), wantPosts: 0},
		{name: "Token as password, matching fingerprint", password: matching.String(), wantPosts: 1},
		{name: "Plain password", password: "sekret", wantPosts: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newTrustTestServer(t, caSigned, nil, tt.extensions)
			c := newTrustTestCmd(t, ca, tt.answer+"\n")

			// Registering the flags resets them, so set them afterwards.
			cmd := c.command()
			c.flagPassword = tt.password

			err := c.run(cmd, []string{"test", server.URL})

			require.Equal(t, tt.wantPosts, server.posts.Load(), "Unexpected number of token-bearing requests")
			if tt.wantPosts == 0 {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
