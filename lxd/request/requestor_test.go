package request

import (
	"context"
	"errors"
	"testing"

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
