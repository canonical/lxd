package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/lxc/config"
)

func newImageExportTestEnv(t *testing.T, server *httptest.Server, protocol string) *cmdImageExport {
	t.Helper()

	conf := config.NewConfig(t.TempDir(), false)
	conf.Remotes = map[string]config.Remote{
		"probe": {
			Addr:     server.URL,
			Public:   true,
			Protocol: protocol,
		},
	}

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	certPath := conf.ServerCertPath("probe")
	require.NoError(t, os.MkdirAll(filepath.Dir(certPath), 0o700))
	require.NoError(t, os.WriteFile(certPath, certPEM, 0o600))

	globalCmd := &cmdGlobal{
		conf:      conf,
		confPath:  filepath.Join(conf.ConfigDir, "config.yml"),
		flagQuiet: true,
	}

	imgCmd := &cmdImage{global: globalCmd}
	return &cmdImageExport{global: globalCmd, image: imgCmd}
}

func writeJSONEnvelope(w http.ResponseWriter, metadata any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type":        "sync",
		"status":      "Success",
		"status_code": 200,
		"metadata":    metadata,
	})
}

func TestImageExportRejectsHiddenServerFilename(t *testing.T) {
	payload := []byte("exported-image-payload\n")
	sum := sha256.Sum256(payload)
	fp := hex.EncodeToString(sum[:])

	tests := []struct {
		name           string
		serverFilename string
		setup          func(t *testing.T, exportDir string)
		verify         func(t *testing.T, exportDir string, err error)
	}{
		{
			name:           "dotfile .bashrc is rejected and existing .bashrc is preserved",
			serverFilename: ".bashrc",
			setup: func(t *testing.T, exportDir string) {
				require.NoError(t, os.WriteFile(filepath.Join(exportDir, ".bashrc"), []byte("sentinel\n"), 0o600))
			},
			verify: func(t *testing.T, exportDir string, err error) {
				require.Error(t, err)
				data, readErr := os.ReadFile(filepath.Join(exportDir, ".bashrc"))
				require.NoError(t, readErr)
				assert.Equal(t, "sentinel\n", string(data))
			},
		},
		{
			name:           "valid safe filename succeeds when target does not exist",
			serverFilename: "safe-image.tar",
			setup:          func(t *testing.T, _ string) {},
			verify: func(t *testing.T, exportDir string, err error) {
				require.NoError(t, err)
				outPath := filepath.Join(exportDir, "safe-image.tar")
				data, readErr := os.ReadFile(outPath)
				require.NoError(t, readErr)
				assert.Equal(t, payload, data)

				entries, dirErr := os.ReadDir(exportDir)
				require.NoError(t, dirErr)
				assert.Len(t, entries, 1)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("/1.0", func(w http.ResponseWriter, r *http.Request) {
				writeJSONEnvelope(w, map[string]any{
					"api_compat": 1,
					"auth":       "public",
					"public":     true,
				})
			})

			mux.HandleFunc("/1.0/images/", func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/export") {
					w.Header().Set("Content-Type", "application/octet-stream")
					w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", tt.serverFilename))
					_, _ = w.Write(payload)
					return
				}

				if r.URL.Path == "/1.0/images/"+fp {
					writeJSONEnvelope(w, map[string]any{
						"architecture": "x86_64",
						"fingerprint":  fp,
						"type":         "container",
						"size":         len(payload),
						"public":       true,
					})
					return
				}

				http.NotFound(w, r)
			})

			server := httptest.NewTLSServer(mux)
			defer server.Close()

			workDir := t.TempDir()
			exportDir := filepath.Join(workDir, "export")
			require.NoError(t, os.MkdirAll(exportDir, 0o700))
			tt.setup(t, exportDir)

			exportCmd := newImageExportTestEnv(t, server, "lxd")
			cmd := exportCmd.command()
			err := exportCmd.run(cmd, []string{"probe:" + fp, exportDir})
			tt.verify(t, exportDir, err)
		})
	}
}

func TestImageExportTraversalFingerprintPreservesOutsideFile(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/1.0", func(w http.ResponseWriter, r *http.Request) {
		writeJSONEnvelope(w, map[string]any{
			"api_compat": 1,
			"auth":       "public",
			"public":     true,
		})
	})

	mux.HandleFunc("/1.0/images/aliases/evil", func(w http.ResponseWriter, r *http.Request) {
		writeJSONEnvelope(w, map[string]any{
			"name":   "evil",
			"target": "../sentinel",
		})
	})

	mux.HandleFunc("/1.0/images/", func(w http.ResponseWriter, r *http.Request) {
		writeJSONEnvelope(w, map[string]any{
			"architecture": "x86_64",
			"fingerprint":  "../sentinel",
			"type":         "container",
			"size":         4,
			"public":       true,
		})
	})

	server := httptest.NewTLSServer(mux)
	defer server.Close()

	workDir := t.TempDir()
	exportDir := filepath.Join(workDir, "export")
	require.NoError(t, os.MkdirAll(exportDir, 0o700))

	sentinelPath := filepath.Join(workDir, "sentinel")
	require.NoError(t, os.WriteFile(sentinelPath, []byte("SENTINEL-INTACT\n"), 0o600))

	t.Chdir(exportDir)

	exportCmd := newImageExportTestEnv(t, server, "lxd")
	cmd := exportCmd.command()
	err := exportCmd.run(cmd, []string{"probe:evil"})
	require.ErrorContains(t, err, "Invalid image fingerprint")

	data, readErr := os.ReadFile(sentinelPath)
	require.NoError(t, readErr)
	assert.Equal(t, "SENTINEL-INTACT\n", string(data))
}
