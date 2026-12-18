package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLimitRequestBody checks that limitRequestBody caps the request body unless the endpoint accepts the
// request's content type as a large upload.
func TestLimitRequestBody(t *testing.T) {
	tests := []struct {
		name                string
		contentType         string
		allowedContentTypes []string
		bodySize            int
		wantErr             bool
	}{
		{
			name:                "SmallJSONAllowed",
			contentType:         "application/json",
			allowedContentTypes: []string{"application/json"},
			bodySize:            requestSizeLimit,
			wantErr:             false,
		},
		{
			name:                "OversizedJSONRejected",
			contentType:         "application/json",
			allowedContentTypes: []string{"application/json"},
			bodySize:            requestSizeLimit + 1,
			wantErr:             true,
		},
		{
			name:                "OversizedOctetStreamAllowedWhenAccepted",
			contentType:         "application/octet-stream",
			allowedContentTypes: []string{"application/json", "application/octet-stream"},
			bodySize:            requestSizeLimit + 1,
			wantErr:             false,
		},
		{
			name:                "OversizedOctetStreamRejectedWhenNotAccepted",
			contentType:         "application/octet-stream",
			allowedContentTypes: []string{"application/json"},
			bodySize:            requestSizeLimit + 1,
			wantErr:             true,
		},
		{
			name:                "OversizedParameterizedOctetStreamAllowedWhenAccepted",
			contentType:         "application/octet-stream; charset=utf-8",
			allowedContentTypes: []string{"application/json", "application/octet-stream"},
			bodySize:            requestSizeLimit + 1,
			wantErr:             false,
		},
		{
			name:                "OversizedParameterizedOctetStreamRejectedWhenNotAccepted",
			contentType:         "application/octet-stream; charset=utf-8",
			allowedContentTypes: []string{"application/json"},
			bodySize:            requestSizeLimit + 1,
			wantErr:             true,
		},
		{
			name:                "OversizedMixedCaseOctetStreamAllowed",
			contentType:         "Application/Octet-Stream",
			allowedContentTypes: []string{"application/octet-stream"},
			bodySize:            requestSizeLimit + 1,
			wantErr:             false,
		},
		{
			name:                "OversizedMultipartAllowedWhenAccepted",
			contentType:         "multipart/form-data; boundary=abc",
			allowedContentTypes: []string{"multipart/form-data"},
			bodySize:            requestSizeLimit + 1,
			wantErr:             false,
		},
		{
			name:                "OversizedMixedCaseMultipartAllowed",
			contentType:         "Multipart/Form-Data; boundary=abc",
			allowedContentTypes: []string{"multipart/form-data"},
			bodySize:            requestSizeLimit + 1,
			wantErr:             false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := bytes.Repeat([]byte("A"), tt.bodySize)
			r := httptest.NewRequest(http.MethodPost, "/1.0/instances", bytes.NewReader(body))
			r.Header.Set("Content-Type", tt.contentType)
			w := httptest.NewRecorder()

			limitRequestBody(w, r, tt.allowedContentTypes)

			read, err := io.ReadAll(r.Body)
			if tt.wantErr {
				var maxBytesErr *http.MaxBytesError
				assert.ErrorAs(t, err, &maxBytesErr)
				return
			}

			require.NoError(t, err)
			assert.Len(t, read, tt.bodySize)
		})
	}
}
