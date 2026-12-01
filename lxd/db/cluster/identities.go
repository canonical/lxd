//go:build linux && cgo && !agent

package cluster

import (
	"context"
	"crypto/x509"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/canonical/lxd/lxd/certificate"
	"github.com/canonical/lxd/lxd/db/query"
	"github.com/canonical/lxd/lxd/identity"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/entity"
)

// AuthMethod is a database representation of an authentication method.
//
// AuthMethod is defined on string so that API constants can be converted by casting. The [sql.Scanner] and
// [driver.Valuer] interfaces are implemented on this type such that the string constants are converted into their int64
// counterparts as they are written to the database, or converted back into an [AuthMethod] as they are read from the
// database. It is not possible to read/write an invalid authentication methods from/to the database when using this type.
type AuthMethod string

const (
	authMethodTLS    int64 = 1
	authMethodOIDC   int64 = 2
	authMethodBearer int64 = 3
)

// authMethodCodeToText maps the database code for an authentication method to it's string representation.
var authMethodCodeToText = map[int64]string{
	authMethodTLS:    api.AuthenticationMethodTLS,
	authMethodOIDC:   api.AuthenticationMethodOIDC,
	authMethodBearer: api.AuthenticationMethodBearer,
}

// ScanInteger implements [query.IntegerScanner] for [AuthMethod]. This simplifies the Scan implementation.
func (a *AuthMethod) ScanInteger(authMethodCode int64) error {
	text, ok := authMethodCodeToText[authMethodCode]
	if !ok {
		return fmt.Errorf("Unknown authentication method %d", authMethodCode)
	}

	*a = AuthMethod(text)
	return nil
}

// Scan implements [sql.Scanner] for [AuthMethod]. This converts the integer value back into the correct API constant or
// returns an error.
func (a *AuthMethod) Scan(value any) error {
	return query.ScanValue(value, a, false)
}

// Value implements [driver.Valuer] for [AuthMethod]. This converts the API constant into an integer or throws an error.
func (a AuthMethod) Value() (driver.Value, error) {
	switch a {
	case api.AuthenticationMethodTLS:
		return authMethodTLS, nil
	case api.AuthenticationMethodOIDC:
		return authMethodOIDC, nil
	case api.AuthenticationMethodBearer:
		return authMethodBearer, nil
	}

	return nil, fmt.Errorf("Invalid authentication method %q", a)
}

// IdentityType indicates the type of the identity.
//
// IdentityType is defined on string so that API constants can be converted by casting. The [sql.Scanner] and
// [driver.Valuer] interfaces are implemented on this type such that the string constants are converted into their int64
// counterparts as they are written to the database, or converted back into an [IdentityType] as they are read from the
// database. It is not possible to read/write an invalid identity types from/to the database when using this type.
type IdentityType string

// ScanInteger implements [query.IntegerScanner] for [IdentityType]. This simplifies the Scan implementation.
func (i *IdentityType) ScanInteger(identityTypeCode int64) error {
	idType, err := identity.NewFromCode(identityTypeCode)
	if err != nil {
		return err
	}

	*i = IdentityType(idType.Name())

	return nil
}

// Scan implements [sql.Scanner] for [IdentityType]. This converts the integer value back into the correct API constant or
// returns an error.
func (i *IdentityType) Scan(value any) error {
	return query.ScanValue(value, i, false)
}

// Value implements [driver.Valuer] for [IdentityType]. This converts the API constant into an integer or throws an error.
func (i IdentityType) Value() (driver.Value, error) {
	idType, err := identity.New(string(i))
	if err != nil {
		return nil, err
	}

	return idType.Code(), nil
}

// ActiveType returns the active version of the identity type.
func (i IdentityType) ActiveType() (IdentityType, error) {
	switch i {
	case api.IdentityTypeCertificateClientPending:
		return api.IdentityTypeCertificateClient, nil
	case api.IdentityTypeCertificateClusterLinkPending:
		return api.IdentityTypeCertificateClusterLink, nil
	case api.IdentityTypeBearerTokenClientPending:
		return api.IdentityTypeBearerTokenClient, nil
	case api.IdentityTypeBearerTokenDevLXDPending:
		return api.IdentityTypeBearerTokenDevLXD, nil
	case api.IdentityTypeBearerTokenInitialUIPending:
		return api.IdentityTypeBearerTokenInitialUI, nil
	default:
		return "", fmt.Errorf("Identities of type %q cannot be activated", i)
	}
}

// PendingType returns the pending version of an active bearer identity type.
// A bearer identity is demoted to its pending type when its token is revoked and no signing key remains.
// It returns an error for types that cannot be demoted to a pending variant.
func (i IdentityType) PendingType() (IdentityType, error) {
	switch i {
	case api.IdentityTypeBearerTokenClient:
		return api.IdentityTypeBearerTokenClientPending, nil
	case api.IdentityTypeBearerTokenDevLXD:
		return api.IdentityTypeBearerTokenDevLXDPending, nil
	case api.IdentityTypeBearerTokenInitialUI:
		return api.IdentityTypeBearerTokenInitialUIPending, nil
	default:
		return "", fmt.Errorf("Identities of type %q cannot be made pending", i)
	}
}

// toCertificateAPIType returns the API equivalent type.
func (i IdentityType) toCertificateType() (certificate.Type, error) {
	idType, err := identity.New(string(i))
	if err != nil {
		return -1, err
	}

	certType, err := idType.LegacyCertificateType()
	if err != nil {
		return -1, fmt.Errorf("Identity type %q is not a certificate", i)
	}

	return certType, nil
}

// IdentitiesRow is a database representation of any authenticated party.
// db:model identities
type IdentitiesRow struct {
	ID         int64        `db:"id"`
	AuthMethod AuthMethod   `db:"auth_method"`
	Type       IdentityType `db:"type"`
	Identifier string       `db:"identifier"`
	Name       string       `db:"name"`
	Metadata   string       `db:"metadata"`
}

// APIName implements [query.APINamer] for API friendly error messages.
func (IdentitiesRow) APIName() string {
	return "Identity"
}

// APIPluralName implements [query.APIPluralNamer] for [IdentitiesRow] to override default pluralisation behaviour for
// error messages (which simply appends an "s").
func (IdentitiesRow) APIPluralName() string {
	return "Identities"
}

// ToCertificate converts an [IdentitiesRow] to a [CertificateLegacy].
func (i IdentitiesRow) ToCertificate(idToCert map[int64][]string) (*CertificateLegacy, error) {
	if idToCert == nil {
		return nil, errors.New("Missing required certificate data")
	}

	certs, ok := idToCert[i.ID]
	if !ok || len(certs) == 0 {
		return nil, errors.New("No certificate data")
	}

	certificateType, err := i.Type.toCertificateType()
	if err != nil {
		return nil, fmt.Errorf("Failed converting identity type to certificate type: %w", err)
	}

	identityType, err := identity.New(string(i.Type))
	if err != nil {
		return nil, fmt.Errorf("Failed checking restricted status of identity: %w", err)
	}

	isRestricted := !identityType.IsAdmin()

	// Metrics certificates can be both restricted and unrestricted.
	// But an unrestricted metrics certificate has still less permissions as an unrestricted client certificate.
	// So it does not have full access to LXD only the metrics endpoint.
	if i.Type == api.IdentityTypeCertificateMetricsUnrestricted {
		isRestricted = false
	}

	c := &CertificateLegacy{
		ID:          i.ID,
		Fingerprint: i.Identifier,
		Type:        certificateType,
		Name:        i.Name,
		// Expect that the zeroth entry is the most recent.
		Certificate: certs[0],
		Restricted:  isRestricted,
	}

	return c, nil
}

// OIDCMetadata contains metadata for OIDC identities.
type OIDCMetadata struct {
	Subject                string   `json:"subject"`
	IdentityProviderGroups []string `json:"identity_provider_groups"`
}

// Equals returns true if the given [OIDCMetadata] is equal to the receiver.
func (o OIDCMetadata) Equals(m OIDCMetadata) bool {
	if o.Subject != m.Subject {
		return false
	}

	slices.Sort(o.IdentityProviderGroups)
	slices.Sort(m.IdentityProviderGroups)
	return slices.Equal(o.IdentityProviderGroups, m.IdentityProviderGroups)
}

// OIDCMetadata returns the identity metadata as [OIDCMetadata]. The [AuthMethod] of the [IdentitiesRow] must be [api.AuthenticationMethodOIDC].
func (i IdentitiesRow) OIDCMetadata() (*OIDCMetadata, error) {
	if i.AuthMethod != api.AuthenticationMethodOIDC {
		return nil, fmt.Errorf("Cannot extract OIDC metadata from identity: Identity has authentication method %q (%q required)", i.AuthMethod, api.AuthenticationMethodOIDC)
	}

	var metadata OIDCMetadata
	err := json.Unmarshal([]byte(i.Metadata), &metadata)
	if err != nil {
		return nil, fmt.Errorf("Failed unmarshaling OIDC metadata: %w", err)
	}

	return &metadata, nil
}

// PendingTLSMetadata contains metadata for the pending TLS certificate identity type.
type PendingTLSMetadata struct {
	Secret string    `json:"secret"`
	Expiry time.Time `json:"expiry"`
}

// PendingTLSMetadata returns the pending TLS identity metadata.
func (i IdentitiesRow) PendingTLSMetadata() (*PendingTLSMetadata, error) {
	identityType, err := identity.New(string(i.Type))
	if err != nil {
		return nil, err
	}

	if !identityType.IsPending() {
		return nil, api.StatusErrorf(http.StatusBadRequest, "Cannot extract pending %q TLS identity secret: Identity is not pending", i.Type)
	}

	// Pending identities of other authentication methods carry different metadata, so reject them rather than
	// reporting an empty secret and expiry for them.
	if identityType.AuthenticationMethod() != api.AuthenticationMethodTLS {
		return nil, api.StatusErrorf(http.StatusBadRequest, "Cannot extract pending %q TLS identity secret: Identity does not authenticate with TLS", i.Type)
	}

	var metadata PendingTLSMetadata
	err = json.Unmarshal([]byte(i.Metadata), &metadata)
	if err != nil {
		return nil, api.StatusErrorf(http.StatusInternalServerError, "Failed unmarshaling pending TLS identity metadata: %w", err)
	}

	return &metadata, nil
}

// BearerMetadata contains metadata for bearer identity types.
type BearerMetadata struct {
	// TokenExpiry is the expiry of the issued token for the identity.
	// It is nil when no token has been issued, or when the token has been revoked.
	TokenExpiry *time.Time `json:"token_expiry,omitempty"`
}

// BearerMetadata returns the identity metadata as [BearerMetadata]. The [AuthMethod] of the
// [IdentitiesRow] must be [api.AuthenticationMethodBearer].
func (i IdentitiesRow) BearerMetadata() (*BearerMetadata, error) {
	if i.AuthMethod != api.AuthenticationMethodBearer {
		return nil, fmt.Errorf("Cannot extract bearer metadata from identity: Identity has authentication method %q (%q required)", i.AuthMethod, api.AuthenticationMethodBearer)
	}

	// Bearer identities created before token expiry was recorded have empty metadata.
	if i.Metadata == "" {
		return &BearerMetadata{}, nil
	}

	var metadata BearerMetadata
	err := json.Unmarshal([]byte(i.Metadata), &metadata)
	if err != nil {
		return nil, fmt.Errorf("Failed unmarshaling bearer metadata: %w", err)
	}

	return &metadata, nil
}

// SetBearerTokenExpiry sets the expiry of the issued token in the identity metadata. A nil expiry records
// that the identity has no usable token. The [AuthMethod] of the [IdentitiesRow] must be
// [api.AuthenticationMethodBearer]. The change is persisted by [query.UpdateByPrimaryKey].
func (i *IdentitiesRow) SetBearerTokenExpiry(expiry *time.Time) error {
	metadata, err := i.BearerMetadata()
	if err != nil {
		return err
	}

	// A non-nil expiry is signed into the token as a JWT NumericDate, which has second
	// precision, so we truncate to second precision before storing it to ensure the expiry
	// reported for a listed identity is identical to the one the token itself carries.
	metadata.TokenExpiry = nil
	if expiry != nil {
		truncated := expiry.UTC().Truncate(time.Second)
		metadata.TokenExpiry = &truncated
	}

	b, err := json.Marshal(metadata)
	if err != nil {
		return fmt.Errorf("Failed marshaling bearer metadata: %w", err)
	}

	i.Metadata = string(b)

	return nil
}

// ToAPI converts an [IdentitiesRow] to an [api.Identity], executing database queries as necessary.
func (i *IdentitiesRow) ToAPI(idToGroups map[int64][]string, idToCertificates map[int64][]string) (*api.Identity, error) {
	if idToGroups == nil {
		return nil, errors.New("Missing required authorization group data")
	}

	identityType, err := identity.New(string(i.Type))
	if err != nil {
		return nil, err
	}

	var tlsCertificate string
	var expiresAt *time.Time
	if i.AuthMethod == api.AuthenticationMethodTLS && !identityType.IsPending() {
		if idToCertificates == nil {
			return nil, errors.New("Missing required certificate data")
		}

		certs, ok := idToCertificates[i.ID]
		if !ok || len(certs) == 0 {
			return nil, errors.New("No certificate data")
		}

		// Expect that the zeroth entry is the most recent.
		tlsCertificate = certs[0]

		// The expiry of a TLS certificate determines identity expiry.
		cert, err := shared.ParseCert([]byte(tlsCertificate))
		if err != nil {
			return nil, fmt.Errorf("Failed parsing certificate of identity %q: %w", i.Identifier, err)
		}

		notAfter := cert.NotAfter.UTC()
		expiresAt = &notAfter
	} else if i.AuthMethod == api.AuthenticationMethodBearer {
		metadata, err := i.BearerMetadata()
		if err != nil {
			return nil, err
		}

		// A nil expiry means no token has been issued, or the last issued token was revoked.
		if metadata.TokenExpiry != nil {
			tokenExpiry := metadata.TokenExpiry.UTC()
			expiresAt = &tokenExpiry
		}
	}

	groups, ok := idToGroups[i.ID]
	if !ok || groups == nil {
		groups = []string{}
	}

	return &api.Identity{
		AuthenticationMethod: string(i.AuthMethod),
		Type:                 string(i.Type),
		Identifier:           i.Identifier,
		Name:                 i.Name,
		Groups:               groups,
		TLSCertificate:       tlsCertificate,
		ExpiresAt:            expiresAt,
	}, nil
}

// ToAPIState returns the api.IdentityState for the identity with effective groups calculated from the given direct
// group membership and identity provider group mappings.
func (i *IdentitiesRow) ToAPIState(groups []string, idpGroups []string, idpGroupsToAuthGroupNames map[string][]string, canViewGroup func(*api.URL) bool) *api.IdentityState {
	effectiveGroups := slices.Clone(groups)
	if effectiveGroups == nil {
		effectiveGroups = []string{}
	}

	effectiveGroupSet := make(map[string]struct{}, len(effectiveGroups))
	for _, effectiveGroup := range effectiveGroups {
		effectiveGroupSet[effectiveGroup] = struct{}{}
	}

	if i.AuthMethod == api.AuthenticationMethodOIDC {
		for _, idpGroupName := range idpGroups {
			for _, mappedGroupName := range idpGroupsToAuthGroupNames[idpGroupName] {
				if !canViewGroup(entity.AuthGroupURL(mappedGroupName)) {
					continue
				}

				_, ok := effectiveGroupSet[mappedGroupName]
				if ok {
					continue
				}

				effectiveGroups = append(effectiveGroups, mappedGroupName)
				effectiveGroupSet[mappedGroupName] = struct{}{}
			}
		}
	}

	return &api.IdentityState{
		EffectiveGroups: effectiveGroups,
	}
}

// GetIdentityByAuthenticationMethodAndIdentifier gets a single identity by authentication method and identifier.
func GetIdentityByAuthenticationMethodAndIdentifier(ctx context.Context, tx *sql.Tx, authenticationMethod string, identifier string) (*IdentitiesRow, error) {
	return query.SelectOne[IdentitiesRow](ctx, tx, "WHERE auth_method = ? AND identifier = ?", AuthMethod(authenticationMethod), identifier)
}

// DeleteIdentityByNameAndType deletes a single identity with the given name and type.
// Note that the name of an identity is not guaranteed to be unique for OIDC identities.
func DeleteIdentityByNameAndType(ctx context.Context, tx *sql.Tx, name string, identityType string) error {
	return query.DeleteOne[IdentitiesRow](ctx, tx, "WHERE name = ? AND type = ?", name, IdentityType(identityType))
}

// RenameIdentityByNameAndType renames the identity with the given name and type. It is used to keep a cluster member's
// server certificate trust store entry, which is keyed by the member name, in sync when the member is renamed.
func RenameIdentityByNameAndType(ctx context.Context, tx *sql.Tx, oldName string, newName string, identityType string) error {
	result, err := tx.ExecContext(ctx, "UPDATE identities SET name = ? WHERE name = ? AND type = ?", newName, oldName, IdentityType(identityType))
	if err != nil {
		return err
	}

	// Require exactly one matching identity so a missing row or unexpected duplicates surface as an error instead of
	// silently leaving the trust store out of sync.
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}

	if count != 1 {
		return fmt.Errorf("Expected to rename a single identity with name %q and type %q but renamed %d", oldName, identityType, count)
	}

	return nil
}

// DeleteIdentityByAuthenticationMethodAndIdentifier deletes a single identity with the given authentication method and identifier.
func DeleteIdentityByAuthenticationMethodAndIdentifier(ctx context.Context, tx *sql.Tx, authenticationMethod string, identifier string) error {
	return query.DeleteOne[IdentitiesRow](ctx, tx, "WHERE auth_method = ? AND identifier = ?", AuthMethod(authenticationMethod), identifier)
}

// GetIdentitiesAndURLs returns a list of identities and their URLs, filtered by optional authentication method and filter function.
// The filter function should return true to include the identity and false to omit it.
func GetIdentitiesAndURLs(ctx context.Context, tx *sql.Tx, authMethod *string, filter func(row IdentitiesRow) bool) ([]IdentitiesRow, []string, error) {
	var b strings.Builder
	var args []any
	if authMethod != nil {
		b.WriteString("WHERE identities.auth_method = ? ORDER BY ")
		args = []any{AuthMethod(*authMethod)}
	} else {
		b.WriteString("ORDER BY identities.auth_method, ")
	}

	b.WriteString("identities.identifier")

	var identities []IdentitiesRow
	var identityURLs []string
	err := query.SelectFunc[IdentitiesRow](ctx, tx, b.String(), func(id IdentitiesRow) error {
		if filter != nil && !filter(id) {
			return nil
		}

		identities = append(identities, id)
		identityURLs = append(identityURLs, entity.IdentityURL(string(id.AuthMethod), id.Identifier).String())
		return nil
	}, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("Failed listing identities: %w", err)
	}

	return identities, identityURLs, nil
}

// ActivateTLSIdentity updates a TLS identity to make it valid by adding the fingerprint, PEM encoded certificate, and setting
// the type.
func ActivateTLSIdentity(ctx context.Context, tx *sql.Tx, identifier uuid.UUID, cert *x509.Certificate) error {
	ident, err := GetIdentityByAuthenticationMethodAndIdentifier(ctx, tx, api.AuthenticationMethodTLS, identifier.String())
	if err != nil {
		return fmt.Errorf("Failed getting pending TLS identity: %w", err)
	}

	identityTypeActive, err := ident.Type.ActiveType()
	if err != nil {
		return err
	}

	ident.Identifier = shared.CertFingerprint(cert)
	ident.Type = identityTypeActive
	pemCert := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
	err = setIdentityCertificate(ctx, tx, true, ident.ID, ident.Identifier, pemCert)
	if err != nil {
		return err
	}

	return query.UpdateByPrimaryKey(ctx, tx, ident)
}

// pendingTLSIdentityTypes returns the type codes of all pending identity types whose authentication method is TLS.
// These are the only pending identities that carry a token secret in their metadata and can be activated with one.
var pendingTLSIdentityTypes = func() (result []int64) {
	for _, t := range identity.Types() {
		if t.IsPending() && t.AuthenticationMethod() == api.AuthenticationMethodTLS {
			result = append(result, t.Code())
		}
	}

	return result
}

// GetPendingTLSIdentityByTokenSecret gets a single identity of type [identityTypeCertificateClientPending] or [identityTypeCertificateClusterLinkPending] with the given secret in its metadata. If no pending identity is found, an [api.StatusError] is returned with [http.StatusNotFound].
func GetPendingTLSIdentityByTokenSecret(ctx context.Context, tx *sql.Tx, secret string) (*IdentitiesRow, error) {
	clause := fmt.Sprintf(`
	WHERE identities.type IN %s
	AND json_extract(identities.metadata, '$.secret') = ?`, query.IntParams(pendingTLSIdentityTypes()...))

	ident, err := query.SelectOne[IdentitiesRow](ctx, tx, clause, secret)
	if err != nil {
		if api.StatusErrorCheck(err, http.StatusNotFound) {
			// Maintain error message for clarity.
			return nil, api.NewStatusError(http.StatusNotFound, "No pending identities found with given secret")
		}

		if query.IsMultipleMatchErr(err) {
			// Maintain error message for clarity.
			return nil, errors.New("Multiple pending identities found with given secret")
		}

		return nil, fmt.Errorf("Failed getting identity by token secret: %w", err)
	}

	return ident, nil
}

// GetAuthGroupsByIdentityID returns a slice of groups that the identity with the given ID is a member of.
func GetAuthGroupsByIdentityID(ctx context.Context, tx *sql.Tx, identityID int64) ([]AuthGroupsRow, error) {
	clause := `
JOIN identities_auth_groups ON auth_groups.id = identities_auth_groups.auth_group_id
WHERE identities_auth_groups.identity_id = ?
`
	return query.Select[AuthGroupsRow](ctx, tx, clause, identityID)
}

// GetIdentityAuthGroupNames returns a map of identity ID to slice of (alphabetically sorted) group names that the
// identity with that ID is a member of. A filter can be passed in, which should return false to omit entries and true
// to include them. This is useful for filtering out groups that the caller cannot view. If the filter function returns
// a non-nil error, this function will abort scanning of rows and return the error unmodified.
// The optional identity ID field can be used to get authorization group names for only one identity, in which case the
// output map contains only one key.
func GetIdentityAuthGroupNames(ctx context.Context, tx *sql.Tx, identityID *int64, filter func(AuthGroupsRow) (bool, error)) (map[int64][]string, error) {
	g := AuthGroupsRow{}
	var b strings.Builder
	b.WriteString(`SELECT identities_auth_groups.identity_id, `)
	authGroupSelectColumns := g.SelectColumns()
	b.WriteString(authGroupSelectColumns[0])
	for _, col := range authGroupSelectColumns[1:] {
		b.WriteString(", ")
		b.WriteString(col)
	}

	b.WriteString(` FROM auth_groups
JOIN identities_auth_groups ON auth_groups.id = identities_auth_groups.auth_group_id
`)
	var args []any
	if identityID != nil {
		args = []any{*identityID}
		b.WriteString(`WHERE identities_auth_groups.identity_id = ?`)
	}

	b.WriteString(`ORDER BY identities_auth_groups.identity_id, auth_groups.name`)

	result := make(map[int64][]string)
	dest := func(scan func(dest ...any) error) error {
		var identityID int64
		g := AuthGroupsRow{}
		err := scan(append([]any{&identityID}, g.ScanArgs()...)...)
		if err != nil {
			return err
		}

		if filter != nil {
			keep, err := filter(g)
			if err != nil {
				return err
			} else if !keep {
				return nil
			}
		}

		result[identityID] = append(result[identityID], g.Name)
		return nil
	}

	err := query.Scan(ctx, tx, b.String(), dest, args...)
	if err != nil {
		return nil, fmt.Errorf("Failed getting identities group membership: %w", err)
	}

	return result, nil
}

// GetIdentityByNameOrIdentifier attempts to get an identity by the authentication method and identifier. If that fails
// it will try to use the nameOrID argument as a name and will return the result only if the query matches a single [IdentitiesRow].
// It will return an [api.StatusError] with [http.StatusNotFound] if none are found or [http.StatusBadRequest] if multiple are found.
func GetIdentityByNameOrIdentifier(ctx context.Context, tx *sql.Tx, authenticationMethod string, nameOrID string) (*IdentitiesRow, error) {
	ident, err := GetIdentityByAuthenticationMethodAndIdentifier(ctx, tx, authenticationMethod, nameOrID)
	if err != nil && !api.StatusErrorCheck(err, http.StatusNotFound) {
		return nil, err
	} else if err != nil {
		return query.SelectOne[IdentitiesRow](ctx, tx, "WHERE auth_method = ? AND name = ?", AuthMethod(authenticationMethod), nameOrID)
	}

	return ident, nil
}

// SetIdentityAuthGroups deletes all auth_group -> identity mappings from the `identities_auth_groups` table
// where the identity ID is equal to the given value. Then it inserts new associations into the table where the
// group IDs correspond to the given group names.
func SetIdentityAuthGroups(ctx context.Context, tx *sql.Tx, identityID int64, groupNames []string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM identities_auth_groups WHERE identity_id = ?`, identityID)
	if err != nil {
		return fmt.Errorf("Failed deleting existing groups for identity with ID %d: %w", identityID, err)
	}

	if len(groupNames) == 0 {
		return nil
	}

	args := []any{identityID}
	for _, groupName := range groupNames {
		args = append(args, groupName)
	}

	q := fmt.Sprintf(`
INSERT INTO identities_auth_groups (identity_id, auth_group_id)
SELECT ?, auth_groups.id
FROM auth_groups
WHERE auth_groups.name IN %s
`, query.Params(len(groupNames)))

	res, err := tx.ExecContext(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("Failed writing identity auth group associations: %w", err)
	}

	rowsAffected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("Failed checking validity of identity auth group associations: %w", err)
	}

	if int(rowsAffected) != len(groupNames) {
		// No longer on happy "fast" path.
		// Check each group name exists to return a nice error
		missingGroups := make([]string, 0, len(groupNames))
		for _, groupName := range groupNames {
			exists, err := AuthGroupExists(ctx, tx, groupName)
			if err != nil {
				return err
			}

			if !exists {
				missingGroups = append(missingGroups, `"`+groupName+`"`)
			}
		}

		if len(missingGroups) > 0 {
			return api.NewStatusError(http.StatusNotFound, "One or more groups were not found: "+strings.Join(missingGroups, ", "))
		}

		return fmt.Errorf("Failed writing expected number of rows to identity auth group association table (expected %d, got %d)", len(groupNames), rowsAffected)
	}

	return nil
}

// GetIdentityByID gets a single identity with the given ID.
func GetIdentityByID(ctx context.Context, tx *sql.Tx, id int64) (*IdentitiesRow, error) {
	return query.SelectOne[IdentitiesRow](ctx, tx, "WHERE id = ?", id)
}

// CreateTLSIdentity creates an Identity and a Certificate, and then adds a row to their association table.
func CreateTLSIdentity(ctx context.Context, tx *sql.Tx, name string, idType string, fingerprint string, pemCert string) (int64, error) {
	// Create the identity.
	id := IdentitiesRow{
		AuthMethod: AuthMethod(api.AuthenticationMethodTLS),
		Type:       IdentityType(idType),
		Identifier: fingerprint,
		Name:       name,
	}

	identityID, err := query.Create(ctx, tx, id)
	if err != nil {
		return -1, err
	}

	err = setIdentityCertificate(ctx, tx, true, identityID, fingerprint, pemCert)
	if err != nil {
		return -1, err
	}

	return identityID, nil
}

// UpdateTLSIdentity updates the given [IdentitiesRow] (applying any prior modifications) by primary key.
// If the fingerprint and certificate are provided, the [IdentitiesRow.Identifier] is set to the fingerprint value, and
// a new [CertificatesRow] is added with any previous [CertificatesRow] entries associated with the identity deleted.
func UpdateTLSIdentity(ctx context.Context, tx *sql.Tx, identity IdentitiesRow, fingerprint string, pemCert string) error {
	if fingerprint != "" {
		if pemCert == "" {
			return errors.New("Missing required PEM encoded certificate")
		}

		err := setIdentityCertificate(ctx, tx, false, identity.ID, fingerprint, pemCert)
		if err != nil {
			return err
		}

		identity.Identifier = fingerprint
	}

	return query.UpdateByPrimaryKey(ctx, tx, identity)
}

// setIdentityCertificate replaces an identities certificate with the given one.
func setIdentityCertificate(ctx context.Context, tx *sql.Tx, create bool, identityID int64, fingerprint string, pemCert string) error {
	// For now, delete all existing certificates for the identity so that we have at most one.
	// Trigger on identities_certificates will delete entries from certificates table.
	if !create {
		_, err := tx.ExecContext(ctx, "DELETE FROM identities_certificates WHERE identity_id = ?", identityID)
		if err != nil {
			return fmt.Errorf("Failed deleting existing certificate: %w", err)
		}
	}

	cert := CertificatesRow{
		Fingerprint: fingerprint,
		Certificate: pemCert,
	}

	// Create the certificate
	certificateID, err := query.Create(ctx, tx, cert)
	if err != nil {
		return fmt.Errorf("Failed creating certificate: %w", err)
	}

	// Associate identity with certificate.
	_, err = tx.ExecContext(ctx, "INSERT INTO identities_certificates (identity_id, certificate_id) VALUES (?, ?)", identityID, certificateID)
	if err != nil {
		return fmt.Errorf("Failed associating identity with certificate: %w", err)
	}

	return nil
}

// OIDCIdentitiesExist returns true if there are any OIDC identities.
func OIDCIdentitiesExist(ctx context.Context, tx *sql.Tx) (bool, error) {
	count, err := query.Count(ctx, tx, "identities", "auth_method = ?", authMethodOIDC)
	if err != nil {
		return false, fmt.Errorf("Failed counting OIDC identities: %w", err)
	}

	return count > 0, nil
}
