package main

import (
	"net/http"
	"testing"
)

func TestCheckCrossOriginRequest(t *testing.T) {
	tests := []struct {
		name         string
		method       string
		host         string
		userAgent    string
		secFetchSite string
		origin       string
		wantErr      bool
	}{
		{
			name:         "GET with Sec-Fetch-Site none allowed",
			method:       http.MethodGet,
			host:         "localhost:8443",
			secFetchSite: "none",
			wantErr:      false,
		},
		{
			name:         "GET with Sec-Fetch-Site cross-site allowed",
			method:       http.MethodGet,
			host:         "localhost:8443",
			secFetchSite: "cross-site",
			wantErr:      false,
		},
		{
			name:         "HEAD with Sec-Fetch-Site none allowed",
			method:       http.MethodHead,
			host:         "localhost:8443",
			secFetchSite: "none",
			wantErr:      false,
		},
		{
			name:         "OPTIONS with Sec-Fetch-Site cross-site allowed",
			method:       http.MethodOptions,
			host:         "localhost:8443",
			secFetchSite: "cross-site",
			wantErr:      false,
		},
		{
			name:         "POST with Sec-Fetch-Site same-origin allowed",
			method:       http.MethodPost,
			host:         "localhost:8443",
			secFetchSite: "same-origin",
			wantErr:      false,
		},
		{
			name:         "POST with Sec-Fetch-Site none rejected",
			method:       http.MethodPost,
			host:         "localhost:8443",
			secFetchSite: "none",
			wantErr:      true,
		},
		{
			name:         "PATCH with Sec-Fetch-Site none rejected",
			method:       http.MethodPatch,
			host:         "localhost:8443",
			secFetchSite: "none",
			wantErr:      true,
		},
		{
			name:         "PUT with Sec-Fetch-Site none rejected",
			method:       http.MethodPut,
			host:         "localhost:8443",
			secFetchSite: "none",
			wantErr:      true,
		},
		{
			name:         "DELETE with Sec-Fetch-Site none rejected",
			method:       http.MethodDelete,
			host:         "localhost:8443",
			secFetchSite: "none",
			wantErr:      true,
		},
		{
			name:         "POST with Sec-Fetch-Site cross-site rejected",
			method:       http.MethodPost,
			host:         "localhost:8443",
			secFetchSite: "cross-site",
			wantErr:      true,
		},
		{
			name:         "POST with Sec-Fetch-Site same-site rejected",
			method:       http.MethodPost,
			host:         "localhost:8443",
			secFetchSite: "same-site",
			wantErr:      true,
		},
		{
			name:         "POST with unknown Sec-Fetch-Site rejected",
			method:       http.MethodPost,
			host:         "localhost:8443",
			secFetchSite: "unknown",
			wantErr:      true,
		},
		{
			name:    "POST without Sec-Fetch-Site or Origin allowed (non-browser client)",
			method:  http.MethodPost,
			host:    "localhost:8443",
			wantErr: false,
		},
		{
			name:      "POST without Sec-Fetch-Site or Origin rejected (browser client)",
			method:    http.MethodPost,
			host:      "localhost:8443",
			userAgent: "Mozilla/5.0 (X11; Linux x86_64; rv:140.0) Gecko/20100101 Firefox/140.0",
			wantErr:   true,
		},
		{
			name:      "GET without Sec-Fetch-Site or Origin allowed (browser client)",
			method:    http.MethodGet,
			host:      "localhost:8443",
			userAgent: "Mozilla/5.0 (X11; Linux x86_64; rv:140.0) Gecko/20100101 Firefox/140.0",
			wantErr:   false,
		},
		{
			name:      "POST without Sec-Fetch-Site and matching Origin allowed (browser client)",
			method:    http.MethodPost,
			host:      "localhost:8443",
			userAgent: "Mozilla/5.0 (X11; Linux x86_64; rv:140.0) Gecko/20100101 Firefox/140.0",
			origin:    "https://localhost:8443",
			wantErr:   false,
		},
		{
			name:    "POST without Sec-Fetch-Site and cross-origin Origin rejected",
			method:  http.MethodPost,
			host:    "localhost:8443",
			origin:  "https://evil.example",
			wantErr: true,
		},
		{
			name:    "POST without Sec-Fetch-Site and null Origin rejected",
			method:  http.MethodPost,
			host:    "localhost:8443",
			origin:  "null",
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := &http.Request{
				Method: tc.method,
				Host:   tc.host,
				Header: http.Header{},
			}

			if tc.userAgent != "" {
				r.Header.Set("User-Agent", tc.userAgent)
			}

			if tc.secFetchSite != "" {
				r.Header.Set("Sec-Fetch-Site", tc.secFetchSite)
			}

			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}

			err := checkCrossOriginRequest(r)
			if (err != nil) != tc.wantErr {
				t.Errorf("checkCrossOriginRequest() err = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}
}
