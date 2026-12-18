package oidc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/gorilla/securecookie"
	"github.com/zitadel/oidc/v3/pkg/client"
	"github.com/zitadel/oidc/v3/pkg/client/rp"
	"github.com/zitadel/oidc/v3/pkg/client/rs"
	httphelper "github.com/zitadel/oidc/v3/pkg/http"
	"github.com/zitadel/oidc/v3/pkg/oidc"
	"github.com/zitadel/oidc/v3/pkg/op"

	"github.com/canonical/lxd/lxd/auth/bearer"
	"github.com/canonical/lxd/lxd/auth/encryption"
	"github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/lxd/request"
	"github.com/canonical/lxd/lxd/response"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/logger"
)

// SessionHandler is used where session handling must call the database.
//
// It is important that these methods are only called after the caller has successfully authenticated via session token
// or via the IdP. This is to enforce that unauthenticated callers cannot DoS the database by sending bogus tokens.
type SessionHandler interface {
	StartSession(r *http.Request, res AuthenticationResult, expiryOverride *time.Time) (sessionID *uuid.UUID, expiry *time.Time, err error)
	GetIdentityBySessionID(ctx context.Context, sessionID uuid.UUID) (res *AuthenticationResult, sessionExpiry *time.Time, err error)
	DeleteSession(ctx context.Context, sessionID uuid.UUID) error
}

const (
	// cookieNameLoginID is used to identify a single login flow.
	cookieNameLoginID = "login_id"

	// cookieNameSession references a cookie that is a JWT containing the session information.
	cookieNameSession = "session"

	// SessionCookieExpiryBuffer denotes the time taken for a session cookie to expire AFTER the token within the cookie expires.
	// This buffer is necessary so that clients continue to send the session cookie after the token expires, so that we can
	// refresh their session by contacting the IdP.
	SessionCookieExpiryBuffer = time.Hour * 24 * 7
)

const (
	// entraIDIssuerHost is the domain of Entra ID.
	// We need to have Entra ID specific logic to be able to determine if email addresses have been verified.
	entraIDIssuerHost = "login.microsoftonline.com"

	// emailVerifiedClaim is the default email verification claim. This is an optional claim in the OIDC spec.
	emailVerifiedClaim = "email_verified"

	// xmsEdovClaim is the default email verification claim for Entra ID. Entra ID doesn't verify emails itself and
	// instead works on a delegated trust model. The xms_edov claim essentially verifies that the tenant owns the domain
	// of the email. Entra ID trusts that the domain administrator manages these emails appropriately. This check
	// ensures a malicious admin in one tenant cannot spoof the email of a different tenant.
	xmsEdovClaim = "xms_edov"
)

type relyingPartyInfo struct {
	relyingParty           rp.RelyingParty
	accessTokenVerifier    *op.AccessTokenVerifier
	discoveryConfiguration *oidc.DiscoveryConfiguration
}

// Verifier holds all information needed to verify and manage OIDC logins and sessions.
type Verifier struct {
	relyingPartyInfoMu sync.Mutex
	relyingPartyInfo   atomic.Pointer[relyingPartyInfo]

	clientID               string
	clientSecret           string
	issuer                 string
	isEntraID              bool
	scopes                 []string
	audience               string
	groupsClaim            string
	deviceClientID         string
	secretsFunc            func(ctx context.Context) (cluster.AuthSecrets, error)
	httpClientFunc         func() (*http.Client, error)
	clusterUUID            string
	emailVerificationClaim string
	sessionHandler         SessionHandler

	// host is used for setting a valid callback URL when setting the relyingParty.
	// When creating the relyingParty, the OIDC library performs discovery (e.g. it calls the /well-known/oidc-configuration endpoint).
	// We don't want to perform this on every request, so we only do it when the request host changes.
	host string

	// expireConfig is used to expiry the relying party configuration before it is next used. This is so that proxy
	// configurations (core.https_proxy) can be applied to the HTTP client used to call the IdP.
	expireConfig bool

	// Map of sha256 hashes of sent access tokens to the expiry of their associated sessions.
	// This is used so that we can tell if a client is resending the same access token and omitting the session cookie.
	accessTokens   map[string]time.Time
	accessTokensMu sync.Mutex
}

// observeAccessTokenUse hashes the given token and checks the accessTokens map for an entry.
// If it finds an entry and the associated session has not expired, then the client is causing LXD to reach out to the
// IdP for authentication unnecessarily. In this case, a warning is logged containing the email address of the client.
// Note that we already log email addresses for lifecycle and security events, so confidentiality is not a concern.
// After this check, this function iterates over all (hashed) tokens and removes any whose associated session has expired
// (preventing the map from growing indefinitely).
func (o *Verifier) observeAccessTokenUse(token string, email string, sessionExpiry time.Time) {
	sum := sha256.Sum256([]byte(token))
	hash := hex.EncodeToString(sum[:])
	now := time.Now()

	o.accessTokensMu.Lock()
	defer o.accessTokensMu.Unlock()

	expiry, ok := o.accessTokens[hash]
	if ok && !now.After(expiry) {
		logger.Warn("Access token sent without session data but an associated session has not expired - the session may have been manually revoked", logger.Ctx{"email": email})
	}

	o.accessTokens[hash] = sessionExpiry

	// For logging purposes we only care about access tokens with associated non-expired sessions that were unaccompanied
	// by session credentials. Delete any map entries whose associated sessions have expired to ensure the map remains bounded.
	for h, exp := range o.accessTokens {
		if now.After(exp) {
			delete(o.accessTokens, h)
		}
	}
}

// AuthenticationResult represents an authenticated OIDC client.
type AuthenticationResult struct {
	IdentityType           string
	Subject                string
	Email                  string
	Name                   string
	IdentityProviderGroups []string
}

// AuthError represents an authentication error. If an error of this type is returned, the caller should call
// WriteHeaders on the response so that the client has the necessary information to log in using the device flow.
type AuthError struct {
	Err error
}

// Error implements the error interface for AuthError.
func (e AuthError) Error() string {
	return "Failed authenticating: " + e.Err.Error()
}

// Unwrap implements the xerrors.Wrapper interface for AuthError.
func (e AuthError) Unwrap() error {
	return e.Err
}

// Auth checks if a session cookie is present and tries to verify it. Otherwise, it checks if a bearer token was sent
// and verifies that instead (for the CLI).
func (o *Verifier) Auth(w http.ResponseWriter, r *http.Request) (*AuthenticationResult, error) {
	cookie, err := r.Cookie(cookieNameSession)
	if err == nil {
		// Session cookie exists, verify it.
		res, err := o.verifySession(r, w, cookie.Value)
		if err != nil {
			// If anything fails, delete the cookie.
			o.deleteSessionCookie(w)
			return nil, err
		}

		return res, nil
	}

	// If a bearer token is provided, it must be valid.
	bearerToken, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if ok && bearerToken != "" {
		return o.authenticateBearerToken(r, w, bearerToken, false)
	}

	// Return an AuthError, instructing the daemon to write OIDC headers for the client to use to obtain a token via the
	// device flow.
	return nil, AuthError{Err: errors.New("No credentials found")}
}

// userInfo calls the /userinfo endpoint of the configured issuer with the given access token.
// Note that this implementation is required because the zitadel library implementation asserts that the endpoint returns
// a value with a specific subject, which we can't do for opaque tokens.
func (o *Verifier) userInfo(ctx context.Context, relyingParty rp.RelyingParty, token string) (*oidc.UserInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, relyingParty.UserinfoEndpoint(), nil)
	if err != nil {
		return nil, err
	}

	// We only expect bearer tokens.
	req.Header.Set("Authorization", "Bearer "+token)
	var userinfo oidc.UserInfo
	err = httphelper.HttpRequest(relyingParty.HttpClient(), req, &userinfo)
	if err != nil {
		return nil, fmt.Errorf("Failed getting user info: %w", err)
	}

	return &userinfo, nil
}

// authenticateBearerToken calls the /userinfo endpoint with the given token to retrieve information about the user. Then
// starts a new session.
func (o *Verifier) authenticateBearerToken(r *http.Request, w http.ResponseWriter, accessToken string, sessionCookiePresent bool) (*AuthenticationResult, error) {
	agent, err := request.ParseUserAgent(r.UserAgent())
	if err != nil {
		return nil, api.StatusErrorf(http.StatusBadRequest, "Failed parsing user agent to determine persistent cookie feature: %w", err)
	}

	if !slices.Contains(agent.Features, api.ClientFeatureCookieJar) {
		return nil, api.StatusErrorf(http.StatusBadRequest, "OIDC authentication requires persistent cookie support. Please update your client")
	}

	// Function to check claims and start session.
	checkClaimsAndStartSession := func(claims rp.SubjectGetter, claimMap map[string]any) (*AuthenticationResult, error) {
		res, err := o.getResultFromClaims(claims, claimMap)
		if err != nil {
			return nil, fmt.Errorf("Failed parsing claims: %w", err)
		}

		exp, err := o.startSession(r, w, *res, nil)
		if err != nil {
			return nil, fmt.Errorf("Failed starting a new session: %w", err)
		}

		if !sessionCookiePresent {
			o.observeAccessTokenUse(accessToken, res.Email, *exp)
		}

		return res, nil
	}

	rpInfo, err := o.getRelyingPartyInfo(r.Context(), r.Host)
	if err != nil {
		return nil, fmt.Errorf("Could not verify OIDC configuration: %w", err)
	}

	// Attempt to parse the unverified token
	_, _, err = jwt.NewParser().ParseUnverified(accessToken, jwt.MapClaims{})
	if err == nil {
		// If it is a valid JWT, then it must be verifiable.
		claims, err := op.VerifyAccessToken[*oidc.AccessTokenClaims](r.Context(), accessToken, rpInfo.accessTokenVerifier)
		if err != nil {
			return nil, AuthError{Err: fmt.Errorf("Failed verifying access token: %w", err)}
		}

		// Check audience if required (admin configured, recommended)
		if o.audience != "" && !slices.Contains(claims.GetAudience(), o.audience) {
			return nil, AuthError{Err: errors.New("Failed validating access token audience")}
		}

		res, err := checkClaimsAndStartSession(claims, claims.Claims)
		if res != nil {
			return res, nil
		}

		_, isClaimErr := errors.AsType[insufficientClaimErr](err)
		if !isClaimErr {
			return nil, err
		}

		userInfo, err := o.userInfo(r.Context(), rpInfo.relyingParty, accessToken)
		if err != nil {
			return nil, AuthError{Err: fmt.Errorf("Failed calling user info endpoint: %w", err)}
		}

		return checkClaimsAndStartSession(userInfo, userInfo.Claims)
	}

	if rpInfo.discoveryConfiguration.IntrospectionEndpoint == "" {
		// If no introspection endpoint is advertised, and an audience is configured, we have no way to verify it.
		if o.audience != "" {
			return nil, errors.New("Failed verifying OIDC audience: The access token is not locally verifiable and the issuer does not offer token introspection")
		}
	} else {
		opts := []rs.Option{
			rs.WithClient(rpInfo.relyingParty.HttpClient()),
			rs.WithStaticEndpoints(rpInfo.discoveryConfiguration.TokenEndpoint, rpInfo.discoveryConfiguration.IntrospectionEndpoint),
		}

		resourceServer, err := rs.NewResourceServerClientCredentials(r.Context(), o.issuer, o.clientID, o.clientSecret, opts...)
		if err != nil {
			return nil, fmt.Errorf("Failed initializing resource server: %w", err)
		}

		resp, err := rs.Introspect[introspectionResponse](r.Context(), resourceServer, accessToken)
		if err != nil {
			return nil, fmt.Errorf("Failed performing token introspection: %w", err)
		}

		if !resp.Active {
			return nil, AuthError{errors.New("Token is not active")}
		}

		// Validate audience if set.
		if o.audience != "" && !slices.Contains(resp.Audience, o.audience) {
			return nil, AuthError{Err: errors.New("Failed validating access token audience")}
		}

		res, err := checkClaimsAndStartSession(resp, resp.Claims)
		if res != nil {
			return res, nil
		}

		_, isClaimErr := errors.AsType[insufficientClaimErr](err)
		if !isClaimErr {
			return nil, err
		}
	}

	// Opaque token and no introspection endpoint, but no audience has been configured.
	// Fallback to calling /userinfo
	userInfo, err := o.userInfo(r.Context(), rpInfo.relyingParty, accessToken)
	if err != nil {
		return nil, AuthError{Err: fmt.Errorf("Failed calling user info endpoint: %w", err)}
	}

	return checkClaimsAndStartSession(userInfo, userInfo.Claims)
}

// introspectionResponse wraps [oidc.IntrospectionResponse], implementing [rp.SubjectGetter] so that it can be used in [Verifier.getResultFromClaims].
// The introspection response is a plain embedding, so the JSON unmarshalling should work without issue.
type introspectionResponse struct {
	oidc.IntrospectionResponse
}

// GetSubject implements [rp.SubjectGetter] for [introspectionResponse], so that it can be used in [Verifier.getResultFromClaims].
func (i introspectionResponse) GetSubject() string {
	return i.Subject
}

// verifySession verifies the given session token in-memory, then gets the session details via the [SessionHandler] to
// return an [AuthenticationResult]. If the session token is expired but otherwise valid, the login will be re-confirmed
// with the IdP and a new session will be started. If the session token was signed by a key derived from an out-of-date
// cluster secret, a new session will be started without verifying the login, but the expiry will be the same as the
// expiry of the existing session.
func (o *Verifier) verifySession(r *http.Request, w http.ResponseWriter, sessionToken string) (*AuthenticationResult, error) {
	// Verify the token.
	sessionID, startNewSession, sessionExpired, err := o.verifySessionTokenSignature(r.Context(), sessionToken)
	if err != nil {
		return nil, fmt.Errorf("Session token invalid: %w", err)
	}

	// Handle session expiry
	if sessionExpired {
		return o.handleExpiredSession(r, w, *sessionID)
	}

	// Get the session details.
	res, expiry, err := o.sessionHandler.GetIdentityBySessionID(r.Context(), *sessionID)
	if err != nil {
		// Unexpected error.
		if !api.StatusErrorCheck(err, http.StatusNotFound) {
			return nil, fmt.Errorf("Failed getting session information: %w", err)
		}

		// If not found, check if the caller already sent a bearer token to reverify.
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if ok && token != "" {
			return o.authenticateBearerToken(r, w, token, true)
		}

		// Otherwise, the session was revoked.
		return nil, AuthError{Err: errors.New("Session revoked, please log in again")}
	}

	// If we signed the session with a key derived from an old cluster secret, start a new session and override the expiry.
	if startNewSession {
		_, err = o.startSession(r, w, *res, expiry)
		if err != nil {
			return nil, fmt.Errorf("Failed starting a new session: %w", err)
		}

		// Delete the old session from the database.
		err = o.sessionHandler.DeleteSession(r.Context(), *sessionID)
		if err != nil {
			logger.Warn("Failed deleting session with stale signing key from database", logger.Ctx{"session_uuid": sessionID.String(), "err": err})
		}
	}

	return res, nil
}

// handleExpiredSession attempts to start a new session based on details saved in an existing session. If no tokens are
// saved in the session, it checks if the caller sent their access token as an authorization header (CLI). If tokens are
// present, the identity is reverified using the access token. If this fails, the refresh token is used (if present) to
// get a new set of tokens.
func (o *Verifier) handleExpiredSession(r *http.Request, w http.ResponseWriter, sessionID uuid.UUID) (*AuthenticationResult, error) {
	defer func() {
		// Always delete the old session from the database.
		err := o.sessionHandler.DeleteSession(r.Context(), sessionID)
		if err != nil && !api.StatusErrorCheck(err, http.StatusNotFound) {
			logger.Warn("Failed deleting session with stale signing key from database", logger.Ctx{"session_uuid": sessionID.String(), "err": err})
		}
	}()

	// If the client sent a bearer token, try to authenticate with it, it might have a longer lifetime than the LXD session.
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		// Otherwise don't try to refresh tokens for a browser session.
		// For this we need an ID token, an ID token is proof of an authentication event.
		// Worst case the user has to log in again after their session expires.
		// Likely case is that they are still logged in with the IdP in the browser, so there will just be a couple of redirects.
		return nil, AuthError{errors.New("Session expired")}
	}

	return o.authenticateBearerToken(r, w, token, true)
}

// verifySessionTokenSignature returns an error if the token signature is invalid or has invalid claims (except for expiry).
// It returns the session ID, a boolean indicating whether the token was signed by a key derived from an out-of-date cluster
// secret, and a boolean indicating if the session has expired.
func (o *Verifier) verifySessionTokenSignature(ctx context.Context, sessionToken string) (sessionID *uuid.UUID, staleSigningKey bool, sessionExpired bool, err error) {
	// Check the cookie contents are as expected. We need to do this to get the session ID, this gives us a session
	// creation date from which we can determine which cluster secret was used to create the token signing key.
	sessionID, issuedAt, err := bearer.IsSessionToken(sessionToken, o.clusterUUID)
	if err != nil {
		return nil, false, false, fmt.Errorf("Invalid session token: %w", err)
	}

	// Find the secret that was used to obtain the signing key.
	secret, staleSigningKey, err := o.getSecretFromUsedAtTime(ctx, issuedAt.Unix())
	if err != nil {
		return nil, false, false, fmt.Errorf("Failed getting session token signing key: %w", err)
	}

	// Verify the token.
	err = bearer.VerifySessionToken(sessionToken, secret.Value, *sessionID)
	if err != nil {
		if !errors.Is(err, jwt.ErrTokenExpired) {
			// For any error other than expiry, the token is invalid (e.g. tampered with or used before issued at time).
			return nil, false, false, fmt.Errorf("Session token invalid: %w", err)
		}

		return sessionID, false, true, nil
	}

	return sessionID, staleSigningKey, false, nil
}

type insufficientClaimErr struct {
	err error
}

func (c insufficientClaimErr) Error() string {
	return c.err.Error()
}

func (c insufficientClaimErr) Unwrap() error {
	return c.err
}

// getResultFromClaims gets an AuthenticationResult from the given rp.SubjectGetter and claim map.
// It returns an error if any required values are not present or are invalid.
func (o *Verifier) getResultFromClaims(sg rp.SubjectGetter, claims map[string]any) (*AuthenticationResult, error) {
	email, err := o.getEmailFromClaims(claims)
	if err != nil {
		return nil, err
	}

	subject, err := o.getSubjectFromClaims(sg, claims)
	if err != nil {
		return nil, err
	}

	groups, err := o.getGroupsFromClaims(claims)
	if err != nil {
		return nil, err
	}

	var name string
	nameAny, ok := claims["name"]
	if ok {
		nameStr, ok := nameAny.(string)
		if ok {
			name = nameStr
		}
	}

	return &AuthenticationResult{
		IdentityType:           api.IdentityTypeOIDCClient,
		Subject:                subject,
		Email:                  email,
		Name:                   name,
		IdentityProviderGroups: groups,
	}, nil
}

// getSubjectFromClaims returns the "sub" claim for most IdPs. For Entra ID it returns the unique tenant and object ID pair.
func (o *Verifier) getSubjectFromClaims(sg rp.SubjectGetter, claims map[string]any) (string, error) {
	if o.isEntraID {
		tenantAny, ok := claims["tid"]
		if !ok {
			return "", insufficientClaimErr{err: errors.New("Token does not contain a tenant ID")}
		}

		tenantID, ok := tenantAny.(string)
		if !ok {
			return "", fmt.Errorf("Token claim %q has incorrect type (expected %T, got %T)", "tid", "", tenantAny)
		}

		objectAny, ok := claims["oid"]
		if !ok {
			return "", insufficientClaimErr{err: errors.New("Token does not contain an object ID")}
		}

		objectID, ok := objectAny.(string)
		if !ok {
			return "", fmt.Errorf("Token claim %q has incorrect type (expected %T, got %T)", "oid", "", tenantAny)
		}

		return tenantID + "/" + objectID, nil
	}

	subject := sg.GetSubject()
	if subject == "" {
		return "", insufficientClaimErr{err: errors.New("Token does not contain a subject")}
	}

	return subject, nil
}

// getEmailFromClaims gets a valid email address from the claims or returns an error.
func (o *Verifier) getEmailFromClaims(claims map[string]any) (string, error) {
	err := o.checkEmailIsVerified(claims)
	if err != nil {
		return "", err
	}

	emailAny, ok := claims[oidc.ScopeEmail]
	if !ok {
		return "", insufficientClaimErr{err: errors.New("Token does not contain an email address")}
	}

	email, ok := emailAny.(string)
	if !ok {
		return "", insufficientClaimErr{err: fmt.Errorf("Token claim %q has incorrect type (expected %T, got %T)", "email", "", emailAny)}
	}

	_, err = mail.ParseAddress(email)
	if err != nil {
		return "", insufficientClaimErr{err: fmt.Errorf("Token claim %q contains a value %q that is not a valid email address: %w", "email", email, err)}
	}

	return email, nil
}

// checkEmailIsVerified inspects the claims and returns an error if the email is not verified.
func (o *Verifier) checkEmailIsVerified(claims map[string]any) error {
	// Skip if "none". An explicit warning is given on the configuration about this, and this is not the default value.
	// Some IdPs have no concept of email verification. For example, AD FS considers emails to be attributes specified
	// by the domain administrator, so it doesn't consider them special or verify them in any way.
	if o.emailVerificationClaim == "none" {
		return nil
	}

	if o.emailVerificationClaim == xmsEdovClaim {
		xmsEdovAny, ok := claims[xmsEdovClaim]
		if !ok {
			// If not present, return an insufficient claim error to indicate that the caller can try to read this claim
			// from another source. For all other cases return a hard error.
			return insufficientClaimErr{err: fmt.Errorf("The %q claim is required", xmsEdovClaim)}
		}

		xmsEdov, ok := xmsEdovAny.(bool)
		if !ok {
			return fmt.Errorf("The %q claim is not an expected type (expected %T, got %T)", xmsEdovClaim, true, xmsEdovAny)
		}

		if !xmsEdov {
			return fmt.Errorf("The %q claim is required", xmsEdovClaim)
		}

		return nil
	}

	emailVerifiedAny, ok := claims[o.emailVerificationClaim]
	if !ok {
		// Return an insufficient claim error only if the email claim is not present. This allows access token verification
		// to attempt to retrieve the claim by other means (such as /userinfo). Hard errors are returned if the claim is
		// present and its value is false or invalid.
		return insufficientClaimErr{err: fmt.Errorf("The %q claim is required", o.emailVerificationClaim)}
	}

	switch emailVerified := emailVerifiedAny.(type) {
	case bool:
		if emailVerified {
			return nil
		}

	case string:
		if shared.IsTrue(emailVerified) {
			return nil
		}

	default:
		return fmt.Errorf("The %q claim is not an expected type (expected %T or %T, got %T)", o.emailVerificationClaim, true, "", emailVerified)
	}

	return errors.New("Email must be verified")
}

// getGroupsFromClaims attempts to get the configured groups claim from the token claims and warns if it is not present
// or is not a valid type. The custom claims are an unmarshalled JSON object.
func (o *Verifier) getGroupsFromClaims(customClaims map[string]any) ([]string, error) {
	if o.groupsClaim == "" {
		return []string{}, nil
	}

	groupsClaimAny, ok := customClaims[o.groupsClaim]
	if !ok {
		return nil, insufficientClaimErr{err: fmt.Errorf("The %q claim is required", o.groupsClaim)}
	}

	groupsArr, ok := groupsClaimAny.([]any)
	if !ok {
		return nil, fmt.Errorf("Unexpected type for OIDC groups custom claim (expected %T, got %T)", []string{}, groupsClaimAny)
	}

	groups := make([]string, 0, len(groupsArr))
	for _, groupNameAny := range groupsArr {
		groupName, ok := groupNameAny.(string)
		if !ok {
			return nil, fmt.Errorf("Unexpected type for OIDC groups custom claim (expected %T, got %T)", []string{}, groupsClaimAny)
		}

		groups = append(groups, groupName)
	}

	return groups, nil
}

// Login is a http.Handler than initiates the login flow for the UI.
func (o *Verifier) Login(w http.ResponseWriter, r *http.Request) {
	rpInfo, err := o.getRelyingPartyInfo(r.Context(), r.Host)
	if err != nil {
		_ = response.ErrorResponse(http.StatusInternalServerError, fmt.Errorf("Login failed: %w", err).Error()).Render(w, r)
		return
	}

	// Use a v7 UUID for the login ID. Encoding the current unix epoch into the ID allows us to determine if an
	// outdated secret was used for encryption key generation.
	loginID, err := uuid.NewV7()
	if err != nil {
		_ = response.ErrorResponse(http.StatusInternalServerError, fmt.Errorf("Login failed: Failed creating a login identifier: %w", err).Error()).Render(w, r)
		return
	}

	// Create a login ID cookie. This will be deleted after the login flow is completed in /oidc/callback.
	loginIDCookie := &http.Cookie{
		Name:     cookieNameLoginID,
		Path:     "/",
		Value:    loginID.String(),
		Secure:   true,
		HttpOnly: true,
		// Lax mode is required because the auth flow ends in a redirect to /oidc/callback. In Strict mode, even though
		// we're being redirected to the same URL, the browser doesn't send this cookie to the callback because of the
		// redirect (making it cross-origin).
		SameSite: http.SameSiteLaxMode,
	}

	// Set the login cookie on the request. This is required so that the AuthURLHandler below is able to use it to derive
	// cookie encryption keys that are unique to this login flow and can be recreated on any cluster member (see
	// [Verifier.setRelyingParty] and https://github.com/canonical/lxd/issues/13644).
	r.AddCookie(loginIDCookie)

	// Set the login cookie on the response. This stores the salt for cookie encryption key derivation on the client,
	// for use in /oidc/callback (see [Verifier.setRelyingParty] and https://github.com/canonical/lxd/issues/13644). We
	// must set this on the response now, because the AuthURLHandler below will send a HTTP redirect.
	http.SetCookie(w, loginIDCookie)

	handler := rp.AuthURLHandler(func() string { return uuid.New().String() }, rpInfo.relyingParty)
	handler(w, r)
}

// Logout always deletes the session cookie. If the caller is logged in with a valid session cookie, then that session
// deleted from the database.
func (o *Verifier) Logout(w http.ResponseWriter, r *http.Request) {
	defer func() {
		// Always delete session cookie and redirect to the login page.
		o.deleteSessionCookie(w)
		http.Redirect(w, r, "/ui/login/", http.StatusFound)
	}()

	sessionCookie, err := r.Cookie(cookieNameSession)
	if err != nil {
		// Not logged in.
		return
	}

	sessionID, _, _, err := o.verifySessionTokenSignature(r.Context(), sessionCookie.Value)
	if err != nil {
		// Not logged in.
		return
	}

	// Delete the current session
	err = o.sessionHandler.DeleteSession(r.Context(), *sessionID)
	if err != nil && !api.StatusErrorCheck(err, http.StatusNotFound) {
		logger.Warn("Cannot delete session after OIDC logout", logger.Ctx{"session_uuid": sessionID.String(), "err": err})
	}
}

// Callback is a http.HandlerFunc which implements the code exchange required on the /oidc/callback endpoint.
func (o *Verifier) Callback(w http.ResponseWriter, r *http.Request) {
	// Always delete the login_id cookie on callback. If the callback fails and this is not deleted, the same login ID is
	// resent. The login handler then sets an additional login_id cookie, and it isn't clear to the callback which one
	// to use. So it uses the first one, and fails to decrypt the state and PKCE cookies.
	http.SetCookie(w, &http.Cookie{
		Name:     cookieNameLoginID,
		Path:     "/",
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Expires:  time.Unix(0, 0),
	})

	rpInfo, err := o.getRelyingPartyInfo(r.Context(), r.Host)
	if err != nil {
		_ = response.ErrorResponse(http.StatusInternalServerError, fmt.Errorf("OIDC callback failed: %w", err).Error()).Render(w, r)
		return
	}

	userInfoFallback := func(accessToken string) (*AuthenticationResult, error) {
		userInfo, err := o.userInfo(r.Context(), rpInfo.relyingParty, accessToken)
		if err != nil {
			return nil, fmt.Errorf("Failed getting caller identity: %w", err)
		}

		res, err := o.getResultFromClaims(userInfo, userInfo.Claims)
		if err != nil {
			return nil, fmt.Errorf("Failed parsing user info response: %w", err)
		}

		return res, nil
	}

	callback := func(ctx context.Context, tokens *oidc.Tokens[*oidc.IDTokenClaims]) error {
		// In the callback, we already have all user details in the ID token claims, so we can use that to get the authentication result.
		res, err := o.getResultFromClaims(tokens.IDTokenClaims, tokens.IDTokenClaims.Claims)
		if err != nil {
			_, isClaimErr := errors.AsType[insufficientClaimErr](err)
			if !isClaimErr {
				return err
			}

			if tokens.AccessToken == "" || !isClaimErr {
				return fmt.Errorf("Failed getting user details from ID token: %w", err)
			}

			// Some providers will not add all required claims to the ID token because they are stored plaintext (base64) in the token body.
			// If we fail to get the subject and email address (which are the only required fields), fall back to hitting the userinfo endpoint.
			// We can only do this if the authorization code flow returned an access token.
			// Note: We do not need to verify the "oidc.audience" for this access token because it is not being used to authenticate to our API.
			// We are sending it to the IdP so that we can call /userinfo, they will verify it there.
			var fallBackErr error
			res, fallBackErr = userInfoFallback(tokens.AccessToken)
			if fallBackErr != nil {
				return errors.Join(err, fmt.Errorf("Failed getting user details via access token: %w", fallBackErr))
			}
		}

		_, err = o.startSession(r, w, *res, nil)
		if err != nil {
			return fmt.Errorf("Failed starting a new session: %w", err)
		}

		return nil
	}

	handler := rp.CodeExchangeHandler(func(w http.ResponseWriter, r *http.Request, tokens *oidc.Tokens[*oidc.IDTokenClaims], state string, rp rp.RelyingParty) {
		err = callback(r.Context(), tokens)
		if err != nil {
			_ = response.SmartError(fmt.Errorf("Failed running OIDC callback: %w", err)).Render(w, r)
			return
		}

		// Send to the UI.
		// NOTE: Once the UI does the redirection on its own, we may be able to use the referer here instead.
		http.Redirect(w, r, "/ui/", http.StatusMovedPermanently)
	}, rpInfo.relyingParty)

	handler(w, r)
}

// WriteHeaders writes the OIDC configuration as HTTP headers so the client can initatiate the device code flow.
func (o *Verifier) WriteHeaders(w http.ResponseWriter) error {
	w.Header().Set("X-LXD-OIDC-issuer", o.issuer)
	w.Header().Set("X-LXD-OIDC-clientid", o.deviceClientID)
	w.Header().Set("X-LXD-OIDC-audience", o.audience)

	// Continue to sent groups claim header for compatibility with older clients
	w.Header().Set("X-LXD-OIDC-groups-claim", o.groupsClaim)

	scopesJSON, err := json.Marshal(o.scopes)
	if err != nil {
		return fmt.Errorf("Failed marshaling OIDC scopes: %w", err)
	}

	w.Header().Set("X-LXD-OIDC-scopes", string(scopesJSON))

	return nil
}

// IsRequest checks if the request is using OIDC authentication. We check for the presence of the Authorization header
// or one of the ID or refresh tokens and the session cookie.
func (*Verifier) IsRequest(r *http.Request) bool {
	if r.Header.Get("Authorization") != "" {
		return true
	}

	_, err := r.Cookie(cookieNameSession)
	return err == nil
}

// ExpireConfig sets the expiry time of the current configuration to zero. This forces the verifier to reconfigure the
// relying party the next time a user authenticates.
func (o *Verifier) ExpireConfig() {
	o.expireConfig = true
}

// getRelyingPartyInfo ensures that the relyingParty and accessTokenVerifier fields of the Verifier are non-nil. Additionally,
// if the given host is different from the Verifier host we reset the relyingParty to ensure the callback URL is set
// correctly.
func (o *Verifier) getRelyingPartyInfo(ctx context.Context, host string) (*relyingPartyInfo, error) {
	rpInfo := o.relyingPartyInfo.Load()
	if rpInfo != nil && host == o.host && !o.expireConfig {
		return rpInfo, nil
	}

	o.relyingPartyInfoMu.Lock()
	defer o.relyingPartyInfoMu.Unlock()

	// Try again in case another caller entered this block while we were waiting for the lock.
	rpInfo = o.relyingPartyInfo.Load()
	if rpInfo != nil && host == o.host && !o.expireConfig {
		return rpInfo, nil
	}

	// The relying party sets cookies for the following values:
	// - "state": Used to prevent CSRF attacks (https://datatracker.ietf.org/doc/html/rfc6749#section-10.12).
	// - "pkce": Used to prevent authorization code interception attacks (https://datatracker.ietf.org/doc/html/rfc7636).
	//
	// If LXD is deployed behind a load balancer, it's possible that the IdP will redirect the caller to a different
	// cluster member than the member that initiated the flow. To handle this, we set a "login_id" cookie at the start
	// of the flow, then derive cookie encryption keys from that login ID from the cluster secret using HMAC (the
	// same way that we do for OIDC tokens). See https://github.com/canonical/lxd/issues/13644.
	cookieHandler := httphelper.NewRequestAwareCookieHandler(func(r *http.Request) (*securecookie.SecureCookie, error) {
		loginID, err := r.Cookie(cookieNameLoginID)
		if err != nil {
			return nil, fmt.Errorf("Failed getting login ID cookie: %w", err)
		}

		loginUUID, err := uuid.Parse(loginID.Value)
		if err != nil {
			return nil, fmt.Errorf("Failed parsing login ID cookie: %w", err)
		}

		// For the auth code flow, ignore the boolean which tells us to start a new session. We only care that
		// we are able to decrypt cookies when the flow is complete. These cookies don't need to persist.
		secureCookie, err := o.secureCookieFromV7UUID(r.Context(), loginUUID)
		if err != nil {
			return nil, err
		}

		return secureCookie, nil
	})

	httpClient, err := o.httpClientFunc()
	if err != nil {
		return nil, fmt.Errorf("Failed getting a HTTP client: %w", err)
	}

	options := []rp.Option{
		rp.WithCookieHandler(cookieHandler),
		rp.WithVerifierOpts(rp.WithIssuedAtOffset(5 * time.Second)),
		rp.WithPKCE(cookieHandler),
		rp.WithHTTPClient(httpClient),
	}

	relyingParty, err := rp.NewRelyingPartyOIDC(ctx, o.issuer, o.clientID, o.clientSecret, "https://"+host+"/oidc/callback", o.scopes, options...)
	if err != nil {
		return nil, fmt.Errorf("Failed getting OIDC relying party: %w", err)
	}

	// A separate discovery must be performed to get the token introspection endpoint, which is not exposed by the
	// relying party or access token verifier.
	discoveryConfiguration, err := client.Discover(ctx, o.issuer, relyingParty.HttpClient())
	if err != nil {
		return nil, fmt.Errorf("Failed performing OIDC discovery: %w", err)
	}

	accessTokenVerifier := op.NewAccessTokenVerifier(o.issuer, relyingParty.IDTokenVerifier().KeySet)
	rpInfo = &relyingPartyInfo{
		relyingParty:           relyingParty,
		accessTokenVerifier:    accessTokenVerifier,
		discoveryConfiguration: discoveryConfiguration,
	}

	o.relyingPartyInfo.Store(rpInfo)

	o.host = host
	o.expireConfig = false

	return rpInfo, nil
}

// startSession starts a new session via the [SessionHandler]. It then issues a token and sets it as a cookie for future
// authentication.
func (o *Verifier) startSession(r *http.Request, w http.ResponseWriter, res AuthenticationResult, expiryOverride *time.Time) (*time.Time, error) {
	secrets, err := o.secretsFunc(r.Context())
	if err != nil {
		return nil, err
	}

	sessionID, expiry, err := o.sessionHandler.StartSession(r, res, expiryOverride)
	if err != nil {
		return nil, err
	}

	token, err := encryption.GetOIDCSessionToken(secrets[0].Value, *sessionID, o.clusterUUID, *expiry)
	if err != nil {
		return nil, err
	}

	http.SetCookie(w, &http.Cookie{
		Name:     cookieNameSession,
		Path:     "/",
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Value:    token,
		// This sets the cookie to expire [SessionCookieExpiryBuffer] after the token within the cookie expires.
		// This allows sessions to be refreshed.
		Expires: expiry.Add(SessionCookieExpiryBuffer),
	})

	return expiry, nil
}

// deleteSessionCookie deletes the session cookie.
func (o *Verifier) deleteSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     cookieNameSession,
		Path:     "/",
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Expires:  time.Unix(0, 0),
	})
}

// getSecretFromUsedAtTime returns the secret that should have been used to encrypt a cookie or sign a token at the
// given unix time in seconds. A "needsRefresh" boolean is returned to indicate if the returned secret is not the most
// recent, this prompts the Verifier to refresh the session token, so that it doesn't become unverifiable.
func (o *Verifier) getSecretFromUsedAtTime(ctx context.Context, usedAtTimeUnixSeconds int64) (secret *cluster.AuthSecret, needsRefresh bool, err error) {
	secrets, err := o.secretsFunc(ctx)
	if err != nil {
		return nil, false, err
	}

	for i := range secrets {
		// If this secret was created after the used at, skip.
		if secrets[i].CreationDate.Unix() > usedAtTimeUnixSeconds {
			continue
		}

		// Take the first secret that was created before the used at time.
		secret = &secrets[i]
		if i > 0 {
			// If this isn't the most recent secret, indicate that the newest secret should be used next time.
			needsRefresh = true
		}

		break
	}

	// If the found secret was created after the session started, return an error
	if secret == nil {
		return nil, false, errors.New("No secrets were in date")
	}

	return secret, needsRefresh, nil
}

// secureCookieFromV7UUID returns a *securecookie.SecureCookie that is secure, unique to each client, and possible to
// decrypt on all cluster members. To do this we use the cluster secret as an input seed to HMAC and use the given
// [uuid.UUID] as a salt. The UUID must be stored as a plaintext cookie so that we can regenerate the keys upon the
// next request. The UUID must be a v7 UUID so that we are able to determine the cluster secret that was used as a seed
// when decrypting.
func (o *Verifier) secureCookieFromV7UUID(ctx context.Context, sessionID uuid.UUID) (*securecookie.SecureCookie, error) {
	// Get the sessionID as a binary so that we can use it as a salt.
	salt, err := sessionID.MarshalBinary()
	if err != nil {
		return nil, fmt.Errorf("Failed marshaling session ID as binary: %w", err)
	}

	// Get the secret used when the session was created
	sessionStartedAtSeconds, _ := sessionID.Time().UnixTime()
	secret, _, err := o.getSecretFromUsedAtTime(ctx, sessionStartedAtSeconds)
	if err != nil {
		return nil, err
	}

	// Derive a hash key. The hash key is used to verify the integrity of decrypted values using HMAC.
	// Use a key length of 64. This instructs the securecookie library to use HMAC-SHA512.
	cookieHashKey, err := encryption.CookieHashKey(secret.Value, salt)
	if err != nil {
		return nil, fmt.Errorf("Failed creating secure cookie hash key: %w", err)
	}

	// Derive a block key. The block key is used to perform AES encryption on the cookie contents.
	// Use a key length of 32. This instructs the securecookie library to use AES-256.
	cookieBlockKey, err := encryption.CookieBlockKey(secret.Value, salt)
	if err != nil {
		return nil, fmt.Errorf("Failed creating secure cookie block key: %w", err)
	}

	return securecookie.New(cookieHashKey, cookieBlockKey), nil
}

// IssuerIsEntraID returns true if the given issuer URL is a Microsoft Entra ID (v2.0) issuer.
func IssuerIsEntraID(issuer string) (bool, error) {
	issuerURL, err := url.Parse(issuer)
	if err != nil {
		return false, fmt.Errorf("Failed parsing issuer URL %q: %w", issuer, err)
	}

	// We currently don't require HTTPS because it would prevent us from testing it.
	// We need to update mini-oidc so that it serves HTTPS and configure the test suite to trust it.
	if issuerURL.Scheme != "https" {
		return false, nil
	}

	if issuerURL.Host != entraIDIssuerHost {
		return false, nil
	}

	tenantID, version, ok := strings.Cut(strings.Trim(issuerURL.Path, "/"), "/")
	if !ok {
		return false, nil
	}

	if version != "v2.0" {
		return false, nil
	}

	// Tenant IDs are always UUIDs
	_, err = uuid.Parse(tenantID)
	return err == nil, nil
}

// NewVerifier returns a Verifier.
func NewVerifier(ctx context.Context, issuer string, clientID string, clientSecret string, scopes []string, audience string, groupsClaim string, deviceClientID string, emailVerificationClaim string, clusterUUID string, networkAddress string, secretsFunc func(ctx context.Context) (cluster.AuthSecrets, error), httpClientFunc func() (*http.Client, error), sessionHandler SessionHandler) (*Verifier, error) {
	isEntraID, err := IssuerIsEntraID(issuer)
	if err != nil {
		return nil, err
	}

	if emailVerificationClaim == "" {
		emailVerificationClaim = emailVerifiedClaim
		if isEntraID {
			emailVerificationClaim = xmsEdovClaim
		}
	}

	verifier := &Verifier{
		issuer:                 issuer,
		isEntraID:              isEntraID,
		clientID:               clientID,
		clientSecret:           clientSecret,
		scopes:                 scopes,
		audience:               audience,
		groupsClaim:            groupsClaim,
		deviceClientID:         deviceClientID,
		emailVerificationClaim: emailVerificationClaim,
		clusterUUID:            clusterUUID,
		secretsFunc:            secretsFunc,
		httpClientFunc:         httpClientFunc,
		sessionHandler:         sessionHandler,
		accessTokens:           make(map[string]time.Time),
	}

	// Ensure configuration is valid with daemon's network address.
	_, err = verifier.getRelyingPartyInfo(ctx, networkAddress)
	if err != nil {
		return nil, fmt.Errorf("Failed ensuring new verifier's configuration: %w", err)
	}

	return verifier, nil
}
