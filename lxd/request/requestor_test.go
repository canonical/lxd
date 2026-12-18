package request

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/lxd/identity"
	"github.com/canonical/lxd/shared/api"
)

func TestNewRequestorFromAuditor(t *testing.T) {
	restricted, err := identity.New(api.IdentityTypeCertificateClientRestricted)
	require.NoError(t, err)

	errIdentityGone := errors.New("Identity not found")

	tests := []struct {
		name         string
		auditor      *RequestorAuditor
		hook         RequestorHook
		wantErr      error
		wantHookCall bool
		wantProjects []string
		wantAdmin    bool
	}{
		{
			name:    "no auditor",
			wantErr: errors.New("Requestor auditor must be set"),
		},
		{
			name:    "identity is gone",
			auditor: &RequestorAuditor{Username: "fingerprint", Protocol: api.AuthenticationMethodTLS},
			hook: func(ctx context.Context, authenticationMethod string, identifier string) (*RequestorHookResult, error) {
				return nil, errIdentityGone
			},
			wantErr:      errIdentityGone,
			wantHookCall: true,
		},
		{
			name:    "current identity details",
			auditor: &RequestorAuditor{Username: "fingerprint", Protocol: api.AuthenticationMethodTLS, OriginAddress: "10.0.0.1:1234"},
			hook: func(ctx context.Context, authenticationMethod string, identifier string) (*RequestorHookResult, error) {
				return &RequestorHookResult{
					IdentityID:   7,
					IdentityType: restricted,
					Projects:     map[string]map[string]bool{"p1": {}},
				}, nil
			},
			wantHookCall: true,
			wantProjects: []string{"p1"},
		},
		{
			name:      "unix socket caller is admin without the hook",
			auditor:   &RequestorAuditor{Username: "root", Protocol: ProtocolUnix},
			wantAdmin: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hookCalled := false
			hook := func(ctx context.Context, authenticationMethod string, identifier string) (*RequestorHookResult, error) {
				hookCalled = true
				require.Equal(t, tt.auditor.Protocol, authenticationMethod)
				require.Equal(t, tt.auditor.Username, identifier)
				return tt.hook(ctx, authenticationMethod, identifier)
			}

			r, err := NewRequestorFromAuditor(context.Background(), tt.auditor, hook)
			require.Equal(t, tt.wantHookCall, hookCalled)
			if tt.wantErr != nil {
				require.ErrorContains(t, err, tt.wantErr.Error())
				require.Nil(t, r)
				return
			}

			require.NoError(t, err)
			require.True(t, r.IsTrusted())
			require.Equal(t, tt.auditor.Username, r.Username)
			require.Equal(t, tt.auditor.Protocol, r.Protocol)
			require.Equal(t, tt.auditor.OriginAddress, r.OriginAddress)
			require.Equal(t, tt.wantAdmin, r.IsAdmin())
			require.ElementsMatch(t, tt.wantProjects, r.CallerAllowedProjectNames())

			got, err := GetRequestor(WithRequestor(context.Background(), r))
			require.NoError(t, err)
			require.Same(t, r, got)
		})
	}
}

func TestForwardedCredentialExpiry(t *testing.T) {
	restricted, err := identity.New(api.IdentityTypeCertificateClientRestricted)
	require.NoError(t, err)

	hook := func(ctx context.Context, authenticationMethod string, identifier string) (*RequestorHookResult, error) {
		return &RequestorHookResult{IdentityType: restricted}, nil
	}

	memberExpiry := time.Date(2036, 1, 1, 0, 0, 0, 0, time.UTC)
	callerExpiry := time.Date(2027, 1, 1, 12, 30, 0, 0, time.UTC)

	tests := []struct {
		name          string
		protocol      string
		expiresHeader string
		wantErr       string
		wantExpiresAt *time.Time
	}{
		{
			name:          "forwarded caller expiry",
			protocol:      ProtocolCluster,
			expiresHeader: callerExpiry.Format(time.RFC3339Nano),
			wantExpiresAt: &callerExpiry,
		},
		{
			name:     "member without the expiry header",
			protocol: ProtocolCluster,
		},
		{
			name:          "invalid expiry header",
			protocol:      ProtocolCluster,
			expiresHeader: "tomorrow",
			wantErr:       "Received forwarded request with invalid credential expiry",
		},
		{
			name:          "expiry header from a client",
			protocol:      api.AuthenticationMethodTLS,
			expiresHeader: callerExpiry.Format(time.RFC3339Nano),
			wantErr:       "Received forwarded request information from non-cluster member",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/1.0", nil)
			if tt.protocol == ProtocolCluster {
				req.Header.Set(headerForwardedAddress, "10.0.0.1:1234")
				req.Header.Set(headerForwardedUsername, "client-fingerprint")
				req.Header.Set(headerForwardedProtocol, api.AuthenticationMethodTLS)
			}

			if tt.expiresHeader != "" {
				req.Header.Set(headerForwardedExpiresAt, tt.expiresHeader)
			}

			err := SetRequestor(req, hook, RequestorArgs{Trusted: true, Protocol: tt.protocol, Username: "fingerprint", ExpiresAt: &memberExpiry})
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}

			require.NoError(t, err)
			r, err := GetRequestor(req.Context())
			require.NoError(t, err)
			require.Equal(t, tt.wantExpiresAt, r.ExpiresAt())
		})
	}

	t.Run("expiry header from the requestor", func(t *testing.T) {
		r := &Requestor{expiresAt: &callerExpiry}
		req := httptest.NewRequest(http.MethodGet, "/1.0", nil)

		SetCredentialExpiryHeader(WithRequestor(context.Background(), r), req)
		require.Equal(t, callerExpiry.Format(time.RFC3339Nano), req.Header.Get(headerForwardedExpiresAt))

		req = httptest.NewRequest(http.MethodGet, "/1.0", nil)
		SetCredentialExpiryHeader(WithRequestorAuditor(context.Background(), &RequestorAuditor{}), req)
		require.Empty(t, req.Header.Get(headerForwardedExpiresAt))
	})
}
